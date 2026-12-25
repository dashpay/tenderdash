package conn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"runtime/debug"
	"sync/atomic"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	"github.com/cosmos/gogoproto/proto"

	"github.com/dashpay/tenderdash/internal/libs/flowrate"
	"github.com/dashpay/tenderdash/internal/libs/protoio"
	"github.com/dashpay/tenderdash/internal/libs/timer"
	"github.com/dashpay/tenderdash/libs/log"
	tmmath "github.com/dashpay/tenderdash/libs/math"
	"github.com/dashpay/tenderdash/libs/service"
	tmp2p "github.com/dashpay/tenderdash/proto/tendermint/p2p"
)

const (
	// mirrors MaxPacketMsgPayloadSize from config/config.go
	defaultMaxPacketMsgPayloadSize = 1400

	numBatchPacketMsgs = 10
	minReadBufferSize  = 1024
	minWriteBufferSize = 65536
	updateStats        = 2 * time.Second

	// some of these defaults are written in the user config
	// flushThrottle, sendRate, recvRate
	// TODO: remove values present in config
	defaultFlushThrottle = 100 * time.Millisecond

	defaultSendQueueCapacity   = 1
	defaultRecvBufferCapacity  = 4096
	defaultRecvMessageCapacity = 22020096      // 21MB
	defaultSendRate            = int64(512000) // 500KB/s
	defaultRecvRate            = int64(512000) // 500KB/s
	defaultSendTimeout         = 10 * time.Second
	defaultPingInterval        = 60 * time.Second
	defaultPongTimeout         = 90 * time.Second
	defaultRecvConnAllowance   = int64(2 << 20) // 2 MiB
)

var errRecvAssemblyTimeout = errors.New("receive assembly timeout")

type receiveCbFunc func(ctx context.Context, chID ChannelID, msgBytes []byte)
type errorCbFunc func(context.Context, interface{})

/*
Each peer has one `MConnection` (multiplex connection) instance.

__multiplex__ *noun* a system or signal involving simultaneous transmission of
several messages along a single channel of communication.

Each `MConnection` handles message transmission on multiple abstract communication
`Channel`s.  Each channel has a globally unique byte id.
The byte id and the relative priorities of each `Channel` are configured upon
initialization of the connection.

There are two methods for sending messages:

	func (m MConnection) Send(chID byte, msgBytes []byte) bool {}

`Send(chID, msgBytes)` is a blocking call that waits until `msg` is
successfully queued for the channel with the given id byte `chID`, or until the
request times out.  The message `msg` is serialized using Protobuf.

Inbound message bytes are handled with an onReceive callback function.
*/
type MConnection struct {
	service.BaseService
	logger log.Logger

	conn          net.Conn
	bufConnReader *bufio.Reader
	bufConnWriter *bufio.Writer
	sendMonitor   *flowrate.Monitor
	recvMonitor   *flowrate.Monitor
	send          chan struct{}
	pong          chan struct{}
	channels      []*channel
	channelsIdx   map[ChannelID]*channel
	onReceive     receiveCbFunc
	onError       errorCbFunc
	errored       uint32
	config        MConnConfig

	// doneRecvRoutine lets the owner collect malformed input after teardown.
	doneRecvRoutine chan struct{}

	// peerInputErr is a malformed authenticated frame, recorded before Stop.
	peerInputErr atomic.Pointer[error]

	// recvAllowance is the unreserved part of config.RecvConnAllowance. Only
	// recvRoutine uses it.
	recvAllowance int64

	// recvRoutine maintains the earliest unfinished assembly deadline.
	// sendRoutine waits on the timer even while recvRoutine blocks on I/O.
	assemblyDeadline time.Time
	assemblyTimer    *time.Timer

	stopSignal <-chan struct{}

	flushTimer *timer.ThrottleTimer // flush writes as necessary but throttled.
	pingTimer  *time.Ticker         // send pings periodically

	// close conn if pong is not received in pongTimeout
	lastMsgRecv struct {
		sync.Mutex
		at time.Time
	}

	chStatsTimer *time.Ticker // update channel stats periodically

	created time.Time // time of creation

	_maxPacketMsgSize int
}

