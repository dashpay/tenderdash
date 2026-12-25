package types

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/crypto/ed25519"
	"github.com/dashpay/tenderdash/crypto/secp256k1"
	tmstrings "github.com/dashpay/tenderdash/internal/libs/strings"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

const (
	// MaxBlockSizeBytes is the maximum permitted size of the blocks.
	MaxBlockSizeBytes = 104857600 // 100MB

	// BlockPartSizeBytes is the size of one block part.
	BlockPartSizeBytes uint32 = 65536 // 64kB

	// MaxBlockPartsCount is the maximum number of block parts.
	MaxBlockPartsCount = (MaxBlockSizeBytes / BlockPartSizeBytes) + 1
)

var ABCIPubKeyTypesToNames = map[string]string{
	ABCIPubKeyTypeEd25519:   ed25519.PubKeyName,
	ABCIPubKeyTypeSecp256k1: secp256k1.PubKeyName,
	ABCIPubKeyTypeBLS12381:  bls12381.PubKeyName,
}

// ConsensusParams contains consensus critical parameters that determine the
// validity of blocks.
type ConsensusParams struct {
	Block     BlockParams     `json:"block"`
	Evidence  EvidenceParams  `json:"evidence"`
	Validator ValidatorParams `json:"validator"`
	Version   VersionParams   `json:"version"`
	Synchrony SynchronyParams `json:"synchrony"`
	Timeout   TimeoutParams   `json:"timeout"`
	ABCI      ABCIParams      `json:"abci"`
}

// HashedParams is a subset of ConsensusParams.
// It is amino encoded and hashed into
// the Header.ConsensusHash.
type HashedParams struct {
	BlockMaxBytes int64
	BlockMaxGas   int64
}

// BlockParams define limits on the block size and gas plus minimum time
// between blocks.
type BlockParams struct {
	MaxBytes int64 `json:"max_bytes,string"`
	MaxGas   int64 `json:"max_gas,string"`
	// MaxWitnessBytes is the maximum length of the witness sidecar of one block;
	// 0 forbids witnesses.
	MaxWitnessBytes int64 `json:"max_witness_bytes,string"`
	// WitnessRetention is the minimum number of the latest blocks whose witness
	// sidecars a node keeps.
	WitnessRetention int64 `json:"witness_retention,string"`
}

// EvidenceParams determine how we handle evidence of malfeasance.
type EvidenceParams struct {
	MaxAgeNumBlocks int64         `json:"max_age_num_blocks,string"` // only accept new evidence more recent than this
	MaxAgeDuration  time.Duration `json:"max_age_duration,string"`
	MaxBytes        int64         `json:"max_bytes,string"`
}

// ValidatorParams restrict the public key types validators can use.
// NOTE: uses ABCI pubkey naming, not Amino names.
type ValidatorParams struct {
	PubKeyTypes          []string `json:"pub_key_types"`
	VotingPowerThreshold *uint64  `json:"threshold,omitempty"`
}

type VersionParams struct {
	ConsensusVersion int32 `json:"consensus,string"`
}

// MaxConsensusVersion is the highest consensus version this binary implements.
const MaxConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_4)

// ValidateSupported reports an error if the consensus version is outside the
// range this binary implements.
func (v VersionParams) ValidateSupported() error {
	if v.ConsensusVersion < 0 || v.ConsensusVersion > MaxConsensusVersion {
		return fmt.Errorf("consensus version %d is not supported; this binary implements 0 to %d", v.ConsensusVersion, MaxConsensusVersion)
	}
	return nil
}

// ValidateVotingPowerThreshold reports an error if FULL parameters omit the
// explicit voting power threshold (0 for quorum default, positive for an
// override).
func (params ConsensusParams) ValidateVotingPowerThreshold() error {
	if params.Version.FullCommitmentEnabled() && params.Validator.VotingPowerThreshold == nil {
		return fmt.Errorf("validator.threshold must be set at consensus version %d",
			params.Version.ConsensusVersion)
	}
	return nil
}

// validateFullProposerLiveness reports an error if FULL parameters do not set
// both proposer liveness timeouts to positive durations.
func (params ConsensusParams) validateFullProposerLiveness() error {
	if params.Version.FullCommitmentEnabled() &&
		(params.Timeout.ProposerHeartbeat <= 0 || params.Timeout.ProposerSilence <= 0) {
		return fmt.Errorf("timeout.proposer_heartbeat (%s) and timeout.proposer_silence (%s) must be greater than 0 "+
			"at consensus version %d", params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence,
			params.Version.ConsensusVersion)
	}
	return nil
}

// FullCommitmentEnabled reports whether the parameters are FULL, which
// CONSENSUS_VERSION_3 introduced: genesis, InitChain consensus_params updates,
// and activating updates must set the voting threshold explicitly (0 for quorum
// default or a positive override), and subsequent partial block updates
// preserve it when omitted.
func (v VersionParams) FullCommitmentEnabled() bool {
	return v.ConsensusVersion >= int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
}

