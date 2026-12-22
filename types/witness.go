package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/dashpay/tenderdash/crypto"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

const (
	// EnvelopeMarker is the first byte of every transaction that has a witness.
	EnvelopeMarker byte = 0xff
	// EnvelopeVersion1 is the envelope layout whose 32 bytes after the version
	// byte are the SHA-256 hash of the witness.
	EnvelopeVersion1 byte = 0x01
	// EnvelopeMinBytes is the length of a version-1 envelope with an empty body.
	EnvelopeMinBytes = 2 + sha256.Size

	// MaxWitnessPartSetHeaderBytes is the largest encoding of
	// Block.WitnessPartSetHeader: tag and length (2), total as a varint with its
	// tag (6), hash with its tag and length (34).
	MaxWitnessPartSetHeaderBytes int64 = 42

	// witnessDataEntryTag is the key of WitnessData.witnesses: field 1, wire type 2.
	witnessDataEntryTag byte = 0x0a
)

var (
	// ErrMalformedWitnessPair is returned for a transaction and witness that do
	// not form a well-formed pair.
	ErrMalformedWitnessPair = errors.New("malformed transaction and witness pair")
	// ErrNonCanonicalWitnessData is returned for sidecar bytes that are not the
	// canonical encoding of a WitnessData.
	ErrNonCanonicalWitnessData = errors.New("witness data is not canonically encoded")
	// ErrInvalidSidecar is returned for a committed sidecar that makes its block
	// invalid.
	ErrInvalidSidecar = errors.New("invalid witness sidecar")
	// ErrInvalidWitnessPart is returned for a witness part without a valid
	// positional proof: the sender's fault, not the block's.
	ErrInvalidWitnessPart = errors.New("invalid witness part")
	// ErrInvalidWitnessCommitment is returned for a block or proposal whose
	// witness part set header is not allowed or not within its bounds.
	ErrInvalidWitnessCommitment = errors.New("invalid witness commitment")
)

// ErrSidecarTooLarge reports the encoded size of all witness entries in a
// proposed block when it exceeds Block.MaxWitnessBytes.
type ErrSidecarTooLarge struct {
	Max    int64
	Actual int64
}

func (e ErrSidecarTooLarge) Error() string {
	return fmt.Sprintf("sidecar of %d bytes exceeds the maximum %d", e.Actual, e.Max)
}

// NewWitnessEnvelope builds a version-1 transaction committing to witness.
// The body may be empty. An empty witness is hashed like any other input,
// but ValidateWitnessPair rejects the resulting pair.
func NewWitnessEnvelope(witness, body []byte) Tx {
	hash := sha256.Sum256(witness)
	tx := make(Tx, 0, EnvelopeMinBytes+len(body))
	tx = append(tx, EnvelopeMarker, EnvelopeVersion1)
	tx = append(tx, hash[:]...)
	return append(tx, body...)
}

// IsEnvelope reports whether tx starts with EnvelopeMarker.
func IsEnvelope(tx []byte) bool {
	return len(tx) > 0 && tx[0] == EnvelopeMarker
}

// ValidateWitnessPair returns ErrMalformedWitnessPair unless either tx is not an
// envelope and witness is empty, or tx is a version-1 envelope of at least
// EnvelopeMinBytes whose witness hash is the SHA-256 hash of a non-empty witness.
func ValidateWitnessPair(tx Tx, witness []byte) error {
	if !IsEnvelope(tx) {
		if len(witness) != 0 {
			return fmt.Errorf("%w: witness beside a transaction that is not an envelope", ErrMalformedWitnessPair)
		}
		return nil
	}
	if len(tx) < 2 || tx[1] != EnvelopeVersion1 {
		return fmt.Errorf("%w: unknown envelope version", ErrMalformedWitnessPair)
	}
	if len(tx) < EnvelopeMinBytes {
		return fmt.Errorf("%w: envelope of %d bytes, min %d", ErrMalformedWitnessPair, len(tx), EnvelopeMinBytes)
	}
	if len(witness) == 0 {
		return fmt.Errorf("%w: envelope without witness", ErrMalformedWitnessPair)
	}
	if hash := sha256.Sum256(witness); !bytes.Equal(hash[:], tx[2:EnvelopeMinBytes]) {
		return fmt.Errorf("%w: witness does not match the envelope's witness hash", ErrMalformedWitnessPair)
	}
	return nil
}

// WitnessData is the decoded witness sidecar of a block: the witness of each
// transaction, in the order of Data.Txs.
type WitnessData [][]byte

// Encode returns the canonical encoding of wd, the protobuf encoding of
// tmproto.WitnessData.
func (wd WitnessData) Encode() []byte {
	size := 0
	for _, w := range wd {
		size += 1 + uvarintSize(uint64(len(w))) + len(w)
	}
	bz := make([]byte, 0, size)
	for _, w := range wd {
		bz = append(bz, witnessDataEntryTag)
		bz = binary.AppendUvarint(bz, uint64(len(w)))
		bz = append(bz, w...)
	}
	return bz
}

