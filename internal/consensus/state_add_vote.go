package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	tmstrings "github.com/dashpay/tenderdash/internal/libs/strings"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

type (
	AddVoteFunc           func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error)
	AddVoteMiddlewareFunc func(next AddVoteFunc) AddVoteFunc
)

type AddVoteEvent struct {
	Vote       *types.Vote
	PeerID     types.NodeID
	FromReplay bool
	// Record is the message a peer's vote came in, written to the WAL once the
	// vote set has verified the vote (see addVoteRecordMw). Nil for this node's
	// own votes, which are written and synced before they are dispatched, and
	// for votes replayed from the WAL.
	Record WALMessage
}

// GetType returns AddVoteType event-type
func (e *AddVoteEvent) GetType() EventType {
	return AddVoteType
}

// AddVoteAction is the command to add a vote to the vote-set
// Attempt to add the vote. if its a duplicate signature, dupeout the validator
type AddVoteAction struct {
	prevote            AddVoteFunc
	precommit          AddVoteFunc
	metrics            *Metrics
	verificationBudget types.VerificationBudget
}

func newAddVoteAction(cs *State, ctrl *Controller, wal WALWriter, statsQueue *chanQueue[msgInfo]) *AddVoteAction {
	addToVoteSet := addVoteToVoteSetFunc(cs.metrics, cs.eventPublisher)
	recordMw := addVoteRecordMw(wal, cs.logger)
	loggingMw := addVoteLoggingMw()
	updateValidBlockMw := addVoteUpdateValidBlockMw(cs.eventPublisher, cs.blockExecutor)
	dispatchPrevoteMw := addVoteDispatchPrevoteMw(ctrl)
	validateVoteMw := addVoteValidateVoteMw()
	errorMw := addVoteErrorMw(cs.evpool, cs.logger, cs.privValidator, cs.emitter)
	statsMw := addVoteStatsMw(statsQueue)
	dispatchPrecommitMw := addVoteDispatchPrecommitMw(ctrl)
	verifyVoteExtensionMw := addVoteVerifyVoteExtensionMw(cs.privValidator, cs.blockExecutor, cs.metrics, cs.emitter)
	return &AddVoteAction{
		metrics:            cs.metrics,
		verificationBudget: cs.verificationBudget,
		prevote: withVoterMws(
			addToVoteSet,
			recordMw,
			loggingMw,
			updateValidBlockMw,
			dispatchPrevoteMw,
			validateVoteMw,
			errorMw,
			statsMw,
		),
		precommit: withVoterMws(
			addToVoteSet,
			recordMw,
			loggingMw,
			dispatchPrecommitMw,
			verifyVoteExtensionMw,
			validateVoteMw,
			errorMw,
			statsMw,
		),
	}
}

// Execute adds received vote to prevote or precommit set
func (c *AddVoteAction) Execute(ctx context.Context, stateEvent StateEvent) error {
	stateData := stateEvent.StateData
	event := stateEvent.Data.(*AddVoteEvent)
	vote := event.Vote
	ctx = ctxWithPeerVerificationBudget(ctx, event.PeerID, event.FromReplay, c.verificationBudget)
	ctx = ctxWithVoteRecord(ctx, vote, event.Record)
	var added bool
	var err error
	switch vote.Type {
	case tmproto.PrevoteType:
		added, err = c.prevote(ctx, stateData, vote)
	case tmproto.PrecommitType:
		added, err = c.precommit(ctx, stateData, vote)
	}
	if event.PeerID != "" && !event.FromReplay {
		if errors.Is(err, types.ErrVerificationBudgetExhausted) {
			c.metrics.VerificationBudgetDrops.Add(1)
		}
		// Record the honest-service latency only for a vote that was actually
		// accepted: the span from when the reactor queued this peer vote to now,
		// which is when it reached the vote set.
		if added {
			c.metrics.PeerVoteVerifyLatencySeconds.Observe(
				time.Since(msgInfoFromCtx(ctx).ReceiveTime).Seconds())
		}
	}
	return err
}

