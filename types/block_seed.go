package types

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/dashpay/dashd-go/btcjson"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

var (
	// ErrSeedShareInvalidSignature is returned when a seed share's signature
	// does not verify against the key share of the validator it names.
	ErrSeedShareInvalidSignature = errors.New("invalid seed share signature")
	// ErrBlockSeedInvalidSignature is returned when a block seed does not verify
	// against the public key of the quorum that committed the block.
	ErrBlockSeedInvalidSignature = errors.New("invalid block seed signature")
	// ErrInvalidLastBlockSeed is returned for a block whose last_block_seed is
	// missing, unexpected or not the seed of the previous block.
	ErrInvalidLastBlockSeed = errors.New("invalid last block seed")
)

const (
	// blockSeedRequestIDPrefix separates seed shares from other signatures made
	// with the same quorum key share.
	blockSeedRequestIDPrefix = "dpbseed"
	// blockSeedDomain starts the bytes a seed share signs.
	blockSeedDomain = "dash-platform-block-seed-v1"

	// MaxBlockSeedBytes is the largest encoding of Block.LastBlockSeed: tag and
	// length (2), height as a varint with its tag (11), signature with tag and
	// length (2 + 96).
	MaxBlockSeedBytes int64 = 111
)

// SeedShare is a validator's share of the seed of a committed block.
//
// The seed is a value nobody can know, or choose, before the block is decided:
// a share is released only once the block's commit is verified and stored, over
// bytes that hold nothing but what the commit fixed. In particular they hold no
// round, so a block has one seed, whichever round committed it.
type SeedShare struct {
	Height             int64            `json:"height,string"`
	ValidatorProTxHash ProTxHash        `json:"validator_pro_tx_hash"`
	ValidatorIndex     int32            `json:"validator_index"`
	Signature          tmbytes.HexBytes `json:"signature"`
}

// ValidateBasic performs checks that need no state.
func (s *SeedShare) ValidateBasic() error {
	if s == nil {
		return errors.New("nil seed share")
	}
	if s.Height <= 0 {
		return fmt.Errorf("non-positive height %d", s.Height)
	}
	if len(s.ValidatorProTxHash) != crypto.ProTxHashSize {
		return fmt.Errorf("validator pro tx hash has %d bytes, expected %d",
			len(s.ValidatorProTxHash), crypto.ProTxHashSize)
	}
	if s.ValidatorIndex < 0 {
		return fmt.Errorf("negative validator index %d", s.ValidatorIndex)
	}
	if len(s.Signature) != SignatureSize {
		return fmt.Errorf("signature has %d bytes, expected %d", len(s.Signature), SignatureSize)
	}
	return nil
}

// Verify checks the share against pubKey, the key share of the validator it
// names, as a share of the seed of blockID, committed at the share's height.
func (s *SeedShare) Verify(
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	blockID BlockID,
	pubKey crypto.PubKey,
) error {
	if pubKey == nil {
		return errors.New("no public key to verify the seed share with")
	}
	signItem := BlockSeedSignItem(chainID, s.Height, blockID, quorumType, quorumHash)
	if !pubKey.VerifySignatureDigest(signItem.SignHash, s.Signature) {
		return ErrSeedShareInvalidSignature
	}
	return nil
}

func (s *SeedShare) String() string {
	if s == nil {
		return "nil-SeedShare"
	}
	return fmt.Sprintf("SeedShare{%d %d:%s}", s.Height, s.ValidatorIndex, s.ValidatorProTxHash.ShortString())
}

// ToProto converts the share to its protobuf form.
func (s *SeedShare) ToProto() *tmproto.SeedShare {
	if s == nil {
		return nil
	}
	return &tmproto.SeedShare{
		Height:             s.Height,
		ValidatorProTxHash: s.ValidatorProTxHash,
		ValidatorIndex:     s.ValidatorIndex,
		Signature:          s.Signature,
	}
}