// DecodeWitnessData decodes sidecar bytes that are the canonical encoding of a
// WitnessData of at most maxEntries entries. The entries alias bz.
func DecodeWitnessData(bz []byte, maxEntries int) (WitnessData, error) {
	// Every entry takes at least two bytes, which bounds the allocation too.
	wd := make(WitnessData, 0, min(maxEntries, len(bz)/2))
	for len(bz) > 0 {
		if len(wd) == maxEntries {
			return nil, fmt.Errorf("%w: more than %d entries", ErrNonCanonicalWitnessData, maxEntries)
		}
		if bz[0] != witnessDataEntryTag {
			return nil, fmt.Errorf("%w: unexpected key %#x", ErrNonCanonicalWitnessData, bz[0])
		}
		length, n := binary.Uvarint(bz[1:])
		if n <= 0 || n != uvarintSize(length) {
			return nil, fmt.Errorf("%w: malformed entry length", ErrNonCanonicalWitnessData)
		}
		bz = bz[1+n:]
		if length > uint64(len(bz)) {
			return nil, fmt.Errorf("%w: entry of %d bytes past the end", ErrNonCanonicalWitnessData, length)
		}
		wd = append(wd, bz[:length:length])
		bz = bz[length:]
	}
	return wd, nil
}

// WitnessEntrySize returns the length of witness encoded as one entry of a
// sidecar, its tag and length included.
func WitnessEntrySize(witness []byte) int64 {
	return int64(1 + uvarintSize(uint64(len(witness))) + len(witness))
}

func uvarintSize(v uint64) int {
	n := 1
	for ; v >= 0x80; v >>= 7 {
		n++
	}
	return n
}

// ValidateWitnesses checks one witness entry per transaction and reports
// whether a sidecar is needed. Empty entries count toward its encoded size
// only when at least one transaction has a witness.
func ValidateWitnesses(txs Txs, witnesses WitnessData, params ConsensusParams) (bool, error) {
	return validateWitnesses(txs, witnesses, params.Version.SegregatedWitnessEnabled(), params.Block.MaxWitnessBytes)
}

func validateWitnesses(txs Txs, witnesses WitnessData, enabled bool, maxWitnessBytes int64) (bool, error) {
	if len(witnesses) != len(txs) {
		return false, fmt.Errorf("%d witnesses for %d transactions", len(witnesses), len(txs))
	}
	var size int64
	hasWitness := false
	for i, tx := range txs {
		witness := witnesses[i]
		if !enabled {
			// Before activation the envelope marker has no meaning.
			if len(witness) != 0 {
				return false, fmt.Errorf("transaction %d: %w", i, ErrWitnessesForbidden)
			}
			continue
		}
		if err := ValidateWitnessPair(tx, witness); err != nil {
			return false, fmt.Errorf("transaction %d: %w", i, err)
		}
		hasWitness = hasWitness || len(witness) > 0
		size += WitnessEntrySize(witness)
	}
	if !hasWitness {
		return false, nil
	}
	if maxWitnessBytes <= 0 {
		return false, ErrWitnessesForbidden
	}
	if size > maxWitnessBytes {
		return false, ErrSidecarTooLarge{Max: maxWitnessBytes, Actual: size}
	}
	return true, nil
}

// ValidateWitnessData checks a committed sidecar of the block with txs: it is at
// most maxWitnessBytes long, canonical, has one entry per transaction, at least
// one of them not empty, and every transaction forms a well-formed pair with the
// entry at its position. It returns the decoded witnesses, which alias sidecar.
func ValidateWitnessData(txs Txs, sidecar []byte, maxWitnessBytes int64) (WitnessData, error) {
	if int64(len(sidecar)) > maxWitnessBytes {
		return nil, fmt.Errorf("%w: %d bytes, max %d", ErrInvalidSidecar, len(sidecar), maxWitnessBytes)
	}
	wd, err := DecodeWitnessData(sidecar, len(txs))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSidecar, err)
	}
	// A committed sidecar always uses the segregated witness rules.
	hasWitness, err := validateWitnesses(txs, wd, true, maxWitnessBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSidecar, err)
	}
	if !hasWitness {
		return nil, fmt.Errorf("%w: no witness", ErrInvalidSidecar)
	}
	return wd, nil
}

// MakeWitnessPartSet cuts a sidecar into parts of BlockPartSizeBytes, the last
// one shorter, which is the only cut the witness part set header may commit to.
func MakeWitnessPartSet(sidecar []byte) (*PartSet, error) {
	if len(sidecar) == 0 {
		return nil, fmt.Errorf("%w: empty", ErrInvalidSidecar)
	}
	return NewPartSetFromData(sidecar, BlockPartSizeBytes), nil
}

