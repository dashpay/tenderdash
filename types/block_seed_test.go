package types

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

// blockSeedVector is one case of testdata/block_seed_v1.json, which other
// implementations and clients test against as well.
type blockSeedVector struct {
	Name            string `json:"name"`
	ChainID         string `json:"chain_id"`
	Height          int64  `json:"height"`
	BlockHash       string `json:"block_hash,omitempty"`
	PartsTotal      uint32 `json:"parts_total,omitempty"`
	PartsHash       string `json:"parts_hash,omitempty"`
	BlockIDHash     string `json:"block_id_hash"`
	QuorumType      int    `json:"quorum_type"`
	QuorumHash      string `json:"quorum_hash"`
	QuorumPublicKey string `json:"quorum_public_key"`
	Threshold       int    `json:"threshold"`
	RequestID       string `json:"request_id"`
	SignBytes       string `json:"sign_bytes"`
	SignHash        string `json:"sign_hash"`
	Shares          []struct {
		ProTxHash string `json:"pro_tx_hash"`
		PublicKey string `json:"public_key"`
		Signature string `json:"signature"`
	} `json:"shares"`
	Seed         string   `json:"seed"`
	RefusedSeeds []string `json:"refused_seeds"`
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	bz, err := hex.DecodeString(s)
	require.NoError(t, err)
	return bz
}

