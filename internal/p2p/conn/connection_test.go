package conn

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	"github.com/cosmos/gogoproto/proto"
	"github.com/fortytw2/leaktest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/libs/protoio"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/service"
	tmp2p "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	"github.com/dashpay/tenderdash/proto/tendermint/types"
)

const maxPingPongPacketSize = 1024 // bytes

func createTestMConnection(logger log.Logger, conn net.Conn) *MConnection {
	return createMConnectionWithCallbacks(logger, conn,
		// onRecieve
		func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		},
		// onError
		func(ctx context.Context, r interface{}) {
		})
}

func createMConnectionWithCallbacks(
	logger log.Logger,
	conn net.Conn,
	onReceive func(ctx context.Context, chID ChannelID, msgBytes []byte),
	onError func(ctx context.Context, r interface{}),
) *MConnection {
	cfg := DefaultMConnConfig()
	cfg.PingInterval = 250 * time.Millisecond
	cfg.PongTimeout = 500 * time.Millisecond
	chDescs := []*ChannelDescriptor{{ID: 0x01, Priority: 1, SendQueueCapacity: 1}}
	c := NewMConnection(logger, conn, chDescs, onReceive, onError, cfg)
	return c
}

func TestMConnectionSendFlushStop(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientConn := createTestMConnection(log.NewNopLogger(), client)
	err := clientConn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(clientConn))

	msg := []byte("abc")
	assert.True(t, clientConn.Send(0x01, msg))

	msgLength := 14

	// start the reader in a new routine, so we can flush
	errCh := make(chan error)
	go func() {
		msgB := make([]byte, msgLength)
		_, err := server.Read(msgB)
		if err != nil {
			t.Error(err)
			return
		}
		errCh <- err
	}()

	timer := time.NewTimer(3 * time.Second)
	select {
	case <-errCh:
	case <-timer.C:
		t.Error("timed out waiting for msgs to be read")
	}
}

func TestMConnectionSend(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn := createTestMConnection(log.NewNopLogger(), client)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))

	msg := []byte("Ant-Man")
	assert.True(t, mconn.Send(0x01, msg))
	// Note: subsequent Send/TrySend calls could pass because we are reading from
	// the send queue in a separate goroutine.
	_, err = server.Read(make([]byte, len(msg)))
	if err != nil {
		t.Error(err)
	}

	msg = []byte("Spider-Man")
	assert.True(t, mconn.Send(0x01, msg))
	_, err = server.Read(make([]byte, len(msg)))
	if err != nil {
		t.Error(err)
	}

	assert.False(t, mconn.Send(0x05, []byte("Absorbing Man")), "Send should return false because channel is unknown")
}

func TestMConnectionReceive(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case receivedCh <- msgBytes:
		case <-ctx.Done():
		}
	}
	onError := func(ctx context.Context, r interface{}) {
		select {
		case errorsCh <- r:
		case <-ctx.Done():
		}
	}
	logger := log.NewNopLogger()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn1 := createMConnectionWithCallbacks(logger, client, onReceive, onError)
	err := mconn1.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn1))

	mconn2 := createTestMConnection(logger, server)
	err = mconn2.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn2))

	msg := []byte("Cyclops")
	assert.True(t, mconn2.Send(0x01, msg))

	select {
	case receivedBytes := <-receivedCh:
		assert.Equal(t, msg, receivedBytes)
	case err := <-errorsCh:
		t.Fatalf("Expected %s, got %+v", msg, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Did not receive %s message in 500ms", msg)
	}
}

func TestMConnectionWillEventuallyTimeout(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn := createMConnectionWithCallbacks(log.NewNopLogger(), client, nil, nil)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))
	require.True(t, mconn.IsRunning())

	go func() {
		// read the send buffer so that the send receive
		// doesn't get blocked.
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				_, _ = io.ReadAll(server)
			case <-ctx.Done():
				return
			}
		}
	}()

	done := make(chan struct{})
	go func() { mconn.Wait(); close(done) }()
	select {
	case <-done:
		require.True(t, time.Since(mconn.getLastMessageAt()) > mconn.config.PongTimeout,
			"the connection state reflects that we've passed the pong timeout")
		// since we hit the timeout, things should be shutdown
		require.False(t, mconn.IsRunning())
	case <-time.After(2 * mconn.config.PongTimeout):
		t.Fatal("connection did not hit timeout", mconn.config.PongTimeout)
	}
}

func TestMConnectionStopsWhenThePeerStopsReading(t *testing.T) {
	testCases := []struct {
		name string
		// largeMessage sends more than the write buffer holds, so the socket write
		// happens inside the packet write rather than in a flush.
		largeMessage bool
		// smallMessage is flushed by the flush timer.
		smallMessage bool
		// peerPacket, sent repeatedly, keeps the last-message time fresh, so only a
		// bounded write can detect the stalled connection; a silent peer may hit
		// the pong timeout first. A ping also makes the connection write a pong.
		peerPacket proto.Message
	}{
		{name: "silent peer"},
		{name: "peer keeps pinging", peerPacket: &tmp2p.PacketPing{}},
		{name: "message larger than the write buffer", largeMessage: true, peerPacket: &tmp2p.PacketPong{}},
		{name: "message flushed by the flush timer", smallMessage: true, peerPacket: &tmp2p.PacketPong{}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := net.Pipe()
			t.Cleanup(closeAll(t, client, server))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cfg := DefaultMConnConfig()
			cfg.PingInterval = 100 * time.Millisecond
			cfg.PongTimeout = 300 * time.Millisecond
			if tc.largeMessage || tc.smallMessage {
				// A ping may not write before the packet does.
				cfg.PingInterval = time.Minute
			}
			if tc.largeMessage {
				// Neither may the flush timer.
				cfg.FlushThrottle = time.Minute
			}
			errorsCh := make(chan interface{}, 1)
			onError := func(_ context.Context, r interface{}) {
				select {
				case errorsCh <- r:
				default:
				}
			}
			chDescs := []*ChannelDescriptor{{ID: 0x01, Priority: 1, SendQueueCapacity: 1}}
			mconn := NewMConnection(log.NewNopLogger(), client, chDescs,
				func(context.Context, ChannelID, []byte) {}, onError, cfg)
			require.NoError(t, mconn.Start(ctx))
			t.Cleanup(waitAll(mconn))

			if tc.peerPacket != nil {
				go func() {
					protoWriter := protoio.NewDelimitedWriter(server)
					ticker := time.NewTicker(cfg.PongTimeout / 6)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							if _, err := protoWriter.WriteMsg(mustWrapPacket(tc.peerPacket)); err != nil {
								return
							}
						}
					}
				}()
			}
			if tc.largeMessage {
				require.True(t, mconn.Send(0x01, make([]byte, minWriteBufferSize+4096)))
			}
			if tc.smallMessage {
				require.True(t, mconn.Send(0x01, []byte("ping")))
			}

			select {
			case r := <-errorsCh:
				err, ok := r.(error)
				require.True(t, ok, "onError got %v", r)
				if tc.peerPacket != nil {
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				}
				require.False(t, mconn.IsRunning())
			case <-time.After(4 * cfg.PongTimeout):
				t.Fatal("connection to a peer that does not read was not stopped")
			}
		})
	}
}

