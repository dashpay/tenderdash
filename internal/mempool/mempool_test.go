package mempool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/abci/example/code"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/libs/log"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	"github.com/dashpay/tenderdash/types"
)

// application extends the KV store application by overriding CheckTx to provide
// transaction priority based on the value in the key/value pair.
type application struct {
	*kvstore.Application
}

type testTx struct {
	tx       types.Tx
	priority int64
}

func (app *application) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	var (
		priority int64
		sender   string
	)

	// infer the priority from the raw transaction value (sender=key=value)
	parts := bytes.Split(req.Tx, []byte("="))
	if len(parts) == 3 {
		v, err := strconv.ParseInt(string(parts[2]), 10, 64)
		if err != nil {
			return &abci.ResponseCheckTx{
				Priority:  priority,
				Code:      100,
				GasWanted: 1,
			}, nil
		}

		priority = v
		sender = string(parts[0])
	} else {
		return &abci.ResponseCheckTx{
			Priority:  priority,
			Code:      101,
			GasWanted: 1,
		}, nil
	}

	return &abci.ResponseCheckTx{
		Priority:  priority,
		Sender:    sender,
		Code:      code.CodeTypeOK,
		GasWanted: 1,
	}, nil
}

func setup(t testing.TB, app abciclient.Client, cacheSize int, options ...TxMempoolOption) *TxMempool {
	t.Helper()

	logger := log.NewNopLogger()

	cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "|"))
	require.NoError(t, err)
	cfg.Mempool.CacheSize = cacheSize

	t.Cleanup(func() { os.RemoveAll(cfg.RootDir) })

	return NewTxMempool(logger.With("test", t.Name()), cfg.Mempool, app, options...)
}

// mustCheckTx invokes txmp.CheckTx for the given transaction and waits until
// its callback has finished executing. It fails t if CheckTx fails.
func mustCheckTx(ctx context.Context, t *testing.T, txmp *TxMempool, spec string) {
	done := make(chan struct{})
	if err := txmp.CheckTx(ctx, []byte(spec), func(*abci.ResponseCheckTx) {
		close(done)
	}, TxInfo{}); err != nil {
		t.Fatalf("CheckTx for %q failed: %v", spec, err)
	}
	<-done
}

func checkTxs(ctx context.Context, t *testing.T, txmp *TxMempool, numTxs int, peerID uint16) []testTx {
	checkTxCallback := func(resp *abci.ResponseCheckTx) {
		require.NotNil(t, resp)
		assert.Equal(t, abci.CodeTypeOK, resp.Code, string(resp.Data))
	}

	txs := make([]testTx, numTxs)
	txInfo := TxInfo{SenderID: peerID}

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	for i := 0; i < numTxs; i++ {
		prefix := make([]byte, 20)
		_, err := rng.Read(prefix)
		require.NoError(t, err)

		priority := int64(rng.Intn(9999-1000) + 1000)

		txs[i] = testTx{
			tx:       []byte(fmt.Sprintf("sender-%d-%d=%X=%d", i, peerID, prefix, priority)),
			priority: priority,
		}
		require.NoError(t, txmp.CheckTx(ctx, txs[i].tx, checkTxCallback, txInfo))
	}

	return txs
}

// reapTxs returns the transactions that ReapMaxTxsWithWitnesses reaps.
func reapTxs(txmp *TxMempool, max int) types.Txs {
	txs, _ := txmp.ReapMaxTxsWithWitnesses(max)
	return txs
}

// GetTxByHash lets tests check for a transaction without inspecting its witness.
func (txmp *TxMempool) GetTxByHash(txHash types.TxKey) types.Tx {
	tx, _ := txmp.GetTxWithWitnessByHash(txHash)
	return tx
}

func convertTex(in []testTx) types.Txs {
	out := make([]types.Tx, len(in))

	for idx := range in {
		out[idx] = in[idx].tx
	}

	return out
}

func TestTxMempool_TxsAvailable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)
	txmp.EnableTxsAvailable()

	ensureNoTxFire := func() {
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-txmp.TxsAvailable():
			require.Fail(t, "unexpected transactions event")
		case <-timer.C:
		}
	}

	ensureTxFire := func() {
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-txmp.TxsAvailable():
		case <-timer.C:
			require.Fail(t, "expected transactions event")
		}
	}

	// ensure no event as we have not executed any transactions yet
	ensureNoTxFire()

	// Execute CheckTx for some transactions and ensure TxsAvailable only fires
	// once.
	txs := checkTxs(ctx, t, txmp, 100, 0)
	ensureTxFire()
	ensureNoTxFire()

	rawTxs := make([]types.Tx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = tx.tx
	}

	responses := make([]*abci.ExecTxResult, len(rawTxs[:50]))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	// commit half the transactions and ensure we fire an event
	txmp.Lock()
	require.NoError(t, txmp.Update(ctx, 1, rawTxs[:50], responses, nil, nil, nil, true))
	txmp.Unlock()
	ensureTxFire()
	ensureNoTxFire()

	// Execute CheckTx for more transactions and ensure we do not fire another
	// event as we're still on the same height (1). Use a distinct peerID so
	// checkTxs generates non-colliding senders while keeping round-0 byte sizes.
	_ = checkTxs(ctx, t, txmp, 100, 1)
	ensureNoTxFire()
}

