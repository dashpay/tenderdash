package types

import (
	"crypto/sha256"
	"fmt"
	"unicode/utf8"

	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

// hashedParamsV2Domain prefixes the HashedParamsV2 encoding in the full hash.
// Its first byte, 0x74, starts no legacy HashedParams encoding, so legacy and
// full preimages never coincide.
const hashedParamsV2Domain = "tenderdash/consensus-params/v2\x00"

// Hash returns the commitment to params that Header.ConsensusHash and
// Header.NextConsensusHash carry. The consensus version of params selects the
// rule: the legacy HashedParams hash below CONSENSUS_VERSION_3, and the full
// hash of the complete HashedParamsV2 snapshot from it on. Other versions have no
// rule and return an error.
func (params ConsensusParams) Hash() (tmbytes.HexBytes, error) {
	switch v := params.Version.ConsensusVersion; v {
	case int32(tmproto.VersionParams_CONSENSUS_VERSION_0),
		int32(tmproto.VersionParams_CONSENSUS_VERSION_1),
		int32(tmproto.VersionParams_CONSENSUS_VERSION_2):
		return params.legacyHash()
	case int32(tmproto.VersionParams_CONSENSUS_VERSION_3),
		int32(tmproto.VersionParams_CONSENSUS_VERSION_4):
		return params.fullHash()
	default:
		return nil, fmt.Errorf("no consensus params hash rule for consensus version %d", v)
	}
}

// fullHash returns SHA256(domain || 0x00 || EncodeV2(params)), the commitment
// to FULL params.
func (params ConsensusParams) fullHash() (tmbytes.HexBytes, error) {
	bz, err := params.encodeHashedParamsV2()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte(hashedParamsV2Domain), bz...))
	return sum[:], nil
}

// encodeHashedParamsV2 returns the canonical encoding of the snapshot of params:
// fields in ascending tag order, minimal varints, zero scalars and false
// omitted. Value 0 for validator_voting_power_threshold uses the quorum default
// and omits the canonical zero varint. The stable marshaler of the schema
// produces it.
func (params ConsensusParams) encodeHashedParamsV2() ([]byte, error) {
	snapshot, err := params.hashedParamsV2()
	if err != nil {
		return nil, err
	}
	bz, err := snapshot.Marshal()
	if err != nil {
		return nil, fmt.Errorf("encoding the consensus params snapshot: %w", err)
	}
	return bz, nil
}

// hashedParamsV2 maps every effective parameter of FULL params to the frozen
// HashedParamsV2 schema. params must be valid, with positive proposer liveness
// timeouts explicitly set (no v2 derivation); the snapshot keeps the order of
// the public key types and maps both a nil and a zero voting threshold to 0
// (quorum default).
func (params ConsensusParams) hashedParamsV2() (*tmproto.HashedParamsV2, error) {
	if !params.Version.FullCommitmentEnabled() {
		return nil, fmt.Errorf("consensus version %d params have no full snapshot", params.Version.ConsensusVersion)
	}
	if err := params.validateFullProposerLiveness(); err != nil {
		return nil, err
	}
	for i, keyType := range params.Validator.PubKeyTypes {
		if !utf8.ValidString(keyType) {
			return nil, fmt.Errorf("validator.PubKeyTypes[%d] is not valid UTF-8", i)
		}
	}
	snapshot := &tmproto.HashedParamsV2{
		ConsensusVersion:           params.Version.ConsensusVersion,
		BlockMaxBytes:              params.Block.MaxBytes,
		BlockMaxGas:                params.Block.MaxGas,
		EvidenceMaxAgeNumBlocks:    params.Evidence.MaxAgeNumBlocks,
		EvidenceMaxAgeDurationNs:   params.Evidence.MaxAgeDuration.Nanoseconds(),
		EvidenceMaxBytes:           params.Evidence.MaxBytes,
		ValidatorPubKeyTypes:       params.Validator.PubKeyTypes,
		SynchronyMessageDelayNs:    params.Synchrony.MessageDelay.Nanoseconds(),
		SynchronyPrecisionNs:       params.Synchrony.Precision.Nanoseconds(),
		TimeoutProposeNs:           params.Timeout.Propose.Nanoseconds(),
		TimeoutProposeDeltaNs:      params.Timeout.ProposeDelta.Nanoseconds(),
		TimeoutVoteNs:              params.Timeout.Vote.Nanoseconds(),
		TimeoutVoteDeltaNs:         params.Timeout.VoteDelta.Nanoseconds(),
		AbciRecheckTx:              params.ABCI.RecheckTx,
		TimeoutProposerHeartbeatNs: params.Timeout.ProposerHeartbeat.Nanoseconds(),
		TimeoutProposerSilenceNs:   params.Timeout.ProposerSilence.Nanoseconds(),
		BlockMaxWitnessBytes:       params.Block.MaxWitnessBytes,
		BlockWitnessRetention:      params.Block.WitnessRetention,
	}
	if threshold := params.Validator.VotingPowerThreshold; threshold != nil {
		snapshot.ValidatorVotingPowerThreshold = *threshold
	}
	return snapshot, nil
}
