package consensus

import (
	"bytes"
	"context"
	"fmt"
	"time"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// Proposaler is used to set and create a proposal
// This structure must implement internal/consensus/types/Proposaler interface
type Proposaler struct {
	logger         log.Logger
	metrics        *Metrics
	privVal        privValidator
	msgInfoQueue   *msgInfoQueue
	blockExec      *blockExecutor
	replayMode     bool
	committedState sm.State
}

// NewProposaler creates and returns a new Proposaler
func NewProposaler(
	logger log.Logger,
	metrics *Metrics,
	privVal privValidator,
	queue *msgInfoQueue,
	blockExec *blockExecutor,
) *Proposaler {
	return &Proposaler{
		logger:       logger,
		metrics:      metrics,
		privVal:      privVal,
		msgInfoQueue: queue,
		blockExec:    blockExec,
	}
}

// Set updates Proposal, ProposalReceiveTime and ProposalBlockParts in RoundState if the passed proposal met conditions
func (p *Proposaler) Set(
	ctx context.Context,
	proposal *types.Proposal,
	receivedAt time.Time,
	rs *cstypes.RoundState,
) error {

	if rs.Proposal != nil {
		// We already have a proposal
		return nil
	}

	if proposal.Height != rs.Height || proposal.Round != rs.Round {
		// The proposal is attacker-controlled and unbounded in size, so it is
		// identified rather than echoed, at any level.
		p.logger.Debug("received proposal for invalid height/round, ignoring",
			"proposal_height", proposal.Height, "proposal_round", proposal.Round,
			"height", rs.Height, "round", rs.Round, "received", receivedAt)
		return nil
	}

	// Keep a later-round proposal from disrupting the committed-block download.
	if rs.Commit != nil && rs.ProposalBlockParts.HasHeader(rs.Commit.BlockID.PartSetHeader) &&
		!proposal.BlockID.Equals(rs.Commit.BlockID) {
		return nil
	}

	// Verify POLRound, which must be -1 or in range [0, proposal.Round).
	if proposal.POLRound < -1 ||
		(proposal.POLRound >= 0 && proposal.POLRound >= proposal.Round) {
		return ErrInvalidProposalPOLRound
	}

	if proposal.CoreChainLockedHeight < p.committedState.LastCoreChainLockedBlockHeight {
		return ErrInvalidProposalCoreHeight
	}

	// Checked before anything is allocated for it.
	if err := types.ValidateWitnessPartSetHeader(proposal.WitnessPartSetHeader, p.committedState.ConsensusParams); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidProposalWitnessHeader, err)
	}

	// Parts may finish before a replacement proposal arrives.
	if rs.ProposalBlock != nil && rs.ProposalBlockParts != nil {
		if !rs.ProposalBlockHasID(proposal.BlockID) {
			return ErrInvalidProposalBlockID
		}
		if rs.ProposalBlock.CoreChainLockedHeight != proposal.CoreChainLockedHeight {
			return ErrInvalidProposalCoreHeight
		}
		if !witnessHeadersEqual(rs.ProposalBlock.WitnessPartSetHeader, proposal.WitnessPartSetHeader) {
			return fmt.Errorf("%w: witness part set header differs", ErrInvalidProposalBlockID)
		}
	}

	signed, err := p.verifyProposal(ctx, proposal, rs)
	if err != nil {
		return err
	}
	rs.Proposal = proposal
	rs.ProposalReceiveTime = receivedAt

	p.proposalTimestampDifferenceMetric(*rs)
	// A part set already under way is kept: verifyProposal has established that
	// this proposal names the block it is collecting, and the parts in it are
	// that block's.
	if rs.ProposalBlockParts == nil {
		p.metrics.MarkBlockGossipStarted()
		rs.ProposalBlockParts = types.NewPartSetFromHeader(proposal.BlockID.PartSetHeader)
	}
	// Only the proposer's signature covers the witness part set header: a
	// commit that matches the proposal does not.
	if signed && p.committedState.ConsensusParams.Version.SegregatedWitnessEnabled() &&
		proposal.WitnessPartSetHeader != nil {
		collectProposalWitness(rs, proposal.BlockID, *proposal.WitnessPartSetHeader)
	}

	p.logger.Info("received proposal",
		"proposal", proposal,
		"height", proposal.Height,
		"round", proposal.Round,
		"received", receivedAt)
	return nil
}

