package store

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/cosmos/gogoproto/proto"
	"github.com/google/orderedcode"

	dbm "github.com/dashpay/tenderdash/libs/db"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

/*
BlockStore is a simple low level store for blocks.

There are three types of information stored:
  - BlockMeta:   Meta information about each block
  - Block part:  Parts of each block, aggregated w/ PartSet
  - Commit:      The commit part of each block, for gossiping precommit votes

For a block with a witness commitment it also stores the sidecar, if held, and
the witness status; see SaveBlockWithWitness.

Currently the precommit signatures are duplicated in the Block parts as
well as the Commit.  In the future this may change, perhaps by moving
the Commit data outside the Block. (TODO)

The store can be assumed to contain all contiguous blocks between base and height (inclusive).

// NOTE: BlockStore methods will panic if they encounter errors
// deserializing loaded data, indicating probable corruption on disk.
*/
type BlockStore struct {
	db dbm.DB

	// unsafeNoFsync drops the fsync from every write. See WithUnsafeNoFsync.
	unsafeNoFsync bool

	// mu serializes batch commits with multi-key WitnessBasesAt reads; writeSeq
	// increments before and after each commit so lock-free base queries retry
	// across concurrent prunes.
	mu       sync.RWMutex
	writeSeq atomic.Uint64
}

// Option configures a BlockStore at construction.
type Option func(*BlockStore)

// WithUnsafeNoFsync makes every write to the block store return before it has
// reached the disk. It exists for benchmarking: on macOS Go's File.Sync issues
// F_FULLFSYNC, which costs several milliseconds per call and swamps everything
// else in a block sync profile, while on Linux the same call is a plain fsync
// costing a fraction of that. Dropping it takes durability out of the
// measurement.
//
// Never use it on a node whose data matters: a power loss can leave the block
// store behind the application, which the replayer rejects with
// ErrAppBlockHeightTooHigh.
func WithUnsafeNoFsync() Option {
	return func(bs *BlockStore) {
		bs.unsafeNoFsync = true
	}
}

// NewBlockStore returns a new BlockStore with the given DB,
// initialized to the last height that was committed to the DB.
func NewBlockStore(db dbm.DB, opts ...Option) *BlockStore {
	bs := &BlockStore{db: db}
	for _, opt := range opts {
		opt(bs)
	}
	return bs
}

// UnsafeNoFsync reports whether this store's writes skip the fsync. It exists
// so callers that wire the store from config can assert what they built.
func (bs *BlockStore) UnsafeNoFsync() bool { return bs.unsafeNoFsync }

// writeBatch commits a batch durably, unless the store was built with
// WithUnsafeNoFsync.
func (bs *BlockStore) writeBatch(batch dbm.Batch) error {
	return bs.commitBatch(batch, true)
}

func (bs *BlockStore) commitBatch(batch dbm.Batch, syncWrite bool) error {
	bs.mu.Lock()
	bs.writeSeq.Add(1)
	defer func() {
		bs.writeSeq.Add(1)
		bs.mu.Unlock()
	}()
	if syncWrite && !bs.unsafeNoFsync {
		return batch.WriteSync()
	}
	return batch.Write()
}

// Base returns the first known contiguous block height, or 0 for empty block stores.
func (bs *BlockStore) Base() int64 {
	iter, err := bs.db.Iterator(
		blockMetaKey(1),
		blockMetaKey(1<<63-1),
	)
	if err != nil {
		panic(err)
	}
	defer iter.Close()

	if iter.Valid() {
		height, err := decodeBlockMetaKey(iter.Key())
		if err == nil {
			return height
		}
	}
	if err := iter.Error(); err != nil {
		panic(err)
	}

	return 0
}

// Height returns the last known contiguous block height, or 0 for empty block stores.
func (bs *BlockStore) Height() int64 {
	iter, err := bs.db.ReverseIterator(
		blockMetaKey(1),
		blockMetaKey(1<<63-1),
	)
	if err != nil {
		panic(err)
	}
	defer iter.Close()

	if iter.Valid() {
		height, err := decodeBlockMetaKey(iter.Key())
		if err == nil {
			return height
		}
	}
	if err := iter.Error(); err != nil {
		panic(err)
	}

	return 0
}

func (bs *BlockStore) CoreChainLockedHeight() uint32 {
	block := bs.LoadBlock(bs.Height())
	if block != nil {
		return block.CoreChainLockedHeight
	}
	return 0
}

