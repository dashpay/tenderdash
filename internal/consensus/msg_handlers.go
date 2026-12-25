package consensus

import (
	"context"
	"errors"
	"fmt"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// isPeerFloodableError reports whether err is a message validation failure that
// an unprivileged peer can trigger at will and therefore flood. These are
// logged at Debug so a flood cannot spam Error-level logs. Anything not matched
// here — notably internal faults such as ErrPrivValidatorNotSet — is treated as
// a real problem and stays at Error, so classification errs toward surfacing.
//
// Rejecting a message is not a verdict on its sender: a proposal for a height
// we have moved past, or a block part whose proof does not check out, is what a
// peer produces by being slow or by being hostile, and neither can be told
// apart here. What they have in common is that producing one is free, so a log
// line per rejection is an amplification vector.
func isPeerFloodableError(err error) bool {
	return errors.Is(err, p2p.ErrInvalidData) ||
		errors.Is(err, p2p.ErrUnrecognizedMessage) ||
		errors.Is(err, ErrUnrecognizedMessage) ||
		errors.Is(err, types.ErrVoteInvalidBlockSignature) ||
		errors.Is(err, types.ErrVoteInvalidSignature) ||
		// Only peer votes use Debug for an extension signature failure.
		(errors.As(err, &types.ErrVoteInvalidExtensionSignature{}) &&
			!errors.As(err, &types.ErrInvalidCommitSignature{})) ||
		errors.Is(err, types.ErrVoteUnexpectedStep) ||
		// A vote names its validator twice, by index and by pro-tx hash, and a
		// sender is free to make the two disagree. The disagreement is caught
		// before any signature is read, so it is the cheapest rejection a peer
		// can buy.
		errors.Is(err, types.ErrVoteInvalidValidatorProTxHash) ||
		errors.Is(err, types.ErrVerificationBudgetExhausted) ||
		errors.Is(err, types.ErrPartSetInvalidProof) ||
		errors.Is(err, types.ErrPartSetUnexpectedIndex) ||
		errors.Is(err, types.ErrPartSetIndexMismatch) ||
		errors.Is(err, types.ErrInvalidWitnessPart) ||
		errors.Is(err, ErrInvalidProposalWitnessHeader) ||
		errors.Is(err, ErrInvalidProposalSignature) ||
		errors.Is(err, ErrInvalidProposalPOLRound) ||
		errors.Is(err, ErrInvalidProposalCoreHeight) ||
		errors.Is(err, ErrInvalidProposalBlockID) ||
		errors.Is(err, ErrInvalidProposalForCommit) ||
		errors.Is(err, ErrInvalidProposalForPartSet) ||
		errors.Is(err, ErrUnableToVerifyProposal) ||
		errors.Is(err, ErrPeerStateInvalidVoteIndex) ||
		errors.Is(err, ErrInvalidNewRoundStepHeight) ||
		// Proposer heartbeats are relayed only once verified, so neither of
		// these comes from an honest peer, and both cost the sender nothing.
		errors.Is(err, types.ErrProposerHeartbeatInvalidSignature) ||
		errors.Is(err, errProposerHeartbeatWrongProposer) ||
		// Skip votes are relayed only once verified, and certificates are
		// checked against the quorum key, so these do not come from an honest
		// peer either.
		errors.Is(err, types.ErrRoundSkipVoteInvalidSignature) ||
		// A liveness message that does not even decode costs its sender
		// nothing at all.
		errors.Is(err, errMalformedLivenessMessage) ||
		errors.Is(err, types.ErrRoundSkipCertificateInvalidSignature) ||
		errors.Is(err, errRoundSkipVoteWrongValidator) ||
		errors.Is(err, errSeedShareWrongValidator) ||
		// A certificate naming another quorum is refused before any signature
		// is read, as a commit for another quorum is below.
		errors.Is(err, types.ErrRoundSkipCertificateWrongQuorum) ||
		// Every peer commit for the current height that clears ValidateBasic reaches
		// these two rejections, and an honest peer on a different quorum rotation or
		// vote-extension configuration reaches them too. Both cost the sender a
		// copied commit and nothing else.
		errors.As(err, &types.ErrInvalidCommitQuorumHash{}) ||
		errors.As(err, &types.ErrVoteExtensionCountMismatch{}) ||
		// A genuine commit with an altered extension vector still carries a valid
		// block signature, and the vector is covered by no signature a peer must
		// forge. The rejection of the commit this node assembled from its own
		// precommits is not a message error: tryFinalizeCommit logs it at Error.
		errors.Is(err, sm.ErrCommitExtensionsRejected) ||
		// A precommit whose extensions the application refuses — as it does for
		// a block this node has not processed — is never stored, so any peer can
		// replay it for free and its sender re-offers it for the rest of the
		// round (see PeerState.ReofferUnackedVotes). Its first copy is reported
		// by addVoteVerifyVoteExtensionMw.
		errors.Is(err, sm.ErrVoteExtensionRejected)
}

type msgInfoDispatcher struct {
	proposalHandler  msgHandlerFunc
	blockPartHandler msgHandlerFunc
	witnessHandler   msgHandlerFunc
	voteHandler      msgHandlerFunc
	commitHandler    msgHandlerFunc
	roundSkipHandler msgHandlerFunc
	livenessHandler  msgHandlerFunc
	seedHandler      msgHandlerFunc
}

// livenessMessageFunc takes a proposer heartbeat or round skip vote from a peer.
type livenessMessageFunc func(ctx context.Context, stateData *StateData, msg Message, peerID types.NodeID) error

func (c *msgInfoDispatcher) match(m Message) (msgHandlerFunc, error) {
	switch m.(type) {
	case *ProposalMessage:
		return c.proposalHandler, nil
	case *BlockPartMessage:
		return c.blockPartHandler, nil
	case *WitnessPartMessage:
		return c.witnessHandler, nil
	case *VoteMessage:
		return c.voteHandler, nil
	case *CommitMessage:
		return c.commitHandler, nil
	case *RoundSkipCertificateMessage:
		return c.roundSkipHandler, nil
	case *ProposerHeartbeatMessage, *RoundSkipVoteMessage:
		return c.livenessHandler, nil
	case *BlockSeedMessage:
		return c.seedHandler, nil
	}
	return nil, fmt.Errorf("got unknown %T type", m)
}

func (c *msgInfoDispatcher) dispatch(ctx context.Context, stateData *StateData, msg Message, opts ...func(envelope *msgEnvelope)) error {
	var m any = msg
	mi := m.(msgInfo)
	if mi.Msg == nil {
		return nil
	}
	envelope := msgEnvelope{
		msgInfo:    mi,
		fromReplay: false,
	}
	for _, opt := range opts {
		opt(&envelope)
	}
	handler, err := c.match(mi.Msg)
	if err != nil {
		return fmt.Errorf("message handler not found: %w", err)
	}
	return handler(ctx, stateData, envelope)
}

// msgInfoDispatcher creates a new dispatcher for messages that are received from peers.
// It is used to dispatch messages to the appropriate handler.
func newMsgInfoDispatcher(
	ctrl *Controller,
	proposaler cstypes.Proposaler,
	wal WALWriteFlusher,
	logger log.Logger,
	budget types.VerificationBudget,
	liveness livenessMessageFunc,
	peerErrors *chanQueue[peerErrorMsg],
	middleware ...msgMiddlewareFunc,
) *msgInfoDispatcher {

	// Each middleware wraps those before it, so forgedLivenessMiddleware sees a
	// handler's error before loggingMiddleware logs and drops it.
	mws := []msgMiddlewareFunc{
		msgInfoWithCtxMiddleware(),
		forgedLivenessMiddleware(peerErrors),
		loggingMiddleware(logger),
		walMiddleware(wal, logger),
		witnessFieldsMiddleware(),
	}
	mws = append(mws, middleware...)

	proposalHandler := withMiddleware(proposalMessageHandler(ctrl, proposaler, budget), mws...)
	blockPartHandler := withMiddleware(blockPartMessageHandler(ctrl), mws...)
	witnessHandler := withMiddleware(witnessPartMessageHandler(ctrl), mws...)
	voteHandler := withMiddleware(voteMessageHandler(ctrl), mws...)
	commitHandler := withMiddleware(commitMessageHandler(ctrl), mws...)
	roundSkipHandler := withMiddleware(roundSkipCertificateMessageHandler(ctrl, budget), mws...)
	livenessHandler := withMiddleware(livenessMessageHandler(liveness), mws...)
	return &msgInfoDispatcher{
		proposalHandler:  proposalHandler,
		blockPartHandler: blockPartHandler,
		witnessHandler:   witnessHandler,
		voteHandler:      voteHandler,
		commitHandler:    commitHandler,
		roundSkipHandler: roundSkipHandler,
		livenessHandler:  livenessHandler,
		seedHandler:      withMiddleware(blockSeedMessageHandler(ctrl), mws...),
	}
}

// livenessMessageHandler hands a proposer heartbeat or round skip vote from a
// peer to liveness tracking. The peer scheduler made room in the verification
// budget for its signature check before handing it over, in turn with the
// sender's other messages, so a sender of many cannot crowd out the votes and
// proposals of others.
func livenessMessageHandler(liveness livenessMessageFunc) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		if liveness == nil {
			return nil
		}
		return liveness(ctx, stateData, envelope.Msg, envelope.PeerID)
	}
}

