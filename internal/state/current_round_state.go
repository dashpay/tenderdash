package state

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/rs/zerolog"

	abci "github.com/dashpay/tenderdash/abci/types"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmtypes "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const (
	InitChainSource       = "ResponseInitChain"
	PrepareProposalSource = "ResponsePrepareProposal"
	ProcessProposalSource = "ResponseProcessProposal"
)

// errSeedRequiredWithNewQuorum is returned for an application response that asks
// for the seed of a block which hands the chain to another quorum.
var errSeedRequiredWithNewQuorum = errors.New("seed_required is set for a block that changes the quorum")

// CurrentRoundState ...
type CurrentRoundState struct {
	// Base state for the changes
	Base State

	// Round at which we are right now
	Round int32

	ProTxHash types.ProTxHash

	// AppHash of current block
	AppHash tmbytes.HexBytes `json:"app_hash"`

	// TxResults for current block
	TxResults []*abci.ExecTxResult `json:"tx_results"`
	// ResultsHash of current block
	ResultsHash []byte `json:"results_hash"`

	CoreChainLock *types.CoreChainLock

	// Items changed in next block

	NextConsensusParams              types.ConsensusParams
	LastHeightConsensusParamsChanged int64

	NextValidators              *types.ValidatorSet
	LastHeightValidatorsChanged int64

	// SeedRequired is whether the application needs the seed of this block to
	// execute the next one. Always false below CONSENSUS_VERSION_4.
	SeedRequired bool

	Params RoundParams

	// WitnessesOmitted is set when ProcessProposal processed the block with
	// witnesses_omitted: such a result never stands in for one with witnesses.
	WitnessesOmitted bool
}

// NewCurrentRoundState returns a new instance of CurrentRoundState
func NewCurrentRoundState(proTxHash types.ProTxHash, rp RoundParams, baseState State) (CurrentRoundState, error) {
	candidate := CurrentRoundState{
		Base:      baseState,
		ProTxHash: proTxHash,
		AppHash:   rp.AppHash.Copy(),
		Params:    rp,
		Round:     rp.Round,
	}
	if err := candidate.populate(); err != nil {
		return CurrentRoundState{}, err
	}

	return candidate, nil
}

func (candidate *CurrentRoundState) MatchesBlock(blockHeader types.Header, round int32) bool {
	return candidate.GetHeight() == blockHeader.Height &&
		candidate.Round == round &&
		candidate.AppHash.Equal(blockHeader.AppHash) &&
		bytes.Equal(candidate.ResultsHash, blockHeader.ResultsHash)
}

// CanReuseProcessProposal reports whether the cached result applies to this
// block and round. Blocks with the same header can have different sidecars.
// Check the complete block ID last so consensus can defer hashing the block.
func (candidate *CurrentRoundState) CanReuseProcessProposal(
	header types.Header,
	round int32,
	processedID types.BlockID,
	hasID func(types.BlockID) bool,
) bool {
	return candidate.Params.Source == ProcessProposalSource && !candidate.WitnessesOmitted &&
		candidate.MatchesBlock(header, round) && hasID(processedID)
}

// UpdateBlock changes block fields to reflect the ones returned in PrepareProposal
func (candidate *CurrentRoundState) UpdateBlock(target *types.Block) error {
	if candidate.Params.Source != PrepareProposalSource {
		return fmt.Errorf("block can be updated only based on '%s' response, got '%s'", ProcessProposalSource, candidate.Params.Source)
	}
	nextConsensusHash, err := candidate.NextConsensusParams.Hash()
	if err != nil {
		return fmt.Errorf("next consensus params hash: %w", err)
	}
	target.AppHash = candidate.AppHash
	target.ResultsHash = candidate.ResultsHash
	target.NextValidatorsHash = candidate.NextValidators.Hash()
	target.NextConsensusHash = nextConsensusHash
	target.CoreChainLock = candidate.CoreChainLock
	if candidate.CoreChainLock != nil {
		target.CoreChainLockedHeight = candidate.CoreChainLock.CoreBlockHeight
	} else {
		target.CoreChainLockedHeight = candidate.Base.LastCoreChainLockedBlockHeight
	}
	return nil
}

// UpdateState updates state when the block is committed. State will contain data needed by next block.
func (candidate *CurrentRoundState) UpdateState(target *State) error {
	target.LastBlockRound = candidate.Round
	target.LastAppHash = candidate.AppHash
	target.LastResultsHash = candidate.ResultsHash
	target.LastBlockSeedRequired = candidate.SeedRequired
	target.ConsensusParams = candidate.NextConsensusParams
	target.LastHeightConsensusParamsChanged = candidate.LastHeightConsensusParamsChanged
	target.Validators = candidate.NextValidators
	target.LastHeightValidatorsChanged = candidate.LastHeightValidatorsChanged
	if candidate.CoreChainLock != nil {
		target.LastCoreChainLockedBlockHeight = candidate.CoreChainLock.CoreBlockHeight
	}
	return nil
}

