package types

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/rs/zerolog"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	cryptoenc "github.com/dashpay/tenderdash/crypto/encoding"
	"github.com/dashpay/tenderdash/crypto/merkle"
	"github.com/dashpay/tenderdash/dash/llmq"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmmath "github.com/dashpay/tenderdash/libs/math"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

const (
	// MaxTotalVotingPower - the maximum allowed total voting power.
	// It needs to be sufficiently small to, in all cases:
	// 1. prevent clipping in incrementProposerPriority()
	// 2. let (diff+diffMax-1) not overflow in IncrementProposerPriority()
	// (Proof of 1 is tricky, left to the reader).
	// It could be higher, but this is sufficiently large for our purposes,
	// and leaves room for defensive purposes.
	MaxTotalVotingPower = int64(math.MaxInt64) / 8

	DefaultDashVotingPower = int64(100)

	// PriorityWindowSizeFactor - is a constant that when multiplied with the
	// total voting power gives the maximum allowed distance between validator
	// priorities.
	PriorityWindowSizeFactor = 2
)

// ErrTotalVotingPowerOverflow is returned if the total voting power of the
// resulting validator set exceeds MaxTotalVotingPower.
var (
	ErrTotalVotingPowerOverflow = fmt.Errorf("total voting power of resulting valset exceeds max %d", MaxTotalVotingPower)
	ErrValidatorSetNilOrEmpty   = errors.New("validator set is nil or empty")
)

// ValidatorSet represent a set of *Validator at a given height.
//
// The validators can be fetched by address or index.
// The index is in order of .ProTxHash, so the indices are fixed for all
// rounds of a given blockchain height - ie. the validators are sorted by their
// .ProTxHash (ascending).
//
// NOTE: Not goroutine-safe.
// NOTE: All get/set to validators should copy the value for safety.
type ValidatorSet struct {
	// NOTE: persisted via reflect, must be exported.
	Validators         []*Validator `json:"validators"`
	proposerIndex      int32
	ThresholdPublicKey crypto.PubKey     `json:"threshold_public_key"`
	QuorumHash         crypto.QuorumHash `json:"quorum_hash"`
	QuorumType         btcjson.LLMQType  `json:"quorum_type"`
	HasPublicKeys      bool              `json:"has_public_keys"`
	// Threshold power, must equal to  ValidatorParams.voting_power_threshold
	VotingPowerThreshold uint64 `json:"threshold_power"`
}

// NewValidatorSet initializes a ValidatorSet by copying over the values from
// `valz`, a list of Validators. If valz is nil or empty, the new ValidatorSet
// will have an empty list of Validators.
//
// The addresses of validators in `valz` must be unique otherwise the function
// panics.
//
// Note the validator set size has an implied limit equal to that of the
// MaxVotesCount - commits by a validator set larger than this will fail
// validation.
func NewValidatorSet(valz []*Validator, newThresholdPublicKey crypto.PubKey, quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash, hasPublicKeys bool, validatorParams *ValidatorParams) *ValidatorSet {
	vals := &ValidatorSet{
		QuorumHash:    quorumHash,
		QuorumType:    quorumType,
		HasPublicKeys: hasPublicKeys,
	}
	if validatorParams != nil && validatorParams.VotingPowerThreshold != nil {
		vals.VotingPowerThreshold = *validatorParams.VotingPowerThreshold
	}
	err := vals.updateWithChangeSet(valz, false, newThresholdPublicKey, quorumHash)
	if err != nil {
		panic(fmt.Sprintf("Cannot create validator set: %v", err))
	}

	return vals
}

// NewValidatorSetCheckPublicKeys initializes a ValidatorSet the same way as NewValidatorSet does,
// but determines if the public keys are present.
func NewValidatorSetCheckPublicKeys(
	valz []*Validator,
	newThresholdPublicKey crypto.PubKey,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	params *ValidatorParams,
) *ValidatorSet {
	hasPublicKeys := (&ValidatorSet{Validators: valz}).HasCompletePublicKeys()
	return NewValidatorSet(valz, newThresholdPublicKey, quorumType, quorumHash, hasPublicKeys, params)
}

// NewEmptyValidatorSet initializes a ValidatorSet with no validators
func NewEmptyValidatorSet() *ValidatorSet {
	return NewValidatorSet(nil, nil, 0, nil, false, nil)
}

func (vals *ValidatorSet) ValidateBasic() error {
	if vals.IsNilOrEmpty() {
		return ErrValidatorSetNilOrEmpty
	}

	nVals, err := tmmath.SafeConvertInt32(int64(vals.Size()))
	if err != nil {
		return fmt.Errorf("failed to convert int to int32: %w", err)
	}

	if vals.proposerIndex >= nVals {
		return fmt.Errorf("validator set proposer index %d out of range, expected < %d", vals.proposerIndex, vals.Size())
	}

	for idx, val := range vals.Validators {
		if err := val.ValidateBasic(); err != nil {
			return fmt.Errorf("invalid validator #%d: %w", idx, err)
		}
		// We should only validate the public keys of validators if our local node is in the validator set
		if vals.HasPublicKeys {
			if err := val.ValidatePubKey(); err != nil {
				return fmt.Errorf("invalid validator pub key #%d: %w", idx, err)
			}
		}
	}

	if err := vals.ThresholdPublicKeyValid(); err != nil {
		return fmt.Errorf("thresholdPublicKey error: %w", err)
	}

	if err := vals.QuorumHashValid(); err != nil {
		return fmt.Errorf("quorumHash error: %w", err)
	}

	// Checked here rather than only in ValidatorSetFromProto because the light
	// client's HTTP provider builds a set with NewValidatorSet, bypassing the proto
	// path. An out-of-range type reaches tmmath.MustConvertUint8, which panics.
	if err := vals.QuorumType.Validate(); err != nil {
		return fmt.Errorf("quorumType error: %w", err)
	}

	if err := vals.Proposer().ValidateBasic(); err != nil {
		return fmt.Errorf("proposer failed validate basic, error: %w", err)
	}

	if vals.VotingPowerThreshold > math.MaxInt64 {
		return fmt.Errorf("voting power threshold %d is too large", vals.VotingPowerThreshold)
	}

	return vals.validateThreshold()
}

// HasCompletePublicKeys reports whether every validator carries a public-key
// share. HasPublicKeys cannot answer this for network data because it is a
// serialized, peer-controlled flag.
func (vals *ValidatorSet) HasCompletePublicKeys() bool {
	if vals.IsNilOrEmpty() {
		return false
	}
	for _, val := range vals.Validators {
		if val == nil || val.PubKey == nil || len(val.PubKey.Bytes()) == 0 {
			return false
		}
	}
	return true
}