func TestMConnectionStopWhileSendingReportsNoError(t *testing.T) {
	// Stop lands at a different point of the send loop in each iteration,
	// including while the send rate limit holds it.
	for i := 0; i < 10; i++ {
		server, client := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, server) }()

		ctx, cancel := context.WithCancel(context.Background())
		cfg := DefaultMConnConfig()
		cfg.SendRate = 2000
		chDescs := []*ChannelDescriptor{{ID: 0x01, Priority: 1, SendQueueCapacity: 100}}
		var reported atomic.Value
		mconn := NewMConnection(log.NewNopLogger(), client, chDescs,
			func(context.Context, ChannelID, []byte) {},
			func(_ context.Context, r interface{}) { reported.Store(r) }, cfg)
		require.NoError(t, mconn.Start(ctx))

		stopSend := make(chan struct{})
		sendDone := make(chan struct{})
		go func() {
			defer close(sendDone)
			for {
				select {
				case <-stopSend:
					return
				default:
					mconn.Send(0x01, make([]byte, 1000))
				}
			}
		}()
		time.Sleep(time.Duration(100+i*13) * time.Millisecond)
		mconn.Stop()
		mconn.Wait()
		close(stopSend)
		<-sendDone
		cancel()
		_ = server.Close()

		require.Nil(t, reported.Load(), "iteration %d", i)
	}
}

func TestMConnectionStopDuringBlockedWriteReportsNoError(t *testing.T) {
	testCases := []struct {
		name string
		// message, when set, is sent once the connection starts.
		message       []byte
		pingInterval  time.Duration
		flushThrottle time.Duration
	}{
		{
			// The packet write blocks once the write buffer is full.
			name:          "packet write",
			message:       make([]byte, minWriteBufferSize+4096),
			pingInterval:  time.Minute,
			flushThrottle: time.Minute,
		},
		{
			name:          "flush timer",
			message:       []byte("ping"),
			pingInterval:  time.Minute,
			flushThrottle: 10 * time.Millisecond,
		},
		{
			name:          "ping",
			pingInterval:  10 * time.Millisecond,
			flushThrottle: time.Minute,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := net.Pipe()
			t.Cleanup(closeAll(t, client, server))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var logs syncBuffer
			logger, err := log.NewLogger(log.LogLevelError, &logs)
			require.NoError(t, err)

			cfg := DefaultMConnConfig()
			cfg.PingInterval = tc.pingInterval
			cfg.FlushThrottle = tc.flushThrottle
			var reported atomic.Value
			chDescs := []*ChannelDescriptor{{ID: 0x01, Priority: 1, SendQueueCapacity: 1}}
			writing := make(chan struct{})
			conn := &notifyingWriteConn{Conn: client, writing: writing}
			mconn := NewMConnection(logger, conn, chDescs,
				func(context.Context, ChannelID, []byte) {},
				func(_ context.Context, r interface{}) { reported.Store(r) }, cfg)
			require.NoError(t, mconn.Start(ctx))

			// The peer does not read, so the first socket write blocks.
			if tc.message != nil {
				require.True(t, mconn.Send(0x01, tc.message))
			}
			select {
			case <-writing:
			case <-time.After(time.Second):
				t.Fatal("nothing was written to the connection")
			}

			mconn.Stop()
			mconn.Wait()

			require.Nil(t, reported.Load())
			require.Empty(t, logs.String())
		})
	}
}

// notifyingWriteConn closes writing on the first write to the connection.
type notifyingWriteConn struct {
	net.Conn
	writing chan struct{}
	once    sync.Once
}

func (c *notifyingWriteConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.writing) })
	return c.Conn.Write(p)
}

// syncBuffer is a bytes.Buffer safe for concurrent use by a logger.
type syncBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.String()
}

func TestMConnectionMultiplePongsInTheBeginning(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case receivedCh <- msgBytes:
		case <-ctx.Done():
		}
	}
	onError := func(ctx context.Context, r interface{}) {
		select {
		case errorsCh <- r:
		case <-ctx.Done():
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn := createMConnectionWithCallbacks(log.NewNopLogger(), client, onReceive, onError)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))

	// sending 3 pongs in a row (abuse)
	protoWriter := protoio.NewDelimitedWriter(server)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	// read ping (one byte)
	var packet tmp2p.Packet
	_, err = protoio.NewDelimitedReader(server, maxPingPongPacketSize).ReadMsg(&packet)
	require.NoError(t, err)

	// respond with pong
	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	pongTimerExpired := mconn.config.PongTimeout + 20*time.Millisecond
	select {
	case msgBytes := <-receivedCh:
		t.Fatalf("Expected no data, but got %v", msgBytes)
	case err := <-errorsCh:
		t.Fatalf("Expected no error, but got %v", err)
	case <-time.After(pongTimerExpired):
		assert.True(t, mconn.IsRunning())
	}
}

func TestMConnectionMultiplePings(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case receivedCh <- msgBytes:
		case <-ctx.Done():
		}
	}
	onError := func(ctx context.Context, r interface{}) {
		select {
		case errorsCh <- r:
		case <-ctx.Done():
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn := createMConnectionWithCallbacks(log.NewNopLogger(), client, onReceive, onError)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))

	// sending 3 pings in a row (abuse)
	// see https://github.com/dashpay/tenderdash/issues/1190
	protoReader := protoio.NewDelimitedReader(server, maxPingPongPacketSize)
	protoWriter := protoio.NewDelimitedWriter(server)
	var pkt tmp2p.Packet

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
	require.NoError(t, err)

	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
	require.NoError(t, err)

	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
	require.NoError(t, err)

	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	assert.True(t, mconn.IsRunning())
}