// SegregatedWitnessEnabled reports whether the segregated witness rules, which
// CONSENSUS_VERSION_3 introduced, apply.
func (v VersionParams) SegregatedWitnessEnabled() bool {
	return v.ConsensusVersion >= int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
}

// BlockSeedEnabled reports whether the quorum of a height releases a seed when
// the application asks for one, which CONSENSUS_VERSION_4 introduced.
func (v VersionParams) BlockSeedEnabled() bool {
	return v.ConsensusVersion >= int32(tmproto.VersionParams_CONSENSUS_VERSION_4)
}

// ProposerLivenessEnabled reports whether the proposer of a round that waits for
// transactions sends heartbeats, which CONSENSUS_VERSION_2 introduced.
func (v VersionParams) ProposerLivenessEnabled() bool {
	return v.ConsensusVersion >= int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
}

// SynchronyParams influence the validity of block timestamps.
// For more information on the relationship of the synchrony parameters to
// block validity, see the Proposer-Based Timestamps specification:
// https://github.com/tendermint/tendermint/blob/master/spec/consensus/proposer-based-timestamp/README.md
type SynchronyParams struct {
	// Precision is the maximum amount of time by which node clocks can differ.
	Precision time.Duration `json:"precision,string"`
	// MessageDelay is the maximum amount of time a message spend in transit.
	MessageDelay time.Duration `json:"message_delay,string"`
}

// TimeoutParams configure the timings of the steps of the Tendermint consensus algorithm.
type TimeoutParams struct {
	Propose      time.Duration `json:"propose,string"`
	ProposeDelta time.Duration `json:"propose_delta,string"`
	Vote         time.Duration `json:"vote,string"`
	VoteDelta    time.Duration `json:"vote_delta,string"`
	// ProposerHeartbeat is how often the proposer of a round that waits for
	// transactions announces that it is alive.
	ProposerHeartbeat time.Duration `json:"proposer_heartbeat,string"`
	// ProposerSilence is how long a validator waits without a heartbeat before it
	// treats the proposer of the round as silent.
	ProposerSilence time.Duration `json:"proposer_silence,string"`
}

// ABCIParams configure ABCI functionality specific to the Application Blockchain
// Interface.
type ABCIParams struct {
	RecheckTx bool `json:"recheck_tx"`
}

// DefaultConsensusParams returns a default ConsensusParams.
func DefaultConsensusParams() *ConsensusParams {
	return &ConsensusParams{
		Block:     DefaultBlockParams(),
		Evidence:  DefaultEvidenceParams(),
		Validator: DefaultValidatorParams(),
		Version:   DefaultVersionParams(),
		Synchrony: DefaultSynchronyParams(),
		Timeout:   DefaultTimeoutParams(),
		ABCI:      DefaultABCIParams(),
	}
}

// DefaultBlockParams returns a default BlockParams.
func DefaultBlockParams() BlockParams {
	return BlockParams{
		MaxBytes: 22020096, // 21MB
		MaxGas:   -1,
	}
}

// DefaultEvidenceParams returns a default EvidenceParams.
func DefaultEvidenceParams() EvidenceParams {
	return EvidenceParams{
		MaxAgeNumBlocks: 100000, // 27.8 hrs at 1block/s
		MaxAgeDuration:  48 * time.Hour,
		MaxBytes:        1048576, // 1MB
	}
}

// DefaultValidatorParams returns a default ValidatorParams, which allows
// only bls12381 pubkeys.
func DefaultValidatorParams() ValidatorParams {
	return ValidatorParams{
		PubKeyTypes:          []string{ABCIPubKeyTypeBLS12381},
		VotingPowerThreshold: nil,
	}
}

func DefaultVersionParams() VersionParams {
	return VersionParams{
		ConsensusVersion: 0,
	}
}

func DefaultSynchronyParams() SynchronyParams {
	return SynchronyParams{
		// 505ms was selected as the default to enable chains that have validators in
		// mixed leap-second handling environments.
		// For more information, see: https://github.com/tendermint/tendermint/issues/7724
		Precision:    505 * time.Millisecond,
		MessageDelay: 12 * time.Second,
	}
}

// SynchronyParamsOrDefaults returns the SynchronyParams, filling in any zero values
// with the Tendermint defined default values.
func (s SynchronyParams) SynchronyParamsOrDefaults() SynchronyParams {
	// TODO: Remove this method and all uses once development on v0.37 begins.
	// See: https://github.com/tendermint/tendermint/issues/8187

	defaults := DefaultSynchronyParams()
	if s.Precision == 0 {
		s.Precision = defaults.Precision
	}
	if s.MessageDelay == 0 {
		s.MessageDelay = defaults.MessageDelay
	}
	return s
}

