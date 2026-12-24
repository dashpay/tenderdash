package store

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"

	"github.com/cosmos/gogoproto/proto"
	"github.com/google/orderedcode"

	dbm "github.com/dashpay/tenderdash/libs/db"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// WitnessStatus records how this node processed the witnesses of a stored
// block. The status and gap keys follow the block passed to SaveBlock or
// SaveBlockWithWitness. A block decoded below CONSENSUS_VERSION_3 leaves
// its witness commitment out, so it has WitnessStatusNone even if its stored bytes
// contain a commitment.
type WitnessStatus = types.WitnessStatus

const (
	WitnessStatusNone      = types.WitnessStatusNone
	WitnessStatusValidated = types.WitnessStatusValidated
	WitnessStatusOmitted   = types.WitnessStatusOmitted
)

// maxLowestFullBlockSearches bounds the retries of lowestFullBlockHeight under
// concurrent saves and prunes.
const maxLowestFullBlockSearches = 8

// gapMarker is the value of a witness gap key. It is not empty because backends
// disagree on whether an empty value exists.
var gapMarker = []byte{1}

// SaveBlockWithWitness saves a block as SaveBlock does and, for a block with a
// witness commitment, its sidecar and witness status, all in one atomic write.
//
// A block without Block.WitnessPartSetHeader takes no witnessParts and
// WitnessStatusNone; it is stored exactly as SaveBlock stores it. A block with
// one takes WitnessStatusValidated with its sidecar — a complete part set whose
// header equals the commitment — or WitnessStatusOmitted with nil witnessParts.
// Nothing is written when an error is returned.
func (bs *BlockStore) SaveBlockWithWitness(
	block *types.Block,
	blockParts *types.PartSet,
	seenCommit *types.Commit,
	witnessParts *types.PartSet,
	status WitnessStatus,
) error {
	if err := checkWitnessToSave(block, witnessParts, status); err != nil {
		return err
	}
	return bs.saveBlock(block, blockParts, seenCommit, witnessParts, status)
}

func checkWitnessToSave(block *types.Block, witnessParts *types.PartSet, status WitnessStatus) error {
	if block == nil {
		return errors.New("cannot save a nil block with its witnesses")
	}
	commitment := block.WitnessPartSetHeader
	switch {
	case commitment == nil:
		if witnessParts != nil || status != WitnessStatusNone {
			return fmt.Errorf("block %d has no witness commitment, but a sidecar or the witness status %v was given",
				block.Height, status)
		}
	case status != WitnessStatusValidated && status != WitnessStatusOmitted:
		return fmt.Errorf("block %d has a witness commitment and needs the witness status validated or omitted, got %v",
			block.Height, status)
	case status == WitnessStatusOmitted:
		if witnessParts != nil {
			return fmt.Errorf("block %d cannot be saved as omitted with a sidecar", block.Height)
		}
	case witnessParts == nil:
		return fmt.Errorf("block %d cannot be saved as validated without its sidecar", block.Height)
	case !witnessParts.IsComplete():
		return fmt.Errorf("sidecar of block %d is incomplete", block.Height)
	case !witnessParts.Header().Equals(*commitment):
		return fmt.Errorf("sidecar of block %d does not match its witness commitment: got %v, want %v",
			block.Height, witnessParts.Header(), *commitment)
	}
	return nil
}

// saveWitnessToBatch adds the sidecar, if held, the witness status and the gap
// keys of the block at height, which has a witness commitment, to batch.
func saveWitnessToBatch(batch dbm.Batch, height int64, witnessParts *types.PartSet, status WitnessStatus) error {
	if witnessParts == nil {
		if err := batch.Set(witnessGapKey(prefixWitnessNotHeld, height), gapMarker); err != nil {
			return err
		}
	} else {
		for i := 0; i < int(witnessParts.Total()); i++ {
			pbp, err := witnessParts.GetPart(i).ToProto()
			if err != nil {
				return fmt.Errorf("encode witness part %d of block %d: %w", i, height, err)
			}
			if err := batch.Set(witnessPartKey(height, i), mustEncode(pbp)); err != nil {
				return err
			}
		}
	}
	if status != WitnessStatusNone {
		if err := batch.Set(witnessStatusKey(height), []byte{byte(status)}); err != nil {
			return err
		}
	}
	if status != WitnessStatusValidated {
		if err := batch.Set(witnessGapKey(prefixWitnessNotValidated, height), gapMarker); err != nil {
			return err
		}
	}
	return nil
}