func TestTxMempool_Size(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)
	txs := checkTxs(ctx, t, txmp, 100, 0)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())

	rawTxs := make([]types.Tx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = tx.tx
	}

	responses := make([]*abci.ExecTxResult, len(rawTxs[:50]))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(ctx, 1, rawTxs[:50], responses, nil, nil, nil, true))
	txmp.Unlock()

	require.Equal(t, len(rawTxs)/2, txmp.Size())
	require.Equal(t, int64(2850), txmp.SizeBytes())
}

func TestTxMempool_Eviction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 1000)
	txmp.config.Size = 5
	txmp.config.MaxTxsBytes = 60
	txExists := func(spec string) bool {
		txmp.Lock()
		defer txmp.Unlock()
		key := types.Tx(spec).Key()
		_, ok := txmp.txByKey[key]
		return ok
	}
	t.Cleanup(client.Wait)

	// A transaction bigger than the mempool should be rejected even when there
	// are slots available.
	var fullErr types.ErrMempoolIsFull
	require.ErrorAs(t, txmp.CheckTx(ctx, []byte("big=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef=1"), nil, TxInfo{}), &fullErr)
	require.Equal(t, 0, txmp.Size())

	// Nearly-fill the mempool with a low-priority transaction, to show that it
	// is evicted even when slots are available for a higher-priority tx.
	const bigTx = "big=0123456789abcdef0123456789abcdef0123456789abcdef01234=2"
	mustCheckTx(ctx, t, txmp, bigTx)
	require.Equal(t, 1, txmp.Size()) // bigTx is the only element
	require.True(t, txExists(bigTx))
	require.Equal(t, int64(len(bigTx)), txmp.SizeBytes())

	// The next transaction should evict bigTx, because it is higher priority
	// but does not fit on size.
	mustCheckTx(ctx, t, txmp, "key1=0000=25")
	require.True(t, txExists("key1=0000=25"))
	require.False(t, txExists(bigTx))
	require.False(t, txmp.cache.Has([]byte(bigTx)))
	require.Equal(t, int64(len("key1=0000=25")), txmp.SizeBytes())

	// Now fill up the rest of the slots with other transactions.
	mustCheckTx(ctx, t, txmp, "key2=0001=5")
	mustCheckTx(ctx, t, txmp, "key3=0002=10")
	mustCheckTx(ctx, t, txmp, "key4=0003=3")
	mustCheckTx(ctx, t, txmp, "key5=0004=3")

	// A new transaction with low priority should be discarded.
	fullErr = types.ErrMempoolIsFull{}
	require.ErrorAs(t, txmp.CheckTx(ctx, []byte("key6=0005=1"), nil, TxInfo{}), &fullErr)
	require.False(t, txExists("key6=0005=1"))

	// A new transaction with higher priority should evict key5, which is the
	// newest of the two transactions with lowest priority.
	mustCheckTx(ctx, t, txmp, "key7=0006=7")
	require.True(t, txExists("key7=0006=7"))  // new transaction added
	require.False(t, txExists("key5=0004=3")) // newest low-priority tx evicted
	require.True(t, txExists("key4=0003=3"))  // older low-priority tx retained

	// Another new transaction evicts the other low-priority element.
	mustCheckTx(ctx, t, txmp, "key8=0007=20")
	require.True(t, txExists("key8=0007=20"))
	require.False(t, txExists("key4=0003=3"))

	// Now the lowest-priority tx is 5, so that should be the next to go.
	mustCheckTx(ctx, t, txmp, "key9=0008=9")
	require.True(t, txExists("key9=0008=9"))
	require.False(t, txExists("k3y2=0001=5"))

	// Add a transaction that requires eviction of multiple lower-priority
	// entries, in order to fit the size of the element.
	mustCheckTx(ctx, t, txmp, "key10=0123456789abcdef=11") // evict 10, 9, 7; keep 25, 20, 11
	require.True(t, txExists("key1=0000=25"))
	require.True(t, txExists("key8=0007=20"))
	require.True(t, txExists("key10=0123456789abcdef=11"))
	require.False(t, txExists("key3=0002=10"))
	require.False(t, txExists("key9=0008=9"))
	require.False(t, txExists("key7=0006=7"))
}

func TestTxMempool_Flush(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)
	txs := checkTxs(ctx, t, txmp, 100, 0)
	require.Equal(t, len(txs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())

	rawTxs := make([]types.Tx, len(txs))
	for i, tx := range txs {
		rawTxs[i] = tx.tx
	}

	responses := make([]*abci.ExecTxResult, len(rawTxs[:50]))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(ctx, 1, rawTxs[:50], responses, nil, nil, nil, true))
	txmp.Unlock()

	txmp.Flush()
	require.Zero(t, txmp.Size())
	require.Equal(t, int64(0), txmp.SizeBytes())
}