// HasAnyPublicKeys reports whether at least one validator carries a public-key share.
func (vals *ValidatorSet) HasAnyPublicKeys() bool {
	if vals == nil {
		return false
	}
	for _, val := range vals.Validators {
		if val != nil && val.PubKey != nil && len(val.PubKey.Bytes()) > 0 {
			return true
		}
	}
	return false
}

// validateThreshold sanity-checks the quorum voting threshold against the total
// voting power.
//
// The threshold validated here is the live commit gate: QuorumVotingThresholdPower()
// feeds vote_set.go, where crossing it finalizes a block via the recovered BLS
// threshold signature. This method is a LOCAL validation gate (it does not affect
// consensus hashes), so it only constrains what a node accepts at startup/replay;
// it never forks a running chain.
//
// Decision logic:
//  1. Reject impossible thresholds (non-positive, or above total power).
//  2. If the operator explicitly set VotingPowerThreshold, trust it (the #1052
//     dev/single-node escape hatch); bounds are already checked.
//  3. Otherwise the threshold derives from the quorum type:
//     - recognized type: the set may not exceed the canonical member maximum, and
//     the threshold MUST match the canonical type definition.
//     - unknown/custom type: enforce the strict size-based 2/3 production floor,
//     since we have no canonical definition to trust.
func (vals *ValidatorSet) validateThreshold() error {
	threshold := vals.QuorumVotingThresholdPower()
	totalPower := vals.TotalVotingPower()
	strictFloor := vals.StrictVotingPowerFloor() // classic SBFT >2/3 bound, in power units

	switch {
	case totalPower <= 0 || threshold <= 0:
		return fmt.Errorf("invalid quorum: total voting power %d and threshold %d must both be > 0",
			totalPower, threshold)

	case threshold > totalPower:
		return fmt.Errorf("threshold %d exceeds total voting power %d", threshold, totalPower)

	case vals.VotingPowerThreshold > 0:
		// Explicit operator override (#1052), recorded on-chain. Bounds already
		// checked above; the operator owns any reduced safety margin.
		return nil

	default:
		typeMembers, typeThreshold, err := llmq.QuorumParams(vals.QuorumType)
		if err != nil {
			// Unknown/custom type: no canonical definition, enforce the strict production floor.
			return vals.validateStrictFloor(threshold, totalPower, strictFloor)
		}
		// A quorum may be under-subscribed (fewer members than the type's max) — that
		// only raises the threshold ratio, so it stays safe. Reject only sets LARGER
		// than the canonical max, which would lower the live commit gate below 2/3.
		if vals.Size() > typeMembers {
			return fmt.Errorf("validator set has %d members, exceeding quorum type %q maximum of %d",
				vals.Size(), vals.QuorumType.Name(), typeMembers)
		}
		// Recognized type: trust its canonical threshold definition; dev/test types
		// (e.g. DEVNET_PLATFORM 8/12) may legitimately sit at or below 2/3.
		//
		// With the threshold derived from the type (param unset), threshold always
		// equals want, so this guard is defense-in-depth: it protects future callers
		// that set QuorumVotingThresholdPower() independently of the type definition.
		if want := int64(typeThreshold) * DefaultDashVotingPower; threshold != want {
			return fmt.Errorf("threshold %d does not match quorum type %q canonical threshold %d",
				threshold, vals.QuorumType.Name(), want)
		}
		return nil
	}
}

// validateStrictFloor enforces the size-based 2/3 production floor for quorum
// types whose canonical definition is unknown.
func (vals *ValidatorSet) validateStrictFloor(threshold, totalPower, strictFloor int64) error {
	switch len(vals.Validators) {
	case 1, 2:
		// For 1 or 2 validators, the threshold MUST equal the total voting power.
		if totalPower != threshold {
			return fmt.Errorf("with 1 or 2 validators, quorum voting power %d must be equal to threshold %d", totalPower, threshold)
		}
	case 3:
		// For 3 validators, the threshold MUST be at least 2/3 of the total voting power.
		if threshold < totalPower*2/3 {
			return fmt.Errorf("voting threshold %d is less than 2/3 of quorum voting power %d for %d-member quorum",
				threshold, totalPower, len(vals.Validators))
		}
	default:
		// For more than 3 validators, the threshold MUST be at least 2/3 + 1 of the total voting power.
		if threshold < strictFloor {
			return fmt.Errorf("voting threshold %d of quorum with power %d MUST be at least 2/3*%d+1 = %d",
				threshold, totalPower, totalPower, strictFloor)
		}
	}
	return nil
}

func (vals *ValidatorSet) Equals(other *ValidatorSet) bool {
	if vals == nil && other == nil {
		return true
	}
	if vals == nil || other == nil {
		return false
	}
	if !vals.ThresholdPublicKey.Equals(other.ThresholdPublicKey) {
		return false
	}
	if !bytes.Equal(vals.QuorumHash, other.QuorumHash) {
		return false
	}
	if vals.QuorumType != other.QuorumType {
		return false
	}
	if vals.VotingPowerThreshold != other.VotingPowerThreshold {
		return false
	}
	if len(vals.Validators) != len(other.Validators) {
		return false
	}
	for i, val := range vals.Validators {
		if !bytes.Equal(val.Bytes(), other.Validators[i].Bytes()) {
			return false
		}
	}
	return true
}

// IsNilOrEmpty returns true if validator set is nil or empty.
func (vals *ValidatorSet) IsNilOrEmpty() bool {
	return vals == nil || len(vals.Validators) == 0
}

// ThresholdPublicKeyValid returns true if threshold public key is valid.
func (vals *ValidatorSet) ThresholdPublicKeyValid() error {
	return vals.thresholdPublicKeyValid(vals.HasPublicKeys)
}

// ValidatePublicKeys validates every share and reconstructs the threshold key.
// It is independent of HasPublicKeys so callers can validate network data before
// trusting that serialized availability flag.
func (vals *ValidatorSet) ValidatePublicKeys() error {
	if vals.IsNilOrEmpty() {
		return ErrValidatorSetNilOrEmpty
	}
	for idx, val := range vals.Validators {
		if val == nil {
			return fmt.Errorf("invalid validator pub key #%d: validator is nil", idx)
		}
		if err := val.ValidatePubKey(); err != nil {
			return fmt.Errorf("invalid validator pub key #%d: %w", idx, err)
		}
	}
	return vals.thresholdPublicKeyValid(true)
}

