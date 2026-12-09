package mempool

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	stdsync "sync"
	"sync/atomic"
	"time"

	sync "github.com/sasha-s/go-deadlock"
	"golang.org/x/sync/errgroup"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/libs/clist"
	tmstrings "github.com/dashpay/tenderdash/internal/libs/strings"
	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

var _ Mempool = (*TxMempool)(nil)

// TxMempoolOption sets an optional parameter on the TxMempool.
type TxMempoolOption func(*TxMempool)

// TxMempool implemements the Mempool interface and allows the application to
// set priority values on transactions in the CheckTx response. When selecting
// transactions to include in a block, higher-priority transactions are chosen
// first.  When evicting transactions from the mempool for size constraints,
// lower-priority transactions are evicted sooner.
//
// Within the mempool, transactions are ordered by time of arrival, and are
// gossiped to the rest of the network based on that order (gossip order does
// not take priority into account).
type TxMempool struct {
	// Immutable fields
	logger       log.Logger
	config       *config.MempoolConfig
	proxyAppConn abciclient.Client
	metrics      *Metrics
	cache        TxCache           // seen transactions
	committed    *committedTxCache // committed transactions, not reset with cache

	// Atomically-updated fields
	txsBytes int64 // atomic: the total size of all transactions in the mempool, in bytes

	// Synchronized fields, protected by mtx.
	mtx                  *sync.RWMutex
	notifiedTxsAvailable bool
	// txsAvailable is a waker that triggers when transactions are available in the mempool.
	// Can be nil if not enabled with EnableTxsAvailable.
	txsAvailable *tmsync.Waker
	preCheck     PreCheckFunc
	postCheck    PostCheckFunc
	height       int64  // the latest height passed to Update
	cacheGen     uint64 // incremented whenever the cache is cleared
	witnessRules witnessRules
	// paramsSource, while set, gives the consensus parameters in force instead
	// of witnessRules; the first Update that passes new parameters unsets it.
	paramsSource func() (types.ConsensusParams, error)

	txs        *clist.CList // valid transactions (passed CheckTx)
	txByKey    map[types.TxKey]*clist.CElement
	txBySender map[string]*clist.CElement // for sender != ""

	// cancellation function for recheck txs tasks
	recheckCancel   context.CancelFunc
	rechecksStopped bool
	recheckWorkers  stdsync.WaitGroup

	// test hook invoked with no lock held between RUnlock and Lock in addNewTransaction; nil outside tests
	beforeWriteLockHook func()
}

// NewTxMempool constructs a new, empty priority mempool at the specified
// initial height and using the given config and options.
func NewTxMempool(
	logger log.Logger,
	cfg *config.MempoolConfig,
	proxyAppConn abciclient.Client,
	options ...TxMempoolOption,
) *TxMempool {

	txmp := &TxMempool{
		logger:       logger,
		config:       cfg,
		proxyAppConn: proxyAppConn,
		metrics:      NopMetrics(),
		cache:        NopTxCache{},
		committed:    newCommittedTxCache(cfg.CommittedCacheSize),
		txs:          clist.New(),
		mtx:          new(sync.RWMutex),
		txByKey:      make(map[types.TxKey]*clist.CElement),
		txBySender:   make(map[string]*clist.CElement),
	}

	if cfg.CacheSize > 0 {
		txmp.cache = NewLRUTxCache(cfg.CacheSize)
	}

	for _, opt := range options {
		opt(txmp)
	}

	return txmp
}

// StopRechecks permanently closes recheck admission and joins all admitted batches.
// Call it without holding the mempool lock, before closing the ABCI connection.
func (txmp *TxMempool) StopRechecks() {
	txmp.mtx.Lock()
	txmp.rechecksStopped = true
	if txmp.recheckCancel != nil {
		txmp.recheckCancel()
	}
	txmp.mtx.Unlock()
	txmp.recheckWorkers.Wait()
}

// WithPreCheck sets a filter for the mempool to reject a transaction if f(tx)
// returns an error. This is executed before CheckTx. It only applies to the
// first created block. After that, Update() overwrites the existing value.
func WithPreCheck(f PreCheckFunc) TxMempoolOption {
	return func(txmp *TxMempool) { txmp.preCheck = f }
}

// WithPostCheck sets a filter for the mempool to reject a transaction if
// f(tx, resp) returns an error. This is executed after CheckTx. It only applies
// to the first created block. After that, Update overwrites the existing value.
func WithPostCheck(f PostCheckFunc) TxMempoolOption {
	return func(txmp *TxMempool) { txmp.postCheck = f }
}

// WithConsensusParamsSource sets the function that the mempool reads the
// consensus parameters in force from, until the first Update that passes new
// ones. Without it, witnesses are forbidden until then.
func WithConsensusParamsSource(f func() (types.ConsensusParams, error)) TxMempoolOption {
	return func(txmp *TxMempool) { txmp.paramsSource = f }
}

// WithMetrics sets the mempool's metrics collector.
func WithMetrics(metrics *Metrics) TxMempoolOption {
	return func(txmp *TxMempool) { txmp.metrics = metrics }
}

// Lock obtains a write-lock on the mempool. A caller must be sure to explicitly
// release the lock when finished.
func (txmp *TxMempool) Lock() { txmp.mtx.Lock() }

// Unlock releases a write-lock on the mempool.
func (txmp *TxMempool) Unlock() { txmp.mtx.Unlock() }