// GetHeight returns height of current block
func (candidate *CurrentRoundState) GetHeight() int64 {
	if candidate.Base.LastBlockHeight == 0 {
		return candidate.Base.InitialHeight
	}

	return candidate.Base.LastBlockHeight + 1
}

func (candidate *CurrentRoundState) populate() error {
	populates := []func() error{
		candidate.populateTxResults,
		// Consensus params need to be populated before validators
		candidate.populateConsensusParams,
		candidate.populateValsetUpdates,
		candidate.populateChainlock,
		candidate.populateSeedRequired,
	}
	for _, populate := range populates {
		err := populate()
		if err != nil {
			return err
		}
	}
	return nil
}

func (candidate *CurrentRoundState) populateTxResults() error {
	hash, err := abci.TxResultsHash(candidate.Params.TxResults)
	if err != nil {
		return fmt.Errorf("marshaling TxResults: %w", err)
	}
	candidate.ResultsHash = hash
	candidate.TxResults = candidate.Params.TxResults
	return nil
}

func (candidate *CurrentRoundState) populateChainlock() error {
	chainLock := candidate.Params.CoreChainLock

	lastChainLockHeight := candidate.Base.LastCoreChainLockedBlockHeight
	if chainLock == nil || (chainLock.CoreBlockHeight <= lastChainLockHeight) {
		candidate.CoreChainLock = nil
		return nil
	}
	candidate.CoreChainLock = chainLock
	return nil
}

// populateSeedRequired takes over the application's request for the block's seed.
// CONTRACT: NextValidators was already populated
func (candidate *CurrentRoundState) populateSeedRequired() error {
	candidate.SeedRequired = candidate.Params.SeedRequired && candidate.Base.ConsensusParams.Version.BlockSeedEnabled()
	if !candidate.SeedRequired {
		return nil
	}
	// The members that release the seed are then the ones the next block needs
	// anyway, so waiting for the seed asks for nobody else to be online.
	if !bytes.Equal(candidate.Base.Validators.QuorumHash, candidate.NextValidators.QuorumHash) {
		return errSeedRequiredWithNewQuorum
	}
	return nil
}

// populateConsensusParams updates ConsensusParams, Version and LastHeightConsensusParamsChanged
func (candidate *CurrentRoundState) populateConsensusParams() error {
	updates := candidate.Params.ConsensusParamUpdates
	if updates == nil || updates.Equal(&tmtypes.ConsensusParams{}) {
		if err := candidate.Base.ConsensusParams.ValidateVotingPowerThreshold(); err != nil {
			return fmt.Errorf("error validating consensus params: %w", err)
		}
		if candidate.Params.Source == InitChainSource {
			if updates != nil && candidate.Base.ConsensusParams.Version.FullCommitmentEnabled() {
				return fmt.Errorf(
					"error updating consensus params: validator.threshold must be set in InitChain consensus_params at consensus version %d",
					candidate.Base.ConsensusParams.Version.ConsensusVersion,
				)
			}
			if err := candidate.Base.ConsensusParams.ValidateInitialWitnessLimits(); err != nil {
				return fmt.Errorf("error updating consensus params: %w", err)
			}
		}
		candidate.NextConsensusParams = candidate.Base.ConsensusParams
		candidate.LastHeightConsensusParamsChanged = candidate.Base.LastHeightConsensusParamsChanged
		return nil
	}

	current := candidate.NextConsensusParams
	if current.IsZero() {
		current = candidate.Base.ConsensusParams
	}

	// NOTE: must not mutate state.ConsensusParams
	nextParams := current.UpdateConsensusParams(updates)
	var err error
	if nextParams.Version.ValidateSupported() == nil {
		err = current.ValidateActivation(updates)
	}
	if err == nil {
		err = nextParams.ValidateConsensusParams()
	}
	if err == nil {
		err = current.ValidateUpdate(nextParams)
	}
	if err == nil && candidate.Params.Source == InitChainSource {
		if nextParams.Version.FullCommitmentEnabled() && !hasExplicitVotingPowerThreshold(updates) {
			err = fmt.Errorf("validator.threshold must be set in InitChain consensus_params at consensus version %d",
				nextParams.Version.ConsensusVersion)
		} else {
			err = nextParams.ValidateInitialWitnessLimits()
		}
	}
	if err != nil {
		return fmt.Errorf("error updating consensus params: %w", err)
	}
	candidate.NextConsensusParams = nextParams

	// A block's update applies from the next height. The InitChain update applies to
	// the first block itself, like the genesis parameters it amends, so the record of
	// the initial height must hold them.
	if candidate.Params.Source == InitChainSource {
		candidate.LastHeightConsensusParamsChanged = candidate.GetHeight()
	} else {
		candidate.LastHeightConsensusParamsChanged = candidate.GetHeight() + 1
	}

	return nil
}