// Size returns the number of blocks in the block store.
func (bs *BlockStore) Size() int64 {
	height := bs.Height()
	if height == 0 {
		return 0
	}
	return height + 1 - bs.Base()
}

// LoadBase atomically loads the base block meta, or returns nil if no base is found.
func (bs *BlockStore) LoadBaseMeta() *types.BlockMeta {
	iter, err := bs.db.Iterator(
		blockMetaKey(1),
		blockMetaKey(1<<63-1),
	)
	if err != nil {
		return nil
	}
	defer iter.Close()

	if iter.Valid() {
		var pbbm = new(tmproto.BlockMeta)
		err = proto.Unmarshal(iter.Value(), pbbm)
		if err != nil {
			panic(fmt.Errorf("unmarshal to tmproto.BlockMeta: %w", err))
		}

		blockMeta, err := types.BlockMetaFromProto(pbbm)
		if err != nil {
			panic(fmt.Errorf("error from proto blockMeta: %w", err))
		}

		return blockMeta
	}

	return nil
}

// LoadBlock returns the block with the given height.
// If no block is found for that height, it returns nil.
// The block keeps the Block.WitnessPartSetHeader of its stored bytes, which a
// block saved in its received, legacy view may carry without any witness status
// or gap keys, unless that field does not decode: the block then has none.
// Callers filter a loaded block's witness fields by the consensus version in
// force at its height.
func (bs *BlockStore) LoadBlock(height int64) *types.Block {
	var blockMeta = bs.LoadBlockMeta(height)
	if blockMeta == nil {
		return nil
	}

	pbb := new(tmproto.Block)
	buf := []byte{}
	for i := 0; i < int(blockMeta.BlockID.PartSetHeader.Total); i++ {
		part := bs.LoadBlockPart(height, i)
		// If the part is missing (e.g. since it has been deleted after we
		// loaded the block meta) we consider the whole block to be missing.
		if part == nil {
			return nil
		}
		buf = append(buf, part.Bytes...)
	}
	if ok, err := pbb.UnmarshalLenient(buf); !ok {
		// NOTE: The existence of meta should imply the existence of the
		// block. So, make sure meta is only saved after blocks are saved.
		panic(fmt.Errorf("error reading block: %w", err))
	}

	block, err := types.BlockFromProto(pbb)
	if err != nil {
		panic(fmt.Errorf("error from proto block: %w", err))
	}

	return block
}

// LoadBlockByHash returns the block with the given hash.
// If no block is found for that hash, it returns nil.
// Panics if it fails to parse height associated with the given hash.
func (bs *BlockStore) LoadBlockByHash(hash []byte) *types.Block {
	bz, err := bs.db.Get(blockHashKey(hash))
	if err != nil {
		panic(err)
	}
	if len(bz) == 0 {
		return nil
	}

	s := string(bz)
	height, err := strconv.ParseInt(s, 10, 64)

	if err != nil {
		panic(fmt.Sprintf("failed to extract height from %s: %v", s, err))
	}
	return bs.LoadBlock(height)
}

// LoadBlockMetaByHash returns the blockmeta who's header corresponds to the given
// hash. If none is found, returns nil.
func (bs *BlockStore) LoadBlockMetaByHash(hash []byte) *types.BlockMeta {
	bz, err := bs.db.Get(blockHashKey(hash))
	if err != nil {
		panic(err)
	}
	if len(bz) == 0 {
		return nil
	}

	s := string(bz)
	height, err := strconv.ParseInt(s, 10, 64)

	if err != nil {
		panic(fmt.Sprintf("failed to extract height from %s: %v", s, err))
	}
	return bs.LoadBlockMeta(height)
}

// LoadBlockPart returns the Part at the given index
// from the block at the given height.
// If no part is found for the given height and index, it returns nil.
func (bs *BlockStore) LoadBlockPart(height int64, index int) *types.Part {
	return bs.loadPart(blockPartKey(height, index))
}

func (bs *BlockStore) loadPart(key []byte) *types.Part {
	part, err := bs.readPart(key)
	if err != nil {
		panic(err)
	}
	return part
}

