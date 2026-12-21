package client

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/mocks"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const testChannelID = 0x1

type ChannelTestSuite struct {
	suite.Suite

	height      int64
	peerID      types.NodeID
	fakeClock   *clockwork.FakeClock
	p2pChannel  *mocks.Channel
	client      *Client
	response    *bcproto.BlockResponse
	descriptors map[p2p.ChannelID]*p2p.ChannelDescriptor
}

func TestChannelTestSuite(t *testing.T) {
	suite.Run(t, new(ChannelTestSuite))
}

func (suite *ChannelTestSuite) SetupSuite() {
	suite.descriptors = map[p2p.ChannelID]*p2p.ChannelDescriptor{
		p2p.ErrorChannel: {ID: p2p.ErrorChannel, Name: "error"},
		testChannelID:    {ID: testChannelID, Name: "test"},
	}
}

func (suite *ChannelTestSuite) SetupTest() {
	suite.p2pChannel = mocks.NewChannel(suite.T())
	suite.height = 101
	suite.peerID = "peer id"
	suite.fakeClock = clockwork.NewFakeClock()
	suite.client = New(
		suite.descriptors,
		func(_ctx context.Context, _descriptor *p2p.ChannelDescriptor) (p2p.Channel, error) {
			return suite.p2pChannel, nil
		},
		WithClock(suite.fakeClock),
		WithChanIDResolver(func(_msg proto.Message) p2p.ChannelID {
			return testChannelID
		}),
	)
	suite.response = &bcproto.BlockResponse{
		Commit: &tmproto.Commit{Height: suite.height},
	}
}

func (suite *ChannelTestSuite) TestGetBlockSuccess() {
	ctx := context.Background()
	var reqID string
	envelopeArg := func(envelope p2p.Envelope) bool {
		var ok bool
		reqID, ok = envelope.Attributes[RequestIDAttribute]
		return ok
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Once().
		Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().NoError(err)
	// this call should start a goroutine that was created in a promise that a result of GetBlock method
	runtime.Gosched()
	envelope := newEnvelope(uuid.NewString(), suite.peerID, suite.response)
	envelope.AddAttribute(ResponseIDAttribute, reqID)
	err = suite.client.resolve(ctx, envelope)
	suite.Require().NoError(err)
	resp, err := p.Await()
	suite.Require().NoError(err)
	suite.Require().Equal(suite.height, resp.Commit.Height)
}

func (suite *ChannelTestSuite) TestGetBlockFailedSend() {
	ctx := context.Background()
	err := errors.New("failed send")
	suite.p2pChannel.
		On("Send", mock.Anything, mock.Anything).
		Once().
		Return(err)
	suite.p2pChannel.
		On("SendError", mock.Anything, p2p.PeerError{NodeID: suite.peerID, Err: err}).
		Once().
		Return(err)
	_, err = suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().Error(err)
	tmrequire.Error(suite.T(), "failed send", err)
}

func (suite *ChannelTestSuite) TestGetBlockNoBlockResponse() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reqID string
	suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		reqID = args.Get(1).(p2p.Envelope).Attributes[RequestIDAttribute]
	}).Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().NoError(err)
	out := make(chan p2p.Envelope, 1)
	out <- p2p.Envelope{
		From:       suite.peerID,
		Attributes: map[string]string{ResponseIDAttribute: reqID},
		Message:    &bcproto.NoBlockResponse{Height: suite.height},
	}
	close(out)
	suite.p2pChannel.On("Receive", ctx).Once().Return(p2p.NewChannelIterator(out))
	suite.Require().NoError(suite.client.Consume(ctx, ConsumerParams{
		ReadChannels: []p2p.ChannelID{testChannelID},
		Handler:      newMockConsumer(suite.T()),
	}))
	answered := make(chan error, 1)
	go func() { _, err := p.Await(); answered <- err }()
	select {
	case err := <-answered:
		var missing *ErrBlockNotFound
		suite.Require().ErrorAs(err, &missing)
		suite.Equal(suite.height, missing.Height)
	case <-time.After(time.Second):
		suite.FailNow("NoBlockResponse must settle the request without advancing its timeout")
	}
}