func (vals *ValidatorSet) thresholdPublicKeyValid(hasPublicKeys bool) error {
	if vals.ThresholdPublicKey == nil {
		return errors.New("threshold public key is not set")
	}
	if len(vals.ThresholdPublicKey.Bytes()) != bls12381.PubKeySize {
		return errors.New("threshold public key is wrong size")
	}
	if len(vals.Validators) == 1 && hasPublicKeys {
		if vals.Validators[0].PubKey == nil {
			return errors.New("validator public key is not set")
		}
		if !vals.Validators[0].PubKey.Equals(vals.ThresholdPublicKey) {
			return errors.New("incorrect threshold public key")
		}
	} else if len(vals.Validators) > 1 && hasPublicKeys {
		// if we have validators and our node is in the validator set then verify the recovered threshold public key
		recoveredThresholdPublicKey, err := bls12381.RecoverThresholdPublicKeyFromPublicKeys(
			vals.GetPublicKeys(),
			vals.GetProTxHashesAsByteArrays(),
		)
		if err != nil {
			return err
		} else if !recoveredThresholdPublicKey.Equals(vals.ThresholdPublicKey) {
			return fmt.Errorf(
				"incorrect recovered threshold public key recovered %s expected %s keys %v proTxHashes %v",
				recoveredThresholdPublicKey.String(),
				vals.ThresholdPublicKey.String(),
				vals.GetPublicKeys(),
				vals.GetProTxHashesAsByteArrays(),
			)
		}
	}
	return nil
}

// QuorumHashValid returns true if quorum hash is valid.
func (vals *ValidatorSet) QuorumHashValid() error {
	if vals.QuorumHash == nil {
		return errors.New("quorum hash is not set")
	}
	if len(vals.QuorumHash.Bytes()) != crypto.DefaultHashSize {
		return errors.New("quorum hash is wrong size")
	}
	return nil
}

// Proposer returns the proposer of the validator set.
//
// Panics on empty validator set.
func (vals *ValidatorSet) Proposer() *Validator {
	if vals.IsNilOrEmpty() {
		panic("empty validator set")
	}
	return vals.GetByIndex(vals.proposerIndex)
}

// SetProposer sets the proposer of the validator set.
func (vals *ValidatorSet) SetProposer(newProposer ProTxHash) error {
	idx, _ := vals.GetByProTxHash(newProposer)
	if idx < 0 {
		return fmt.Errorf("proposer %X not found in validator set", newProposer)
	}

	vals.proposerIndex = idx
	return nil
}

// increaseProposerIndex increments the proposer index by `times`, wrapping around if necessary.
// It also supports negative `times` to decrement the index.
func (vals *ValidatorSet) IncProposerIndex(times int64) {
	newIndex := int64(vals.proposerIndex) + times
	nVals := int64(vals.Size())

	for newIndex < 0 {
		newIndex += nVals
	}

	idx, err := tmmath.SafeConvertInt32(newIndex % nVals)
	if err != nil {
		panic(fmt.Errorf("failed to convert int64 to int32: %w", err))
	}
	vals.proposerIndex = idx
}

// Makes a copy of the validator list.
func validatorListCopy(valsList []*Validator) []*Validator {
	if len(valsList) == 0 {
		return nil
	}
	valsCopy := make([]*Validator, len(valsList))
	for i, val := range valsList {
		valsCopy[i] = val.Copy()
	}
	return valsCopy
}

// Copy each validator into a new ValidatorSet.
func (vals *ValidatorSet) Copy() *ValidatorSet {
	if vals == nil {
		return nil
	}
	valset := &ValidatorSet{
		Validators:           validatorListCopy(vals.Validators),
		ThresholdPublicKey:   vals.ThresholdPublicKey,
		QuorumHash:           vals.QuorumHash,
		QuorumType:           vals.QuorumType,
		HasPublicKeys:        vals.HasPublicKeys,
		VotingPowerThreshold: vals.VotingPowerThreshold,
		proposerIndex:        vals.proposerIndex,
	}

	return valset
}

// HasProTxHash returns true if proTxHash given is in the validator set, false -
// otherwise.
func (vals *ValidatorSet) HasProTxHash(proTxHash crypto.ProTxHash) bool {
	if vals == nil {
		return false
	}
	if len(proTxHash) == 0 {
		return false
	}
	for _, val := range vals.Validators {
		if bytes.Equal(val.ProTxHash, proTxHash) {
			return true
		}
	}
	return false
}

// GetByProTxHash returns an index of the validator with protxhash and validator
// itself (copy) if found. Otherwise, -1 and nil are returned.
func (vals *ValidatorSet) GetByProTxHash(proTxHash []byte) (index int32, val *Validator) {
	if vals == nil {
		return -1, nil
	}
	for idx, val := range vals.Validators {
		if bytes.Equal(val.ProTxHash, proTxHash) {
			index, err := tmmath.SafeConvertInt32(int64(idx))
			if err != nil {
				panic(fmt.Errorf("failed to convert int to int32: %w", err))
			}
			return index, val.Copy()
		}
	}
	return -1, nil
}

// GetByIndex returns the validator's address and validator itself (copy) by
// index.
// It returns nil if the receiver is nil, or if index is less than 0 or greater
// or equal to len(ValidatorSet.Validators).
func (vals *ValidatorSet) GetByIndex(index int32) *Validator {
	if vals == nil || index < 0 || int(index) >= len(vals.Validators) {
		return nil
	}
	return vals.Validators[index].Copy()
}

// GetProTxHashes returns the all validator proTxHashes
func (vals *ValidatorSet) GetProTxHashes() []crypto.ProTxHash {
	if vals == nil {
		return nil
	}
	proTxHashes := make([]crypto.ProTxHash, len(vals.Validators))
	for i, val := range vals.Validators {
		proTxHashes[i] = val.ProTxHash
	}
	return proTxHashes
}

// GetProTxHashesAsByteArrays returns the all validator proTxHashes as byte arrays for convenience
func (vals *ValidatorSet) GetProTxHashesAsByteArrays() [][]byte {
	if vals == nil {
		return nil
	}
	proTxHashes := make([][]byte, len(vals.Validators))
	for i, val := range vals.Validators {
		proTxHashes[i] = val.ProTxHash
	}
	return proTxHashes
}