// readPart returns the part stored at key, or nil. A database read error is
// returned as is; a part that does not decode is an ErrCorruptRecord.
func (bs *BlockStore) readPart(key []byte) (*types.Part, error) {
	var pbpart = new(tmproto.Part)

	bz, err := bs.db.Get(key)
	if err != nil {
		return nil, err
	}
	if len(bz) == 0 {
		return nil, nil
	}

	err = proto.Unmarshal(bz, pbpart)
	if err != nil {
		return nil, corruptRecordError{fmt.Errorf("unmarshal to tmproto.Part failed: %w", err)}
	}
	part, err := types.PartFromProto(pbpart)
	if err != nil {
		return nil, corruptRecordError{fmt.Errorf("error reading block part: %w", err)}
	}

	return part, nil
}

// LoadBlockMeta returns the BlockMeta for the given height.
// If no block is found for the given height, it returns nil.
func (bs *BlockStore) LoadBlockMeta(height int64) *types.BlockMeta {
	var pbbm = new(tmproto.BlockMeta)
	bz, err := bs.db.Get(blockMetaKey(height))

	if err != nil {
		panic(err)
	}

	if len(bz) == 0 {
		return nil
	}

	err = proto.Unmarshal(bz, pbbm)
	if err != nil {
		panic(fmt.Errorf("unmarshal to tmproto.BlockMeta: %w", err))
	}

	blockMeta, err := types.BlockMetaFromProto(pbbm)
	if err != nil {
		panic(fmt.Errorf("error from proto blockMeta: %w", err))
	}

	return blockMeta
}

// LoadBlockCommit returns the Commit for the given height.
// This commit consists of the +2/3 and other Precommit-votes for block at `height`,
// and it comes from the block.LastCommit for `height+1`.
// If no commit is found for the given height, it returns nil.
func (bs *BlockStore) LoadBlockCommit(height int64) *types.Commit {
	bz, err := bs.db.Get(blockCommitKey(height))
	if err != nil {
		panic(err)
	}
	return mustDecodeCommit(bz)
}

func (bs *BlockStore) LoadSeenCommitAt(height int64) *types.Commit {
	bz, err := bs.db.Get(seenCommitAtKey(height))
	if err != nil {
		panic(err)
	}
	return mustDecodeCommit(bz)
}

// LoadSeenCommit returns the last locally seen Commit before being
// cannonicalized. This is useful when we've seen a commit, but there
// has not yet been a new block at `height + 1` that includes this
// commit in its block.LastCommit.
func (bs *BlockStore) LoadSeenCommit() *types.Commit {
	var pbc = new(tmproto.Commit)
	bz, err := bs.db.Get(seenCommitKey())
	if err != nil {
		panic(err)
	}
	if len(bz) == 0 {
		return nil
	}
	err = proto.Unmarshal(bz, pbc)
	if err != nil {
		panic(fmt.Errorf("error reading block seen commit: %w", err))
	}

	commit, err := types.CommitFromProto(pbc)
	if err != nil {
		panic(fmt.Errorf("converting seen commit: %w", err))
	}
	return commit
}

// PruneBlocks removes block up to (but not including) a height, with their sidecars and
// witness statuses. It returns the number of blocks pruned.
func (bs *BlockStore) PruneBlocks(height int64) (uint64, error) {
	if height <= 0 {
		return 0, fmt.Errorf("height must be greater than 0")
	}

	if height > bs.Height() {
		return 0, fmt.Errorf("height must be equal to or less than the latest height %d", bs.Height())
	}

	// when removing the block meta, use the hash to remove the hash key at the same time
	removeBlockHash := func(key, value []byte, batch dbm.Batch) error {
		// unmarshal block meta
		var pbbm = new(tmproto.BlockMeta)
		err := proto.Unmarshal(value, pbbm)
		if err != nil {
			return fmt.Errorf("unmarshal to tmproto.BlockMeta: %w", err)
		}

		blockMeta, err := types.BlockMetaFromProto(pbbm)
		if err != nil {
			return fmt.Errorf("error from proto blockMeta: %w", err)
		}

		// delete the hash key corresponding to the block meta's hash
		if err := batch.Delete(blockHashKey(blockMeta.BlockID.Hash)); err != nil {
			return fmt.Errorf("failed to delete hash key: %X: %w", blockHashKey(blockMeta.BlockID.Hash), err)
		}

		return nil
	}

	// remove block meta first as this is used to indicate whether the block exists.
	// For this reason, we also use ony block meta as a measure of the amount of blocks pruned
	pruned, err := bs.pruneRange(blockMetaKey(0), blockMetaKey(height), removeBlockHash)
	if err != nil {
		return pruned, err
	}

	if _, err := bs.pruneRange(blockPartKey(0, 0), blockPartKey(height, 0), nil); err != nil {
		return pruned, err
	}

	if _, err := bs.pruneRange(blockCommitKey(0), blockCommitKey(height), nil); err != nil {
		return pruned, err
	}

	if err := bs.pruneWitness(height); err != nil {
		return pruned, err
	}

	return pruned, nil
}