// MConnConfig is a MConnection configuration.
type MConnConfig struct {
	SendRate int64 `mapstructure:"send_rate"`
	RecvRate int64 `mapstructure:"recv_rate"`

	// Maximum payload size
	MaxPacketMsgPayloadSize int `mapstructure:"max_packet_msg_payload_size"`

	// Interval to flush writes (throttled)
	FlushThrottle time.Duration `mapstructure:"flush_throttle"`

	// Interval to send pings
	PingInterval time.Duration `mapstructure:"ping_interval"`

	// Maximum wait time for pongs
	PongTimeout time.Duration `mapstructure:"pong_timeout"`

	// RecvBudget, when set, is a byte accounter shared by every connection that
	// bounds total receive-path message-assembly memory. A nil budget disables
	// the bound.
	RecvBudget *RecvBudget `mapstructure:"-"`

	// RecvConnAllowance is each connection's private share of assembly memory,
	// used before RecvBudget by channels whose largest message fits in half of
	// it, so a connection can still assemble small messages, such as votes,
	// while other connections hold the whole shared budget.
	RecvConnAllowance int64 `mapstructure:"-"`

	// Process/Transport Start time
	StartTime time.Time `mapstructure:",omitempty"`
}

// DefaultMConnConfig returns the default config.
func DefaultMConnConfig() MConnConfig {
	return MConnConfig{
		SendRate:                defaultSendRate,
		RecvRate:                defaultRecvRate,
		MaxPacketMsgPayloadSize: defaultMaxPacketMsgPayloadSize,
		FlushThrottle:           defaultFlushThrottle,
		PingInterval:            defaultPingInterval,
		PongTimeout:             defaultPongTimeout,
		RecvConnAllowance:       defaultRecvConnAllowance,
		StartTime:               time.Now(),
	}
}

// NewMConnection wraps net.Conn and creates multiplex connection with a config
func NewMConnection(
	logger log.Logger,
	conn net.Conn,
	chDescs []*ChannelDescriptor,
	onReceive receiveCbFunc,
	onError errorCbFunc,
	config MConnConfig,
) *MConnection {
	mconn := &MConnection{
		logger:        logger,
		conn:          conn,
		bufConnReader: bufio.NewReaderSize(conn, minReadBufferSize),
		bufConnWriter: bufio.NewWriterSize(conn, minWriteBufferSize),
		sendMonitor:   flowrate.New(config.StartTime, 0, 0),
		recvMonitor:   flowrate.New(config.StartTime, 0, 0),
		send:          make(chan struct{}, 1),
		pong:          make(chan struct{}, 1),
		onReceive:     onReceive,
		onError:       onError,
		config:        config,
		created:       time.Now(),
		recvAllowance: config.RecvConnAllowance,
	}

	mconn.BaseService = *service.NewBaseService(logger, "MConnection", mconn)

	// Create channels
	var channelsIdx = map[ChannelID]*channel{}
	var channels = []*channel{}

	for _, desc := range chDescs {
		channel := newChannel(mconn, *desc)
		channelsIdx[channel.desc.ID] = channel
		channels = append(channels, channel)
	}
	mconn.channels = channels
	mconn.channelsIdx = channelsIdx

	// maxPacketMsgSize() is a bit heavy, so call just once
	mconn._maxPacketMsgSize = mconn.maxPacketMsgSize()

	return mconn
}

type errorContextKey struct{}

// Start preserves the caller's context for error notification after I/O stops.
func (c *MConnection) Start(ctx context.Context) error {
	return c.BaseService.Start(context.WithValue(ctx, errorContextKey{}, ctx))
}

// OnStart implements BaseService
func (c *MConnection) OnStart(ctx context.Context) error {
	c.flushTimer = timer.NewThrottleTimer("flush", c.config.FlushThrottle)
	c.pingTimer = time.NewTicker(c.config.PingInterval)
	c.chStatsTimer = time.NewTicker(updateStats)
	c.assemblyTimer = time.NewTimer(c.config.PongTimeout)
	c.assemblyTimer.Stop()
	c.doneRecvRoutine = make(chan struct{})
	c.stopSignal = ctx.Done()
	c.setRecvLastMsgAt(time.Now())
	c.Go(ctx, c.sendRoutine)
	if !c.Go(ctx, c.recvRoutine) {
		close(c.doneRecvRoutine)
	}
	return nil
}

func (c *MConnection) setRecvLastMsgAt(t time.Time) {
	c.lastMsgRecv.Lock()
	defer c.lastMsgRecv.Unlock()
	c.lastMsgRecv.at = t
}

func (c *MConnection) getLastMessageAt() time.Time {
	c.lastMsgRecv.Lock()
	defer c.lastMsgRecv.Unlock()
	return c.lastMsgRecv.at
}