// SeedShareFromProto converts a protobuf seed share and checks it with
// ValidateBasic.
func SeedShareFromProto(pb *tmproto.SeedShare) (*SeedShare, error) {
	if pb == nil {
		return nil, errors.New("nil seed share")
	}
	s := &SeedShare{
		Height:             pb.Height,
		ValidatorProTxHash: pb.ValidatorProTxHash,
		ValidatorIndex:     pb.ValidatorIndex,
		Signature:          pb.Signature,
	}
	return s, s.ValidateBasic()
}

// BlockSeed is the seed of the block committed at Height: the threshold
// signature the seed shares of its quorum recover into. A signature has one
// accepted encoding, so a block has one seed, to the byte.
type BlockSeed struct {
	Height    int64            `json:"height,string"`
	Signature tmbytes.HexBytes `json:"signature"`
}

// ValidateBasic performs checks that need no state.
func (s *BlockSeed) ValidateBasic() error {
	if s == nil {
		return errors.New("nil block seed")
	}
	if s.Height <= 0 {
		return fmt.Errorf("non-positive height %d", s.Height)
	}
	if len(s.Signature) != SignatureSize {
		return fmt.Errorf("signature has %d bytes, expected %d", len(s.Signature), SignatureSize)
	}
	return nil
}

// Verify checks that the quorum of valSet, which committed blockID at the
// seed's height, signed the seed.
func (s *BlockSeed) Verify(chainID string, blockID BlockID, valSet *ValidatorSet) error {
	if valSet == nil || valSet.ThresholdPublicKey == nil {
		return errors.New("no quorum public key to verify the block seed with")
	}
	signItem := BlockSeedSignItem(chainID, s.Height, blockID, valSet.QuorumType, valSet.QuorumHash)
	if !valSet.ThresholdPublicKey.VerifySignatureDigest(signItem.SignHash, s.Signature) {
		return ErrBlockSeedInvalidSignature
	}
	return nil
}

// Equals reports whether both are the same seed, both absent included.
func (s *BlockSeed) Equals(other *BlockSeed) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.Height == other.Height && bytes.Equal(s.Signature, other.Signature)
}

func (s *BlockSeed) String() string {
	if s == nil {
		return "nil-BlockSeed"
	}
	return fmt.Sprintf("BlockSeed{%d %X}", s.Height, tmbytes.Fingerprint(s.Signature))
}

// ToProto converts the seed to its protobuf form.
func (s *BlockSeed) ToProto() *tmproto.BlockSeed {
	if s == nil {
		return nil
	}
	return &tmproto.BlockSeed{Height: s.Height, Signature: s.Signature}
}

// BlockSeedFromProto converts a protobuf seed and checks it with ValidateBasic.
func BlockSeedFromProto(pb *tmproto.BlockSeed) (*BlockSeed, error) {
	if pb == nil {
		return nil, errors.New("nil block seed")
	}
	s := &BlockSeed{Height: pb.Height, Signature: pb.Signature}
	return s, s.ValidateBasic()
}

// blockSeedFieldFromProto copies the seed field of a block without validating
// it, keeping presence: an empty seed is present.
func blockSeedFieldFromProto(pb *tmproto.BlockSeed) *BlockSeed {
	if pb == nil {
		return nil
	}
	return &BlockSeed{Height: pb.Height, Signature: pb.Signature}
}