func (suite *ChannelTestSuite) TestGetWitness() {
	testCases := []struct {
		name    string
		from    types.NodeID
		answer  proto.Message
		want    *bcproto.WitnessResponse
		missing bool
		refused bool
	}{
		{
			name:   "sidecar",
			from:   suite.peerID,
			answer: &bcproto.WitnessResponse{Height: suite.height, Witness: []byte{1}},
			want:   &bcproto.WitnessResponse{Height: suite.height, Witness: []byte{1}},
		},
		{
			name:    "not held",
			from:    suite.peerID,
			answer:  &bcproto.NoWitnessResponse{Height: suite.height},
			missing: true,
		},
		{
			name:    "from a peer not asked",
			from:    "other peer",
			answer:  &bcproto.WitnessResponse{Height: suite.height, Witness: []byte{1}},
			refused: true,
		},
	}
	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			ctx := context.Background()
			var request p2p.Envelope
			suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
				request = args.Get(1).(p2p.Envelope)
			}).Return(nil)
			p, err := suite.client.GetWitness(ctx, suite.height, suite.peerID)
			suite.Require().NoError(err)
			suite.Equal(&bcproto.WitnessRequest{Height: suite.height}, request.Message)
			suite.Equal(suite.peerID, request.To)

			suite.Require().True(isMessageResolvable(tc.answer))
			err = suite.client.resolve(ctx, &p2p.Envelope{
				Attributes: map[string]string{ResponseIDAttribute: request.Attributes[RequestIDAttribute]},
				From:       tc.from,
				Message:    tc.answer,
			})
			if tc.refused {
				suite.Require().ErrorIs(err, ErrCannotResolveResponse)
				return
			}
			suite.Require().NoError(err)
			got, err := p.Await()
			if tc.missing {
				var missing *ErrWitnessNotFound
				suite.Require().ErrorAs(err, &missing)
				suite.Equal(suite.height, missing.Height)
				return
			}
			suite.Require().NoError(err)
			suite.Equal(tc.want, got)
		})
	}
}

func (suite *ChannelTestSuite) TestGetBlockTimeout() {
	ctx := context.Background()
	var reqID string
	envelopeArg := func(envelope p2p.Envelope) bool {
		var ok bool
		reqID, ok = envelope.Attributes[RequestIDAttribute]
		return ok
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Once().
		Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	// need to wait for the goroutine is started
	time.Sleep(time.Millisecond)
	suite.fakeClock.Advance(peerTimeout)
	suite.Require().NoError(err)
	_, err = p.Await()
	// A timeout rejects the promise and leaves the peer alone; deciding whether
	// the peer is at fault belongs to the caller. The channel mock has no
	// SendError expectation, so reporting the peer here would fail this test.
	tmrequire.Error(suite.T(), ErrPeerNotResponded.Error(), err)
	err = suite.client.resolve(ctx, newEnvelope(reqID, suite.peerID, suite.response))
	tmrequire.Error(suite.T(), "cannot resolve a result", err)
}

// A resolver loads a pending channel from the map and may be descheduled before
// it sends. If retiring the request closed that channel, the resolver's send
// would panic and take the whole process down, because the resolve path runs
// outside the consumer's panic recovery. This reproduces that window with the
// deschedule made explicit.
func (suite *ChannelTestSuite) TestRetirePendingKeepsChannelSendable() {
	for _, answered := range []bool{false, true} {
		reqID := uuid.NewString()
		respCh := suite.client.addPending(reqID)
		suite.client.retirePending(reqID, answered)
		suite.Require().NotPanics(func() {
			respCh <- result{Value: suite.response}
		}, "answered=%v", answered)
	}
}

func (suite *ChannelTestSuite) TestSendAndWaitForDeliveryReportsStalledPeerAfterCleanup() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sent := make(chan p2p.Envelope, 1)
	evicted := make(chan struct{}, 1)
	suite.p2pChannel.
		On("Send", mock.Anything, mock.Anything).
		Once().
		Run(func(args mock.Arguments) { sent <- args.Get(1).(p2p.Envelope) }).
		Return(nil)
	suite.p2pChannel.
		On("SendError", mock.Anything, mock.MatchedBy(func(peerError p2p.PeerError) bool {
			return peerError.NodeID == suite.peerID && peerError.Fatal
		})).
		Once().
		Run(func(mock.Arguments) { evicted <- struct{}{} }).
		Return(nil)

	result := make(chan error, 1)
	go func() {
		result <- suite.client.SendAndWaitForDelivery(ctx, p2p.Envelope{
			To:      suite.peerID,
			Message: &bcproto.BlockResponse{},
		})
	}()
	envelope := <-sent
	suite.Require().NoError(suite.fakeClock.BlockUntilContext(ctx, 1))
	suite.fakeClock.Advance(deliveryStallTimeout)
	select {
	case <-evicted:
	case <-time.After(time.Second):
		suite.FailNow("timed out waiting for stalled peer eviction")
	}
	envelope.NotifyDelivery()
	suite.Require().ErrorIs(<-result, ErrDeliveryStalled)
}

