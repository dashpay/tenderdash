package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/google/orderedcode"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"
	tmcrypto "github.com/dashpay/tenderdash/proto/tendermint/crypto"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// testSidecar returns a block's transactions, one of them an envelope, and
// their sidecar, which spans two parts.
func testSidecar(t *testing.T, seed byte) (types.Txs, []byte, *types.PartSet) {
	t.Helper()
	witness := bytes.Repeat([]byte{seed}, int(types.BlockPartSizeBytes)+100)
	hash := sha256.Sum256(witness)
	envelope := append(append([]byte{types.EnvelopeMarker, types.EnvelopeVersion1}, hash[:]...), "body"...)
	txs := types.Txs{envelope, types.Tx("plain")}
	sidecar := types.WitnessData{witness, nil}.Encode()
	parts, err := types.MakeWitnessPartSet(sidecar)
	require.NoError(t, err)
	require.EqualValues(t, 2, parts.Total())
	return txs, sidecar, parts
}

// witnessBlock returns a block at height that commits to a sidecar, its parts,
// its seen commit, the sidecar parts and the sidecar bytes.
func witnessBlock(t *testing.T, height int64) (*types.Block, *types.PartSet, *types.Commit, *types.PartSet, []byte) {
	t.Helper()
	txs, sidecar, witnessParts := testSidecar(t, byte(height))
	header := witnessParts.Header()
	block, parts, seen := fixedBlock(t, height, &header, txs...)
	return block, parts, seen, witnessParts, sidecar
}

func TestSaveBlockWithWitnessRoundTrip(t *testing.T) {
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)

	// A block without a witness commitment is stored exactly as SaveBlock stores it.
	plain, plainParts, plainSeen := fixedBlock(t, 1, nil, types.Tx("plain"))
	require.NoError(t, bs.SaveBlockWithWitness(plain, plainParts, plainSeen, nil, WitnessStatusNone))
	legacyDB := dbm.NewMemDB()
	NewBlockStore(legacyDB).SaveBlock(plain, plainParts, plainSeen)
	require.Equal(t, dbDigest(t, legacyDB), dbDigest(t, db))

	validated, parts2, seen2, witnessParts2, sidecar2 := witnessBlock(t, 2)
	require.NoError(t, bs.SaveBlockWithWitness(validated, parts2, seen2, witnessParts2, WitnessStatusValidated))
	omitted, parts3, seen3, _, _ := witnessBlock(t, 3)
	require.NoError(t, bs.SaveBlockWithWitness(omitted, parts3, seen3, nil, WitnessStatusOmitted))

	// A restarted node reads the same store.
	for _, store := range []*BlockStore{bs, NewBlockStore(db)} {
		require.EqualValues(t, 3, store.Height())

		require.Equal(t, WitnessStatusNone, store.LoadWitnessStatus(1))
		require.Nil(t, store.LoadWitnessData(1))
		require.Nil(t, store.LoadWitnessPart(1, 0))

		require.Equal(t, WitnessStatusValidated, store.LoadWitnessStatus(2))
		require.Equal(t, sidecar2, store.LoadWitnessData(2))
		for i := 0; i < int(witnessParts2.Total()); i++ {
			part := store.LoadWitnessPart(2, i)
			require.NotNil(t, part)
			require.Equal(t, witnessParts2.GetPart(i).Bytes, part.Bytes)
			require.NoError(t, types.VerifyWitnessPart(witnessParts2.Header(), part))
		}
		require.Nil(t, store.LoadWitnessPart(2, int(witnessParts2.Total())))
		loaded := store.LoadBlock(2)
		require.NotNil(t, loaded)
		require.Equal(t, validated.Hash(), loaded.Hash())
		require.Equal(t, witnessParts2.Header(), *loaded.WitnessPartSetHeader)

		require.Equal(t, WitnessStatusOmitted, store.LoadWitnessStatus(3))
		require.Nil(t, store.LoadWitnessData(3))
		require.Nil(t, store.LoadWitnessPart(3, 0))

		require.Equal(t, WitnessStatusNone, store.LoadWitnessStatus(4))
		require.Nil(t, store.LoadWitnessData(4))
	}
}

