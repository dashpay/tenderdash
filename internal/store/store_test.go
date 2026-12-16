package store

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"testing"

	gogoproto "github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/test/factory"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

// make a Commit with a single vote containing just the height
func makeTestCommit(t *testing.T, state sm.State, height int64) *types.Commit {
	t.Helper()
	blockID := types.BlockID{
		Hash: []byte(""),
		PartSetHeader: types.PartSetHeader{
			Hash:  []byte(""),
			Total: 2,
		},
		StateID: []byte{},
	}
	goodVote := &types.Vote{
		ValidatorProTxHash: crypto.RandProTxHash(),
		ValidatorIndex:     0,
		Height:             height,
		Round:              0,
		Type:               tmproto.PrecommitType,
		BlockID:            blockID,
	}

	g := goodVote.ToProto()

	privKey := bls12381.GenPrivKey()
	privVal := types.NewMockPVWithParams(privKey, crypto.RandProTxHash(), state.Validators.QuorumHash,
		state.Validators.ThresholdPublicKey, false, false)

	err := privVal.SignVote(context.Background(), "chainID", state.Validators.QuorumType, state.Validators.QuorumHash, g, nil)
	require.NoError(t, err)

	goodVote.BlockSignature = g.BlockSignature
	goodVote.VoteExtensions = types.MustVoteExtensionsFromProto(t, g.VoteExtensions...)
	signsRecoverer, err := types.NewSignsRecoverer([]*types.Vote{goodVote})
	require.NoError(t, err)
	thresholdSigns, err := signsRecoverer.Recover()
	require.NoError(t, err)

	return types.NewCommit(height, 0,
		types.BlockID{
			Hash:          []byte(""),
			PartSetHeader: types.PartSetHeader{Hash: []byte(""), Total: 2},
			StateID:       []byte{},
		},
		goodVote.VoteExtensions,
		&types.CommitSigns{
			QuorumSigns: *thresholdSigns,
			QuorumHash:  crypto.RandQuorumHash(),
		},
	)
}

func makeStateAndBlockStore(t *testing.T, dir string) (sm.State, *BlockStore) {
	cfg, err := config.ResetTestRoot(dir, "blockchain_reactor_test")
	require.NoError(t, err)
	blockDB := dbm.NewMemDB()
	state, err := sm.MakeGenesisStateFromFile(cfg.GenesisFile())
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(cfg.RootDir) })
	return state, NewBlockStore(blockDB)
}

func newInMemoryBlockStore() (*BlockStore, dbm.DB) {
	db := dbm.NewMemDB()
	return NewBlockStore(db), db
}

