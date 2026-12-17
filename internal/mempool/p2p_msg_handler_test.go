package mempool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	abcitypes "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/p2p"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	"github.com/dashpay/tenderdash/libs/log"
	protomem "github.com/dashpay/tenderdash/proto/tendermint/mempool"
	"github.com/dashpay/tenderdash/types"
)

func TestMempoolP2PMessageHandler(t *testing.T) {
	ctx := context.Background()
	logger := log.NewTestingLogger(t)
	cfg := config.DefaultMempoolConfig()
	peerID1 := types.NodeID("peer1")
	ids := NewMempoolIDs()
	ids.ReserveForPeer(peerID1)
	tx := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 0}
	mockTxChecker := newMockTxChecker(t)
	testCases := []struct {
		mockFn   func()
		envelope p2p.Envelope
		wantErr  string
	}{
		{
			envelope: p2p.Envelope{Message: &protomem.Txs{Txs: [][]byte{}}},
			wantErr:  "empty txs received from peer",
		},
		{
			envelope: p2p.Envelope{
				From:    peerID1,
				Message: &protomem.Txs{Txs: [][]byte{tx}},
			},
			mockFn: func() {
				mockTxChecker.
					On("CheckTx", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Once().
					Return(nil)
			},
		},
		{
			envelope: p2p.Envelope{
				From:    peerID1,
				Message: &protomem.Txs{Txs: [][]byte{tx}},
			},
			mockFn: func() {
				txInfoArg := func(txInfo TxInfo) bool {
					return txInfo.SenderNodeID == peerID1
				}
				mockTxChecker.
					On("CheckTx", mock.Anything, types.Tx(tx), mock.Anything, mock.MatchedBy(txInfoArg)).
					Once().
					Return(nil)
			},
		},
	}
	for i, tc := range testCases {
		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			if tc.mockFn != nil {
				tc.mockFn()
			}
			hd := mempoolP2PMessageHandler{
				logger:  logger,
				checker: mockTxChecker,
				ids:     ids,
				config:  cfg,
			}
			err := hd.Handle(ctx, nil, &tc.envelope)
			tmrequire.Error(t, tc.wantErr, err)
		})
	}
}

type txChecker struct {
	mock.Mock
}

func newMockTxChecker(t *testing.T) *txChecker {
	m := &txChecker{}
	m.Mock.Test(t)
	t.Cleanup(func() { m.AssertExpectations(t) })
	return m
}

func (m *txChecker) CheckTx(ctx context.Context, tx types.Tx, callback func(*abcitypes.ResponseCheckTx), txInfo TxInfo) error {
	ret := m.Called(ctx, tx, callback, txInfo)
	if fn, ok := ret.Get(0).(func(context.Context, types.Tx, func(*abcitypes.ResponseCheckTx), TxInfo) error); ok {
		return fn(ctx, tx, callback, txInfo)
	}
	return ret.Error(0)
}

func TestMempoolP2PMessageHandlerWitnesses(t *testing.T) {
	ctx := context.Background()
	peerID := types.NodeID("peer1")
	ids := NewMempoolIDs()
	ids.ReserveForPeer(peerID)
	tx1, tx2 := types.Tx("tx1"), types.Tx("tx2")
	witness := []byte("witness")

	t.Run("one witness per transaction", func(t *testing.T) {
		checker := newMockTxChecker(t)
		for _, c := range []struct {
			tx      types.Tx
			witness []byte
		}{{tx1, witness}, {tx2, nil}} {
			want := c.witness
			checker.
				On("CheckTx", mock.Anything, c.tx, mock.Anything, mock.MatchedBy(func(txInfo TxInfo) bool {
					return bytes.Equal(txInfo.Witness, want) && txInfo.SenderNodeID == peerID
				})).
				Once().
				Return(nil)
		}
		hd := mempoolP2PMessageHandler{logger: log.NewTestingLogger(t), checker: checker, ids: ids, config: config.DefaultMempoolConfig()}

		err := hd.Handle(ctx, nil, &p2p.Envelope{
			From:    peerID,
			Message: &protomem.Txs{Txs: [][]byte{tx1, tx2}, Witnesses: [][]byte{witness, {}}},
		})
		require.NoError(t, err)
	})

	t.Run("witness count differs from transaction count", func(t *testing.T) {
		checker := newMockTxChecker(t)
		hd := mempoolP2PMessageHandler{logger: log.NewTestingLogger(t), checker: checker, ids: ids, config: config.DefaultMempoolConfig()}

		err := hd.Handle(ctx, nil, &p2p.Envelope{
			From:    peerID,
			Message: &protomem.Txs{Txs: [][]byte{tx1, tx2}, Witnesses: [][]byte{witness}},
		})
		require.ErrorContains(t, err, "witnesses")
		checker.AssertNotCalled(t, "CheckTx", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})
}

type p2pLogEntry struct {
	level   string
	msg     string
	keyVals []interface{}
}

type p2pRecordingLogger struct {
	mtx     *sync.Mutex
	entries *[]p2pLogEntry
}

func newP2PRecordingLogger() *p2pRecordingLogger {
	return &p2pRecordingLogger{
		mtx:     &sync.Mutex{},
		entries: &[]p2pLogEntry{},
	}
}

func (l *p2pRecordingLogger) record(level, msg string, keyVals ...interface{}) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	*l.entries = append(*l.entries, p2pLogEntry{level: level, msg: msg, keyVals: keyVals})
}

