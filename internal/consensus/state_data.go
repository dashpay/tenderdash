package consensus

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dashpay/tenderdash/config"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	selectproposer "github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	"github.com/dashpay/tenderdash/types"
)

var (
	errPrevoteProposalBlockNil  = errors.New("proposal-block is nil")
	errPrevoteProposalNil       = errors.New("proposal is nil")
	errPrevoteTimestampNotEqual = errors.New("proposal timestamp not equal")
	errPrevoteProposalNotTimely = errors.New("proposal is not timely")
	errPrevoteInvalidChainLock  = errors.New("proposal-block chain lock is invalid")
)

// StateDataStore is a state-data store
type StateDataStore struct {
	mtx               sync.Mutex
	roundState        cstypes.RoundState
	committedState    sm.State
	metrics           *Metrics
	logger            log.Logger
	config            *config.ConsensusConfig
	emitter           *eventemitter.EventEmitter
	replayMode        bool
	version           int64
	localProTxHash    types.ProTxHash
	missingKeysQuorum string
}

// NewStateDataStore creates and returns a new state-data store
func NewStateDataStore(
	metrics *Metrics,
	logger log.Logger,
	cfg *config.ConsensusConfig,
	emitter *eventemitter.EventEmitter,
) *StateDataStore {
	return &StateDataStore{
		metrics: metrics,
		logger:  logger,
		config:  cfg,
		emitter: emitter,
	}
}

// Get returns the state-data
func (s *StateDataStore) Get() StateData {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.load()
}

// Update updates state-data with candidate
func (s *StateDataStore) Update(candidate StateData) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.update(candidate)
}

// UpdateAndGet updates state-data with a candidate and returns updated state-data
func (s *StateDataStore) UpdateAndGet(candidate StateData) (StateData, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	err := s.update(candidate)
	if err != nil {
		return StateData{}, err
	}
	return s.load(), nil
}

// UpdateReplayMode safe updates replay-mode flag
func (s *StateDataStore) UpdateReplayMode(flag bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.replayMode = flag
}

func (s *StateDataStore) load() StateData {
	return StateData{
		config:     s.config,
		RoundState: s.roundState,
		state:      s.committedState,
		version:    s.version,
		metrics:    s.metrics,
		replayMode: s.replayMode,
		store:      s,
		logger:     s.logger,
	}
}

func (s *StateDataStore) update(candidate StateData) error {
	if candidate.version != s.version {
		return fmt.Errorf("mismatch state-data versions actual %d want %d", candidate.version, s.version)
	}
	readinessChanged := candidate.Height != s.roundState.Height || candidate.Validators != s.roundState.Validators
	s.roundState = candidate.RoundState
	if s.committedState.LastBlockHeight == 0 || s.committedState.LastBlockHeight < candidate.state.LastBlockHeight {
		// fires the event to update committed-state in those components that have a reference with this data
		s.emitter.Emit(committedStateUpdateEventName, candidate.state)
	}
	s.committedState = candidate.state
	if readinessChanged {
		s.reportQuorumKeyReadiness()
	}
	s.version++
	return nil
}

func (s *StateDataStore) Subscribe(evsw *eventemitter.EventEmitter) {
	evsw.AddListener(setPrivValidatorEventName, func(obj eventemitter.EventData) error {
		s.mtx.Lock()
		defer s.mtx.Unlock()
		s.localProTxHash = obj.(privValidator).ProTxHash.Copy()
		s.reportQuorumKeyReadiness()
		return nil
	})
	evsw.AddListener(setReplayModeEventName, func(obj eventemitter.EventData) error {
		s.UpdateReplayMode(obj.(bool))
		return nil
	})
}

// Called with s.mtx held, after installing active state or the local identity.
func (s *StateDataStore) reportQuorumKeyReadiness() {
	if s.metrics == nil || s.logger == nil {
		return
	}
	vals := s.roundState.Validators
	if vals.IsNilOrEmpty() || len(s.localProTxHash) == 0 ||
		!vals.HasProTxHash(s.localProTxHash) || vals.HasPublicKeys {
		s.metrics.ValidatorMissingQuorumKeys.Set(0)
		if s.missingKeysQuorum != "" && vals != nil && vals.HasPublicKeys &&
			vals.QuorumHash.String() == s.missingKeysQuorum {
			s.logger.Info("quorum member public keys restored",
				"quorum_hash", s.missingKeysQuorum, "height", s.roundState.Height)
		}
		s.missingKeysQuorum = ""
		return
	}
	s.metrics.ValidatorMissingQuorumKeys.Set(1)
	quorum := vals.QuorumHash.String()
	if s.missingKeysQuorum != quorum {
		s.logger.Error("active validator is missing quorum member public keys; waiting for an application validator-set update",
			"quorum_hash", quorum, "height", s.roundState.Height)
		s.missingKeysQuorum = quorum
	}
}