// TODO: This test should be simplified ...
func TestBlockStoreSaveLoadBlock(t *testing.T) {
	state, bs := makeStateAndBlockStore(t, t.TempDir())
	require.Equal(t, bs.Base(), int64(0), "initially the base should be zero")
	require.Equal(t, bs.Height(), int64(0), "initially the height should be zero")

	// check there are no blocks at various heights
	noBlockHeights := []int64{0, -1, 100, 1000, 2}
	for i, height := range noBlockHeights {
		if g := bs.LoadBlock(height); g != nil {
			t.Errorf("#%d: height(%d) got a block; want nil", i, height)
		}
	}

	// save a block
	block, err := factory.MakeBlock(state, bs.Height()+1, new(types.Commit), 0)
	require.NoError(t, err)
	validPartSet, err := block.MakePartSet(2)
	require.NoError(t, err)
	part2 := validPartSet.GetPart(1)

	seenCommit := makeTestCommit(t, state, block.Height)
	bs.SaveBlock(block, validPartSet, seenCommit)
	require.EqualValues(t, 1, bs.Base(), "expecting the new height to be changed")
	require.EqualValues(t, block.Height, bs.Height(), "expecting the new height to be changed")

	incompletePartSet := types.NewPartSetFromHeader(types.PartSetHeader{Total: 2})
	uncontiguousPartSet := types.NewPartSetFromHeader(types.PartSetHeader{Total: 0})
	_, err = uncontiguousPartSet.AddPart(part2)
	require.Error(t, err)

	header1 := types.Header{
		Version:           version.Consensus{Block: version.BlockProtocol},
		Height:            1,
		ChainID:           "block_test",
		Time:              tmtime.Now(),
		ProposerProTxHash: tmrand.Bytes(crypto.DefaultHashSize),
		ValidatorsHash:    tmrand.Bytes(crypto.HashSize),
	}

	// End of setup, test data
	commitAtH10 := makeTestCommit(t, state, 10)
	tuples := []struct {
		block      *types.Block
		parts      *types.PartSet
		seenCommit *types.Commit
		wantPanic  string
		wantErr    bool

		corruptBlockInDB      bool
		corruptCommitInDB     bool
		corruptSeenCommitInDB bool
		eraseCommitInDB       bool
		eraseSeenCommitInDB   bool
	}{
		{
			block:      newBlock(header1, commitAtH10),
			parts:      validPartSet,
			seenCommit: seenCommit,
		},

		{
			block:     nil,
			wantPanic: "only save a non-nil block",
		},

		{
			block: newBlock( // New block at height 5 in empty block store is fine
				types.Header{
					Version:           version.Consensus{Block: version.BlockProtocol},
					Height:            5,
					ChainID:           "block_test",
					Time:              tmtime.Now(),
					ValidatorsHash:    tmrand.Bytes(crypto.DefaultHashSize),
					ProposerProTxHash: tmrand.Bytes(crypto.DefaultHashSize)},
				makeTestCommit(t, state, 5),
			),
			parts:      validPartSet,
			seenCommit: makeTestCommit(t, state, 5),
		},

		{
			block:      newBlock(header1, commitAtH10),
			parts:      incompletePartSet,
			wantPanic:  "only save complete block", // incomplete parts
			seenCommit: makeTestCommit(t, state, 10),
		},

		{
			block:             newBlock(header1, commitAtH10),
			parts:             validPartSet,
			seenCommit:        seenCommit,
			corruptCommitInDB: true, // Corrupt the DB's commit entry
			wantPanic:         "error reading block commit",
		},

		{
			block:            newBlock(header1, commitAtH10),
			parts:            validPartSet,
			seenCommit:       seenCommit,
			wantPanic:        "unmarshal to tmproto.BlockMeta",
			corruptBlockInDB: true, // Corrupt the DB's block entry
		},

		{
			block:      newBlock(header1, commitAtH10),
			parts:      validPartSet,
			seenCommit: seenCommit,

			// Expecting no error and we want a nil back
			eraseSeenCommitInDB: true,
		},

		{
			block:      block,
			parts:      validPartSet,
			seenCommit: seenCommit,

			corruptSeenCommitInDB: true,
			wantPanic:             "error reading block seen commit",
		},

		{
			block:      block,
			parts:      validPartSet,
			seenCommit: seenCommit,

			// Expecting no error and we want a nil back
			eraseCommitInDB: true,
		},
	}

	type quad struct {
		block  *types.Block
		commit *types.Commit
		meta   *types.BlockMeta

		seenCommit *types.Commit
	}

	for i, tuple := range tuples {
		tuple := tuple

		bs, db := newInMemoryBlockStore()
		// SaveBlock
		res, err, panicErr := doFn(func() (interface{}, error) {
			bs.SaveBlock(tuple.block, tuple.parts, tuple.seenCommit)
			if tuple.block == nil {
				return nil, nil
			}

			if tuple.corruptBlockInDB {
				err := db.Set(blockMetaKey(tuple.block.Height), []byte("block-bogus"))
				require.NoError(t, err)
			}
			bBlock := bs.LoadBlock(tuple.block.Height)
			bBlockMeta := bs.LoadBlockMeta(tuple.block.Height)

			if tuple.eraseSeenCommitInDB {
				err := db.Delete(seenCommitKey())
				require.NoError(t, err)
			}
			if tuple.corruptSeenCommitInDB {
				err := db.Set(seenCommitKey(), []byte("bogus-seen-commit"))
				require.NoError(t, err)
			}
			bSeenCommit := bs.LoadSeenCommit()

			commitHeight := tuple.block.Height - 1
			if tuple.eraseCommitInDB {
				err := db.Delete(blockCommitKey(commitHeight))
				require.NoError(t, err)
			}
			if tuple.corruptCommitInDB {
				err := db.Set(blockCommitKey(commitHeight), []byte("foo-bogus"))
				require.NoError(t, err)
			}
			bCommit := bs.LoadBlockCommit(commitHeight)
			return &quad{block: bBlock, seenCommit: bSeenCommit, commit: bCommit,
				meta: bBlockMeta}, nil
		})

		if subStr := tuple.wantPanic; subStr != "" {
			if panicErr == nil {
				t.Errorf("#%d: want a non-nil panic", i)
			} else if got := fmt.Sprintf("%#v", panicErr); !strings.Contains(got, subStr) {
				t.Errorf("#%d:\n\tgotErr: %q\nwant substring: %q", i, got, subStr)
			}
			continue
		}

		if tuple.wantErr {
			if err == nil {
				t.Errorf("#%d: got nil error", i)
			}
			continue
		}

		assert.Nil(t, panicErr, "#%d: unexpected panic", i)
		assert.NoError(t, err, "#%d: expecting a non-nil error", i)
		qua, ok := res.(*quad)
		if !ok || qua == nil {
			t.Errorf("#%d: got nil quad back; gotType=%T", i, res)
			continue
		}
		if tuple.eraseSeenCommitInDB {
			assert.Nil(t, qua.seenCommit,
				"erased the seenCommit in the DB hence we should get back a nil seenCommit")
		}
		if tuple.eraseCommitInDB {
			assert.Nil(t, qua.commit,
				"erased the commit in the DB hence we should get back a nil commit")
		}
	}
}