func (l *p2pRecordingLogger) Trace(msg string, keyVals ...interface{}) {
	l.record("trace", msg, keyVals...)
}
func (l *p2pRecordingLogger) Debug(msg string, keyVals ...interface{}) {
	l.record("debug", msg, keyVals...)
}
func (l *p2pRecordingLogger) Info(msg string, keyVals ...interface{}) {
	l.record("info", msg, keyVals...)
}
func (l *p2pRecordingLogger) Warn(msg string, keyVals ...interface{}) {
	l.record("warn", msg, keyVals...)
}
func (l *p2pRecordingLogger) Error(msg string, keyVals ...interface{}) {
	l.record("error", msg, keyVals...)
}
func (l *p2pRecordingLogger) With(...interface{}) log.Logger { return l }
func (l *p2pRecordingLogger) Close() error                   { return nil }

func (l *p2pRecordingLogger) entriesByLevel(level string) []p2pLogEntry {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	var out []p2pLogEntry
	for _, e := range *l.entries {
		if e.level == level {
			out = append(out, e)
		}
	}
	return out
}

func TestMempoolP2PMessageHandler_AdmissionErrors(t *testing.T) {
	ctx := context.Background()
	cfg := config.DefaultMempoolConfig()
	peerID := types.NodeID("peer1")
	ids := NewMempoolIDs()
	ids.ReserveForPeer(peerID)
	tx := []byte{1, 2, 3, 4}

	testCases := []struct {
		name           string
		checkErr       error
		wantErrors     int
		wantDropDebug  bool
		wantDroppedVal int
		wantFailedVal  int
	}{
		{
			name:           "duplicate sender is dropped without error log",
			checkErr:       fmt.Errorf("%w: sender %q, pending tx %X", types.ErrTxDuplicateSender, "alice", types.Tx("p").Hash()),
			wantErrors:     0,
			wantDropDebug:  true,
			wantDroppedVal: 1,
			wantFailedVal:  0,
		},
		{
			name:           "mempool full is dropped without error log or duplicate debug log",
			checkErr:       types.ErrMempoolIsFull{NumTxs: 1, MaxTxs: 1, TxsBytes: 10, MaxTxsBytes: 10},
			wantErrors:     0,
			wantDropDebug:  false,
			wantDroppedVal: 1,
			wantFailedVal:  0,
		},
		{
			name:           "gRPC ResourceExhausted is dropped without error log",
			checkErr:       status.Error(codes.ResourceExhausted, "identity nonce cooling down"),
			wantErrors:     0,
			wantDropDebug:  true,
			wantDroppedVal: 1,
			wantFailedVal:  0,
		},
		{
			name:           "unknown error still logs at Error",
			checkErr:       errors.New("unexpected backend error"),
			wantErrors:     1,
			wantDropDebug:  false,
			wantDroppedVal: 0,
			wantFailedVal:  1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logger := newP2PRecordingLogger()
			checker := newMockTxChecker(t)
			checker.On("CheckTx", mock.Anything, types.Tx(tx), mock.Anything, mock.Anything).
				Once().
				Return(tc.checkErr)

			hd := mempoolP2PMessageHandler{
				logger:  logger,
				checker: checker,
				ids:     ids,
				config:  cfg,
			}

			env := &p2p.Envelope{
				From:    peerID,
				Message: &protomem.Txs{Txs: [][]byte{tx}},
			}
			require.NoError(t, hd.Handle(ctx, nil, env))

			assert.Len(t, logger.entriesByLevel("error"), tc.wantErrors)

			debugEntries := logger.entriesByLevel("debug")
			var sawDropDebug bool
			var summaryEntry *p2pLogEntry
			for i := range debugEntries {
				e := &debugEntries[i]
				if e.msg == "tx not added to mempool" {
					sawDropDebug = true
				}
				if e.msg == "processed txs from peer" {
					summaryEntry = e
				}
			}
			assert.Equal(t, tc.wantDropDebug, sawDropDebug)
			require.NotNil(t, summaryEntry)

			kv := make(map[string]interface{})
			for i := 0; i+1 < len(summaryEntry.keyVals); i += 2 {
				if k, ok := summaryEntry.keyVals[i].(string); ok {
					kv[k] = summaryEntry.keyVals[i+1]
				}
			}
			assert.Equal(t, tc.wantDroppedVal, kv["dropped"])
			assert.Equal(t, tc.wantFailedVal, kv["failed"])
		})
	}
}