// StateData is a copy of the current RoundState and state.State stored in the store
// Along with data, StateData provides some methods to check or update data inside
type StateData struct {
	config *config.ConsensusConfig
	cstypes.RoundState
	state      sm.State // State until height-1.
	logger     log.Logger
	metrics    *Metrics
	store      *StateDataStore
	version    int64
	replayMode bool
}

// Save persists the current state-data using store and updates state-data with the version inclusive
func (s *StateData) Save() error {
	stateData, err := s.store.UpdateAndGet(*s)
	if err != nil {
		return err
	}
	s.RoundState = stateData.RoundState
	s.state = stateData.state
	s.version = stateData.version
	return nil
}

func (s *StateData) isProposer(proTxHash types.ProTxHash) bool {
	prop, err := s.ProposerSelector.GetProposer(s.Height, s.Round)
	if err != nil {
		s.logger.Error("error getting proposer", "err", err, "height", s.Height, "round", s.Round)
		return false
	}
	return proTxHash != nil && bytes.Equal(prop.ProTxHash.Bytes(), proTxHash.Bytes())
}

func (s *StateData) isValidator(proTxHash types.ProTxHash) bool {
	return s.state.Validators.HasProTxHash(proTxHash)
}

// Returns true if the proposal block is complete, with its valid sidecar if it
// has one, && (if POLRound was proposed, we have +2/3 prevotes from there).
func (s *StateData) isProposalComplete() bool {
	if s.Proposal == nil || s.ProposalBlock == nil || !sidecarReady(&s.RoundState) {
		return false
	}
	// we have the proposal. if there's a POLRound,
	// make sure we have the prevotes from it too
	if s.Proposal.POLRound < 0 {
		return true
	}
	// if this is false the proposer is lying or we haven't received the POL yet
	return s.Votes.Prevotes(s.Proposal.POLRound).HasTwoThirdsMajority()
}

func (s *StateData) updateRoundStep(round int32, step cstypes.RoundStepType) {
	if !s.replayMode {
		if round != s.Round || round == 0 && step == cstypes.RoundStepNewRound {
			s.metrics.MarkRound(s.Round, s.StartTime)
		}
		if s.Step != step {
			s.metrics.MarkStep(s.Step)
		}
	}
	s.Round = round
	s.Step = step

	if err := s.ProposerSelector.UpdateHeightRound(s.Height, round); err != nil {
		s.logger.Error("error updating proposer scores",
			"height", s.Height, "round", round,
			"err", err)
	}
}