func TestMConnectionPingPongs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	// check that we are not leaking any go-routines
	t.Cleanup(leaktest.CheckTimeout(t, 10*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case receivedCh <- msgBytes:
		case <-ctx.Done():
		}
	}
	onError := func(ctx context.Context, r interface{}) {
		select {
		case errorsCh <- r:
		case <-ctx.Done():
		}
	}

	mconn := createMConnectionWithCallbacks(log.NewNopLogger(), client, onReceive, onError)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))

	protoReader := protoio.NewDelimitedReader(server, maxPingPongPacketSize)
	protoWriter := protoio.NewDelimitedWriter(server)
	var pkt tmp2p.PacketPing

	// read ping
	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	// respond with pong
	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	time.Sleep(mconn.config.PingInterval)

	// read ping
	_, err = protoReader.ReadMsg(&pkt)
	require.NoError(t, err)

	// respond with pong
	_, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
	require.NoError(t, err)

	// Keep answering pings: a peer that stops reading is disconnected.
	go func() {
		for {
			if _, err := protoReader.ReadMsg(&pkt); err != nil {
				return
			}
			if _, err := protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{})); err != nil {
				return
			}
		}
	}()

	pongTimerExpired := (mconn.config.PongTimeout + 20*time.Millisecond) * 4
	select {
	case msgBytes := <-receivedCh:
		t.Fatalf("Expected no data, but got %v", msgBytes)
	case err := <-errorsCh:
		t.Fatalf("Expected no error, but got %v", err)
	case <-time.After(2 * pongTimerExpired):
		assert.True(t, mconn.IsRunning())
	}
}

func TestMConnectionStopsAndReturnsError(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))

	receivedCh := make(chan []byte)
	errorsCh := make(chan interface{})
	onReceive := func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case receivedCh <- msgBytes:
		case <-ctx.Done():
		}
	}
	onError := func(ctx context.Context, r interface{}) {
		select {
		case errorsCh <- r:
		case <-ctx.Done():
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn := createMConnectionWithCallbacks(log.NewNopLogger(), client, onReceive, onError)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))

	if err := client.Close(); err != nil {
		t.Error(err)
	}

	select {
	case receivedBytes := <-receivedCh:
		t.Fatalf("Expected error, got %v", receivedBytes)
	case err := <-errorsCh:
		assert.NotNil(t, err)
		assert.False(t, mconn.IsRunning())
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Did not receive error in 500ms")
	}
}

func newClientAndServerConnsForReadErrors(
	ctx context.Context,
	t *testing.T,
	chOnErr chan struct{},
) (*MConnection, *MConnection) {
	server, client := net.Pipe()

	onReceive := func(context.Context, ChannelID, []byte) {}
	onError := func(context.Context, interface{}) {}

	// create client conn with two channels
	chDescs := []*ChannelDescriptor{
		{ID: 0x01, Priority: 1, SendQueueCapacity: 1},
		{ID: 0x02, Priority: 1, SendQueueCapacity: 1},
	}
	logger := log.NewNopLogger()

	mconnClient := NewMConnection(logger.With("module", "client"), client, chDescs, onReceive, onError, DefaultMConnConfig())
	err := mconnClient.Start(ctx)
	require.NoError(t, err)

	// create server conn with 1 channel
	// it fires on chOnErr when there's an error
	serverLogger := logger.With("module", "server")
	onError = func(ctx context.Context, r interface{}) {
		select {
		case <-ctx.Done():
		case chOnErr <- struct{}{}:
		}
	}

	mconnServer := createMConnectionWithCallbacks(serverLogger, server, onReceive, onError)
	err = mconnServer.Start(ctx)
	require.NoError(t, err)
	return mconnClient, mconnServer
}

func expectSend(ch chan struct{}) bool {
	after := time.After(time.Second * 5)
	select {
	case <-ch:
		return true
	case <-after:
		return false
	}
}

func TestMConnectionReadErrorBadEncoding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chOnErr := make(chan struct{})
	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(ctx, t, chOnErr)

	client := mconnClient.conn

	// Write it.
	_, err := client.Write([]byte{1, 2, 3, 4, 5})
	require.NoError(t, err)
	assert.True(t, expectSend(chOnErr), "badly encoded msgPacket")
	t.Cleanup(waitAll(mconnClient, mconnServer))
}

func TestMConnectionReadErrorUnknownChannel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chOnErr := make(chan struct{})
	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(ctx, t, chOnErr)

	msg := []byte("Ant-Man")

	// fail to send msg on channel unknown by client
	assert.False(t, mconnClient.Send(0x03, msg))

	// send msg on channel unknown by the server.
	// should cause an error
	assert.True(t, mconnClient.Send(0x02, msg))
	assert.True(t, expectSend(chOnErr), "unknown channel")
	t.Cleanup(waitAll(mconnClient, mconnServer))
}

func TestMConnectionReadErrorLongMessage(t *testing.T) {
	chOnErr := make(chan struct{})
	chOnRcv := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(ctx, t, chOnErr)
	t.Cleanup(waitAll(mconnClient, mconnServer))

	mconnServer.onReceive = func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case <-ctx.Done():
		case chOnRcv <- struct{}{}:
		}
	}

	client := mconnClient.conn
	protoWriter := protoio.NewDelimitedWriter(client)

	// send msg thats just right
	var packet = tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      make([]byte, mconnClient.config.MaxPacketMsgPayloadSize),
	}

	_, err := protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.NoError(t, err)
	assert.True(t, expectSend(chOnRcv), "msg just right")

	// send msg thats too long
	packet = tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      make([]byte, mconnClient.config.MaxPacketMsgPayloadSize+100),
	}

	_, err = protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.Error(t, err)
	assert.True(t, expectSend(chOnErr), "msg too long")
}

func TestMConnectionReadErrorUnknownMsgType(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chOnErr := make(chan struct{})
	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(ctx, t, chOnErr)
	t.Cleanup(waitAll(mconnClient, mconnServer))

	// send msg with unknown msg type
	_, err := protoio.NewDelimitedWriter(mconnClient.conn).WriteMsg(&types.Header{ChainID: "x"})
	require.NoError(t, err)
	assert.True(t, expectSend(chOnErr), "unknown msg type")
}