// GetPublicKeys returns the all validator publicKeys
func (vals *ValidatorSet) GetPublicKeys() []crypto.PubKey {
	if vals == nil {
		return nil
	}
	publicKeys := make([]crypto.PubKey, len(vals.Validators))
	for i, val := range vals.Validators {
		publicKeys[i] = val.PubKey
	}
	return publicKeys
}

// GetProTxHashesOrdered returns the all validator proTxHashes in order
func (vals *ValidatorSet) GetProTxHashesOrdered() []crypto.ProTxHash {
	if vals == nil {
		return nil
	}
	proTxHashes := make([]crypto.ProTxHash, len(vals.Validators))
	for i, val := range vals.Validators {
		proTxHashes[i] = val.ProTxHash
	}
	sort.Sort(crypto.SortProTxHash(proTxHashes))
	return proTxHashes
}

// Size returns the length of the validator set.
// Returns 0 if vals is nil.
func (vals *ValidatorSet) Size() int {
	if vals == nil {
		return 0
	}
	return len(vals.Validators)
}

// TotalVotingPower returns the sum of the voting powers of all validators.
// It recomputes the total voting power if required.
func (vals *ValidatorSet) TotalVotingPower() int64 {
	return int64(vals.Size()) * DefaultDashVotingPower
}

// QuorumVotingPower returns the voting power of the quorum if all the members existed.
func (vals *ValidatorSet) QuorumVotingPower() int64 {
	return int64(vals.QuorumTypeMemberCount()) * DefaultDashVotingPower
}

// QuorumVotingThresholdPower returns the threshold power of the voting power of the quorum if all the members existed.
// Voting is considered successful when voting power is at or above this threshold.
//
// NOTE: this honors the configurable VotingPowerThreshold override, which can be
// set below the strict 2/3+1 BFT floor (see BelowStrictThreshold). For the fixed
// power required to recover a threshold signature, use
// QuorumTypeThresholdVotingPower instead.
func (vals *ValidatorSet) QuorumVotingThresholdPower() int64 {
	if thresholdPower := vals.VotingPowerThreshold; thresholdPower > 0 {
		if thresholdPower > math.MaxInt64 {
			// this should never happen
			panic(fmt.Sprintf("threshold power %d is too large", thresholdPower))
		}
		return int64(thresholdPower)
	}

	return vals.QuorumTypeThresholdVotingPower()
}

// QuorumTypeThresholdVotingPower returns the fixed, LLMQ-type-derived threshold
// voting power required to recover a valid threshold (BLS/DKG) signature.
//
// Unlike QuorumVotingThresholdPower it deliberately ignores the configurable
// VotingPowerThreshold override: the number of consistent signature shares
// needed to recover is a property of the DKG that produced the quorum keys and
// cannot be lowered by configuration. The value is quorum-type-dependent (see
// dash/llmq/llmq.go): production Platform types are >= 60% (e.g.
// LLMQType_100_67 at 67%, LLMQType_DEVNET_PLATFORM at 67%), while some
// devnet/test types may be as low as 50% (e.g. LLMQType_DEVNET,
// LLMQType_TEST_DIP0024, LLMQType_DEVNET_DIP0024).
func (vals *ValidatorSet) QuorumTypeThresholdVotingPower() int64 {
	return int64(vals.QuorumTypeThresholdCount()) * DefaultDashVotingPower
}

// StrictVotingPowerFloor returns the strict 2/3+1 BFT safety bound, in voting-power units.
func (vals *ValidatorSet) StrictVotingPowerFloor() int64 {
	return (vals.TotalVotingPower()*2)/3 + 1
}

// BelowStrictThreshold reports whether the quorum voting threshold is below the strict 2/3+1 BFT safety bound.
func (vals *ValidatorSet) BelowStrictThreshold() bool {
	return vals.QuorumVotingThresholdPower() < vals.StrictVotingPowerFloor()
}

// QuorumTypeMemberCount returns a number of validators for a quorum by a type
func (vals *ValidatorSet) QuorumTypeMemberCount() int {
	size, _, err := llmq.QuorumParams(vals.QuorumType)
	if err != nil {
		return len(vals.Validators)
	}
	return size
}

// QuorumTypeThresholdCount returns a threshold number for a quorum by a type
func (vals *ValidatorSet) QuorumTypeThresholdCount() int {
	_, threshold, err := llmq.QuorumParams(vals.QuorumType)
	if err != nil {
		return len(vals.Validators)*2/3 + 1
	}
	return threshold
}

// Hash returns the Quorum Hash.
func (vals *ValidatorSet) Hash() tmbytes.HexBytes {
	if vals == nil || vals.QuorumHash == nil || vals.ThresholdPublicKey == nil {
		return []byte(nil)
	}
	bzs := make([][]byte, 2)
	bzs[0] = vals.ThresholdPublicKey.Bytes()
	bzs[1] = vals.QuorumHash
	return merkle.HashFromByteSlices(bzs)
}

// Iterate will run the given function over the set.
func (vals *ValidatorSet) Iterate(fn func(index int, val *Validator) bool) {
	if vals == nil {
		return
	}
	for i, val := range vals.Validators {
		stop := fn(i, val.Copy())
		if stop {
			break
		}
	}
}

// Checks changes against duplicates, splits the changes in updates and
// removals, sorts them by address.
//
// Returns:
// updates, removals - the sorted lists of updates and removals
// err - non-nil if duplicate entries or entries with negative voting power are seen
//
// No changes are made to 'origChanges'.
func processChanges(origChanges []*Validator) (updates, removals []*Validator, err error) {
	// Make a deep copy of the changes and sort by proTxHash.
	changes := validatorListCopy(origChanges)
	sort.Sort(ValidatorsByProTxHashes(changes))

	removals = make([]*Validator, 0, len(changes))
	updates = make([]*Validator, 0, len(changes))
	var prevProTxHash []byte

	// Scan changes by proTxHash and append valid validators to updates or removals lists.
	for _, valUpdate := range changes {
		if bytes.Equal(valUpdate.ProTxHash, prevProTxHash) {
			err = fmt.Errorf("duplicate entry %v in %v", valUpdate, changes)
			return nil, nil, err
		}

		switch {
		case valUpdate.VotingPower < 0:
			err = fmt.Errorf("voting power can't be negative: %d", valUpdate.VotingPower)
			return nil, nil, err
		case valUpdate.VotingPower > MaxTotalVotingPower:
			err = fmt.Errorf("to prevent clipping/overflow, voting power can't be higher than %d, got %d",
				MaxTotalVotingPower, valUpdate.VotingPower)
			return nil, nil, err
		case valUpdate.VotingPower == 0:
			removals = append(removals, valUpdate)
		default:
			updates = append(updates, valUpdate)
		}

		prevProTxHash = valUpdate.ProTxHash
	}

	return updates, removals, err
}