// Updates State and increments height to match that of state.
// The round becomes 0 and cs.Step becomes cstypes.RoundStepNewHeight.
func (s *StateData) updateToState(state sm.State, commit *types.Commit, blockStore selectproposer.BlockStore) {
	if s.CommitRound > -1 && 0 < s.Height && s.Height != state.LastBlockHeight {
		panic(fmt.Sprintf(
			"updateToState() expected state height of %v but found %v",
			s.Height, state.LastBlockHeight,
		))
	}

	if !s.state.IsEmpty() {
		if s.state.LastBlockHeight > 0 && s.state.LastBlockHeight+1 != s.Height {
			// This might happen when someone else is mutating cs.state.
			// Someone forgot to pass in state.Copy() somewhere?!
			panic(fmt.Sprintf(
				"inconsistent committedState.LastBlockHeight+1 %v vs cs.Height %v",
				s.state.LastBlockHeight+1, s.Height,
			))
		}
		if s.state.LastBlockHeight > 0 && s.Height == s.state.InitialHeight {
			panic(fmt.Sprintf(
				"inconsistent committedState.LastBlockHeight %v, expected 0 for initial height %v",
				s.state.LastBlockHeight, s.state.InitialHeight,
			))
		}

		// If state isn't further out than cs.state, just ignore.
		// This happens when SwitchToConsensus() is called in the reactor.
		// We don't want to reset e.g. the Votes, but we still want to
		// signal the new round step, because other services (eg. txNotifier)
		// depend on having an up-to-date peer state!
		if state.LastBlockHeight < s.state.LastBlockHeight {
			//s.logger.Debug(
			//	"ignoring updateToState()",
			//	"new_height", state.LastBlockHeight+1,
			//	"old_height", s.state.LastBlockHeight+1)
			//s.newStep()
			return
		}
	}

	// Reset fields based on state.

	switch {
	case state.LastBlockHeight == 0: // Very first commit should be empty.
		s.LastCommit = (*types.Commit)(nil)
	case s.CommitRound > -1 && s.Votes != nil && commit == nil: // Otherwise, use cs.Votes
		if !s.Votes.Precommits(s.CommitRound).HasTwoThirdsMajority() {
			panic(fmt.Sprintf(
				"wanted to form a commit, but precommits (H/R: %d/%d) didn't have 2/3+: %v",
				state.LastBlockHeight, s.CommitRound, s.Votes.Precommits(s.CommitRound),
			))
		}
		precommits := s.Votes.Precommits(s.CommitRound)
		s.LastCommit = precommits.MakeCommit()
	case commit != nil:
		s.LastCommit = commit
	case s.LastCommit == nil:
		// NOTE: when Tendermint starts, it has no votes. reconstructLastCommit
		// must be called to reconstruct LastPrecommits from SeenCommit.
		panic(fmt.Sprintf(
			"last commit cannot be empty after initial block (H:%d)",
			state.LastBlockHeight+1,
		))
	}

	// Next desired block height
	height := state.LastBlockHeight + 1
	if height == 1 {
		height = state.InitialHeight
	}

	// state.Validators contain validator set at (state.LastBlockHeight+1, 0)
	validators := state.Validators

	if s.Validators == nil ||
		!bytes.Equal(s.Validators.QuorumHash, validators.QuorumHash) ||
		s.Validators.VotingPowerThreshold != validators.VotingPowerThreshold {
		s.logger.Info("Updating validators", "from", s.Validators.BasicInfoString(),
			"to", validators.BasicInfoString())
		if validators.BelowStrictThreshold() {
			s.logger.Warn("validator set voting threshold is below the 2/3+1 BFT safety bound; fault tolerance is reduced",
				"quorum_type", validators.QuorumType.Name(),
				"threshold", validators.QuorumVotingThresholdPower(),
				"total_power", validators.TotalVotingPower(),
				"strict_floor", validators.StrictVotingPowerFloor())
		}
	}

	s.Validators = validators
	var err error

	s.ProposerSelector, err = selectproposer.NewProposerSelector(
		state.ConsensusParams,
		s.Validators,
		height,
		0,
		blockStore,
		s.logger,
	)
	if err != nil {
		s.logger.Error("error creating proposer selector", "height", height, "round", 0, "validators", s.Validators, "err", err)
		panic(fmt.Sprintf("error creating proposer selector: %v", err))
	}

	s.logger.Trace("updating state height", "newHeight", height)

	if s.CommitTime.IsZero() {
		// "Now" makes it easier to sync up dev nodes.
		s.StartTime = tmtime.Now()
	} else {
		s.StartTime = s.CommitTime
	}

	s.Proposal = nil
	s.ProposalReceiveTime = time.Time{}
	s.ProposalBlock = nil
	s.ProposalBlockParts = nil
	s.ProposalWitness = nil
	s.LockedRound = -1
	s.LockedBlock = nil
	s.LockedBlockParts = nil
	s.LockedWitness = nil
	s.ValidRound = -1
	s.ValidBlock = nil
	s.ValidBlockParts = nil
	s.ValidWitness = nil
	s.Commit = nil
	s.Votes = cstypes.NewHeightVoteSet(state.ChainID, height, validators, cstypes.WithLogger(s.logger))
	s.CommitRound = -1
	s.LastValidators = state.LastValidators
	s.TriggeredTimeoutPrecommit = false
	s.ProposeNextBlockImmediately = false
	s.RoundSkip = nil
	s.TxsReported = false

	s.state = state

	// RoundState fields
	s.updateHeight(height)
	s.updateRoundStep(0, cstypes.RoundStepNewHeight)
}