func (suite *ChannelTestSuite) TestSendAndWaitForDeliveryProgressPreventsFalseStall() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sent := make(chan p2p.Envelope, 1)
	suite.p2pChannel.
		On("Send", mock.Anything, mock.Anything).
		Once().
		Run(func(args mock.Arguments) { sent <- args.Get(1).(p2p.Envelope) }).
		Return(nil)

	result := make(chan error, 1)
	go func() {
		result <- suite.client.SendAndWaitForDelivery(ctx, p2p.Envelope{
			To:      suite.peerID,
			Message: &bcproto.BlockResponse{},
		})
	}()
	envelope := <-sent
	suite.Require().NoError(suite.fakeClock.BlockUntilContext(ctx, 1))
	for range 3 {
		suite.fakeClock.Advance(deliveryStallTimeout - time.Second)
		envelope.NotifyDeliveryProgress()
		suite.Never(func() bool { return len(result) > 0 }, 20*time.Millisecond, time.Millisecond)
	}
	envelope.NotifyDelivery()
	suite.Require().NoError(<-result)
}

func (suite *ChannelTestSuite) TestSendAndWaitForDeliveryCleanupIsBounded() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sent := make(chan p2p.Envelope, 1)
	evicted := make(chan struct{}, 1)
	suite.p2pChannel.
		On("Send", mock.Anything, mock.Anything).
		Once().
		Run(func(args mock.Arguments) { sent <- args.Get(1).(p2p.Envelope) }).
		Return(nil)
	suite.p2pChannel.
		On("SendError", mock.Anything, mock.Anything).
		Once().
		Run(func(mock.Arguments) { evicted <- struct{}{} }).
		Return(nil)

	result := make(chan error, 1)
	go func() {
		result <- suite.client.SendAndWaitForDelivery(ctx, p2p.Envelope{
			To:      suite.peerID,
			Message: &bcproto.BlockResponse{},
		})
	}()
	<-sent
	suite.Require().NoError(suite.fakeClock.BlockUntilContext(ctx, 1))
	suite.fakeClock.Advance(deliveryStallTimeout)
	<-evicted
	suite.Require().NoError(suite.fakeClock.BlockUntilContext(ctx, 1))
	suite.fakeClock.Advance(deliveryCleanupTimeout)
	suite.Require().ErrorIs(<-result, ErrDeliveryStalled)
}

func (suite *ChannelTestSuite) TestSendAndWaitForDeliveryRejectsBroadcast() {
	err := suite.client.SendAndWaitForDelivery(context.Background(), p2p.Envelope{
		Broadcast: true,
		Message:   &bcproto.StatusRequest{},
	})
	suite.Require().ErrorIs(err, ErrTargetedDeliveryRequired)
}