// OnStop closes the socket to interrupt pending reads and writes.
func (c *MConnection) OnStop() {
	c.flushTimer.Stop()
	c.pingTimer.Stop()
	c.chStatsTimer.Stop()
	c.conn.Close()
}

func (c *MConnection) String() string {
	return fmt.Sprintf("MConn{%v}", c.conn.RemoteAddr())
}

// setWriteDeadline bounds the socket writes that follow, so a peer that stops
// reading cannot block sendRoutine past the pong timeout.
func (c *MConnection) setWriteDeadline() error {
	return c.conn.SetWriteDeadline(time.Now().Add(c.config.PongTimeout))
}

func (c *MConnection) flush() error {
	if err := c.setWriteDeadline(); err != nil {
		return err
	}
	return c.bufConnWriter.Flush()
}

// Catch panics, usually caused by remote disconnects.
func (c *MConnection) _recover(ctx context.Context) {
	if r := recover(); r != nil {
		c.logger.Error("MConnection panicked", "err", r, "stack", string(debug.Stack()))
		c.stopForError(ctx, fmt.Errorf("recovered from panic: %v", r))
	}
}

func (c *MConnection) stopForError(ctx context.Context, r interface{}) {
	c.Stop()

	if atomic.CompareAndSwapUint32(&c.errored, 0, 1) {
		if c.onError != nil {
			if parent, ok := ctx.Value(errorContextKey{}).(context.Context); ok {
				ctx = parent
			}
			c.onError(ctx, r)
		}
	}
}

// Queues a message to be sent to channel.
func (c *MConnection) Send(chID ChannelID, msgBytes []byte) bool {
	return c.SendWithCompletion(chID, msgBytes, nil, nil)
}

// SendWithCompletion queues a message, reports each packet write, and calls
// onSent after its final packet has been written to the buffered connection.
func (c *MConnection) SendWithCompletion(chID ChannelID, msgBytes []byte, onProgress, onSent func()) bool {
	if !c.IsRunning() {
		return false
	}

	// c.logger.Trace("Send", "channel", chID, "conn", c, "msgBytes", msgBytes)

	// Send message to channel.
	channel, ok := c.channelsIdx[chID]
	if !ok {
		c.logger.Error("Cannot send bytes to unknown channel", "channel", chID)
		return false
	}

	success := channel.sendBytesWithCompletion(msgBytes, onProgress, onSent)
	if success {
		// Wake up sendRoutine if necessary
		select {
		case c.send <- struct{}{}:
		default:
		}
	} else {
		c.logger.Debug("Send failed", "channel", chID, "conn", c, "msgBytes", msgBytes)
	}
	return success
}

// sendRoutine polls for packets to send from channels.
func (c *MConnection) sendRoutine(ctx context.Context) {
	defer c._recover(ctx)
	protoWriter := protoio.NewDelimitedWriter(c.bufConnWriter)

	pongTimeout := time.NewTicker(c.config.PongTimeout)
	defer pongTimeout.Stop()
FOR_LOOP:
	for {
		var _n int
		var err error
	SELECTION:
		select {
		case <-c.flushTimer.Ch:
			// NOTE: flushTimer.Set() must be called every time
			// something is written to .bufConnWriter.
			err = c.flush()
		case <-c.chStatsTimer.C:
			for _, channel := range c.channels {
				channel.updateStats()
			}
		case <-c.pingTimer.C:
			if err = c.setWriteDeadline(); err != nil {
				break SELECTION
			}
			_n, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPing{}))
			if err != nil {
				break SELECTION
			}
			c.sendMonitor.Update(_n)
			err = c.flush()
		case <-c.pong:
			if err = c.setWriteDeadline(); err != nil {
				break SELECTION
			}
			_n, err = protoWriter.WriteMsg(mustWrapPacket(&tmp2p.PacketPong{}))
			if err != nil {
				break SELECTION
			}
			c.sendMonitor.Update(_n)
			err = c.flush()
		case <-ctx.Done():
			break FOR_LOOP
		case <-c.assemblyTimer.C:
			err = errRecvAssemblyTimeout
		case <-pongTimeout.C:
			// the point of the pong timer is to check to
			// see if we've seen a message recently, so we
			// want to make sure that we escape this
			// select statement on an interval to ensure
			// that we avoid hanging on to dead
			// connections for too long.
			break SELECTION
		case <-c.send:
			// Send some PacketMsgs
			eof := c.sendSomePacketMsgs(ctx)
			if !eof {
				// Keep sendRoutine awake.
				select {
				case c.send <- struct{}{}:
				default:
				}
			}
		}

		if time.Since(c.getLastMessageAt()) > c.config.PongTimeout {
			err = errors.New("pong timeout")
		}

		// Stop closes the connection after canceling ctx; the write errors that
		// follow are not connection failures.
		if ctx.Err() != nil {
			break FOR_LOOP
		}
		if err != nil {
			c.logger.Error("Connection failed @ sendRoutine", "conn", c, "err", err)
			c.stopForError(ctx, err)
			break FOR_LOOP
		}
	}
}

