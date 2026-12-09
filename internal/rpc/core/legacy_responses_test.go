package core

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/mempool"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	"github.com/dashpay/tenderdash/internal/state/indexer/sink/kv"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

// legacyGoldenFile holds the JSON results of routes that segregated witness
// must leave unchanged before activation. UPDATE_LEGACY_GOLDEN=1 rewrites it.
const legacyGoldenFile = "testdata/legacy_responses.json"

// legacyMarkerTx starts with the envelope marker, which has no meaning before
// activation.
var legacyMarkerTx = types.Tx(append([]byte{0xff, 0x01}, bytes.Repeat([]byte{0x5a}, 40)...))

func rpcHash32(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

// rpcTestBlock returns a block at height with fixed contents, its parts and its
// seen commit. edit, if not nil, changes the block before its hashes and parts
// are computed.
func rpcTestBlock(t *testing.T, height int64, edit func(*types.Block), txs ...types.Tx) (*types.Block, *types.PartSet, *types.Commit) {
	t.Helper()
	lastBlockID := types.BlockID{
		Hash:          rpcHash32(0x11),
		PartSetHeader: types.PartSetHeader{Total: 1, Hash: rpcHash32(0x12)},
		StateID:       rpcHash32(0x13),
	}
	block := &types.Block{
		Header: types.Header{
			Version:               version.Consensus{Block: version.BlockProtocol, App: 1},
			ChainID:               "rpc-vector",
			Height:                height,
			CoreChainLockedHeight: 7,
			Time:                  time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).Add(time.Duration(height) * time.Second),
			LastBlockID:           lastBlockID,
			ValidatorsHash:        rpcHash32(0x21),
			NextValidatorsHash:    rpcHash32(0x22),
			ConsensusHash:         rpcHash32(0x23),
			NextConsensusHash:     rpcHash32(0x24),
			AppHash:               rpcHash32(0x25),
			ResultsHash:           rpcHash32(0x26),
			ProposerProTxHash:     rpcHash32(0x27),
		},
		Data: types.Data{Txs: txs},
		LastCommit: &types.Commit{
			Height:                  height - 1,
			BlockID:                 lastBlockID,
			QuorumHash:              rpcHash32(0x41),
			ThresholdBlockSignature: bytes.Repeat([]byte{0x42}, types.SignatureSize),
		},
	}
	if edit != nil {
		edit(block)
	}
	block.Hash() // fills the header hashes
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	seen := &types.Commit{
		Height:                  height,
		BlockID:                 block.BlockID(nil),
		QuorumHash:              rpcHash32(0x43),
		ThresholdBlockSignature: bytes.Repeat([]byte{0x44}, types.SignatureSize),
	}
	return block, parts, seen
}

// fixedParamsStore answers LoadConsensusParams with params at every height.
type fixedParamsStore struct {
	sm.Store
	params types.ConsensusParams
}

func (s fixedParamsStore) LoadConsensusParams(int64) (types.ConsensusParams, error) {
	return s.params, nil
}

type acceptAllApp struct{ abci.BaseApplication }

func (acceptAllApp) CheckTx(context.Context, *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	return &abci.ResponseCheckTx{Code: abci.CodeTypeOK}, nil
}

// indexTxs indexes every transaction of block as committed.
func indexTxs(t *testing.T, sink indexer.EventSink, block *types.Block) {
	t.Helper()
	results := make([]*abci.TxResult, 0, len(block.Txs))
	for i, tx := range block.Txs {
		results = append(results, &abci.TxResult{
			Height: block.Height,
			Index:  uint32(i),
			Tx:     tx,
			Result: abci.ExecTxResult{Code: abci.CodeTypeOK, Data: []byte("ok")},
		})
	}
	require.NoError(t, sink.IndexTxEvents(results))
}

// TestLegacyResponsesUnchanged pins the JSON results of the routes that
// segregated witness extends, on a chain before activation, including a
// transaction that starts with the envelope marker.
func TestLegacyResponsesUnchanged(t *testing.T) {
	ctx := t.Context()

	blockStore := store.NewBlockStore(dbm.NewMemDB())
	sink := kv.NewEventSink(dbm.NewMemDB())
	for h, txs := range []types.Txs{{types.Tx("plain-1"), legacyMarkerTx}, {types.Tx("plain-2")}} {
		block, parts, seen := rpcTestBlock(t, int64(h+1), nil, txs...)
		blockStore.SaveBlock(block, parts, seen)
		indexTxs(t, sink, block)
	}

	client := abciclient.NewLocalClient(log.NewNopLogger(), acceptAllApp{})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)
	mp := mempool.NewTxMempool(log.NewNopLogger(), config.TestMempoolConfig(), client)
	for _, tx := range []types.Tx{types.Tx("pending"), legacyMarkerTx} {
		require.NoError(t, mp.CheckTx(ctx, tx, nil, mempool.TxInfo{}))
	}

	env := &Environment{
		ProxyApp:   client,
		StateStore: fixedParamsStore{params: *types.DefaultConsensusParams()},
		BlockStore: blockStore,
		EventSinks: []indexer.EventSink{sink},
		Mempool:    mp,
		Logger:     log.NewNopLogger(),
	}

	results := map[string]any{}
	add := func(name string, res any, err error) {
		t.Helper()
		require.NoError(t, err, name)
		results[name] = res
	}

	res, err := env.Tx(ctx, &coretypes.RequestTx{Hash: types.Tx("plain-1").Hash()})
	add("tx", res, err)
	res, err = env.Tx(ctx, &coretypes.RequestTx{Hash: legacyMarkerTx.Hash(), Prove: true})
	add("tx_marker_prove", res, err)
	height := coretypes.Int64(1)
	block, err := env.Block(ctx, &coretypes.RequestBlockInfo{Height: &height})
	add("block", block, err)
	byHash, err := env.BlockByHash(ctx, &coretypes.RequestBlockByHash{Hash: block.BlockID.Hash})
	add("block_by_hash", byHash, err)
	unconfirmed, err := env.UnconfirmedTxs(ctx, &coretypes.RequestUnconfirmedTxs{})
	add("unconfirmed_txs", unconfirmed, err)
	one, err := env.UnconfirmedTx(ctx, &coretypes.RequestUnconfirmedTx{TxHash: legacyMarkerTx.Hash()})
	add("unconfirmed_tx_marker", one, err)
	status, err := env.Status(ctx)
	require.NoError(t, err)
	add("status_sync_info", status.SyncInfo, nil)

	got, err := json.MarshalIndent(results, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	path := filepath.FromSlash(legacyGoldenFile)
	if os.Getenv("UPDATE_LEGACY_GOLDEN") != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, got, 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}
