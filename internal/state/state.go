package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"

	"github.com/dashpay/tenderdash/dash"
	selectproposer "github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmstate "github.com/dashpay/tenderdash/proto/tendermint/state"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	tmversion "github.com/dashpay/tenderdash/proto/tendermint/version"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

//-----------------------------------------------------------------------------

type Version struct {
	Consensus ConsensusVersion ` json:"consensus"`
	Software  string           ` json:"software"`
}

// ConsensusVersion is the block protocol version of the state. The last
// committed block's application version is stored in State.LastBlockAppVersion.
type ConsensusVersion struct {
	Block uint64 `json:"block,string"`
}

// InitStateVersion sets the Consensus.Block and Software versions.
var InitStateVersion = Version{
	Consensus: ConsensusVersion{Block: version.BlockProtocol},
	Software:  version.TMCoreSemVer,
}

func (v *Version) ToProto() tmstate.Version {
	return tmstate.Version{
		Consensus: tmversion.Consensus{Block: v.Consensus.Block},
		Software:  v.Software,
	}
}

// VersionFromProto decodes the block protocol and software versions.
// stateFromProto reads v.Consensus.App into State.LastBlockAppVersion when a
// block has been committed.
func VersionFromProto(v tmstate.Version) Version {
	return Version{
		Consensus: ConsensusVersion{Block: v.Consensus.Block},
		Software:  v.Software,
	}
}

//-----------------------------------------------------------------------------

// State is a short description of the latest committed block of the Tendermint consensus.
// It keeps all information necessary to validate new blocks,
// including the last validator set and the consensus params.
// All fields are exposed so the struct can be easily serialized,
// but none of them should be mutated directly.
// Instead, use state.Copy() or updateState(...).
// NOTE: not goroutine-safe.
type State struct {
	// FIXME: This can be removed as TMVersion is a constant, and version.Consensus should
	// eventually be replaced by VersionParams in ConsensusParams
	Version Version

	// immutable
	ChainID       string
	InitialHeight int64 // should be 1, not 0, when starting from height 1

	// LastBlockHeight=0 at genesis (ie. block(H=0) does not exist)
	LastBlockHeight int64
	LastBlockRound  int32
	LastBlockID     types.BlockID
	LastBlockTime   time.Time
	// LastBlockAppVersion is Header.Version.App of the last committed block,
	// or 0 when no block has been committed yet.
	LastBlockAppVersion uint64

	// Last Chain Lock is the last known chain locked height in consensus
	// It does not go to 0 if a block had no chain lock and should stay the same as the previous block
	LastCoreChainLockedBlockHeight uint32

	// LastValidators is used to validate block.LastPrecommits.
	// Validators are persisted to the database separately every time they change,
	// so we can query for historical validator sets.
	// Note that if s.LastBlockHeight causes a valset change,
	// we set s.LastHeightValidatorsChanged = s.LastBlockHeight + 1 + 1
	// Extra +1 due to nextValSet delay.
	Validators                  *types.ValidatorSet
	LastValidators              *types.ValidatorSet
	LastHeightValidatorsChanged int64

	// Consensus parameters used for validating blocks.
	// Changes returned by FinalizeBlock and updated after Commit.
	ConsensusParams                  types.ConsensusParams
	LastHeightConsensusParamsChanged int64

	// Merkle root of the results from executing prev block
	LastResultsHash tmbytes.HexBytes

	// the latest LastAppHash we've received from calling abci.Commit()
	LastAppHash tmbytes.HexBytes

	// LastBlockSeedRequired is whether the application asked for the seed of
	// the last block (seed_required), which the next block must then carry.
	// Always false for a block below CONSENSUS_VERSION_4.
	LastBlockSeedRequired bool
}

//  NewRound changes the State to apply settings new round and height to it.
// func (state *State) NewRound(ctx context.Context, height int64, round int32, lastBockHeader types.Header) error {
// 	if state.LastBlockHeight+1 != height {
// 		return fmt.Errorf("New height %d is in future, last block height was %d", height, state.LastBlockHeight)
// 	}