func TestSaveBlockWithWitnessRejects(t *testing.T) {
	block, parts, seen, witnessParts, _ := witnessBlock(t, 2)
	_, _, otherParts := testSidecar(t, 0x77)
	plain, plainParts, plainSeen := fixedBlock(t, 2, nil, types.Tx("plain"))

	testCases := []struct {
		name         string
		block        *types.Block
		blockParts   *types.PartSet
		seen         *types.Commit
		witnessParts *types.PartSet
		status       WitnessStatus
	}{
		{"nil block", nil, parts, seen, witnessParts, WitnessStatusValidated},
		{"sidecar of a block without a witness commitment", plain, plainParts, plainSeen, witnessParts, WitnessStatusNone},
		{"status of a block without a witness commitment", plain, plainParts, plainSeen, nil, WitnessStatusOmitted},
		{"no status for a block with a witness commitment", block, parts, seen, witnessParts, WitnessStatusNone},
		{"unknown status", block, parts, seen, witnessParts, WitnessStatus(7)},
		{"validated without the sidecar", block, parts, seen, nil, WitnessStatusValidated},
		{"omitted with a sidecar", block, parts, seen, witnessParts, WitnessStatusOmitted},
		{"sidecar of another commitment", block, parts, seen, otherParts, WitnessStatusValidated},
		{"incomplete sidecar", block, parts, seen, types.NewPartSetFromHeader(witnessParts.Header()), WitnessStatusValidated},
		{"incomplete block", block, types.NewPartSetFromHeader(parts.Header()), seen, witnessParts, WitnessStatusValidated},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db := dbm.NewMemDB()
			bs := NewBlockStore(db)
			first, firstParts, firstSeen := fixedBlock(t, 1, nil, types.Tx("first"))
			bs.SaveBlock(first, firstParts, firstSeen)
			before := dbDigest(t, db)

			err := bs.SaveBlockWithWitness(tc.block, tc.blockParts, tc.seen, tc.witnessParts, tc.status)
			require.Error(t, err)
			require.Equal(t, before, dbDigest(t, db))
		})
	}
}

// TestSaveBlockWithWitnessOmittedSidecar checks that WitnessStatusOmitted
// rejects any non-nil sidecar atomically before writing to the database, and
// accepts a nil sidecar.
func TestSaveBlockWithWitnessOmittedSidecar(t *testing.T) {
	db := &recordingDB{DB: dbm.NewMemDB()}
	bs := NewBlockStore(db)
	first, firstParts, firstSeen := fixedBlock(t, 1, nil, types.Tx("first"))
	require.NoError(t, bs.SaveBlockWithWitness(first, firstParts, firstSeen, nil, WitnessStatusNone))

	block, parts, seen, witnessParts, _ := witnessBlock(t, 2)
	_, _, otherParts := testSidecar(t, 0x77)
	incompleteParts := types.NewPartSetFromHeader(witnessParts.Header())

	before := dbDigest(t, db)
	for _, tc := range []struct {
		name         string
		witnessParts *types.PartSet
	}{
		{"matching sidecar", witnessParts},
		{"mismatched sidecar", otherParts},
		{"incomplete sidecar", incompleteParts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db.batches = nil
			db.directWrites = 0

			err := bs.SaveBlockWithWitness(block, parts, seen, tc.witnessParts, WitnessStatusOmitted)
			require.ErrorContains(t, err, "omitted")
			require.Empty(t, db.batches)
			require.Zero(t, db.directWrites)
			require.Equal(t, before, dbDigest(t, db))
			require.EqualValues(t, 1, bs.Height())
			require.Nil(t, bs.LoadBlockMeta(2))
			require.Nil(t, bs.LoadWitnessData(2))
			require.Nil(t, bs.LoadWitnessPart(2, 0))
			require.Equal(t, WitnessStatusNone, bs.LoadWitnessStatus(2))
			requireBases(t, bs, 1, 1)
		})
	}

	db.batches = nil
	db.directWrites = 0
	require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusOmitted))
	require.Len(t, db.batches, 1)
	require.Zero(t, db.directWrites)

	for _, s := range []*BlockStore{bs, NewBlockStore(db.DB)} {
		require.EqualValues(t, 2, s.Height())
		loaded := s.LoadBlock(2)
		require.NotNil(t, loaded)
		require.Equal(t, block.Hash(), loaded.Hash())
		require.Equal(t, witnessParts.Header(), *loaded.WitnessPartSetHeader)
		require.Equal(t, WitnessStatusOmitted, s.LoadWitnessStatus(2))
		require.Nil(t, s.LoadWitnessData(2))
		require.Nil(t, s.LoadWitnessPart(2, 0))
		requireBases(t, s, 3, 3)
	}
}