// SaveBlockSeed saves a verified seed of the block at its height, and drops the
// ones before it: from then on the block after carries them.
func (bs *BlockStore) SaveBlockSeed(seed *types.BlockSeed) error {
	bz, err := proto.Marshal(seed.ToProto())
	if err != nil {
		return fmt.Errorf("unable to marshal block seed: %w", err)
	}
	batch := bs.db.NewBatch()
	defer batch.Close()
	it, err := bs.db.Iterator(blockSeedKey(0), blockSeedKey(seed.Height))
	if err != nil {
		return err
	}
	for ; it.Valid(); it.Next() {
		if err := batch.Delete(bytes.Clone(it.Key())); err != nil {
			return errors.Join(err, it.Close())
		}
	}
	if err := errors.Join(it.Error(), it.Close()); err != nil {
		return err
	}
	if err := batch.Set(blockSeedKey(seed.Height), bz); err != nil {
		return err
	}
	return bs.writeBatch(batch)
}

// LoadBlockSeed returns the saved seed of the block at height, or nil.
func (bs *BlockStore) LoadBlockSeed(height int64) *types.BlockSeed {
	bz, err := bs.db.Get(blockSeedKey(height))
	if err != nil {
		panic(err)
	}
	if len(bz) == 0 {
		return nil
	}
	pb := new(tmproto.BlockSeed)
	if err := proto.Unmarshal(bz, pb); err != nil {
		panic(fmt.Errorf("error reading block seed: %w", err))
	}
	seed, err := types.BlockSeedFromProto(pb)
	if err != nil {
		panic(fmt.Errorf("error from proto block seed: %w", err))
	}
	return seed
}

// DeleteBlock removes the block at the given height, including its parts, commit, sidecar
// and witness status.
// It returns the number of blocks removed, which is always 1 in this case.
func (bs *BlockStore) DeleteBlock(height int64) (uint64, error) {
	if height <= 0 {
		return 0, fmt.Errorf("height must be greater than 0")
	}

	// Check if block exists at this height
	blockMeta := bs.LoadBlockMeta(height)
	if blockMeta == nil {
		return 0, fmt.Errorf("block at height %d does not exist", height)
	}

	batch := bs.db.NewBatch()
	defer batch.Close()

	// Delete the hash key corresponding to the block meta's hash
	if err := batch.Delete(blockHashKey(blockMeta.BlockID.Hash)); err != nil {
		return 0, fmt.Errorf("failed to delete hash key: %X: %w", blockHashKey(blockMeta.BlockID.Hash), err)
	}

	// Delete block meta
	if err := batch.Delete(blockMetaKey(height)); err != nil {
		return 0, fmt.Errorf("failed to delete block meta at height %d: %w", height, err)
	}

	// Delete block parts
	for i := 0; i < int(blockMeta.BlockID.PartSetHeader.Total); i++ {
		if err := batch.Delete(blockPartKey(height, i)); err != nil {
			return 0, fmt.Errorf("failed to delete block part at height %d, index %d: %w", height, i, err)
		}
	}

	// Delete block commit
	if err := batch.Delete(blockCommitKey(height)); err != nil {
		return 0, fmt.Errorf("failed to delete block commit at height %d: %w", height, err)
	}

	// Delete seen commit at this height if it exists
	if err := batch.Delete(seenCommitAtKey(height)); err != nil {
		return 0, fmt.Errorf("failed to delete seen commit at height %d: %w", height, err)
	}

	if err := batch.Delete(blockSeedKey(height)); err != nil {
		return 0, fmt.Errorf("failed to delete block seed at height %d: %w", height, err)
	}

	if err := bs.deleteWitnessToBatch(batch, height); err != nil {
		return 0, fmt.Errorf("failed to delete witness data at height %d: %w", height, err)
	}

	// Write all deletions atomically
	if err := bs.writeBatch(batch); err != nil {
		return 0, fmt.Errorf("failed to write deletions for height %d: %w", height, err)
	}

	return 1, nil
}

