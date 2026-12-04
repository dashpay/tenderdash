package rpc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/libs/log"
	rpcmock "github.com/dashpay/tenderdash/rpc/client/mocks"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	rpctypes "github.com/dashpay/tenderdash/rpc/jsonrpc/types"
)

// blockUntilCanceled stands in for an upstream WebSocket send with no writer.
func blockUntilCanceled(args mock.Arguments) {
	<-args.Get(0).(context.Context).Done()
}

// Unsubscribe calls run inside a joined WebSocket session, so they must stop
// when the caller's request context is canceled.
func TestUnsubscribeWSObservesCallerCancellation(t *testing.T) {
	for name, call := range map[string]func(*Client, context.Context) error{
		"unsubscribe": func(c *Client, ctx context.Context) error {
			_, err := c.UnsubscribeWS(ctx, "tm.event = 'NewBlock'")
			return err
		},
		"unsubscribe_all": func(c *Client, ctx context.Context) error {
			_, err := c.UnsubscribeAllWS(ctx)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := rpcmock.NewClient(t)
			next.On("Unsubscribe", mock.Anything, mock.Anything, mock.Anything).
				Run(blockUntilCanceled).Return(context.Canceled).Maybe()
			next.On("UnsubscribeAll", mock.Anything, mock.Anything).
				Run(blockUntilCanceled).Return(context.Canceled).Maybe()
			c := NewClient(log.NewNopLogger(), next, nil)
			ctx, cancel := context.WithCancel(rpctypes.WithCallInfo(context.Background(), &rpctypes.CallInfo{}))
			done := make(chan error, 1)
			go func() { done <- call(c, ctx) }()
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("unsubscribe ignored caller cancellation")
			}
		})
	}
}

func TestUnsubscribeWSWithoutConnection(t *testing.T) {
	for _, method := range []string{"Unsubscribe", "UnsubscribeAll"} {
		for name, ctx := range map[string]context.Context{
			"plain_context":  context.Background(),
			"nil_connection": rpctypes.WithCallInfo(context.Background(), &rpctypes.CallInfo{}),
		} {
			for outcome, backendErr := range map[string]error{
				"success": nil,
				"error":   errors.New("upstream unsubscribe failed"),
			} {
				t.Run(method+"/"+name+"/"+outcome, func(t *testing.T) {
					c, next, sessionCtx := startWSClient(t)
					s := newFakeWSSession(sessionCtx, "")
					live := subscribeWS(t, c, next, s, 1, queryNewBlock)
					args := []interface{}{mock.Anything, ""}
					if method == "Unsubscribe" {
						args = append(args, queryNewBlock)
					}
					next.On(method, args...).Return(backendErr).Once()

					var result *coretypes.ResultUnsubscribe
					var err error
					require.NotPanics(t, func() {
						if method == "Unsubscribe" {
							result, err = c.UnsubscribeWS(ctx, queryNewBlock)
						} else {
							result, err = c.UnsubscribeAllWS(ctx)
						}
					})
					require.Equal(t, backendErr, err)
					if backendErr == nil {
						require.Equal(t, &coretypes.ResultUnsubscribe{}, result)
					} else {
						require.Nil(t, result)
					}
					requireForwards(t, s, live)
				})
			}
		}
	}
}