// addVoteToVoteSetFunc adds a vote to the vote-set
func addVoteToVoteSetFunc(metrics *Metrics, ep *EventPublisher) AddVoteFunc {
	return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
		var added bool
		var err error
		budget := verificationBudgetFromCtx(ctx)
		switch verified, ok := voteVerificationFromCtx(ctx, vote); {
		case ok:
			// An earlier step verified this vote's signatures because it needed
			// the answer before the vote could be stored. Verifying them again
			// here would double what every accepted precommit costs this node.
			added, err = stateData.Votes.AddVerifiedVote(vote, verified)
		case budget != nil:
			added, err = stateData.Votes.AddVoteWithVerificationBudget(vote, budget)
		default:
			added, err = stateData.Votes.AddVote(vote)
		}
		if !added || err != nil {
			return added, err
		}
		if vote.Round == stateData.Round {
			vals := stateData.Validators
			if val := vals.GetByIndex(vote.ValidatorIndex); val != nil {
				metrics.MarkVoteReceived(vote.Type, val.VotingPower, vals.TotalVotingPower())
			}
		}
		_ = ep.PublishVoteEvent(vote)
		return true, nil
	}
}

// addVoteRecordMw writes a peer vote to the WAL once the vote set has verified
// its signatures: when the set takes the vote, or finds it conflicting with one
// it holds, which replay must report to the evidence pool again. Wrapping the
// vote set directly puts the record ahead of every transition the vote causes,
// including this node's own votes signed on its strength.
//
// A vote rejected for any other reason is not written. Replay would reject it
// again, except one denied for want of verification budget, which replay,
// drawing on no budget, would add although this node did not. A peer vote
// carries no signature of this node, so it needs no fsync; one lost in a crash
// is sent again by peers.
func addVoteRecordMw(wal WALWriter, logger log.Logger) AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			added, err := next(ctx, stateData, vote)
			record := voteRecordFromCtx(ctx, vote)
			var conflicting *types.ErrVoteConflictingVotes
			if record != nil && (added || errors.As(err, &conflicting)) {
				if werr := wal.Write(record); werr != nil {
					logger.Error("failed writing peer vote to WAL", "error", werr)
				}
			}
			return added, err
		}
	}
}

func addVoteUpdateValidBlockMw(ep *EventPublisher, blockExec *blockExecutor) AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			added, err := next(ctx, stateData, vote)
			if !added || err != nil {
				return added, err
			}
			prevotes := stateData.Votes.Prevotes(vote.Round)
			// Check to see if >2/3 of the voting power on the network voted for any non-nil block.
			blockID, ok := prevotes.TwoThirdsMajority()
			if !ok || blockID.IsNil() {
				return added, err
			}
			// Greater than 2/3 of the voting power on the network voted for some
			// non-nil block
			// Update Valid* if we can.
			if stateData.ValidRound >= vote.Round || vote.Round != stateData.Round {
				return added, err
			}
			logger := log.FromCtxOrNop(ctx)
			if stateData.ProposalBlock.BlockID(stateData.ProposalBlockParts).Equals(blockID) {
				logger.Debug("updating valid block because of POL",
					"valid_round", stateData.ValidRound,
					"pol_round", vote.Round)
				stateData.updateValidBlock()
			} else {
				logger.Debug("polka for a valid block we do not know about",
					"proposal", tmstrings.LazyBlockHash(stateData.ProposalBlock),
					"block_id", blockID.Hash)
			}
			// After updateValidBlock, not before: the retarget can drop the assembled
			// block and replace the part set, and updateValidBlock copies both into
			// ValidBlock and ValidBlockParts.
			//
			// Dropping the Proposal keeps isProposalComplete false, so this round
			// prevotes nil on timeoutPropose, not on the retargeted block completing.
			stateData.retargetTo(blockID, retargetOnPolka)
			// The round votes no more: a polka block already held is processed
			// so that precommits for it verify (see processPolkaBlock).
			if stateData.Step == cstypes.RoundStepPrecommit {
				blockExec.processPolkaBlock(ctx, &stateData.RoundState)
			}
			err = stateData.Save()
			if err != nil {
				return added, err
			}
			ep.PublishValidBlockEvent(stateData.RoundState)
			return added, err
		}
	}
}