// A peer that answers a request we have already given up on is slow, not
// dishonest. resolve must report no error for it, because iter turns any error
// from resolve into a PeerError that can evict the peer outright - bypassing the
// caller's own failure-counting policy.
func (suite *ChannelTestSuite) TestLateResponseAfterTimeoutIsNotAnError() {
	ctx := context.Background()
	var reqID string
	envelopeArg := func(envelope p2p.Envelope) bool {
		var ok bool
		reqID, ok = envelope.Attributes[RequestIDAttribute]
		return ok
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Once().
		Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().NoError(err)
	// wait for the promise goroutine to arm its timeout before moving the clock
	suite.Require().NoError(suite.fakeClock.BlockUntilContext(ctx, 1))
	suite.fakeClock.Advance(peerTimeout)
	_, err = p.Await()
	tmrequire.Error(suite.T(), ErrPeerNotResponded.Error(), err)

	envelope := newEnvelope(uuid.NewString(), suite.peerID, suite.response)
	envelope.AddAttribute(ResponseIDAttribute, reqID)
	suite.Require().NoError(suite.client.resolve(ctx, envelope))
	envelope.Message = &bcproto.NoBlockResponse{Height: suite.height}
	suite.Require().NoError(suite.client.resolve(ctx, envelope))
}

// Silencing late responses must not silence fabricated ones: a response quoting
// an ID we never issued is unsolicited traffic and stays attributable.
func (suite *ChannelTestSuite) TestUnsolicitedResponseIDIsAnError() {
	ctx := context.Background()
	neverIssued := uuid.NewString()
	envelope := newEnvelope(uuid.NewString(), suite.peerID, suite.response)
	envelope.AddAttribute(ResponseIDAttribute, neverIssued)
	err := suite.client.resolve(ctx, envelope)
	suite.Require().Error(err)
	suite.Require().Contains(err.Error(), neverIssued)
	envelope.Message = &bcproto.NoBlockResponse{Height: suite.height}
	suite.Require().Error(suite.client.resolve(ctx, envelope))
}

// Retention has to track how many requests are in flight, not how many have ever
// been issued. Requests that succeed or are abandoned vastly outnumber those that
// time out, so remembering them too would tie memory to throughput: a node doing
// thousands of requests a second would hold every ID for the whole window.
func (suite *ChannelTestSuite) TestRetentionTracksInFlightNotThroughput() {
	ctx := context.Background()
	const requests = 200
	var reqID string
	envelopeArg := func(envelope p2p.Envelope) bool {
		var ok bool
		reqID, ok = envelope.Attributes[RequestIDAttribute]
		return ok
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Times(requests).
		Return(nil)
	// Drive real promises to completion rather than calling retirePending directly,
	// so this pins how newPromise classifies an outcome, not just what the map does
	// once told.
	for i := 0; i < requests; i++ {
		p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
		suite.Require().NoError(err)
		envelope := newEnvelope(uuid.NewString(), suite.peerID, suite.response)
		envelope.AddAttribute(ResponseIDAttribute, reqID)
		suite.Require().NoError(suite.client.resolve(ctx, envelope))
		_, err = p.Await()
		suite.Require().NoError(err)
	}
	suite.Require().Equal(0, suite.pendingLen(), "answered requests must leave nothing behind")
	suite.Require().Empty(suite.client.tombstones)
}

// Canceling is our decision, not the peer's. A peer that answers a request we
// abandoned behaved correctly and must not be reported for it - the same reason
// a timed-out request is remembered.
func (suite *ChannelTestSuite) TestCancelledRequestDoesNotReportALateResponse() {
	ctx, cancel := context.WithCancel(context.Background())
	var reqID string
	envelopeArg := func(envelope p2p.Envelope) bool {
		var ok bool
		reqID, ok = envelope.Attributes[RequestIDAttribute]
		return ok
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Once().
		Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().NoError(err)
	cancel()
	_, err = p.Await()
	suite.Require().Error(err)

	envelope := newEnvelope(uuid.NewString(), suite.peerID, suite.response)
	envelope.AddAttribute(ResponseIDAttribute, reqID)
	// No SendError is expected on the channel mock, so reporting the peer fails here.
	suite.Require().NoError(suite.client.resolve(context.Background(), envelope))
	suite.Require().Equal(1, suite.pendingLen(), "a canceled request must stay recognizable")
}

// A response landing exactly on the deadline must be judged the same way by both
// the lookup and the sweep, or it is shielded or reported purely on which ran
// first.
func (suite *ChannelTestSuite) TestTombstoneLifetimeBoundaryIsInclusive() {
	ctx := context.Background()
	reqID := uuid.NewString()
	suite.client.addPending(reqID)
	suite.client.retirePending(reqID, false)

	suite.fakeClock.Advance(2*peerTimeout - time.Nanosecond)
	suite.Require().NoError(suite.client.resolveMessage(ctx, reqID, result{Value: suite.response}),
		"one tick before the deadline the peer is still covered")

	suite.fakeClock.Advance(time.Nanosecond)
	suite.Require().Error(suite.client.resolveMessage(ctx, reqID, result{Value: suite.response}),
		"at the deadline the lookup must stop covering the peer")
	suite.client.expireTombstones()
	suite.Require().Equal(0, suite.pendingLen(), "the sweep must expire at the same instant")
}

// The lifetime must hold on a client that has gone quiet. Sweeping is driven by
// activity, so a node that stops issuing requests runs no sweep at all; if the
// window were enforced only by sweeping, the last timed-out IDs would shield
// their peers forever. Nothing here issues a request after the timeout.
func (suite *ChannelTestSuite) TestTimedOutRequestStopsShieldingPeerWhenIdle() {
	ctx := context.Background()
	reqID := uuid.NewString()
	suite.client.addPending(reqID)
	suite.client.retirePending(reqID, false)

	// Inside the window the peer is merely late, and is not reported.
	suite.Require().NoError(suite.client.resolveMessage(ctx, reqID, result{Value: suite.response}))

	suite.fakeClock.Advance(2*peerTimeout + time.Second)
	err := suite.client.resolveMessage(ctx, reqID, result{Value: suite.response})
	suite.Require().Error(err)
	suite.Require().Contains(err.Error(), reqID)
}

// Retirement must reclaim as well, so the memory a burst leaves behind does not
// wait on a request that may never come.
func (suite *ChannelTestSuite) TestRetirementReclaimsExpiredTombstones() {
	const requests = 100
	for i := 0; i < requests; i++ {
		reqID := uuid.NewString()
		suite.client.addPending(reqID)
		suite.client.retirePending(reqID, false)
	}
	suite.Require().Equal(requests, suite.pendingLen())

	suite.fakeClock.Advance(2*peerTimeout + time.Second)
	// A retirement alone must clear the lot. addPending is deliberately not called
	// here - it sweeps too, and would mask whether the retirement path does.
	suite.client.retirePending(uuid.NewString(), true)
	suite.Require().Equal(0, suite.pendingLen())
	suite.Require().Empty(suite.client.tombstones)
}

// A second response for a request whose promise has already settled must not
// park the resolver. The one-slot buffer still holds the first response and
// nothing will ever drain it, so a blocking send never returns: the consumer
// goroutine that carries every blocksync message would stop dead until the node
// shuts down.
func (suite *ChannelTestSuite) TestDuplicateResponseDoesNotBlockResolver() {
	ctx := context.Background()
	reqID := uuid.NewString()
	respCh := suite.client.addPending(reqID)
	// Fill the buffer. With no promise waiting, this response is never read.
	suite.Require().NoError(suite.client.resolveMessage(ctx, reqID, result{Value: suite.response}))

	done := make(chan error, 1)
	go func() {
		done <- suite.client.resolveMessage(ctx, reqID, result{Value: suite.response})
	}()
	select {
	case err := <-done:
		suite.Require().NoError(err)
	case <-time.After(2 * time.Second):
		suite.Require().Fail("resolveMessage blocked on a response buffer nobody reads")
	}
	// The first response must survive. Dropping both would also not block, and
	// would lose the answer a waiting promise is about to read.
	select {
	case res := <-respCh:
		suite.Require().Equal(result{Value: suite.response}, res)
	default:
		suite.Require().Fail("the first response was dropped along with the duplicate")
	}
	suite.Require().Empty(respCh)
}

func (suite *ChannelTestSuite) TestGetSyncStatus() {
	ctx := context.Background()
	envelopeArg := func(envelope p2p.Envelope) bool {
		_, ok := envelope.Attributes[RequestIDAttribute]
		_, isStatusRequest := envelope.Message.(*bcproto.StatusRequest)
		return ok && isStatusRequest && envelope.Broadcast
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Once().
		Return(nil)
	err := suite.client.GetSyncStatus(ctx)
	suite.Require().NoError(err)
}

func (suite *ChannelTestSuite) TestSend() {
	ctx := context.Background()
	errMsg := p2p.PeerError{}
	envelope := p2p.Envelope{}
	envelopeArg := func(envelope p2p.Envelope) bool {
		var ok bool
		_, ok = envelope.Attributes[RequestIDAttribute]
		return ok
	}
	suite.p2pChannel.
		On("Send", mock.Anything, mock.MatchedBy(envelopeArg)).
		Once().
		Return(nil)
	suite.p2pChannel.
		On("SendError", mock.Anything, errMsg).
		Once().
		Return(nil)
	err := suite.client.Send(ctx, envelope)
	suite.Require().NoError(err)
	err = suite.client.Send(ctx, errMsg)
	suite.Require().NoError(err)
}

func (suite *ChannelTestSuite) TestConsumeHandle() {
	ctx := context.Background()
	outCh := make(chan p2p.Envelope)
	go func() {
		for i := 0; i < 3; i++ {
			outCh <- p2p.Envelope{}
		}
		close(outCh)
	}()
	suite.p2pChannel.
		On("Receive", ctx).
		Once().
		Return(func(_ctx context.Context) p2p.ChannelIterator {
			return p2p.NewChannelIterator(outCh)
		})
	consumer := newMockConsumer(suite.T())
	consumer.
		On("Handle", ctx, mock.Anything, mock.Anything).
		Times(3).
		Return(nil)
	err := suite.client.Consume(ctx, ConsumerParams{
		ReadChannels: []p2p.ChannelID{testChannelID},
		Handler:      consumer,
	})
	suite.Require().NoError(err)
}

func (suite *ChannelTestSuite) TestConsumeResolve() {
	ctx := context.Background()
	reqID := uuid.NewString()
	testCases := []struct {
		resp proto.Message
	}{
		{
			resp: &bcproto.BlockResponse{},
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("%d", i), func() {
			outCh := make(chan p2p.Envelope)
			go func() {
				defer close(outCh)
				outCh <- p2p.Envelope{
					Attributes: map[string]string{
						ResponseIDAttribute: reqID,
					},
					Message: &bcproto.BlockResponse{},
				}
			}()
			consumer := newMockConsumer(suite.T())
			suite.p2pChannel.
				On("Receive", ctx).
				Once().
				Return(func(_ctx context.Context) p2p.ChannelIterator {
					return p2p.NewChannelIterator(outCh)
				})
			resCh := suite.client.addPending(reqID)
			err := suite.client.Consume(ctx, ConsumerParams{
				ReadChannels: []p2p.ChannelID{testChannelID},
				Handler:      consumer,
			})
			suite.Require().NoError(err)
			res := <-resCh
			resp := res.Value.(*bcproto.BlockResponse)
			suite.Require().Equal(tc.resp, resp)
		})
	}
}

func (suite *ChannelTestSuite) TestConsumeError() {
	ctx := context.Background()
	msg := p2p.Envelope{
		From: "peer",
	}
	handlerErr := errors.New("consumer handler error")
	testCases := []struct {
		mockFn func()
		retErr error
	}{
		{
			retErr: context.Canceled,
		},
		{
			retErr: context.DeadlineExceeded,
		},
		{
			retErr: errors.New("consumer handler error"),
			mockFn: func() {
				suite.p2pChannel.
					On("SendError", ctx, p2p.PeerError{NodeID: msg.From, Err: handlerErr}).
					Once().
					Return(nil)
			},
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("%d", i), func() {
			if tc.mockFn != nil {
				tc.mockFn()
			}
			outCh := make(chan p2p.Envelope, 1)
			outCh <- msg
			suite.p2pChannel.
				On("Receive", ctx).
				Once().
				Return(func(_ctx context.Context) p2p.ChannelIterator {
					return p2p.NewChannelIterator(outCh)
				})
			consumer := newMockConsumer(suite.T())
			consumer.
				On("Handle", ctx, mock.Anything, mock.Anything).
				Once().
				Return(func(_ context.Context, _ *Client, _ *p2p.Envelope) error {
					close(outCh)
					return tc.retErr
				})
			err := suite.client.Consume(ctx, ConsumerParams{
				ReadChannels: []p2p.ChannelID{testChannelID},
				Handler:      consumer,
			})
			suite.Require().NoError(err)
		})
	}
}

type mockConsumer struct {
	mock.Mock
}

func newMockConsumer(t *testing.T) *mockConsumer {
	m := &mockConsumer{}
	m.Mock.Test(t)
	t.Cleanup(func() { m.AssertExpectations(t) })
	return m
}

func (m *mockConsumer) Handle(ctx context.Context, client *Client, envelope *p2p.Envelope) error {
	ret := m.Called(ctx, client, envelope)
	var r0 error
	if rf, ok := ret.Get(0).(func(ctx context.Context, channel *Client, envelope *p2p.Envelope) error); ok {
		r0 = rf(ctx, client, envelope)
	} else {
		r0 = ret.Error(0)
	}
	return r0
}

func newEnvelope(reqID string, peerID types.NodeID, resp *bcproto.BlockResponse) *p2p.Envelope {
	return &p2p.Envelope{
		Attributes: map[string]string{
			RequestIDAttribute: reqID,
		},
		From:    peerID,
		Message: resp,
	}
}

func (suite *ChannelTestSuite) pendingLen() int {
	n := 0
	suite.client.pending.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func (suite *ChannelTestSuite) TestResponseBeforeSendReturns() {
	ctx := context.Background()
	suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		request := args.Get(1).(p2p.Envelope)
		suite.Require().NoError(suite.client.resolveMessage(ctx, request.Attributes[RequestIDAttribute], result{Value: suite.response}))
	}).Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().NoError(err)
	response, err := p.Await()
	suite.Require().NoError(err)
	suite.Require().Equal(suite.response, response)
}

type countingBlockObserver struct {
	mtx       sync.Mutex
	starts    int
	finishes  int
	delivered []uint64
}

func (o *countingBlockObserver) Delivered(connID uint64) {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	o.delivered = append(o.delivered, connID)
}

func (o *countingBlockObserver) deliveries() []uint64 {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	return append([]uint64(nil), o.delivered...)
}

func (o *countingBlockObserver) Started()  { o.mtx.Lock(); defer o.mtx.Unlock(); o.starts++ }
func (o *countingBlockObserver) Finished() { o.mtx.Lock(); defer o.mtx.Unlock(); o.finishes++ }
func (o *countingBlockObserver) counts() (int, int) {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	return o.starts, o.finishes
}

func (suite *ChannelTestSuite) TestBlockObservationLifecycle() {
	for _, ending := range []string{"reply", "timeout", "cancel", "missing"} {
		suite.Run(ending, func() {
			suite.fakeClock = clockwork.NewFakeClock()
			suite.client.clock = suite.fakeClock
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			observer := &countingBlockObserver{}
			ctx = WithBlockRequestObserver(ctx, observer)
			var request p2p.Envelope
			suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
				request = args.Get(1).(p2p.Envelope)
			}).Return(nil)
			p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
			suite.Require().NoError(err)
			starts, finishes := observer.counts()
			suite.Equal(1, starts)
			suite.Zero(finishes)
			id := request.Attributes[RequestIDAttribute]
			response := result{Value: suite.response}
			switch ending {
			case "reply", "missing":
				if ending == "missing" {
					response.Err = &ErrBlockNotFound{Height: suite.height}
				}
				suite.Require().NoError(suite.client.resolveMessage(ctx, id, response))
				// Finished must have run without waiting for Await or any consumer.
				_, finishes = observer.counts()
				suite.Equal(1, finishes)
			case "timeout":
				wait, stop := context.WithTimeout(ctx, time.Second)
				defer stop()
				suite.Require().NoError(suite.fakeClock.BlockUntilContext(wait, 1))
				suite.fakeClock.Advance(peerTimeout)
			case "cancel":
				cancel()
			}
			_, err = p.Await()
			if ending == "reply" {
				suite.NoError(err)
			} else {
				suite.Error(err)
			}
			// Neither late nor duplicate replies are another lifecycle completion.
			_ = suite.client.resolveMessage(context.Background(), id, response)
			starts, finishes = observer.counts()
			suite.Equal(1, starts)
			suite.Equal(1, finishes)
		})
	}
}

// TestBlockObserverLearnsDeliveringConnection pins that the generation which settles a
// request reaches the observer before the promise does, and that a duplicate response
// cannot replace it.
func (suite *ChannelTestSuite) TestBlockObserverLearnsDeliveringConnection() {
	ctx := context.Background()
	observer := &countingBlockObserver{}
	var request p2p.Envelope
	suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		request = args.Get(1).(p2p.Envelope)
	}).Return(nil)
	p, err := suite.client.GetBlock(WithBlockRequestObserver(ctx, observer), suite.height, suite.peerID)
	suite.Require().NoError(err)

	response := func(connID uint64) *p2p.Envelope {
		return &p2p.Envelope{
			Attributes: map[string]string{ResponseIDAttribute: request.Attributes[RequestIDAttribute]},
			From:       suite.peerID,
			ConnID:     connID,
			Message:    suite.response,
		}
	}
	suite.Require().NoError(suite.client.resolve(ctx, response(7)))
	suite.Equal([]uint64{7}, observer.deliveries())

	_, err = p.Await()
	suite.Require().NoError(err)
	_ = suite.client.resolve(ctx, response(8))
	suite.Equal([]uint64{7}, observer.deliveries(), "a late response must not be recorded")

	// A promise goroutine races the map above, so pin the guard on the entry itself.
	observer = &countingBlockObserver{}
	pending := &pendingResponse{ch: make(chan result, 1), observer: observer}
	pending.deliver(result{ConnID: 7})
	pending.deliver(result{ConnID: 8})
	suite.Equal([]uint64{7}, observer.deliveries(), "only the settling response may be recorded")
}