func (s *StateData) updateHeight(height int64) {
	s.metrics.Height.Set(float64(height))
	s.Height = height
}

// InitialHeight returns an initial height
func (s *StateData) InitialHeight() int64 {
	return s.state.InitialHeight
}

func (s *StateData) HeightVoteSet() (int64, *cstypes.HeightVoteSet) {
	return s.Height, s.Votes
}

// proposalIsTimely returns an error if the proposal is not timely
func (s *StateData) proposalIsTimely() error {
	if s.Height == s.state.InitialHeight {
		// by definition, initial block must have genesis time
		if !s.Proposal.Timestamp.Equal(s.state.LastBlockTime) {
			return fmt.Errorf(
				"%w: initial block must have genesis time: height %d, round %d, proposal time %v, genesis time %v",
				errPrevoteProposalNotTimely, s.Height, s.Round, s.Proposal.Timestamp, s.state.LastBlockTime,
			)
		}

		return nil
	}

	sp := s.state.ConsensusParams.Synchrony.SynchronyParamsOrDefaults()
	switch s.Proposal.CheckTimely(s.ProposalReceiveTime, sp, s.Round) {
	case 0:
		return nil
	case -1: // too early
		return fmt.Errorf(
			"%w: received too early: height %d, round %d, delay %s",
			errPrevoteProposalNotTimely, s.Height, s.Round,
			s.ProposalReceiveTime.Sub(s.Proposal.Timestamp).String(),
		)
	case 1: // too late
		if s.replayMode {
			// In replay, the receive time is the WAL time, which can lag the receipt.
			return nil
		}
		return fmt.Errorf(
			"%w: received too late: height %d, round %d, delay %s",
			errPrevoteProposalNotTimely, s.Height, s.Round,
			s.ProposalReceiveTime.Sub(s.Proposal.Timestamp).String(),
		)
	default:
		panic("unexpected return value from isTimely")
	}
}

// proposalHasPOL reports whether the proposal names an earlier round as its POL
// round and this node holds +2/3 prevotes for exactly the proposal block there.
// Correct validators found such a block timely when it was first proposed, so its
// re-proposal is not judged again (PBTS, rule at line 28).
func (s *StateData) proposalHasPOL() bool {
	polRound := s.Proposal.POLRound
	if polRound < 0 || polRound >= s.Round {
		return false
	}
	blockID, ok := s.Votes.Prevotes(polRound).TwoThirdsMajority()
	return ok && s.ProposalBlockHasID(blockID)
}

// preferredWitness uses a complete, verified witness for blockID from the
// valid slot, then the locked slot, falling back to the caller's default.
// When updateValidBlock installs a new block, it has already put the proposal's
// own witness in the valid slot, so only the locked slot can supply another copy.
func (s *StateData) preferredWitness(blockID types.BlockID, fallback *cstypes.BlockWitness) *cstypes.BlockWitness {
	if reused := reusableBlockWitnessForID(&s.RoundState, blockID); reused != nil {
		return reused
	}
	return fallback
}

// Updates ValidBlock to current proposal.
// Returns true if the block was updated.
func (s *StateData) updateValidBlock() bool {
	s.ValidRound = s.Round
	// we only update valid block if it's not set already; otherwise we might overwrite the recv time
	blockID := s.ProposalBlock.BlockID(s.ProposalBlockParts)
	if !s.ValidBlockHasID(blockID) {
		s.ValidBlock = s.ProposalBlock
		// Only a proposal for this block dates it; one for another block measures
		// the arrival of something else and is dropped as stale moments later. With
		// no live proposal to date it, now is when this node learned the block --
		// and the zero time is not an option, since propose reads this back and the
		// zero time is not timely.
		s.ValidBlockRecvTime = tmtime.Now()
		if s.Proposal != nil && s.Proposal.BlockID.Equals(blockID) && !s.ProposalReceiveTime.IsZero() {
			s.ValidBlockRecvTime = s.ProposalReceiveTime
		}
		s.ValidBlockParts = s.ProposalBlockParts
		s.ValidWitness = s.ProposalWitness
		if witnessRulesAt(s, s.Height) && s.ValidBlockParts != nil {
			s.ValidWitness = s.preferredWitness(blockID, s.ValidWitness)
		}

		return true
	}

	if witnessRulesAt(s, s.Height) {
		s.ValidWitness = refreshSlotWitness(s.ValidBlock, s.ValidWitness, s.ProposalWitness)
		if s.ValidBlockParts != nil {
			s.ValidWitness = s.preferredWitness(blockID, s.ValidWitness)
		}
	}

	s.logger.Debug("valid block is already up to date, not updating",
		"proposal_block", s.ProposalBlock.Hash(),
		"proposal_round", s.Round,
		"valid_block", s.ValidBlock.Hash(),
		"valid_block_round", s.ValidRound,
	)

	return false
}