// Returns true if messages from channels were exhausted.
// Blocks in accordance to .sendMonitor throttling.
func (c *MConnection) sendSomePacketMsgs(ctx context.Context) bool {
	// Block until .sendMonitor says we can write.
	// Once we're ready we send more than we asked for,
	// but amortized it should even out.
	c.sendMonitor.Limit(c._maxPacketMsgSize, c.config.SendRate, true)

	// Packet writes flush on their own once the write buffer is full.
	if err := c.setWriteDeadline(); err != nil {
		// Stop may close the connection while Limit waits.
		if ctx.Err() == nil {
			c.logger.Error("Failed to set write deadline", "err", err)
			c.stopForError(ctx, err)
		}
		return true
	}

	// Now send some PacketMsgs.
	for i := 0; i < numBatchPacketMsgs; i++ {
		if c.sendPacketMsg(ctx) {
			return true
		}
	}
	return false
}

// Returns true if messages from channels were exhausted.
func (c *MConnection) sendPacketMsg(ctx context.Context) bool {
	// Choose a channel to create a PacketMsg from.
	// The chosen channel will be the one whose recentlySent/priority is the least.
	var leastRatio float32 = math.MaxFloat32
	var leastChannel *channel
	for _, channel := range c.channels {
		// If nothing to send, skip this channel
		if !channel.isSendPending() {
			continue
		}
		// Get ratio, and keep track of lowest ratio.
		ratio := float32(channel.recentlySent) / float32(channel.desc.Priority)
		if ratio < leastRatio {
			leastRatio = ratio
			leastChannel = channel
		}
	}

	// Nothing to send?
	if leastChannel == nil {
		return true
	}
	// c.logger.Info("Found a msgPacket to send")

	// Make & send a PacketMsg from this channel
	_n, err := leastChannel.writePacketMsgTo(c.bufConnWriter)
	if err != nil {
		// Stop may close the connection during the write.
		if ctx.Err() == nil {
			c.logger.Error("Failed to write PacketMsg", "err", err)
			c.stopForError(ctx, err)
		}
		return true
	}
	c.sendMonitor.Update(_n)
	c.flushTimer.Set()
	return false
}