var errCrash = errors.New("crash before the write reached the disk")

// crashingDB fails every batch write without applying it, as a crash before the
// write reaches the disk does, and counts writes that bypass a batch.
type crashingDB struct {
	dbm.DB
	crash        bool
	directWrites int
}

type crashingBatch struct {
	dbm.Batch
	db *crashingDB
}

func (db *crashingDB) NewBatch() dbm.Batch { return &crashingBatch{Batch: db.DB.NewBatch(), db: db} }

func (db *crashingDB) Set(key, value []byte) error {
	db.directWrites++
	return db.DB.Set(key, value)
}

func (db *crashingDB) SetSync(key, value []byte) error {
	db.directWrites++
	return db.DB.SetSync(key, value)
}

func (db *crashingDB) Delete(key []byte) error {
	db.directWrites++
	return db.DB.Delete(key)
}

func (db *crashingDB) DeleteSync(key []byte) error {
	db.directWrites++
	return db.DB.DeleteSync(key)
}

func (b *crashingBatch) Write() error {
	if b.db.crash {
		return errCrash
	}
	return b.Batch.Write()
}

func (b *crashingBatch) WriteSync() error {
	if b.db.crash {
		return errCrash
	}
	return b.Batch.WriteSync()
}

// TestSaveBlockWithWitnessIsAtomic checks that a crash during the save leaves
// neither the block, nor its sidecar, nor its status, and that a completed save
// leaves all three.
func TestSaveBlockWithWitnessIsAtomic(t *testing.T) {
	db := &crashingDB{DB: dbm.NewMemDB()}
	bs := NewBlockStore(db)
	first, firstParts, firstSeen := fixedBlock(t, 1, nil, types.Tx("first"))
	require.NoError(t, bs.SaveBlockWithWitness(first, firstParts, firstSeen, nil, WitnessStatusNone))
	before := dbDigest(t, db)

	block, parts, seen, witnessParts, sidecar := witnessBlock(t, 2)
	db.crash = true
	require.ErrorIs(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated), errCrash)
	require.Zero(t, db.directWrites)

	restarted := NewBlockStore(db.DB)
	require.Equal(t, before, dbDigest(t, db))
	require.EqualValues(t, 1, restarted.Height())
	require.Nil(t, restarted.LoadBlockMeta(2))
	require.Nil(t, restarted.LoadWitnessData(2))
	require.Equal(t, WitnessStatusNone, restarted.LoadWitnessStatus(2))

	db.crash = false
	require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
	require.Zero(t, db.directWrites)

	restarted = NewBlockStore(db.DB)
	require.EqualValues(t, 2, restarted.Height())
	require.NotNil(t, restarted.LoadBlock(2))
	require.Equal(t, sidecar, restarted.LoadWitnessData(2))
	require.Equal(t, WitnessStatusValidated, restarted.LoadWitnessStatus(2))
}

func requireBases(t *testing.T, bs *BlockStore, witnessBase, validatedBase int64) {
	t.Helper()
	wb, ok := bs.WitnessBase()
	require.True(t, ok, "witness base")
	require.Equal(t, witnessBase, wb, "witness base")
	vb, ok := bs.ValidatedBase()
	require.True(t, ok, "validated base")
	require.Equal(t, validatedBase, vb, "validated base")
}