func loadBlockSeedVectors(t testing.TB) []blockSeedVector {
	t.Helper()
	raw, err := os.ReadFile("testdata/block_seed_v1.json")
	require.NoError(t, err)
	var file struct {
		Vectors []blockSeedVector `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &file))
	require.NotEmpty(t, file.Vectors)
	return file.Vectors
}

func TestBlockSeedVectors(t *testing.T) {
	for _, v := range loadBlockSeedVectors(t) {
		t.Run(v.Name, func(t *testing.T) {
			quorumType, quorumHash := btcjson.LLMQType(v.QuorumType), crypto.QuorumHash(unhex(t, v.QuorumHash))
			var item SignItem
			if v.BlockHash != "" {
				blockID := BlockID{
					Hash:          unhex(t, v.BlockHash),
					PartSetHeader: PartSetHeader{Total: v.PartsTotal, Hash: unhex(t, v.PartsHash)},
				}
				pb := blockID.ToProto()
				blockIDHash, err := pb.ToCanonicalBlockID().Checksum()
				require.NoError(t, err)
				require.Equal(t, v.BlockIDHash, hex.EncodeToString(blockIDHash))
				item = BlockSeedSignItem(v.ChainID, v.Height, blockID, quorumType, quorumHash)
				require.Equal(t, v.SignBytes, hex.EncodeToString(item.Msg))
			} else {
				item = NewSignItem(quorumType, quorumHash, BlockSeedRequestID(v.Height), unhex(t, v.SignBytes))
			}
			require.Equal(t, v.RequestID, hex.EncodeToString(BlockSeedRequestID(v.Height)))
			require.Equal(t, v.SignHash, hex.EncodeToString(item.SignHash))

			signatures := make([][]byte, 0, len(v.Shares))
			proTxHashes := make([][]byte, 0, len(v.Shares))
			for _, share := range v.Shares {
				signature := unhex(t, share.Signature)
				require.True(t, bls12381.PubKey(unhex(t, share.PublicKey)).VerifySignatureDigest(item.SignHash, signature))
				signatures, proTxHashes = append(signatures, signature), append(proTxHashes, unhex(t, share.ProTxHash))
			}
			// Any threshold-many shares give the same seed
			quorumKey := bls12381.PubKey(unhex(t, v.QuorumPublicKey))
			for start := range signatures {
				sigs := make([][]byte, 0, v.Threshold)
				ids := make([][]byte, 0, v.Threshold)
				for i := range v.Threshold {
					at := (start + i) % len(signatures)
					sigs, ids = append(sigs, signatures[at]), append(ids, proTxHashes[at])
				}
				seed, err := bls12381.RecoverThresholdSignatureFromShares(sigs, ids)
				require.NoError(t, err)
				require.Equal(t, v.Seed, hex.EncodeToString(seed))
			}
			require.True(t, quorumKey.VerifySignatureDigest(item.SignHash, unhex(t, v.Seed)))
			for _, refused := range v.RefusedSeeds {
				require.False(t, quorumKey.VerifySignatureDigest(item.SignHash, unhex(t, refused)), refused)
			}
		})
	}
}

func seedTestBlockID(name string) BlockID {
	return BlockID{
		Hash:          crypto.Checksum([]byte(name)),
		PartSetHeader: PartSetHeader{Total: 3, Hash: crypto.Checksum([]byte(name + " parts"))},
		StateID:       crypto.Checksum([]byte(name + " state")),
	}
}

func seedShares(t testing.TB, chainID string, valSet *ValidatorSet, privVals []PrivValidator, height int64, blockID BlockID) []*SeedShare {
	t.Helper()
	shares := make([]*SeedShare, 0, len(privVals))
	for _, pv := range privVals {
		proTxHash, err := pv.GetProTxHash(context.Background())
		require.NoError(t, err)
		index, _ := valSet.GetByProTxHash(proTxHash)
		pb := &tmproto.SeedShare{Height: height, ValidatorProTxHash: proTxHash, ValidatorIndex: index}
		require.NoError(t, pv.SignSeedShare(context.Background(), chainID, valSet.QuorumType, valSet.QuorumHash, blockID, pb))
		share, err := SeedShareFromProto(pb)
		require.NoError(t, err)
		shares = append(shares, share)
	}
	return shares
}

func TestRecoverBlockSeed(t *testing.T) {
	const chainID, height = "seed-chain", int64(12)
	valSet, privVals := RandValidatorSet(4)
	blockID := seedTestBlockID("block")
	shares := seedShares(t, chainID, valSet, privVals, height, blockID)
	threshold := valSet.QuorumTypeThresholdCount()

	for _, share := range shares {
		_, val := valSet.GetByProTxHash(share.ValidatorProTxHash)
		require.NoError(t, share.Verify(chainID, valSet.QuorumType, valSet.QuorumHash, blockID, val.PubKey))
		require.ErrorIs(t, share.Verify(chainID, valSet.QuorumType, valSet.QuorumHash, seedTestBlockID("other"), val.PubKey),
			ErrSeedShareInvalidSignature)
	}
	seed, err := RecoverBlockSeed(chainID, blockID, valSet, shares)
	require.NoError(t, err)
	fewer, err := RecoverBlockSeed(chainID, blockID, valSet, shares[len(shares)-threshold:])
	require.NoError(t, err)
	require.Equal(t, seed, fewer, "a block has one seed, whoever's shares it is recovered from")

	_, err = RecoverBlockSeed(chainID, blockID, valSet, shares[:threshold-1])
	require.Error(t, err)
	repeated := append([]*SeedShare{shares[0]}, shares[:threshold-1]...)
	_, err = RecoverBlockSeed(chainID, blockID, valSet, repeated)
	require.Error(t, err, "one member's share counts once")

	// The state ID is not part of what is signed: no round, no vote field is
	sameBlock := blockID
	sameBlock.StateID = crypto.Checksum([]byte("another state"))
	require.NoError(t, seed.Verify(chainID, sameBlock, valSet))
	require.Error(t, seed.Verify("other-chain", blockID, valSet))
	require.Error(t, (&BlockSeed{Height: height + 1, Signature: seed.Signature}).Verify(chainID, blockID, valSet))
}

func TestValidateLastBlockSeed(t *testing.T) {
	const chainID, height = "seed-chain", int64(12)
	valSet, privVals := RandValidatorSet(4)
	lastBlockID := seedTestBlockID("last")
	recovered := func(id BlockID, h int64) *BlockSeed {
		seed, err := RecoverBlockSeed(chainID, id, valSet, seedShares(t, chainID, valSet, privVals, h, id))
		require.NoError(t, err)
		return seed
	}
	seed := recovered(lastBlockID, height-1)
	flipped := &BlockSeed{Height: seed.Height, Signature: append([]byte{seed.Signature[0] ^ 0x20}, seed.Signature[1:]...)}

	for name, tc := range map[string]struct {
		seed     *BlockSeed
		required bool
		valid    bool
	}{
		"due and present":       {seed, true, true},
		"not due and absent":    {nil, false, true},
		"due and missing":       {nil, true, false},
		"not due but present":   {seed, false, false},
		"empty":                 {&BlockSeed{}, true, false},
		"short":                 {&BlockSeed{Height: height - 1, Signature: seed.Signature[:95]}, true, false},
		"long":                  {&BlockSeed{Height: height - 1, Signature: append(seed.Signature[:96:96], 0)}, true, false},
		"named another height":  {&BlockSeed{Height: height, Signature: seed.Signature}, true, false},
		"of another height":     {recovered(lastBlockID, height), true, false},
		"of another block":      {recovered(seedTestBlockID("fork"), height-1), true, false},
		"negated, same x value": {flipped, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			block := &Block{Header: Header{ChainID: chainID, Height: height}, LastBlockSeed: tc.seed}
			for version := int32(0); version <= MaxConsensusVersion; version++ {
				params := ConsensusParams{Version: VersionParams{ConsensusVersion: version}}
				err := block.ValidateLastBlockSeed(params, tc.required, lastBlockID, valSet)
				if tc.valid || version < int32(tmproto.VersionParams_CONSENSUS_VERSION_4) {
					require.NoError(t, err, "version %d", version)
				} else {
					require.ErrorIs(t, err, ErrInvalidLastBlockSeed, "version %d", version)
				}
			}
		})
	}
}

func TestMaxBlockSeedBytes(t *testing.T) {
	full := &tmproto.Block{LastBlockSeed: &tmproto.BlockSeed{Height: 1<<63 - 1, Signature: make([]byte, SignatureSize)}}
	require.LessOrEqual(t, int64(full.Size()-(&tmproto.Block{}).Size()), MaxBlockSeedBytes)
}

func TestMaxDataBytesLeavesRoomForTheSeed(t *testing.T) {
	const maxBytes = 10000
	without, err := MaxDataBytes(maxBytes, nil, 0, 0, false)
	require.NoError(t, err)
	with, err := MaxDataBytes(maxBytes, nil, 0, 0, true)
	require.NoError(t, err)
	require.Equal(t, without-MaxBlockSeedBytes, with)
}