// recvRoutine reads PacketMsgs and reconstructs the message using the channels' "recving" buffer.
// After a whole message has been assembled, it's pushed to onReceive().
// Blocks depending on how the connection is throttled.
// Otherwise, it never blocks.
func (c *MConnection) recvRoutine(ctx context.Context) {
	defer close(c.doneRecvRoutine) // runs last, after _recover
	defer c._recover(ctx)
	defer c.assemblyTimer.Stop()
	defer c.releaseRecvBudget() // return any mid-assembly reservations on exit

	protoReader := protoio.NewDelimitedReader(c.bufConnReader, c._maxPacketMsgSize)

FOR_LOOP:
	for {
		select {
		case <-ctx.Done():
			break FOR_LOOP
		default:
		}

		// Block until .recvMonitor says we can read.
		c.recvMonitor.Limit(c._maxPacketMsgSize, c.config.RecvRate, true)

		// Peek into bufConnReader for debugging
		/*
			if numBytes := c.bufConnReader.Buffered(); numBytes > 0 {
				bz, err := c.bufConnReader.Peek(tmmath.MinInt(numBytes, 100))
				if err == nil {
					// return
				} else {
					c.logger.Debug("error peeking connection buffer", "err", err)
					// return nil
				}
				c.logger.Info("Peek connection buffer", "numBytes", numBytes, "bz", bz)
			}
		*/

		// Read packet type
		var packet tmp2p.Packet

		_n, err := protoReader.ReadMsg(&packet)
		c.recvMonitor.Update(_n)
		if err != nil {
			if errors.Is(err, protoio.ErrMalformedMsg) {
				// Before Stop makes teardown observable; see PeerInputError.
				c.peerInputErr.Store(&err)
			}
			if ctx.Err() != nil {
				break FOR_LOOP
			}

			if err == io.EOF {
				c.logger.Info("Connection is closed @ recvRoutine (likely by the other side)", "conn", c)
			} else {
				c.logger.Debug("Connection failed @ recvRoutine (reading byte)", "conn", c, "err", err)
			}
			c.stopForError(ctx, err)
			break FOR_LOOP
		}

		now := time.Now()
		// A buffered EOF must not cancel an expired timer before sendRoutine sees it.
		if !c.assemblyDeadline.IsZero() && !now.Before(c.assemblyDeadline) {
			if ctx.Err() == nil {
				c.logger.Debug("Connection failed @ recvRoutine", "conn", c, "err", errRecvAssemblyTimeout)
				c.stopForError(ctx, errRecvAssemblyTimeout)
			}
			break FOR_LOOP
		}
		c.setRecvLastMsgAt(now)

		// Read more depending on packet type.
		switch pkt := packet.Sum.(type) {
		case *tmp2p.Packet_PacketPing:
			// TODO: prevent abuse, as they cause flush()'s.
			// https://github.com/dashpay/tenderdash/issues/1190
			select {
			case c.pong <- struct{}{}:
			default:
				// never block
			}
		case *tmp2p.Packet_PacketPong:
			// do nothing, we updated the "last message
			// received" timestamp above, so we can ignore
			// this message
		case *tmp2p.Packet_PacketMsg:
			if pkt.PacketMsg.ChannelID < 0 || pkt.PacketMsg.ChannelID > math.MaxUint16 {
				// Outside ChannelID's range, so no conforming sender produced it, unlike
				// a channel this build does not know. Recorded before Stop; see
				// PeerInputError.
				err := fmt.Errorf("%w: channel ID %d out of range", protoio.ErrMalformedMsg, pkt.PacketMsg.ChannelID)
				c.peerInputErr.Store(&err)
				c.logger.Debug("Connection failed @ recvRoutine", "conn", c, "err", err)
				c.stopForError(ctx, err)
				break FOR_LOOP
			}
			channelID := ChannelID(pkt.PacketMsg.ChannelID)
			channel, ok := c.channelsIdx[channelID]
			if pkt.PacketMsg.ChannelID > math.MaxUint8 || !ok || channel == nil {
				err := fmt.Errorf("unknown channel %X", pkt.PacketMsg.ChannelID)
				c.logger.Debug("Connection failed @ recvRoutine", "conn", c, "err", err)
				c.stopForError(ctx, err)
				break FOR_LOOP
			}

			// Stop timing at EOF, before the final copy or router handoff.
			if pkt.PacketMsg.EOF {
				c.updateAssemblyDeadline(channel, true, now)
			}
			msgBytes, err := channel.recvPacketMsg(*pkt.PacketMsg)
			if err != nil {
				if ctx.Err() == nil {
					c.logger.Debug("Connection failed @ recvRoutine", "conn", c, "err", err)
					c.stopForError(ctx, err)
				}
				break FOR_LOOP
			}
			if !pkt.PacketMsg.EOF {
				c.updateAssemblyDeadline(channel, false, now)
			} else if msgBytes != nil {
				// c.logger.Trace("Received bytes", "chID", channelID, "msgBytes", msgBytes)
				// NOTE: This means the reactor.Receive runs in the same thread as the p2p recv routine
				c.onReceive(ctx, channelID, msgBytes)
				// The message stays accounted until onReceive has handed it off.
				channel.releaseRecv()
			}
		default:
			err := fmt.Errorf("unknown message type %v", reflect.TypeOf(packet))
			c.logger.Error("Connection failed @ recvRoutine", "conn", c, "err", err)
			c.stopForError(ctx, err)
			break FOR_LOOP
		}
	}

}

// maxPacketMsgSize returns a maximum size of PacketMsg
func (c *MConnection) maxPacketMsgSize() int {
	bz, err := proto.Marshal(mustWrapPacket(&tmp2p.PacketMsg{
		ChannelID: 0x01,
		EOF:       true,
		Data:      make([]byte, c.config.MaxPacketMsgPayloadSize),
	}))
	if err != nil {
		panic(err)
	}
	return len(bz)
}

type ChannelStatus struct {
	ID                byte
	SendQueueCapacity int
	SendQueueSize     int
	Priority          int
	RecentlySent      int64
}

// -----------------------------------------------------------------------------
// ChannelID is an arbitrary channel ID.
type ChannelID uint16