func TestUnsubscribeWSTimeoutRetiresWorkers(t *testing.T) {
	for _, method := range []string{"Unsubscribe", "UnsubscribeAll"} {
		t.Run(method, func(t *testing.T) {
			c, next, ctx := startWSClient(t)
			s := newFakeWSSession(ctx, "peer:1")
			removed := subscribeWS(t, c, next, s, 1, queryNewBlock)
			// The backend forgets the subscription before sending its removal, so
			// a send that outlives the caller's wait must still be delivered.
			writerResumed := make(chan struct{})
			sent := make(chan error, 1)
			block := func(args mock.Arguments) {
				backendCtx := args.Get(0).(context.Context)
				select {
				case <-writerResumed:
					sent <- backendCtx.Err()
				case <-backendCtx.Done():
					sent <- backendCtx.Err()
				}
			}
			if method == "Unsubscribe" {
				next.On(method, mock.Anything, s.remote, queryNewBlock).Run(block).
					Return(func(ctx context.Context, _, _ string) error { return ctx.Err() }).Once()
			} else {
				next.On(method, mock.Anything, s.remote).Run(block).
					Return(func(ctx context.Context, _ string) error { return ctx.Err() }).Once()
			}
			requestCtx, cancel := context.WithCancel(s.callCtx(2))
			defer cancel()
			// Release a broken handler without ending the session or its workers.
			watchdog := time.AfterFunc(3*time.Second, cancel)
			defer watchdog.Stop()
			started := time.Now()
			var result *coretypes.ResultUnsubscribe
			var err error
			if method == "Unsubscribe" {
				result, err = c.UnsubscribeWS(requestCtx, queryNewBlock)
			} else {
				result, err = c.UnsubscribeAllWS(requestCtx)
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Nil(t, result)
			require.Less(t, time.Since(started), 2*time.Second)
			require.NoError(t, requestCtx.Err())
			requireRetired(t, removed)
			requireTracked(t, c, 0)

			close(writerResumed)
			select {
			case err := <-sent:
				require.NoError(t, err, "upstream removal abandoned after the caller's wait")
			case <-time.After(5 * time.Second):
				t.Fatal("upstream removal never completed")
			}
		})
	}
}

// A removal still running after the caller's wait belongs to the light client:
// stopping the client cancels it, and Wait joins it.
func TestUnsubscribeWSTimeoutRemovalEndsWithClient(t *testing.T) {
	c, next, ctx := startWSClient(t)
	s := newFakeWSSession(ctx, "peer:1")
	removed := subscribeWS(t, c, next, s, 1, queryNewBlock)
	canceled := make(chan error, 1)
	exit := make(chan struct{})
	var exitOnce sync.Once
	releaseBackend := func() { exitOnce.Do(func() { close(exit) }) }
	t.Cleanup(releaseBackend) // a failed assertion must not leave Wait blocked
	next.On("UnsubscribeAll", mock.Anything, s.remote).Run(func(args mock.Arguments) {
		backendCtx := args.Get(0).(context.Context)
		<-backendCtx.Done()
		canceled <- backendCtx.Err()
		<-exit
	}).Return(context.Canceled).Once()

	_, err := c.UnsubscribeAllWS(s.callCtx(2))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireRetired(t, removed)

	c.Stop()
	select {
	case err := <-canceled:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not cancel the pending removal")
	}
	waited := make(chan struct{})
	go func() { c.Wait(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("Wait returned while the pending removal was still running")
	case <-time.After(100 * time.Millisecond):
	}
	releaseBackend()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the pending removal ended")
	}
}

// A running client answers within the bound also for calls without WebSocket
// metadata, even when the backend ignores the deadline.
func TestUnsubscribeWithoutConnectionBounded(t *testing.T) {
	for _, method := range []string{"Unsubscribe", "UnsubscribeAll"} {
		t.Run(method, func(t *testing.T) {
			c, next, _ := startWSClient(t)
			resume := make(chan struct{})
			t.Cleanup(func() { close(resume) }) // runs before the client is stopped
			args := []interface{}{mock.Anything, ""}
			if method == "Unsubscribe" {
				args = append(args, queryNewBlock)
			}
			next.On(method, args...).Run(func(mock.Arguments) { <-resume }).Return(nil).Once()

			done := make(chan error, 1)
			go func() {
				var err error
				if method == "Unsubscribe" {
					_, err = c.UnsubscribeWS(context.Background(), queryNewBlock)
				} else {
					_, err = c.UnsubscribeAllWS(context.Background())
				}
				done <- err
			}()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(2 * time.Second):
				t.Fatal("unsubscribe waited for a backend that ignores its deadline")
			}
		})
	}
}