func TestMConnectionTrySend(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	server, client := net.Pipe()
	t.Cleanup(closeAll(t, client, server))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconn := createTestMConnection(log.NewNopLogger(), client)
	err := mconn.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(waitAll(mconn))

	msg := []byte("Semicolon-Woman")
	resultCh := make(chan string, 2)
	assert.True(t, mconn.Send(0x01, msg))
	_, err = server.Read(make([]byte, len(msg)))
	require.NoError(t, err)
	assert.True(t, mconn.Send(0x01, msg))
	go func() {
		mconn.Send(0x01, msg)
		resultCh <- "TrySend"
	}()
	assert.False(t, mconn.Send(0x01, msg))
	assert.Equal(t, "TrySend", <-resultCh)
}

func TestConnVectors(t *testing.T) {

	testCases := []struct {
		testName string
		msg      proto.Message
		expBytes string
	}{
		{"PacketPing", &tmp2p.PacketPing{}, "0a00"},
		{"PacketPong", &tmp2p.PacketPong{}, "1200"},
		{"PacketMsg", &tmp2p.PacketMsg{ChannelID: 1, EOF: false, Data: []byte("data transmitted over the wire")}, "1a2208011a1e64617461207472616e736d6974746564206f766572207468652077697265"},
	}

	for _, tc := range testCases {
		tc := tc

		pm := mustWrapPacket(tc.msg)
		bz, err := pm.Marshal()
		require.NoError(t, err, tc.testName)

		require.Equal(t, tc.expBytes, hex.EncodeToString(bz), tc.testName)
	}
}

func TestMConnectionChannelOverflow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	chOnErr := make(chan struct{})
	chOnRcv := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mconnClient, mconnServer := newClientAndServerConnsForReadErrors(ctx, t, chOnErr)
	t.Cleanup(waitAll(mconnClient, mconnServer))

	mconnServer.onReceive = func(ctx context.Context, chID ChannelID, msgBytes []byte) {
		select {
		case <-ctx.Done():
		case chOnRcv <- struct{}{}:
		}
	}

	client := mconnClient.conn
	protoWriter := protoio.NewDelimitedWriter(client)

	var packet = tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      []byte(`42`),
	}
	_, err := protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.NoError(t, err)
	assert.True(t, expectSend(chOnRcv))

	packet.ChannelID = int32(1025)
	_, err = protoWriter.WriteMsg(mustWrapPacket(&packet))
	require.NoError(t, err)
	assert.False(t, expectSend(chOnRcv))

}

func waitAll(waiters ...service.Service) func() {
	return func() {
		switch len(waiters) {
		case 0:
			return
		case 1:
			waiters[0].Wait()
			return
		default:
			wg := &sync.WaitGroup{}

			for _, w := range waiters {
				wg.Add(1)
				go func(s service.Service) {
					defer wg.Done()
					s.Wait()
				}(w)
			}

			wg.Wait()
		}
	}
}

type closer interface {
	Close() error
}

func closeAll(t *testing.T, closers ...closer) func() {
	return func() {
		for _, s := range closers {
			if err := s.Close(); err != nil {
				t.Log(err)
			}
		}
	}
}

// A malformed frame must be recorded before shutdown is observable, even when
// another failure already won the first-error race and suppresses onError.
func TestMConnectionPeerInputErrorSurvivesLostErrorRace(t *testing.T) {
	for _, tc := range []struct {
		name      string
		feed      func(net.Conn) error
		malformed bool
	}{
		{"malformed frame", func(c net.Conn) error { _, err := c.Write([]byte{0x02, 0x0a, 0x05}); return err }, true},
		{"connection dropped", func(c net.Conn) error { return c.Close() }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			server, client := net.Pipe()
			var callbacks atomic.Int32
			mconn := createMConnectionWithCallbacks(log.NewNopLogger(), server,
				func(context.Context, ChannelID, []byte) {},
				func(context.Context, interface{}) { callbacks.Add(1) })
			require.NoError(t, mconn.Start(ctx))
			t.Cleanup(func() { _ = client.Close() })

			atomic.StoreUint32(&mconn.errored, 1) // a send-side failure won the race
			require.NoError(t, tc.feed(client))

			err := mconn.PeerInputError() // waits for the receive routine to exit
			require.Equal(t, tc.malformed, errors.Is(err, protoio.ErrMalformedMsg), "err: %v", err)
			require.Zero(t, callbacks.Load(), "onError must have been suppressed, as in the race")
		})
	}
}

// newRecvBudgetChannel builds a standalone channel wired to a shared receive
// budget, with a per-channel RecvMessageCapacity large enough that the shared
// budget is the only bound under test.
func newRecvBudgetChannel(budget *RecvBudget) *channel {
	cfg := DefaultMConnConfig()
	cfg.RecvBudget = budget
	mc := &MConnection{logger: log.NewNopLogger(), config: cfg}
	desc := ChannelDescriptor{ID: 0x01, Priority: 1, SendQueueCapacity: 1, RecvMessageCapacity: 1 << 20}
	return newChannel(mc, desc)
}

func TestRecvAssemblyTimeout(t *testing.T) {
	cfg := DefaultMConnConfig()
	cfg.RecvRate = 100
	require.Equal(t, cfg.PongTimeout+2*time.Second, cfg.assemblyTimeout(101))
	require.Equal(t, cfg.PongTimeout+time.Second, cfg.assemblyTimeout(100))
	cfg.RecvRate = 0
	require.Equal(t, cfg.PongTimeout, cfg.assemblyTimeout(100))
	cfg.RecvRate = 1
	cfg.PongTimeout = math.MaxInt64 - time.Second
	require.Equal(t, time.Duration(math.MaxInt64), cfg.assemblyTimeout(100))
}

func TestRecvAssemblyDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := DefaultMConnConfig()
		cfg.RecvRate = 100
		cfg.PongTimeout = 5 * time.Second
		cfg.RecvBudget = NewRecvBudget(1000)
		mc := &MConnection{config: cfg, assemblyTimer: time.NewTimer(time.Hour)}
		defer mc.assemblyTimer.Stop()
		a := &channel{desc: ChannelDescriptor{RecvMessageCapacity: 100}, recvRes: recvReservation{shared: 5}}
		b := &channel{desc: ChannelDescriptor{RecvMessageCapacity: 200}, recvRes: recvReservation{shared: 5}}
		mc.channels = []*channel{a, b}
		start := time.Now()
		mc.updateAssemblyDeadline(b, false, start)
		mc.updateAssemblyDeadline(a, false, start)
		time.Sleep(time.Second)
		mc.updateAssemblyDeadline(b, false, time.Now())
		mc.updateAssemblyDeadline(a, true, time.Now())
		require.Equal(t, start.Add(7*time.Second), <-mc.assemblyTimer.C)

		mc.updateAssemblyDeadline(b, true, time.Now())
		mc.updateAssemblyDeadline(a, false, time.Now())
		mc.updateAssemblyDeadline(a, true, time.Now())
		time.Sleep(10 * time.Second)
		select {
		case <-mc.assemblyTimer.C:
			t.Fatal("completed message left an active deadline")
		default:
		}
	})
}

func TestRecvAssemblyDeadlineRequiresSharedBudget(t *testing.T) {
	for _, budget := range []*RecvBudget{nil, NewRecvBudget(0), NewRecvBudget(100)} {
		mc := &MConnection{config: MConnConfig{RecvBudget: budget}}
		ch := &channel{}
		if budget == nil || budget.limit == 0 {
			ch.recvRes.shared = 5
		}
		mc.updateAssemblyDeadline(ch, false, time.Now())
		require.True(t, ch.assemblyDeadline.IsZero())
	}
}

type stopAfterReadConn struct {
	net.Conn
	stop func()
}

func (c *stopAfterReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.stop()
	return n, err
}

func TestRecvAssemblyRejectsLateEOF(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	errCh := make(chan any, 1)
	mc := createMConnectionWithCallbacks(log.NewNopLogger(), server,
		func(context.Context, ChannelID, []byte) { t.Error("delivered a message after its deadline") },
		func(_ context.Context, err any) { errCh <- err })
	// The EOF is ready before the send loop observes the expired timer.
	mc.assemblyDeadline = time.Now().Add(-time.Second)
	require.NoError(t, mc.Start(t.Context()))
	defer mc.Wait()
	defer mc.Stop()

	writePacketMsg(t, client, nil, true)
	require.ErrorIs(t, awaitRecvError(t, errCh), errRecvAssemblyTimeout)
}

func TestRecvAssemblyTimeoutDuringStop(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	conn := &stopAfterReadConn{Conn: server}
	errCh := make(chan any, 1)
	mc := createMConnectionWithCallbacks(log.NewNopLogger(), conn, nil,
		func(_ context.Context, err any) { errCh <- err })
	conn.stop = mc.Stop
	// Deliver the buffered packet just as shutdown cancels the receive loop.
	mc.assemblyDeadline = time.Now().Add(-time.Second)
	require.NoError(t, mc.Start(t.Context()))
	writePacketMsg(t, client, nil, true)
	mc.Wait()
	require.Empty(t, errCh, "clean shutdown must not report an assembly timeout")
}

func TestRecvAssemblyTimeoutReleasesBudget(t *testing.T) {
	cfg := DefaultMConnConfig()
	cfg.RecvBudget = NewRecvBudget(100)
	cfg.RecvConnAllowance = 0
	server, client := net.Pipe()
	defer client.Close()
	desc := &ChannelDescriptor{ID: 1, Priority: 1, RecvMessageCapacity: 100}
	errCh := make(chan any, 1)
	mc := NewMConnection(log.NewNopLogger(), server, []*ChannelDescriptor{desc},
		func(context.Context, ChannelID, []byte) {}, func(_ context.Context, err any) { errCh <- err }, cfg)
	require.NoError(t, mc.Start(t.Context()))
	defer mc.Wait()
	defer mc.Stop()

	writePacketMsg(t, client, []byte("first"), false)
	// A second read confirms the first packet has been processed.
	writePacketMsg(t, client, nil, false)
	require.Equal(t, int64(5), cfg.RecvBudget.Used())
	require.True(t, mc.assemblyTimer.Reset(0))
	select {
	case err := <-errCh:
		require.Equal(t, errRecvAssemblyTimeout, err)
	case <-time.After(5 * time.Second):
		t.Fatal("assembly did not time out")
	}
	mc.Wait()
	require.Zero(t, cfg.RecvBudget.Used())
}

func TestRecvPacketMsgBudgetEnforced(t *testing.T) {
	budget := NewRecvBudget(100)
	ch := newRecvBudgetChannel(budget)
	var logs bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelDebug, &logs)
	require.NoError(t, err)
	ch.logger = logger

	_, err = ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 60)})
	require.NoError(t, err)
	// The budget accounts the backing-array capacity actually held, not the
	// fragment length.
	require.Equal(t, int64(cap(ch.recving)), budget.Used())
	require.LessOrEqual(t, budget.Used(), int64(100))

	// Growth fails. Even after the budget returns, discard through the empty EOF.
	for _, packet := range []tmp2p.PacketMsg{
		{Data: make([]byte, 60)}, {}, {Data: []byte("tail")}, {EOF: true},
	} {
		msg, err := ch.recvPacketMsg(packet)
		require.NoError(t, err)
		require.Nil(t, msg)
		require.Nil(t, ch.recving)
		require.Zero(t, budget.Used())
	}
	msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{EOF: true})
	require.NoError(t, err)
	require.NotNil(t, msg)
	require.Empty(t, msg)
	require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("receive budget")))
}

func TestRecvDiscardCountsWholeMessage(t *testing.T) {
	ch := newRecvBudgetChannel(NewRecvBudget(4))
	ch.desc.RecvMessageCapacity = 8
	for _, data := range []string{"abc", "def", "gh"} {
		msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{Data: []byte(data)})
		require.NoError(t, err)
		require.Nil(t, msg)
	}
	_, err := ch.recvPacketMsg(tmp2p.PacketMsg{Data: []byte("i"), EOF: true})
	require.ErrorContains(t, err, "exceeds available capacity")
}