// Locks the proposed block.
// You might also need to call updateValidBlock().
func (s *StateData) updateLockedBlock() {
	s.LockedRound = s.Round
	s.LockedBlock = s.ProposalBlock
	s.LockedBlockParts = s.ProposalBlockParts
	s.LockedWitness = s.ProposalWitness
	if witnessRulesAt(s, s.Height) && s.LockedBlock != nil && s.LockedBlockParts != nil {
		s.LockedWitness = s.preferredWitness(s.LockedBlock.BlockID(s.LockedBlockParts), s.LockedWitness)
	}
}

// readyToApplyCommit verifies commit's threshold signature against the commit's
// own BlockID and reports whether the caller may proceed.
//
// (true, nil) means proceed; under ignoreProposalBlock that means move to the
// commit's round, not apply it. (false, nil) means either that the commit is not
// for this height, in which case it is ignored unverified, or that it is
// authentic but its block has not arrived, in which case adoptCommit has parked
// it. A non-nil error is either a verification failure, which identifies the
// sender, or ErrVerificationBudgetExhausted, which is local and does not.
func (s *StateData) readyToApplyCommit(
	commit *types.Commit,
	peerID types.NodeID,
	ignoreProposalBlock bool,
	budget types.VerificationBudget,
) (readyToApply bool, err error) {
	// Lets first do some basic commit validation before more complicated commit verification
	if err := commit.ValidateBasic(); err != nil {
		return false, fmt.Errorf("error validating commit: %w", err)
	}

	// Keep a stable snapshot for the checks below; authenticated commit handling
	// may clear proposal metadata on the live StateData.
	rs := s.RoundState
	stateHeight := s.Height

	// A commit for the previous height?
	// These come in while we wait timeoutCommit
	if commit.Height+1 == stateHeight {
		s.logger.Trace("old commit ignored", "commit", commit)
		return false, nil
	}

	s.logger.Trace(
		"verifying commit from remote",
		"commit_height", commit.Height,
		"cs_height", s.Height,
	)

	// Height mismatch is ignored.
	// Not necessarily a bad peer, but not favorable behavior.
	if commit.Height != stateHeight {
		s.logger.Debug(
			"commit ignored and not added",
			"commit_height",
			commit.Height,
			"cs_height",
			stateHeight,
			"peer",
			peerID,
		)
		return false, nil
	}

	// The threshold signature covers the commit's own BlockID and nothing else, so
	// a proposal of ours the network never committed proves nothing about it:
	// checking against it rejects genuine commits (dashpay/tenderdash#1414).
	// Checking against commit.BlockID also makes ValidatorSet.verifyCommit's own
	// BlockID guard tautological, so no commit is refused before a pairing is
	// spent: VerificationRateLimit alone bounds the work a peer can ask for here.
	if err := s.verifyCommitSignatures(commit.BlockID, commit, budget); err != nil {
		return false, fmt.Errorf("error verifying commit: %w", err)
	}

	// Matching complete parts already determine the block; a conflicting BlockID
	// cannot be resolved by parking the commit and waiting for more parts.
	if s.ProposalBlock != nil && s.ProposalBlockParts.IsComplete() &&
		s.ProposalBlockParts.HasHeader(commit.BlockID.PartSetHeader) &&
		!s.ProposalBlockHasID(commit.BlockID) {
		return false, fmt.Errorf("cannot accept commit; retained block %s does not match the commit BlockID",
			mismatchedBlockIDField(s.ProposalBlock, commit.BlockID))
	}

	if ignoreProposalBlock {
		// For a future round, a properly signed commit is all we need to know to go
		// to that round.
		s.logger.Debug("commit verified for future round", "height", commit.Height, "round", commit.Round)
		s.adoptCommit(commit)
		return true, nil
	}

	// A Proposal attests which block the round is collecting, not that it has
	// arrived, so first check whether the block is held. The caller then checks
	// every BlockID field against that block before processing it.
	if s.holdsReadyProposalBlock(commit.BlockID) {
		return true, nil
	}

	if rs.Proposal == nil {
		s.logger.Debug("commit came in before proposal", "height", commit.Height, "round", commit.Round)
	} else {
		s.logger.Debug("commit is for a block other than the proposal we hold",
			"height", commit.Height,
			"round", commit.Round,
			"commit_block", commit.BlockID.Hash,
			"proposal_block", rs.Proposal.BlockID.Hash,
		)
	}
	// We don't need to go to the next round; the commit is applied once the block
	// it commits has been received.
	s.adoptCommit(commit)
	return false, nil
}