// deleteWitnessToBatch adds the deletion of every witness key of height to batch.
func (bs *BlockStore) deleteWitnessToBatch(batch dbm.Batch, height int64) error {
	keys := [][]byte{
		witnessStatusKey(height),
		witnessGapKey(prefixWitnessNotHeld, height),
		witnessGapKey(prefixWitnessNotValidated, height),
	}
	for _, key := range keys {
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	iter, err := bs.db.Iterator(witnessPartKey(height, 0), witnessPartKey(height+1, 0))
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		if err := batch.Delete(iter.Key()); err != nil {
			return err
		}
	}
	return iter.Error()
}

// pruneWitness deletes the witness keys of every height below height.
func (bs *BlockStore) pruneWitness(height int64) error {
	ranges := [][2][]byte{
		{witnessPartKey(0, 0), witnessPartKey(height, 0)},
		{witnessStatusKey(0), witnessStatusKey(height)},
		{witnessGapKey(prefixWitnessNotHeld, 0), witnessGapKey(prefixWitnessNotHeld, height)},
		{witnessGapKey(prefixWitnessNotValidated, 0), witnessGapKey(prefixWitnessNotValidated, height)},
	}
	for _, r := range ranges {
		if _, err := bs.pruneRange(r[0], r[1], nil); err != nil {
			return err
		}
	}
	return nil
}

// ErrCorruptRecord marks a stored record whose bytes do not decode.
var ErrCorruptRecord = errors.New("corrupt store record")

// corruptRecordError is a record that does not decode. Its message is the
// cause's alone, so the panics of the Load methods read as they always did.
type corruptRecordError struct{ err error }

func (e corruptRecordError) Error() string   { return e.err.Error() }
func (e corruptRecordError) Unwrap() []error { return []error{ErrCorruptRecord, e.err} }

// sidecarPruneBatchKeys is the number of witness parts after which
// PruneSidecars writes its batch. A sidecar is never split between batches.
var sidecarPruneBatchKeys = 1000

// PruneSidecars deletes every sidecar the store holds for a block below height,
// and records each such block as one whose sidecar is not held, both in the same
// atomic write. Blocks and their witness statuses do not change. It returns the
// number of sidecars deleted.
func (bs *BlockStore) PruneSidecars(height int64) (uint64, error) {
	if height <= 0 {
		return 0, fmt.Errorf("height must be greater than 0")
	}
	var pruned uint64
	start := witnessPartKey(0, 0)
	for {
		heights, next, err := bs.pruneSidecarsBatch(start, witnessPartKey(height, 0))
		pruned += heights
		if err != nil || next == nil {
			return pruned, err
		}
		start = next
	}
}

// pruneSidecarsBatch deletes the sidecars whose parts lie from start up to end,
// whole sidecars until the batch holds sidecarPruneBatchKeys parts, in one
// write. It returns the number of sidecars deleted and the key to continue
// from, or nil when it reached end.
func (bs *BlockStore) pruneSidecarsBatch(start, end []byte) (uint64, []byte, error) {
	batch := bs.db.NewBatch()
	defer batch.Close()
	var (
		pruned uint64
		parts  int
		last   int64 = -1
		next   []byte
	)
	err := func() error {
		iter, err := bs.db.Iterator(start, end)
		if err != nil {
			return err
		}
		defer iter.Close()
		for ; iter.Valid(); iter.Next() {
			var prefix, height, index int64
			if _, err := orderedcode.Parse(string(iter.Key()), &prefix, &height, &index); err != nil {
				return fmt.Errorf("decode witness part key %X: %w", iter.Key(), err)
			}
			if height != last {
				if parts >= sidecarPruneBatchKeys {
					next = append([]byte(nil), iter.Key()...)
					return nil
				}
				if err := batch.Set(witnessGapKey(prefixWitnessNotHeld, height), gapMarker); err != nil {
					return err
				}
				last = height
				pruned++
			}
			if err := batch.Delete(iter.Key()); err != nil {
				return err
			}
			parts++
		}
		return iter.Error()
	}()
	if err != nil || pruned == 0 {
		return 0, nil, err
	}
	if err := bs.writeBatch(batch); err != nil {
		return 0, nil, err
	}
	return pruned, next, nil
}

// LoadWitnessStatus returns the witness status recorded for the block at
// height, or WitnessStatusNone. It panics where ReadWitnessStatus fails.
func (bs *BlockStore) LoadWitnessStatus(height int64) WitnessStatus {
	status, err := bs.ReadWitnessStatus(height)
	if err != nil {
		panic(err)
	}
	return status
}