// TestResponseFromAnotherPeerDoesNotResolve pins that a request ID is no credential: a
// peer that learned one must neither settle the request nor label its generation.
func (suite *ChannelTestSuite) TestResponseFromAnotherPeerDoesNotResolve() {
	ctx := context.Background()
	observer := &countingBlockObserver{}
	var request p2p.Envelope
	suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		request = args.Get(1).(p2p.Envelope)
	}).Return(nil)
	p, err := suite.client.GetBlock(WithBlockRequestObserver(ctx, observer), suite.height, suite.peerID)
	suite.Require().NoError(err)

	response := func(from types.NodeID, connID uint64) *p2p.Envelope {
		return &p2p.Envelope{
			Attributes: map[string]string{ResponseIDAttribute: request.Attributes[RequestIDAttribute]},
			From:       from,
			ConnID:     connID,
			Message:    suite.response,
		}
	}
	suite.Require().ErrorIs(suite.client.resolve(ctx, response("colluding peer", 9)), ErrCannotResolveResponse,
		"the sender must be reported, as for any other response it was not asked for")
	suite.Empty(observer.deliveries(), "another peer must not label the request's generation")

	suite.Require().NoError(suite.client.resolve(ctx, response(suite.peerID, 7)))
	suite.Equal([]uint64{7}, observer.deliveries())
	got, err := p.Await()
	suite.Require().NoError(err)
	suite.Equal(suite.response, got, "the peer asked must still be able to answer")
}