// proposalMessageHandler hands a proposal to the setter along with the permit
// its signature check is drawn against. Only a peer's proposal carries one:
// this node's own proposals and those replayed from the write-ahead log are not
// what the budget bounds. A proposal taken while the node waits for
// transactions moves it to the propose step (see waitingForTxs).
func proposalMessageHandler(
	ctrl *Controller,
	propSetter cstypes.ProposalSetter,
	budget types.VerificationBudget,
) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		msg := envelope.Msg.(*ProposalMessage)
		ctx = ctxWithPeerVerificationBudget(ctx, envelope.PeerID, envelope.fromReplay, budget)
		if err := propSetter.Set(ctx, msg.Proposal, envelope.ReceiveTime, &stateData.RoundState); err != nil {
			return err
		}
		if stateData.Proposal == nil || !waitingForTxs(stateData) {
			return nil
		}
		return ctrl.Dispatch(ctx, &EnterProposeEvent{Height: stateData.Height, Round: stateData.Round}, stateData)
	}
}

// roundSkipCertificateMessageHandler hands a certificate to the state machine
// with the permit its signature check is drawn against, which only a peer's
// certificate carries. One without a peer is one this node recovered, and was
// verified then. The state machine writes the message to the WAL once it has
// checked the certificate (see AddRoundSkipCertificateEvent.Record).
func roundSkipCertificateMessageHandler(ctrl *Controller, budget types.VerificationBudget) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		msg := envelope.Msg.(*RoundSkipCertificateMessage)
		ctx = ctxWithPeerVerificationBudget(ctx, envelope.PeerID, envelope.fromReplay, budget)
		event := &AddRoundSkipCertificateEvent{Certificate: msg.Certificate, Verified: envelope.PeerID == ""}
		if !envelope.fromReplay {
			event.Record = envelope.msgInfo
		}
		return ctrl.Dispatch(ctx, event, stateData)
	}
}