// Size returns the number of valid transactions in the mempool. It is
// thread-safe.
func (txmp *TxMempool) Size() int { return txmp.txs.Len() }

// SizeBytes return the total sum in bytes of all the valid transactions in the
// mempool. It is thread-safe.
func (txmp *TxMempool) SizeBytes() int64 { return atomic.LoadInt64(&txmp.txsBytes) }

// FlushAppConn executes Flush on the mempool's proxyAppConn.
//
// The caller must hold an exclusive mempool lock (by calling txmp.Lock) before
// calling FlushAppConn.
func (txmp *TxMempool) FlushAppConn(ctx context.Context) error {
	// N.B.: We have to issue the call outside the lock so that its callback can
	// fire.  It's safe to do this, the flush will block until complete.
	//
	// We could just not require the caller to hold the lock at all, but the
	// semantics of the Mempool interface require the caller to hold it, and we
	// can't change that without disrupting existing use.
	txmp.mtx.Unlock()
	defer txmp.mtx.Lock()

	return txmp.proxyAppConn.Flush(ctx)
}

// EnableTxsAvailable enables the mempool to trigger events when transactions
// are available on a block by block basis.
func (txmp *TxMempool) EnableTxsAvailable() {
	txmp.mtx.Lock()
	defer txmp.mtx.Unlock()

	if txmp.txsAvailable != nil {
		if err := txmp.txsAvailable.Close(); err != nil {
			txmp.logger.Error("failed to close txsAvailable", "err", err)
		}
	}
	txmp.txsAvailable = tmsync.NewWaker()
}

// TxsAvailable returns a channel which fires once for every height, and only
// when transactions are available in the mempool. It is thread-safe.
//
// Note: returned channel might never close if EnableTxsAvailable() was not called before
// calling this function.
func (txmp *TxMempool) TxsAvailable() <-chan struct{} {
	if txmp.txsAvailable == nil {
		return make(<-chan struct{})
	}

	return txmp.txsAvailable.Sleep()
}

// CheckTx adds the given transaction to the mempool if it fits and passes the
// application's ABCI CheckTx method.
//
// CheckTx reports an error without adding tx if:
//
// - The pair of tx and its witness (txInfo.Witness) is malformed (see
// CheckWitness).
// - The size of tx and its witness together exceeds the configured maximum
// transaction size.
// - The transaction was committed recently (types.ErrTxAlreadyCommitted).
// - The pre-check hook is defined and reports an error for tx.
// - The consensus parameters in force refuse the witness (see CheckWitness).
// - The transaction already exists in the mempool or the cache.
// - The proxy connection to the application fails.
//
// If tx passes all of the above conditions, it is passed to the application's
// ABCI CheckTx method. CheckTx then attempts to install the transaction in the
// mempool and returns an error if install is refused: consensus parameters or
// pre-check rules changed, the transaction is a duplicate or already committed,
// a post-check hook failed, another transaction from the same non-empty sender
// is already pending (types.ErrTxDuplicateSender), or the mempool is full with
// no evictable lower-priority transactions (types.ErrMempoolIsFull).
//
// If cb != nil, it is invoked only after install succeeds (or after the
// application rejects the transaction with a non-zero ABCI code and no error
// is returned). When cb runs with Code == OK, the transaction has already been
// inserted into the mempool by this call.
//
// If the application accepts the transaction and the mempool is full, the
// mempool evicts one or more of the lowest-priority transactions whose priority
// is (strictly) lower than the priority of tx and whose size together exceeds
// the size of tx, and adds tx instead. If no such transactions exist, tx is
// removed from the cache and types.ErrMempoolIsFull is returned.
func (txmp *TxMempool) CheckTx(
	ctx context.Context,
	tx types.Tx,
	cb func(*abci.ResponseCheckTx),
	txInfo TxInfo,
) error {
	witness := txInfo.Witness
	// A local caller (e.g. RPC) learns why the transaction was rejected;
	// peers only need to know that it is a duplicate. A peer without a
	// reserved ID also has UnknownPeerID, so check its node ID too.
	local := txInfo.SenderID == UnknownPeerID && txInfo.SenderNodeID == ""

	// During the initial phase of CheckTx, we do not need to modify any state.
	// A transaction will not actually be added to the mempool until it survives
	// a call to the ABCI CheckTx method and size constraint checks.
	height, cacheGen, rejection, err := func() (int64, uint64, *abci.ResponseCheckTx, error) {
		txmp.mtx.RLock()
		defer txmp.mtx.RUnlock()

		// A refused pair leaves no trace in the cache, so that it cannot block
		// the matching pair. Whether it is well formed is checked first.
		rules, err := txmp.rulesInForce()
		if err != nil {
			return 0, 0, nil, err
		}
		if err := rules.checkWellFormed(tx, witness); err != nil {
			return 0, 0, nil, err
		}

		// Reject transactions in excess of the configured maximum transaction size.
		if size := len(tx) + len(witness); size > txmp.config.MaxTxBytes {
			return 0, 0, nil, types.ErrTxTooLarge{Max: txmp.config.MaxTxBytes, Actual: size}
		}

		// Early exit if the proxy connection has an error.
		if err := txmp.proxyAppConn.Error(); err != nil {
			return 0, 0, nil, err
		}

		txKey := tx.Key()
		if height, ok := txmp.committed.Height(txKey); ok {
			if local {
				return 0, 0, nil, types.ErrTxAlreadyCommitted{Height: height}
			}
			return 0, 0, nil, types.ErrTxInCache
		}

		// A committed transaction is answered as such even when the consensus
		// parameters in force refuse it: its size (pre-check) or its witness.
		if txmp.preCheck != nil {
			if err := txmp.preCheck(tx); err != nil {
				return 0, 0, nil, types.ErrPreCheck{Reason: err}
			}
		}
		if err := rules.checkFits(witness); err != nil {
			return 0, 0, nil, err
		}

		// A transaction in the pool is a duplicate even if the LRU cache has
		// dropped it. Record its sender; it is still pending, whatever a
		// later duplicate check said.
		if elt, ok := txmp.txByKey[txKey]; ok {
			w := elt.Value.(*WrappedTx)
			w.SetPeer(txInfo.SenderID)
			return 0, 0, nil, types.ErrTxInCache
		}

		// Check for the transaction in the cache.
		if !txmp.cache.Push(tx) {
			if local {
				if rsp := txmp.cache.Rejection(tx); rsp != nil {
					return 0, 0, rsp, nil
				}
			}
			return 0, 0, nil, types.ErrTxInCache
		}
		return txmp.height, txmp.cacheGen, nil, nil
	}()
	if err != nil {
		return err
	}
	if rejection != nil {
		if cb != nil {
			cb(rejection)
		}
		return nil
	}

	// Invoke an ABCI CheckTx for this transaction.
	rsp, err := txmp.proxyAppConn.CheckTx(ctx, &abci.RequestCheckTx{Tx: tx, Witness: witness})
	if err != nil {
		txmp.mtx.RLock()
		txmp.uncache(tx, cacheGen)
		txmp.mtx.RUnlock()
		return err
	}
	wtx := &WrappedTx{
		tx:        tx,
		witness:   witness,
		hash:      tx.Key(),
		timestamp: time.Now().UTC(),
		height:    height,
		cacheGen:  cacheGen,
	}
	wtx.SetPeer(txInfo.SenderID)
	err = txmp.addNewTransaction(wtx, rsp)
	if err != nil {
		if !local && errors.Is(err, types.ErrTxInCache) {
			return types.ErrTxInCache
		}
		return err
	}
	if cb != nil {
		cb(rsp)
	}
	return nil
}