// TestWitnessBases follows S "Storage and pruning": the bases count only full
// blocks, rise above every gap and reach the latest height plus one.
func TestWitnessBases(t *testing.T) {
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)

	_, ok := bs.WitnessBase()
	require.False(t, ok)
	_, ok = bs.ValidatedBase()
	require.False(t, ok)

	// Signed headers only, as state sync backfills them: no full block.
	for h := int64(1); h <= 2; h++ {
		block, _, seen := fixedBlock(t, h, nil, types.Tx("header"))
		sh := &types.SignedHeader{Header: &block.Header, Commit: seen}
		require.NoError(t, bs.SaveSignedHeader(sh, block.BlockID(nil)))
	}
	_, ok = bs.WitnessBase()
	require.False(t, ok)
	_, ok = bs.ValidatedBase()
	require.False(t, ok)

	savePlain := func(h int64) {
		block, parts, seen := fixedBlock(t, h, nil, types.Tx("plain"))
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusNone))
	}
	saveWitness := func(h int64, held bool, status WitnessStatus) {
		block, parts, seen, witnessParts, _ := witnessBlock(t, h)
		if !held {
			witnessParts = nil
		}
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, status))
	}

	savePlain(3)
	requireBases(t, bs, 3, 3)
	saveWitness(4, true, WitnessStatusValidated)
	requireBases(t, bs, 3, 3)
	saveWitness(5, false, WitnessStatusOmitted)
	requireBases(t, bs, 6, 6)
	saveWitness(6, true, WitnessStatusValidated)
	requireBases(t, bs, 6, 6)

	// A block with a witness commitment saved without its sidecar and status.
	block7, parts7, seen7, _, _ := witnessBlock(t, 7)
	bs.SaveBlock(block7, parts7, seen7)
	require.Equal(t, WitnessStatusNone, bs.LoadWitnessStatus(7))
	require.Nil(t, bs.LoadWitnessData(7))
	requireBases(t, bs, 8, 8)

	saveWitness(8, true, WitnessStatusValidated)
	requireBases(t, bs, 8, 8)
	saveWitness(9, false, WitnessStatusOmitted)
	requireBases(t, bs, 10, 10)
	savePlain(10)
	requireBases(t, bs, 10, 10)

	// A restarted node reports the same bases.
	requireBases(t, NewBlockStore(db), 10, 10)

	// Pruning deletes the sidecars, statuses and gaps of pruned blocks.
	_, err := bs.PruneBlocks(8)
	require.NoError(t, err)
	requireBases(t, bs, 10, 10)
	for h := int64(1); h < 8; h++ {
		require.Nil(t, bs.LoadWitnessData(h))
		require.Equal(t, WitnessStatusNone, bs.LoadWitnessStatus(h))
	}
	requireNoWitnessKeys(t, db, 0, 8)

	// Deleting blocks deletes their sidecars, statuses and gaps.
	_, err = bs.DeleteBlock(10)
	require.NoError(t, err)
	_, err = bs.DeleteBlock(9)
	require.NoError(t, err)
	requireBases(t, bs, 8, 8)
	requireNoWitnessKeys(t, db, 9, 11)

	// A new block at a deleted height inherits nothing from the old one.
	savePlain(9)
	require.Equal(t, WitnessStatusNone, bs.LoadWitnessStatus(9))
	require.Nil(t, bs.LoadWitnessData(9))
	requireBases(t, bs, 8, 8)
}

// requireNoWitnessKeys checks that no witness key is stored for heights from
// low up to, but not including, high.
func requireNoWitnessKeys(t *testing.T, db dbm.DB, low, high int64) {
	t.Helper()
	ranges := [][2][]byte{
		{witnessPartKey(low, 0), witnessPartKey(high, 0)},
		{witnessStatusKey(low), witnessStatusKey(high)},
		{witnessGapKey(prefixWitnessNotHeld, low), witnessGapKey(prefixWitnessNotHeld, high)},
		{witnessGapKey(prefixWitnessNotValidated, low), witnessGapKey(prefixWitnessNotValidated, high)},
	}
	for _, r := range ranges {
		iter, err := db.Iterator(r[0], r[1])
		require.NoError(t, err)
		require.False(t, iter.Valid(), "witness key %X left behind", r[0])
		require.NoError(t, iter.Close())
	}
}

// countingDB counts point reads, iterator seeks and iterator steps.
type countingDB struct {
	dbm.DB
	reads int
}

type countingIterator struct {
	dbm.Iterator
	db *countingDB
}

func (db *countingDB) Get(key []byte) ([]byte, error) {
	db.reads++
	return db.DB.Get(key)
}

func (db *countingDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	db.reads++
	iter, err := db.DB.Iterator(start, end)
	return &countingIterator{Iterator: iter, db: db}, err
}

func (db *countingDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	db.reads++
	iter, err := db.DB.ReverseIterator(start, end)
	return &countingIterator{Iterator: iter, db: db}, err
}