// blockSeedMessageHandler hands the seed of the last block to the state machine.
// Only the node itself sends one here, once the seed wave verified it: a seed
// from a peer goes to the wave. One replayed from the WAL is verified again.
func blockSeedMessageHandler(ctrl *Controller) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		event := &AddBlockSeedEvent{Seed: envelope.Msg.(*BlockSeedMessage).Seed, Verified: !envelope.fromReplay}
		if !envelope.fromReplay {
			event.Record = envelope.msgInfo
		}
		return ctrl.Dispatch(ctx, event, stateData)
	}
}

func blockPartMessageHandler(ctrl *Controller) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		logger := log.FromCtxOrNop(ctx)
		msg := envelope.Msg.(*BlockPartMessage)
		// if the proposal is complete, we'll enterPrevote or tryFinalizeCommit
		err := ctrl.Dispatch(ctx, &AddProposalBlockPartEvent{
			Msg:        msg,
			PeerID:     envelope.PeerID,
			FromReplay: envelope.fromReplay,
		}, stateData)
		if err != nil && msg.Round != stateData.Round {
			logger.Trace("received block part from wrong round")
			return nil
		}
		return err
	}
}

// witnessPartMessageHandler adds a sidecar part. As for block parts, its round
// is not checked, and a refusal of a part for another round is not reported.
func witnessPartMessageHandler(ctrl *Controller) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		msg := envelope.Msg.(*WitnessPartMessage)
		err := ctrl.Dispatch(ctx, &AddWitnessPartEvent{
			Msg:        msg,
			PeerID:     envelope.PeerID,
			FromReplay: envelope.fromReplay,
		}, stateData)
		if err != nil && msg.Round != stateData.Round {
			log.FromCtxOrNop(ctx).Trace("received witness part from wrong round")
			return nil
		}
		return err
	}
}