// adoptCommit keeps the authenticated commit and its block's collected parts
// until the block can be applied, including across round changes.
func (s *StateData) adoptCommit(commit *types.Commit) {
	s.retargetTo(commit.BlockID, retargetOnParkCommit)
	s.Commit = commit
	s.haltOnInvalidCommittedBlock()
}

func (s *StateData) verifyCommitSignatures(
	blockID types.BlockID,
	commit *types.Commit,
	budget types.VerificationBudget,
) error {
	if budget != nil {
		return s.Validators.VerifyCommitWithBudget(s.state.ChainID, blockID, s.Height, commit, budget)
	}
	return s.Validators.VerifyCommit(s.state.ChainID, blockID, s.Height, commit)
}

// retargetReason names the call site that repointed the round state, since they
// share the log lines in retargetTo and dropStaleProposal. retargetOnLockedBlock
// belongs to the one site that repoints without going through retargetTo: it
// installs the locked block and its parts directly, so only the proposal half
// applies. The two commit-driven reasons are opposite halves of one story: one
// parks a commit whose block has not arrived, the other applies a commit whose
// block has.
type retargetReason string

const (
	retargetOnParkCommit  retargetReason = "park_commit"
	retargetOnApplyCommit retargetReason = "apply_commit"
	retargetOnPolka       retargetReason = "polka"
	retargetOnPrecommit   retargetReason = "precommit"
	retargetOnLockedBlock retargetReason = "locked_block"
)

// retargetTo points the round state at blockID, the block this node is now
// collecting. Three pieces of state, three criteria, in one place so that no
// site can repoint the part set without also dropping a Proposal that describes
// something else -- the inconsistency behind dashpay/tenderdash#1414.
//
// blockID must be one the round has at least +2/3 evidence for: a commit, or a
// polka. Repointing at a block named by a single peer would let that peer
// discard the parts and the proposal this round had collected. Every caller
// satisfies this; nothing here checks it.
//
// Block gossip is marked as started only where the part set is replaced. A
// retarget that keeps the set is not starting to fetch anything, and marking
// there would restart the latency clock partway through a fetch already under
// way, reporting less time than the block actually took to arrive.
func (s *StateData) retargetTo(blockID types.BlockID, reason retargetReason) {
	s.dropStaleProposal(blockID, reason)
	// The part set header is a Merkle root over exactly this block's bytes, so
	// parts already collected under it are this block's; replacing the set would
	// discard them and force the whole block to be fetched again.
	if !s.ProposalBlockParts.HasHeader(blockID.PartSetHeader) {
		s.logger.Debug("collecting a different block; replacing the part set",
			"height", s.Height, "round", s.Round, "reason", reason,
			"part_set_header", blockID.PartSetHeader)
		// The assembled block goes with the set it was assembled from: a block
		// outliving its parts reads as held over a set with nothing in it.
		s.ProposalBlock = nil
		s.ProposalWitness = nil
		if witnessRulesAt(s, s.Height) {
			s.ProposalWitness = s.preferredWitness(blockID, nil)
		}
		s.metrics.MarkBlockGossipStarted()
		s.ProposalBlockParts = types.NewPartSetFromHeader(blockID.PartSetHeader)
	} else if !s.ProposalBlockHasID(blockID) {
		// The parts are kept, and the sidecar with them: the block assembled
		// from these parts has the same witness part set header.
		s.ProposalBlock = nil
		if witnessRulesAt(s, s.Height) && (s.ProposalWitness == nil || s.ProposalWitness.Verdict == cstypes.WitnessCollecting) {
			s.ProposalWitness = s.preferredWitness(blockID, s.ProposalWitness)
		}
	}
}