// 	if height == state.NextBlockSettings.Height {
// 		state.NextBlockSettings.Apply(height, state)
// 	}
// }

// Copy makes a copy of the State for mutating.
func (state State) Copy() State {
	return State{
		Version:       state.Version,
		ChainID:       state.ChainID,
		InitialHeight: state.InitialHeight,

		LastBlockHeight:     state.LastBlockHeight,
		LastBlockRound:      state.LastBlockRound,
		LastBlockID:         state.LastBlockID,
		LastBlockTime:       state.LastBlockTime,
		LastBlockAppVersion: state.LastBlockAppVersion,

		LastCoreChainLockedBlockHeight: state.LastCoreChainLockedBlockHeight,

		Validators:                  state.Validators.Copy(),
		LastValidators:              state.LastValidators.Copy(),
		LastHeightValidatorsChanged: state.LastHeightValidatorsChanged,

		ConsensusParams:                  state.ConsensusParams,
		LastHeightConsensusParamsChanged: state.LastHeightConsensusParamsChanged,

		LastAppHash: state.LastAppHash,

		LastResultsHash: state.LastResultsHash,

		LastBlockSeedRequired: state.LastBlockSeedRequired,
	}
}

// Equals returns true if the States are identical.
func (state State) Equals(state2 State) (bool, error) {
	sbz, err := state.Bytes()
	if err != nil {
		return false, err
	}
	s2bz, err := state2.Bytes()
	if err != nil {
		return false, err
	}
	return bytes.Equal(sbz, s2bz), nil
}

// Bytes serializes the State using protobuf, propagating marshaling
// errors
func (state State) Bytes() ([]byte, error) {
	sm, err := state.ToProto()
	if err != nil {
		return nil, err
	}
	bz, err := proto.Marshal(sm)
	if err != nil {
		return nil, err
	}
	return bz, nil
}

// IsEmpty returns true if the State is equal to the empty State.
func (state State) IsEmpty() bool {
	return state.Validators == nil // XXX can't compare to Empty
}

// ToProto takes the local state type and returns the equivalent proto type
func (state *State) ToProto() (*tmstate.State, error) {
	if state == nil {
		return nil, errors.New("state is nil")
	}

	sm := new(tmstate.State)

	sm.Version = state.Version.ToProto()
	sm.Version.Consensus.App = state.lastCommittedAppVersion()
	sm.ChainID = state.ChainID
	sm.InitialHeight = state.InitialHeight
	sm.LastBlockHeight = state.LastBlockHeight
	sm.LastBlockRound = state.LastBlockRound

	sm.LastCoreChainLockedBlockHeight = state.LastCoreChainLockedBlockHeight

	sm.LastBlockID = state.LastBlockID.ToProto()
	sm.LastBlockTime = state.LastBlockTime
	vals, err := state.Validators.ToProto()
	if err != nil {
		return nil, err
	}
	sm.Validators = vals

	if state.LastBlockHeight >= 1 { // At Block 1 LastValidators is nil
		lVals, err := state.LastValidators.ToProto()
		if err != nil {
			return nil, err
		}
		sm.LastValidators = lVals
	}

	sm.LastHeightValidatorsChanged = state.LastHeightValidatorsChanged
	sm.ConsensusParams = state.ConsensusParams.ToProto()
	sm.LastHeightConsensusParamsChanged = state.LastHeightConsensusParamsChanged
	sm.LastResultsHash = state.LastResultsHash
	sm.AppHash = state.LastAppHash
	sm.LastBlockSeedRequired = state.LastBlockSeedRequired

	return sm, nil
}

// FromProto takes a state proto message & returns the local state type
func FromProto(pb *tmstate.State) (*State, error) { //nolint:golint
	return stateFromProto(pb, types.ValidatorSetFromProto)
}