func hasExplicitVotingPowerThreshold(updates *tmtypes.ConsensusParams) bool {
	if updates == nil || updates.Validator == nil {
		return false
	}
	n, ok := updates.Validator.XVotingPowerThreshold.(*tmtypes.ValidatorParams_VotingPowerThreshold)
	return ok && n != nil
}

// populateValsetUpdates calculates and populates Validators and LastHeightValidatorsChanged
// CONTRACT: candidate.ConsensusParams were already populated
func (candidate *CurrentRoundState) populateValsetUpdates() error {
	update := candidate.Params.ValidatorSetUpdate
	updateSource := candidate.Params.Source

	base := candidate.Base

	newValSet, err := valsetUpdate(update, base.Validators, candidate.NextConsensusParams.Validator)
	if err != nil {
		return fmt.Errorf("validator set updates: %w", err)
	}

	candidate.NextValidators = newValSet

	if updateSource != InitChainSource && validatorSetChanged(update, base.Validators, newValSet) {
		candidate.LastHeightValidatorsChanged = candidate.GetHeight() + 1
	} else {
		candidate.LastHeightValidatorsChanged = base.LastHeightValidatorsChanged
	}

	return nil
}

func validatorSetChanged(update *abci.ValidatorSetUpdate, prev, next *types.ValidatorSet) bool {
	if prev.VotingPowerThreshold != next.VotingPowerThreshold {
		return true
	}
	if update == nil {
		return false
	}
	return len(update.ValidatorUpdates) > 0 ||
		!bytes.Equal(prev.QuorumHash, next.QuorumHash) ||
		!next.ThresholdPublicKey.Equals(prev.ThresholdPublicKey)
}

// RoundParams contains parameters received from ABCI which are necessary for reaching a consensus
type RoundParams struct {
	AppHash               tmbytes.HexBytes
	TxResults             []*abci.ExecTxResult
	ConsensusParamUpdates *tmtypes.ConsensusParams
	ValidatorSetUpdate    *abci.ValidatorSetUpdate
	CoreChainLock         *types.CoreChainLock
	SeedRequired          bool
	Source                string
	Round                 int32
}

// ToProcessProposal reconstructs ResponseProcessProposal structure from a current state of RoundParams
func (rp RoundParams) ToProcessProposal() *abci.ResponseProcessProposal {
	return &abci.ResponseProcessProposal{
		Status:                abci.ResponseProcessProposal_ACCEPT,
		AppHash:               rp.AppHash,
		TxResults:             rp.TxResults,
		ConsensusParamUpdates: rp.ConsensusParamUpdates,
		ValidatorSetUpdate:    rp.ValidatorSetUpdate,
		SeedRequired:          rp.SeedRequired,
	}
}

func (rp *RoundParams) MarshalZerologObject(e *zerolog.Event) {
	if rp == nil {
		e.Bool("nil", true)
		return
	}

	e.Str("app_hash", rp.AppHash.ShortString())

	e.Int("tx_results_len", len(rp.TxResults))
	for i, txResult := range rp.TxResults {
		e.Interface(fmt.Sprintf("tx_result[%d]", i), txResult)
		if i >= 20 {
			e.Str("tx_result[...]", "...")
			break
		}
	}

	e.Interface("consensus_param_updates", rp.ConsensusParamUpdates)
	e.Interface("validator_set_update", rp.ValidatorSetUpdate)
	e.Interface("core_chain_lock", rp.CoreChainLock)
	e.Bool("seed_required", rp.SeedRequired)
	e.Str("source", rp.Source)
	e.Int32("round", rp.Round)
}

// RoundParamsFromPrepareProposal creates RoundParams from ResponsePrepareProposal
func RoundParamsFromPrepareProposal(resp *abci.ResponsePrepareProposal, round int32) (RoundParams, error) {
	rp := RoundParams{
		AppHash:               resp.AppHash,
		TxResults:             resp.TxResults,
		ConsensusParamUpdates: resp.ConsensusParamUpdates,
		ValidatorSetUpdate:    resp.ValidatorSetUpdate,
		SeedRequired:          resp.SeedRequired,
		Source:                PrepareProposalSource,
		Round:                 round,
	}
	ccl, err := types.CoreChainLockFromProto(resp.CoreChainLockUpdate)
	if err != nil {
		return RoundParams{}, fmt.Errorf("core-chain-lock proto couldn't convert into domain entity: %w", err)
	}
	rp.CoreChainLock = ccl
	return rp, nil
}

