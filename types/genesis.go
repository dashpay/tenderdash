package types

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/dashpay/dashd-go/btcjson"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/internal/jsontypes"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmos "github.com/dashpay/tenderdash/libs/os"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

const (
	// MaxChainIDLen is a maximum length of the chain ID.
	MaxChainIDLen = 50
)

//------------------------------------------------------------
// core types for a genesis definition
// NOTE: any changes to the genesis definition should
// be reflected in the documentation:
// docs/tenderdash-core/using-tenderdash.md

// GenesisValidator is an initial validator.
type GenesisValidator struct {
	PubKey    crypto.PubKey
	Power     int64
	Name      string
	ProTxHash crypto.ProTxHash
}

type genesisValidatorJSON struct {
	PubKey    json.RawMessage  `json:"pub_key"`
	Power     int64            `json:"power"`
	Name      string           `json:"name"`
	ProTxHash crypto.ProTxHash `json:"pro_tx_hash"`
}

func (g GenesisValidator) MarshalJSON() ([]byte, error) {
	pk, err := jsontypes.Marshal(g.PubKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(genesisValidatorJSON{
		ProTxHash: g.ProTxHash, PubKey: pk, Power: g.Power, Name: g.Name,
	})
}

func (g *GenesisValidator) UnmarshalJSON(data []byte) error {
	var gv genesisValidatorJSON
	if err := json.Unmarshal(data, &gv); err != nil {
		return fmt.Errorf("unmarshal validator: %w", err)
	}
	if err := jsontypes.Unmarshal(gv.PubKey, &g.PubKey); err != nil {
		return fmt.Errorf("unmarshal validator %s key: %w", gv.ProTxHash.ShortString(), err)
	}
	g.Power = gv.Power
	g.Name = gv.Name
	g.ProTxHash = gv.ProTxHash
	return nil
}

// GenesisDoc defines the initial conditions for a tendermint blockchain, in particular its validator set.
type GenesisDoc struct {
	GenesisTime     time.Time
	ChainID         string
	InitialHeight   int64
	ConsensusParams *ConsensusParams
	Validators      []GenesisValidator
	AppHash         tmbytes.HexBytes
	AppState        []byte

	// dash fields
	InitialCoreChainLockedHeight uint32                 `json:"initial_core_chain_locked_height"`
	InitialProposalCoreChainLock *tmproto.CoreChainLock `json:"initial_proposal_core_chain_lock"`
	ThresholdPublicKey           crypto.PubKey          `json:"validator_quorum_threshold_public_key"`
	QuorumType                   btcjson.LLMQType       `json:"validator_quorum_type"`
	QuorumHash                   crypto.QuorumHash      `json:"validator_quorum_hash"`
}

type genesisDocJSON struct {
	GenesisTime     time.Time               `json:"genesis_time,omitempty"`
	ChainID         string                  `json:"chain_id"`
	InitialHeight   int64                   `json:"initial_height,string,omitempty"`
	ConsensusParams *genesisConsensusParams `json:"consensus_params,omitempty"`
	Validators      []GenesisValidator      `json:"validators,omitempty"`
	AppHash         tmbytes.HexBytes        `json:"app_hash,omitempty"`
	AppState        []byte                  `json:"app_state,omitempty"`

	// dash fields
	InitialCoreChainLockedHeight uint32                 `json:"initial_core_chain_locked_height,omitempty"`
	InitialProposalCoreChainLock *tmproto.CoreChainLock `json:"initial_proposal_core_chain_lock,omitempty"`
	ThresholdPublicKey           json.RawMessage        `json:"validator_quorum_threshold_public_key,omitempty"`
	QuorumType                   btcjson.LLMQType       `json:"validator_quorum_type,omitempty"`
	QuorumHash                   crypto.QuorumHash      `json:"validator_quorum_hash,omitempty"`

	// Deprecated fields, to be removed

	DeprecatedThresholdPublicKey json.RawMessage   `json:"threshold_public_key,omitempty"`
	DeprecatedQuorumType         btcjson.LLMQType  `json:"quorum_type,omitempty"`
	DeprecatedQuorumHash         crypto.QuorumHash `json:"quorum_hash,omitempty"`
}

func (genDoc GenesisDoc) MarshalJSON() ([]byte, error) {
	tpk, err := jsontypes.Marshal(genDoc.ThresholdPublicKey)
	if err != nil {
		return nil, err
	}
	var params *genesisConsensusParams
	if genDoc.ConsensusParams != nil {
		params = &genesisConsensusParams{ConsensusParams: *genDoc.ConsensusParams}
	}
	return json.Marshal(genesisDocJSON{
		GenesisTime:     genDoc.GenesisTime,
		ChainID:         genDoc.ChainID,
		InitialHeight:   genDoc.InitialHeight,
		ConsensusParams: params,
		Validators:      genDoc.Validators,
		AppHash:         genDoc.AppHash,
		AppState:        genDoc.AppState,

		InitialCoreChainLockedHeight: genDoc.InitialCoreChainLockedHeight,
		InitialProposalCoreChainLock: genDoc.InitialProposalCoreChainLock,
		ThresholdPublicKey:           tpk,
		QuorumType:                   genDoc.QuorumType,
		QuorumHash:                   genDoc.QuorumHash,
	})
}

func (genDoc *GenesisDoc) UnmarshalJSON(data []byte) error {
	var g genesisDocJSON
	if err := json.Unmarshal(data, &g); err != nil {
		return err
	}
	if err := jsontypes.Unmarshal(g.ThresholdPublicKey, &genDoc.ThresholdPublicKey); err != nil {
		return err
	}

	if len(g.DeprecatedQuorumHash) != 0 {
		return fmt.Errorf("genesis.json: replace quorum_hash with validator_quorum_hash")
	}
	if g.DeprecatedQuorumType != 0 {
		return fmt.Errorf("genesis.json: replace quorum_type with validator_quorum_type")
	}
	if len(g.DeprecatedThresholdPublicKey) != 0 {
		return fmt.Errorf("genesis.json: replace threshold_public_key with validator_quorum_threshold_public_key")
	}

	genDoc.GenesisTime = g.GenesisTime
	genDoc.ChainID = g.ChainID
	genDoc.InitialHeight = g.InitialHeight
	genDoc.ConsensusParams = nil
	if g.ConsensusParams != nil {
		params := g.ConsensusParams.ConsensusParams
		genDoc.ConsensusParams = &params
	}
	genDoc.Validators = g.Validators
	genDoc.AppHash = g.AppHash
	genDoc.AppState = g.AppState
	genDoc.InitialCoreChainLockedHeight = g.InitialCoreChainLockedHeight
	genDoc.InitialProposalCoreChainLock = g.InitialProposalCoreChainLock
	genDoc.QuorumType = g.QuorumType
	genDoc.QuorumHash = g.QuorumHash

	return nil
}

// genesisConsensusParams decodes the consensus_params of a genesis document
// under the rule of presence of the consensus parameter commitment DIP, at
// every consensus version, and encodes exactly as ConsensusParams does:
//   - an omitted or null group takes its default;
//   - a stated group replaces its default, so a block, evidence, ABCI or
//     version member or the validator key list it omits is zero;
//   - the synchrony and timeout durations and the validator threshold keep
//     their default when omitted, also inside a stated group.
//
// The groups follow encoding/json otherwise: keys match case-insensitively, a
// repeated group merges into the earlier one and a later null group is a
// no-op. encoding/json merges a repeated consensus_params into the value it
// holds and allocates a new one after a null, so a null discards everything
// decoded before it.
type genesisConsensusParams struct {
	ConsensusParams
	groups *genesisParamGroups
}

func (p *genesisConsensusParams) UnmarshalJSON(data []byte) error {
	if p.groups == nil {
		p.groups = newGenesisParamGroups()
	}
	if err := json.Unmarshal(data, p.groups); err != nil {
		return err
	}
	p.ConsensusParams = p.groups.resolve()
	return nil
}

// genesisParamGroups mirrors ConsensusParams for genesisConsensusParams.
type genesisParamGroups struct {
	Block     genesisGroup[BlockParams]            `json:"block"`
	Evidence  genesisGroup[EvidenceParams]         `json:"evidence"`
	Validator genesisGroup[genesisValidatorParams] `json:"validator"`
	Version   genesisGroup[VersionParams]          `json:"version"`
	Synchrony genesisGroup[SynchronyParams]        `json:"synchrony"`
	Timeout   genesisGroup[TimeoutParams]          `json:"timeout"`
	ABCI      genesisGroup[ABCIParams]             `json:"abci"`
}

// newGenesisParamGroups seeds the groups whose fields have presence with
// their defaults, so a stated group of them is decoded onto the defaults. The
// other groups start at zero. The validator threshold defaults to nil, which
// is its zero value.
func newGenesisParamGroups() *genesisParamGroups {
	return &genesisParamGroups{
		Synchrony: genesisGroup[SynchronyParams]{value: DefaultSynchronyParams()},
		Timeout:   genesisGroup[TimeoutParams]{value: DefaultTimeoutParams()},
	}
}

func (g *genesisParamGroups) resolve() ConsensusParams {
	params := *DefaultConsensusParams()
	g.Block.resolve(&params.Block)
	g.Evidence.resolve(&params.Evidence)
	if g.Validator.stated {
		params.Validator = ValidatorParams{
			PubKeyTypes:          g.Validator.value.PubKeyTypes,
			VotingPowerThreshold: g.Validator.value.VotingPowerThreshold,
		}
	}
	g.Version.resolve(&params.Version)
	g.Synchrony.resolve(&params.Synchrony)
	g.Timeout.resolve(&params.Timeout)
	g.ABCI.resolve(&params.ABCI)
	return params
}

// genesisGroup is a consensus parameter group of a genesis document and
// whether the document states it. A stated group is decoded onto the value
// the group holds, as encoding/json decodes a struct, and a null one leaves
// both untouched.
type genesisGroup[T any] struct {
	value  T
	stated bool
}

func (g *genesisGroup[T]) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	if err := json.Unmarshal(data, &g.value); err != nil {
		return err
	}
	g.stated = true
	return nil
}