func (suite *ChannelTestSuite) TestBlockObserverResponseBeforeAdmission() {
	observer := &countingBlockObserver{}
	ctx := WithBlockRequestObserver(context.Background(), observer)
	suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		request := args.Get(1).(p2p.Envelope)
		suite.Require().NoError(suite.client.resolveMessage(ctx, request.Attributes[RequestIDAttribute], result{Value: suite.response}))
		starts, finishes := observer.counts()
		suite.Zero(starts)
		suite.Zero(finishes)
	}).Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.Require().NoError(err)
	_, err = p.Await()
	suite.Require().NoError(err)
	starts, finishes := observer.counts()
	suite.Equal(1, starts)
	suite.Equal(1, finishes)
}

func (suite *ChannelTestSuite) TestFailedAdmissionDoesNotStartObservation() {
	observer := &countingBlockObserver{}
	ctx := WithBlockRequestObserver(context.Background(), observer)
	sendErr := errors.New("send failed")
	suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Return(sendErr)
	suite.p2pChannel.On("SendError", mock.Anything, mock.Anything).Once().Return(nil)
	p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
	suite.ErrorIs(err, sendErr)
	suite.Nil(p)
	starts, finishes := observer.counts()
	suite.Zero(starts)
	suite.Zero(finishes)
}