// ReadWitnessStatus returns the witness status recorded for the block at
// height, or WitnessStatusNone. A database read error is returned as is; a
// stored status that does not decode is an ErrCorruptRecord.
func (bs *BlockStore) ReadWitnessStatus(height int64) (WitnessStatus, error) {
	bz, err := bs.db.Get(witnessStatusKey(height))
	if err != nil {
		return WitnessStatusNone, err
	}
	if len(bz) == 0 {
		return WitnessStatusNone, nil
	}
	if status := WitnessStatus(bz[0]); len(bz) == 1 &&
		(status == WitnessStatusValidated || status == WitnessStatusOmitted) {
		return status, nil
	}
	return WitnessStatusNone, corruptRecordError{fmt.Errorf("invalid witness status %X stored for height %d", bz, height)}
}

// LoadWitnessPart returns the part at index of the sidecar of the block at
// height, or nil if the store does not hold it.
func (bs *BlockStore) LoadWitnessPart(height int64, index int) *types.Part {
	return bs.loadPart(witnessPartKey(height, index))
}

// ReadWitnessPart is LoadWitnessPart returning, instead of panicking, a
// database read error as is and a part that does not decode as an
// ErrCorruptRecord.
func (bs *BlockStore) ReadWitnessPart(height int64, index int) (*types.Part, error) {
	return bs.readPart(witnessPartKey(height, index))
}

// LoadWitnessData returns the sidecar of the block at height as the bytes that
// were committed, or nil if the store does not hold it. It panics where
// ReadWitnessData fails.
func (bs *BlockStore) LoadWitnessData(height int64) []byte {
	sidecar, err := bs.ReadWitnessData(height)
	if err != nil {
		panic(err)
	}
	return sidecar
}

// ReadWitnessData is LoadWitnessData returning the errors of ReadWitnessPart
// instead of panicking.
func (bs *BlockStore) ReadWitnessData(height int64) ([]byte, error) {
	first, err := bs.ReadWitnessPart(height, 0)
	if err != nil || first == nil {
		return nil, err
	}
	sidecar := append([]byte(nil), first.Bytes...)
	for i := 1; int64(i) < first.Proof.Total; i++ {
		part, err := bs.ReadWitnessPart(height, i)
		if err != nil || part == nil {
			return nil, err
		}
		sidecar = append(sidecar, part.Bytes...)
	}
	return sidecar, nil
}

// WitnessBase returns one above the highest stored block that has a witness
// commitment and whose sidecar the store does not hold, or the lowest full
// block if there is none. ok is false when the store holds no full block.
func (bs *BlockStore) WitnessBase() (base int64, ok bool) {
	return bs.witnessBase(prefixWitnessNotHeld)
}

// ValidatedBase returns one above the highest stored block that has a witness
// commitment and whose witness status is not validated, or the lowest full
// block if there is none. ok is false when the store holds no full block.
func (bs *BlockStore) ValidatedBase() (base int64, ok bool) {
	return bs.witnessBase(prefixWitnessNotValidated)
}

// WitnessBasesAt returns the witness base and validated base as of maxHeight
// from one consistent view of the store. ok is false when the store holds no
// full block at or below maxHeight.
func (bs *BlockStore) WitnessBasesAt(maxHeight int64) (witnessBase, validatedBase int64, ok bool) {
	bs.mu.RLock()
	defer bs.mu.RUnlock()

	upper := bs.Height()
	if maxHeight < upper {
		upper = maxHeight
	}
	lowest := bs.lowestFullBlockHeightIn(bs.Base(), upper)
	if lowest == 0 {
		return 0, 0, false
	}
	return bs.witnessBaseIn(prefixWitnessNotHeld, lowest, upper),
		bs.witnessBaseIn(prefixWitnessNotValidated, lowest, upper),
		true
}

// witnessBase returns one above the highest gap of gapPrefix at or above the
// lowest full block, or that block's height. Heights that hold only a signed
// header count as gaps; SaveSignedHeader saves them only below the lowest full
// block.
//
// If concurrent writes, pruning, or deletion move the store base or the lowest
// full block before the gap scan completes, the calculation is retried.
func (bs *BlockStore) witnessBase(gapPrefix int64) (int64, bool) {
	for range maxLowestFullBlockSearches {
		seq := bs.writeSeq.Load()
		if seq&1 != 0 {
			runtime.Gosched()
			continue
		}
		lowest, storeBase := bs.lowestFullBlockHeight()
		if lowest == 0 {
			if bs.writeSeq.Load() == seq {
				return 0, false
			}
			continue
		}
		if bs.writeSeq.Load() != seq {
			continue
		}
		base := bs.witnessBaseIn(gapPrefix, lowest, math.MaxInt64)
		if bs.writeSeq.Load() == seq && bs.lowestFullBlockUnchanged(lowest, storeBase) {
			return base, true
		}
	}
	bs.mu.RLock()
	defer bs.mu.RUnlock()
	for {
		lowest, storeBase := bs.lowestFullBlockHeight()
		if lowest == 0 {
			return 0, false
		}
		base := bs.witnessBaseIn(gapPrefix, lowest, math.MaxInt64)
		if bs.lowestFullBlockUnchanged(lowest, storeBase) {
			return base, true
		}
	}
}