// resolve replaces *params with the group if the document states it.
func (g *genesisGroup[T]) resolve(params *T) {
	if g.stated {
		*params = g.value
	}
}

// genesisValidatorParams is ValidatorParams as a genesis document states it.
type genesisValidatorParams struct {
	PubKeyTypes          genesisKeyTypes `json:"pub_key_types"`
	VotingPowerThreshold *uint64         `json:"threshold"`
}

// genesisKeyTypes decodes each stated key type list into a new slice. Decoding
// into the slice already held would reuse its elements, so a null element of
// a repeated list would keep the key type decoded before it.
type genesisKeyTypes []string

func (k *genesisKeyTypes) UnmarshalJSON(data []byte) error {
	var keyTypes []string
	if err := json.Unmarshal(data, &keyTypes); err != nil {
		return fmt.Errorf("validator.pub_key_types: %w", err)
	}
	*k = keyTypes
	return nil
}

// SaveAs is a utility method for saving GenensisDoc as a JSON file.
func (genDoc *GenesisDoc) SaveAs(file string) error {
	genDocBytes, err := json.MarshalIndent(genDoc, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(file, genDocBytes, 0644) //nolint:gosec
}

// ValidatorHash returns the hash of the validator set contained in the GenesisDoc
func (genDoc *GenesisDoc) ValidatorHash() []byte {
	if genDoc.QuorumHash == nil {
		panic("quorum hash should not be nil")
	}
	return genDoc.QuorumHash
}

// ValidateAndComplete checks that all necessary fields are present
// and fills in defaults for optional fields left empty
func (genDoc *GenesisDoc) ValidateAndComplete() error {
	if genDoc.ChainID == "" {
		return errors.New("genesis doc must include non-empty chain_id")
	}
	if len(genDoc.ChainID) > MaxChainIDLen {
		return fmt.Errorf("chain_id in genesis doc is too long (max: %d)", MaxChainIDLen)
	}
	if genDoc.InitialHeight < 0 {
		return fmt.Errorf("initial_height cannot be negative (got %v)", genDoc.InitialHeight)
	}
	if genDoc.InitialHeight == 0 {
		genDoc.InitialHeight = 1
	}

	if err := genDoc.QuorumType.Validate(); err != nil {
		return fmt.Errorf("validator_quorum_type: %w", err)
	}

	if genDoc.InitialProposalCoreChainLock != nil &&
		genDoc.InitialProposalCoreChainLock.CoreBlockHeight <= genDoc.InitialCoreChainLockedHeight {
		return fmt.Errorf("if set the initial proposal core chain locked block height %d"+
			" must be superior to the initial core chain locked height %d",
			genDoc.InitialProposalCoreChainLock.CoreBlockHeight, genDoc.InitialCoreChainLockedHeight)
	}

	if genDoc.ConsensusParams == nil {
		genDoc.ConsensusParams = DefaultConsensusParams()
	}
	cp := genDoc.ConsensusParams

	// A genesis at consensus version 3 or later names the liveness pair and the
	// voting threshold explicitly, so InitChain carries every duration and
	// threshold setting.
	if cp.Version.ConsensusVersion >= int32(tmproto.VersionParams_CONSENSUS_VERSION_3) &&
		(cp.Timeout.ProposerHeartbeat == 0 || cp.Timeout.ProposerSilence == 0) {
		return fmt.Errorf("a genesis at consensus version %d must set proposer_heartbeat and proposer_silence",
			cp.Version.ConsensusVersion)
	}
	if cp.Version.FullCommitmentEnabled() && cp.Validator.VotingPowerThreshold == nil {
		return fmt.Errorf("a genesis at consensus version %d must set validator.threshold",
			cp.Version.ConsensusVersion)
	}
	// It also activates segregated witnesses, so it states both witness limits.
	if err := cp.ValidateInitialWitnessLimits(); err != nil {
		return err
	}

	if err := genDoc.ConsensusParams.ValidateConsensusParams(); err != nil {
		return err
	}

	lenVals := len(genDoc.Validators)

	for _, v := range genDoc.Validators {
		if v.Power == 0 {
			return fmt.Errorf("the genesis file cannot contain validators with no voting power: %v", v)
		}
		if len(v.ProTxHash) != crypto.ProTxHashSize {
			return fmt.Errorf("validators must all contain a pro_tx_hash of size 32")
		}
	}

	if lenVals > 0 && genDoc.ThresholdPublicKey == nil {
		return fmt.Errorf("the threshold public key must be set if there are validators (%d Validator(s))",
			len(genDoc.Validators))
	}
	if lenVals > 0 && len(genDoc.ThresholdPublicKey.Bytes()) != bls12381.PubKeySize {
		return fmt.Errorf("the threshold public key must be 48 bytes for BLS")
	}
	if lenVals > 0 && len(genDoc.QuorumHash.Bytes()) != crypto.QuorumHashSize {
		return fmt.Errorf("the quorum hash must be base64-encoded and %d bytes long, is %d bytes (%d Validator(s))",
			crypto.QuorumHashSize,
			len(genDoc.QuorumHash.Bytes()),
			len(genDoc.Validators))
	}

	if genDoc.GenesisTime.IsZero() {
		genDoc.GenesisTime = tmtime.Now()
	}

	return nil
}

//------------------------------------------------------------
// Make genesis state from file

// GenesisDocFromJSON unmarshalls JSON data into a GenesisDoc.
func GenesisDocFromJSON(jsonBlob []byte) (*GenesisDoc, error) {
	genDoc := GenesisDoc{}
	err := json.Unmarshal(jsonBlob, &genDoc)
	if err != nil {
		return nil, err
	}

	if err := genDoc.ValidateAndComplete(); err != nil {
		return nil, err
	}

	return &genDoc, err
}

// GenesisDocFromFile reads JSON data from a file and unmarshalls it into a GenesisDoc.
func GenesisDocFromFile(genDocFile string) (*GenesisDoc, error) {
	jsonBlob, err := os.ReadFile(genDocFile)
	if err != nil {
		err = tmos.WrapPermissionError(genDocFile, tmos.OperationReadFile, err)
		return nil, fmt.Errorf("couldn't read GenesisDoc file: %w", err)
	}
	genDoc, err := GenesisDocFromJSON(jsonBlob)
	if err != nil {
		fmt.Printf("gendoc %v\n", genDoc)
		return nil, fmt.Errorf("error reading GenesisDoc at %s: %w", genDocFile, err)
	}
	return genDoc, nil
}