func TestRecvDiscardDeadlineOnGrowth(t *testing.T) {
	for _, allowance := range []int64{2, 5} {
		budget := NewRecvBudget(5)
		ch := newRecvBudgetChannel(budget)
		ch.recvOwnOK = true
		mc := ch.conn
		mc.recvAllowance = allowance
		mc.channels = []*channel{ch}
		mc.assemblyTimer = time.NewTimer(time.Hour)
		defer mc.assemblyTimer.Stop()

		start := time.Now()
		growth := start.Add(time.Second)
		_, err := ch.recvPacketMsg(tmp2p.PacketMsg{Data: []byte("first")})
		require.NoError(t, err)
		mc.updateAssemblyDeadline(ch, false, start)
		require.Equal(t, 5-allowance, budget.Used())
		if allowance == 5 {
			// The prefix fits in the connection allowance. Only growth needs shared memory.
			require.True(t, mc.assemblyDeadline.IsZero())
			start = growth
		} else {
			require.False(t, mc.assemblyDeadline.IsZero())
		}

		_, err = ch.recvPacketMsg(tmp2p.PacketMsg{Data: []byte("more")})
		require.NoError(t, err)
		mc.updateAssemblyDeadline(ch, false, growth)
		require.Equal(t, start.Add(mc.config.assemblyTimeout(ch.desc.RecvMessageCapacity)), mc.assemblyDeadline)
		require.Zero(t, budget.Used())
		require.Equal(t, allowance, mc.recvAllowance)
		mc.releaseRecvBudget()
		require.Zero(t, budget.Used())
		require.Equal(t, allowance, mc.recvAllowance)
	}
}

func TestRecvPacketMsgBudgetHeldUntilHandoff(t *testing.T) {
	budget := NewRecvBudget(120) // room for 40 + 80 bytes while growing
	ch := newRecvBudgetChannel(budget)

	_, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 40)})
	require.NoError(t, err)
	reserved := int64(cap(ch.recving))
	require.Equal(t, reserved, budget.Used())

	msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 40), EOF: true})
	require.NoError(t, err)
	require.Len(t, msg, 80)
	// A completed message detaches the buffer but stays accounted until it has
	// been handed off.
	require.Nil(t, ch.recving)
	require.Equal(t, int64(cap(msg)), budget.Used())

	ch.releaseRecv()
	require.Zero(t, budget.Used())
}

// The per-connection allowance is reserved before the shared budget, and both
// parts are returned when the message has been handed off.
func TestRecvConnAllowanceSplitAndReturned(t *testing.T) {
	budget := NewRecvBudget(100)
	ch := newRecvBudgetChannel(budget)
	ch.conn.recvAllowance = 64
	ch.recvOwnOK = true

	_, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 100)})
	require.NoError(t, err)
	require.Equal(t, int64(cap(ch.recving))-64, budget.Used())
	require.Zero(t, ch.conn.recvAllowance)

	_, err = ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, EOF: true})
	require.NoError(t, err)
	ch.releaseRecv()
	require.Zero(t, budget.Used())
	require.Equal(t, int64(64), ch.conn.recvAllowance)

	// The returned allowance serves the next message on its own.
	_, err = ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 64), EOF: true})
	require.NoError(t, err)
	require.Zero(t, budget.Used())
	ch.releaseRecv()
	require.Equal(t, int64(64), ch.conn.recvAllowance)
}

func TestRecvPacketMsgLargeBudgetAllowsNormalTraffic(t *testing.T) {
	budget := NewRecvBudget(512 << 20)
	ch := newRecvBudgetChannel(budget)

	data := make([]byte, 1024)
	_, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: data})
	require.NoError(t, err)
	msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: data, EOF: true})
	require.NoError(t, err)
	require.Len(t, msg, 2048)
	ch.releaseRecv()
	require.Equal(t, int64(0), budget.Used())
}

// TestRecvBudgetBoundsAggregateCapacity confirms a single shared budget bounds
// the total backing-array capacity across channels: the sum of cap(recving)
// never exceeds the limit and a channel whose fragment breaches it is rejected.
func TestRecvBudgetBoundsAggregateCapacity(t *testing.T) {
	const (
		numChans   = 8
		budgetSize = 4096
		packetSize = 512
	)
	budget := NewRecvBudget(budgetSize)

	chans := make([]*channel, numChans)
	for i := range chans {
		chans[i] = newRecvBudgetChannel(budget)
	}

	totalCap := func() int64 {
		var sum int64
		for _, ch := range chans {
			sum += int64(cap(ch.recving))
		}
		return sum
	}

	rejected := 0
	// Feed partial fragments round-robin until a channel drops its assembly.
	for round := 0; round < 100 && rejected == 0; round++ {
		for _, ch := range chans {
			_, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, packetSize)})
			require.NoError(t, err)
			if ch.recving == nil {
				rejected++
			}
			require.LessOrEqual(t, totalCap(), int64(budgetSize),
				"aggregate backing-array capacity must stay within the shared budget")
			require.Equal(t, totalCap(), budget.Used(),
				"the accounted total must equal the capacity actually held")
		}
	}

	require.Positive(t, rejected, "a channel breaching the shared budget must be rejected")
	require.LessOrEqual(t, budget.Used(), int64(budgetSize))
}

func awaitRecvError(t *testing.T, ch <-chan any) error {
	t.Helper()
	select {
	case value := <-ch:
		err, ok := value.(error)
		require.True(t, ok, "unexpected callback value %v", value)
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("connection did not close")
		return nil
	}
}

// newServerConnWithBudget starts a server-side MConnection over net.Pipe wired
// to the given shared budget, firing chOnErr when the connection errors.
func newServerConnWithBudget(
	ctx context.Context,
	t *testing.T,
	budget *RecvBudget,
	chOnErr chan any,
) (net.Conn, *MConnection) {
	t.Helper()
	return newServerConnWithAllowance(ctx, t, budget, 0, func(context.Context, ChannelID, []byte) {}, chOnErr)
}

// newServerConnWithAllowance is newServerConnWithBudget with a per-connection
// allowance and a custom onReceive.
func newServerConnWithAllowance(
	ctx context.Context,
	t *testing.T,
	budget *RecvBudget,
	allowance int64,
	onReceive receiveCbFunc,
	chOnErr chan any,
) (net.Conn, *MConnection) {
	t.Helper()
	server, client := net.Pipe()

	cfg := DefaultMConnConfig()
	cfg.RecvBudget = budget
	cfg.RecvConnAllowance = allowance
	chDescs := []*ChannelDescriptor{
		{ID: 0x01, Priority: 1, SendQueueCapacity: 1, RecvMessageCapacity: 1 << 20},
		{ID: 0x02, Priority: 1, SendQueueCapacity: 1, RecvMessageCapacity: int(allowance / 2)},
	}

	onError := func(ctx context.Context, err any) {
		select {
		case <-ctx.Done():
		case chOnErr <- err:
		}
	}

	mconn := NewMConnection(log.NewNopLogger(), server, chDescs, onReceive, onError, cfg)
	require.NoError(t, mconn.Start(ctx))
	return client, mconn
}