// CheckWitness returns why the consensus parameters in force refuse the pair
// (tx, witness), or nil. CheckTx refuses a malformed pair before anything
// else, and a witness that does not fit unless tx was committed recently.
func (txmp *TxMempool) CheckWitness(tx types.Tx, witness []byte) error {
	txmp.mtx.RLock()
	defer txmp.mtx.RUnlock()
	return txmp.checkWitness(tx, witness)
}

// GetTxByHash returns transaction by key from the mempool. If the transaction
// does not exist, it returns nil.
func (txmp *TxMempool) GetTxByHash(txHash types.TxKey) types.Tx {
	tx, _ := txmp.GetTxWithWitnessByHash(txHash)
	return tx
}

// GetTxWithWitnessByHash returns a transaction by key from the mempool, and its
// witness, empty for none. If the transaction does not exist, it returns nil.
func (txmp *TxMempool) GetTxWithWitnessByHash(txHash types.TxKey) (types.Tx, []byte) {
	txmp.mtx.RLock()
	defer txmp.mtx.RUnlock()
	if elt, ok := txmp.txByKey[txHash]; ok {
		w := elt.Value.(*WrappedTx)
		return w.tx, w.witness
	}

	return nil, nil
}

// RemoveTxByKey removes the transaction with the specified key from the
// mempool. It reports an error if no such transaction exists.  This operation
// does not remove the transaction from the cache.
func (txmp *TxMempool) RemoveTxByKey(txKey types.TxKey) error {
	txmp.mtx.Lock()
	defer txmp.mtx.Unlock()
	if err := txmp.removeTxByKey(txKey); err != nil {
		return err
	}
	txmp.metrics.Size.Add(-1)
	return nil
}

// removeTxByKey removes the specified transaction key from the mempool.
// The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) removeTxByKey(key types.TxKey) error {
	if elt, ok := txmp.txByKey[key]; ok {
		w := elt.Value.(*WrappedTx)
		delete(txmp.txByKey, key)
		delete(txmp.txBySender, w.sender)
		txmp.txs.Remove(elt)
		elt.DetachPrev()
		elt.DetachNext()
		atomic.AddInt64(&txmp.txsBytes, -w.Size())
		return nil
	}
	return fmt.Errorf("transaction %x not found", key)
}

// removeTxByElement removes the specified transaction element from the mempool.
// The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) removeTxByElement(elt *clist.CElement) {
	w := elt.Value.(*WrappedTx)
	delete(txmp.txByKey, w.tx.Key())
	delete(txmp.txBySender, w.sender)
	txmp.txs.Remove(elt)
	elt.DetachPrev()
	elt.DetachNext()
	atomic.AddInt64(&txmp.txsBytes, -w.Size())
}

// Flush purges the contents of the mempool and the cache, leaving both empty.
// The current height is not modified by this operation.
func (txmp *TxMempool) Flush() {
	txmp.mtx.Lock()
	defer txmp.mtx.Unlock()

	// Remove all the transactions in the list explicitly, so that the sizes
	// and indexes get updated properly.
	cur := txmp.txs.Front()
	for cur != nil {
		next := cur.Next()
		txmp.removeTxByElement(cur)
		cur = next
	}
	txmp.resetCache()
}