// addVoteDispatchPrevoteMw executes one of these transitions "enter new round" OR "enter precommit" OR "enter prevote"
// based on the current state
func addVoteDispatchPrevoteMw(ctrl *Controller) AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			added, err := next(ctx, stateData, vote)
			if !added || err != nil || vote.Type != tmproto.PrevoteType {
				return added, err
			}
			prevotes := stateData.Votes.Prevotes(vote.Round)
			proposal := stateData.Proposal
			height := stateData.Height
			// If +2/3 prevotes for *anything* for future round:
			switch {
			case stateData.Round < vote.Round && prevotes.HasTwoThirdsAny():
				// Round-skip if there is any 2/3+ of votes ahead of us
				_ = ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: height, Round: vote.Round}, stateData)

			case stateData.Round == vote.Round && cstypes.RoundStepPrevote <= stateData.Step: // current round
				blockID, ok := prevotes.TwoThirdsMajority()
				if ok && (stateData.isProposalComplete() || blockID.IsNil()) {
					_ = ctrl.Dispatch(ctx, &EnterPrecommitEvent{Height: height, Round: vote.Round}, stateData)
				} else if prevotes.HasTwoThirdsAny() {
					_ = ctrl.Dispatch(ctx, &EnterPrevoteWaitEvent{Height: height, Round: vote.Round}, stateData)
				}

			case proposal != nil && 0 <= proposal.POLRound && proposal.POLRound == vote.Round && stateData.isProposalComplete():
				// If the proposal is now complete, enter prevote of c.Round.
				_ = ctrl.Dispatch(ctx, &EnterPrevoteEvent{Height: height, Round: stateData.Round}, stateData)

			case waitingForTxs(stateData):
				// A polka in this round or one before ends a wait for
				// transactions (see waitingForTxs), including one completed
				// after a round skip certificate began the wait. So does a
				// prevote in a round after round 0, which waits only once a
				// certificate began it: another validator could not wait
				// there and went on to vote.
				_, polka := prevotes.TwoThirdsMajority()
				if polka || (vote.Round == stateData.Round && stateData.Round > 0) {
					_ = ctrl.Dispatch(ctx, &EnterProposeEvent{Height: height, Round: stateData.Round}, stateData)
				}
			}
			return added, err
		}
	}
}

func addVoteDispatchPrecommitMw(ctrl *Controller) AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			added, err := next(ctx, stateData, vote)
			if !added || err != nil || vote.Type != tmproto.PrecommitType {
				return added, err
			}

			precommits := stateData.Votes.Precommits(vote.Round)
			height := stateData.Height

			blockID, ok := precommits.TwoThirdsMajority()
			if !ok && stateData.Round <= vote.Round && precommits.HasTwoThirdsAny() {
				_ = ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: height, Round: vote.Round}, stateData)
				_ = ctrl.Dispatch(ctx, &EnterPrecommitWaitEvent{Height: height, Round: vote.Round}, stateData)
				return added, err
			}
			if !ok {
				return added, err
			}
			// Executed as TwoThirdsMajority could be from a higher round
			_ = ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: height, Round: vote.Round}, stateData)
			_ = ctrl.Dispatch(ctx, &EnterPrecommitEvent{Height: height, Round: vote.Round}, stateData)

			if blockID.IsNil() {
				_ = ctrl.Dispatch(ctx, &EnterPrecommitWaitEvent{Height: height, Round: vote.Round}, stateData)
				return added, err
			}
			_ = ctrl.Dispatch(ctx, &EnterCommitEvent{Height: height, CommitRound: vote.Round}, stateData)
			if precommits.HasTwoThirdsMajority() {
				_ = ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: stateData.Height}, stateData)
			}
			return added, err
		}
	}
}

