package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	"github.com/dashpay/tenderdash/internal/mempool"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	indexermocks "github.com/dashpay/tenderdash/internal/state/indexer/mocks"
	"github.com/dashpay/tenderdash/internal/state/indexer/sink/kv"
	statemocks "github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

const (
	consensusVersion2 = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	consensusVersion3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
)

// versionsStore answers LoadConsensusParams with the consensus version of each
// height in versions, and ConsensusVersionActivationStore queries from the
// non-pruned activations and knownFrom maps.
type versionsStore struct {
	sm.Store
	versions    map[int64]int32
	activations map[int32]int64
	knownFrom   map[int32]int64
}

var _ sm.ConsensusVersionActivationStore = versionsStore{}

func (s versionsStore) LoadConsensusVersionActivationHeight(version int32) (int64, bool, error) {
	if version < 0 {
		return 0, false, fmt.Errorf("invalid consensus version: %d", version)
	}
	h, ok := s.activations[version]
	return h, ok, nil
}

func (s versionsStore) LoadConsensusVersionKnownFromHeight(version int32) (int64, bool, error) {
	if version < 0 {
		return 0, false, fmt.Errorf("invalid consensus version: %d", version)
	}
	h, ok := s.knownFrom[version]
	return h, ok, nil
}

func applyWitnessConsensusVersion(params *types.ConsensusParams, version int32) {
	params.Version.ConsensusVersion = version
	if version >= consensusVersion3 {
		params.Block.MaxWitnessBytes = 1 << 20
		params.Validator.VotingPowerThreshold = ptr(uint64(0))
		params.Timeout.ProposerHeartbeat = time.Second
		params.Timeout.ProposerSilence = 5 * time.Second
	}
}

func (s versionsStore) LoadConsensusParams(height int64) (types.ConsensusParams, error) {
	v, ok := s.versions[height]
	if !ok {
		return types.ConsensusParams{}, errors.New("no consensus params")
	}
	params := *types.DefaultConsensusParams()
	applyWitnessConsensusVersion(&params, v)
	return params, nil
}

// readRecorder records the keys read from a DB.
type readRecorder struct {
	dbm.DB
	mtx  sync.Mutex
	keys [][]byte
}

func (d *readRecorder) Get(key []byte) ([]byte, error) {
	d.mtx.Lock()
	d.keys = append(d.keys, append([]byte(nil), key...))
	d.mtx.Unlock()
	return d.DB.Get(key)
}

// takeKeys returns the keys read since the last call.
func (d *readRecorder) takeKeys() [][]byte {
	d.mtx.Lock()
	defer d.mtx.Unlock()
	keys := d.keys
	d.keys = nil
	return keys
}

// witnessChain is a stored chain with blocks before and after activation, with
// sidecars held, omitted and deleted, and every transaction indexed.
type witnessChain struct {
	env         *Environment
	db          *readRecorder
	store       *store.BlockStore
	blocks      map[int64]*types.Block
	envelopes   map[int64]types.Tx
	witnesses   map[int64][]byte
	versions    map[int64]int32
	activations map[int32]int64
}

// witnessHeld describes how a block with a sidecar is saved.
type witnessHeld int

const (
	noSidecar        witnessHeld = iota // the block has no witness commitment
	validatedHeld                       // validated, sidecar held
	omittedNotHeld                      // omitted, sidecar not held
	omittedHeld                         // omitted, sidecar held
	validatedDeleted                    // validated, sidecar deleted afterwards (pruned)
	legacyCommitment                    // before activation: stored bytes carry a commitment the block passed to SaveBlock lacks
)

type chainBlock struct {
	version int32
	held    witnessHeld
	plain   []string // transactions without witnesses, before the envelope if any
}