// pruneRange is a generic function for deleting a range of values based on the lowest
// height up to but excluding retainHeight. For each key/value pair, an optional hook can be
// executed before the deletion itself is made. pruneRange will use batch delete to delete
// keys in batches of at most 1000 keys.
func (bs *BlockStore) pruneRange(
	start []byte,
	end []byte,
	preDeletionHook func(key, value []byte, batch dbm.Batch) error,
) (uint64, error) {
	var (
		err         error
		pruned      uint64
		totalPruned uint64
	)

	batch := bs.db.NewBatch()
	defer batch.Close()

	pruned, start, err = bs.batchDelete(batch, start, end, preDeletionHook)
	if err != nil {
		return totalPruned, err
	}

	// loop until we have finished iterating over all the keys by writing, opening a new batch
	// and incrementing through the next range of keys.
	for !bytes.Equal(start, end) {
		if err := bs.commitBatch(batch, false); err != nil {
			return totalPruned, err
		}

		totalPruned += pruned

		if err := batch.Close(); err != nil {
			return totalPruned, err
		}

		batch = bs.db.NewBatch()

		pruned, start, err = bs.batchDelete(batch, start, end, preDeletionHook)
		if err != nil {
			return totalPruned, err
		}
	}

	// once we looped over all keys we do a final flush to disk
	if err := bs.writeBatch(batch); err != nil {
		return totalPruned, err
	}
	totalPruned += pruned
	return totalPruned, nil
}

// batchDelete runs an iterator over a set of keys, first preforming a pre deletion hook before adding it to the batch.
// The function ends when either 1000 keys have been added to the batch or the iterator has reached the end.
func (bs *BlockStore) batchDelete(
	batch dbm.Batch,
	start, end []byte,
	preDeletionHook func(key, value []byte, batch dbm.Batch) error,
) (uint64, []byte, error) {
	var pruned uint64
	iter, err := bs.db.Iterator(start, end)
	if err != nil {
		return pruned, start, err
	}
	defer iter.Close()

	for ; iter.Valid(); iter.Next() {
		key := iter.Key()
		if preDeletionHook != nil {
			if err := preDeletionHook(key, iter.Value(), batch); err != nil {
				return 0, start, fmt.Errorf("pruning error at key %X: %w", iter.Key(), err)
			}
		}

		if err := batch.Delete(key); err != nil {
			return 0, start, fmt.Errorf("pruning error at key %X: %w", iter.Key(), err)
		}

		pruned++
		if pruned == 1000 {
			return pruned, iter.Key(), iter.Error()
		}
	}

	return pruned, end, iter.Error()
}

// SaveBlock persists the given block, blockParts, and seenCommit to the underlying db.
// blockParts: Must be parts of the block
// seenCommit: The +2/3 precommits that were seen which committed at height.
//
//	If all the nodes restart after committing a block,
//	we need this to reload the precommits to catch-up nodes to the
//	most recent height.  Otherwise they'd stall at H-1.
//
// Witness keys follow block.WitnessPartSetHeader of the block passed in, never
// the bytes of blockParts.
func (bs *BlockStore) SaveBlock(block *types.Block, blockParts *types.PartSet, seenCommit *types.Commit) {
	if block == nil {
		panic("BlockStore can only save a non-nil block")
	}
	if err := bs.saveBlock(block, blockParts, seenCommit, nil, WitnessStatusNone); err != nil {
		panic(err)
	}
}

// saveBlock writes the block and, if it has a witness commitment, its witness
// keys in one batch.
func (bs *BlockStore) saveBlock(
	block *types.Block,
	blockParts *types.PartSet,
	seenCommit *types.Commit,
	witnessParts *types.PartSet,
	status WitnessStatus,
) error {
	batch := bs.db.NewBatch()
	defer batch.Close()
	if err := bs.saveBlockToBatch(batch, block, blockParts, seenCommit); err != nil {
		return err
	}
	if block.WitnessPartSetHeader != nil {
		if err := saveWitnessToBatch(batch, block.Height, witnessParts, status); err != nil {
			return err
		}
	}
	if err := bs.writeBatch(batch); err != nil {
		return err
	}
	return batch.Close()
}

