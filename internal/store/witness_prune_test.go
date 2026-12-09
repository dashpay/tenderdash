package store

import (
	"testing"

	"github.com/google/orderedcode"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
)

// sidecarStore saves blocks 1 to 6: 1 without a commitment, 3 omitted and not
// held, 4 omitted and held, 2, 5 and 6 validated and held. It returns the
// sidecars it saved, by height.
func sidecarStore(t *testing.T, bs *BlockStore) map[int64][]byte {
	t.Helper()
	plain, parts, seen := fixedBlock(t, 1, nil, types.Tx("plain"))
	require.NoError(t, bs.SaveBlockWithWitness(plain, parts, seen, nil, WitnessStatusNone))
	sidecars := map[int64][]byte{}
	for h := int64(2); h <= 6; h++ {
		block, parts, seen, witnessParts, sidecar := witnessBlock(t, h)
		status := WitnessStatusValidated
		if h == 3 || h == 4 {
			status = WitnessStatusOmitted
		}
		if h == 3 {
			witnessParts = nil
		} else {
			sidecars[h] = sidecar
		}
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, status))
	}
	requireBases(t, bs, 4, 5)
	return sidecars
}

// blockKeysDigest digests every key that is not a witness key.
func blockKeysDigest(t *testing.T, db dbm.DB) string {
	t.Helper()
	filtered := dbm.NewMemDB()
	iter, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	for ; iter.Valid(); iter.Next() {
		if !isWitnessKey(t, iter.Key()) {
			require.NoError(t, filtered.Set(iter.Key(), iter.Value()))
		}
	}
	require.NoError(t, iter.Error())
	require.NoError(t, iter.Close())
	return dbDigest(t, filtered)
}