func saveWitnessBlock(
	t *testing.T,
	bs *store.BlockStore,
	sink indexer.EventSink,
	height int64,
	held witnessHeld,
	txs types.Txs,
	sidecar []byte,
) *types.Block {
	t.Helper()
	var witnessParts *types.PartSet
	edit := func(*types.Block) {}
	if sidecar != nil {
		var err error
		witnessParts, err = types.MakeWitnessPartSet(sidecar)
		require.NoError(t, err)
		header := witnessParts.Header()
		edit = func(b *types.Block) { b.WitnessPartSetHeader = &header }
	}
	block, parts, seen := rpcTestBlock(t, height, edit, txs...)
	switch held {
	case noSidecar:
		bs.SaveBlock(block, parts, seen)
	case legacyCommitment:
		// A peer's block parts carry the commitment; the node decodes the
		// block without it, as ReceivedBlockFromProto does, and saves both.
		received := *block.WitnessPartSetHeader
		block.WitnessPartSetHeader = nil
		bs.SaveBlock(block, parts, seen)
		block.WitnessPartSetHeader = &received
	case validatedHeld, validatedDeleted:
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, store.WitnessStatusValidated))
	case omittedNotHeld:
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, nil, store.WitnessStatusOmitted))
	case omittedHeld:
		require.NoError(t, bs.SaveBlockWithWitness(block, parts, seen, witnessParts, store.WitnessStatusOmitted))
	default:
		t.Fatalf("unsupported witnessHeld %d at height %d", held, height)
	}
	indexTxs(t, sink, block)
	return block
}

func assertTxWitness(t *testing.T, env *Environment, tx types.Tx, prove bool, wantWitness []byte, wantNotHeld bool) {
	t.Helper()
	res, err := env.Tx(t.Context(), &coretypes.RequestTx{Hash: tx.Hash(), Prove: prove})
	require.NoError(t, err)
	assert.Equal(t, wantWitness, res.Witness)
	assert.Equal(t, wantNotHeld, res.WitnessNotHeld)

	keys := jsonKeys(t, res)
	_, hasWitness := keys["witness"]
	_, hasNotHeld := keys["witness_not_held"]
	assert.Equal(t, wantWitness != nil, hasWitness)
	assert.Equal(t, wantNotHeld, hasNotHeld)
}

func newWitnessChain(t *testing.T, chain []chainBlock) *witnessChain {
	t.Helper()
	c := &witnessChain{
		db:        &readRecorder{DB: dbm.NewMemDB()},
		blocks:    map[int64]*types.Block{},
		envelopes: map[int64]types.Tx{},
		witnesses: map[int64][]byte{},
	}
	c.store = store.NewBlockStore(c.db)
	sink := kv.NewEventSink(dbm.NewMemDB())
	versions := map[int64]int32{}
	activations := map[int32]int64{}
	c.versions = versions
	c.activations = activations

	for i, cb := range chain {
		height := int64(i + 1)
		versions[height] = cb.version
		if _, ok := activations[cb.version]; !ok {
			activations[cb.version] = height
		}
		var txs types.Txs
		for _, p := range cb.plain {
			txs = append(txs, types.Tx(p))
		}
		var sidecar []byte
		if cb.held != noSidecar {
			witness := []byte(fmt.Sprintf("witness of height %d", height))
			envelope := witnessEnvelope(witness)
			if cb.held == legacyCommitment {
				envelope = legacyMarkerTx
			}
			c.envelopes[height], c.witnesses[height] = envelope, witness
			txs = append(txs, envelope)
			entries := make(types.WitnessData, len(txs))
			entries[len(txs)-1] = witness
			sidecar = entries.Encode()
		}

		block := saveWitnessBlock(t, c.store, sink, height, cb.held, txs, sidecar)
		if cb.held == validatedDeleted {
			c.deleteSidecar(t, height)
		}
		c.blocks[height] = block
	}

	c.env = &Environment{
		StateStore: versionsStore{versions: versions, activations: activations},
		BlockStore: c.store,
		EventSinks: []indexer.EventSink{sink},
		Logger:     log.NewNopLogger(),
	}
	return c
}

// deleteSidecar deletes the stored sidecar of height, keeping its block and
// witness status, as sidecar pruning does.
func (c *witnessChain) deleteSidecar(t *testing.T, height int64) {
	t.Helper()
	c.db.takeKeys()
	require.NotNil(t, c.store.LoadWitnessPart(height, 0))
	keys := c.db.takeKeys()
	require.Len(t, keys, 1)
	require.NoError(t, c.db.Delete(keys[0]))
	require.Nil(t, c.store.LoadWitnessData(height))
}