func (bs *BlockStore) saveBlockToBatch(batch dbm.Batch, block *types.Block, blockParts *types.PartSet, seenCommit *types.Commit) error {
	if block == nil {
		panic("BlockStore can only save a non-nil block")
	}

	height := block.Height
	hash := block.Hash()

	if g, w := height, bs.Height()+1; bs.Base() > 0 && g != w {
		return fmt.Errorf("BlockStore can only save contiguous blocks. Wanted %v, got %v", w, g)
	}
	if !blockParts.IsComplete() {
		return errors.New("BlockStore can only save complete block part sets")
	}
	if height != seenCommit.Height {
		return fmt.Errorf("BlockStore cannot save seen commit of a different height (block: %d, commit: %d)", height, seenCommit.Height)
	}

	// Save block parts. This must be done before the block meta, since callers
	// typically load the block meta first as an indication that the block exists
	// and then go on to load block parts - we must make sure the block is
	// complete as soon as the block meta is written.
	for i := 0; i < int(blockParts.Total()); i++ {
		part := blockParts.GetPart(i)
		bs.saveBlockPart(height, i, part, batch)
	}

	blockMeta := types.NewBlockMeta(block, blockParts, seenCommit.Round)
	pbm := blockMeta.ToProto()
	if pbm == nil {
		return errors.New("nil blockmeta")
	}

	metaBytes := mustEncode(pbm)
	if err := batch.Set(blockMetaKey(height), metaBytes); err != nil {
		return err
	}

	if err := batch.Set(blockHashKey(hash), []byte(fmt.Sprintf("%d", height))); err != nil {
		return err
	}

	pbc := block.LastCommit.ToProto()
	blockCommitBytes := mustEncode(pbc)
	if err := batch.Set(blockCommitKey(height-1), blockCommitBytes); err != nil {
		return err
	}

	// Save seen commit (seen +2/3 precommits for block)
	pbsc := seenCommit.ToProto()
	seenCommitBytes := mustEncode(pbsc)
	if err := batch.Set(seenCommitKey(), seenCommitBytes); err != nil {
		return err
	}

	// stores seen-commit at height, because tendermint does the same but only for extended commit
	if err := batch.Set(seenCommitAtKey(height), seenCommitBytes); err != nil {
		return err
	}

	return nil
}

func (bs *BlockStore) saveBlockPart(height int64, index int, part *types.Part, batch dbm.Batch) {
	pbp, err := part.ToProto()
	if err != nil {
		panic(fmt.Errorf("unable to make part into proto: %w", err))
	}
	partBytes := mustEncode(pbp)
	if err := batch.Set(blockPartKey(height, index), partBytes); err != nil {
		panic(err)
	}
}

// SaveSeenCommit saves a seen commit, used by e.g. the state sync reactor when bootstrapping node.
func (bs *BlockStore) SaveSeenCommit(seenCommit *types.Commit) error {
	pbc := seenCommit.ToProto()
	seenCommitBytes, err := proto.Marshal(pbc)
	if err != nil {
		return fmt.Errorf("unable to marshal commit: %w", err)
	}
	return bs.db.Set(seenCommitKey(), seenCommitBytes)
}

// SaveSignedHeader saves a signed header without its block, as state sync
// backfill does. Callers save signed headers only below every full block:
// backfill runs downward from the snapshot height before the first block is
// saved. WitnessBase and ValidatedBase rely on this to find the lowest full block.
func (bs *BlockStore) SaveSignedHeader(sh *types.SignedHeader, blockID types.BlockID) error {
	// first check that the block store doesn't already have the block
	bz, err := bs.db.Get(blockMetaKey(sh.Height))
	if err != nil {
		return err
	}
	if bz != nil {
		return fmt.Errorf("block at height %d already saved", sh.Height)
	}

	// FIXME: saving signed headers although necessary for proving evidence,
	// doesn't have complete parity with block meta's thus block size and num
	// txs are filled with negative numbers. We should aim to find a solution to
	// this.
	blockMeta := &types.BlockMeta{
		BlockID:   blockID,
		BlockSize: -1,
		Header:    *sh.Header,
		NumTxs:    -1,
	}

	batch := bs.db.NewBatch()

	pbm := blockMeta.ToProto()
	metaBytes := mustEncode(pbm)
	if err := batch.Set(blockMetaKey(sh.Height), metaBytes); err != nil {
		return fmt.Errorf("unable to save block meta: %w", err)
	}

	pbc := sh.Commit.ToProto()
	blockCommitBytes := mustEncode(pbc)
	if err := batch.Set(blockCommitKey(sh.Height), blockCommitBytes); err != nil {
		return fmt.Errorf("unable to save commit: %w", err)
	}

	if err := bs.writeBatch(batch); err != nil {
		return err
	}

	return batch.Close()
}