// dropStaleProposal clears a Proposal describing a block other than blockID,
// along with the receive time its timeliness is measured from. Staleness is a
// question about the whole BlockID: a part set header that happens to match says
// nothing about the hash or the state ID. A Proposal that outlives the block it
// names rejects the real block's last part over its core chain locked height.
func (s *StateData) dropStaleProposal(blockID types.BlockID, reason retargetReason) {
	if s.Proposal == nil || s.Proposal.BlockID.Equals(blockID) {
		return
	}
	s.logger.Debug("dropping proposal for a block the round no longer tracks",
		"height", s.Height, "round", s.Round, "reason", reason,
		"proposal_block", s.Proposal.BlockID.Hash, "block", blockID.Hash)
	s.Proposal = nil
	s.ProposalReceiveTime = time.Time{}
}

// holdsProposalBlock reports whether the round state already carries the block blockID
// names, as an assembled block under a part set built from the same header. A missing
// part set is excluded: IsIdentifiedBy would rebuild one from the block.
func (s *StateData) holdsProposalBlock(blockID types.BlockID) bool {
	return s.ProposalBlockParts != nil && s.ProposalBlockHasID(blockID)
}

// holdsReadyProposalBlock also requires any committed sidecar to be validated.
func (s *StateData) holdsReadyProposalBlock(blockID types.BlockID) bool {
	return s.holdsProposalBlock(blockID) && sidecarReady(&s.RoundState)
}

// replaceProposalBlockOnLockedBlock repoints the round state at blockID using the
// locked block, when that is the block blockID names. It is the one writer of the
// proposal block slots that does not go through retargetTo: the locked block and
// its parts are installed together and already satisfy the target, so there is
// nothing for retargetTo to do -- except the part it owns that has nothing to do
// with the block, which is dropping a Proposal describing something else.
func (s *StateData) replaceProposalBlockOnLockedBlock(blockID types.BlockID) {
	// The Locked* fields no longer matter.
	// Move them over to ProposalBlock if they are the committed block,
	// otherwise they'll be cleared in updateToState.
	if !s.LockedBlockHasID(blockID) {
		return
	}
	s.dropStaleProposal(blockID, retargetOnLockedBlock)
	witness := s.LockedWitness
	if witnessRulesAt(s, s.Height) && verifiedValidWitness(s.LockedBlock, witness) == nil {
		if w := verifiedValidWitness(s.LockedBlock, s.ProposalWitness); w != nil && s.ProposalBlockParts != nil && s.ProposalBlockHasID(blockID) {
			witness = w
			s.LockedWitness = w
		} else if w := s.preferredWitness(blockID, nil); w != nil {
			witness = w
			s.LockedWitness = w
		}
	}
	s.ProposalBlock = s.LockedBlock
	s.ProposalBlockParts = s.LockedBlockParts
	s.ProposalWitness = witness
	s.logger.Trace("commit is for a locked block; set ProposalBlock=LockedBlock", "block_hash", blockID.Hash)
}

// waitsAfterRoundSkip reports whether round, which a certificate let the node
// enter after +2/3 of the validators skipped the round before it, waits for
// transactions as round 0 does. It does once nothing at this height is locked
// or has a polka: the skipped rounds produced no proposal, and the next
// proposer waits for something to propose like the silent one did.
//
// A polka is read from the prevotes, not from ValidRound, which is set only
// once the polka's block is complete. Skip votes do not stop validators from
// voting, so a late proposal can win a polka in a round that is then skipped
// before this node has its parts. Entering the next round drops that
// download, and a proposer that waited again could hold transactions that
// exist only in the proposed block back for good.
//
// It does not wait either once another validator has prevoted in round.
// Whether a node waits depends on what it has seen, and validators can see
// different things: a polka's last prevote can reach one validator alone, and
// a node does not pass on the votes of a round to a peer that has moved past
// it. A validator that cannot wait goes on to propose and prevote by itself,
// while the rest wait under a proposer whose heartbeats arrive. Its prevote
// reaches them as the votes of their own round do, and brings them along.
//
// The node decides as it enters the round. A polka or a prevote recorded once
// it waits ends the wait then (see waitingForTxs).
func (s *StateData) waitsAfterRoundSkip(round int32) bool {
	polRound, _ := s.Votes.POLInfo()
	return s.mayWaitAfterRoundSkip(round) &&
		polRound == -1 &&
		s.Votes.Prevotes(round).BitArray().IsEmpty()
}