func DefaultTimeoutParams() TimeoutParams {
	return TimeoutParams{
		Propose:      3000 * time.Millisecond,
		ProposeDelta: 500 * time.Millisecond,
		Vote:         1000 * time.Millisecond,
		VoteDelta:    500 * time.Millisecond,
		// ProposerHeartbeat and ProposerSilence are left unset: their defaults
		// are derived in TimeoutParamsOrDefaults, from whichever of the two a
		// chain sets later.
	}
}

const (
	// defaultProposerHeartbeat and defaultProposerSilence are the proposer
	// liveness timeouts of a chain that sets neither.
	defaultProposerHeartbeat = 1000 * time.Millisecond
	defaultProposerSilence   = 5000 * time.Millisecond
	// proposerSilenceHeartbeats is how many heartbeat intervals the proposer
	// silence timeout spans when a chain sets only one of the two.
	proposerSilenceHeartbeats = 5
)

func DefaultABCIParams() ABCIParams {
	return ABCIParams{
		// When true, run CheckTx on each transaction in the mempool after each height.
		RecheckTx: true,
	}
}

// TimeoutParamsOrDefaults returns the SynchronyParams, filling in any zero values
// with the Tendermint defined default values.
func (t TimeoutParams) TimeoutParamsOrDefaults() TimeoutParams {
	// TODO: Remove this method and all uses once development on v0.37 begins.
	// See: https://github.com/tendermint/tendermint/issues/8187

	defaults := DefaultTimeoutParams()
	if t.Propose == 0 {
		t.Propose = defaults.Propose
	}
	if t.ProposeDelta == 0 {
		t.ProposeDelta = defaults.ProposeDelta
	}
	if t.Vote == 0 {
		t.Vote = defaults.Vote
	}
	if t.VoteDelta == 0 {
		t.VoteDelta = defaults.VoteDelta
	}
	// Nothing stores these two unless a chain sets them, and nothing needs
	// them before CONSENSUS_VERSION_2. A chain that sets only one gets the
	// other from it, so an update naming just one of them below
	// CONSENSUS_VERSION_3, which clears the other (see UpdateConsensusParams),
	// keeps the silence longer than the heartbeat interval.
	switch {
	case t.ProposerHeartbeat == 0 && t.ProposerSilence == 0:
		t.ProposerHeartbeat = defaultProposerHeartbeat
		t.ProposerSilence = defaultProposerSilence
	case t.ProposerHeartbeat == 0:
		t.ProposerHeartbeat = min(defaultProposerHeartbeat, t.ProposerSilence/proposerSilenceHeartbeats)
	case t.ProposerSilence == 0:
		// Saturated rather than wrapped, as ProposerSilenceTimeout is: nothing
		// bounds the heartbeat interval from above.
		if t.ProposerHeartbeat > math.MaxInt64/proposerSilenceHeartbeats {
			t.ProposerSilence = math.MaxInt64
		} else {
			t.ProposerSilence = max(defaultProposerSilence, t.ProposerHeartbeat*proposerSilenceHeartbeats)
		}
	}
	return t
}