// standardWitnessChain: 1 before activation with a peer's commitment in the
// stored bytes; 2 validated and held; 3 omitted and not held; 4 validated with
// the sidecar pruned; 5 without a sidecar; 6 omitted and held.
func standardWitnessChain(t *testing.T) *witnessChain {
	t.Helper()
	return newWitnessChain(t, []chainBlock{
		{version: consensusVersion2, held: legacyCommitment, plain: []string{"plain-1"}},
		{version: consensusVersion3, held: validatedHeld, plain: []string{"plain-2"}},
		{version: consensusVersion3, held: omittedNotHeld},
		{version: consensusVersion3, held: validatedDeleted},
		{version: consensusVersion3, plain: []string{"plain-5"}},
		{version: consensusVersion3, held: omittedHeld},
	})
}

func jsonKeys(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	bz, err := json.Marshal(v)
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(bz, &keys))
	return keys
}

// The tx route returns the witness a transaction was committed with, and tells
// an empty witness from a sidecar the node does not hold.
func TestTxWitness(t *testing.T) {
	c := standardWitnessChain(t)

	testCases := []struct {
		name        string
		tx          types.Tx
		prove       bool
		wantWitness []byte
		wantNotHeld bool
	}{
		{name: "marker before activation", tx: c.envelopes[1]},
		{name: "plain before activation", tx: types.Tx("plain-1")},
		{name: "envelope held", tx: c.envelopes[2], wantWitness: c.witnesses[2]},
		{name: "envelope held with proof", tx: c.envelopes[2], prove: true, wantWitness: c.witnesses[2]},
		{name: "plain beside an envelope", tx: types.Tx("plain-2")},
		{name: "envelope omitted", tx: c.envelopes[3], wantNotHeld: true},
		{name: "envelope with pruned sidecar", tx: c.envelopes[4], wantNotHeld: true},
		{name: "plain after activation", tx: types.Tx("plain-5")},
		{name: "envelope omitted and held", tx: c.envelopes[6], wantWitness: c.witnesses[6]},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assertTxWitness(t, c.env, tc.tx, tc.prove, tc.wantWitness, tc.wantNotHeld)
		})
	}
}

func TestTxCorruptWitnessSidecar(t *testing.T) {
	c := standardWitnessChain(t)
	tx := c.envelopes[2] // indexed at position 1
	txs := c.blocks[2].Txs
	witness := c.witnesses[2]
	for _, tc := range []struct {
		name    string
		txs     types.Txs
		sidecar []byte
	}{
		{"decode failure", txs, []byte{0xff}},
		{"empty envelope witness", txs, types.WitnessData{nil, nil}.Encode()},
		{"wrong entry count", append(txs, types.Tx("extra")), types.WitnessData{nil, witness}.Encode()},
		{"index out of range", txs[:1], types.WitnessData{witness}.Encode()},
		{"corrupt part", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the indexed transaction while replacing the stored block and sidecar.
			if tc.sidecar != nil {
				bs := store.NewBlockStore(dbm.NewMemDB())
				saveWitnessBlock(t, bs, kv.NewEventSink(dbm.NewMemDB()), 2, validatedHeld, tc.txs, tc.sidecar)
				c.env.BlockStore = bs
			} else {
				bs := statemocks.NewBlockStore(t)
				bs.EXPECT().LoadBlockMeta(int64(2)).Return(c.store.LoadBlockMeta(2))
				bs.EXPECT().ReadWitnessData(int64(2)).Return(nil, fmt.Errorf("part: %w", store.ErrCorruptRecord))
				c.env.BlockStore = bs
			}
			var logs bytes.Buffer
			logger, err := log.NewLogger(log.LogLevelDebug, &logs)
			require.NoError(t, err)
			c.env.Logger = logger

			res, err := c.env.Tx(t.Context(), &coretypes.RequestTx{Hash: tx.Hash()})
			require.NoError(t, err)
			require.NotNil(t, res)
			assert.Equal(t, tx, res.Tx)
			assert.True(t, res.WitnessNotHeld)
			assert.Nil(t, res.Witness)
			assert.Contains(t, logs.String(), "corrupt")
			assert.Contains(t, logs.String(), `"height":2`)
		})
	}
}