// mayWaitAfterRoundSkip is waitsAfterRoundSkip without the polka: whether
// round, entered on the certificate of the round before it, can be waiting for
// transactions. The node decides whether to wait as it enters the round, so
// the mempool's report ends any wait it began, whatever was recorded since.
//
// It does not once the mempool has reported transactions at this height. The
// mempool reports them once per height, so a node that heard the report
// before the certificate arrived would wait for one that never comes, with
// the transactions already in its mempool.
func (s *StateData) mayWaitAfterRoundSkip(round int32) bool {
	return round > 0 &&
		s.RoundSkip != nil &&
		s.RoundSkip.Round == round-1 &&
		s.LockedRound == -1 &&
		s.ValidRound == -1 &&
		!s.TxsReported
}

func (s *StateData) proposeTimeout(round int32) time.Duration {
	tp := s.state.ConsensusParams.Timeout.TimeoutParamsOrDefaults()
	p := tp.Propose
	if s.config.UnsafeProposeTimeoutOverride != 0 {
		p = s.config.UnsafeProposeTimeoutOverride
	}
	pd := tp.ProposeDelta
	if s.config.UnsafeProposeTimeoutDeltaOverride != 0 {
		pd = s.config.UnsafeProposeTimeoutDeltaOverride
	}
	return time.Duration(
		p.Nanoseconds()+pd.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

func (s *StateData) voteTimeout(round int32) time.Duration {
	tp := s.state.ConsensusParams.Timeout.TimeoutParamsOrDefaults()
	v := tp.Vote
	if s.config.UnsafeVoteTimeoutOverride != 0 {
		v = s.config.UnsafeVoteTimeoutOverride
	}
	vd := tp.VoteDelta
	if s.config.UnsafeVoteTimeoutDeltaOverride != 0 {
		vd = s.config.UnsafeVoteTimeoutDeltaOverride
	}
	return time.Duration(
		v.Nanoseconds()+vd.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

func (s *StateData) isValidForPrevote() error {
	// Check that a proposed block was not received within this round (and thus executing this from a timeout).
	if s.ProposalBlock == nil {
		return errPrevoteProposalBlockNil
	}
	if s.Proposal == nil {
		return errPrevoteProposalNil
	}
	if _, err := blockWitnesses(&s.RoundState); err != nil {
		return err
	}
	if !s.Proposal.Timestamp.Equal(s.ProposalBlock.Header.Time) {
		return errPrevoteTimestampNotEqual
	}

	// if this block was not validated yet, we check if it's timely; only the
	// complete BlockID tells the valid block apart from one sharing its hash
	if !s.proposalHasPOL() &&
		(s.ValidBlock == nil || !s.ValidBlockHasID(s.ProposalBlock.BlockID(s.ProposalBlockParts))) {
		if err := s.proposalIsTimely(); err != nil {
			return err
		}
	}

	// Validate proposal core chain lock
	if err := sm.ValidateBlockChainLock(s.state, s.ProposalBlock); err != nil {
		return errPrevoteInvalidChainLock
	}
	// Reproposals retain the original header; their POL is checked before voting.
	if s.Proposal.POLRound == -1 {
		proposer, err := s.ProposerSelector.GetProposer(s.Height, s.Round)
		if err != nil {
			return fmt.Errorf("get proposal proposer: %w", err)
		}
		if !bytes.Equal(s.ProposalBlock.ProposerProTxHash, proposer.ProTxHash) {
			return fmt.Errorf("proposal-block proposer %X does not match round proposer %X",
				s.ProposalBlock.ProposerProTxHash, proposer.ProTxHash)
		}
	}
	return nil
}