type ChannelDescriptor struct {
	ID       ChannelID
	Priority int

	// TODO: Remove once p2p refactor is complete.
	SendQueueCapacity int
	// RecvMessageCapacity defines the max message size for a given p2p Channel.
	RecvMessageCapacity int

	// RecvBufferCapacity defines the max number of inbound messages for a
	// given p2p Channel queue.
	RecvBufferCapacity int

	// RecvQueueBytes bounds the bytes of inbound messages the router holds for
	// the channel until its reactor takes them; messages over it are dropped.
	// Zero selects room for two maximum-size messages, at least 16 MiB. One peer
	// may hold two thirds of it, or one maximum-size message plus 1 MiB if that
	// is more. Router.SetRecvResponseSize replaces it.
	RecvQueueBytes int64

	// Human readable name of the channel, used in logging and
	// diagnostics.
	Name string

	// Timeout for enqueue operations on the incoming queue.
	// It is applied to all messages received from remote peer
	// and delievered to this channel.
	// When timeout expires, messages will be silently dropped.
	//
	// If zero, enqueue operations will not time out.
	EnqueueTimeout time.Duration

	// DropOnFullPeerQueue drops an outbound message, instead of waiting, when
	// the recipient peer's queue is full, so one slow peer cannot stall the
	// channel for every other peer. Use only for channels whose messages are
	// repeated or advisory. Messages dropped because the queue is full are
	// counted; drops for a closed queue are logged at debug.
	DropOnFullPeerQueue bool
}

func (chDesc ChannelDescriptor) FillDefaults() (filled ChannelDescriptor) {
	if chDesc.SendQueueCapacity == 0 {
		chDesc.SendQueueCapacity = defaultSendQueueCapacity
	}
	if chDesc.RecvBufferCapacity == 0 {
		chDesc.RecvBufferCapacity = defaultRecvBufferCapacity
	}
	if chDesc.RecvMessageCapacity == 0 {
		chDesc.RecvMessageCapacity = defaultRecvMessageCapacity
	}

	filled = chDesc
	return
}

// NOTE: not goroutine-safe.
type channel struct {
	// Exponential moving average.
	// This field must be accessed atomically.
	// It is first in the struct to ensure correct alignment.
	// See https://github.com/dashpay/tenderdash/issues/7000.
	recentlySent int64

	conn          *MConnection
	desc          ChannelDescriptor
	sendQueue     chan outboundMessage
	sendQueueSize int32 // atomic.
	recving       []byte
	sending       outboundMessage

	maxPacketMsgPayloadSize int

	// recvBudget is the connection-shared receive-path byte budget; nil disables
	// it. recvRes is what this channel holds for its message, released on
	// discard, handoff or teardown. recvOwnOK lets the channel use the connection
	// allowance: its buffer, old and new while growing, always fits in it.
	recvBudget       *RecvBudget
	recvRes          recvReservation
	recvOwnOK        bool
	discarded        int // bytes skipped since admission failed, including the buffered prefix
	assemblyDeadline time.Time

	logger log.Logger
}

type outboundMessage struct {
	bytes      []byte
	onProgress func()
	onSent     func()
}

func newChannel(conn *MConnection, desc ChannelDescriptor) *channel {
	desc = desc.FillDefaults()
	if desc.Priority <= 0 {
		panic("Channel default priority must be a positive integer")
	}
	return &channel{
		conn:      conn,
		desc:      desc,
		sendQueue: make(chan outboundMessage, desc.SendQueueCapacity),
		// recving is allocated lazily on the first fragment, so an idle channel
		// holds no assembly memory and reserves nothing against the shared budget.
		maxPacketMsgPayloadSize: conn.config.MaxPacketMsgPayloadSize,
		recvBudget:              conn.config.RecvBudget,
		recvOwnOK:               int64(desc.RecvMessageCapacity) <= conn.config.RecvConnAllowance/2,
		logger:                  conn.logger,
	}
}

func (ch *channel) sendBytesWithCompletion(bytes []byte, onProgress, onSent func()) bool {
	select {
	case ch.sendQueue <- outboundMessage{bytes: bytes, onProgress: onProgress, onSent: onSent}:
		atomic.AddInt32(&ch.sendQueueSize, 1)
		return true
	case <-time.After(defaultSendTimeout):
		return false
	case <-ch.conn.stopSignal:
		return false
	}
}

// Returns true if any PacketMsgs are pending to be sent.
// Call before calling nextPacketMsg()
// Goroutine-safe
func (ch *channel) isSendPending() bool {
	if len(ch.sending.bytes) == 0 {
		if len(ch.sendQueue) == 0 {
			return false
		}
		ch.sending = <-ch.sendQueue
	}
	return true
}