func TestTxMempool_ReapMaxBytesMaxGas(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)
	tTxs := checkTxs(ctx, t, txmp, 100, 0) // all txs request 1 gas unit
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())

	txMap := make(map[types.TxKey]testTx)
	priorities := make([]int64, len(tTxs))
	for i, tTx := range tTxs {
		txMap[tTx.tx.Key()] = tTx
		priorities[i] = tTx.priority
	}

	sort.Slice(priorities, func(i, j int) bool {
		// sort by priority, i.e. decreasing order
		return priorities[i] > priorities[j]
	})

	ensurePrioritized := func(reapedTxs types.Txs) {
		reapedPriorities := make([]int64, len(reapedTxs))
		for i, rTx := range reapedTxs {
			reapedPriorities[i] = txMap[rTx.Key()].priority
		}

		require.Equal(t, priorities[:len(reapedPriorities)], reapedPriorities)
	}

	// reap by gas capacity only
	reapedTxs, _ := txmp.ReapMaxBytesMaxGas(-1, 50, -1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())
	require.Len(t, reapedTxs, 50)

	// reap by transaction bytes only
	reapedTxs, _ = txmp.ReapMaxBytesMaxGas(1000, -1, -1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())
	require.GreaterOrEqual(t, len(reapedTxs), 16)

	// Reap by both transaction bytes and gas, where the size yields 31 reaped
	// transactions and the gas limit reaps 25 transactions.
	reapedTxs, _ = txmp.ReapMaxBytesMaxGas(1500, 30, -1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())
	require.Len(t, reapedTxs, 25)
}

func TestTxMempool_ReapMaxTxs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)
	tTxs := checkTxs(ctx, t, txmp, 100, 0)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())

	txMap := make(map[types.TxKey]testTx)
	priorities := make([]int64, len(tTxs))
	for i, tTx := range tTxs {
		txMap[tTx.tx.Key()] = tTx
		priorities[i] = tTx.priority
	}

	sort.Slice(priorities, func(i, j int) bool {
		// sort by priority, i.e. decreasing order
		return priorities[i] > priorities[j]
	})

	ensurePrioritized := func(reapedTxs types.Txs) {
		reapedPriorities := make([]int64, len(reapedTxs))
		for i, rTx := range reapedTxs {
			reapedPriorities[i] = txMap[rTx.Key()].priority
		}

		require.Equal(t, priorities[:len(reapedPriorities)], reapedPriorities)
	}

	// reap all transactions
	reapedTxs := reapTxs(txmp, -1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())
	require.Len(t, reapedTxs, len(tTxs))

	// reap a single transaction
	reapedTxs = reapTxs(txmp, 1)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())
	require.Len(t, reapedTxs, 1)

	// reap half of the transactions
	reapedTxs = reapTxs(txmp, len(tTxs)/2)
	ensurePrioritized(reapedTxs)
	require.Equal(t, len(tTxs), txmp.Size())
	require.Equal(t, int64(5690), txmp.SizeBytes())
	require.Len(t, reapedTxs, len(tTxs)/2)
}

func TestTxMempool_CheckTxExceedsMaxSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)
	txmp := setup(t, client, 0)

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	tx := make([]byte, txmp.config.MaxTxBytes+1)
	_, err := rng.Read(tx)
	require.NoError(t, err)

	require.Error(t, txmp.CheckTx(ctx, tx, nil, TxInfo{SenderID: 0}))

	tx = make([]byte, txmp.config.MaxTxBytes-1)
	_, err = rng.Read(tx)
	require.NoError(t, err)

	require.NoError(t, txmp.CheckTx(ctx, tx, nil, TxInfo{SenderID: 0}))
}

func TestTxMempool_CheckTxSamePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 100)
	peerID := uint16(1)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	prefix := make([]byte, 20)
	_, err := rng.Read(prefix)
	require.NoError(t, err)

	tx := []byte(fmt.Sprintf("sender-0=%X=%d", prefix, 50))

	require.NoError(t, txmp.CheckTx(ctx, tx, nil, TxInfo{SenderID: peerID}))
	require.Error(t, txmp.CheckTx(ctx, tx, nil, TxInfo{SenderID: peerID}))
}