// ProposeTimeout returns the amount of time to wait for a proposal.
func (t TimeoutParams) ProposeTimeout(round int32) time.Duration {
	return time.Duration(
		t.Propose.Nanoseconds()+t.ProposeDelta.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

// VoteTimeout returns the amount of time to wait for remaining votes after receiving any +2/3 votes.
func (t TimeoutParams) VoteTimeout(round int32) time.Duration {
	return time.Duration(
		t.Vote.Nanoseconds()+t.VoteDelta.Nanoseconds()*int64(round),
	) * time.Nanosecond
}

// ProposerSilenceTimeout returns how long a validator waits without a heartbeat
// from the proposer of the round before it treats that proposer as silent. It
// grows by one heartbeat interval per round, so a network that keeps losing
// proposers waits a little longer for each next one.
//
// Validation bounds neither duration from above, so the growth stops at the
// longest duration there is rather than wrapping round to a negative one: a
// negative silence would report every proposer silent at once.
func (t TimeoutParams) ProposerSilenceTimeout(round int32) time.Duration {
	silence, step := t.ProposerSilence, t.ProposerHeartbeat
	if round <= 0 || step <= 0 {
		return silence
	}
	if step > (math.MaxInt64-silence)/time.Duration(round) {
		return math.MaxInt64
	}
	return silence + step*time.Duration(round)
}

func (val *ValidatorParams) IsValidPubkeyType(pubkeyType string) bool {
	for i := 0; i < len(val.PubKeyTypes); i++ {
		if val.PubKeyTypes[i] == pubkeyType {
			return true
		}
	}
	return false
}

func (val *ValidatorParams) ToProto() *tmproto.ValidatorParams {
	if val == nil {
		return nil
	}

	params := tmproto.ValidatorParams{
		PubKeyTypes: val.PubKeyTypes,
	}

	if val.VotingPowerThreshold != nil {
		params.XVotingPowerThreshold = &tmproto.ValidatorParams_VotingPowerThreshold{
			VotingPowerThreshold: *val.VotingPowerThreshold,
		}
	}

	return &params
}

// ValidatorParamsFromProto returns a ValidatorParams from a protobuf representation.
// If pbValParams is nil, it returns a ValidatorParams with empty PubKeyTypes and nil VotingPowerThreshold.
func ValidatorParamsFromProto(pbValParams *tmproto.ValidatorParams) ValidatorParams {
	var params = ValidatorParams{
		PubKeyTypes: []string{},
	}

	if pbValParams != nil {
		if n, ok := pbValParams.XVotingPowerThreshold.(*tmproto.ValidatorParams_VotingPowerThreshold); ok && n != nil {
			val := n.VotingPowerThreshold
			params.VotingPowerThreshold = &val
		}
		// Copy Validator.PubkeyTypes, and set result's value to the copy.
		// This avoids having to initialize the slice to 0 values, and then write to it again.
		params.PubKeyTypes = append(params.PubKeyTypes, pbValParams.PubKeyTypes...)
	}

	return params
}

func (params ConsensusParams) IsZero() bool {
	return params.Equals(&ConsensusParams{})
}

// WitnessesAllowed reports whether blocks may have witness sidecars: the
// segregated witness rules apply and MaxWitnessBytes is positive.
func (params ConsensusParams) WitnessesAllowed() bool {
	return params.Version.SegregatedWitnessEnabled() && params.Block.MaxWitnessBytes > 0
}

// Validate validates the ConsensusParams to ensure all values are within their
// allowed limits, and returns an error if they are not.
func (params ConsensusParams) ValidateConsensusParams() error {
	if params.Block.MaxBytes <= 0 {
		return fmt.Errorf("block.MaxBytes must be greater than 0. Got %d",
			params.Block.MaxBytes)
	}
	if params.Block.MaxBytes > MaxBlockSizeBytes {
		return fmt.Errorf("block.MaxBytes is too big. %d > %d",
			params.Block.MaxBytes, MaxBlockSizeBytes)
	}

	if params.Block.MaxGas < -1 {
		return fmt.Errorf("block.MaxGas must be greater or equal to -1. Got %d",
			params.Block.MaxGas)
	}

	if params.Block.MaxWitnessBytes < 0 {
		return fmt.Errorf("block.MaxWitnessBytes must be greater or equal to 0. Got %d",
			params.Block.MaxWitnessBytes)
	}
	if params.Block.WitnessRetention < 0 {
		return fmt.Errorf("block.WitnessRetention must be greater or equal to 0. Got %d",
			params.Block.WitnessRetention)
	}
	if !params.Version.SegregatedWitnessEnabled() &&
		(params.Block.MaxWitnessBytes > 0 || params.Block.WitnessRetention > 0) {
		return fmt.Errorf("block.MaxWitnessBytes (%d) and block.WitnessRetention (%d) require consensus version >= %d",
			params.Block.MaxWitnessBytes, params.Block.WitnessRetention,
			tmproto.VersionParams_CONSENSUS_VERSION_3)
	}
	if params.Block.MaxWitnessBytes > 0 {
		if params.Block.WitnessRetention <= 0 {
			return fmt.Errorf("block.WitnessRetention must be greater than 0 while block.MaxWitnessBytes > 0. Got %d",
				params.Block.WitnessRetention)
		}
		const maxCombinedBlockAndWitnessBytes = MaxBlockSizeBytes - (1 << 20)
		if params.Block.MaxWitnessBytes > maxCombinedBlockAndWitnessBytes-params.Block.MaxBytes {
			return fmt.Errorf("block.MaxBytes (%d) + block.MaxWitnessBytes (%d) exceeds limit %d",
				params.Block.MaxBytes, params.Block.MaxWitnessBytes, maxCombinedBlockAndWitnessBytes)
		}
	}

	if params.Evidence.MaxAgeNumBlocks <= 0 {
		return fmt.Errorf("evidence.MaxAgeNumBlocks must be greater than 0. Got %d",
			params.Evidence.MaxAgeNumBlocks)
	}

	if params.Evidence.MaxAgeDuration <= 0 {
		return fmt.Errorf("evidence.MaxAgeDuration must be greater than 0 if provided, Got %v",
			params.Evidence.MaxAgeDuration)
	}

	if params.Evidence.MaxBytes > params.Block.MaxBytes {
		return fmt.Errorf("evidence.MaxBytesEvidence is greater than upper bound, %d > %d",
			params.Evidence.MaxBytes, params.Block.MaxBytes)
	}

	if params.Evidence.MaxBytes < 0 {
		return fmt.Errorf("evidence.MaxBytes must be non negative. Got: %d",
			params.Evidence.MaxBytes)
	}

	if params.Synchrony.MessageDelay <= 0 {
		return fmt.Errorf("synchrony.MessageDelay must be greater than 0. Got: %d",
			params.Synchrony.MessageDelay)
	}

	if params.Synchrony.Precision <= 0 {
		return fmt.Errorf("synchrony.Precision must be greater than 0. Got: %d",
			params.Synchrony.Precision)
	}

	if params.Timeout.Propose <= 0 {
		return fmt.Errorf("timeout.Propose must be greater than 0. Got: %d", params.Timeout.Propose)
	}

	if params.Timeout.ProposeDelta <= 0 {
		return fmt.Errorf("timeout.ProposeDelta must be greater than 0. Got: %d", params.Timeout.ProposeDelta)
	}

	if params.Timeout.Vote <= 0 {
		return fmt.Errorf("timeout.Vote must be greater than 0. Got: %d", params.Timeout.Vote)
	}

	if params.Timeout.VoteDelta <= 0 {
		return fmt.Errorf("timeout.VoteDelta must be greater than 0. Got: %d", params.Timeout.VoteDelta)
	}

	// Below CONSENSUS_VERSION_3, zero means the default for these two: chains
	// that started before CONSENSUS_VERSION_2 have no value stored for them.
	if params.Timeout.ProposerHeartbeat < 0 {
		return fmt.Errorf("timeout.ProposerHeartbeat must not be negative. Got: %d", params.Timeout.ProposerHeartbeat)
	}

	if params.Timeout.ProposerSilence < 0 {
		return fmt.Errorf("timeout.ProposerSilence must not be negative. Got: %d", params.Timeout.ProposerSilence)
	}

	tp := params.Timeout.TimeoutParamsOrDefaults()
	if tp.ProposerHeartbeat <= 0 {
		return fmt.Errorf("timeout.ProposerSilence (%s) is too short to derive a heartbeat interval from",
			tp.ProposerSilence)
	}
	if tp.ProposerSilence <= tp.ProposerHeartbeat {
		return fmt.Errorf("timeout.ProposerSilence (%s) must be longer than timeout.ProposerHeartbeat (%s)",
			tp.ProposerSilence, tp.ProposerHeartbeat)
	}

	if v := params.Version.ConsensusVersion; v < 0 || v > MaxConsensusVersion {
		return fmt.Errorf("unknown consensus version %d; this binary implements 0 to %d", v, MaxConsensusVersion)
	}

	if err := params.validateFullProposerLiveness(); err != nil {
		return err
	}

	if err := params.ValidateVotingPowerThreshold(); err != nil {
		return err
	}

	if len(params.Validator.PubKeyTypes) == 0 {
		return errors.New("len(Validator.PubKeyTypes) must be greater than 0")
	}

	// Check if keyType is a known ABCIPubKeyType
	for i := 0; i < len(params.Validator.PubKeyTypes); i++ {
		keyType := params.Validator.PubKeyTypes[i]
		if _, ok := ABCIPubKeyTypesToNames[keyType]; !ok {
			return fmt.Errorf("params.Validator.PubKeyTypes[%d], %s, is an unknown pubkey type",
				i, keyType)
		}
	}

	return nil
}

// HashConsensusParams returns Hash of params that passed ValidateConsensusParams,
// which cannot fail. It panics on an error.
func (params ConsensusParams) HashConsensusParams() tmbytes.HexBytes {
	hash, err := params.Hash()
	if err != nil {
		panic(err)
	}
	return hash
}

// legacyHash returns the hash of the HashedParams subset, which commits params
// below CONSENSUS_VERSION_3.
func (params ConsensusParams) legacyHash() (tmbytes.HexBytes, error) {
	hp := tmproto.HashedParams{
		BlockMaxBytes:    params.Block.MaxBytes,
		BlockMaxGas:      params.Block.MaxGas,
		ConsensusVersion: params.Version.ConsensusVersion,
	}
	// From CONSENSUS_VERSION_2 the proposer liveness timeouts steer what a
	// validator sends to the others, so they are hashed, and a node that takes
	// its params from a peer (state sync) gets them authenticated. The values
	// in effect are hashed, not the stored ones, so a zero meaning the default
	// hashes like the default, as /consensus_params reports it. That holds
	// under later updates too, including the one that turns proposer liveness
	// on, as UpdateConsensusParams sets the pair from the update alone.
	if params.Version.ProposerLivenessEnabled() {
		timeouts := params.Timeout.TimeoutParamsOrDefaults()
		hp.ProposerHeartbeatNs = timeouts.ProposerHeartbeat.Nanoseconds()
		hp.ProposerSilenceNs = timeouts.ProposerSilence.Nanoseconds()
	}

	bz, err := hp.Marshal()
	if err != nil {
		return nil, fmt.Errorf("encoding hashed consensus params: %w", err)
	}

	sum := sha256.Sum256(bz)

	return sum[:], nil
}

// ValidateUpdate checks that next, the result of an update to params, does not
// lower the consensus version and, for FULL params, holds both proposer
// liveness timeouts set (UpdateConsensusParams stores them explicitly there, so
// a 0 is one the update set) and an explicit validator.threshold.
// ValidateConsensusParams checks next on its own.
func (params ConsensusParams) ValidateUpdate(next ConsensusParams) error {
	if next.Version.ConsensusVersion < params.Version.ConsensusVersion {
		return fmt.Errorf("consensus version must not decrease: %d to %d",
			params.Version.ConsensusVersion, next.Version.ConsensusVersion)
	}
	if err := next.validateFullProposerLiveness(); err != nil {
		return err
	}
	if err := next.ValidateVotingPowerThreshold(); err != nil {
		return err
	}
	return nil
}

// ValidateActivation checks that update, when it raises params from below
// CONSENSUS_VERSION_3 to 3 or later, names every parameter group, duration and
// validator.voting_power_threshold itself. Values kept from legacy params are
// not committed by their hash, so they must not reach the first full
// commitment; validator.voting_power_threshold must be explicit (0 selects the
// quorum default, positive overrides it). evidence.max_age_duration and the
// proposer liveness durations count as named only when positive, and so do both
// witness limits, since segregated witness activates with it. It checks update
// itself, which the merge into params cannot complete.
func (params ConsensusParams) ValidateActivation(update *tmproto.ConsensusParams) error {
	next := VersionParams{ConsensusVersion: int32(update.GetVersion().GetConsensusVersion())}
	if params.Version.FullCommitmentEnabled() || update.GetVersion() == nil || !next.FullCommitmentEnabled() {
		return nil
	}

	var missing []string
	need := func(present bool, name string) {
		if !present {
			missing = append(missing, name)
		}
	}
	if b := update.Block; b == nil {
		need(false, "block")
	} else {
		// Not nullable: zero counts as not named.
		need(b.MaxWitnessBytes > 0, "block.max_witness_bytes")
		need(b.WitnessRetention > 0, "block.witness_retention")
	}
	if e := update.Evidence; e == nil {
		need(false, "evidence")
	} else {
		// Not nullable: only a valid value counts as named.
		need(e.MaxAgeDuration > 0, "evidence.max_age_duration")
	}
	if v := update.Validator; v == nil {
		need(false, "validator")
	} else {
		// Explicit 0 selects the quorum default; a positive value overrides it.
		t, ok := v.XVotingPowerThreshold.(*tmproto.ValidatorParams_VotingPowerThreshold)
		need(ok && t != nil, "validator.voting_power_threshold")
	}
	if s := update.Synchrony; s == nil {
		need(false, "synchrony")
	} else {
		need(s.MessageDelay != nil, "synchrony.message_delay")
		need(s.Precision != nil, "synchrony.precision")
	}
	if to := update.Timeout; to == nil {
		need(false, "timeout")
	} else {
		need(to.Propose != nil, "timeout.propose")
		need(to.ProposeDelta != nil, "timeout.propose_delta")
		need(to.Vote != nil, "timeout.vote")
		need(to.VoteDelta != nil, "timeout.vote_delta")
		// A 0 is not a value in force: FULL params hold both explicitly.
		need(to.ProposerHeartbeat != nil && *to.ProposerHeartbeat > 0, "timeout.proposer_heartbeat")
		need(to.ProposerSilence != nil && *to.ProposerSilence > 0, "timeout.proposer_silence")
	}
	need(update.Abci != nil, "abci")

	if len(missing) > 0 {
		return fmt.Errorf("an update raising the consensus version from %d to %d must name every parameter group, "+
			"duration and validator.voting_power_threshold, each duration and both block witness limits positive; missing: %s",
			params.Version.ConsensusVersion, next.ConsensusVersion, strings.Join(missing, ", "))
	}
	return nil
}

// ValidateInitialWitnessLimits checks that initial consensus parameters at
// CONSENSUS_VERSION_3 or later set both witness limits above 0. Genesis and the
// merged InitChain result activate segregated witnesses before the first block,
// whereas later block updates may set MaxWitnessBytes to 0 to forbid witnesses.
func (params ConsensusParams) ValidateInitialWitnessLimits() error {
	if !params.Version.SegregatedWitnessEnabled() {
		return nil
	}
	var missing []string
	if params.Block.MaxWitnessBytes <= 0 {
		missing = append(missing, "block.max_witness_bytes")
	}
	if params.Block.WitnessRetention <= 0 {
		missing = append(missing, "block.witness_retention")
	}
	if len(missing) > 0 {
		return fmt.Errorf("initial consensus parameters at consensus version %d must set block witness limits above 0; missing: %s",
			params.Version.ConsensusVersion, strings.Join(missing, ", "))
	}
	return nil
}

func (params *ConsensusParams) Equals(params2 *ConsensusParams) bool {
	return params.Block == params2.Block &&
		params.Evidence == params2.Evidence &&
		params.Version == params2.Version &&
		params.Synchrony == params2.Synchrony &&
		params.Timeout == params2.Timeout &&
		params.ABCI == params2.ABCI &&
		tmstrings.StringSliceEqual(params.Validator.PubKeyTypes, params2.Validator.PubKeyTypes) &&
		thresholdEqual(params.Validator.VotingPowerThreshold, params2.Validator.VotingPowerThreshold)
}

// thresholdEqual compares two optional voting thresholds by presence and value.
func thresholdEqual(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneUint64Ptr(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// Update returns a copy of the params with updates from the non-zero fields of p2.
// NOTE: note: must not modify the original
func (params ConsensusParams) UpdateConsensusParams(params2 *tmproto.ConsensusParams) ConsensusParams {
	res := params // explicit copy

	if params2 == nil {
		return res
	}

	// we must defensively consider any structs may be nil
	if params2.Block != nil {
		res.Block = BlockParams{
			MaxBytes:         params2.Block.MaxBytes,
			MaxGas:           params2.Block.MaxGas,
			MaxWitnessBytes:  params2.Block.MaxWitnessBytes,
			WitnessRetention: params2.Block.WitnessRetention,
		}
	}
	if params2.Evidence != nil {
		res.Evidence.MaxAgeNumBlocks = params2.Evidence.MaxAgeNumBlocks
		res.Evidence.MaxAgeDuration = params2.Evidence.MaxAgeDuration
		res.Evidence.MaxBytes = params2.Evidence.MaxBytes
	}
	if params2.Version != nil {
		res.Version.ConsensusVersion = int32(params2.Version.ConsensusVersion)
	}
	activatingFull := !params.Version.FullCommitmentEnabled() && res.Version.FullCommitmentEnabled()
	if params2.Validator != nil {
		validator := ValidatorParamsFromProto(params2.Validator)
		// Subsequent FULL updates preserve an omitted threshold; activating
		// updates and updates below version 3 never inherit it.
		if params.Version.FullCommitmentEnabled() && res.Version.FullCommitmentEnabled() &&
			validator.VotingPowerThreshold == nil {
			validator.VotingPowerThreshold = cloneUint64Ptr(res.Validator.VotingPowerThreshold)
		}
		res.Validator = validator
	} else if activatingFull {
		// An activating update that omits the validator group cannot inherit
		// the voting threshold from pre-v3 state.
		res.Validator.VotingPowerThreshold = nil
	} else {
		res.Validator.VotingPowerThreshold = cloneUint64Ptr(res.Validator.VotingPowerThreshold)
	}
	if params2.Synchrony != nil {
		if params2.Synchrony.MessageDelay != nil {
			res.Synchrony.MessageDelay = *params2.Synchrony.GetMessageDelay()
		}
		if params2.Synchrony.Precision != nil {
			res.Synchrony.Precision = *params2.Synchrony.GetPrecision()
		}
	}
	if params2.Timeout != nil {
		if params2.Timeout.Propose != nil {
			res.Timeout.Propose = *params2.Timeout.GetPropose()
		}
		if params2.Timeout.ProposeDelta != nil {
			res.Timeout.ProposeDelta = *params2.Timeout.GetProposeDelta()
		}
		if params2.Timeout.Vote != nil {
			res.Timeout.Vote = *params2.Timeout.GetVote()
		}
		if params2.Timeout.VoteDelta != nil {
			res.Timeout.VoteDelta = *params2.Timeout.GetVoteDelta()
		}
	}
	// Below FULL params the proposer liveness timeouts are set as a pair, from
	// the update alone: one named alone clears the other, which is then derived
	// from it again (see TimeoutParamsOrDefaults), whatever it was. So params
	// that hash alike stay alike. A node that took its params from /consensus_params, which
	// reports both filled in, holds as explicit values what the chain may hold
	// unset, and a later update naming only one must leave it where it leaves
	// the chain.
	//
	// The update that turns proposer liveness on sets them the same way, named
	// or not. Before it the hash does not cover them, so a node that
	// state-synced may hold whatever its provider gave it, and they must not
	// reach the hash from there.
	//
	// FULL params merge each on its own, the update raising the version to 3
	// included unless it also turns proposer liveness on: an absent one keeps
	// the value in force, stored explicitly so params that hash alike stay
	// alike; a present 0 is set, and validation rejects it.
	heartbeat, silence := params2.GetTimeout().GetProposerHeartbeat(), params2.GetTimeout().GetProposerSilence()
	activating := !params.Version.ProposerLivenessEnabled() && res.Version.ProposerLivenessEnabled()
	switch {
	case res.Version.FullCommitmentEnabled() && !activating:
		inForce := res.Timeout.TimeoutParamsOrDefaults()
		res.Timeout.ProposerHeartbeat, res.Timeout.ProposerSilence = inForce.ProposerHeartbeat, inForce.ProposerSilence
	case heartbeat != nil || silence != nil || activating:
		res.Timeout.ProposerHeartbeat, res.Timeout.ProposerSilence = 0, 0
	}
	if heartbeat != nil {
		res.Timeout.ProposerHeartbeat = *heartbeat
	}
	if silence != nil {
		res.Timeout.ProposerSilence = *silence
	}
	if params2.Abci != nil {
		res.ABCI.RecheckTx = params2.Abci.GetRecheckTx()
	}
	return res
}

func (params *ConsensusParams) ToProto() tmproto.ConsensusParams {
	pb := tmproto.ConsensusParams{
		Block: &tmproto.BlockParams{
			MaxBytes:         params.Block.MaxBytes,
			MaxGas:           params.Block.MaxGas,
			MaxWitnessBytes:  params.Block.MaxWitnessBytes,
			WitnessRetention: params.Block.WitnessRetention,
		},
		Evidence: &tmproto.EvidenceParams{
			MaxAgeNumBlocks: params.Evidence.MaxAgeNumBlocks,
			MaxAgeDuration:  params.Evidence.MaxAgeDuration,
			MaxBytes:        params.Evidence.MaxBytes,
		},
		Validator: params.Validator.ToProto(),
		Version: &tmproto.VersionParams{
			ConsensusVersion: tmproto.VersionParams_ConsensusVersion(params.Version.ConsensusVersion),
		},
		Synchrony: &tmproto.SynchronyParams{
			MessageDelay: &params.Synchrony.MessageDelay,
			Precision:    &params.Synchrony.Precision,
		},
		Timeout: &tmproto.TimeoutParams{
			Propose:      &params.Timeout.Propose,
			ProposeDelta: &params.Timeout.ProposeDelta,
			Vote:         &params.Timeout.Vote,
			VoteDelta:    &params.Timeout.VoteDelta,
		},
		Abci: &tmproto.ABCIParams{
			RecheckTx: params.ABCI.RecheckTx,
		},
	}
	// Left out while unset, so params of chains that never set them keep the
	// encoding they had before these fields existed.
	if params.Timeout.ProposerHeartbeat != 0 {
		pb.Timeout.ProposerHeartbeat = &params.Timeout.ProposerHeartbeat
	}
	if params.Timeout.ProposerSilence != 0 {
		pb.Timeout.ProposerSilence = &params.Timeout.ProposerSilence
	}
	return pb
}

// ConsensusParamsFromProto returns a ConsensusParams from a protobuf representation.
func ConsensusParamsFromProto(pbParams tmproto.ConsensusParams) ConsensusParams {

	c := ConsensusParams{}
	if pbParams.Block != nil {
		c.Block = BlockParams{
			MaxBytes:         pbParams.Block.MaxBytes,
			MaxGas:           pbParams.Block.MaxGas,
			MaxWitnessBytes:  pbParams.Block.MaxWitnessBytes,
			WitnessRetention: pbParams.Block.WitnessRetention,
		}
	}

	if pbParams.Evidence != nil {
		c.Evidence = EvidenceParams{
			MaxAgeNumBlocks: pbParams.Evidence.MaxAgeNumBlocks,
			MaxAgeDuration:  pbParams.Evidence.MaxAgeDuration,
			MaxBytes:        pbParams.Evidence.MaxBytes,
		}
	}

	if pbParams.Validator != nil {
		var threshold *uint64
		if n, ok := pbParams.Validator.XVotingPowerThreshold.(*tmproto.ValidatorParams_VotingPowerThreshold); ok && n != nil {
			val := n.VotingPowerThreshold
			threshold = &val
		}
		c.Validator = ValidatorParams{
			PubKeyTypes:          append([]string{}, pbParams.Validator.PubKeyTypes...),
			VotingPowerThreshold: threshold,
		}
	}

	if pbParams.Version != nil {
		c.Version = VersionParams{
			ConsensusVersion: int32(pbParams.Version.ConsensusVersion),
		}
	}

	if pbParams.Synchrony != nil {
		if pbParams.Synchrony.MessageDelay != nil {
			c.Synchrony.MessageDelay = *pbParams.Synchrony.GetMessageDelay()
		}
		if pbParams.Synchrony.Precision != nil {
			c.Synchrony.Precision = *pbParams.Synchrony.GetPrecision()
		}
	}

	if pbParams.Timeout != nil {
		if pbParams.Timeout.Propose != nil {
			c.Timeout.Propose = *pbParams.Timeout.GetPropose()
		}
		if pbParams.Timeout.ProposeDelta != nil {
			c.Timeout.ProposeDelta = *pbParams.Timeout.GetProposeDelta()
		}
		if pbParams.Timeout.Vote != nil {
			c.Timeout.Vote = *pbParams.Timeout.GetVote()
		}
		if pbParams.Timeout.VoteDelta != nil {
			c.Timeout.VoteDelta = *pbParams.Timeout.GetVoteDelta()
		}
		if pbParams.Timeout.ProposerHeartbeat != nil {
			c.Timeout.ProposerHeartbeat = *pbParams.Timeout.GetProposerHeartbeat()
		}
		if pbParams.Timeout.ProposerSilence != nil {
			c.Timeout.ProposerSilence = *pbParams.Timeout.GetProposerSilence()
		}
	}

	if pbParams.Abci != nil {
		c.ABCI.RecheckTx = pbParams.Abci.GetRecheckTx()
	}

	return c
}
