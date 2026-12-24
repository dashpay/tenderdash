package state

import (
	"context"

	"github.com/dashpay/tenderdash/types"
)

//------------------------------------------------------
// blockchain services types
// NOTE: Interfaces used by RPC must be thread safe!
//------------------------------------------------------

//go:generate ../../scripts/mockery_generate.sh BlockStore

//------------------------------------------------------
// blockstore

// BlockStore defines the interface used by the ConsensusState.
type BlockStore interface {
	Base() int64
	Height() int64
	CoreChainLockedHeight() uint32
	Size() int64

	LoadBaseMeta() *types.BlockMeta
	LoadBlockMeta(height int64) *types.BlockMeta
	LoadBlock(height int64) *types.Block

	SaveBlock(block *types.Block, blockParts *types.PartSet, seenCommit *types.Commit)
	// SaveBlockWithWitness saves a block as SaveBlock does and, for a block
	// with a witness commitment, its sidecar and witness status, all in one
	// atomic write. Nothing is written when an error is returned.
	SaveBlockWithWitness(
		block *types.Block,
		blockParts *types.PartSet,
		seenCommit *types.Commit,
		witnessParts *types.PartSet,
		status types.WitnessStatus,
	) error

	PruneBlocks(height int64) (uint64, error)
	PruneSidecars(height int64) (uint64, error)

	LoadBlockByHash(hash []byte) *types.Block
	LoadBlockMetaByHash(hash []byte) *types.BlockMeta
	LoadBlockPart(height int64, index int) *types.Part
	// LoadWitnessPart returns the part at index of the sidecar of the block at
	// height, or nil if the store does not hold it.
	LoadWitnessPart(height int64, index int) *types.Part

	LoadBlockCommit(height int64) *types.Commit
	LoadSeenCommit() *types.Commit
	LoadSeenCommitAt(height int64) *types.Commit

	// SaveBlockSeed saves a verified seed of the block at its height, and drops
	// the ones before it: from then on the block after carries them.
	SaveBlockSeed(seed *types.BlockSeed) error
	// LoadBlockSeed returns the saved seed of the block at height, or nil.
	LoadBlockSeed(height int64) *types.BlockSeed

	// LoadWitnessData returns the sidecar of the block at height as committed,
	// or nil if the store does not hold it.
	LoadWitnessData(height int64) []byte
	// WitnessBase returns the lowest height from which the store holds the
	// sidecar of every block that has one; ok is false when it holds no full block.
	WitnessBase() (base int64, ok bool)
	// ReadWitnessData is LoadWitnessData returning, instead of panicking, a
	// database read error as is and a record that does not decode as a
	// store.ErrCorruptRecord.
	ReadWitnessData(height int64) ([]byte, error)
	// ReadWitnessStatus returns the witness status recorded for the block at
	// height, or WitnessStatusNone, with the errors of ReadWitnessData.
	ReadWitnessStatus(height int64) (types.WitnessStatus, error)
}

//-----------------------------------------------------------------------------
// evidence pool

//go:generate ../../scripts/mockery_generate.sh EvidencePool

// EvidencePool defines the EvidencePool interface used by State.
type EvidencePool interface {
	PendingEvidence(maxBytes int64) (ev []types.Evidence, size int64)
	AddEvidence(context.Context, types.Evidence) error
	Update(context.Context, State, types.EvidenceList)
	CheckEvidence(context.Context, types.EvidenceList) error
}

// EmptyEvidencePool is an empty implementation of EvidencePool, useful for testing. It also complies
// to the consensus evidence pool interface
type EmptyEvidencePool struct{}

func (EmptyEvidencePool) PendingEvidence(_maxBytes int64) (ev []types.Evidence, size int64) {
	return nil, 0
}
func (EmptyEvidencePool) AddEvidence(context.Context, types.Evidence) error { return nil }
func (EmptyEvidencePool) Update(context.Context, State, types.EvidenceList) {}
func (EmptyEvidencePool) CheckEvidence(_ctx context.Context, _evList types.EvidenceList) error {
	return nil
}
func (EmptyEvidencePool) ReportConflictingVotes(_voteA, _voteB *types.Vote) {}