func (it *countingIterator) Next() {
	it.db.reads++
	it.Iterator.Next()
}

// TestWitnessBasesReadLogarithmically checks that the bases of a state-synced
// store, with many signed headers below its blocks, cost O(log n) reads: block
// sync answers them on every status request.
func TestWitnessBasesReadLogarithmically(t *testing.T) {
	db := &countingDB{DB: dbm.NewMemDB()}
	bs := NewBlockStore(db)
	const headers = 4096
	saveSignedHeaders(t, bs, 1, headers)
	block, parts, seen, _, _ := witnessBlock(t, headers+1)
	require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusOmitted))
	plain, plainParts, plainSeen := fixedBlock(t, headers+2, nil, types.Tx("plain"))
	require.NoError(t, bs.SaveBlockWithWitness(plain, plainParts, plainSeen, nil, WitnessStatusNone))

	for _, query := range []func() (int64, bool){bs.WitnessBase, bs.ValidatedBase} {
		db.reads = 0
		base, ok := query()
		require.True(t, ok)
		require.EqualValues(t, headers+2, base)
		require.LessOrEqual(t, db.reads, 64)
	}

	// Without gaps the bases are the lowest full block.
	bs2 := NewBlockStore(&countingDB{DB: dbm.NewMemDB()})
	saveSignedHeaders(t, bs2, 1, 3)
	for h := int64(4); h <= 6; h++ {
		block, parts, seen := fixedBlock(t, h, nil, types.Tx("plain"))
		require.NoError(t, bs2.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusNone))
	}
	requireBases(t, bs2, 4, 4)
}

// probeHookDB runs onProbe once, before the first block meta read, while the
// bases search the block metas.
type probeHookDB struct {
	dbm.DB
	onProbe func()
}

func (db *probeHookDB) Get(key []byte) ([]byte, error) {
	if hook := db.onProbe; hook != nil && bytes.HasPrefix(key, blockMetaKey(0)[:1]) {
		db.onProbe = nil
		hook()
	}
	return db.DB.Get(key)
}

// TestWitnessBasesWhilePrunedPastTheSearch checks that the bases still find a
// full block when, after the search reads Base and Height, new blocks are saved
// and every block up to the old Height is pruned.
func TestWitnessBasesWhilePrunedPastTheSearch(t *testing.T) {
	db := &probeHookDB{DB: dbm.NewMemDB()}
	bs := NewBlockStore(db)
	save := func(h int64) {
		block, parts, seen, witnessParts, _ := witnessBlock(t, h)
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
	}
	for h := int64(1); h <= 4; h++ {
		save(h)
	}

	for _, query := range []func() (int64, bool){bs.WitnessBase, bs.ValidatedBase} {
		db.onProbe = func() {
			next := bs.Height() + 1
			save(next)
			save(next + 1)
			_, err := bs.PruneBlocks(next + 1)
			require.NoError(t, err)
		}
		base, ok := query()
		require.Nil(t, db.onProbe, "the search read no block meta")
		require.True(t, ok, "base reported no full block while one is stored")
		require.Equal(t, bs.Base(), base)
	}
}

// gapScanHookDB runs onGapScan once, immediately before the first reverse
// iteration over gapPrefix.
type gapScanHookDB struct {
	dbm.DB
	gapPrefix int64
	onGapScan func(startHeight int64)
	gapScans  int
}

func (db *gapScanHookDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	var prefix, height int64
	if _, err := orderedcode.Parse(string(start), &prefix, &height); err == nil && prefix == db.gapPrefix {
		db.gapScans++
		if hook := db.onGapScan; hook != nil {
			db.onGapScan = nil
			hook(height)
		}
	}
	return db.DB.ReverseIterator(start, end)
}