// verifyUpdates verifies a list of updates against a validator set, making sure the allowed
// total voting power would not be exceeded if these updates would be applied to the set.
//
// Inputs:
// updates - a list of proper validator changes, i.e. they have been verified by processChanges for duplicates
//
//	and invalid values.
//
// vals - the original validator set. Note that vals is NOT modified by this function.
// removedPower - the total voting power that will be removed after the updates are verified and applied.
//
// Returns:
// tvpAfterUpdatesBeforeRemovals -  the new total voting power if these updates would be applied without the removals.
//
//	Note that this will be < 2 * MaxTotalVotingPower in case high power validators are removed and
//	validators are added/ updated with high power values.
//
// err - non-nil if the maximum allowed total voting power would be exceeded
func verifyUpdates(
	updates []*Validator,
	vals *ValidatorSet,
	removedPower int64,
) (tvpAfterUpdatesBeforeRemovals int64, err error) {

	delta := func(update *Validator, vals *ValidatorSet) int64 {
		_, val := vals.GetByProTxHash(update.ProTxHash)
		if val != nil {
			return update.VotingPower - val.VotingPower
		}
		return update.VotingPower
	}

	for _, val := range updates {
		if val.VotingPower != 0 && val.VotingPower != 100 {
			return 0, fmt.Errorf("voting power of a node can only be 0 or 100")
		}
	}

	updatesCopy := validatorListCopy(updates)
	sort.Slice(updatesCopy, func(i, j int) bool {
		return delta(updatesCopy[i], vals) < delta(updatesCopy[j], vals)
	})

	tvpAfterRemovals := vals.TotalVotingPower() - removedPower
	for _, upd := range updatesCopy {
		tvpAfterRemovals += delta(upd, vals)
		if tvpAfterRemovals > MaxTotalVotingPower {
			return 0, ErrTotalVotingPowerOverflow
		}
	}
	return tvpAfterRemovals + removedPower, nil
}

func numNewValidators(updates []*Validator, vals *ValidatorSet) int {
	numNewValidators := 0
	for _, valUpdate := range updates {
		if !vals.HasProTxHash(valUpdate.ProTxHash) {
			numNewValidators++
		}
	}
	return numNewValidators
}

// Merges the vals' validator list with the updates list.
// Updates replace matching validators, optionally retaining an omitted public-key share.
// Expects updates to be a list of updates sorted by proTxHash with no duplicates or errors,
// must have been validated with verifyUpdates() and priorities computed with computeNewPriorities().
func (vals *ValidatorSet) applyUpdates(updates []*Validator, keepOmittedPublicKeys bool) {
	existing := vals.Validators
	sort.Sort(ValidatorsByProTxHashes(existing))

	merged := make([]*Validator, len(existing)+len(updates))
	i := 0

	for len(existing) > 0 && len(updates) > 0 {
		if bytes.Compare(existing[0].ProTxHash, updates[0].ProTxHash) < 0 { // unchanged validator
			merged[i] = existing[0]
			existing = existing[1:]
		} else {
			// Apply add or update.
			merged[i] = updates[0]
			if bytes.Equal(existing[0].ProTxHash, updates[0].ProTxHash) {
				if keepOmittedPublicKeys && merged[i].PubKey == nil && existing[0].ValidatePubKey() == nil {
					merged[i].PubKey = existing[0].PubKey
				}
				// Validator is present in both, advance existing.
				existing = existing[1:]
			}
			updates = updates[1:]
		}
		i++
	}

	// Add the elements which are left.
	for j := 0; j < len(existing); j++ {
		merged[i] = existing[j]
		i++
	}
	// OR add updates which are left.
	for j := 0; j < len(updates); j++ {
		merged[i] = updates[j]
		i++
	}

	vals.Validators = merged[:i]
}

// Checks that the validators to be removed are part of the validator set.
// No changes are made to the validator set 'vals'.
func verifyRemovals(deletes []*Validator, vals *ValidatorSet) (votingPower int64, err error) {
	removedVotingPower := int64(0)
	for _, valUpdate := range deletes {
		proTxHash := valUpdate.ProTxHash
		_, val := vals.GetByProTxHash(proTxHash)
		if val == nil {
			return removedVotingPower, fmt.Errorf("failed to find validator %X to remove", proTxHash)
		}
		removedVotingPower += val.VotingPower
	}
	if len(deletes) > len(vals.Validators) {
		panic("more deletes than validators")
	}
	return removedVotingPower, nil
}

// Removes the validators specified in 'deletes' from validator set 'vals'.
// Should not fail as verification has been done before.
// Expects vals to be sorted by address (done by applyUpdates).
func (vals *ValidatorSet) applyRemovals(deletes []*Validator) {
	existing := vals.Validators

	merged := make([]*Validator, len(existing)-len(deletes))
	i := 0

	// Loop over deletes until we removed all of them.
	for len(deletes) > 0 {
		if bytes.Equal(existing[0].ProTxHash, deletes[0].ProTxHash) {
			deletes = deletes[1:]
		} else { // Leave it in the resulting slice.
			merged[i] = existing[0]
			i++
		}
		existing = existing[1:]
	}

	// Add the elements which are left.
	for j := 0; j < len(existing); j++ {
		merged[i] = existing[j]
		i++
	}

	vals.Validators = merged[:i]
}