func TestTxWitnessNegativeTransactionCount(t *testing.T) {
	c := standardWitnessChain(t)
	meta := c.store.LoadBlockMeta(2)
	meta.NumTxs = -1
	bs := statemocks.NewBlockStore(t)
	bs.EXPECT().LoadBlockMeta(int64(2)).Return(meta)
	bs.EXPECT().ReadWitnessData(int64(2)).Return(c.store.LoadWitnessData(2), nil)
	c.env.BlockStore = bs
	var logs bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelDebug, &logs)
	require.NoError(t, err)
	c.env.Logger = logger

	assertTxWitness(t, c.env, c.envelopes[2], false, nil, true)
	assert.Contains(t, logs.String(), "corrupt")
	assert.Contains(t, logs.String(), `"height":2`)
}

func TestTxWitnessReadError(t *testing.T) {
	c := standardWitnessChain(t)
	readErr := errors.New("database unavailable")
	bs := statemocks.NewBlockStore(t)
	bs.EXPECT().LoadBlockMeta(int64(2)).Return(c.store.LoadBlockMeta(2))
	bs.EXPECT().ReadWitnessData(int64(2)).Return(nil, readErr)
	c.env.BlockStore = bs
	res, err := c.env.Tx(t.Context(), &coretypes.RequestTx{Hash: c.envelopes[2].Hash()})
	require.ErrorIs(t, err, readErr)
	assert.Nil(t, res)
}

// A sidecar deleted with its block is not held either.
// pruneBelow prunes the blocks and the consensus params of every height below
// retainHeight, as the application's retain_height does.
func (c *witnessChain) pruneBelow(t *testing.T, retainHeight int64) {
	t.Helper()
	_, err := c.store.PruneBlocks(retainHeight)
	require.NoError(t, err)
	for h := range c.versions {
		if h < retainHeight {
			delete(c.versions, h)
		}
	}
}

// A sidecar deleted with its block is not held either. The consensus params of
// a pruned height are gone; the non-pruned activation table preserves the exact
// v3 activation boundary.
func TestTxWitnessOfPrunedBlock(t *testing.T) {
	testCases := []struct {
		name  string
		chain []chainBlock
		// baseParamsPruned drops the params of the base too, as a second prune
		// does between reading the base and loading its params.
		baseParamsPruned bool
		// clearActivation removes recorded v3 activation to confirm later
		// base/tip params are never used to infer a pruned tx's version.
		clearActivation bool
		wantNotHeld     bool
	}{
		{
			name: "after activation",
			chain: []chainBlock{
				{version: consensusVersion3, held: validatedHeld},
				{version: consensusVersion3, plain: []string{"plain-2"}},
			},
			wantNotHeld: true,
		},
		{
			name: "before activation",
			chain: []chainBlock{
				{version: consensusVersion2, held: legacyCommitment},
				{version: consensusVersion2, plain: []string{"plain-2"}},
			},
		},
		{
			name: "activation above the base",
			chain: []chainBlock{
				{version: consensusVersion2, held: legacyCommitment},
				{version: consensusVersion2, plain: []string{"plain-2"}},
				{version: consensusVersion3, plain: []string{"plain-3"}},
			},
		},
		{
			// Activation at height 2 is preserved across pruning, so height 1
			// is known to precede segregated witness and has no witness fields.
			name: "activation pruned",
			chain: []chainBlock{
				{version: consensusVersion2, held: legacyCommitment},
				{version: consensusVersion3, plain: []string{"plain-2"}},
			},
		},
		{
			name: "after activation, base params pruned",
			chain: []chainBlock{
				{version: consensusVersion3, held: validatedHeld},
				{version: consensusVersion3, plain: []string{"plain-2"}},
				{version: consensusVersion3, plain: []string{"plain-3"}},
			},
			baseParamsPruned: true,
			wantNotHeld:      true,
		},
		{
			name: "before activation, base params pruned",
			chain: []chainBlock{
				{version: consensusVersion2, held: legacyCommitment},
				{version: consensusVersion2, plain: []string{"plain-2"}},
				{version: consensusVersion2, plain: []string{"plain-3"}},
			},
			baseParamsPruned: true,
		},
		{
			name: "no activation recorded does not infer from later v3 base or tip",
			chain: []chainBlock{
				{version: consensusVersion2, held: legacyCommitment},
				{version: consensusVersion3, plain: []string{"plain-2"}},
				{version: consensusVersion3, plain: []string{"plain-3"}},
			},
			clearActivation: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := newWitnessChain(t, tc.chain)
			c.pruneBelow(t, 2)
			if tc.baseParamsPruned {
				delete(c.versions, c.store.Base())
			}
			if tc.clearActivation {
				delete(c.activations, consensusVersion3)
			}

			assertTxWitness(t, c.env, c.envelopes[1], false, nil, tc.wantNotHeld)

			h := coretypes.Int64(1)
			_, err := c.env.BlockWitness(t.Context(), &coretypes.RequestBlockInfo{Height: &h})
			require.ErrorIs(t, err, coretypes.ErrWitnessNotHeld)
		})
	}
}