func voteMessageHandler(ctrl *Controller) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		msg := envelope.Msg.(*VoteMessage)
		event := &AddVoteEvent{
			Vote:       msg.Vote,
			PeerID:     envelope.PeerID,
			FromReplay: envelope.fromReplay,
		}
		if envelope.PeerID != "" && !envelope.fromReplay {
			event.Record = envelope.msgInfo
		}
		// attempt to add the vote and dupeout the validator if its a duplicate signature
		// if the vote gives us a 2/3-any or 2/3-one, we transition
		err := ctrl.Dispatch(ctx, event, stateData)

		// TODO: punish peer
		// We probably don't want to stop the peer here. The vote does not
		// necessarily comes from a malicious peer but can be just broadcasted by
		// a typical peer.
		// https://github.com/tendermint/tendermint/issues/1281

		// NOTE: the vote is broadcast to peers by the reactor listening
		// for vote events

		// TODO: If rs.Height == vote.Height && rs.Round < vote.Round,
		// the peer is sending us CatchupCommit precommits.
		// We could make note of this and help filter in broadcastHasVoteMessage().
		return err
	}
}

func commitMessageHandler(ctrl *Controller) msgHandlerFunc {
	return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
		msg := envelope.Msg.(*CommitMessage)
		// attempt to add the commit and dupeout the validator if its a duplicate signature
		// if the vote gives us a 2/3-any or 2/3-one, we transition
		return ctrl.Dispatch(ctx, &TryAddCommitEvent{
			Commit:     msg.Commit,
			PeerID:     envelope.PeerID,
			ConnID:     envelope.ConnID,
			FromReplay: envelope.fromReplay,
		}, stateData)
	}
}

// verificationBudgetMiddleware covers the window in which the peer scheduler's
// own affordability check cannot have been enough.
//
// The budget is charged in stages as a message is verified, so a later stage can
// be denied after earlier stages already paid for signature checks and an ABCI
// round-trip — throwing away both the work and a valid vote. The scheduler makes
// room for the whole message before handing it over, which closes that window
// for everything it schedules; this check covers what it did not schedule, since
// nothing structurally guarantees a message reached this goroutine through the
// scheduler.
//
// As the queue is wired, every message carrying a peer identity reaches
// this goroutine through the scheduler, and the scheduler hands over one at a
// time, so this normally finds the room already made and returns without
// waiting. It is a backstop, not the gate that does the work: what it still
// catches is a peer message routed past the scheduler, and budget spent between
// the two by the messages this node makes for itself, which take the other queue
// and are never charged.
//
// Local and replayed messages are not charged and therefore never wait, and a
// message that cannot be afforded within the bounded wait is dropped rather than
// reported: local overload says nothing about the sender. Because this is the
// outermost middleware, such a message also costs no write-ahead log record.
func verificationBudgetMiddleware(
	budget types.VerificationBudget,
	metrics *Metrics,
	logger log.Logger,
) msgMiddlewareFunc {
	waiter, _ := budget.(budgetWaiter)
	return func(hd msgHandlerFunc) msgHandlerFunc {
		return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
			if waiter == nil || envelope.PeerID == "" || envelope.fromReplay {
				return hd(ctx, stateData, envelope)
			}
			// Every outcome below returns nil: an error here would stop the
			// consensus goroutine, and none of them is a protocol fault.
			cost, err := budgetedMessageCost(envelope.Msg)
			if err != nil {
				metrics.VerificationBudgetDrops.Add(1)
				logger.Debug("dropping unpriceable peer message", "peer", envelope.PeerID, "error", err)
				return nil
			}
			if !waiter.waitFor(ctx, cost) {
				metrics.VerificationBudgetDrops.Add(1)
				logger.Debug("dropping peer message the verification budget cannot cover",
					"peer", envelope.PeerID, "cost", cost)
				return nil
			}
			return hd(ctx, stateData, envelope)
		}
	}
}