func TestTxMempool_CheckTxSameSender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 100)
	peerID := uint16(1)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	prefix1 := make([]byte, 20)
	_, err := rng.Read(prefix1)
	require.NoError(t, err)

	prefix2 := make([]byte, 20)
	_, err = rng.Read(prefix2)
	require.NoError(t, err)

	tx1 := types.Tx(fmt.Sprintf("sender-0=%X=%d", prefix1, 50))
	tx2 := types.Tx(fmt.Sprintf("sender-0=%X=%d", prefix2, 50))

	var rsp1 *abci.ResponseCheckTx
	require.NoError(t, txmp.CheckTx(ctx, tx1, func(r *abci.ResponseCheckTx) { rsp1 = r }, TxInfo{SenderID: peerID}))
	require.NotNil(t, rsp1)
	require.Equal(t, abci.CodeTypeOK, rsp1.Code)
	require.Equal(t, 1, txmp.Size())

	// Second transaction with different hash from same sender returns
	// ErrTxDuplicateSender, skips the callback, and is removed from the cache.
	cb2Called := false
	err = txmp.CheckTx(ctx, tx2, func(*abci.ResponseCheckTx) { cb2Called = true }, TxInfo{SenderID: peerID})
	require.ErrorIs(t, err, types.ErrTxDuplicateSender)
	tx1Key := tx1.Key()
	require.Contains(t, err.Error(), fmt.Sprintf("pending tx %X", tx1Key[:]))
	require.False(t, cb2Called)
	require.Equal(t, 1, txmp.Size())
	require.False(t, txmp.cache.Has(tx2))

	// Once tx1 commits and leaves the mempool, tx2 can be admitted cleanly.
	txmp.Lock()
	require.NoError(t, txmp.Update(ctx, 1, types.Txs{tx1}, []*abci.ExecTxResult{{Code: abci.CodeTypeOK}}, nil, nil, nil, false))
	txmp.Unlock()
	require.Equal(t, 0, txmp.Size())

	var rsp2 *abci.ResponseCheckTx
	require.NoError(t, txmp.CheckTx(ctx, tx2, func(r *abci.ResponseCheckTx) { rsp2 = r }, TxInfo{SenderID: peerID}))
	require.NotNil(t, rsp2)
	require.Equal(t, abci.CodeTypeOK, rsp2.Code)
	require.Equal(t, 1, txmp.Size())
}

func TestTxMempool_FullMempoolReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 100)
	recLogger := newP2PRecordingLogger()
	txmp.logger = recLogger
	txmp.config.Size = 1

	tx1 := types.Tx("sender-1=key1=10")
	tx2 := types.Tx("sender-2=key2=10")

	var rsp1 *abci.ResponseCheckTx
	require.NoError(t, txmp.CheckTx(ctx, tx1, func(r *abci.ResponseCheckTx) { rsp1 = r }, TxInfo{}))
	require.NotNil(t, rsp1)
	require.Equal(t, abci.CodeTypeOK, rsp1.Code)
	require.Equal(t, 1, txmp.Size())

	cbCalled := false
	err := txmp.CheckTx(ctx, tx2, func(*abci.ResponseCheckTx) { cbCalled = true }, TxInfo{})
	var fullErr types.ErrMempoolIsFull
	require.ErrorAs(t, err, &fullErr)
	require.False(t, cbCalled)
	require.False(t, txmp.cache.Has(tx2))
	require.Equal(t, 1, txmp.Size())
	require.Empty(t, recLogger.entriesByLevel("error"), "full-mempool drop must not log at error level")
	var foundDebug bool
	for _, entry := range recLogger.entriesByLevel("debug") {
		if entry.msg == "rejected valid incoming transaction; mempool is full" {
			foundDebug = true
			break
		}
	}
	require.True(t, foundDebug, "expected debug log for full-mempool drop")
}

func TestTxMempool_CallbackOnlyAfterInsertion(t *testing.T) {
	t.Run("inserted tx is already in pool when cb runs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
		require.NoError(t, client.Start(ctx))
		t.Cleanup(client.Wait)

		txmp := setup(t, client, 100)
		tx := types.Tx("alice=key1=10")

		var sawInPool bool
		var gotCode uint32
		cbCalled := false
		err := txmp.CheckTx(ctx, tx, func(r *abci.ResponseCheckTx) {
			cbCalled = true
			gotCode = r.Code
			sawInPool = txmp.GetTxByHash(tx.Key()) != nil && txmp.Size() == 1
		}, TxInfo{})
		require.NoError(t, err)
		require.True(t, cbCalled)
		require.Equal(t, abci.CodeTypeOK, gotCode)
		require.True(t, sawInPool)
	})

	t.Run("post-check error does not invoke cb", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
		require.NoError(t, client.Start(ctx))
		t.Cleanup(client.Wait)

		postErr := errors.New("post-check failed")
		txmp := setup(t, client, 100, WithPostCheck(func(types.Tx, *abci.ResponseCheckTx) error {
			return postErr
		}))

		cbCalled := false
		err := txmp.CheckTx(ctx, types.Tx("alice=key1=10"), func(*abci.ResponseCheckTx) { cbCalled = true }, TxInfo{})
		require.ErrorIs(t, err, postErr)
		require.False(t, cbCalled)
		require.Equal(t, 0, txmp.Size())
	})
}