func stateFromProto(pb *tmstate.State, decodeValidatorSet func(*tmproto.ValidatorSet) (*types.ValidatorSet, error)) (*State, error) {
	if pb == nil {
		return nil, errors.New("nil State")
	}

	state := new(State)

	state.Version = VersionFromProto(pb.Version)
	state.ChainID = pb.ChainID
	state.InitialHeight = pb.InitialHeight

	bi, err := types.BlockIDFromProto(&pb.LastBlockID)
	if err != nil {
		return nil, err
	}
	state.LastBlockID = *bi
	state.LastBlockHeight = pb.LastBlockHeight
	state.LastBlockRound = pb.LastBlockRound
	state.LastBlockTime = pb.LastBlockTime
	if state.LastBlockHeight > 0 && !state.IsInitialHeight() {
		state.LastBlockAppVersion = pb.Version.Consensus.App
	}

	state.LastCoreChainLockedBlockHeight = pb.LastCoreChainLockedBlockHeight

	state.Validators, err = decodeValidatorSet(pb.Validators)
	if err != nil && (!state.IsInitialHeight() || !errors.Is(err, types.ErrValidatorSetNilOrEmpty)) {
		return nil, err
	}

	state.LastValidators = types.NewEmptyValidatorSet()
	if !state.IsInitialHeight() { // At Block initial-height LastValidators is nil
		state.LastValidators, err = decodeValidatorSet(pb.LastValidators)
		if err != nil {
			return nil, err
		}
	}

	state.LastHeightValidatorsChanged = pb.LastHeightValidatorsChanged
	state.ConsensusParams = types.ConsensusParamsFromProto(pb.ConsensusParams)
	if err := state.ConsensusParams.Version.ValidateSupported(); err != nil {
		return nil, err
	}
	if err := state.ConsensusParams.ValidateVotingPowerThreshold(); err != nil {
		return nil, err
	}
	state.LastHeightConsensusParamsChanged = pb.LastHeightConsensusParamsChanged
	state.LastResultsHash = pb.LastResultsHash
	state.LastAppHash = pb.AppHash
	state.LastBlockSeedRequired = pb.LastBlockSeedRequired

	return state, nil
}

//------------------------------------------------------------------------
// Create a block from the latest state

// MakeBlock builds a block from the current state with the given txs, commit,
// and evidence. Note it also takes a proposerProTxHash because the state does not
// track rounds, and hence does not know the correct proposer. TODO: fix this!
func (state State) MakeBlock(
	height int64,
	txs []types.Tx,
	lastCommit *types.Commit,
	evidence []types.Evidence,
	proposerProTxHash types.ProTxHash,
	proposedAppVersion uint64,
) *types.Block {
	// Build base block with block data.
	block := types.MakeBlock(height, txs, lastCommit, evidence)

	// Fill rest of header with state data.
	blockTime := state.makeBlockTime(height)
	validatorsHash := state.Validators.Hash()
	consensusParamsHash := state.ConsensusParams.HashConsensusParams()
	block.Header.Populate(
		version.Consensus{Block: state.Version.Consensus.Block},
		state.ChainID,
		blockTime,
		state.LastBlockID,
		validatorsHash,
		validatorsHash,
		consensusParamsHash,
		consensusParamsHash,
		state.LastAppHash,
		state.LastResultsHash,
		proposerProTxHash,
		proposedAppVersion,
	)

	return block
}

func (state State) ValidatorsAtHeight(height int64) *types.ValidatorSet {
	switch {
	case state.LastBlockHeight == height:
		return state.LastValidators
	default:
		return state.Validators
	}
}

// GetProposerFromState is a helper function that returns the proposer for the given height and round,
// based on current state. Only use in tests.
func (state *State) GetProposerFromState(height int64, round int32) *types.Validator {
	if !testing.Testing() {
		panic("GetProposerFromState should only be used in tests")
	}

	vs, err := selectproposer.NewProposerSelector(
		state.ConsensusParams,
		state.Validators.Copy(),
		state.LastBlockHeight,
		state.LastBlockRound,
		nil,
		nil,
	)
	if err != nil {
		panic(fmt.Errorf("failed to create validator scoring strategy: %w", err))
	}
	proposer := vs.MustGetProposer(height, round)
	return proposer
}