// Main function used by UpdateWithChangeSet() and NewValidatorSet().
// If 'allowDeletes' is false then delete operations (identified by validators with voting power 0)
// are not allowed and will trigger an error if present in 'changes'.
// The 'allowDeletes' flag is set to false by NewValidatorSet() and to true by UpdateWithChangeSet().
func (vals *ValidatorSet) updateWithChangeSet(changes []*Validator, allowDeletes bool,
	newThresholdPublicKey crypto.PubKey, newQuorumHash crypto.QuorumHash) error {
	if len(changes) == 0 {
		return nil
	}

	if newThresholdPublicKey == nil {
		return errors.New("the new threshold public key can not be nil")
	}

	if newQuorumHash == nil {
		return errors.New("the new quorum hash can not be nil")
	}

	// Check for duplicates within changes, split in 'updates' and 'deletes' lists (sorted).
	updates, deletes, err := processChanges(changes)
	if err != nil {
		return err
	}

	if !allowDeletes && len(deletes) != 0 {
		return fmt.Errorf("cannot process validators with voting power 0: %v", deletes)
	}

	// Check that the resulting set will not be empty.
	if numNewValidators(updates, vals) == 0 && len(vals.Validators) == len(deletes) {
		return errors.New("applying the validator changes would result in empty set")
	}

	// Verify that applying the 'deletes' against 'vals' will not result in error.
	// Get the voting power that is going to be removed.
	removedVotingPower, err := verifyRemovals(deletes, vals)
	if err != nil {
		return err
	}

	// Verify that applying the 'updates' against 'vals' will not result in error.
	// Get the updated total voting power before removal. Note that this is < 2 * MaxTotalVotingPower
	_, err = verifyUpdates(updates, vals, removedVotingPower)
	if err != nil {
		return err
	}
	// Apply updates and removals.
	keepOmittedPublicKeys := vals.HasPublicKeys && bytes.Equal(vals.QuorumHash, newQuorumHash) &&
		vals.ThresholdPublicKey != nil && vals.ThresholdPublicKey.Equals(newThresholdPublicKey)
	vals.applyUpdates(updates, keepOmittedPublicKeys)
	vals.applyRemovals(deletes)

	sort.Sort(ValidatorsByProTxHashes(vals.Validators))

	vals.ThresholdPublicKey = newThresholdPublicKey
	vals.QuorumHash = newQuorumHash

	return nil
}

// UpdateWithChangeSet attempts to update the validator set with 'changes'.
// It performs the following steps:
//   - validates the changes making sure there are no duplicates and splits them in updates and deletes
//   - verifies that applying the changes will not result in errors
//   - computes the total voting power BEFORE removals to ensure that in the next steps the priorities
//     across old and newly added validators are fair
//   - computes the priorities of new validators against the final set
//   - applies the updates against the validator set
//   - applies the removals against the validator set
//   - performs scaling and centering of priority values
//
// If an error is detected during verification steps, it is returned and the validator set
// is not changed. An empty change set leaves the validator set unchanged.
func (vals *ValidatorSet) UpdateWithChangeSet(
	changes []*Validator,
	newThresholdPublicKey crypto.PubKey,
	newQuorumHash crypto.QuorumHash,
) error {
	if len(changes) == 0 {
		return nil
	}
	if err := vals.updateWithChangeSet(changes, true, newThresholdPublicKey, newQuorumHash); err != nil {
		return err
	}
	vals.HasPublicKeys = vals.HasCompletePublicKeys()
	return nil
}

// VerifyCommit verifies +2/3 of the set had signed the given commit.
//
// It checks all the signatures! While it's safe to exit as soon as we have
// 2/3+ signatures, doing so would impact incentivization logic in the ABCI
// application that depends on the LastCommitInfo sent in BeginBlock, which
// includes which validators signed. For instance, Gaia incentivizes proposers
// with a bonus for including more than +2/3 of the signatures.
func (vals *ValidatorSet) VerifyCommit(chainID string, blockID BlockID,
	height int64, commit *Commit) error {
	return vals.verifyCommit(chainID, blockID, height, commit, nil)
}

// VerifyCommitWithBudget verifies a commit while charging each signature
// verification to budget.
func (vals *ValidatorSet) VerifyCommitWithBudget(
	chainID string,
	blockID BlockID,
	height int64,
	commit *Commit,
	budget VerificationBudget,
) error {
	return vals.verifyCommit(chainID, blockID, height, commit, budget)
}

// VerifyCommitUnlessVerified verifies commit exactly as VerifyCommit does,
// unless verified carries proof of that very verification: the same chain,
// height, block ID, quorum and threshold key, and a commit whose signed content
// and signatures are unchanged. It reports whether the verification was
// skipped.
//
// Anything verified's proof does not cover — including the zero
// VerifiedCommit, the only proof-less value code outside this package can
// hold — falls through to VerifyCommit's own check and reports its errors
// unchanged, so callers can keep telling a forged commit from an honest
// disagreement by the error's type.
//
// commit is what is verified. The commit verified holds is never consulted.
func (vals *ValidatorSet) VerifyCommitUnlessVerified(
	chainID string,
	blockID BlockID,
	height int64,
	commit *Commit,
	verified VerifiedCommit,
) (skipped bool, err error) {
	if verified.proof.checkMatches(chainID, vals, blockID, height, commit) == nil {
		return true, nil
	}
	return false, vals.verifyCommit(chainID, blockID, height, commit, nil)
}

func (vals *ValidatorSet) verifyCommit(
	chainID string,
	blockID BlockID,
	height int64,
	commit *Commit,
	budget VerificationBudget,
) error {
	_, _, err := vals.verifyCommitReportingSigns(chainID, blockID, height, commit, budget)
	return err
}

// verifyCommitReportingSigns verifies commit and, on success, reports the
// signing data that was checked and the signatures it was checked against, so
// a caller can later establish that a commit still holds what this
// verification covered without repeating it.
func (vals *ValidatorSet) verifyCommitReportingSigns(
	chainID string,
	blockID BlockID,
	height int64,
	commit *Commit,
	budget VerificationBudget,
) (QuorumSignData, QuorumSigns, error) {
	quorumSigns, err := vals.commitSignData(chainID, blockID, height, commit)
	if err != nil {
		return QuorumSignData{}, QuorumSigns{}, err
	}
	signs := NewQuorumSignsFromCommit(commit)
	if budget != nil {
		err = quorumSigns.VerifyWithBudget(vals.ThresholdPublicKey, signs, budget)
	} else {
		err = quorumSigns.Verify(vals.ThresholdPublicKey, signs)
	}
	if err != nil {
		if errors.Is(err, ErrVerificationBudgetExhausted) {
			return QuorumSignData{}, QuorumSigns{}, err
		}
		// A vote-extension count mismatch is an application/version disagreement an
		// honest peer can produce (it stores and relays a commit whose extension
		// configuration differs from ours), not forgery. Surface it untyped so the
		// caller does not evict the sender for it.
		var countMismatch ErrVoteExtensionCountMismatch
		if errors.As(err, &countMismatch) {
			return QuorumSignData{}, QuorumSigns{}, err
		}
		// Otherwise the threshold signature itself is forged: a node stores a commit
		// only after it verifies, so no honest peer relays one with a bad signature.
		// Typed so the caller can evict the sender.
		return QuorumSignData{}, QuorumSigns{}, ErrInvalidCommitSignature{
			QuorumType:         vals.QuorumType,
			QuorumHash:         vals.QuorumHash,
			ThresholdPublicKey: vals.ThresholdPublicKey,
			Err:                err,
		}
	}
	return quorumSigns, signs, nil
}

