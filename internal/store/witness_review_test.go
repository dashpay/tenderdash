package store

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
)

// saveSignedHeaders saves signed headers for heights from low to high, as state
// sync backfill does below the snapshot height.
func saveSignedHeaders(t *testing.T, bs *BlockStore, low, high int64) {
	t.Helper()
	for h := low; h <= high; h++ {
		block, _, seen := fixedBlock(t, h, nil, types.Tx("header"))
		sh := &types.SignedHeader{Header: &block.Header, Commit: seen}
		require.NoError(t, bs.SaveSignedHeader(sh, block.BlockID(nil)))
	}
}

// TestWitnessBasesGapAtLowestFullBlock checks that a gap at exactly the lowest
// full block of a state-synced store lifts both bases above it.
func TestWitnessBasesGapAtLowestFullBlock(t *testing.T) {
	bs := NewBlockStore(dbm.NewMemDB())
	saveSignedHeaders(t, bs, 1, 3)

	block, parts, seen, _, _ := witnessBlock(t, 4)
	require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusOmitted))
	requireBases(t, bs, 5, 5)

	block, parts, seen, witnessParts, _ := witnessBlock(t, 5)
	require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
	requireBases(t, bs, 5, 5)
}

// TestWitnessBasesIgnoreOrphanGapsBelowLowestFullBlock simulates a crash in
// PruneBlocks after the block metas were deleted and before the witness keys
// were: the gap keys left below the new lowest full block must not affect the
// bases, and the next prune removes them.
func TestWitnessBasesIgnoreOrphanGapsBelowLowestFullBlock(t *testing.T) {
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)
	for h := int64(1); h <= 2; h++ {
		block, parts, seen, _, _ := witnessBlock(t, h)
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusOmitted))
	}
	for h := int64(3); h <= 5; h++ {
		block, parts, seen, witnessParts, _ := witnessBlock(t, h)
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
	}
	requireBases(t, bs, 3, 3)

	// Crash after the meta range was pruned up to 4, before pruneWitness ran.
	for h := int64(1); h < 4; h++ {
		require.NoError(t, db.Delete(blockMetaKey(h)))
	}
	requireBases(t, bs, 4, 4)
	requireBases(t, NewBlockStore(db), 4, 4)

	_, err := bs.PruneBlocks(5)
	require.NoError(t, err)
	requireNoWitnessKeys(t, db, 0, 5)
	requireBases(t, bs, 5, 5)
}

// TestWitnessBasesConcurrentSavePrune runs base queries and sidecar loads
// against concurrent saves and prunes. Under -race it checks the store has no
// data race; it also checks the queries never panic and always see a full block.
func TestWitnessBasesConcurrentSavePrune(t *testing.T) {
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)
	const top = int64(60)
	blocks := make([]func(), 0, top)
	for h := int64(1); h <= top; h++ {
		block, parts, seen, witnessParts, _ := witnessBlock(t, h)
		status := WitnessStatusValidated
		if h%7 == 0 {
			witnessParts, status = nil, WitnessStatusOmitted
		}
		blocks = append(blocks, func() {
			require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, status))
		})
	}
	blocks[0]()
	blocks[1]()

	var done atomic.Bool
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				wb, ok := bs.WitnessBase()
				if !ok {
					panic("witness base reported no full block while one is stored")
				}
				vb, ok := bs.ValidatedBase()
				if !ok {
					panic("validated base reported no full block while one is stored")
				}
				_ = vb
				_ = bs.LoadWitnessData(wb)
			}
		}()
	}
	for h := int64(3); h <= top; h++ {
		blocks[h-1]()
		if h%10 == 0 {
			_, err := bs.PruneBlocks(h - 5)
			require.NoError(t, err)
		}
	}
	done.Store(true)
	wg.Wait()
}

// BenchmarkWitnessBaseStateSynced measures WitnessBase on a store holding n
// backfilled signed headers below one full block, as after state sync.
func BenchmarkWitnessBaseStateSynced(b *testing.B) {
	for _, n := range []int64{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("headers=%d", n), func(b *testing.B) {
			db, err := dbm.NewGoLevelDB("bench", b.TempDir())
			require.NoError(b, err)
			defer db.Close()
			bs := NewBlockStore(db, WithUnsafeNoFsync())
			tt := &testing.T{}
			block, _, seen := fixedBlock(tt, 1, nil, types.Tx("header"))
			for h := int64(1); h <= n; h++ {
				block.Height = h
				seen.Height = h
				sh := &types.SignedHeader{Header: &block.Header, Commit: seen}
				require.NoError(b, bs.SaveSignedHeader(sh, block.BlockID(nil)))
			}
			full, parts, fullSeen := fixedBlock(tt, n+1, nil, types.Tx("plain"))
			bs.SaveBlock(full, parts, fullSeen)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				base, ok := bs.WitnessBase()
				if !ok || base != n+1 {
					b.Fatalf("witness base %d, ok %v, want %d", base, ok, n+1)
				}
			}
		})
	}
}

// TestLoadWitnessDataMissingPart checks that a sidecar with any part missing,
// as after a partial deletion, reads as not held rather than truncated.
func TestLoadWitnessDataMissingPart(t *testing.T) {
	db := dbm.NewMemDB()
	bs := NewBlockStore(db)
	block, parts, seen, witnessParts, sidecar := witnessBlock(t, 1)
	require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, WitnessStatusValidated))
	require.Equal(t, sidecar, bs.LoadWitnessData(1))

	require.NoError(t, db.Delete(witnessPartKey(1, int(witnessParts.Total())-1)))
	require.Nil(t, bs.LoadWitnessData(1))
	require.NotNil(t, bs.LoadWitnessPart(1, 0))
}