func TestLoadBaseMeta(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "blockchain_reactor_test")
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)
	state, err := sm.MakeGenesisStateFromFile(cfg.GenesisFile())
	require.NoError(t, err)
	bs := NewBlockStore(dbm.NewMemDB())

	for h := int64(1); h <= 10; h++ {
		state.LastBlockHeight = h - 1
		block, err := factory.MakeBlock(state, h, new(types.Commit), 0)
		require.NoError(t, err)
		partSet, err := block.MakePartSet(2)
		require.NoError(t, err)
		seenCommit := makeTestCommit(t, state, h)
		bs.SaveBlock(block, partSet, seenCommit)
	}

	pruned, err := bs.PruneBlocks(4)
	require.NoError(t, err)
	assert.EqualValues(t, 3, pruned)

	baseBlock := bs.LoadBaseMeta()
	assert.EqualValues(t, 4, baseBlock.Header.Height)
	assert.EqualValues(t, 4, bs.Base())
}

func TestLoadBlockPart(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "blockchain_reactor_test")
	require.NoError(t, err)

	bs, db := newInMemoryBlockStore()
	const height, index = 10, 1
	loadPart := func() (interface{}, error) {
		part := bs.LoadBlockPart(height, index)
		return part, nil
	}

	state, err := sm.MakeGenesisStateFromFile(cfg.GenesisFile())
	require.NoError(t, err)

	// Initially no contents.
	// 1. Requesting for a non-existent block shouldn't fail
	res, _, panicErr := doFn(loadPart)
	require.Nil(t, panicErr, "a non-existent block part shouldn't cause a panic")
	require.Nil(t, res, "a non-existent block part should return nil")

	// 2. Next save a corrupted block then try to load it
	err = db.Set(blockPartKey(height, index), []byte("Tendermint"))
	require.NoError(t, err)
	res, _, panicErr = doFn(loadPart)
	require.NotNil(t, panicErr, "expecting a non-nil panic")
	require.Contains(t, panicErr.Error(), "unmarshal to tmproto.Part failed")

	// 3. A good block serialized and saved to the DB should be retrievable
	block, err := factory.MakeBlock(state, 1, new(types.Commit), 0)
	require.NoError(t, err)
	partSet, err := block.MakePartSet(2)
	require.NoError(t, err)
	part1 := partSet.GetPart(0)

	pb1, err := part1.ToProto()
	require.NoError(t, err)
	err = db.Set(blockPartKey(height, index), mustEncode(pb1))
	require.NoError(t, err)
	gotPart, _, panicErr := doFn(loadPart)
	require.Nil(t, panicErr, "an existent and proper block should not panic")
	require.Nil(t, res, "a properly saved block should return a proper block")
	require.Equal(t, gotPart.(*types.Part), part1,
		"expecting successful retrieval of previously saved block")
}