// block_witness returns the committed sidecar of a height, nothing for a
// block without one, and ErrWitnessNotHeld for a sidecar the node does not
// hold.
func TestBlockWitness(t *testing.T) {
	c := standardWitnessChain(t)

	testCases := []struct {
		name        string
		height      *int64
		wantSidecar []byte
		wantErr     error
	}{
		{name: "before activation", height: ptr(int64(1))},
		{name: "held", height: ptr(int64(2)), wantSidecar: types.WitnessData{nil, c.witnesses[2]}.Encode()},
		{name: "omitted", height: ptr(int64(3)), wantErr: coretypes.ErrWitnessNotHeld},
		{name: "pruned", height: ptr(int64(4)), wantErr: coretypes.ErrWitnessNotHeld},
		{name: "no sidecar", height: ptr(int64(5))},
		{name: "latest", wantSidecar: types.WitnessData{c.witnesses[6]}.Encode()},
		{name: "above the latest block", height: ptr(int64(7)), wantErr: coretypes.ErrHeightExceedsChainHead},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &coretypes.RequestBlockInfo{}
			if tc.height != nil {
				h := coretypes.Int64(*tc.height)
				req.Height = &h
			}
			res, err := c.env.BlockWitness(t.Context(), req)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			wantHeight := int64(6)
			if tc.height != nil {
				wantHeight = *tc.height
			}
			assert.Equal(t, wantHeight, res.Height)
			assert.Equal(t, tc.wantSidecar, res.Sidecar)
			_, hasSidecar := jsonKeys(t, res)["sidecar"]
			assert.Equal(t, tc.wantSidecar != nil, hasSidecar)
		})
	}

	assert.Contains(t, NewRoutesMap(c.env, nil), "block_witness")
}

func ptr[T any](v T) *T { return &v }

// Before activation, block routes show a block as releases without segregated
// witness do, even when its stored bytes carry a peer's commitment.
func TestBlockRoutesLegacyView(t *testing.T) {
	c := standardWitnessChain(t)
	sink := indexermocks.NewEventSink(t)
	sink.On("Type").Return(indexer.KV)
	sink.On("SearchBlockEvents", mock.Anything, mock.Anything).Return([]int64{1, 2}, nil)
	c.env.EventSinks = []indexer.EventSink{sink}

	want := map[int64]*types.PartSetHeader{1: nil, 2: c.blocks[2].WitnessPartSetHeader}
	require.NotNil(t, want[2])
	for height, wantHeader := range want {
		h := coretypes.Int64(height)
		res, err := c.env.Block(t.Context(), &coretypes.RequestBlockInfo{Height: &h})
		require.NoError(t, err)
		assert.Equal(t, wantHeader, res.Block.WitnessPartSetHeader, "block %d", height)

		byHash, err := c.env.BlockByHash(t.Context(), &coretypes.RequestBlockByHash{Hash: res.BlockID.Hash})
		require.NoError(t, err)
		assert.Equal(t, wantHeader, byHash.Block.WitnessPartSetHeader, "block_by_hash %d", height)
	}

	found, err := c.env.BlockSearch(t.Context(), &coretypes.RequestBlockSearch{Query: "block.height >= 1", OrderBy: "asc"})
	require.NoError(t, err)
	require.Len(t, found.Blocks, 2)
	assert.Nil(t, found.Blocks[0].Block.WitnessPartSetHeader)
	assert.Equal(t, want[2], found.Blocks[1].Block.WitnessPartSetHeader)
}