// A request already canceled does not start a backend call, whether or not the
// client has started.
func TestUnsubscribeCanceledBeforeCall(t *testing.T) {
	for name, newClient := range map[string]func(*testing.T) *Client{
		"started": func(t *testing.T) *Client { c, _, _ := startWSClient(t); return c },
		"not started": func(t *testing.T) *Client {
			return NewClient(log.NewNopLogger(), rpcmock.NewClient(t), nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClient(t)
			s := newFakeWSSession(context.Background(), "peer:1")
			for _, reqCtx := range []context.Context{context.Background(), s.callCtx(1)} {
				reqCtx, cancel := context.WithCancel(reqCtx)
				cancel()
				_, err := c.UnsubscribeWS(reqCtx, queryNewBlock)
				require.ErrorIs(t, err, context.Canceled)
				_, err = c.UnsubscribeAllWS(reqCtx)
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

// Once the client has been stopped, unsubscribe fails without calling the
// backend, which could otherwise outlive Wait.
func TestUnsubscribeAfterStopRejected(t *testing.T) {
	c, _, ctx := startWSClient(t)
	s := newFakeWSSession(ctx, "peer:1")
	c.Stop()
	c.Wait()
	for _, call := range []func(context.Context) error{
		func(ctx context.Context) error { _, err := c.UnsubscribeWS(ctx, queryNewBlock); return err },
		func(ctx context.Context) error { _, err := c.UnsubscribeAllWS(ctx); return err },
	} {
		require.ErrorIs(t, call(context.Background()), errClientNotRunning)
		require.ErrorIs(t, call(s.callCtx(1)), errClientNotRunning)
	}
}

// blockUntilResumed returns a backend call that waits for resume or its
// context, closing finished on return.
func blockUntilResumed(resume <-chan struct{}, finished chan<- struct{}) func(mock.Arguments) {
	return func(args mock.Arguments) {
		defer close(finished)
		select {
		case <-resume:
		case <-args.Get(0).(context.Context).Done():
		}
	}
}

// A connection's removal still waiting for the upstream writer does not hold
// up its unsubscribe from another query.
func TestUnsubscribeWSBesidePendingRemoval(t *testing.T) {
	c, next, ctx := startWSClient(t)
	s := newFakeWSSession(ctx, "peer:1")
	first := subscribeWS(t, c, next, s, 1, queryNewBlock)
	second := subscribeWS(t, c, next, s, 2, queryTx)
	resume, finished := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(resume) }) // runs before the client is stopped
	next.On("Unsubscribe", mock.Anything, s.remote, queryNewBlock).
		Run(blockUntilResumed(resume, finished)).Return(nil).Once()
	next.On("Unsubscribe", mock.Anything, s.remote, queryTx).Return(nil).Once()

	_, err := c.UnsubscribeWS(s.callCtx(3), queryNewBlock)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireRetired(t, first)

	_, err = c.UnsubscribeWS(s.callCtx(4), queryTx)
	require.NoError(t, err)
	requireRetired(t, second)
	requireTracked(t, c, 0)
	select {
	case <-finished:
		t.Fatal("the pending removal ended before it was resumed")
	default:
	}
}

// A connection's removals still running are bounded: beyond the bound a further
// unsubscribe neither starts another backend call nor retires forwarders the
// backend still feeds.
func TestUnsubscribeWSPendingRemovalsBounded(t *testing.T) {
	for _, method := range []string{"Unsubscribe", "UnsubscribeAll"} {
		t.Run(method, func(t *testing.T) {
			c, next, ctx := startWSClient(t)
			s := newFakeWSSession(ctx, "peer:1")
			call := func(id int) error {
				if method == "Unsubscribe" {
					_, err := c.UnsubscribeWS(s.callCtx(id), queryNewBlock)
					return err
				}
				_, err := c.UnsubscribeAllWS(s.callCtx(id))
				return err
			}
			expect := func() *mock.Call {
				if method == "Unsubscribe" {
					return next.On(method, mock.Anything, s.remote, queryNewBlock)
				}
				return next.On(method, mock.Anything, s.remote)
			}
			resume := make(chan struct{})
			pending := make([]chan struct{}, wsConnUnsubscribes)
			for i := range pending {
				pending[i] = make(chan struct{})
				expect().Run(blockUntilResumed(resume, pending[i])).Return(nil).Once()
				require.ErrorIs(t, call(i+1), context.DeadlineExceeded)
			}
			sub := subscribeWS(t, c, next, s, 100, queryNewBlock)

			started := time.Now()
			require.ErrorIs(t, call(101), context.DeadlineExceeded)
			require.Less(t, time.Since(started), 2*time.Second)
			requireForwards(t, s, sub)
			requireTracked(t, c, 1)

			close(resume)
			for _, finished := range pending {
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Fatal("pending removal did not finish")
				}
			}
			expect().Return(nil).Once()
			require.NoError(t, call(102))
			requireRetired(t, sub)
			requireTracked(t, c, 0)
		})
	}
}
