package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"time"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	tmmath "github.com/dashpay/tenderdash/libs/math"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

//-----------------------------------------------------------------------------
// NOTE: tx should be signed, but this is only checked at the app level (not by Tendermint!)

// BroadcastTxAsync returns the transaction hash after admission, without waiting for
// CheckTx or DeliverTx. It returns ErrTooManyRequests when async capacity is exhausted.
// More:
// https://docs.tendermint.com/master/rpc/#/Tx/broadcast_tx_async
// Deprecated and should be removed in 0.37
func (env *Environment) BroadcastTxAsync(ctx context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTx, error) {
	ctx, err := env.asyncBroadcasts.acquire(ctx)
	if err != nil {
		return nil, err
	}
	var cancel context.CancelFunc
	if env.Config.TimeoutBroadcastTx > 0 {
		ctx, cancel = context.WithTimeout(ctx, env.Config.TimeoutBroadcastTx)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	// Local callers may reuse the request as soon as this method returns.
	req = &coretypes.RequestBroadcastTx{
		Tx:      append(types.Tx(nil), req.Tx...),
		Witness: bytes.Clone(req.Witness),
	}
	go func() {
		defer env.asyncBroadcasts.release()
		defer cancel()

		if res, err := env.BroadcastTx(ctx, req); err != nil || res.Code != abci.CodeTypeOK {
			env.Logger.Error("error on broadcastTxAsync", "err", err, "result", res, "tx", req.Tx.Hash())
		}
	}()

	return &coretypes.ResultBroadcastTx{Hash: req.Tx.Hash()}, nil
}

// Deprecated and should be remove in 0.37
func (env *Environment) BroadcastTxSync(ctx context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTx, error) {
	return env.BroadcastTx(ctx, req)
}

// BroadcastTx returns with the response from CheckTx. Does not wait for
// DeliverTx result.
// More: https://docs.tendermint.com/master/rpc/#/Tx/broadcast_tx_sync
func (env *Environment) BroadcastTx(ctx context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTx, error) {
	if err := env.refusalBeforeIndex(req.Tx, req.Witness); err != nil {
		return nil, err
	}
	if height, ok := env.indexedTxHeight(req.Tx); ok {
		return nil, types.ErrTxAlreadyCommitted{Height: height}
	}

	var cancel context.CancelFunc

	if env.Config.TimeoutBroadcastTx > 0 {
		ctx, cancel = context.WithTimeout(ctx, env.Config.TimeoutBroadcastTx)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	resCh := make(chan *abci.ResponseCheckTx, 1)
	err := env.Mempool.CheckTx(
		ctx,
		req.Tx,
		func(res *abci.ResponseCheckTx) {
			select {
			case <-ctx.Done():
			case resCh <- res:
			}
		},
		mempool.TxInfo{Witness: req.Witness},
	)
	if err != nil {
		return nil, err
	}

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", coretypes.ErrBroadcastConfirmationNotReceived, ctx.Err())
	case r := <-resCh:
		return &coretypes.ResultBroadcastTx{
			Code:      r.Code,
			Data:      r.Data,
			Codespace: r.Codespace,
			Info:      r.Info,
			Hash:      req.Tx.Hash(),
		}, nil
	}
}

// BroadcastTxCommit returns with the responses from CheckTx and DeliverTx.
// More: https://docs.tendermint.com/master/rpc/#/Tx/broadcast_tx_commit
func (env *Environment) BroadcastTxCommit(ctx context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTxCommit, error) {
	if err := env.refusalBeforeIndex(req.Tx, req.Witness); err != nil {
		return nil, err
	}
	if height, ok := env.indexedTxHeight(req.Tx); ok {
		return nil, types.ErrTxAlreadyCommitted{Height: height}
	}

	resCh := make(chan *abci.ResponseCheckTx, 1)
	err := env.Mempool.CheckTx(
		ctx,
		req.Tx,
		func(res *abci.ResponseCheckTx) {
			select {
			case <-ctx.Done():
			case resCh <- res:
			}
		},
		mempool.TxInfo{Witness: req.Witness},
	)
	if err != nil {
		return nil, err
	}

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", coretypes.ErrBroadcastConfirmationNotReceived, ctx.Err())
	case r := <-resCh:
		if r.Code != abci.CodeTypeOK {
			return &coretypes.ResultBroadcastTxCommit{
				CheckTx: *r,
				Hash:    req.Tx.Hash(),
			}, fmt.Errorf("wrong ABCI CodeType, got (%d) instead of OK", r.Code)
		}

		if !indexer.KVSinkEnabled(env.EventSinks) {
			return &coretypes.ResultBroadcastTxCommit{
					CheckTx: *r,
					Hash:    req.Tx.Hash(),
				},
				errors.New("cannot confirm transaction because kvEventSink is not enabled")
		}

		startAt := time.Now()
		timer := time.NewTimer(0)
		defer timer.Stop()

		count := 0
		for {
			count++
			select {
			case <-ctx.Done():
				env.Logger.Error("error on broadcastTxCommit",
					"duration", time.Since(startAt),
					"err", err)
				return &coretypes.ResultBroadcastTxCommit{
					CheckTx: *r,
					Hash:    req.Tx.Hash(),
				}, fmt.Errorf("timeout waiting for commit of tx %s (%s)",
					req.Tx.Hash(), time.Since(startAt))
			case <-timer.C:
				txres, err := env.Tx(ctx, &coretypes.RequestTx{
					Hash:  req.Tx.Hash(),
					Prove: false,
				})
				if err != nil {
					jitter := 100*time.Millisecond + time.Duration(rand.Int63n(int64(time.Second))) //nolint:gosec
					backoff := 100 * time.Duration(count) * time.Millisecond
					timer.Reset(jitter + backoff)
					continue
				}

				return &coretypes.ResultBroadcastTxCommit{
					CheckTx:  *r,
					TxResult: txres.TxResult,
					Hash:     req.Tx.Hash(),
					Height:   txres.Height,
				}, nil
			}
		}
	}
}