// Creates a new PacketMsg to send.
// Not goroutine-safe
func (ch *channel) nextPacketMsg() tmp2p.PacketMsg {
	packet := tmp2p.PacketMsg{ChannelID: int32(ch.desc.ID)}
	maxSize := ch.maxPacketMsgPayloadSize
	packet.Data = ch.sending.bytes[:tmmath.MinInt(maxSize, len(ch.sending.bytes))]
	if len(ch.sending.bytes) <= maxSize {
		packet.EOF = true
		ch.sending.bytes = nil
		atomic.AddInt32(&ch.sendQueueSize, -1) // decrement sendQueueSize
	} else {
		packet.EOF = false
		ch.sending.bytes = ch.sending.bytes[tmmath.MinInt(maxSize, len(ch.sending.bytes)):]
	}
	return packet
}

// Writes next PacketMsg to w and updates c.recentlySent.
// Not goroutine-safe
func (ch *channel) writePacketMsgTo(w io.Writer) (n int, err error) {
	packet := ch.nextPacketMsg()
	n, err = protoio.NewDelimitedWriter(w).WriteMsg(mustWrapPacket(&packet))
	atomic.AddInt64(&ch.recentlySent, int64(n))
	if err == nil && ch.sending.onProgress != nil {
		ch.sending.onProgress()
	}
	if err == nil && packet.EOF && ch.sending.onSent != nil {
		onSent := ch.sending.onSent
		ch.sending.onSent = nil
		onSent()
	}
	return
}

// recvPacketMsg returns a complete message owned by the caller, or nil
// for an incomplete or discarded message. Only recvRoutine calls it.
func (ch *channel) recvPacketMsg(packet tmp2p.PacketMsg) ([]byte, error) {
	recvCap := ch.desc.RecvMessageCapacity
	received := len(ch.recving) + ch.discarded
	if len(packet.Data) > recvCap-received {
		return nil, fmt.Errorf("received message exceeds available capacity of %d bytes", recvCap)
	}
	received += len(packet.Data)
	if ch.discarded > 0 {
		ch.discarded = received
		if packet.EOF {
			ch.discarded = 0
		}
		return nil, nil
	}
	// Account the backing-array capacity (the memory actually held, which append
	// over-allocates), reserving the growth against the shared budget before the
	// buffer is enlarged so the configured limit bounds real assembly memory.
	if received > cap(ch.recving) {
		newCap := received
		if !packet.EOF {
			newCap = growRecvCap(cap(ch.recving), received, recvCap)
		}
		// Both arrays are live during the copy: reserve the new one in full and
		// release the old one afterwards.
		res, ok := ch.reserveRecv(int64(newCap))
		if !ok {
			// Growth always needs positive space. Keep only the byte count
			// until EOF so a later fragment cannot start a new message.
			ch.recving = nil
			ch.releaseRecv()
			if !packet.EOF {
				ch.discarded = received
			}
			ch.logger.Debug("Dropped message due to insufficient receive budget",
				"channel", ch.desc.ID, "received", received, "requested_capacity", newCap)
			return nil, nil
		}
		grown := make([]byte, len(ch.recving), newCap)
		copy(grown, ch.recving)
		ch.recving = grown
		ch.releaseRes(ch.recvRes)
		ch.recvRes = res
	}
	ch.recving = append(ch.recving, packet.Data...)
	if packet.EOF {
		msgBytes := ch.recving
		if msgBytes == nil {
			msgBytes = []byte{} // an empty message is still a message
		}
		// The reservation stays with the message until releaseRecv.
		ch.recving = nil
		return msgBytes, nil
	}
	return nil, nil
}

// recvReservation is an amount of assembly memory and the part of it taken
// from the shared budget; the rest comes from the connection allowance.
type recvReservation struct {
	total, shared int64
}

// reserveRecv reserves n bytes, from the connection allowance first when the
// channel may use it and from the shared budget for the rest.
func (ch *channel) reserveRecv(n int64) (recvReservation, bool) {
	var own int64
	if ch.recvOwnOK {
		own = min(n, ch.conn.recvAllowance)
	}
	if !ch.recvBudget.Reserve(n - own) {
		return recvReservation{}, false
	}
	ch.conn.recvAllowance -= own
	return recvReservation{total: n, shared: n - own}, true
}

func (ch *channel) releaseRes(r recvReservation) {
	ch.recvBudget.Release(r.shared)
	ch.conn.recvAllowance += r.total - r.shared
}

// releaseRecv returns the channel's whole reservation.
func (ch *channel) releaseRecv() {
	ch.releaseRes(ch.recvRes)
	ch.recvRes = recvReservation{}
}