// commitSignData runs every check verifyCommit makes before it touches a
// signature and returns the signing data the signatures are verified against.
// A commitProof re-runs it on the commit it is offered, so the two
// cannot come to disagree about what those checks are.
func (vals *ValidatorSet) commitSignData(
	chainID string,
	blockID BlockID,
	height int64,
	commit *Commit,
) (QuorumSignData, error) {
	// Validate Height and BlockID.
	if height != commit.Height {
		return QuorumSignData{}, NewErrInvalidCommitHeight(height, commit.Height)
	}
	if !blockID.Equals(commit.BlockID) {
		return QuorumSignData{}, fmt.Errorf("invalid commit -- wrong block ID: want %v, got %v",
			blockID, commit.BlockID)
	}

	canonVote, err := commit.GetCanonicalVote()
	if err != nil {
		return QuorumSignData{}, err
	}
	quorumSigns, err := makeVerifyQuorumSigns(chainID, vals.QuorumType, vals.QuorumHash, canonVote.ToProto())
	if err != nil {
		return QuorumSignData{}, err
	}
	if !vals.QuorumHash.Equal(commit.QuorumHash) {
		return QuorumSignData{}, ErrInvalidCommitQuorumHash{Expected: vals.QuorumHash, Actual: commit.QuorumHash}
	}
	return quorumSigns, nil
}

//-----------------

// IsErrNotEnoughVotingPowerSigned returns true if err is
// ErrNotEnoughVotingPowerSigned.
func IsErrNotEnoughVotingPowerSigned(err error) bool {
	return errors.As(err, &ErrNotEnoughVotingPowerSigned{})
}

// ErrNotEnoughVotingPowerSigned is returned when not enough validators signed
// a commit.
type ErrNotEnoughVotingPowerSigned struct {
	Got    int64
	Needed int64
}

func (e ErrNotEnoughVotingPowerSigned) Error() string {
	return fmt.Sprintf("invalid commit -- insufficient voting power: got %d, needed more than %d", e.Got, e.Needed)
}

// ErrInvalidCommitSignature is returned when a commit's threshold signature does
// not verify against the validator set's threshold public key.
//
// It marks the one commit failure that is unambiguous misbehavior: a node stores
// a commit only after it verifies, so no honest peer can relay one whose threshold
// signature is invalid. Callers match it with errors.As to evict the sender.
// Failures that an honest peer CAN produce — a commit for a block we do not have,
// a quorum-hash disagreement, a stale height — deliberately do not carry this type.
type ErrInvalidCommitSignature struct {
	QuorumType         btcjson.LLMQType
	QuorumHash         crypto.QuorumHash
	ThresholdPublicKey crypto.PubKey
	Err                error
}

func (e ErrInvalidCommitSignature) Error() string {
	return fmt.Sprintf("invalid commit signatures for quorum(type=%v, hash=%X), thresholdPubKey=%X: %v",
		e.QuorumType, e.QuorumHash, e.ThresholdPublicKey, e.Err)
}

func (e ErrInvalidCommitSignature) Unwrap() error { return e.Err }

// ErrInvalidCommitQuorumHash is returned when a commit names a quorum other than
// the one this node's validator set uses. A peer that has already rotated, or
// that has not yet, produces this without misbehaving, so the sender must not be
// evicted for it.
type ErrInvalidCommitQuorumHash struct {
	Expected crypto.QuorumHash
	Actual   crypto.QuorumHash
}

func (e ErrInvalidCommitQuorumHash) Error() string {
	return fmt.Sprintf("invalid commit -- wrong quorum hash: validator set uses %X, commit has %X",
		e.Expected, e.Actual)
}

func (vals *ValidatorSet) ABCIEquivalentValidatorUpdates() *abci.ValidatorSetUpdate {
	var valUpdates []abci.ValidatorUpdate
	for i := 0; i < len(vals.Validators); i++ {
		valUpdate := TM2PB.NewValidatorUpdate(vals.Validators[i].PubKey, DefaultDashVotingPower,
			vals.Validators[i].ProTxHash, vals.Validators[i].NodeAddress.String())
		valUpdates = append(valUpdates, valUpdate)
	}
	abciThresholdPublicKey := cryptoenc.MustPubKeyToProto(vals.ThresholdPublicKey)
	return &abci.ValidatorSetUpdate{
		ValidatorUpdates:   valUpdates,
		ThresholdPublicKey: abciThresholdPublicKey,
		QuorumHash:         vals.QuorumHash,
	}
}

//----------------

// String returns a string representation of ValidatorSet.
//
// See StringIndented.
func (vals *ValidatorSet) String() string {
	return vals.StringIndented("")
}

// StringIndented returns an intended String.
//
// See Validator#String.
func (vals *ValidatorSet) StringIndented(indent string) string {
	if vals == nil {
		return "nil-ValidatorSet"
	}
	var valStrings []string
	vals.Iterate(func(_index int, val *Validator) bool {
		valStrings = append(valStrings, val.String())
		return false
	})

	return fmt.Sprintf(`ValidatorSet{
%s  QuorumHash: %v
%s  Validators:
%s    %v
%s}`,
		indent, vals.QuorumHash.String(),
		indent,
		indent, strings.Join(valStrings, "\n"+indent+"    "),
		indent)

}

// BasicInfoString returns a string representation of ValidatorSet without power and priority.
//
// See StringIndented.
func (vals *ValidatorSet) BasicInfoString() string {
	return vals.StringIndentedBasic("")
}

func (vals *ValidatorSet) StringIndentedBasic(indent string) string {
	if vals == nil {
		return "nil-ValidatorSet"
	}
	var valStrings []string
	vals.Iterate(func(_index int, val *Validator) bool {
		valStrings = append(valStrings, val.ShortStringBasic())
		return false
	})
	return fmt.Sprintf(`ValidatorSet{
%s  QuorumHash: %v
%s  Validators:
%s    %v
%s}`,
		indent, vals.QuorumHash.String(),
		indent,
		indent, strings.Join(valStrings, "\n"+indent+"    "),
		indent)

}