// resetCache clears the cache. A CheckTx that started before then leaves the
// cache untouched (see uncache). The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) resetCache() {
	txmp.cache.Reset()
	txmp.cacheGen++
}

// uncache removes tx from the cache, unless the cache was cleared since gen
// was read: the entry then belongs to a later copy. The caller must hold
// txmp.mtx.
func (txmp *TxMempool) uncache(tx types.Tx, gen uint64) {
	if gen == txmp.cacheGen {
		txmp.cache.Remove(tx)
	}
}

// allEntriesSorted returns a slice of all the transactions currently in the
// mempool, sorted in nonincreasing order by priority with ties broken by
// increasing order of arrival time.
func (txmp *TxMempool) allEntriesSorted() []*WrappedTx {
	txmp.mtx.RLock()
	defer txmp.mtx.RUnlock()

	all := make([]*WrappedTx, 0, len(txmp.txByKey))
	for _, tx := range txmp.txByKey {
		all = append(all, tx.Value.(*WrappedTx))
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].priority == all[j].priority {
			return all[i].timestamp.Before(all[j].timestamp)
		}
		return all[i].priority > all[j].priority // N.B. higher priorities first
	})
	return all
}

// ReapMaxBytesMaxGas returns a slice of valid transactions that fit within the
// size and gas constraints, and their witnesses, which fit in maxWitnessBytes
// as the entries of a sidecar. It stops at the first transaction over the size
// or gas limit and skips one over the witness limit. The results are ordered
// by nonincreasing priority, with ties broken by increasing order of arrival.
// Reaping transactions does not remove them from the mempool.
//
// If maxBytes < 0, no limit is set on the total size in bytes.
// If maxGas < 0, no limit is set on the total gas cost.
// If maxWitnessBytes < 0, no limit is set on the size of the sidecar.
//
// If the mempool is empty or has no transactions fitting within the given
// constraints, the result will also be empty. The witnesses are nil when no
// reaped transaction has one, and otherwise one entry per transaction.
func (txmp *TxMempool) ReapMaxBytesMaxGas(maxBytes, maxGas, maxWitnessBytes int64) (types.Txs, types.WitnessData) {
	var totalGas, totalBytes, sidecarBytes int64
	hasWitness := false

	var keep []types.Tx
	var witnesses types.WitnessData
	for _, w := range txmp.allEntriesSorted() {
		// N.B. When computing byte size, we need to include the overhead for
		// encoding as protobuf to send to the application.
		gas := totalGas + w.gasWanted
		size := totalBytes + types.ComputeProtoSizeForTxs([]types.Tx{w.tx})
		if (maxGas >= 0 && gas > maxGas) || (maxBytes >= 0 && size > maxBytes) {
			break
		}
		// A sidecar has an entry for every transaction, empty ones included.
		sidecar := sidecarBytes + types.WitnessEntrySize(w.witness)
		withWitness := hasWitness || len(w.witness) != 0
		// A transaction that overflows the witness budget is skipped, not
		// counted: the mempool admits a witness as large as the whole budget,
		// which would otherwise hold back every transaction after it.
		if maxWitnessBytes >= 0 && withWitness && sidecar > maxWitnessBytes {
			continue
		}
		totalGas, totalBytes, sidecarBytes, hasWitness = gas, size, sidecar, withWitness
		keep = append(keep, w.tx)
		witnesses = append(witnesses, w.witness)
	}
	if !hasWitness {
		return keep, nil
	}
	return keep, witnesses
}

// TxsWaitChan returns a channel that is closed when there is at least one
// transaction available to be gossiped.
func (txmp *TxMempool) TxsWaitChan() <-chan struct{} { return txmp.txs.WaitChan() }

// TxsFront returns the frontmost element of the pending transaction list.
// It will be nil if the mempool is empty.
func (txmp *TxMempool) TxsFront() *clist.CElement { return txmp.txs.Front() }

// ReapMaxTxs returns up to max transactions from the mempool. The results are
// ordered by nonincreasing priority with ties broken by increasing order of
// arrival. Reaping transactions does not remove them from the mempool.
//
// If max < 0, all transactions in the mempool are reaped.
//
// The result may have fewer than max elements (possibly zero) if the mempool
// does not have that many transactions available.
func (txmp *TxMempool) ReapMaxTxs(max int) types.Txs {
	txs, _ := txmp.ReapMaxTxsWithWitnesses(max)
	return txs
}

// ReapMaxTxsWithWitnesses reaps as ReapMaxTxs does, and also returns the
// witness of each transaction, at the same index, empty for none.
func (txmp *TxMempool) ReapMaxTxsWithWitnesses(max int) (types.Txs, [][]byte) {
	var (
		keep      []types.Tx
		witnesses [][]byte
	)
	for _, w := range txmp.allEntriesSorted() {
		if max >= 0 && len(keep) >= max {
			break
		}
		keep = append(keep, w.tx)
		witnesses = append(witnesses, w.witness)
	}
	return keep, witnesses
}