func addVoteVerifyVoteExtensionMw(
	privVal privValidator,
	blockExec *blockExecutor,
	metrics *Metrics,
	evsw *eventemitter.EventEmitter,
) AddVoteMiddlewareFunc {
	evsw.AddListener(setPrivValidatorEventName, func(data eventemitter.EventData) error {
		privVal = data.(privValidator)
		return nil
	})
	// Touched only by the consensus goroutine, like every vote middleware.
	var rejected rejectedVotes
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			// Verify VoteExtension if precommit and not nil
			// https://github.com/tendermint/tendermint/issues/8487
			if vote.Type != tmproto.PrecommitType ||
				vote.BlockID.IsNil() ||
				privVal.IsProTxHashEqual(vote.ValidatorProTxHash) {
				// Skip the VerifyVoteExtension call if the vote was issued by this validator.
				return next(ctx, stateData, vote)
			}

			// If we already know of this vote, return false to not verify it multiple times
			existing := stateData.Votes.GetVoteSet(vote.Round, vote.Type).GetByIndex(vote.ValidatorIndex)
			if existing != nil &&
				bytes.Equal(existing.BlockSignature, vote.BlockSignature) &&
				bytes.Equal(existing.VoteExtensions.Fingerprint(), vote.VoteExtensions.Fingerprint()) {
				return false, nil
			}

			// The core fields of the vote message were already validated in the
			// consensus reactor when the vote was received.
			// Here, we verify the signature of the vote extension included in the vote
			// message.
			val := stateData.state.Validators.GetByIndex(vote.ValidatorIndex)
			if val == nil {
				return false, fmt.Errorf("validator index %d not found in validator set", vote.ValidatorIndex)
			}
			qt, qh := stateData.state.Validators.QuorumType, stateData.state.Validators.QuorumHash
			// Block signature first: it authenticates the vote for the cost of a
			// single pairing, so a forged precommit cannot force one pairing per
			// vote extension before being rejected. Extension signatures are still
			// fully verified for an authentic vote, keeping the ABCI call below
			// gated exactly as before.
			//
			// This is the only place a precommit received from a peer has its
			// signatures checked. The evidence handed on with it is what lets the
			// vote set store the vote without repeating the check, so an accepted
			// precommit costs one pass over its signatures rather than two.
			verified, err := types.VerifyVoteSignatures(
				vote,
				stateData.state.ChainID,
				qt,
				qh,
				val.PubKey,
				val.ProTxHash,
				verificationBudgetFromCtx(ctx),
			)
			if err != nil {
				return false, err
			}
			// A rejected commit of another round can leave the application
			// processing that round; it answers from the round processed last.
			if err := blockExec.ensureOwnRound(ctx, &stateData.RoundState); err != nil {
				return false, fmt.Errorf("cannot restore the round's processed block: %w", err)
			}
			err = blockExec.blockExec.VerifyVoteExtension(ctx, vote)
			metrics.MarkVoteExtensionReceived(err == nil)
			if err != nil {
				// Every copy logs at Debug (see isPeerFloodableError). A refusal
				// of a block not processed for the round is expected — the
				// application has no context for it yet — where one of a
				// processed block is a disagreement over the extensions, worth
				// one Warn: the first copy's, counted from when the block was
				// processed, so a refusal before that does not hide it.
				rs := &stateData.RoundState
				if errors.Is(err, sm.ErrVoteExtensionRejected) &&
					processedFor(rs, vote.Round) && rs.ProcessedBlockID.Equals(vote.BlockID) &&
					rejected.remember(vote) {
					log.FromCtxOrNop(ctx).Warn("application rejected a precommit's vote extensions for a block it processed; the precommit is not counted")
				}
				return false, err
			}
			return next(ctxWithVoteVerification(ctx, vote, verified), stateData, vote)
		}
	}
}

func addVoteValidateVoteMw() AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			// Height mismatch is ignored.
			// Not necessarily a bad peer, but not favorable behavior.
			if vote.Height != stateData.Height {
				return false, nil
			}
			// Ignore vote if we do not have public keys to verify votes
			if !stateData.Validators.HasPublicKeys {
				return false, nil
			}
			if vote.ValidatorIndex < 0 || int(vote.ValidatorIndex) >= stateData.Validators.Size() {
				return false, fmt.Errorf("validator index %d out of range (validator set size %d)", vote.ValidatorIndex, stateData.Validators.Size())
			}
			return next(ctx, stateData, vote)
		}
	}
}

func addVoteStatsMw(statsQueue *chanQueue[msgInfo]) AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			added, err := next(ctx, stateData, vote)
			if added {
				_ = statsQueue.send(ctx, msgInfoFromCtx(ctx))
			}
			return added, err
		}
	}
}