// Create creates, signs and sends a created proposal to the queue
//
// RoundState.ValidBlock is re-proposed with ValidRound as its POL round if it
// is set and still usable; otherwise a new block is created and proposed
// without a POL round.
func (p *Proposaler) Create(ctx context.Context, height int64, round int32, rs *cstypes.RoundState) error {
	block, blockParts, polRound := rs.ValidBlock, rs.ValidBlockParts, rs.ValidRound
	segwitEnabled := p.committedState.ConsensusParams.Version.SegregatedWitnessEnabled()
	var witnessParts *types.PartSet
	if p.checkValidBlock(rs) {
		if segwitEnabled {
			if w := validBlockWitnessForCreate(rs); w != nil {
				witnessParts = w.Parts
			}
		}
	} else {
		// Receivers check the polka at POLRound against the proposed block, and
		// a new block has none: ValidRound here would make them prevote nil.
		polRound = -1
		var err error
		start := time.Now()
		block, blockParts, witnessParts, err = p.createProposalBlock(ctx, round, rs)
		p.logger.Trace("createProposalBlock executed", "took", time.Since(start).String())

		if err != nil {
			return err
		}
	}
	logger := p.logger.With(
		"height", height,
		"round", round)

	// Make proposal
	proposal := makeProposal(height, round, polRound, block, blockParts)
	if segwitEnabled && block.WitnessPartSetHeader != nil {
		proposal.WitnessPartSetHeader = &types.PartSetHeader{
			Total: block.WitnessPartSetHeader.Total,
			Hash:  bytes.Clone(block.WitnessPartSetHeader.Hash),
		}
	}

	// Sign proposal
	err := p.signProposal(ctx, height, proposal)
	if err != nil {
		if !p.replayMode {
			logger.Error("propose step; failed signing proposal", "error", err)
			return err
		}
		p.logger.Error("replay; failed signing proposal", "proposal", proposal, "error", err)
		return err
	}
	p.logger.Debug("signed proposal", "proposal", proposal)
	p.sendMessages(ctx, &ProposalMessage{proposal})
	p.sendMessages(ctx, blockPartsToMessages(rs.Height, rs.Round, blockParts)...)
	if segwitEnabled && witnessParts != nil && witnessParts.IsComplete() {
		p.sendMessages(ctx, witnessPartsToMessages(rs.Height, rs.Round, witnessParts)...)
	}
	return nil
}

// createProposalBlock creates a new block from the mempool and returns it
// with its parts and the parts of its sidecar, nil when it has none.
func (p *Proposaler) createProposalBlock(
	ctx context.Context,
	round int32,
	rs *cstypes.RoundState,
) (*types.Block, *types.PartSet, *types.PartSet, error) {
	block, witnessParts, err := p.blockExec.create(ctx, rs, round)
	if err != nil {
		p.logger.Error("unable to create proposal block", "error", err)
		return nil, nil, nil, err
	}
	if block == nil {
		return nil, nil, nil, err
	}
	p.metrics.ProposalCreateCount.Add(1)
	blockParts, err := block.MakePartSet(types.BlockPartSizeBytes)
	if err != nil {
		p.logger.Error("unable to create proposal block part set", "error", err)
		return nil, nil, nil, err
	}
	return block, blockParts, witnessParts, nil
}

func (p *Proposaler) signProposal(ctx context.Context, height int64, proposal *types.Proposal) error {
	protoProposal := proposal.ToProto()

	// validator-set at a proposal height
	valSetAtHeight := p.committedState.ValidatorsAtHeight(height)
	quorumHash := valSetAtHeight.QuorumHash

	// wait the max amount we would wait for a proposal
	ctxto, cancel := context.WithTimeout(ctx, p.committedState.ConsensusParams.Timeout.Propose)
	defer cancel()

	_, err := p.privVal.SignProposal(ctxto, p.committedState.ChainID, valSetAtHeight.QuorumType, quorumHash, protoProposal)
	if err != nil {
		return err
	}
	proposal.Signature = protoProposal.Signature
	return nil
}

func (p *Proposaler) checkValidBlock(rs *cstypes.RoundState) bool {
	if rs.ValidBlock == nil {
		return false
	}
	if p.committedState.ConsensusParams.Version.SegregatedWitnessEnabled() {
		if w := verifiedInvalidWitness(rs.ValidBlock, rs.ValidWitness); w != nil {
			p.logger.Debug("valid block has an invalid witness sidecar; proposing a new block",
				"height", rs.Height, "round", rs.ValidRound, "block", rs.ValidBlock.Hash())
			return false
		}
	}
	sp := p.committedState.ConsensusParams.Synchrony.SynchronyParamsOrDefaults()
	if rs.Height == p.committedState.InitialHeight {
		// by definition, initial block must have genesis time
		return rs.ValidBlock.Time.Equal(p.committedState.LastBlockTime)
	}
	if !rs.ValidBlock.IsTimely(rs.ValidBlockRecvTime, sp, rs.ValidRound) {
		p.logger.Error(
			"proposal block is not timely",
			"height", rs.Height,
			"round", rs.ValidRound,
			"received", rs.ValidBlockRecvTime,
			"block", rs.ValidBlock.Hash())
		return false
	}
	return true
}