// Update removes all the given transactions from the mempool and the cache,
// records them as committed at blockHeight, whatever their result, and updates
// the current block height. The blockTxs and deliverTxResponses must have the
// same length with each response corresponding to the tx at the same offset.
//
// A non-nil newParams are the consensus parameters in force for the next
// height. When they change the witness rules, Update may clear the cache and
// removes the held pairs that the new rules refuse.
//
// If the configuration enables recheck, Update sends each remaining
// transaction after removing blockTxs to the ABCI CheckTx method.  Any
// transactions marked as invalid during recheck are also removed.
//
// The caller must hold an exclusive mempool lock (by calling txmp.Lock) before
// calling Update.
func (txmp *TxMempool) Update(
	ctx context.Context,
	blockHeight int64,
	blockTxs types.Txs,
	deliverTxResponses []*abci.ExecTxResult,
	newPreFn PreCheckFunc,
	newPostFn PostCheckFunc,
	newParams *types.ConsensusParams,
	recheck bool,
) error {
	// Safety check: Transactions and responses must match in number.
	if len(blockTxs) != len(deliverTxResponses) {
		panic(fmt.Sprintf("mempool: got %d transactions but %d ExecTx responses",
			len(blockTxs), len(deliverTxResponses)))
	}

	if txmp.height != blockHeight {
		txmp.height = blockHeight
		txmp.notifiedTxsAvailable = false
	}

	if newPreFn != nil {
		txmp.preCheck = newPreFn
	}
	if newPostFn != nil {
		txmp.postCheck = newPostFn
	}
	if newParams != nil {
		txmp.updateWitnessRules(*newParams)
	}

	for i, tx := range blockTxs {
		key := tx.Key()
		txmp.committed.Add(key, blockHeight)

		// Add successful committed transactions to the cache (if they are not
		// already present).  Transactions that failed to commit are removed from
		// the cache unless the operator has explicitly requested we keep them.
		if deliverTxResponses[i].Code == abci.CodeTypeOK {
			_ = txmp.cache.Push(tx)
			// A committed transaction is not rejected, whatever CheckTx said
			// before or says in a check that is still in flight.
			txmp.cache.MarkCommitted(tx)
		} else if !txmp.config.KeepInvalidTxsInCache {
			txmp.cache.Remove(tx)
		}

		// Regardless of success, remove the transaction from the mempool.
		_ = txmp.removeTxByKey(key)
	}

	txmp.purgeExpiredTxs(blockHeight)

	// If there any uncommitted transactions left in the mempool, we either
	// initiate re-CheckTx per remaining transaction or notify that remaining
	// transactions are left.
	size := txmp.Size()
	txmp.metrics.Size.Set(float64(size))
	if size > 0 {
		if recheck {
			txmp.recheckTransactions(ctx)
		} else {
			txmp.notifyTxsAvailable()
		}
	}
	return nil
}

// rejectDuplicateSenderLocked checks for an existing pending transaction from
// the same non-empty sender, and if found removes wtx from its cache generation
// and returns a wrapped ErrTxDuplicateSender. The caller must hold txmp.mtx
// (read or write) and must have already passed installRefusal under the same
// lock hold.
func (txmp *TxMempool) rejectDuplicateSenderLocked(wtx *WrappedTx, sender string) error {
	if sender == "" {
		return nil
	}
	elt, ok := txmp.txBySender[sender]
	if !ok {
		return nil
	}
	w := elt.Value.(*WrappedTx)
	txmp.logger.Debug(
		"rejected valid incoming transaction; tx already exists for sender",
		"tx", fmt.Sprintf("%X", w.hash[:]),
		"sender", sender,
	)
	txmp.metrics.RejectedTxs.Add(1)
	txmp.uncache(wtx.tx, wtx.cacheGen)
	return fmt.Errorf("%w: sender %q, pending tx %X", types.ErrTxDuplicateSender, sender, w.hash[:])
}