// witnessFieldsMiddleware hands on a proposal as the rules in force at its
// height read it (see receivedProposal). It wraps the WAL middleware, so the
// log holds the proposal this node acted on.
func witnessFieldsMiddleware() msgMiddlewareFunc {
	return func(hd msgHandlerFunc) msgHandlerFunc {
		return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
			if msg, ok := envelope.Msg.(*ProposalMessage); ok {
				if proposal := receivedProposal(stateData, msg.Proposal); proposal != msg.Proposal {
					envelope.Msg = &ProposalMessage{Proposal: proposal}
				}
			}
			return hd(ctx, stateData, envelope)
		}
	}
}

func walMiddleware(wal WALWriteFlusher, logger log.Logger) msgMiddlewareFunc {
	return func(hd msgHandlerFunc) msgHandlerFunc {
		return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
			mi := envelope.msgInfo
			// A certificate or block seed is written by the state machine once
			// it has been checked (see AddRoundSkipCertificateEvent.Record), and
			// a peer's vote once the vote set has verified it (see
			// AddVoteEvent.Record).
			_, certificate := mi.Msg.(*RoundSkipCertificateMessage)
			_, seed := mi.Msg.(*BlockSeedMessage)
			_, vote := mi.Msg.(*VoteMessage)
			peerVote := vote && mi.PeerID != ""
			if !envelope.fromReplay && !livenessMessage(mi.Msg) && !certificate && !seed && !peerVote {
				if mi.PeerID != "" {
					err := wal.Write(mi)
					if err != nil {
						logger.Error("failed writing to WAL", "error", err)
					}
				} else {
					err := wal.WriteSync(mi) // NOTE: fsync
					if err != nil {
						panic(fmt.Errorf(
							"failed to write %v msg to consensus WAL due to %w; check your file system and restart the node",
							mi, err,
						))
					}
				}
			}
			return hd(ctx, stateData, envelope)
		}
	}
}

// livenessMessage reports whether msg is a proposer heartbeat or round skip
// vote. Neither goes to the WAL: neither changes consensus state that replay
// would have to rebuild. A heartbeat only resets a timer and is stale by the
// time anything could replay it, and a skip vote is sent again for as long as
// its round stays silent; the certificate the votes recover is written.
func livenessMessage(msg Message) bool {
	switch msg.(type) {
	case *ProposerHeartbeatMessage, *RoundSkipVoteMessage:
		return true
	}
	return false
}

func loggingMiddleware(logger log.Logger) msgMiddlewareFunc {
	return func(hd msgHandlerFunc) msgHandlerFunc {
		return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
			args := append([]any{
				"height", stateData.Height,
				"round", stateData.Round,
				"peer", envelope.PeerID,
				"msg_type", fmt.Sprintf("%T", envelope.Msg),
			}, makeLogArgsFromMessage(envelope.Msg)...)
			loggerWithArgs := logger.With(args...)
			ctx = log.CtxWithLogger(ctx, loggerWithArgs)
			err := hd(ctx, stateData, envelope)
			if err != nil {
				// Downgrade only errors an unprivileged peer can trigger at
				// will (invalid signature, unexpected step) so a flood cannot
				// spam Error-level logs. Anything not positively matched —
				// including internal faults such as ErrPrivValidatorNotSet
				// surfaced while handling a peer message — stays at Error, so
				// this never hides a real problem.
				switch {
				case !isPeerFloodableError(err):
					loggerWithArgs.Error("failed to process message", "error", err)
				case envelope.PeerID == "" && !envelope.fromReplay:
					// The floodable classes describe what a peer can force. Reaching
					// one on a message this node produced describes a local fault --
					// our own proposal refused means this node has stopped being able
					// to propose -- and debug would bury it. Replay is exempt: it is
					// re-playing what already happened, and says nothing about what
					// this node can do now.
					loggerWithArgs.Warn("rejected message this node produced", "error", err)
				default:
					loggerWithArgs.Debug("rejected peer message", "error", err)
				}
				return nil
			}
			loggerWithArgs.Trace("message processed successfully")
			return nil
		}
	}
}