// witnessBaseIn returns one above the highest gap of gapPrefix in
// [lowest, maxHeight], or lowest if there is none. Closing the iterator before
// returning avoids retaining open iterators across retries in witnessBase.
func (bs *BlockStore) witnessBaseIn(gapPrefix, lowest, maxHeight int64) int64 {
	end := witnessGapKey(gapPrefix, math.MaxInt64)
	if maxHeight < math.MaxInt64 {
		end = witnessGapKey(gapPrefix, maxHeight+1)
	}
	iter, err := bs.db.ReverseIterator(witnessGapKey(gapPrefix, lowest), end)
	if err != nil {
		panic(err)
	}
	defer iter.Close()
	if iter.Valid() {
		var prefix, height int64
		if _, err := orderedcode.Parse(string(iter.Key()), &prefix, &height); err != nil {
			panic(fmt.Errorf("decode witness gap key %X: %w", iter.Key(), err))
		}
		return height + 1
	}
	if err := iter.Error(); err != nil {
		panic(err)
	}
	return lowest
}

// lowestFullBlockUnchanged reports whether the store base and the lowest full
// block height still match storeBase and lowest.
func (bs *BlockStore) lowestFullBlockUnchanged(lowest, storeBase int64) bool {
	if bs.Base() != storeBase || !bs.isFullBlock(lowest) {
		return false
	}
	return lowest == storeBase || !bs.isFullBlock(lowest-1)
}

// lowestFullBlockHeight returns the height of the lowest stored full block and
// the store base observed for that search, or 0, 0 if there is none. Signed
// headers lie below every full block (see SaveSignedHeader) and pruning deletes
// from the bottom, so the heights from Base to Height are signed headers or
// pruned, then full blocks: a binary search finds the first full one in
// O(log n) reads.
//
// A search that finds no full block up to Height either proves there is none,
// or races a prune past that Height, which needs newer blocks: it is repeated
// while Height moves, at most maxLowestFullBlockSearches times.
func (bs *BlockStore) lowestFullBlockHeight() (lowest, storeBase int64) {
	for range maxLowestFullBlockSearches {
		base, height := bs.Base(), bs.Height()
		if lowest := bs.lowestFullBlockHeightIn(base, height); lowest != 0 {
			return lowest, base
		}
		if base == 0 || height < base || bs.Height() == height {
			return 0, 0
		}
	}
	return 0, 0
}

func (bs *BlockStore) lowestFullBlockHeightIn(base, height int64) int64 {
	if base == 0 || height < base {
		return 0
	}
	n := height - base + 1
	if i := sort.Search(int(n), func(i int) bool { return bs.isFullBlock(base + int64(i)) }); int64(i) < n {
		return base + int64(i)
	}
	return 0
}

// isFullBlock reports whether a full block, not only a signed header, is stored
// at height.
func (bs *BlockStore) isFullBlock(height int64) bool {
	bz, err := bs.db.Get(blockMetaKey(height))
	if err != nil {
		panic(err)
	}
	if len(bz) == 0 {
		return false
	}
	pbbm := new(tmproto.BlockMeta)
	if err := proto.Unmarshal(bz, pbbm); err != nil {
		panic(fmt.Errorf("unmarshal block meta while looking for the lowest full block: %w", err))
	}
	return pbbm.BlockSize >= 0
}

func witnessPartKey(height int64, partIndex int) []byte {
	key, err := orderedcode.Append(nil, prefixWitnessPart, height, int64(partIndex))
	if err != nil {
		panic(err)
	}
	return key
}

func witnessStatusKey(height int64) []byte {
	key, err := orderedcode.Append(nil, prefixWitnessStatus, height)
	if err != nil {
		panic(err)
	}
	return key
}

// witnessGapKey marks height as a gap below which a witness base cannot be.
func witnessGapKey(prefix, height int64) []byte {
	key, err := orderedcode.Append(nil, prefix, height)
	if err != nil {
		panic(err)
	}
	return key
}