// addNewTransaction handles the ABCI CheckTx response for the first time a
// transaction is added to the mempool.  A recheck after a block is committed
// goes to handleRecheckResult.
//
// The checks that depend on the consensus parameters in force are repeated
// under the lock that installs the transaction; a pair they refuse is
// discarded without a trace in the cache, and their error is returned. A
// duplicate is discarded; if the application accepted it, the error is
// types.ErrTxInCache, or types.ErrTxAlreadyCommitted if a block committed it
// meanwhile.
//
// If either the application rejected the transaction or a post-check hook is
// defined and rejects the transaction, it is discarded.
//
// If another transaction with the same non-empty sender is already pending,
// this transaction is removed from the cache and types.ErrTxDuplicateSender is
// returned.
//
// Otherwise, if the mempool is full, check for lower-priority transactions
// that can be evicted to make room for the new one. If no such transactions
// exist, this transaction is removed from the cache and types.ErrMempoolIsFull
// is returned; otherwise the selected transactions are evicted.
//
// Finally, the new transaction is added and size stats updated.
//
// Note: due to locking appoach we take, it is possible that meanwhile another thread evicted the same items.
// This means we can put put slightly more items into the mempool, but it has significant performance impact
func (txmp *TxMempool) addNewTransaction(wtx *WrappedTx, checkTxRes *abci.ResponseCheckTx) error {
	var err error
	// RLock here.

	// When the mempool is full, we we don't need a writable lock. RLocking here should add significant
	// performance boost in this case, as threads will not need to wait to obtain writable lock.
	//
	// A disadvantage is that we need to relock RW when we need to evict peers, what introduces race condition
	// when two threads want to evict the same transactions. We choose to manage that race condition to gain some
	// performance.
	txmp.mtx.RLock()
	rlocked := true
	defer func() {
		if rlocked {
			txmp.mtx.RUnlock()
		} else {
			txmp.mtx.Unlock()
		}
	}()

	// A concurrent CheckTx of the same transaction may have inserted it after
	// the check in CheckTx, if the cache dropped it in between, or a block may
	// have committed it.
	if err := txmp.installRefusal(wtx); err != nil {
		if checkTxRes.Code != abci.CodeTypeOK && errors.Is(err, types.ErrTxInCache) {
			// The caller has the application's refusal; the copy is dropped.
			return nil
		}
		return err
	}

	if txmp.postCheck != nil {
		err = txmp.postCheck(wtx.tx, checkTxRes)
	}

	if err != nil || checkTxRes.Code != abci.CodeTypeOK {
		txmp.logger.Info(
			"rejected bad transaction",
			"priority", wtx.Priority(),
			"tx", fmt.Sprintf("%X", wtx.hash),
			"peer_id", wtx.peers,
			"code", checkTxRes.Code,
			"post_check_err", err,
		)

		txmp.metrics.FailedTxs.Add(1)

		// Remove the invalid transaction from the cache, unless the operator has
		// instructed us to keep invalid transactions. A cache cleared since
		// CheckTx started holds only entries of later copies.
		if wtx.cacheGen != txmp.cacheGen {
			txmp.logger.Debug("left the cache cleared during CheckTx untouched",
				"tx", tmstrings.LazySprintf("%X", wtx.hash))
		} else if !txmp.config.KeepInvalidTxsInCache {
			txmp.cache.Remove(wtx.tx)
		} else if checkTxRes.Code != abci.CodeTypeOK {
			txmp.cache.SetRejection(wtx.tx, checkTxRes)
		}

		if err != nil {
			return err
		}
		// TODO(creachadair): Report an error for an invalid transaction.
		// This is an API change, unfortunately, but should be made safe if it isn't.
		// fmt.Errorf("invalid transaction: ABCI response code %d", checkTxRes.Code)
		return nil
	}

	priority := checkTxRes.Priority
	sender := checkTxRes.Sender

	// Disallow multiple concurrent transactions from the same sender assigned
	// by the ABCI application. As a special case, an empty sender is not
	// restricted.
	if err := txmp.rejectDuplicateSenderLocked(wtx, sender); err != nil {
		return err
	}

	// upgradeToWriteLock transitions from the read lock to the exclusive write
	// lock and repeats install-time and sender checks before any mutation
	// (eviction or insertion) because RUnlock -> Lock is not atomic.
	upgradeToWriteLock := func() error {
		hook := txmp.beforeWriteLockHook
		txmp.mtx.RUnlock()
		if hook != nil {
			hook()
		}
		txmp.mtx.Lock()
		rlocked = false
		if err := txmp.installRefusal(wtx); err != nil {
			return err
		}
		return txmp.rejectDuplicateSenderLocked(wtx, sender)
	}

	// At this point the application has ruled the transaction valid, but the
	// mempool might be full. If so, find the lowest-priority items with lower
	// priority than the application assigned to this new one, and evict as many
	// of them as necessary to make room for tx. If no such items exist, we
	// discard tx.

	txmp.logger.Debug("addNewTransaction canAddTx")
	if err := txmp.canAddTx(wtx); err != nil {
		txmp.logger.Debug("addNewTransaction findVictims", "err", err)

		var victims []*clist.CElement // eligible transactions for eviction
		var victimBytes int64         // total size of victims
		for cur := txmp.txs.Front(); cur != nil; cur = cur.Next() {
			cw := cur.Value.(*WrappedTx)
			if cw.priority < priority {
				victims = append(victims, cur)
				victimBytes += cw.Size()
			}
		}

		haveSpace := victimBytes >= wtx.Size()
		if haveSpace {
			// Sort lowest priority items first so they will be evicted first.  Break
			// ties in favor of newer items (to maintain FIFO semantics in a group).
			sort.Slice(victims, func(i, j int) bool {
				iw := victims[i].Value.(*WrappedTx)
				jw := victims[j].Value.(*WrappedTx)
				if iw.Priority() == jw.Priority() {
					return iw.timestamp.After(jw.timestamp)
				}
				return iw.Priority() < jw.Priority()
			})

			// Upgrade to the write lock and re-verify install rules and sender
			// before evicting any victims.
			if conflictErr := upgradeToWriteLock(); conflictErr != nil {
				return conflictErr
			}

			txmp.logger.Debug("evicting lower-priority transactions",
				"new_tx", tmstrings.LazySprintf("%X", wtx.hash),
				"new_priority", priority)

			haveSpace = txmp.evict(wtx.Size(), victims)

			if !haveSpace {
				txmp.logger.Debug("unexpected mempool eviction failure - possibly concurrent eviction happened")
			}
		}

		// If there are no suitable eviction candidates, or the total size of
		// those candidates is not enough to make room for the new transaction,
		// drop the new one.
		if !haveSpace {
			txmp.uncache(wtx.tx, wtx.cacheGen)
			txmp.logger.Debug(
				"rejected valid incoming transaction; mempool is full",
				"tx", fmt.Sprintf("%X", wtx.hash[:]),
				"err", err.Error(),
			)
			txmp.metrics.RejectedTxs.Add(1)
			return err
		}
	}

	wtx.SetGasWanted(checkTxRes.GasWanted)
	wtx.SetPriority(priority)
	wtx.SetSender(sender)

	// Ensure we have the exclusive write lock and re-verify install rules and
	// sender before inserting.
	if rlocked {
		if conflictErr := upgradeToWriteLock(); conflictErr != nil {
			return conflictErr
		}
	}

	txmp.insertTx(wtx)

	txmp.metrics.TxSizeBytes.Observe(float64(wtx.Size()))
	txmp.metrics.Size.Set(float64(txmp.Size()))
	txmp.logger.Debug(
		"inserted new valid transaction",
		"priority", wtx.Priority(),
		"tx", tmstrings.LazySprintf("%X", wtx.hash),
		"height", txmp.height,
		"num_txs", txmp.Size(),
	)

	txmp.notifyTxsAvailable()

	return nil
}