// TestLowestFullBlockShapes sweeps store shapes: k backfilled signed headers
// below m full blocks starting at an initial height, pruned below p, and checks
// the bases against the first full block that survives the prune.
func TestLowestFullBlockShapes(t *testing.T) {
	const initial = int64(100)
	for k := int64(0); k <= 5; k++ {
		for m := int64(0); m <= 4; m++ {
			for p := initial; p <= initial+k+m; p++ {
				t.Run(fmt.Sprintf("headers=%d,blocks=%d,prune=%d", k, m, p), func(t *testing.T) {
					bs := NewBlockStore(dbm.NewMemDB())
					if k > 0 {
						saveSignedHeaders(t, bs, initial, initial+k-1)
					}
					for h := initial + k; h < initial+k+m; h++ {
						block, parts, seen := fixedBlock(t, h, nil, types.Tx("plain"))
						require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, WitnessStatusNone))
					}
					if p > initial && p <= bs.Height() {
						_, err := bs.PruneBlocks(p)
						require.NoError(t, err)
					}
					if m == 0 {
						_, ok := bs.WitnessBase()
						require.False(t, ok)
						_, ok = bs.ValidatedBase()
						require.False(t, ok)
						return
					}
					want := initial + k
					if base := bs.Base(); base > want {
						want = base
					}
					requireBases(t, bs, want, want)
				})
			}
		}
	}
}

// revIterHookDB runs onReverseIter once before ReverseIterator on a matching
// key prefix, to deterministically interleave a prune between
// lowestFullBlockHeight and the witness gap scan.
type revIterHookDB struct {
	dbm.DB
	prefix        []byte
	onReverseIter func()
}

func (db *revIterHookDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	if hook := db.onReverseIter; hook != nil && len(start) >= len(db.prefix) && string(start[:len(db.prefix)]) == string(db.prefix) {
		db.onReverseIter = nil
		hook()
	}
	return db.DB.ReverseIterator(start, end)
}

// TestWitnessBaseRetryWhenPrunedBeforeGapScan verifies that WitnessBase and
// ValidatedBase do not regress to a stale pre-prune lowest full block when
// PruneBlocks deletes blocks and their gap keys between lowestFullBlockHeight
// and the gap ReverseIterator.
func TestWitnessBaseRetryWhenPrunedBeforeGapScan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix int64
		query  func(*BlockStore) (int64, bool)
	}{
		{name: "WitnessBase", prefix: prefixWitnessNotHeld, query: (*BlockStore).WitnessBase},
		{name: "ValidatedBase", prefix: prefixWitnessNotValidated, query: (*BlockStore).ValidatedBase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &revIterHookDB{
				DB:     dbm.NewMemDB(),
				prefix: witnessGapKey(tc.prefix, 0)[:1],
			}
			bs := NewBlockStore(db)
			for h := int64(1); h <= 6; h++ {
				block, parts, seen, witnessParts, _ := witnessBlock(t, h)
				status := WitnessStatusValidated
				if h == 3 {
					witnessParts, status = nil, WitnessStatusOmitted
				}
				require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, status))
			}

			db.onReverseIter = func() {
				_, err := bs.PruneBlocks(5)
				require.NoError(t, err)
			}
			base, ok := tc.query(bs)
			require.Nil(t, db.onReverseIter, "gap scan hook did not run")
			require.True(t, ok)
			require.Equal(t, int64(5), base)
		})
	}
}

// TestWitnessBasesAtCoherentAcrossConcurrentSaveAndPrune verifies that
// WitnessBasesAt always observes both witness bases from one consistent store
// snapshot bounded to maxHeight under concurrent commits, sidecar pruning, and
// block pruning.
func TestWitnessBasesAtCoherentAcrossConcurrentSaveAndPrune(t *testing.T) {
	bs := NewBlockStore(dbm.NewMemDB())
	const top = int64(60)
	blocks := make([]func(), 0, top)
	for h := int64(1); h <= top; h++ {
		block, parts, seen, witnessParts, _ := witnessBlock(t, h)
		status := WitnessStatusValidated
		if h%7 == 0 {
			witnessParts, status = nil, WitnessStatusOmitted
		}
		blocks = append(blocks, func() {
			require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, status))
		})
	}
	blocks[0]()
	blocks[1]()

	var done atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				maxH := bs.Height()
				wb, vb, ok := bs.WitnessBasesAt(maxH)
				if !ok {
					// Only possible if PruneBlocks pruned past maxH.
					if bs.Base() <= maxH {
						panic(fmt.Sprintf("WitnessBasesAt(%d) returned !ok while Base()=%d", maxH, bs.Base()))
					}
					continue
				}
				if wb < 1 || wb > maxH+1 {
					panic(fmt.Sprintf("WitnessBase %d outside [1, %d]", wb, maxH+1))
				}
				if vb < 1 || vb > maxH+1 {
					panic(fmt.Sprintf("ValidatedBase %d outside [1, %d]", vb, maxH+1))
				}
				// Sidecars are only pruned on validated blocks, and omitted blocks
				// here are never held, so WitnessBase can never trail ValidatedBase.
				if wb < vb {
					panic(fmt.Sprintf("WitnessBase %d < ValidatedBase %d at maxHeight %d", wb, vb, maxH))
				}
			}
		}()
	}
	for h := int64(3); h <= top; h++ {
		blocks[h-1]()
		if h%5 == 0 && h > 5 {
			_, err := bs.PruneSidecars(h - 2)
			require.NoError(t, err)
		}
		if h%10 == 0 {
			_, err := bs.PruneBlocks(h - 5)
			require.NoError(t, err)
		}
	}
	done.Store(true)
	wg.Wait()
}