// MarshalZerologObject implements zerolog.LogObjectMarshaler
func (vals *ValidatorSet) MarshalZerologObject(e *zerolog.Event) {
	if vals == nil {
		return
	}
	e.Str("quorum_hash", vals.QuorumHash.ShortString())
	validators := zerolog.Arr()
	for _, item := range vals.Validators {
		validators.Object(item)
	}
	e.Array("validators", validators)
}

//-------------------------------------

// ValidatorsByAddress implements sort.Interface for []*Validator based on
// the Address field.
type ValidatorsByProTxHashes []*Validator

func (valz ValidatorsByProTxHashes) Len() int { return len(valz) }

func (valz ValidatorsByProTxHashes) Less(i, j int) bool {
	return bytes.Compare(valz[i].ProTxHash, valz[j].ProTxHash) == -1
}

func (valz ValidatorsByProTxHashes) Swap(i, j int) {
	valz[i], valz[j] = valz[j], valz[i]
}

// ToProto converts ValidatorSet to protobuf
func (vals *ValidatorSet) ToProto() (*tmproto.ValidatorSet, error) {
	if vals.IsNilOrEmpty() {
		return &tmproto.ValidatorSet{}, nil // validator set should never be nil
	}

	vp := new(tmproto.ValidatorSet)
	valsProto := make([]*tmproto.Validator, len(vals.Validators))
	for i := 0; i < len(vals.Validators); i++ {
		valp, err := vals.Validators[i].ToProto()
		if err != nil {
			return nil, err
		}
		valsProto[i] = valp
	}
	vp.Validators = valsProto

	valProposer, err := vals.Proposer().ToProto()
	if err != nil {
		return nil, fmt.Errorf("toProto: validatorSet proposer error: %w", err)
	}
	vp.Proposer = valProposer

	// NOTE: Sometimes we use the bytes of the proto form as a hash. This means that we need to
	// be consistent with cached data
	vp.TotalVotingPower = 0

	vp.VotingPowerThreshold = vals.VotingPowerThreshold

	if vals.ThresholdPublicKey == nil {
		return nil, fmt.Errorf("thresholdPublicKey is not set")
	}

	thresholdPublicKey, err := cryptoenc.PubKeyToProto(vals.ThresholdPublicKey)
	if err != nil {
		return nil, fmt.Errorf("toProto: thresholdPublicKey error: %w", err)
	}
	vp.ThresholdPublicKey = thresholdPublicKey

	if len(vals.QuorumHash) != crypto.DefaultHashSize {
		return nil, fmt.Errorf("toProto: quorumHash is incorrect size: %d", len(vals.QuorumHash))
	}

	quorumType, err := tmmath.SafeConvertInt32(int64(vals.QuorumType))
	if err != nil {
		return nil, fmt.Errorf("toProto: quorumType error: %w", err)
	}
	vp.QuorumType = quorumType

	vp.QuorumHash = vals.QuorumHash

	vp.HasPublicKeys = vals.HasPublicKeys

	return vp, nil
}

// ValidatorSetFromProto decodes a protobuf validator set.
// It returns the decoded set alongside any error from ValidateBasic.
func ValidatorSetFromProto(vp *tmproto.ValidatorSet) (*ValidatorSet, error) {
	if vp == nil {
		return nil, ErrValidatorSetNilOrEmpty // validator set should never be nil
		// bigger issues are at play if empty
	}
	vals := new(ValidatorSet)

	vals.QuorumType = btcjson.LLMQType(vp.QuorumType)

	vals.Validators = make([]*Validator, len(vp.Validators))
	for i := 0; i < len(vp.Validators); i++ {
		v, err := ValidatorFromProto(vp.Validators[i])
		if err != nil {
			return nil, fmt.Errorf("fromProto: validatorSet validator error: %w", err)
		}
		vals.Validators[i] = v
	}

	var err error
	proposer := vp.GetProposer()
	if proposer != nil {
		if err := vals.SetProposer(proposer.GetProTxHash()); err != nil {
			return nil, fmt.Errorf("fromProto: validatorSet proposer error: %w", err)
		}
	}

	vals.VotingPowerThreshold = vp.GetVotingPowerThreshold()

	// NOTE: We can't trust the total voting power given to us by other peers. If someone were to
	// inject a non-zeo value that wasn't the correct voting power we could assume a wrong total
	// power hence we need to recompute it.
	// FIXME: We should look to remove TotalVotingPower from proto or add it in the validators hash
	// so we don't have to do this
	vals.TotalVotingPower()

	if vp.ThresholdPublicKey.Size() > 0 {
		vals.ThresholdPublicKey, err = cryptoenc.PubKeyFromProto(vp.ThresholdPublicKey)
		if err != nil {
			return nil, fmt.Errorf("fromProto: thresholdPublicKey error: %w", err)
		}
	}

	vals.QuorumHash = vp.QuorumHash

	// Availability is local derived state, not a trusted property of the wire format.
	vals.HasPublicKeys = vals.HasCompletePublicKeys()

	return vals, vals.ValidateBasic()
}

// StoredValidatorSetFromProto decodes a validator set from local persistence.
// Structurally valid legacy records with a false flag retain their individual
// shares even if those shares cannot recover the threshold key.
func StoredValidatorSetFromProto(vp *tmproto.ValidatorSet) (*ValidatorSet, error) {
	vals, err := ValidatorSetFromProto(vp)
	if err == nil || vals == nil || vp.HasPublicKeys || !vals.HasPublicKeys {
		return vals, err
	}

	vals.HasPublicKeys = false
	if err := vals.ValidateBasic(); err != nil {
		return nil, err
	}
	return vals, nil
}

//----------------------------------------

func ValidatorUpdatesRegenerateOnProTxHashes(proTxHashes []crypto.ProTxHash) abci.ValidatorSetUpdate {
	ld := llmq.MustGenerate(proTxHashes)
	valUpdates := make([]abci.ValidatorUpdate, 0, len(proTxHashes))
	iter := ld.Iter()
	for iter.Next() {
		proTxHash, qks := iter.Value()
		valUpdate := TM2PB.NewValidatorUpdate(
			qks.PubKey,
			DefaultDashVotingPower,
			proTxHash,
			"",
		)
		valUpdates = append(valUpdates, valUpdate)
	}
	abciThresholdPublicKey := cryptoenc.MustPubKeyToProto(ld.ThresholdPubKey)
	return abci.ValidatorSetUpdate{
		ValidatorUpdates:   valUpdates,
		ThresholdPublicKey: abciThresholdPublicKey,
		QuorumHash:         crypto.RandQuorumHash(),
	}
}