func (p *Proposaler) proposalTimestampDifferenceMetric(rs cstypes.RoundState) {
	if rs.Proposal != nil && rs.Proposal.POLRound == -1 {
		sp := p.committedState.ConsensusParams.Synchrony.SynchronyParamsOrDefaults()
		recvTime := rs.ProposalReceiveTime
		if rs.Height == p.committedState.InitialHeight {
			recvTime = p.committedState.LastBlockTime // genesis time
		}
		timely := rs.Proposal.CheckTimely(recvTime, sp, rs.Round)
		p.metrics.ProposalTimestampDifference.With("is_timely", fmt.Sprintf("%t", timely == 0)).
			Observe(rs.ProposalReceiveTime.Sub(rs.Proposal.Timestamp).Seconds())
	}
}

func (p *Proposaler) sendMessages(ctx context.Context, msgs ...Message) {
	for _, msg := range msgs {
		err := p.msgInfoQueue.send(ctx, msg, "")
		if err != nil {
			// just warning, we don't want to stop the proposaler
			p.logger.Error("proposaler failed to send message to msgInfoQueue", "error", err)
		}
	}
}

// verifyProposal checks proposal against the round state and the proposer's
// signature, and reports whether the signature was checked: without the
// proposer's public key, a proposal is accepted on a matching commit alone.
func (p *Proposaler) verifyProposal(ctx context.Context, proposal *types.Proposal, rs *cstypes.RoundState) (bool, error) {
	if proposal.Height != rs.Height || proposal.Round != rs.Round {
		return false, fmt.Errorf("proposal for invalid height/round, proposal height %d, round %d, expected height %d, round %d",
			proposal.Height, proposal.Round, rs.Height, rs.Round)
	}

	// Resolved once: the refusal below names the proposer, and the branch after it
	// decides whether a signature can be checked at all.
	proposer, err := rs.ProposerSelector.GetProposer(rs.Height, rs.Round)
	if err != nil {
		return false, fmt.Errorf("error getting proposer: %w", err)
	}

	// A round state that has already fixed a block settles which block this round
	// produced, so a disagreeing proposal is refused whether or not its signature
	// can be checked. Refusing costs a BlockID comparison and the lookup above and
	// spends no verification permit; the data channel's rate limit bounds it.
	if err := p.checkProposalAgainstRoundState(proposal, rs, proposer); err != nil {
		return false, err
	}

	if !rs.Validators.HasPublicKeys || proposer.PubKey == nil {
		return false, p.verifyProposalForNonValidatorSet(proposal, rs)
	}

	// Signature verification and digest derivation run on the consensus
	// goroutine. Nothing de-duplicates a proposal that fails that
	// check: rs.Proposal is set only by one that passes, so every further copy
	// is verified again. The permit is what bounds the work a sender can force
	// that way, and it is taken before the digest so the derivation is inside
	// the bound too. Refusing it is a local drop, not a verdict on the sender.
	if budget := verificationBudgetFromCtx(ctx); budget != nil && !budget.Allow(baseMessageCost) {
		return false, types.ErrVerificationBudgetExhausted
	}

	protoProposal := proposal.ToProto()
	stateValSet := p.committedState.Validators
	proposalBlockSignID := types.ProposalBlockSignID(
		p.committedState.ChainID,
		protoProposal,
		stateValSet.QuorumType,
		stateValSet.QuorumHash,
	)

	if proposer.PubKey.VerifySignatureDigest(proposalBlockSignID, proposal.Signature) {
		return true, nil
	}
	// Anyone may send a proposal that does not verify, and the message is
	// theirs to choose, so neither the level nor the payload of this line may
	// scale with what they send: it identifies the round and the key the check
	// was made against, and nothing that came off the wire. The counter is what
	// an operator watches instead, since a proposal from the real proposer
	// failing this check is worth knowing about and the log line is too quiet
	// to carry that on its own.
	p.metrics.ProposalVerifyFailures.Add(1)
	p.logger.Debug(
		"proposal signature verification failed",
		"height", rs.Height,
		"proposal_height", proposal.Height,
		"proposal_round", proposal.Round,
		"proposer_proTxHash", proposer.ProTxHash.ShortString(),
		"quorumType", stateValSet.QuorumType,
		"quorumHash", stateValSet.QuorumHash)
	return false, ErrInvalidProposalSignature
}