func TestPruneBlocks(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "blockchain_reactor_test")
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)
	state, err := sm.MakeGenesisStateFromFile(cfg.GenesisFile())
	require.NoError(t, err)
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)
	assert.EqualValues(t, 0, bs.Base())
	assert.EqualValues(t, 0, bs.Height())
	assert.EqualValues(t, 0, bs.Size())

	_, err = bs.PruneBlocks(0)
	require.Error(t, err)

	// make more than 1000 blocks, to test batch deletions
	for h := int64(1); h <= 1500; h++ {
		state.LastBlockHeight = h - 1
		block, err := factory.MakeBlock(state, h, new(types.Commit), 0)
		require.NoError(t, err)
		partSet, err := block.MakePartSet(2)
		require.NoError(t, err)
		seenCommit := makeTestCommit(t, state, h)
		bs.SaveBlock(block, partSet, seenCommit)
	}

	assert.EqualValues(t, 1, bs.Base())
	assert.EqualValues(t, 1500, bs.Height())
	assert.EqualValues(t, 1500, bs.Size())

	prunedBlock := bs.LoadBlock(1199)

	// Check that basic pruning works
	pruned, err := bs.PruneBlocks(1200)
	require.NoError(t, err)
	assert.EqualValues(t, 1199, pruned)
	assert.EqualValues(t, 1200, bs.Base())
	assert.EqualValues(t, 1500, bs.Height())
	assert.EqualValues(t, 301, bs.Size())

	require.NotNil(t, bs.LoadBlock(1200))
	require.Nil(t, bs.LoadBlock(1199))
	require.Nil(t, bs.LoadBlockByHash(prunedBlock.Hash()))
	require.Nil(t, bs.LoadBlockCommit(1199))
	require.Nil(t, bs.LoadBlockMeta(1199))
	require.Nil(t, bs.LoadBlockPart(1199, 1))

	for i := int64(1); i < 1200; i++ {
		require.Nil(t, bs.LoadBlock(i))
	}
	for i := int64(1200); i <= 1500; i++ {
		require.NotNil(t, bs.LoadBlock(i))
	}

	// Pruning below the current base should not error
	_, err = bs.PruneBlocks(1199)
	require.NoError(t, err)

	// Pruning to the current base should work
	pruned, err = bs.PruneBlocks(1200)
	require.NoError(t, err)
	assert.EqualValues(t, 0, pruned)

	// Pruning again should work
	pruned, err = bs.PruneBlocks(1300)
	require.NoError(t, err)
	assert.EqualValues(t, 100, pruned)
	assert.EqualValues(t, 1300, bs.Base())

	// Pruning beyond the current height should error
	_, err = bs.PruneBlocks(1501)
	require.Error(t, err)

	// Pruning to the current height should work
	pruned, err = bs.PruneBlocks(1500)
	require.NoError(t, err)
	assert.EqualValues(t, 200, pruned)
	assert.Nil(t, bs.LoadBlock(1499))
	assert.NotNil(t, bs.LoadBlock(1500))
	assert.Nil(t, bs.LoadBlock(1501))
}