// RecoverBlockSeed recovers the seed of blockID from shares, which must be
// verified shares of members of valSet's quorum for one height, and checks it
// against the quorum's key. It fails with fewer shares than the quorum's
// threshold. The result says nothing about whose shares were used.
func RecoverBlockSeed(chainID string, blockID BlockID, valSet *ValidatorSet, shares []*SeedShare) (*BlockSeed, error) {
	threshold := valSet.QuorumTypeThresholdCount()
	signatures := make([][]byte, 0, len(shares))
	proTxHashes := make([][]byte, 0, len(shares))
	seen := make(map[string]struct{}, len(shares))
	for _, share := range shares {
		if share.Height != shares[0].Height {
			return nil, fmt.Errorf("seed shares for heights %d and %d", shares[0].Height, share.Height)
		}
		if _, ok := seen[string(share.ValidatorProTxHash)]; ok {
			continue
		}
		seen[string(share.ValidatorProTxHash)] = struct{}{}
		signatures = append(signatures, share.Signature)
		proTxHashes = append(proTxHashes, share.ValidatorProTxHash)
	}
	if len(signatures) == 0 || len(signatures) < threshold {
		return nil, fmt.Errorf("%d seed shares, %d needed", len(signatures), threshold)
	}
	signature, err := bls12381.RecoverThresholdSignatureFromShares(signatures, proTxHashes)
	if err != nil {
		return nil, fmt.Errorf("cannot recover block seed: %w", err)
	}
	seed := &BlockSeed{Height: shares[0].Height, Signature: signature}
	if err := seed.Verify(chainID, blockID, valSet); err != nil {
		return nil, err
	}
	return seed, nil
}

// BlockSeedSignBytes returns the bytes the validators sign for the seed of
// blockID, committed at height. chainID comes last: it is the only part of
// variable length.
func BlockSeedSignBytes(chainID string, height int64, blockID BlockID) []byte {
	pbBlockID := blockID.ToProto()
	// The hash a precommit signs as its block_id, and a state proof carries.
	blockIDHash, err := pbBlockID.ToCanonicalBlockID().Checksum()
	if err != nil {
		panic(fmt.Errorf("block seed sign bytes: %w", err))
	}
	bz := binary.LittleEndian.AppendUint64([]byte(blockSeedDomain), uint64(height))
	bz = append(bz, blockIDHash...)
	return append(bz, chainID...)
}

// BlockSeedRequestID returns the quorum signing request ID of the seed shares
// for a height.
func BlockSeedRequestID(height int64) []byte {
	return crypto.Checksum(binary.LittleEndian.AppendUint64([]byte(blockSeedRequestIDPrefix), uint64(height)))
}

// BlockSeedSignItem returns what a validator signs with its quorum key share for
// the seed of blockID, committed at height.
func BlockSeedSignItem(
	chainID string,
	height int64,
	blockID BlockID,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
) SignItem {
	return NewSignItem(quorumType, quorumHash, BlockSeedRequestID(height), BlockSeedSignBytes(chainID, height, blockID))
}

// ValidateLastBlockSeed checks Block.LastBlockSeed under the rules in force at
// the block's height. Before CONSENSUS_VERSION_4 it is ignored. From it on the
// field is present exactly when the last block needs a seed, and then holds the
// seed of lastBlockID, signed by the quorum of lastValidators, which committed
// it.
func (b *Block) ValidateLastBlockSeed(
	params ConsensusParams,
	required bool,
	lastBlockID BlockID,
	lastValidators *ValidatorSet,
) error {
	if !params.Version.BlockSeedEnabled() {
		return nil
	}
	seed := b.LastBlockSeed
	switch {
	case seed == nil && !required:
		return nil
	case seed == nil:
		return fmt.Errorf("%w: height %d needs the seed of the block before it", ErrInvalidLastBlockSeed, b.Height)
	case !required:
		return fmt.Errorf("%w: height %d carries a seed that is not due", ErrInvalidLastBlockSeed, b.Height)
	}
	if err := seed.ValidateBasic(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidLastBlockSeed, err)
	}
	if seed.Height != b.Height-1 {
		return fmt.Errorf("%w: seed of height %d in block %d", ErrInvalidLastBlockSeed, seed.Height, b.Height)
	}
	if err := seed.Verify(b.ChainID, lastBlockID, lastValidators); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidLastBlockSeed, err)
	}
	return nil
}
