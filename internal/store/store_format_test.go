package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

func h32(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

// fixedBlock returns a deterministic block at height with the given witness
// commitment and transactions, its part set and a seen commit for it.
func fixedBlock(
	t *testing.T, height int64, witnessHeader *types.PartSetHeader, txs ...types.Tx,
) (*types.Block, *types.PartSet, *types.Commit) {
	t.Helper()
	lastBlockID := types.BlockID{
		Hash:          h32(0x11),
		PartSetHeader: types.PartSetHeader{Total: 1, Hash: h32(0x12)},
		StateID:       h32(0x13),
	}
	block := &types.Block{
		Header: types.Header{
			Version:               version.Consensus{Block: version.BlockProtocol, App: 1},
			ChainID:               "store-vector",
			Height:                height,
			CoreChainLockedHeight: 7,
			Time:                  time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).Add(time.Duration(height) * time.Second),
			LastBlockID:           lastBlockID,
			ValidatorsHash:        h32(0x21),
			NextValidatorsHash:    h32(0x22),
			ConsensusHash:         h32(0x23),
			NextConsensusHash:     h32(0x24),
			AppHash:               h32(0x25),
			ResultsHash:           h32(0x26),
			ProposerProTxHash:     h32(0x27),
		},
		Data:                 types.Data{Txs: txs},
		WitnessPartSetHeader: witnessHeader,
		LastCommit: &types.Commit{
			Height:                  height - 1,
			BlockID:                 lastBlockID,
			QuorumHash:              h32(0x41),
			ThresholdBlockSignature: bytes.Repeat([]byte{0x42}, types.SignatureSize),
		},
	}
	block.Hash() // fills the header hashes
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	seen := &types.Commit{
		Height:                  height,
		BlockID:                 block.BlockID(nil),
		QuorumHash:              h32(0x43),
		ThresholdBlockSignature: bytes.Repeat([]byte{0x44}, types.SignatureSize),
	}
	return block, parts, seen
}

// dbDigest hashes every key and value of db, length-prefixed, in key order.
func dbDigest(t *testing.T, db dbm.DB) string {
	t.Helper()
	iter, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	defer iter.Close()
	h := sha256.New()
	for ; iter.Valid(); iter.Next() {
		for _, b := range [][]byte{iter.Key(), iter.Value()} {
			_ = binary.Write(h, binary.BigEndian, uint32(len(b)))
			_, _ = h.Write(b)
		}
	}
	require.NoError(t, iter.Error())
	return hex.EncodeToString(h.Sum(nil))
}

// TestBlockStoreFormatUnchanged pins the stored bytes of blocks without a
// witness commitment, so that witness storage cannot change them.
func TestBlockStoreFormatUnchanged(t *testing.T) {
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)
	blocks := make([]*types.Block, 0, 2)
	for h := int64(1); h <= 2; h++ {
		block, parts, seen := fixedBlock(t, h, nil, types.Tx("plain"), types.Tx("other"))
		bs.SaveBlock(block, parts, seen)
		blocks = append(blocks, block)
	}

	require.Equal(t, "56253fa231920666803818fb4bc89c95124ba67d918fad4ae45edddf97d8351f", dbDigest(t, db))

	for _, block := range blocks {
		loaded := bs.LoadBlock(block.Height)
		require.NotNil(t, loaded)
		require.Equal(t, block.Hash(), loaded.Hash())
		require.Nil(t, loaded.WitnessPartSetHeader)
		require.Len(t, loaded.Txs, len(block.Txs))
	}
}