func TestTxMempool_ConcurrentSameSender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 1000)

	const (
		goroutines = 64
		rounds     = 200
		sender     = "contended-sender"
	)

	for round := 0; round < rounds; round++ {
		txmp.Flush()

		txs := make([]types.Tx, goroutines)
		errs := make([]error, goroutines)
		cbCounts := make([]int32, goroutines)
		for i := 0; i < goroutines; i++ {
			txs[i] = types.Tx(fmt.Sprintf("%s=r%d-g%d=10", sender, round, i))
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for i := 0; i < goroutines; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				errs[idx] = txmp.CheckTx(ctx, txs[idx], func(r *abci.ResponseCheckTx) {
					if r != nil && r.Code == abci.CodeTypeOK {
						atomic.AddInt32(&cbCounts[idx], 1)
					}
				}, TxInfo{SenderID: uint16(idx + 1)})
			}()
		}
		close(start)
		wg.Wait()

		winnerIdx := -1
		dupCount := 0
		for i := 0; i < goroutines; i++ {
			if errs[i] == nil {
				require.Equal(t, -1, winnerIdx, "round %d: more than one winner", round)
				winnerIdx = i
				require.Equal(t, int32(1), cbCounts[i], "round %d: winner callback count", round)
			} else {
				require.ErrorIs(t, errs[i], types.ErrTxDuplicateSender, "round %d goroutine %d", round, i)
				require.Equal(t, int32(0), cbCounts[i], "round %d: loser callback invoked", round)
				dupCount++
			}
		}
		require.NotEqual(t, -1, winnerIdx, "round %d: expected one winner", round)
		require.Equal(t, goroutines-1, dupCount, "round %d: duplicate count", round)
		require.Equal(t, 1, txmp.Size(), "round %d: pool size", round)

		winnerTx := txs[winnerIdx]
		txmp.Lock()
		bySender, okSender := txmp.txBySender[sender]
		byKey, okKey := txmp.txByKey[winnerTx.Key()]
		txmp.Unlock()
		require.True(t, okSender, "round %d: sender index missing", round)
		require.True(t, okKey, "round %d: key index missing", round)
		require.Same(t, bySender, byKey, "round %d: sender and key index mismatch", round)

		require.True(t, txmp.cache.Has(winnerTx), "round %d: winner missing from cache", round)
		for i := 0; i < goroutines; i++ {
			if i == winnerIdx {
				continue
			}
			require.False(t, txmp.cache.Has(txs[i]), "round %d: loser %d leaked into cache", round, i)
		}
	}
}

func TestTxMempool_SenderConflictFoundUnderWriteLock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 100)
	txmp.config.Size = 1

	victimTx := types.Tx("victim=0000000000000000=1")
	require.NoError(t, txmp.CheckTx(ctx, victimTx, nil, TxInfo{}))
	require.Equal(t, 1, txmp.Size())

	racingTx := types.Tx("alice=race=5")
	incomingTx := types.Tx("alice=new=10")
	require.GreaterOrEqual(t, len(victimTx), len(incomingTx))

	hookRan := false
	txmp.beforeWriteLockHook = func() {
		hookRan = true
		txmp.beforeWriteLockHook = nil
		txmp.Lock()
		defer txmp.Unlock()
		txmp.cache.Push(racingTx)
		txmp.insertTx(&WrappedTx{
			tx:        racingTx,
			hash:      racingTx.Key(),
			height:    txmp.height,
			timestamp: time.Now().UTC(),
			gasWanted: 1,
			priority:  5,
			sender:    "alice",
		})
	}

	cbCalled := false
	err := txmp.CheckTx(ctx, incomingTx, func(*abci.ResponseCheckTx) { cbCalled = true }, TxInfo{})
	require.True(t, hookRan)
	require.ErrorIs(t, err, types.ErrTxDuplicateSender)
	require.False(t, cbCalled)
	require.NotNil(t, txmp.GetTxByHash(victimTx.Key()), "victim must not be evicted when sender conflict is detected under write lock")
	require.NotNil(t, txmp.GetTxByHash(racingTx.Key()))
	require.Nil(t, txmp.GetTxByHash(incomingTx.Key()))
	require.False(t, txmp.cache.Has(incomingTx))
}

func TestTxMempool_ConcurrentTxs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 100)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	checkTxDone := make(chan struct{})

	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		for i := 0; i < 20; i++ {
			_ = checkTxs(ctx, t, txmp, 100, uint16(i))
			dur := rng.Intn(1000-500) + 500
			time.Sleep(time.Duration(dur) * time.Millisecond)
		}

		wg.Done()
		close(checkTxDone)
	}()

	wg.Add(1)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		defer wg.Done()

		var height int64 = 1

		for range ticker.C {
			reapedTxs := reapTxs(txmp, 200)
			if len(reapedTxs) > 0 {
				responses := make([]*abci.ExecTxResult, len(reapedTxs))
				for i := 0; i < len(responses); i++ {
					var code uint32

					if i%10 == 0 {
						code = 100
					} else {
						code = abci.CodeTypeOK
					}

					responses[i] = &abci.ExecTxResult{Code: code}
				}

				txmp.Lock()
				require.NoError(t, txmp.Update(ctx, height, reapedTxs, responses, nil, nil, nil, true))
				txmp.Unlock()

				height++
			} else {
				// only return once we know we finished the CheckTx loop
				select {
				case <-checkTxDone:
					return
				default:
				}
			}
		}
	}()

	wg.Wait()
	require.Zero(t, txmp.Size())
	require.Zero(t, txmp.SizeBytes())
}