// TestWitnessBasesPrunedBeforeGapScan checks that pruning the lowest full block
// and its gap after lowestFullBlockHeight finds it and immediately before the
// gap scan forces a retry rather than returning the stale old lowest height.
func TestWitnessBasesPrunedBeforeGapScan(t *testing.T) {
	testCases := []struct {
		name          string
		signedHeaders int64
		gapPrefix     int64
		query         func(*BlockStore) (int64, bool)
		wantOldLowest int64
		wantBefore    int64
		pruneTo       int64
		wantAfter     int64
	}{
		{
			name:          "WitnessBase",
			gapPrefix:     prefixWitnessNotHeld,
			query:         (*BlockStore).WitnessBase,
			wantOldLowest: 1,
			wantBefore:    2,
			pruneTo:       3,
			wantAfter:     3,
		},
		{
			name:          "ValidatedBase",
			gapPrefix:     prefixWitnessNotValidated,
			query:         (*BlockStore).ValidatedBase,
			wantOldLowest: 1,
			wantBefore:    2,
			pruneTo:       3,
			wantAfter:     3,
		},
		{
			name:          "WitnessBaseWithSignedHeaders",
			signedHeaders: 2,
			gapPrefix:     prefixWitnessNotHeld,
			query:         (*BlockStore).WitnessBase,
			wantOldLowest: 3,
			wantBefore:    4,
			pruneTo:       5,
			wantAfter:     5,
		},
		{
			name:          "ValidatedBaseWithSignedHeaders",
			signedHeaders: 2,
			gapPrefix:     prefixWitnessNotValidated,
			query:         (*BlockStore).ValidatedBase,
			wantOldLowest: 3,
			wantBefore:    4,
			pruneTo:       5,
			wantAfter:     5,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db := &gapScanHookDB{DB: dbm.NewMemDB(), gapPrefix: tc.gapPrefix}
			bs := NewBlockStore(db)
			if tc.signedHeaders > 0 {
				saveSignedHeaders(t, bs, 1, tc.signedHeaders)
			}

			// Place a real gap at the old lowest full block so returning it
			// after pruning is stale relative to both before and after the prune.
			gapBlock, gapParts, gapSeen, _, _ := witnessBlock(t, tc.wantOldLowest)
			require.NoError(t, bs.SaveBlockWithWitness(gapBlock, gapParts, gapSeen, nil, WitnessStatusOmitted))

			for h := tc.wantOldLowest + 1; h <= tc.pruneTo+1; h++ {
				block, parts, seen, witnessParts, _ := witnessBlock(t, h)
				require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
			}

			before, ok := tc.query(bs)
			require.True(t, ok)
			require.Equal(t, tc.wantBefore, before)

			db.gapScans = 0
			var hookedHeight int64
			db.onGapScan = func(startHeight int64) {
				hookedHeight = startHeight
				_, err := bs.PruneBlocks(tc.pruneTo)
				require.NoError(t, err)
			}

			after, ok := tc.query(bs)
			require.Nil(t, db.onGapScan, "gap scan hook did not fire")
			require.Equal(t, tc.wantOldLowest, hookedHeight)
			require.Equal(t, 2, db.gapScans)
			require.True(t, ok)
			require.Equal(t, tc.wantAfter, after)
		})
	}
}

// getFailingDB fails every Get of a key in fail with errGetFailed.
type getFailingDB struct {
	dbm.DB
	fail map[string]bool
}

var errGetFailed = errors.New("disk read failed")

func (db getFailingDB) Get(key []byte) ([]byte, error) {
	if db.fail[string(key)] {
		return nil, errGetFailed
	}
	return db.DB.Get(key)
}