func (bs *BlockStore) Close() error {
	return bs.db.Close()
}

//---------------------------------- KEY ENCODING -----------------------------------------

// key prefixes
// NB: Before modifying these, cross-check them with those in
// * internal/store/store.go    [0..4, 13, 15..18, 21]
// * internal/state/store.go    [5..8, 14, 19..20]
// * internal/evidence/pool.go  [9..10]
// * light/store/db/db.go       [11..12]
// TODO(thane): Move all these to their own package.
// TODO: what about these (they already collide):
// * scripts/scmigrate/migrate.go [3] --> Looks OK, as it is also called "SeenCommit"
// * internal/p2p/peermanager.go  [1]
const (
	// prefixes are unique across all tm db's
	prefixBlockMeta    = int64(0)
	prefixBlockPart    = int64(1)
	prefixBlockCommit  = int64(2)
	prefixSeenCommit   = int64(3)
	prefixBlockHash    = int64(4)
	prefixSeenCommitAt = int64(13)
	prefixBlockSeed    = int64(21)

	prefixWitnessPart         = int64(15)
	prefixWitnessStatus       = int64(16)
	prefixWitnessNotHeld      = int64(17)
	prefixWitnessNotValidated = int64(18)
)

func blockMetaKey(height int64) []byte {
	key, err := orderedcode.Append(nil, prefixBlockMeta, height)
	if err != nil {
		panic(err)
	}
	return key
}

func decodeBlockMetaKey(key []byte) (height int64, err error) {
	var prefix int64
	remaining, err := orderedcode.Parse(string(key), &prefix, &height)
	if err != nil {
		return
	}
	if len(remaining) != 0 {
		return -1, fmt.Errorf("expected complete key but got remainder: %s", remaining)
	}
	if prefix != prefixBlockMeta {
		return -1, fmt.Errorf("incorrect prefix. Expected %v, got %v", prefixBlockMeta, prefix)
	}
	return
}

func blockPartKey(height int64, partIndex int) []byte {
	key, err := orderedcode.Append(nil, prefixBlockPart, height, int64(partIndex))
	if err != nil {
		panic(err)
	}
	return key
}

func blockCommitKey(height int64) []byte {
	key, err := orderedcode.Append(nil, prefixBlockCommit, height)
	if err != nil {
		panic(err)
	}
	return key
}

func seenCommitKey() []byte {
	key, err := orderedcode.Append(nil, prefixSeenCommit)
	if err != nil {
		panic(err)
	}
	return key
}

func blockSeedKey(height int64) []byte {
	key, err := orderedcode.Append(nil, prefixBlockSeed, height)
	if err != nil {
		panic(err)
	}
	return key
}

func seenCommitAtKey(height int64) []byte {
	key, err := orderedcode.Append(nil, prefixSeenCommitAt, height)
	if err != nil {
		panic(err)
	}
	return key
}

func blockHashKey(hash []byte) []byte {
	key, err := orderedcode.Append(nil, prefixBlockHash, string(hash))
	if err != nil {
		panic(err)
	}
	return key
}

//-----------------------------------------------------------------------------

// mustEncode proto encodes a proto.message and panics if fails
func mustEncode(pb proto.Message) []byte {
	bz, err := proto.Marshal(pb)
	if err != nil {
		panic(fmt.Errorf("unable to marshal: %w", err))
	}
	return bz
}

func mustDecodeCommit(bz []byte) *types.Commit {
	if len(bz) == 0 {
		return nil
	}
	var pbc = new(tmproto.Commit)
	err := proto.Unmarshal(bz, pbc)
	if err != nil {
		panic(fmt.Errorf("error reading block commit: %w", err))
	}
	commit, err := types.CommitFromProto(pbc)
	if err != nil {
		panic(fmt.Errorf("converting commit from proto: %w", err))
	}
	return commit
}