// growRecvCap returns the capacity to allocate for an assembly buffer growing
// from oldCap to hold at least needed bytes. It doubles for amortized O(n)
// growth and never exceeds maxCap (the channel's RecvMessageCapacity), which is
// always >= needed because the caller enforces that bound first.
func growRecvCap(oldCap, needed, maxCap int) int {
	newCap := oldCap * 2
	if newCap < needed {
		newCap = needed
	}
	if newCap > maxCap {
		newCap = maxCap
	}
	return newCap
}

// Allow one pong timeout plus a full channel message at the receive rate,
// rounding up to seconds. A zero rate disables rate limiting.
func (cfg MConnConfig) assemblyTimeout(capacity int) time.Duration {
	if cfg.RecvRate <= 0 {
		return cfg.PongTimeout
	}
	seconds := 1 + (int64(capacity)-1)/cfg.RecvRate
	if seconds > int64((math.MaxInt64-cfg.PongTimeout)/time.Second) {
		return math.MaxInt64
	}
	return cfg.PongTimeout + time.Duration(seconds)*time.Second
}

// The first shared reservation or denial starts a fixed deadline through
// EOF, even if the buffer is later released or fits in the allowance.
func (c *MConnection) updateAssemblyDeadline(ch *channel, eof bool, now time.Time) {
	if eof {
		if ch.assemblyDeadline.IsZero() {
			return
		}
		ch.assemblyDeadline = time.Time{}
	} else {
		if !ch.assemblyDeadline.IsZero() || (ch.recvRes.shared == 0 && ch.discarded == 0) ||
			c.config.RecvBudget == nil || c.config.RecvBudget.limit == 0 {
			return
		}
		ch.assemblyDeadline = now.Add(c.config.assemblyTimeout(ch.desc.RecvMessageCapacity))
	}

	var earliest time.Time
	for _, other := range c.channels {
		if d := other.assemblyDeadline; !d.IsZero() && (earliest.IsZero() || d.Before(earliest)) {
			earliest = d
		}
	}
	c.assemblyDeadline = earliest
	if earliest.IsZero() {
		c.assemblyTimer.Stop()
	} else {
		c.assemblyTimer.Reset(time.Until(earliest))
	}
}

// releaseRecvBudget returns every channel's outstanding reservation and
// detaches the buffers. It runs in recvRoutine, the sole mutator of the
// reservations, so a connection torn down mid-assembly or during a handoff
// does not leak budget.
func (c *MConnection) releaseRecvBudget() {
	for _, ch := range c.channels {
		if ch.recvRes.total > 0 {
			ch.recving = nil
			ch.releaseRecv()
		}
	}
}

// Call this periodically to update stats for throttling purposes.
// Not goroutine-safe
func (ch *channel) updateStats() {
	// Exponential decay of stats.
	// TODO: optimize.
	atomic.StoreInt64(&ch.recentlySent, int64(float64(atomic.LoadInt64(&ch.recentlySent))*0.8))
}

//----------------------------------------
// Packet

// mustWrapPacket takes a packet kind (oneof) and wraps it in a tmp2p.Packet message.
func mustWrapPacket(pb proto.Message) *tmp2p.Packet {
	var msg tmp2p.Packet

	switch pb := pb.(type) {
	case *tmp2p.Packet: // already a packet
		msg = *pb
	case *tmp2p.PacketPing:
		msg = tmp2p.Packet{
			Sum: &tmp2p.Packet_PacketPing{
				PacketPing: pb,
			},
		}
	case *tmp2p.PacketPong:
		msg = tmp2p.Packet{
			Sum: &tmp2p.Packet_PacketPong{
				PacketPong: pb,
			},
		}
	case *tmp2p.PacketMsg:
		msg = tmp2p.Packet{
			Sum: &tmp2p.Packet_PacketMsg{
				PacketMsg: pb,
			},
		}
	default:
		panic(fmt.Errorf("unknown packet type %T", pb))
	}

	return &msg
}

// PeerInputError waits for the receive routine to exit and returns the
// malformed-frame failure it recorded, or nil. The failure is recorded before
// the connection stops, so it survives losing the first-error race to another
// failure. Call it only after Start; it returns once Stop closes the connection.
func (c *MConnection) PeerInputError() error {
	if c.doneRecvRoutine == nil {
		return nil // never started
	}
	<-c.doneRecvRoutine
	if err := c.peerInputErr.Load(); err != nil {
		return *err
	}
	return nil
}