// checkProposalAgainstRoundState refuses a proposal naming a block other than
// the one the round is already committed to collecting. Two things fix that
// block: a commit for the same height and round, whose verified threshold
// signature settles it outright, and a part set already under way, which is a
// Merkle root over exactly one block's bytes and so can complete into no other.
// A proposal that disagrees with either cannot be acted on, and installing it
// makes the round state reject the parts it is itself waiting for.
func (p *Proposaler) checkProposalAgainstRoundState(
	proposal *types.Proposal,
	rs *cstypes.RoundState,
	proposer *types.Validator,
) error {
	err := roundStateRefusal(proposal, rs)
	if err == nil {
		return nil
	}
	// A mismatching block ID is free to produce, so this cannot be louder
	// than Debug.
	p.logger.Debug("proposal names a block the round is not collecting",
		"height", proposal.Height,
		"round", proposal.Round,
		"reason", err,
		"proposer_proTxHash", proposer.ProTxHash.ShortString())
	return err
}

// roundStateRefusal names what in the round state has already fixed a different
// block, or nil when nothing has. The two answers are kept apart because they
// are different observations about the sender: disagreeing with a part set means
// the block cannot be assembled, disagreeing with a commit contradicts a
// verified threshold signature.
func roundStateRefusal(proposal *types.Proposal, rs *cstypes.RoundState) error {
	commit := rs.Commit
	if commit != nil && commit.Height == proposal.Height && commit.Round == proposal.Round &&
		!proposal.BlockID.Equals(commit.BlockID) {
		return ErrInvalidProposalForCommit
	}
	if rs.ProposalBlockParts != nil && !rs.ProposalBlockParts.HasHeader(proposal.BlockID.PartSetHeader) {
		return ErrInvalidProposalForPartSet
	}
	// Nothing has fixed a block; the signature is the only attestation.
	return nil
}

// verifyProposalForNonValidatorSet attests to the proposal's block when the
// validator set is unready or the proposer key is missing. It independently
// checks that the parked commit matches the proposal's height, round, and block ID.
func (p *Proposaler) verifyProposalForNonValidatorSet(proposal *types.Proposal, rs *cstypes.RoundState) error {
	commit := rs.Commit
	if commit == nil || commit.Height != proposal.Height || commit.Round != proposal.Round {
		// We received a proposal we can not check
		return ErrUnableToVerifyProposal
	}
	if !proposal.BlockID.Equals(commit.BlockID) {
		return ErrInvalidProposalForCommit
	}
	return nil
}

func (p *Proposaler) Subscribe(emitter *eventemitter.EventEmitter) {
	emitter.AddListener(committedStateUpdateEventName, func(obj eventemitter.EventData) error {
		p.committedState = obj.(sm.State)
		return nil
	})
	emitter.AddListener(setReplayModeEventName, func(obj eventemitter.EventData) error {
		p.replayMode = obj.(bool)
		return nil
	})
	emitter.AddListener(setPrivValidatorEventName, func(obj eventemitter.EventData) error {
		p.privVal = obj.(privValidator)
		return nil
	})
}

func makeProposal(height int64, round, polRound int32, block *types.Block, blockParts *types.PartSet) *types.Proposal {
	propBlockID := block.BlockID(blockParts)
	proposal := types.NewProposal(
		height,
		block.CoreChainLockedHeight,
		round,
		polRound,
		propBlockID,
		block.Header.Time,
	)
	proposal.SetCoreChainLockUpdate(block.CoreChainLock)
	return proposal
}

func witnessPartsToMessages(height int64, round int32, witnessParts *types.PartSet) []Message {
	msgs := make([]Message, witnessParts.Total())
	for i := range msgs {
		msgs[i] = &WitnessPartMessage{height, round, witnessParts.GetPart(i)}
	}
	return msgs
}

func blockPartsToMessages(height int64, round int32, blockParts *types.PartSet) []Message {
	msgs := make([]Message, blockParts.Total())
	for i := 0; i < int(blockParts.Total()); i++ {
		part := blockParts.GetPart(i)
		msgs[i] = &BlockPartMessage{height, round, part}
	}
	return msgs
}