// VerifyWitnessPart checks that part has a valid positional proof under the
// witness part set header: index and proof index equal and below Total, proof
// total equal to Total, and the Merkle proof against Hash.
func VerifyWitnessPart(header PartSetHeader, part *Part) error {
	if part == nil {
		return fmt.Errorf("%w: nil part", ErrInvalidWitnessPart)
	}
	if part.Index >= header.Total || int64(part.Index) != part.Proof.Index {
		return fmt.Errorf("%w: index %d, proof index %d, total %d",
			ErrInvalidWitnessPart, part.Index, part.Proof.Index, header.Total)
	}
	if part.Proof.Total != int64(header.Total) {
		return fmt.Errorf("%w: proof total %d, header total %d", ErrInvalidWitnessPart, part.Proof.Total, header.Total)
	}
	if err := part.Proof.Verify(header.Hash, part.Bytes); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidWitnessPart, err)
	}
	return nil
}

// ValidateWitnessPartLength checks that a part verified by VerifyWitnessPart has
// the length the fixed cut gives its index. A part that fails it makes the
// block invalid.
func ValidateWitnessPartLength(header PartSetHeader, part *Part) error {
	n := len(part.Bytes)
	if part.Index+1 < header.Total {
		if n != int(BlockPartSizeBytes) {
			return fmt.Errorf("%w: part %d of %d bytes, want %d", ErrInvalidSidecar, part.Index, n, BlockPartSizeBytes)
		}
		return nil
	}
	if n < 1 || n > int(BlockPartSizeBytes) {
		return fmt.Errorf("%w: last part of %d bytes, want 1 to %d", ErrInvalidSidecar, n, BlockPartSizeBytes)
	}
	return nil
}

// maxWitnessParts returns the most parts a sidecar of maxWitnessBytes can have.
func maxWitnessParts(maxWitnessBytes int64) int64 {
	if maxWitnessBytes <= 0 {
		return 0
	}
	return (maxWitnessBytes + int64(BlockPartSizeBytes) - 1) / int64(BlockPartSizeBytes)
}

// ValidateWitnessPartSetHeader checks the witness part set header of a block or
// proposal under params. A nil header is absent and valid. A present one, even
// zero, requires witnesses to be allowed, a hash of crypto.HashSize bytes and
// 0 < Total <= ceil(MaxWitnessBytes / BlockPartSizeBytes).
func ValidateWitnessPartSetHeader(header *PartSetHeader, params ConsensusParams) error {
	if header == nil {
		return nil
	}
	if !params.WitnessesAllowed() {
		return fmt.Errorf("%w: witnesses are not allowed", ErrInvalidWitnessCommitment)
	}
	if len(header.Hash) != crypto.HashSize {
		return fmt.Errorf("%w: hash of %d bytes", ErrInvalidWitnessCommitment, len(header.Hash))
	}
	if limit := maxWitnessParts(params.Block.MaxWitnessBytes); header.Total == 0 || int64(header.Total) > limit {
		return fmt.Errorf("%w: total %d, want 1 to %d", ErrInvalidWitnessCommitment, header.Total, limit)
	}
	return nil
}

// ValidateWitnessCommitment checks Block.WitnessPartSetHeader under the
// consensus parameters in force at the block's height: before
// CONSENSUS_VERSION_3 it is ignored; from CONSENSUS_VERSION_3 on it must be
// valid and present exactly when a transaction is an envelope. It needs no
// sidecar.
func (b *Block) ValidateWitnessCommitment(params ConsensusParams) error {
	if !params.Version.SegregatedWitnessEnabled() {
		return nil
	}

	b.mtx.Lock()
	defer b.mtx.Unlock()

	if err := ValidateWitnessPartSetHeader(b.WitnessPartSetHeader, params); err != nil {
		return err
	}
	hasEnvelope := false
	for _, tx := range b.Txs {
		if IsEnvelope(tx) {
			hasEnvelope = true
			break
		}
	}
	if hasEnvelope != (b.WitnessPartSetHeader != nil) {
		return fmt.Errorf("%w: witness part set header present: %t, envelope present: %t",
			ErrInvalidWitnessCommitment, b.WitnessPartSetHeader != nil, hasEnvelope)
	}
	return nil
}

// witnessPartSetHeaderFromProto copies a witness part set header without
// validating it, keeping presence: a zero header is present.
func witnessPartSetHeaderFromProto(pb *tmproto.PartSetHeader) *PartSetHeader {
	if pb == nil {
		return nil
	}
	return &PartSetHeader{Total: pb.Total, Hash: pb.Hash}
}

// witnessPartSetHeaderToProto encodes a present witness part set header, a zero
// one included; nil stays absent.
func witnessPartSetHeaderToProto(psh *PartSetHeader) *tmproto.PartSetHeader {
	if psh == nil {
		return nil
	}
	pb := psh.ToProto()
	return &pb
}