// Remove victims from the mempool until we fee up to <size> bytes
// Returns true when enough victims were removed.
//
// Caller should hold writable lock
func (txmp *TxMempool) evict(size int64, victims []*clist.CElement) bool {
	var evictedBytes int64
	for _, vic := range victims {
		w := vic.Value.(*WrappedTx)

		if vic.Removed() {
			// Race condition - some other thread already removed this item
			// We handle it by just skipping this tx
			continue
		}

		txmp.logger.Debug(
			"evicted valid existing transaction; mempool full",
			"old_tx", tmstrings.LazySprintf("%X", w.hash),
			"old_priority", w.priority,
		)
		txmp.removeTxByElement(vic)
		txmp.cache.Remove(w.tx)
		txmp.metrics.EvictedTxs.Add(1)

		// We may not need to evict all the eligible transactions.  Bail out
		// early if we have made enough room.
		evictedBytes += w.Size()
		if evictedBytes >= size {
			return true
		}
	}

	return false
}

// installRefusal returns why wtx must not be inserted, or nil: it was
// committed while it was checked; the mempool already holds it, in which case
// wtx's senders are recorded on the held copy; or the consensus parameters or
// pre-check filter in force refuse the pair, which then leaves no trace in the
// cache. The caller must hold txmp.mtx.
func (txmp *TxMempool) installRefusal(wtx *WrappedTx) error {
	key := wtx.tx.Key()
	if height, ok := txmp.committed.Height(key); ok {
		txmp.logger.Debug("dropped transaction committed while it was checked",
			"tx", tmstrings.LazySprintf("%X", wtx.hash))
		return types.ErrTxAlreadyCommitted{Height: height}
	}
	if elt, ok := txmp.txByKey[key]; ok {
		held := elt.Value.(*WrappedTx)
		for peer := range wtx.peers {
			held.SetPeer(peer)
		}
		txmp.logger.Debug("dropped transaction already in the mempool",
			"tx", tmstrings.LazySprintf("%X", wtx.hash))
		return types.ErrTxInCache
	}
	if err := txmp.checkWitness(wtx.tx, wtx.witness); err != nil {
		txmp.uncache(wtx.tx, wtx.cacheGen)
		txmp.logger.Debug("dropped transaction refused by the witness rules in force",
			"tx", tmstrings.LazySprintf("%X", wtx.hash), "err", err)
		return err
	}
	if txmp.preCheck != nil {
		if err := txmp.preCheck(wtx.tx); err != nil {
			txmp.uncache(wtx.tx, wtx.cacheGen)
			txmp.logger.Debug("dropped transaction refused by the pre-check filter in force",
				"tx", tmstrings.LazySprintf("%X", wtx.hash), "err", err)
			return types.ErrPreCheck{Reason: err}
		}
	}
	return nil
}

func (txmp *TxMempool) insertTx(wtx *WrappedTx) {
	elt := txmp.txs.PushBack(wtx)
	txmp.txByKey[wtx.tx.Key()] = elt
	if s := wtx.Sender(); s != "" {
		txmp.txBySender[s] = elt
	}

	atomic.AddInt64(&txmp.txsBytes, wtx.Size())
}

// handleRecheckResult handles the responses from ABCI CheckTx calls issued
// during the recheck phase of a block Update.  It removes any transactions
// invalidated by the application.
//
// This method is NOT executed for the initial CheckTx on a new transaction;
// that case is handled by addNewTransaction instead.
func (txmp *TxMempool) handleRecheckResult(wtx *WrappedTx, checkTxRes *abci.ResponseCheckTx) {
	txmp.metrics.RecheckTimes.Add(1)
	txmp.mtx.Lock()
	defer txmp.mtx.Unlock()

	// The rechecked copy may have left the mempool during the recheck (evicted,
	// or flushed and replaced by a later copy whose cache entry it must not
	// touch).
	elt, ok := txmp.txByKey[wtx.tx.Key()]
	if !ok || elt.Value.(*WrappedTx) != wtx {
		return
	}

	// If a postcheck hook is defined, call it before checking the result.
	var err error
	if txmp.postCheck != nil {
		err = txmp.postCheck(wtx.tx, checkTxRes)
	}

	if checkTxRes.Code == abci.CodeTypeOK && err == nil {
		wtx.SetPriority(checkTxRes.Priority)
		return // N.B. Size of mempool did not change
	}

	txmp.logger.Debug(
		"existing transaction no longer valid; failed re-CheckTx callback",
		"priority", wtx.Priority(),
		"tx", fmt.Sprintf("%X", wtx.hash),
		"err", err,
		"code", checkTxRes.Code,
	)
	txmp.removeTxByElement(elt)
	txmp.metrics.FailedTxs.Add(1)
	if !txmp.config.KeepInvalidTxsInCache {
		txmp.cache.Remove(wtx.tx)
	} else if checkTxRes.Code != abci.CodeTypeOK {
		txmp.cache.SetRejection(wtx.tx, checkTxRes)
	}
	txmp.metrics.Size.Set(float64(txmp.Size()))
}