// RoundParamsFromProcessProposal creates RoundParams from ResponseProcessProposal
func RoundParamsFromProcessProposal(resp *abci.ResponseProcessProposal, coreChainLock *types.CoreChainLock, round int32) RoundParams {
	rp := RoundParams{
		AppHash:               resp.AppHash,
		TxResults:             resp.TxResults,
		ConsensusParamUpdates: resp.ConsensusParamUpdates,
		ValidatorSetUpdate:    resp.ValidatorSetUpdate,
		SeedRequired:          resp.SeedRequired,
		Source:                ProcessProposalSource,
		Round:                 round,
	}
	rp.CoreChainLock = coreChainLock
	return rp
}

// RoundParamsFromInitChain creates RoundParams from ResponseInitChain
func RoundParamsFromInitChain(resp *abci.ResponseInitChain) (RoundParams, error) {
	rp := RoundParams{
		AppHash:               resp.AppHash,
		ConsensusParamUpdates: resp.ConsensusParams,
		ValidatorSetUpdate:    &resp.ValidatorSetUpdate,
		Source:                InitChainSource,
		Round:                 0,
	}
	ccl, err := types.CoreChainLockFromProto(resp.NextCoreChainLockUpdate)
	if err != nil {
		return RoundParams{}, err
	}
	rp.CoreChainLock = ccl
	return rp, nil
}

// valsetUpdate processes validator set updates received from ABCI app.
func valsetUpdate(
	vu *abci.ValidatorSetUpdate,
	currentVals *types.ValidatorSet,
	params types.ValidatorParams,
) (*types.ValidatorSet, error) {
	err := validateValidatorSetUpdate(vu, params)
	if err != nil {
		return nil, fmt.Errorf("validating validator updates: %w", err)
	}

	validatorUpdates, thresholdPubKey, quorumHash, err := types.PB2TM.ValidatorUpdatesFromValidatorSet(vu)
	if err != nil {
		return nil, fmt.Errorf("converting validator updates to native types: %w", err)
	}
	// Copy the valset so we can apply changes from FinalizeBlock
	// and update s.LastValidators and s.Validators.
	nValSet := currentVals.Copy()
	// Update the validator set with the latest abciResponses.
	if len(validatorUpdates) > 0 {
		if bytes.Equal(nValSet.QuorumHash, quorumHash) {
			err = nValSet.UpdateWithChangeSet(validatorUpdates, thresholdPubKey, quorumHash)
			if err != nil {
				return nil, err
			}
			if params.VotingPowerThreshold != nil {
				nValSet.VotingPowerThreshold = *params.VotingPowerThreshold
			}
			return nValSet, validateSameQuorumUpdate(nValSet, currentVals.HasPublicKeys, validatorUpdates)
		}
		nValSet = types.NewValidatorSetCheckPublicKeys(validatorUpdates, thresholdPubKey,
			currentVals.QuorumType, quorumHash, &params)
	} else {
		// validators not changed, but we might have a new quorum hash or threshold public key
		if !quorumHash.IsZero() {
			nValSet.QuorumHash = quorumHash
		}

		if thresholdPubKey != nil {
			nValSet.ThresholdPublicKey = thresholdPubKey
		}

		if params.VotingPowerThreshold != nil {
			nValSet.VotingPowerThreshold = *params.VotingPowerThreshold
		}
	}

	return nValSet, nValSet.ValidateBasic()
}

func validateSameQuorumUpdate(vals *types.ValidatorSet, hadPublicKeys bool, updates []*types.Validator) error {
	if hadPublicKeys && !vals.HasPublicKeys {
		return errors.New("same-quorum update leaves a ready validator set without complete public key shares")
	}
	if hadPublicKeys || !vals.HasPublicKeys {
		return vals.ValidateBasic()
	}
	newShares := 0
	for _, update := range updates {
		if update.VotingPower > 0 && update.PubKey != nil {
			newShares++
		}
	}
	if newShares == vals.Size() {
		return vals.ValidateBasic()
	}

	// Unchanged shares may come from a legacy snapshot with unverified keys.
	vals.HasPublicKeys = false
	if err := vals.ValidateBasic(); err != nil {
		return err
	}
	vals.HasPublicKeys = vals.ValidatePublicKeys() == nil
	return nil
}
