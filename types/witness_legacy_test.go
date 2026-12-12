package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/version"
)

// legacyVectorBlock returns a fixed block without a witness commitment. Its
// encoding and hashes are pinned below so that adding the witness fields cannot
// change the bytes of blocks that do not use them.
func legacyVectorBlock() *Block {
	h32 := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	blockID := BlockID{
		Hash:          h32(0x11),
		PartSetHeader: PartSetHeader{Total: 3, Hash: h32(0x12)},
		StateID:       h32(0x13),
	}
	block := &Block{
		Header: Header{
			Version:               version.Consensus{Block: version.BlockProtocol, App: 1},
			ChainID:               "legacy-vector",
			Height:                50,
			CoreChainLockedHeight: 7,
			Time:                  time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
			LastBlockID:           blockID,
			ValidatorsHash:        h32(0x21),
			NextValidatorsHash:    h32(0x22),
			ConsensusHash:         h32(0x23),
			NextConsensusHash:     h32(0x24),
			AppHash:               h32(0x25),
			ResultsHash:           h32(0x26),
			ProposerProTxHash:     h32(0x27),
		},
		Data: Data{Txs: Txs{Tx("plain"), append([]byte{0xff, 0x01}, h32(0x31)...)}},
		LastCommit: &Commit{
			Height:                  49,
			BlockID:                 blockID,
			QuorumHash:              h32(0x41),
			ThresholdBlockSignature: bytes.Repeat([]byte{0x42}, SignatureSize),
		},
	}
	block.fillHeader()
	return block
}

func TestLegacyBlockEncodingUnchanged(t *testing.T) {
	block := legacyVectorBlock()
	pb, err := block.ToProto()
	require.NoError(t, err)
	bz, err := proto.Marshal(pb)
	require.NoError(t, err)
	sum := sha256.Sum256(bz)

	require.Equal(t, "D80D44D0EB72DF07EA432100B12B36308CD5372BFC6D3F72DA3D33783CA9CAA2", block.Hash().String())
	require.Equal(t, "16b8476a169b2e067f7ce04c244f4fcff589cab96a7bb32f0e8a3555759861e3", hex.EncodeToString(sum[:]))
	require.Equal(t, "0F732EBB287D1C214C361E14A92B06393E991993848CF3A4DDF6253D9C214757", block.BlockID(nil).PartSetHeader.Hash.String())
}

func TestLegacyProposalSignBytesUnchanged(t *testing.T) {
	signBytes := ProposalBlockSignBytes("test_chain_id", getTestProposal(t).ToProto())
	require.Equal(t, "8601082011393000000000000019a05b00000000000020ffffffffffffffffff012a480a202d2d4a756e655f31355f323032305f616d696e6f5f7761735f72656d6f7665641224086f12202d2d4a756e655f31355f323032305f616d696e6f5f7761735f72656d6f766564320c08a2d8ffd30510c0f2e3ec023a0d746573745f636861696e5f6964", hex.EncodeToString(signBytes))
}