// NewStateChangeset returns a structure that will hold new changes to the state, that can be applied once the block is finalized
func (state State) NewStateChangeset(ctx context.Context, rp RoundParams) (CurrentRoundState, error) {
	proTxHash, _ := dash.ProTxHashFromContext(ctx)
	return NewCurrentRoundState(proTxHash, rp, state)
}

func (state State) IsInitialHeight() bool {
	return state.LastBlockHeight < state.InitialHeight
}

func (state State) lastCommittedAppVersion() uint64 {
	if state.LastBlockHeight <= 0 || state.IsInitialHeight() {
		return 0
	}
	return state.LastBlockAppVersion
}

//------------------------------------------------------------------------
// Genesis

// MakeGenesisStateFromFile reads and unmarshals state from the given
// file.
//
// Used during replay and in tests.
func MakeGenesisStateFromFile(genDocFile string) (State, error) {
	genDoc, err := MakeGenesisDocFromFile(genDocFile)
	if err != nil {
		return State{}, err
	}
	return MakeGenesisState(genDoc)
}

// MakeGenesisDocFromFile reads and unmarshals genesis doc from the given file.
func MakeGenesisDocFromFile(genDocFile string) (*types.GenesisDoc, error) {
	genDocJSON, err := os.ReadFile(genDocFile)
	if err != nil {
		return nil, fmt.Errorf("couldn't read GenesisDoc file: %w", err)
	}
	genDoc, err := types.GenesisDocFromJSON(genDocJSON)
	if err != nil {
		return nil, fmt.Errorf("error reading GenesisDoc: %w", err)
	}
	return genDoc, nil
}

// MakeGenesisState creates state from types.GenesisDoc.
func MakeGenesisState(genDoc *types.GenesisDoc) (State, error) {
	err := genDoc.ValidateAndComplete()
	if err != nil {
		return State{}, fmt.Errorf("error in genesis doc: %w", err)
	}

	var validatorSet *types.ValidatorSet
	var valParams *types.ValidatorParams
	if genDoc.ConsensusParams != nil {
		valParams = &genDoc.ConsensusParams.Validator
	}

	if len(genDoc.Validators) == 0 {
		validatorSet = types.NewValidatorSet(nil, nil, genDoc.QuorumType, nil, false, valParams)
	} else {
		validators := make([]*types.Validator, len(genDoc.Validators))
		for i, val := range genDoc.Validators {
			validators[i] = types.NewValidatorDefaultVotingPower(val.PubKey, val.ProTxHash)
		}
		validatorSet = types.NewValidatorSetCheckPublicKeys(
			validators, genDoc.ThresholdPublicKey, genDoc.QuorumType, genDoc.QuorumHash, valParams,
		)
	}

	return State{
		Version:       InitStateVersion,
		ChainID:       genDoc.ChainID,
		InitialHeight: genDoc.InitialHeight,

		LastBlockHeight: 0,
		LastBlockID:     types.BlockID{},
		LastBlockTime:   genDoc.GenesisTime,

		LastCoreChainLockedBlockHeight: genDoc.InitialCoreChainLockedHeight,

		Validators: validatorSet,
		// The quorum type must be 0 on an empty validator set
		LastValidators:              types.NewEmptyValidatorSet(),
		LastHeightValidatorsChanged: genDoc.InitialHeight,

		ConsensusParams:                  *genDoc.ConsensusParams,
		LastHeightConsensusParamsChanged: genDoc.InitialHeight,

		LastAppHash: genDoc.AppHash,
	}, nil
}

// makeBlockTime determines time for a new block
func (state State) makeBlockTime(height int64) time.Time {
	if height == state.InitialHeight {
		return state.LastBlockTime // genesis time
	}
	return tmtime.Now()
}