// The error-returning witness loaders report a record that does not decode as
// ErrCorruptRecord and a failed database read as the read error; the Load
// methods panic on both, with the messages they always had.
func TestReadWitnessRecords(t *testing.T) {
	block, parts, seen, witnessParts, sidecar := witnessBlock(t, 2)
	newStore := func(t *testing.T) (*BlockStore, dbm.DB) {
		t.Helper()
		db := dbm.NewMemDB()
		bs := NewBlockStore(db)
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
		return bs, db
	}

	t.Run("intact", func(t *testing.T) {
		bs, _ := newStore(t)
		status, err := bs.ReadWitnessStatus(2)
		require.NoError(t, err)
		require.Equal(t, WitnessStatusValidated, status)
		data, err := bs.ReadWitnessData(2)
		require.NoError(t, err)
		require.Equal(t, sidecar, data)
		part, err := bs.ReadWitnessPart(2, 1)
		require.NoError(t, err)
		require.Equal(t, witnessParts.GetPart(1).Bytes, part.Bytes)
		status, err = bs.ReadWitnessStatus(3)
		require.NoError(t, err)
		require.Equal(t, WitnessStatusNone, status)
		data, err = bs.ReadWitnessData(3)
		require.NoError(t, err)
		require.Nil(t, data)
	})
	t.Run("corrupt status", func(t *testing.T) {
		bs, db := newStore(t)
		require.NoError(t, db.Set(witnessStatusKey(2), []byte{9}))
		_, err := bs.ReadWitnessStatus(2)
		require.ErrorIs(t, err, ErrCorruptRecord)
		require.PanicsWithError(t, "invalid witness status 09 stored for height 2", func() { bs.LoadWitnessStatus(2) })
	})
	t.Run("corrupt part", func(t *testing.T) {
		bs, db := newStore(t)
		require.NoError(t, db.Set(witnessPartKey(2, 1), []byte("Tendermint")))
		_, err := bs.ReadWitnessData(2)
		require.ErrorIs(t, err, ErrCorruptRecord)
		require.ErrorContains(t, err, "unmarshal to tmproto.Part failed")
		_, err = bs.ReadWitnessPart(2, 1)
		require.ErrorIs(t, err, ErrCorruptRecord)
		require.Panics(t, func() { bs.LoadWitnessData(2) })
	})
	t.Run("read error", func(t *testing.T) {
		_, db := newStore(t)
		bs := NewBlockStore(getFailingDB{DB: db, fail: map[string]bool{
			string(witnessStatusKey(2)):  true,
			string(witnessPartKey(2, 1)): true,
		}})
		_, err := bs.ReadWitnessStatus(2)
		require.ErrorIs(t, err, errGetFailed)
		require.NotErrorIs(t, err, ErrCorruptRecord)
		_, err = bs.ReadWitnessData(2)
		require.ErrorIs(t, err, errGetFailed)
		require.NotErrorIs(t, err, ErrCorruptRecord)
		require.PanicsWithError(t, errGetFailed.Error(), func() { bs.LoadWitnessStatus(2) })
	})
}

// The Load methods that read parts panic with the messages they always had: on
// a record that does not unmarshal, on one that is not a valid part, and on a
// failed database read.
func TestLoadPartPanicMessages(t *testing.T) {
	block, parts, seen, witnessParts, _ := witnessBlock(t, 2)
	notProto := []byte("Tendermint")
	unmarshalErr := proto.Unmarshal(notProto, new(tmproto.Part))
	require.Error(t, unmarshalErr)
	invalid := &tmproto.Part{Bytes: []byte("x"), Proof: tmcrypto.Proof{Total: -1}}
	_, partErr := types.PartFromProto(invalid)
	require.Error(t, partErr)
	notPart, err := proto.Marshal(invalid)
	require.NoError(t, err)

	for _, load := range []struct {
		name string
		key  []byte
		call func(*BlockStore)
	}{
		{"LoadWitnessData", witnessPartKey(2, 1), func(bs *BlockStore) { bs.LoadWitnessData(2) }},
		{"LoadWitnessPart", witnessPartKey(2, 1), func(bs *BlockStore) { bs.LoadWitnessPart(2, 1) }},
		{"LoadBlockPart", blockPartKey(2, 0), func(bs *BlockStore) { bs.LoadBlockPart(2, 0) }},
	} {
		newStore := func(t *testing.T) (*BlockStore, dbm.DB) {
			t.Helper()
			db := dbm.NewMemDB()
			bs := NewBlockStore(db)
			require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
			return bs, db
		}
		t.Run(load.name+", not a proto part", func(t *testing.T) {
			bs, db := newStore(t)
			require.NoError(t, db.Set(load.key, notProto))
			require.PanicsWithError(t, "unmarshal to tmproto.Part failed: "+unmarshalErr.Error(), func() { load.call(bs) })
		})
		t.Run(load.name+", not a valid part", func(t *testing.T) {
			bs, db := newStore(t)
			require.NoError(t, db.Set(load.key, notPart))
			require.PanicsWithError(t, "error reading block part: "+partErr.Error(), func() { load.call(bs) })
		})
		t.Run(load.name+", read error", func(t *testing.T) {
			_, db := newStore(t)
			bs := NewBlockStore(getFailingDB{DB: db, fail: map[string]bool{string(load.key): true}})
			require.PanicsWithError(t, errGetFailed.Error(), func() { load.call(bs) })
		})
	}
}