func TestLoadBlockMeta(t *testing.T) {
	bs, db := newInMemoryBlockStore()
	height := int64(10)
	loadMeta := func() (interface{}, error) {
		meta := bs.LoadBlockMeta(height)
		return meta, nil
	}

	// Initially no contents.
	// 1. Requesting for a non-existent blockMeta shouldn't fail
	res, _, panicErr := doFn(loadMeta)
	require.Nil(t, panicErr, "a non-existent blockMeta shouldn't cause a panic")
	require.Nil(t, res, "a non-existent blockMeta should return nil")

	// 2. Next save a corrupted blockMeta then try to load it
	err := db.Set(blockMetaKey(height), []byte("Tendermint-Meta"))
	require.NoError(t, err)
	res, _, panicErr = doFn(loadMeta)
	require.NotNil(t, panicErr, "expecting a non-nil panic")
	require.Contains(t, panicErr.Error(), "unmarshal to tmproto.BlockMeta")

	// 3. A good blockMeta serialized and saved to the DB should be retrievable
	meta := &types.BlockMeta{Header: types.Header{
		Version: version.Consensus{
			Block: version.BlockProtocol, App: 0}, Height: 1, ProposerProTxHash: tmrand.Bytes(crypto.DefaultHashSize)}}
	pbm := meta.ToProto()
	err = db.Set(blockMetaKey(height), mustEncode(pbm))
	require.NoError(t, err)
	gotMeta, _, panicErr := doFn(loadMeta)
	require.Nil(t, panicErr, "an existent and proper block should not panic")
	require.Nil(t, res, "a properly saved blockMeta should return a proper blocMeta ")
	pbmeta := meta.ToProto()
	if gmeta, ok := gotMeta.(*types.BlockMeta); ok {
		pbgotMeta := gmeta.ToProto()
		require.Equal(t, mustEncode(pbmeta), mustEncode(pbgotMeta),
			"expecting successful retrieval of previously saved blockMeta")
	}
}

func TestBlockFetchAtHeight(t *testing.T) {
	state, bs := makeStateAndBlockStore(t, t.TempDir())
	require.Equal(t, bs.Height(), int64(0), "initially the height should be zero")
	block, err := factory.MakeBlock(state, bs.Height()+1, new(types.Commit), 0)
	require.NoError(t, err)

	partSet, err := block.MakePartSet(2)
	require.NoError(t, err)
	seenCommit := makeTestCommit(t, state, block.Height)
	bs.SaveBlock(block, partSet, seenCommit)
	require.Equal(t, bs.Height(), block.Height, "expecting the new height to be changed")

	blockAtHeight := bs.LoadBlock(bs.Height())
	b1, err := block.ToProto()
	require.NoError(t, err)
	b2, err := blockAtHeight.ToProto()
	require.NoError(t, err)
	bz1 := mustEncode(b1)
	bz2 := mustEncode(b2)
	require.Equal(t, bz1, bz2)
	require.Equal(t, block.Hash(), blockAtHeight.Hash(),
		"expecting a successful load of the last saved block")

	blockAtHeightPlus1 := bs.LoadBlock(bs.Height() + 1)
	require.Nil(t, blockAtHeightPlus1, "expecting an unsuccessful load of Height()+1")
	blockAtHeightPlus2 := bs.LoadBlock(bs.Height() + 2)
	require.Nil(t, blockAtHeightPlus2, "expecting an unsuccessful load of Height()+2")
}

func TestSeenAndCanonicalCommit(t *testing.T) {
	state, store := makeStateAndBlockStore(t, t.TempDir())

	loadCommit := func() (interface{}, error) {
		meta := store.LoadSeenCommit()
		return meta, nil
	}

	// Initially no contents.
	// 1. Requesting for a non-existent blockMeta shouldn't fail
	res, _, panicErr := doFn(loadCommit)
	require.Nil(t, panicErr, "a non-existent blockMeta shouldn't cause a panic")
	require.Nil(t, res, "a non-existent blockMeta should return nil")

	// produce a few blocks and check that the correct seen and cannoncial commits
	// are persisted.
	for h := int64(3); h <= 5; h++ {
		state.LastBlockHeight = h - 1
		blockCommit := makeTestCommit(t, state, h-1)
		block, err := factory.MakeBlock(state, h, blockCommit, 0)
		require.NoError(t, err)
		partSet, err := block.MakePartSet(2)
		require.NoError(t, err)
		seenCommit := makeTestCommit(t, state, h)
		store.SaveBlock(block, partSet, seenCommit)
		c3 := store.LoadSeenCommit()
		require.NotNil(t, c3)
		require.Equal(t, h, c3.Height)
		require.Equal(t, seenCommit.Hash(), c3.Hash())
		c5 := store.LoadBlockCommit(h)
		require.Nil(t, c5)
		c6 := store.LoadBlockCommit(h - 1)
		require.Equal(t, blockCommit.Hash(), c6.Hash())
		c7 := store.LoadSeenCommitAt(h)
		require.Equal(t, seenCommit.Hash(), c7.Hash())
	}

}