// add evidence to the pool
// when it's detected
func addVoteErrorMw(evpool evidencePool, logger log.Logger, privVal privValidator, emitter *eventemitter.EventEmitter) AddVoteMiddlewareFunc {
	emitter.AddListener(setPrivValidatorEventName, func(data eventemitter.EventData) error {
		privVal = data.(privValidator)
		return nil
	})
	// Touched only by the consensus goroutine, like every vote middleware.
	var reported rejectedVotes
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			added, err := next(ctx, stateData, vote)
			if err == nil {
				return added, err
			}
			if errors.Is(err, types.ErrVoteNonDeterministicSignature) {
				logger.Error("vote has non-deterministic signature", "err", err)
				return added, err
			}
			// If the vote height is off, we'll just ignore it,
			// But if it's a conflicting sig, add it to the c.evpool.
			// If it's otherwise invalid, punish peer.
			voteErr, ok := err.(*types.ErrVoteConflictingVotes)
			if !ok {
				return added, err
			}
			if privVal.IsZero() {
				return added, ErrPrivValidatorNotSet
			}
			if privVal.IsProTxHashEqual(vote.ValidatorProTxHash) {
				logger.Error("found conflicting vote from ourselves; did you unsafe_reset a validator?",
					"height", vote.Height,
					"round", vote.Round,
					"type", vote.Type)

				return added, err
			}

			// A conflicting vote is never stored, so its sender re-offers it
			// for the rest of the round (see PeerState.ReofferUnackedVotes).
			// The pool drops a duplicate when it forms the evidence; reporting
			// it once spares the pool's buffer and the log the copies.
			if !reported.remember(vote) {
				logger.Debug("conflicting vote delivered again; already reported to the evidence pool",
					"height", vote.Height, "round", vote.Round, "type", vote.Type, "val_index", vote.ValidatorIndex)
				return added, err
			}
			evpool.ReportConflictingVotes(voteErr.VoteA, voteErr.VoteB)
			logger.Error("found and sent conflicting votes to the evidence pool",
				"vote_a", voteErr.VoteA,
				"vote_b", voteErr.VoteB)
			return added, err
		}
	}
}

// rejectedVotesCap bounds a rejectedVotes memory. Nothing stored bounds a
// rejected vote, and a validator key signs one for any round and block, so
// past the cap a new vote is reported on every copy rather than remembered.
const rejectedVotesCap = 4096

// rejectedVotes remembers the peer votes of one height that were rejected for
// a reason no resend can change. A rejected vote is never stored, so no HasVote
// acknowledges it and its sender re-offers it for the rest of the round (see
// PeerState.ReofferUnackedVotes); remembering it lets only the first copy be
// reported. The memory is reset when the height changes.
type rejectedVotes struct {
	height int64
	seen   map[rejectedVoteKey]struct{}
}

type rejectedVoteKey struct {
	round          int32
	voteType       tmproto.SignedMsgType
	validatorIndex int32
	blockKey       string
}

// remember records the vote's rejection and reports whether it is the first of
// that vote at its height. A vote the full memory cannot take is not recorded,
// so every copy of it counts as the first.
func (r *rejectedVotes) remember(vote *types.Vote) (first bool) {
	if r.seen == nil || r.height != vote.Height {
		r.height, r.seen = vote.Height, map[rejectedVoteKey]struct{}{}
	}
	key := rejectedVoteKey{vote.Round, vote.Type, vote.ValidatorIndex, vote.BlockID.Key()}
	if _, seen := r.seen[key]; seen {
		return false
	}
	if len(r.seen) < rejectedVotesCap {
		r.seen[key] = struct{}{}
	}
	return true
}

func addVoteLoggingMw() AddVoteMiddlewareFunc {
	return func(next AddVoteFunc) AddVoteFunc {
		return func(ctx context.Context, stateData *StateData, vote *types.Vote) (bool, error) {
			logger := log.FromCtxOrNop(ctx)
			logger.Trace("adding vote to vote set")
			added, err := next(ctx, stateData, vote)
			if !added {
				if err != nil {
					// Debug, not Error: a not-added vote is usually
					// peer-attributable (invalid signature, unexpected step) and
					// can be flooded by an unprivileged peer. The genuinely
					// notable cases (non-deterministic and conflicting
					// signatures) are still logged at Error by addVoteErrorMw.
					// Logging here at Error let a vote flood emit an Error line
					// per message.
					logger.Debug("vote not added", "error", err)
					if errors.Is(err, types.ErrVoteNonDeterministicSignature) {
						return added, err
					}
					// Either
					// 1) bad peer OR
					// 2) not a bad peer? this can also err sometimes with "Unexpected step" OR
					// 3) tmkms use with multiple validators connecting to a single tmkms instance
					//		(https://github.com/tendermint/tendermint/issues/3839).
					// return added, ErrAddingVote
				}
				return added, err
			}
			votes := stateData.Votes.GetVoteSet(vote.Round, vote.Type)
			logger.Debug("vote added", "data", votes, "nil", vote.BlockID.IsNil())
			return added, err
		}
	}
}

func withVoterMws(fn AddVoteFunc, mws ...AddVoteMiddlewareFunc) AddVoteFunc {
	for _, mw := range mws {
		fn = mw(fn)
	}
	return fn
}