// forgedLivenessMiddleware reports the peer that sent a heartbeat, skip vote or
// certificate whose signature does not verify, so that forging one costs the
// peer its connection. Their signatures are checked on the consensus goroutine,
// after the reactor has handed the message on, so the reactor never learns of
// the failure, and loggingMiddleware only logs it.
//
// Only a forged signature qualifies (see isForgedLivenessSignature), as for
// commits in TryAddCommitAction.handleCommitVerifyError: a node relays a
// heartbeat or skip vote only once it has verified it, and passes on only a
// certificate it verified or recovered, so an honest peer never sends one. A
// message dropped unverified for want of verification budget, this node's own,
// and one replayed from the WAL are not the sender's fault.
func forgedLivenessMiddleware(peerErrors *chanQueue[peerErrorMsg]) msgMiddlewareFunc {
	return func(hd msgHandlerFunc) msgHandlerFunc {
		return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
			err := hd(ctx, stateData, envelope)
			if err == nil || peerErrors == nil || envelope.PeerID == "" || envelope.fromReplay ||
				!isForgedLivenessSignature(err) {
				return err
			}
			// Never block: this runs on the consensus goroutine, and the reactor
			// drains the queue. A report dropped under saturation costs one
			// missed eviction, whereas blocking would stall consensus.
			select {
			case peerErrors.ch <- peerErrorMsg{
				PeerID: envelope.PeerID,
				ConnID: envelope.ConnID,
				// Any peer can send one, so the eviction is logged at Debug.
				Err:   fmt.Errorf("%w: %w", p2p.ErrRejectedPeerInput, err),
				Fatal: true,
			}:
			default:
			}
			return err
		}
	}
}

// isForgedLivenessSignature reports whether err is the failure of a heartbeat,
// skip vote or certificate signature against the key this node holds for its
// height, round and quorum. A certificate naming another quorum is not one: a
// peer with a stale validator set sends that honestly.
func isForgedLivenessSignature(err error) bool {
	return errors.Is(err, types.ErrProposerHeartbeatInvalidSignature) ||
		errors.Is(err, types.ErrRoundSkipVoteInvalidSignature) ||
		errors.Is(err, types.ErrRoundSkipCertificateInvalidSignature)
}

func msgInfoWithCtxMiddleware() msgMiddlewareFunc {
	return func(hd msgHandlerFunc) msgHandlerFunc {
		return func(ctx context.Context, stateData *StateData, envelope msgEnvelope) error {
			ctx = msgInfoWithCtx(ctx, envelope.msgInfo)
			return hd(ctx, stateData, envelope)
		}
	}
}

func makeLogArgsFromMessage(msg Message) []any {
	switch m := msg.(type) {
	case *ProposalMessage:
		return []any{
			"proposal_height", m.Proposal.Height,
			"proposal_round", m.Proposal.Round,
			"proposal_polRound", m.Proposal.POLRound,
		}
	case *BlockPartMessage:
		return []any{
			"block_height", m.Height,
			"block_round", m.Round,
			"part_index", m.Part.Index,
		}
	case *WitnessPartMessage:
		return []any{
			"witness_height", m.Height,
			"witness_round", m.Round,
			"part_index", m.Part.Index,
		}
	case *VoteMessage:
		return []any{
			"vote_type", m.Vote.Type.String(),
			"vote_height", m.Vote.Height,
			"vote_round", m.Vote.Round,
			"val_proTxHash", m.Vote.ValidatorProTxHash.ShortString(),
			"val_index", m.Vote.ValidatorIndex,
		}
	case *CommitMessage:
		return []any{
			"commit_height", m.Commit.Height,
			"commit_round", m.Commit.Round,
		}
	case *RoundSkipCertificateMessage:
		return []any{
			"skip_height", m.Certificate.Height,
			"skip_round", m.Certificate.Round,
		}
	case *ProposerHeartbeatMessage:
		return []any{
			"heartbeat_height", m.Heartbeat.Height,
			"heartbeat_round", m.Heartbeat.Round,
			"heartbeat_sequence", m.Heartbeat.Sequence,
		}
	case *RoundSkipVoteMessage:
		return []any{
			"skip_vote_height", m.Vote.Height,
			"skip_vote_round", m.Vote.Round,
			"val_proTxHash", m.Vote.ValidatorProTxHash.ShortString(),
		}
	case *BlockSeedMessage:
		return []any{"seed_height", m.Seed.Height}
	}
	panic("unsupported message type")
}