func doFn(fn func() (interface{}, error)) (res interface{}, err error, panicErr error) {
	defer func() {
		if r := recover(); r != nil {
			switch e := r.(type) {
			case error:
				panicErr = e
			case string:
				panicErr = fmt.Errorf("%s", e)
			default:
				if st, ok := r.(fmt.Stringer); ok {
					panicErr = fmt.Errorf("%s", st)
				} else {
					panicErr = fmt.Errorf("%s", debug.Stack())
				}
			}
		}
	}()

	res, err = fn()
	return res, err, panicErr
}

func newBlock(hdr types.Header, lastCommit *types.Commit) *types.Block {
	return &types.Block{
		Header:     hdr,
		LastCommit: lastCommit,
	}
}

// The store holds blocks the node accepted, so loading one keeps its witness
// part set header, unlike decoding a block received from a peer.
func TestLoadBlockKeepsWitnessPartSetHeader(t *testing.T) {
	state, bs := makeStateAndBlockStore(t, t.TempDir())
	block, err := factory.MakeBlock(state, 1, new(types.Commit), 0)
	require.NoError(t, err)
	block.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: crypto.Checksum([]byte("sidecar"))}
	partSet, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	bs.SaveBlock(block, partSet, makeTestCommit(t, state, block.Height))

	loaded := bs.LoadBlock(block.Height)
	require.NotNil(t, loaded)
	require.Equal(t, block.WitnessPartSetHeader, loaded.WitnessPartSetHeader)
}

// malformedWitnessFields are encodings of Block field 6 that releases without
// segregated witness skip as an unknown field, but that do not decode as a
// witness part set header.
var malformedWitnessFields = map[string][]byte{
	"varint":           {0x30, 0x01},
	"fixed64":          {0x31, 1, 2, 3, 4, 5, 6, 7, 8},
	"fixed32":          {0x35, 1, 2, 3, 4},
	"group":            {0x33, 0x08, 0x01, 0x34},
	"nested wire type": {0x32, 0x02, 0x0a, 0x00},
	"nested truncated": {0x32, 0x01, 0x08},
	// The tag's field number is 6 once truncated to 32 bits, as decoders read it.
	"wide tag": append(gogoproto.EncodeVarint((6+1<<32)<<3), 0x01),
}

// A block committed before CONSENSUS_VERSION_3 may carry a field 6 that does
// not decode as a witness part set header; earlier releases skip it, and so
// does LoadBlock, instead of failing to read a block the chain committed.
func TestLoadBlockSkipsMalformedWitnessPartSetHeader(t *testing.T) {
	for name, field := range malformedWitnessFields {
		t.Run(name, func(t *testing.T) {
			state, bs := makeStateAndBlockStore(t, t.TempDir())
			block, err := factory.MakeBlock(state, 1, new(types.Commit), 0)
			require.NoError(t, err)
			pb, err := block.ToProto()
			require.NoError(t, err)
			legacy, err := pb.Marshal()
			require.NoError(t, err)
			partSet := types.NewPartSetFromData(append(legacy, field...), types.BlockPartSizeBytes)
			bs.SaveBlock(block, partSet, makeTestCommit(t, state, block.Height))

			var loaded *types.Block
			require.NotPanics(t, func() { loaded = bs.LoadBlock(block.Height) })
			require.NotNil(t, loaded)
			require.Nil(t, loaded.WitnessPartSetHeader)
			got, err := loaded.ToProto()
			require.NoError(t, err)
			gotBytes, err := got.Marshal()
			require.NoError(t, err)
			require.Equal(t, legacy, gotBytes)
		})
	}
}