func writePacketMsg(t *testing.T, c net.Conn, data []byte, eof bool) {
	t.Helper()
	writeChannelPacketMsg(t, c, 0x01, data, eof)
}

func writeChannelPacketMsg(t *testing.T, c net.Conn, chID int32, data []byte, eof bool) {
	t.Helper()
	_, err := protoio.NewDelimitedWriter(c).
		WriteMsg(mustWrapPacket(&tmp2p.PacketMsg{ChannelID: chID, EOF: eof, Data: data}))
	require.NoError(t, err)
}

// Two connections share the budget. A denial on one channel must not
// interrupt the other channel or expose a partial message after recovery.
func TestRecvBudgetBoundsLiveConnections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The budget holds exactly one in-flight fragment; a second connection's
	// fragment then has no room and must be dropped.
	const frag = 1024 // one PacketMsg, under MaxPacketMsgPayloadSize
	budget := NewRecvBudget(frag)

	errA := make(chan any, 1)
	errB := make(chan any, 1)
	clientA, serverA := newServerConnWithBudget(ctx, t, budget, errA)
	got := make(chan []byte, 4)
	clientB, serverB := newServerConnWithAllowance(ctx, t, budget, 2*frag,
		func(_ context.Context, _ ChannelID, msg []byte) { got <- msg }, errB)
	t.Cleanup(waitAll(serverA, serverB))
	t.Cleanup(func() { _ = clientA.Close(); _ = clientB.Close() })

	// A: one partial fragment reserves the whole budget.
	writePacketMsg(t, clientA, make([]byte, frag), false)
	require.Eventually(t, func() bool { return budget.Used() == int64(frag) }, 5*time.Second, 5*time.Millisecond,
		"server A must reserve its assembly buffer against the shared budget")
	require.LessOrEqual(t, budget.Used(), int64(frag), "aggregate reservation must stay within the budget")

	// B can still receive a message on the channel with its own allowance.
	writePacketMsg(t, clientB, make([]byte, frag), false)
	writeChannelPacketMsg(t, clientB, 2, []byte("vote"), true)
	require.Equal(t, []byte("vote"), awaitReceived(t, got, errB))
	// Each delivery synchronizes the deadline read before the next write.
	require.False(t, serverB.assemblyDeadline.IsZero())
	require.Equal(t, int64(frag), budget.Used())

	// A completes: the entire reservation is returned to the budget.
	writePacketMsg(t, clientA, nil, true)
	require.Eventually(t, func() bool { return budget.Used() == 0 }, 5*time.Second, 5*time.Millisecond,
		"completing the message must release its budget exactly")

	writePacketMsg(t, clientB, []byte("tail"), true)
	writePacketMsg(t, clientB, []byte("next"), true)
	require.Equal(t, []byte("next"), awaitReceived(t, got, errB))
	require.True(t, serverB.assemblyDeadline.IsZero(), "discarded EOF left a deadline active")
}

// TestRecvBudgetReleasedOnConnectionTeardown asserts that a connection torn down
// mid-assembly returns its reservation. This exercises recvRoutine's
// release-on-exit path and fails if that release is removed.
func TestRecvBudgetReleasedOnConnectionTeardown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frag = 1024 // one PacketMsg, under MaxPacketMsgPayloadSize
	budget := NewRecvBudget(frag)
	errCh := make(chan any, 1)
	client, server := newServerConnWithBudget(ctx, t, budget, errCh)
	t.Cleanup(func() { _ = client.Close() })

	// A partial fragment leaves a reservation held mid-assembly.
	writePacketMsg(t, client, make([]byte, frag), false)
	require.Eventually(t, func() bool { return budget.Used() == int64(frag) }, 5*time.Second, 5*time.Millisecond,
		"the server must reserve its assembly buffer")

	// Tearing the connection down mid-assembly must return the reservation.
	server.Stop()
	require.Eventually(t, func() bool { return budget.Used() == 0 }, 5*time.Second, 5*time.Millisecond,
		"a connection torn down mid-assembly must release its budget")
}

// blockingReceive returns an onReceive that hands each message to got, then
// blocks like the transport's handoff until release is closed or ctx ends.
func blockingReceive(got chan<- []byte, release <-chan struct{}) receiveCbFunc {
	return func(ctx context.Context, _ ChannelID, msg []byte) {
		got <- msg
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
}

// awaitReceived returns the next message handed to onReceive, failing if the
// connection errors first or nothing arrives in time.
func awaitReceived(t *testing.T, got <-chan []byte, errCh <-chan any) []byte {
	t.Helper()
	select {
	case msg := <-got:
		return msg
	case <-errCh:
		t.Fatal("connection failed before the message was handed off")
	case <-time.After(5 * time.Second):
		t.Fatal("message not handed off")
	}
	return nil
}

// A completed message stays accounted until onReceive returns, i.e. until the
// router has taken it.
func TestRecvBudgetHeldUntilHandoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frag = 1024
	budget := NewRecvBudget(frag)
	got := make(chan []byte, 1)
	release := make(chan struct{})
	errCh := make(chan any, 1)
	client, server := newServerConnWithAllowance(ctx, t, budget, 0, blockingReceive(got, release), errCh)
	t.Cleanup(waitAll(server))
	t.Cleanup(func() { _ = client.Close() })

	writePacketMsg(t, client, make([]byte, frag), true)
	msg := awaitReceived(t, got, errCh)
	require.Len(t, msg, frag)
	require.Equal(t, int64(frag), budget.Used(), "a message waiting for handoff must stay accounted")

	close(release)
	require.Eventually(t, func() bool { return budget.Used() == 0 }, 5*time.Second, 5*time.Millisecond,
		"the reservation must be released once the message is taken")
}