func TestTxMempool_ExpiredTxs_NumBlocks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 500)
	txmp.height = 100
	txmp.config.TTLNumBlocks = 10

	tTxs := checkTxs(ctx, t, txmp, 100, 0)
	require.Equal(t, len(tTxs), txmp.Size())

	// reap 5 txs at the next height -- no txs should expire
	reapedTxs := reapTxs(txmp, 5)
	responses := make([]*abci.ExecTxResult, len(reapedTxs))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(ctx, txmp.height+1, reapedTxs, responses, nil, nil, nil, true))
	txmp.Unlock()

	require.Equal(t, 95, txmp.Size())

	// check more txs at height 101
	_ = checkTxs(ctx, t, txmp, 50, 1)
	require.Equal(t, 145, txmp.Size())

	// Reap 5 txs at a height that would expire all the transactions from before
	// the previous Update (height 100).
	//
	// NOTE: When we reap txs below, we do not know if we're picking txs from the
	// initial CheckTx calls or from the second round of CheckTx calls. Thus, we
	// cannot guarantee that all 95 txs are remaining that should be expired and
	// removed. However, we do know that that at most 95 txs can be expired and
	// removed.
	reapedTxs = reapTxs(txmp, 5)
	responses = make([]*abci.ExecTxResult, len(reapedTxs))
	for i := 0; i < len(responses); i++ {
		responses[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}

	txmp.Lock()
	require.NoError(t, txmp.Update(ctx, txmp.height+10, reapedTxs, responses, nil, nil, nil, true))
	txmp.Unlock()

	require.GreaterOrEqual(t, txmp.Size(), 45)
}

func TestTxMempool_CheckTxPostCheckError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "error",
			err:  errors.New("test error"),
		},
		{
			name: "no error",
			err:  nil,
		},
	}
	for _, tc := range cases {
		testCase := tc
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
			if err := client.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Wait)

			postCheckFn := func(_ types.Tx, _ *abci.ResponseCheckTx) error {
				return testCase.err
			}
			txmp := setup(t, client, 0, WithPostCheck(postCheckFn))
			rng := rand.New(rand.NewSource(time.Now().UnixNano()))
			tx := make([]byte, txmp.config.MaxTxBytes-1)
			_, err := rng.Read(tx)
			require.NoError(t, err)

			callbackCalled := false
			callback := func(res *abci.ResponseCheckTx) {
				callbackCalled = true
				require.NoError(t, txmp.postCheck(tx, res))
			}
			if testCase.err == nil {
				require.NoError(t, txmp.CheckTx(ctx, tx, callback, TxInfo{SenderID: 0}))
				require.True(t, callbackCalled)
			} else {
				err = txmp.CheckTx(ctx, tx, callback, TxInfo{SenderID: 0})
				require.EqualError(t, err, "test error")
				require.False(t, callbackCalled)
			}
		})
	}
}

// TestTxMempool_OneRecheckTxAtTime checks if previous recheckTransactions task is canceled when another one is started.
//
// Given mempool with some transactions AND app that processes CheckTX very slowly,
// when we call recheckTransactions() twice,
// then first recheckTransactions task is canceled and second one starts from the beginning.
func TestTxMempool_OneRecheckTxAtTime(t *testing.T) {
	// SETUP
	t.Cleanup(leaktest.Check(t))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewTestingLogger(t)

	// num of parallel tasks started in recheckTransactions; this is how many
	// txs will be processed as a minimum
	numRecheckTasks := 2 * runtime.NumCPU()
	numTxs := 3 * numRecheckTasks

	app := mocks.NewApplication(t)
	var (
		checkTxCounter   atomic.Uint32
		recheckTxBlocker sync.Mutex
	)
	// app will wait on recheckTxBlocker until we unblock it
	app.On("CheckTx", mock.Anything, mock.Anything).Return(&abci.ResponseCheckTx{
		Priority: 1,
		Code:     abci.CodeTypeOK}, nil).
		Run(func(_ mock.Arguments) {
			// increase counter before locking, so we can check if it was called
			checkTxCounter.Add(1)
			recheckTxBlocker.Lock()
			defer recheckTxBlocker.Unlock()
		})

	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	cfg := config.TestConfig()
	mp := NewTxMempool(logger, cfg.Mempool, client)
	// add some txs to mempool
	for i := 0; i < numTxs; i++ {
		err := mp.addNewTransaction(randomTx(), &abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1, Priority: int64(i + 1)})
		require.NoError(t, err)
	}

	// TEST

	// block checkTx until we unblock it
	recheckTxBlocker.Lock()
	// start recheckTransactions in the background; it should process exactly one tx per recheck task
	mp.recheckTransactions(ctx)
	assert.Eventually(t,
		func() bool { return checkTxCounter.Load() == uint32(numRecheckTasks) },
		200*time.Millisecond, 10*time.Millisecond,
		"1st run: processed %d txs, expected %d", checkTxCounter.Load(), numRecheckTasks)

	// another recheck should cancel the first run and start from the beginning , but pending checkTx ops should finish
	mp.recheckTransactions(ctx)
	// unlock the app; this should finish all started rechecks, but not continue with rechecks from 1st run
	recheckTxBlocker.Unlock()
	// Ensure that all goroutines/tasks have finished
	assert.Eventually(t, func() bool { return uint32(numRecheckTasks+numTxs) == checkTxCounter.Load() },
		200*time.Millisecond, 10*time.Millisecond,
		"num of txs mismatch: got %d, expected %d", checkTxCounter.Load(), numRecheckTasks+numTxs)

	// let's give it some more time and ensure we don't process any further txs
	if !testing.Short() {
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, uint32(numRecheckTasks+numTxs), checkTxCounter.Load())
	}
}