// status reports the witness base and the validated base once the rules are in
// force at the latest block.
func TestStatusWitnessBases(t *testing.T) {
	c := standardWitnessChain(t)
	proxyApp := clientmocks.NewClient(t)
	proxyApp.On("Info", mock.Anything, mock.Anything).Return(nil, errors.New("no app"))
	c.env.ProxyApp = proxyApp

	status, err := c.env.Status(t.Context())
	require.NoError(t, err)
	// Height 3 has a sidecar the node does not hold, height 6 one it did not
	// validate; the sidecar pruned at height 4 is not recorded by this store.
	assert.Equal(t, int64(4), status.SyncInfo.WitnessBase)
	assert.Equal(t, int64(7), status.SyncInfo.ValidatedBase)
	keys := jsonKeys(t, status.SyncInfo)
	assert.JSONEq(t, `"4"`, string(keys["witness_base"]))
	assert.JSONEq(t, `"7"`, string(keys["validated_base"]))
}

// unconfirmed_txs and unconfirmed_tx return the witness of each transaction.
func TestUnconfirmedTxsWitnesses(t *testing.T) {
	env, _ := witnessTestEnvironment(t, tmproto.VersionParams_CONSENSUS_VERSION_3, 1<<20)
	witness := []byte("pending witness")
	envelope := witnessEnvelope(witness)
	plain := types.Tx("pending plain")

	require.NoError(t, env.Mempool.CheckTx(t.Context(), plain, nil, mempool.TxInfo{}))
	plainOnly, err := env.UnconfirmedTxs(t.Context(), &coretypes.RequestUnconfirmedTxs{})
	require.NoError(t, err)
	assert.NotContains(t, jsonKeys(t, plainOnly), "witnesses")

	require.NoError(t, env.Mempool.CheckTx(t.Context(), envelope, nil, mempool.TxInfo{Witness: witness}))
	all, err := env.UnconfirmedTxs(t.Context(), &coretypes.RequestUnconfirmedTxs{})
	require.NoError(t, err)
	assert.Equal(t, []types.Tx{plain, envelope}, all.Txs)
	assert.Equal(t, [][]byte{{}, witness}, all.Witnesses)
	assert.JSONEq(t, `["", "cGVuZGluZyB3aXRuZXNz"]`, string(jsonKeys(t, all)["witnesses"]))

	page, perPage := coretypes.Int64(2), coretypes.Int64(1)
	second, err := env.UnconfirmedTxs(t.Context(), &coretypes.RequestUnconfirmedTxs{Page: &page, PerPage: &perPage})
	require.NoError(t, err)
	assert.Equal(t, []types.Tx{envelope}, second.Txs)
	assert.Equal(t, [][]byte{witness}, second.Witnesses)

	one, err := env.UnconfirmedTx(t.Context(), &coretypes.RequestUnconfirmedTx{TxHash: envelope.Hash()})
	require.NoError(t, err)
	assert.Equal(t, envelope, one.Tx)
	assert.Equal(t, witness, one.Witness)

	none, err := env.UnconfirmedTx(t.Context(), &coretypes.RequestUnconfirmedTx{TxHash: plain.Hash()})
	require.NoError(t, err)
	assert.NotContains(t, jsonKeys(t, none), "witness")
}