// refusalBeforeIndex returns the refusal of the pair (tx, witness) that comes
// before an answer from the transaction index: a malformed pair gets no
// duplicate answer, while a committed transaction is answered as such even
// when the witness rules in force refuse its witness. CheckTx reports those
// refusals for a transaction the index does not hold.
func (env *Environment) refusalBeforeIndex(tx types.Tx, witness []byte) error {
	err := env.Mempool.CheckWitness(tx, witness)
	var tooLarge types.ErrWitnessTooLarge
	if errors.Is(err, types.ErrWitnessesForbidden) || errors.As(err, &tooLarge) {
		return nil
	}
	return err
}

// indexedTxHeight returns the height at which the transaction index recorded
// tx as committed. It reports false if the index is disabled, does not hold
// tx, or cannot be read.
func (env *Environment) indexedTxHeight(tx types.Tx) (int64, bool) {
	for _, sink := range env.EventSinks {
		if sink.Type() != indexer.KV {
			continue
		}
		r, err := sink.GetTxByHash(tx.Hash())
		if err != nil {
			env.Logger.Error("cannot look up a broadcast transaction in the transaction index; checking it as new",
				"tx", tx.Hash(), "err", err)
			return 0, false
		}
		if r == nil {
			return 0, false
		}
		return r.Height, true
	}
	return 0, false
}

// UnconfirmedTxs gets unconfirmed transactions from the mempool in order of priority.
// More: https://docs.tendermint.com/master/rpc/#/Info/unconfirmed_txs
func (env *Environment) UnconfirmedTxs(_ctx context.Context, req *coretypes.RequestUnconfirmedTxs) (*coretypes.ResultUnconfirmedTxs, error) {
	totalCount := env.Mempool.Size()
	perPage := env.validatePerPage(req.PerPage.IntPtr())
	page, err := validatePage(req.Page.IntPtr(), perPage, totalCount)
	if err != nil {
		return nil, err
	}

	skipCount := validateSkipCount(page, perPage)
	txs, witnesses := env.Mempool.ReapMaxTxsWithWitnesses(skipCount + tmmath.MinInt(perPage, totalCount-skipCount))
	// The mempool may shrink between Size() and ReapMaxTxsWithWitnesses, so the
	// reaped slice can be shorter than skipCount; clamp to keep the slice bound
	// in range.
	if skipCount > len(txs) {
		skipCount = len(txs)
	}
	result := txs[skipCount:]

	return &coretypes.ResultUnconfirmedTxs{
		Count:      len(result),
		Total:      totalCount,
		TotalBytes: env.Mempool.SizeBytes(),
		Txs:        result,
		Witnesses:  listedWitnesses(witnesses[skipCount:]),
	}, nil
}

// listedWitnesses returns witnesses with every empty entry non-nil, so that it
// is listed as empty, or nil if every entry is empty.
func listedWitnesses(witnesses [][]byte) [][]byte {
	if !slices.ContainsFunc(witnesses, func(w []byte) bool { return len(w) > 0 }) {
		return nil
	}
	listed := make([][]byte, len(witnesses))
	for i, w := range witnesses {
		if w == nil {
			w = []byte{}
		}
		listed[i] = w
	}
	return listed
}

// return single unconfirmed transaction, matching req.TxHash
func (env *Environment) UnconfirmedTx(_ctx context.Context, req *coretypes.RequestUnconfirmedTx) (*coretypes.ResultUnconfirmedTx, error) {
	if req == nil || req.TxHash.IsZero() || len(req.TxHash) != crypto.HashSize {
		return nil, fmt.Errorf("you must provide a valid %d-byte transaction hash in hash= argument", crypto.HashSize)
	}

	tx, witness := env.Mempool.GetTxWithWitnessByHash(types.TxKey(req.TxHash))
	if tx == nil {
		return nil, fmt.Errorf("transaction %X not found", req.TxHash)
	}

	return &coretypes.ResultUnconfirmedTx{Tx: tx, Witness: witness}, nil
}

// NumUnconfirmedTxs gets number of unconfirmed transactions.
// More: https://docs.tendermint.com/master/rpc/#/Info/num_unconfirmed_txs
func (env *Environment) NumUnconfirmedTxs(_ctx context.Context) (*coretypes.ResultUnconfirmedTxs, error) {
	return &coretypes.ResultUnconfirmedTxs{
		Count:      env.Mempool.Size(),
		Total:      env.Mempool.Size(),
		TotalBytes: env.Mempool.SizeBytes()}, nil
}

// CheckTx checks the transaction without executing it. The transaction won't
// be added to the mempool either. A pair that the mempool refuses before
// CheckTx is refused with the same error.
// More: https://docs.tendermint.com/master/rpc/#/Tx/check_tx
func (env *Environment) CheckTx(ctx context.Context, req *coretypes.RequestCheckTx) (*coretypes.ResultCheckTx, error) {
	if err := env.Mempool.CheckWitness(req.Tx, req.Witness); err != nil {
		return nil, err
	}
	res, err := env.ProxyApp.CheckTx(ctx, &abci.RequestCheckTx{Tx: req.Tx, Witness: req.Witness})
	if err != nil {
		return nil, err
	}
	return &coretypes.ResultCheckTx{ResponseCheckTx: *res}, nil
}

func (env *Environment) RemoveTx(_ctx context.Context, req *coretypes.RequestRemoveTx) error {
	return env.Mempool.RemoveTxByKey(req.TxKey)
}