func randomTx() *WrappedTx {
	tx := tmrand.Bytes(10)
	return &WrappedTx{
		tx:        tx,
		height:    1,
		timestamp: time.Now(),
		gasWanted: 1,
		priority:  1,
		peers:     map[uint16]bool{},
	}
}

func mustKvStore(t *testing.T, opts ...kvstore.OptFunc) *kvstore.Application {
	opts = append(opts, kvstore.WithLogger(log.NewTestingLogger(t).With("module", "kvstore")))
	app, err := kvstore.NewMemoryApp(opts...)
	require.NoError(t, err)
	return app
}

func TestTxMempool_GetTxByHash(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)
	txs := checkTxs(ctx, t, txmp, 5, 0)

	present := txs[0].tx
	var absent types.Tx = []byte("missing-sender=missing-key=42")

	testCases := []struct {
		name string
		tx   types.Tx
		want types.Tx
	}{
		{"present", present, present},
		{"absent", absent, nil},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := txmp.GetTxByHash(tc.tx.Key())
			require.Equal(t, tc.want, got)
		})
	}
}

// TestTxMempool_GetTxByHashConcurrent exercises GetTxByHash against concurrent
// writers (CheckTx inserts, RemoveTxByKey deletes) to assert the read is
// synchronized. It is meaningful only under the race detector (go test -race).
func TestTxMempool_GetTxByHashConcurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 0)

	const (
		writers      = 4
		readers      = 4
		txsPerWriter = 50
	)

	var (
		writersWG sync.WaitGroup
		readersWG sync.WaitGroup
		stop      atomic.Bool
		keys      sync.Map // types.TxKey -> struct{}: keys that have been inserted
	)

	for w := 0; w < writers; w++ {
		writersWG.Add(1)
		go func(peerID uint16) {
			defer writersWG.Done()
			for _, tx := range checkTxs(ctx, t, txmp, txsPerWriter, peerID) {
				key := tx.tx.Key()
				keys.Store(key, struct{}{})
				_ = txmp.RemoveTxByKey(key)
			}
		}(uint16(w))
	}

	for r := 0; r < readers; r++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for !stop.Load() {
				keys.Range(func(k, _ any) bool {
					txmp.GetTxByHash(k.(types.TxKey))
					return true
				})
			}
		}()
	}

	writersWG.Wait()
	stop.Store(true)
	readersWG.Wait()
}