func (suite *ChannelTestSuite) TestBlockObserverConcurrentReplyAndCancellation() {
	for range 100 {
		observer := &countingBlockObserver{}
		ctx, cancel := context.WithCancel(WithBlockRequestObserver(context.Background(), observer))
		var id string
		suite.p2pChannel.On("Send", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
			id = args.Get(1).(p2p.Envelope).Attributes[RequestIDAttribute]
		}).Return(nil)
		p, err := suite.client.GetBlock(ctx, suite.height, suite.peerID)
		suite.Require().NoError(err)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); cancel() }()
		for range 2 {
			go func() {
				defer wg.Done()
				// An answered request may already be retired; duplicate rejection is valid.
				_ = suite.client.resolveMessage(context.Background(), id, result{Value: suite.response})
			}()
		}
		_, _ = p.Await()
		wg.Wait()
		starts, finishes := observer.counts()
		suite.Equal(1, starts)
		suite.Equal(1, finishes)
	}
}

type rejectingHandler struct{}

func (rejectingHandler) Handle(context.Context, *Client, *p2p.Envelope) error {
	return errors.New("rejected")
}

// Envelope-derived peer errors must name the connection that delivered the
// envelope, so a report drained after a reconnect cannot evict the replacement.
func (suite *ChannelTestSuite) TestIterPeerErrorsCarryConnID() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var got []p2p.PeerError
	suite.p2pChannel.
		On("SendError", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { got = append(got, args.Get(1).(p2p.PeerError)) }).
		Return(nil)

	unsolicited := newEnvelope(uuid.NewString(), suite.peerID, suite.response)
	unsolicited.AddAttribute(ResponseIDAttribute, uuid.NewString())
	unsolicited.ConnID = 7
	pipe := make(chan p2p.Envelope, 2)
	pipe <- *unsolicited
	pipe <- p2p.Envelope{From: suite.peerID, ConnID: 8, Message: &bcproto.StatusRequest{}}
	close(pipe)

	suite.Require().NoError(suite.client.iter(ctx, p2p.NewChannelIterator(pipe), rejectingHandler{}))
	suite.Require().Len(got, 2)
	suite.Equal(uint64(7), got[0].ConnID, "resolve failure")
	suite.Equal(uint64(8), got[1].ConnID, "handler failure")
}