// recheckTransactions initiates re-CheckTx ABCI calls for all the transactions
// currently in the mempool. It reports the number of recheck calls that were
// successfully initiated.
//
// Precondition: The mempool is not empty.
// The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) recheckTransactions(ctx context.Context) {
	if txmp.rechecksStopped {
		return
	}
	// cancel previous recheck if it is still running
	if txmp.recheckCancel != nil {
		txmp.recheckCancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	txmp.recheckCancel = cancel

	if txmp.Size() == 0 {
		panic("mempool: cannot run recheck on an empty mempool")
	}
	txmp.logger.Debug(
		"executing re-CheckTx for all remaining transactions",
		"num_txs", txmp.Size(),
		"height", txmp.height,
	)

	// Collect transactions currently in the mempool requiring recheck.
	wtxs := make([]*WrappedTx, 0, txmp.txs.Len())
	for e := txmp.txs.Front(); e != nil; e = e.Next() {
		wtxs = append(wtxs, e.Value.(*WrappedTx))
	}

	// Issue CheckTx calls for each remaining transaction, and when all the
	// rechecks are complete signal watchers that transactions may be available.
	txmp.recheckWorkers.Add(1)
	go func() {
		defer txmp.recheckWorkers.Done()
		defer cancel()
		var g errgroup.Group
		g.SetLimit(2 * runtime.NumCPU())

		for _, wtx := range wtxs {
			wtx := wtx
			g.Go(func() error {
				if err := ctx.Err(); err != nil {
					txmp.logger.Trace("recheck txs task canceled", "err", err, "tx", wtx.hash.String())
					return err
				}
				rsp, err := txmp.proxyAppConn.CheckTx(ctx, &abci.RequestCheckTx{
					Tx:      wtx.tx,
					Type:    abci.CheckTxType_Recheck,
					Witness: wtx.witness,
				})
				if err != nil {
					txmp.logger.Error("failed to execute CheckTx during recheck",
						"err", err, "hash", fmt.Sprintf("%x", wtx.hash))
				} else {
					txmp.handleRecheckResult(wtx, rsp)
				}
				return nil
			})
		}
		if err := txmp.proxyAppConn.Flush(ctx); err != nil {
			txmp.logger.Error("failed to flush transactions during recheck", "err", err)
		}

		// When recheck is complete, trigger a notification for more transactions.
		_ = g.Wait()

		txmp.mtx.Lock()
		defer txmp.mtx.Unlock()

		txmp.notifyTxsAvailable()
	}()
}

// canAddTx returns an error if we cannot insert the provided *WrappedTx into
// the mempool due to mempool configured constraints. Otherwise, nil is
// returned and the transaction can be inserted into the mempool.
func (txmp *TxMempool) canAddTx(wtx *WrappedTx) error {
	numTxs := txmp.Size()
	txBytes := txmp.SizeBytes()

	if numTxs >= txmp.config.Size || wtx.Size()+txBytes > txmp.config.MaxTxsBytes {
		return types.ErrMempoolIsFull{
			NumTxs:      numTxs,
			MaxTxs:      txmp.config.Size,
			TxsBytes:    txBytes,
			MaxTxsBytes: txmp.config.MaxTxsBytes,
		}
	}

	return nil
}

// purgeExpiredTxs removes all transactions from the mempool that have exceeded
// their respective height or time-based limits as of the given blockHeight.
// Transactions removed by this operation are not removed from the cache.
//
// The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) purgeExpiredTxs(blockHeight int64) {
	if txmp.config.TTLNumBlocks == 0 && txmp.config.TTLDuration == 0 {
		return // nothing to do
	}

	now := time.Now()
	cur := txmp.txs.Front()
	for cur != nil {
		// N.B. Grab the next element first, since if we remove cur its successor
		// will be invalidated.
		next := cur.Next()

		w := cur.Value.(*WrappedTx)
		if txmp.config.TTLNumBlocks > 0 && (blockHeight-w.height) > txmp.config.TTLNumBlocks {
			txmp.removeTxByElement(cur)
			txmp.cache.Remove(w.tx)
			txmp.metrics.EvictedTxs.Add(1)
		} else if txmp.config.TTLDuration > 0 && now.Sub(w.timestamp) > txmp.config.TTLDuration {
			txmp.removeTxByElement(cur)
			txmp.cache.Remove(w.tx)
			txmp.metrics.EvictedTxs.Add(1)
		}
		cur = next
	}
}

// notifyTxsAvailable triggers a notification that transactions are available in
// the mempool. It is a no-op if the mempool is empty or if a notification has
// already been sent.
//
// No locking is required to call this method.
func (txmp *TxMempool) notifyTxsAvailable() {
	if txmp.Size() == 0 {
		return // nothing to do
	}

	if txmp.txsAvailable != nil && !txmp.notifiedTxsAvailable {
		// channel cap is 1, so this will send once
		txmp.notifiedTxsAvailable = true

		txmp.txsAvailable.Wake()
	}
}