func isWitnessKey(_ *testing.T, key []byte) bool {
	for _, prefix := range []int64{prefixWitnessPart, prefixWitnessStatus, prefixWitnessNotHeld, prefixWitnessNotValidated} {
		if hasKeyPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// hasKeyPrefix reports whether key starts with the orderedcode prefix.
func hasKeyPrefix(key []byte, prefix int64) bool {
	var p int64
	_, err := orderedcode.Parse(string(key), &p)
	return err == nil && p == prefix
}

// keyHeight decodes the height that follows the prefix of a witness key.
func keyHeight(t *testing.T, key []byte) int64 {
	t.Helper()
	var prefix, height int64
	_, err := orderedcode.Parse(string(key), &prefix, &height)
	require.NoError(t, err)
	return height
}

// setSidecarPruneBatchKeys sets the batch size of PruneSidecars for one test.
func setSidecarPruneBatchKeys(t *testing.T, n int) {
	t.Helper()
	old := sidecarPruneBatchKeys
	sidecarPruneBatchKeys = n
	t.Cleanup(func() { sidecarPruneBatchKeys = old })
}

type batchOp struct {
	del bool
	key []byte
}

// recordingDB records the operations of every batch written and counts writes
// that bypass a batch.
type recordingDB struct {
	dbm.DB
	batches      [][]batchOp
	directWrites int
}

type recordingBatch struct {
	dbm.Batch
	db  *recordingDB
	ops []batchOp
}

func (db *recordingDB) NewBatch() dbm.Batch { return &recordingBatch{Batch: db.DB.NewBatch(), db: db} }

func (db *recordingDB) Set(key, value []byte) error {
	db.directWrites++
	return db.DB.Set(key, value)
}

func (db *recordingDB) SetSync(key, value []byte) error {
	db.directWrites++
	return db.DB.SetSync(key, value)
}

func (db *recordingDB) Delete(key []byte) error {
	db.directWrites++
	return db.DB.Delete(key)
}

func (db *recordingDB) DeleteSync(key []byte) error {
	db.directWrites++
	return db.DB.DeleteSync(key)
}

func (b *recordingBatch) Set(key, value []byte) error {
	b.ops = append(b.ops, batchOp{key: append([]byte(nil), key...)})
	return b.Batch.Set(key, value)
}

func (b *recordingBatch) Delete(key []byte) error {
	b.ops = append(b.ops, batchOp{del: true, key: append([]byte(nil), key...)})
	return b.Batch.Delete(key)
}

func (b *recordingBatch) Write() error {
	b.db.batches = append(b.db.batches, b.ops)
	return b.Batch.Write()
}

func (b *recordingBatch) WriteSync() error {
	b.db.batches = append(b.db.batches, b.ops)
	return b.Batch.WriteSync()
}

// crashAfterDB applies the first writesLeft batch writes and fails every later
// one without applying it, as a crash does.
type crashAfterDB struct {
	recordingDB
	writesLeft int
}

type crashAfterBatch struct {
	dbm.Batch
	db *crashAfterDB
}

func (db *crashAfterDB) NewBatch() dbm.Batch {
	return &crashAfterBatch{Batch: db.DB.NewBatch(), db: db}
}

func (b *crashAfterBatch) Write() error {
	if b.db.writesLeft <= 0 {
		return errCrash
	}
	b.db.writesLeft--
	return b.Batch.Write()
}

func (b *crashAfterBatch) WriteSync() error {
	if b.db.writesLeft <= 0 {
		return errCrash
	}
	b.db.writesLeft--
	return b.Batch.WriteSync()
}

// TestPruneSidecars follows S "Storage and pruning": deleting a sidecar
// changes neither its block nor its witness status, and the witness base rises
// to what the node holds.
func TestPruneSidecars(t *testing.T) {
	db := &recordingDB{DB: dbm.NewMemDB()}
	bs := NewBlockStore(db)
	sidecars := sidecarStore(t, bs)
	blocks := blockKeysDigest(t, db)

	_, err := bs.PruneSidecars(0)
	require.Error(t, err)

	pruned, err := bs.PruneSidecars(6)
	require.NoError(t, err)
	require.EqualValues(t, 3, pruned, "sidecars of 2, 4 and 5")

	for _, store := range []*BlockStore{bs, NewBlockStore(db.DB)} {
		for h := int64(1); h < 6; h++ {
			require.Nil(t, store.LoadWitnessData(h), "height %d", h)
			require.Nil(t, store.LoadWitnessPart(h, 0), "height %d", h)
		}
		require.Equal(t, sidecars[6], store.LoadWitnessData(6))
		require.Equal(t, WitnessStatusNone, store.LoadWitnessStatus(1))
		require.Equal(t, WitnessStatusValidated, store.LoadWitnessStatus(2))
		require.Equal(t, WitnessStatusOmitted, store.LoadWitnessStatus(3))
		require.Equal(t, WitnessStatusOmitted, store.LoadWitnessStatus(4))
		require.Equal(t, WitnessStatusValidated, store.LoadWitnessStatus(5))
		requireBases(t, store, 6, 5)
	}
	require.Equal(t, blocks, blockKeysDigest(t, db), "blocks must not change")

	// Pruning again deletes nothing and writes nothing.
	db.batches = nil
	pruned, err = bs.PruneSidecars(6)
	require.NoError(t, err)
	require.Zero(t, pruned)
	require.Empty(t, db.batches)

	// Pruning the blocks later deletes the not-held marks with them.
	_, err = bs.PruneBlocks(6)
	require.NoError(t, err)
	requireNoWitnessKeys(t, db, 0, 6)
	requireBases(t, bs, 6, 6)
	require.Equal(t, sidecars[6], bs.LoadWitnessData(6))
}

// TestPruneSidecarsAcrossBatches prunes more sidecars than one batch takes and
// checks that no sidecar is split between batches.
func TestPruneSidecarsAcrossBatches(t *testing.T) {
	for _, batchKeys := range []int{1, 2, 3, 4, 1000} {
		t.Run("", func(t *testing.T) {
			setSidecarPruneBatchKeys(t, batchKeys)
			db := &recordingDB{DB: dbm.NewMemDB()}
			bs := NewBlockStore(db)
			sidecars := sidecarStore(t, bs)
			db.batches = nil

			pruned, err := bs.PruneSidecars(7)
			require.NoError(t, err)
			require.EqualValues(t, 4, pruned)
			for h := int64(1); h <= 6; h++ {
				require.Nil(t, bs.LoadWitnessData(h))
			}
			requireBases(t, bs, 7, 5)
			require.NotEmpty(t, sidecars)
			require.Zero(t, db.directWrites)
			for _, batch := range db.batches {
				requireWholeHeights(t, batch)
			}
		})
	}
}

// requireWholeHeights checks that a batch deletes every part of each sidecar
// it touches and marks that height as not held.
func requireWholeHeights(t *testing.T, ops []batchOp) {
	t.Helper()
	parts := map[int64]int{}
	marked := map[int64]bool{}
	for _, op := range ops {
		switch {
		case op.del && hasKeyPrefix(op.key, prefixWitnessPart):
			parts[keyHeight(t, op.key)]++
		case !op.del && hasKeyPrefix(op.key, prefixWitnessNotHeld):
			marked[keyHeight(t, op.key)] = true
		default:
			t.Fatalf("unexpected write while pruning sidecars: del=%v key=%X", op.del, op.key)
		}
	}
	for h, n := range parts {
		require.Equal(t, 2, n, "every part of the sidecar at %d in one batch", h)
		require.True(t, marked[h], "height %d marked not held in the batch that deletes its parts", h)
	}
	for h := range marked {
		require.Contains(t, parts, h, "height %d marked not held without deleting its parts", h)
	}
}

// TestPruneSidecarsIsAtomicPerHeight crashes the prune at every batch and
// checks that each height either still holds its whole sidecar and no
// not-held mark, or holds neither, and that a later prune completes.
func TestPruneSidecarsIsAtomicPerHeight(t *testing.T) {
	setSidecarPruneBatchKeys(t, 1)
	for crashAt := 0; crashAt < 4; crashAt++ {
		t.Run("", func(t *testing.T) {
			db := &crashAfterDB{recordingDB: recordingDB{DB: dbm.NewMemDB()}, writesLeft: 1 << 30}
			bs := NewBlockStore(db)
			sidecars := sidecarStore(t, bs)

			db.writesLeft = crashAt
			_, err := bs.PruneSidecars(7)
			require.ErrorIs(t, err, errCrash)
			require.Zero(t, db.directWrites)

			restarted := NewBlockStore(db.DB)
			held := 0
			for h, sidecar := range sidecars {
				data := restarted.LoadWitnessData(h)
				notHeld, err := db.Has(witnessGapKey(prefixWitnessNotHeld, h))
				require.NoError(t, err)
				if data != nil {
					held++
					require.Equal(t, sidecar, data)
					require.False(t, notHeld, "height %d holds its sidecar and is marked not held", h)
					continue
				}
				require.Nil(t, restarted.LoadWitnessPart(h, 1), "height %d lost only part of its sidecar", h)
				require.True(t, notHeld, "height %d lost its sidecar without being marked not held", h)
			}
			require.Equal(t, len(sidecars)-crashAt, held)

			_, err = NewBlockStore(db.DB).PruneSidecars(7)
			require.NoError(t, err)
			requireBases(t, restarted, 7, 5)
		})
	}
}