// TestTxMempool_ResubmitHeldTxAfterCacheEviction checks that a transaction still
// held in the mempool is not added a second time once other traffic has
// evicted it from the LRU cache.
func TestTxMempool_ResubmitHeldTxAfterCacheEviction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	// The test application assigns no sender to a transaction with an empty
	// key, so the per-sender limit does not reject the resubmission.
	txA := types.Tx("=A=50")
	txB := types.Tx("=B=40")
	txC := types.Tx("=C=10")

	checkTx := func(t *testing.T, txmp *TxMempool, tx types.Tx, peer uint16) {
		t.Helper()
		var rsp *abci.ResponseCheckTx
		require.NoError(t, txmp.CheckTx(ctx, tx, func(r *abci.ResponseCheckTx) { rsp = r }, TxInfo{SenderID: peer}))
		require.NotNil(t, rsp)
		require.Equal(t, abci.CodeTypeOK, rsp.Code)
	}

	t.Run("held once and removed on commit", func(t *testing.T) {
		txmp := setup(t, client, 1)
		checkTx(t, txmp, txA, 1)
		checkTx(t, txmp, txB, 1) // evicts txA from the one-entry cache

		require.ErrorIs(t, txmp.CheckTx(ctx, txA, nil, TxInfo{SenderID: 2}), types.ErrTxInCache)

		require.Equal(t, 2, txmp.Size())
		require.Equal(t, int64(len(txA)+len(txB)), txmp.SizeBytes())
		require.ElementsMatch(t, types.Txs{txA, txB}, reapTxs(txmp, -1))
		require.True(t, txmp.txByKey[txA.Key()].Value.(*WrappedTx).HasPeer(2),
			"the resubmitting peer is recorded as a sender of the held transaction")

		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 1, types.Txs{txA},
			[]*abci.ExecTxResult{{Code: abci.CodeTypeOK}}, nil, nil, nil, false))
		txmp.Unlock()

		require.Equal(t, 1, txmp.Size())
		require.Equal(t, int64(len(txB)), txmp.SizeBytes())
		require.Equal(t, types.Txs{txB}, reapTxs(txmp, -1))
	})

	t.Run("full mempool evicts nothing for the resubmission", func(t *testing.T) {
		txmp := setup(t, client, 1)
		txmp.config.Size = 2
		checkTx(t, txmp, txA, 1)
		checkTx(t, txmp, txC, 1) // evicts txA from the one-entry cache; mempool is full

		require.ErrorIs(t, txmp.CheckTx(ctx, txA, nil, TxInfo{SenderID: 2}), types.ErrTxInCache)

		require.Equal(t, 2, txmp.Size())
		require.ElementsMatch(t, types.Txs{txA, txC}, reapTxs(txmp, -1))
	})

	// Two CheckTx calls for the same transaction can both reach the
	// application if the cache drops it while the first call is in flight.
	t.Run("two in-flight checks insert once", func(t *testing.T) {
		txmp := setup(t, client, 1)
		txmp.config.Size = 2
		add := func(tx types.Tx, priority int64, peer uint16) error {
			wtx := &WrappedTx{tx: tx, hash: tx.Key(), timestamp: time.Now().UTC()}
			wtx.SetPeer(peer)
			rsp := &abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1, Priority: priority}
			return txmp.addNewTransaction(wtx, rsp)
		}
		require.NoError(t, add(txC, 10, 1))
		require.NoError(t, add(txA, 50, 1))
		// the full mempool must not evict txC for this copy
		require.ErrorIs(t, add(txA, 50, 2), types.ErrTxInCache)

		require.Equal(t, 2, txmp.Size())
		require.Equal(t, int64(len(txA)+len(txC)), txmp.SizeBytes())
		require.ElementsMatch(t, types.Txs{txA, txC}, reapTxs(txmp, -1))
		require.True(t, txmp.txByKey[txA.Key()].Value.(*WrappedTx).HasPeer(2))
	})
}

// Simultaneous responses for the same transaction insert one copy and, in a
// full mempool, evict room for one copy only.
func TestTxMempool_SimultaneousDuplicateResponses(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	const size = 20
	held := types.Tx("=XX=50")
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			for iter := 0; iter < 300; iter++ {
				txmp := setup(t, client, 0)
				txmp.config.Size = size
				want := 1
				if full {
					want = size
					for i := 0; i < size; i++ {
						v := types.Tx(fmt.Sprintf("=%03d=1", i))
						require.NoError(t, txmp.addNewTransaction(&WrappedTx{tx: v, hash: v.Key(), timestamp: time.Now().UTC()},
							&abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1, Priority: 1}))
					}
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				var inserted atomic.Int32
				for peer := uint16(1); peer <= 8; peer++ {
					wtx := &WrappedTx{tx: held, hash: held.Key(), timestamp: time.Now().UTC()}
					wtx.SetPeer(peer)
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						err := txmp.addNewTransaction(wtx,
							&abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1, Priority: 50})
						if err == nil {
							inserted.Add(1)
						} else {
							assert.ErrorIs(t, err, types.ErrTxInCache)
						}
					}()
				}
				close(start)
				wg.Wait()

				require.Equal(t, int32(1), inserted.Load(), "iteration %d", iter)

				require.NotNil(t, txmp.GetTxByHash(held.Key()))
				require.Equal(t, want, txmp.Size(), "iteration %d", iter)
				require.Equal(t, txmp.txs.Len(), len(txmp.txByKey), "iteration %d", iter)
			}
		})
	}
}

// A late duplicate of an already-held transaction with a non-empty sender must
// be refused as ErrTxInCache (exact-hash precedence), not ErrTxDuplicateSender,
// and must keep the held transaction in the seen cache.
func TestTxMempool_LateExactDuplicateWithSenderPrecedesDuplicateSender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := abciclient.NewLocalClient(log.NewNopLogger(), &application{Application: mustKvStore(t)})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 10)
	held := types.Tx("alice=XX=50")
	txmp.cache.Push(held)

	add := func(peer uint16) error {
		wtx := &WrappedTx{tx: held, hash: held.Key(), timestamp: time.Now().UTC()}
		wtx.SetPeer(peer)
		return txmp.addNewTransaction(wtx, &abci.ResponseCheckTx{
			Code:      abci.CodeTypeOK,
			GasWanted: 1,
			Priority:  50,
			Sender:    "alice",
		})
	}

	require.NoError(t, add(1))
	err := add(2)
	require.ErrorIs(t, err, types.ErrTxInCache)
	require.NotErrorIs(t, err, types.ErrTxDuplicateSender)
	require.True(t, txmp.cache.Has(held), "late duplicate must not evict the held transaction from the seen cache")
	require.Equal(t, 1, txmp.Size())
}