// Closing the connection while a message waits for handoff releases it.
func TestRecvBudgetReleasedWhenClosedDuringHandoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frag = 1024
	budget := NewRecvBudget(frag)
	got := make(chan []byte, 1)
	errCh := make(chan any, 1)
	client, server := newServerConnWithAllowance(ctx, t, budget, 0, blockingReceive(got, nil), errCh)
	t.Cleanup(func() { _ = client.Close() })

	writePacketMsg(t, client, make([]byte, frag), true)
	awaitReceived(t, got, errCh)
	require.Equal(t, int64(frag), budget.Used())

	server.Stop()
	server.Wait()
	require.Zero(t, budget.Used(), "a message abandoned at close must release its reservation")
}

// With the shared budget held elsewhere, a connection still assembles messages
// that fit its own allowance, including one waiting for handoff.
func TestRecvConnAllowanceWhenBudgetPinned(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frag = 1024
	budget := NewRecvBudget(frag)
	require.True(t, budget.Reserve(frag), "another holder pins the whole shared budget")

	got := make(chan []byte, 1)
	release := make(chan struct{})
	errCh := make(chan any, 1)
	client, server := newServerConnWithAllowance(ctx, t, budget, 2*frag, blockingReceive(got, release), errCh)
	t.Cleanup(waitAll(server))
	t.Cleanup(func() { _ = client.Close() })

	writeChannelPacketMsg(t, client, 0x02, make([]byte, frag), true)
	select {
	case msg := <-got:
		require.Len(t, msg, frag)
	case <-errCh:
		t.Fatal("a message within the connection allowance must not be refused")
	case <-time.After(5 * time.Second):
		t.Fatal("message not delivered")
	}
	require.Equal(t, int64(frag), budget.Used(), "a waiting message must draw on the allowance, not the shared budget")
	close(release)
}

// A channel whose messages can outgrow the allowance must discard even
// a small message when the shared budget is full.
func TestRecvConnAllowanceOnlyForSmallChannels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frag = 1024
	budget := NewRecvBudget(frag)
	require.True(t, budget.Reserve(frag))

	errCh := make(chan any, 1)
	got := make(chan []byte, 2)
	client, server := newServerConnWithAllowance(ctx, t, budget, 4*frag,
		func(_ context.Context, _ ChannelID, msg []byte) { got <- msg }, errCh)
	t.Cleanup(waitAll(server))
	t.Cleanup(func() { _ = client.Close() })

	writePacketMsg(t, client, make([]byte, frag), true)
	writePacketMsg(t, client, nil, true)
	require.Empty(t, awaitReceived(t, got, errCh))
	require.True(t, server.assemblyDeadline.IsZero())
	require.Equal(t, int64(frag), budget.Used())
}

func TestRecvDiscardDeadline(t *testing.T) {
	budget := NewRecvBudget(1)
	errCh := make(chan any, 1)
	client, server := newServerConnWithBudget(t.Context(), t, budget, errCh)
	defer server.Wait()
	defer server.Stop()
	defer client.Close()

	writePacketMsg(t, client, []byte("first"), false)
	writePacketMsg(t, client, nil, false)
	require.True(t, server.assemblyTimer.Reset(0), "denied assembly needs a deadline")
	require.ErrorIs(t, awaitRecvError(t, errCh), errRecvAssemblyTimeout)
	server.Wait()
	require.Zero(t, budget.Used())
}

// While a buffer grows, the old and the new array are both live during the
// copy, so the reservation covers both.
func TestRecvPacketMsgGrowthReservesBothBuffers(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		eof   bool
		ok    bool
	}{
		// A partial message grows from 40 to 80 bytes.
		{limit: 119},
		{limit: 120, ok: true},
		// The final fragment needs only 40 + 60 bytes during the copy.
		{limit: 99, eof: true},
		{limit: 100, eof: true, ok: true},
	} {
		budget := NewRecvBudget(tc.limit)
		ch := newRecvBudgetChannel(budget)
		_, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 40)})
		require.NoError(t, err)
		msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: make([]byte, 20), EOF: tc.eof})
		if !tc.ok {
			require.NoError(t, err)
			require.Nil(t, msg)
			require.Zero(t, budget.Used())
			if tc.eof {
				msg, err = ch.recvPacketMsg(tmp2p.PacketMsg{Data: []byte("next"), EOF: true})
				require.NoError(t, err)
				require.Equal(t, []byte("next"), msg)
				ch.releaseRecv()
			}
			continue
		}
		require.NoError(t, err)
		if tc.eof {
			require.Len(t, msg, 60)
			require.Equal(t, int64(60), budget.Used())
			ch.releaseRecv()
			require.Zero(t, budget.Used())
		} else {
			require.Equal(t, int64(cap(ch.recving)), budget.Used(), "the old buffer is released after the copy")
		}
	}
}

// Assembly keeps every fragment's bytes in order across buffer growth.
func TestRecvPacketMsgAssemblesFragments(t *testing.T) {
	ch := newRecvBudgetChannel(NewRecvBudget(1 << 20))
	a, b := bytes.Repeat([]byte{0xA5}, 1000), bytes.Repeat([]byte{0x5A}, 3000)
	_, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: a})
	require.NoError(t, err)
	msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, Data: b, EOF: true})
	require.NoError(t, err)
	require.Equal(t, append(append([]byte{}, a...), b...), msg)
}

// An empty message is still delivered.
func TestRecvPacketMsgEmptyMessage(t *testing.T) {
	ch := newRecvBudgetChannel(NewRecvBudget(100))
	msg, err := ch.recvPacketMsg(tmp2p.PacketMsg{ChannelID: 0x01, EOF: true})
	require.NoError(t, err)
	require.NotNil(t, msg)
	require.Empty(t, msg)
}

// A panic while handing a message off still returns its reservation.
func TestRecvBudgetReleasedWhenHandoffPanics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frag = 1024
	budget := NewRecvBudget(frag)
	errCh := make(chan any, 1)
	client, server := newServerConnWithAllowance(ctx, t, budget, 0,
		func(context.Context, ChannelID, []byte) { panic("handoff failed") }, errCh)
	t.Cleanup(func() { _ = client.Close() })

	writePacketMsg(t, client, make([]byte, frag), true)
	require.ErrorContains(t, awaitRecvError(t, errCh), "handoff failed")
	server.Stop()
	server.Wait()
	require.Zero(t, budget.Used(), "a message whose handoff panicked must release its reservation")
}
