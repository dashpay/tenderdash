package state_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	abcimocks "github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/internal/eventbus"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	sf "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/rand"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const version3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)

// witnessEnvelope returns a version-1 envelope that commits to witness.
func witnessEnvelope(witness []byte, body string) types.Tx {
	return types.NewWitnessEnvelope(witness, []byte(body))
}

type witnessExecFixture struct {
	ctx       context.Context
	state     sm.State
	app       *abcimocks.Application
	pool      *mpmocks.Mempool
	blockExec *sm.BlockExecutor
	client    abciclient.Client
}

// newWitnessExecFixture returns a block executor at the initial height whose
// consensus parameters have the given version and Block.MaxWitnessBytes.
func newWitnessExecFixture(t *testing.T, version int32, maxWitnessBytes int64) *witnessExecFixture {
	t.Helper()
	ctx := t.Context()
	logger := log.NewNopLogger()
	app := abcimocks.NewApplication(t)
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, _ := makeState(t, 1, 1)
	state.ConsensusParams.Version.ConsensusVersion = version
	state.ConsensusParams.Block.MaxWitnessBytes = maxWitnessBytes
	if state.ConsensusParams.Version.FullCommitmentEnabled() {
		zero := uint64(0)
		state.ConsensusParams.Validator.VotingPowerThreshold = &zero
		state.ConsensusParams.Timeout.ProposerHeartbeat = time.Second
		state.ConsensusParams.Timeout.ProposerSilence = 5 * time.Second
	}
	pool := mpmocks.NewMempool(t)
	blockExec := sm.NewBlockExecutor(sm.NewStore(stateDB), proxyApp, pool, sm.EmptyEvidencePool{},
		store.NewBlockStore(dbm.NewMemDB()), eventBus)
	return &witnessExecFixture{ctx: ctx, state: state, app: app, pool: pool, blockExec: blockExec, client: proxyApp}
}

// prepare runs CreateProposalBlock on reaped txs and witnesses, answered with
// records; it returns the request the application received.
func (f *witnessExecFixture) prepare(t *testing.T, reaped types.Txs, reapedWitnesses types.WitnessData,
	records []*abci.TxRecord,
) (*types.Block, *types.PartSet, *abci.RequestPrepareProposal, error) {
	t.Helper()
	f.pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).
		Return(reaped, reapedWitnesses).Once()
	f.pool.On("RemoveTxByKey", mock.Anything).Return(nil).Maybe()
	var included int
	for _, r := range records {
		if r.Action == abci.TxRecord_UNMODIFIED || r.Action == abci.TxRecord_ADDED {
			included++
		}
	}
	var request *abci.RequestPrepareProposal
	f.app.On("PrepareProposal", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { request = args.Get(1).(*abci.RequestPrepareProposal) }).
		Return(&abci.ResponsePrepareProposal{
			TxRecords:  records,
			AppHash:    make([]byte, crypto.DefaultAppHashSize),
			TxResults:  okResults(included),
			AppVersion: 1,
		}, nil).Once()
	proposer := f.state.GetProposerFromState(1, 0)
	block, parts, _, err := f.blockExec.CreateProposalBlock(f.ctx, 1, 0, f.state,
		types.NewCommit(0, 0, types.BlockID{}, nil, nil), nil, proposer.ProTxHash, 1)
	return block, parts, request, err
}

func okResults(n int) []*abci.ExecTxResult {
	results := make([]*abci.ExecTxResult, n)
	for i := range results {
		results[i] = &abci.ExecTxResult{Code: abci.CodeTypeOK}
	}
	return results
}

func readParts(t *testing.T, parts *types.PartSet) []byte {
	t.Helper()
	bz, err := io.ReadAll(parts.GetReader())
	require.NoError(t, err)
	return bz
}

func TestCreateProposalBlockBuildsSidecar(t *testing.T) {
	const maxWitnessBytes = 1000
	plain := types.Tx("plain=1")
	w1, w2 := []byte("witness one"), []byte("witness two")
	e1, e2 := witnessEnvelope(w1, "k1=v1"), witnessEnvelope(w2, "k2=v2")
	f := newWitnessExecFixture(t, version3, maxWitnessBytes)

	block, parts, req, err := f.prepare(t, types.Txs{plain, e1, e2}, types.WitnessData{nil, w1, w2},
		[]*abci.TxRecord{
			{Action: abci.TxRecord_UNMODIFIED, Tx: plain},
			{Action: abci.TxRecord_UNMODIFIED, Tx: e1, Witness: w1},
			// ignored in a removed record
			{Action: abci.TxRecord_REMOVED, Tx: e2, Witness: []byte("not the witness of e2")},
		})
	require.NoError(t, err)
	f.pool.AssertCalled(t, "ReapMaxBytesMaxGas", mock.Anything, mock.Anything, int64(maxWitnessBytes))
	assert.Equal(t, [][]byte{nil, w1, w2}, req.Witnesses)
	assert.EqualValues(t, maxWitnessBytes, req.MaxWitnessBytes)

	require.NotNil(t, parts)
	sidecar := types.WitnessData{nil, w1}.Encode()
	want, err := types.MakeWitnessPartSet(sidecar)
	require.NoError(t, err)
	assert.Equal(t, want.Header(), parts.Header())
	assert.Equal(t, sidecar, readParts(t, parts))
	require.NotNil(t, block.WitnessPartSetHeader)
	assert.Equal(t, want.Header(), *block.WitnessPartSetHeader)
	assert.Equal(t, types.Txs{plain, e1}, block.Txs)
	require.NoError(t, block.ValidateWitnessCommitment(f.state.ConsensusParams))
}

func TestCreateProposalBlockWithoutWitnesses(t *testing.T) {
	plain := types.Tx("plain=1")
	f := newWitnessExecFixture(t, version3, 1000)
	block, parts, req, err := f.prepare(t, types.Txs{plain}, nil,
		[]*abci.TxRecord{{Action: abci.TxRecord_UNMODIFIED, Tx: plain}})
	require.NoError(t, err)
	assert.Empty(t, req.Witnesses)
	assert.Nil(t, parts)
	assert.Nil(t, block.WitnessPartSetHeader)
}

func TestCreateProposalBlockRefusesInvalidWitnesses(t *testing.T) {
	w1 := []byte("witness one")
	e1 := witnessEnvelope(w1, "k1=v1")
	plain := types.Tx("plain=1")
	testCases := map[string]struct {
		maxWitnessBytes int64
		record          *abci.TxRecord
		wantErr         error
	}{
		"envelope without witness": {1000, &abci.TxRecord{Action: abci.TxRecord_UNMODIFIED, Tx: e1},
			types.ErrMalformedWitnessPair},
		"witness of another hash": {1000,
			&abci.TxRecord{Action: abci.TxRecord_UNMODIFIED, Tx: e1, Witness: []byte("other")},
			types.ErrMalformedWitnessPair},
		"witness beside a plain transaction": {1000,
			&abci.TxRecord{Action: abci.TxRecord_UNMODIFIED, Tx: plain, Witness: w1},
			types.ErrMalformedWitnessPair},
		"added witness over the budget": {20,
			&abci.TxRecord{Action: abci.TxRecord_ADDED, Tx: witnessEnvelope(make([]byte, 19), "x"),
				Witness: make([]byte, 19)},
			types.ErrSidecarTooLarge{Max: 20, Actual: 21}},
		"witnesses forbidden": {0,
			&abci.TxRecord{Action: abci.TxRecord_UNMODIFIED, Tx: e1, Witness: w1},
			types.ErrWitnessesForbidden},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			f := newWitnessExecFixture(t, version3, tc.maxWitnessBytes)
			_, _, _, err := f.prepare(t, types.Txs{plain, e1}, types.WitnessData{nil, w1}, []*abci.TxRecord{tc.record})
			require.ErrorIs(t, err, tc.wantErr)
			var tooLarge types.ErrSidecarTooLarge
			if errors.As(err, &tooLarge) {
				require.ErrorContains(t, err, "sidecar of 21 bytes exceeds the maximum 20")
			}
		})
	}
}

// Below CONSENSUS_VERSION_3 PrepareProposal carries no witness field, and a
// response with a witness is invalid.
func TestCreateProposalBlockBeforeActivation(t *testing.T) {
	plain := types.Tx("plain=1")
	f := newWitnessExecFixture(t, 2, 0)
	block, parts, req, err := f.prepare(t, types.Txs{plain}, nil,
		[]*abci.TxRecord{{Action: abci.TxRecord_UNMODIFIED, Tx: plain}})
	require.NoError(t, err)
	f.pool.AssertCalled(t, "ReapMaxBytesMaxGas", mock.Anything, mock.Anything, int64(0))
	assert.Nil(t, req.Witnesses)
	assert.Zero(t, req.MaxWitnessBytes)
	assert.Nil(t, parts)
	assert.Nil(t, block.WitnessPartSetHeader)

	_, _, _, err = f.prepare(t, types.Txs{plain}, nil,
		[]*abci.TxRecord{{Action: abci.TxRecord_UNMODIFIED, Tx: plain, Witness: []byte("w")}})
	assert.ErrorIs(t, err, types.ErrWitnessesForbidden)
}

// The response's limit sums raw transaction lengths; from CONSENSUS_VERSION_3
// the proposer also checks the encoded block against Block.MaxBytes.
func TestCreateProposalBlockChecksEncodedSize(t *testing.T) {
	for _, tc := range []struct {
		version int32
		wantErr bool
	}{{2, false}, {version3, true}} {
		t.Run(fmt.Sprint("version ", tc.version), func(t *testing.T) {
			f := newWitnessExecFixture(t, tc.version, 0)
			f.state.ConsensusParams.Block.MaxBytes = 10_000
			f.pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).
				Return(types.Txs{}, types.WitnessData(nil)).Once()
			f.app.On("PrepareProposal", mock.Anything, mock.Anything).Return(
				func(_ context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
					// Two-byte transactions filling MaxTxBytes, each encoded in four bytes.
					records := make([]*abci.TxRecord, req.MaxTxBytes/2)
					for i := range records {
						records[i] = &abci.TxRecord{Action: abci.TxRecord_ADDED,
							Tx: binary.BigEndian.AppendUint16(nil, uint16(i))}
					}
					return &abci.ResponsePrepareProposal{
						TxRecords:  records,
						AppHash:    make([]byte, crypto.DefaultAppHashSize),
						TxResults:  okResults(len(records)),
						AppVersion: 1,
					}, nil
				}).Once()
			proposer := f.state.GetProposerFromState(1, 0)
			_, _, _, err := f.blockExec.CreateProposalBlock(f.ctx, 1, 0, f.state,
				types.NewCommit(0, 0, types.BlockID{}, nil, nil), nil, proposer.ProTxHash, 1)
			if tc.wantErr {
				assert.ErrorContains(t, err, "exceeds the maximum 10000")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// witnessBlock returns a block at the initial height of f with txs and, when
// sidecar is set, the witness part set header of sidecar, and sidecar's parts.
func (f *witnessExecFixture) witnessBlock(t *testing.T, txs types.Txs, sidecar []byte) (*types.Block, *types.PartSet) {
	t.Helper()
	block, err := sf.MakeBlock(f.state, 1, types.NewCommit(0, 0, types.BlockID{}, nil, nil), 1)
	require.NoError(t, err)
	block.SetTxs(txs)
	if sidecar == nil {
		return block, nil
	}
	parts, err := types.MakeWitnessPartSet(sidecar)
	require.NoError(t, err)
	header := parts.Header()
	block.WitnessPartSetHeader = &header
	return block, parts
}

// expectProcessProposal makes the application accept every ProcessProposal
// of a block with n transactions and returns the requests it receives.
func (f *witnessExecFixture) expectProcessProposal(n int) *[]*abci.RequestProcessProposal {
	var requests []*abci.RequestProcessProposal
	f.app.On("ProcessProposal", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			requests = append(requests, args.Get(1).(*abci.RequestProcessProposal))
		}).
		Return(&abci.ResponseProcessProposal{
			Status:    abci.ResponseProcessProposal_ACCEPT,
			AppHash:   make([]byte, crypto.DefaultAppHashSize),
			TxResults: okResults(n),
		}, nil).Maybe()
	return &requests
}

func TestProcessProposalWitnesses(t *testing.T) {
	w1 := []byte("witness one")
	plain, e1 := types.Tx("plain=1"), witnessEnvelope(w1, "k1=v1")
	txs := types.Txs{plain, e1}
	sidecar := types.WitnessData{nil, w1}.Encode()
	otherParts, err := types.MakeWitnessPartSet(types.WitnessData{nil, []byte("other witness")}.Encode())
	require.NoError(t, err)

	t.Run("supplied", func(t *testing.T) {
		f := newWitnessExecFixture(t, version3, 1000)
		requests := f.expectProcessProposal(len(txs))
		block, parts := f.witnessBlock(t, txs, sidecar)
		crs, err := f.blockExec.ProcessProposal(f.ctx, block, sm.BlockWitnesses{Parts: parts}, 0, f.state, false,
			types.VerifiedCommit{})
		require.NoError(t, err)
		require.Len(t, *requests, 1)
		req := (*requests)[0]
		assert.Equal(t, [][]byte{{}, w1}, req.Witnesses)
		assert.False(t, req.WitnessesOmitted)
		header := parts.Header()
		wantHeader := header.ToProto()
		assert.Equal(t, &wantHeader, req.WitnessPartSetHeader)
		assert.False(t, crs.WitnessesOmitted)
	})

	t.Run("omitted", func(t *testing.T) {
		f := newWitnessExecFixture(t, version3, 1000)
		requests := f.expectProcessProposal(len(txs))
		block, parts := f.witnessBlock(t, txs, sidecar)
		crs, err := f.blockExec.ProcessProposal(f.ctx, block, sm.BlockWitnesses{Omitted: true}, 0, f.state, false,
			types.VerifiedCommit{})
		require.NoError(t, err)
		require.Len(t, *requests, 1)
		req := (*requests)[0]
		assert.Empty(t, req.Witnesses)
		assert.True(t, req.WitnessesOmitted)
		header := parts.Header()
		wantHeader := header.ToProto()
		assert.Equal(t, &wantHeader, req.WitnessPartSetHeader)
		assert.True(t, crs.WitnessesOmitted)
	})

	t.Run("omitted for a block without sidecar", func(t *testing.T) {
		f := newWitnessExecFixture(t, version3, 1000)
		requests := f.expectProcessProposal(1)
		block, _ := f.witnessBlock(t, types.Txs{plain}, nil)
		crs, err := f.blockExec.ProcessProposal(f.ctx, block, sm.BlockWitnesses{Omitted: true}, 0, f.state, false,
			types.VerifiedCommit{})
		require.NoError(t, err)
		require.Len(t, *requests, 1)
		assert.False(t, (*requests)[0].WitnessesOmitted)
		assert.Nil(t, (*requests)[0].WitnessPartSetHeader)
		assert.False(t, crs.WitnessesOmitted)
	})

	refusals := map[string]struct {
		txs       types.Txs
		sidecar   []byte
		witnesses func(parts *types.PartSet) sm.BlockWitnesses
		invalid   bool
	}{
		"missing": {txs, sidecar, func(*types.PartSet) sm.BlockWitnesses { return sm.BlockWitnesses{} }, false},
		"supplied and omitted": {txs, sidecar,
			func(p *types.PartSet) sm.BlockWitnesses { return sm.BlockWitnesses{Parts: p, Omitted: true} }, false},
		"parts of another sidecar": {txs, sidecar,
			func(*types.PartSet) sm.BlockWitnesses { return sm.BlockWitnesses{Parts: otherParts} }, false},
		"incomplete parts": {txs, sidecar, func(p *types.PartSet) sm.BlockWitnesses {
			return sm.BlockWitnesses{Parts: types.NewPartSetFromHeader(p.Header())}
		}, false},
		"parts for a block without sidecar": {types.Txs{plain}, nil,
			func(*types.PartSet) sm.BlockWitnesses { return sm.BlockWitnesses{Parts: otherParts} }, false},
		"sidecar that does not match the envelope": {txs, types.WitnessData{nil, []byte("other witness")}.Encode(),
			func(p *types.PartSet) sm.BlockWitnesses { return sm.BlockWitnesses{Parts: p} }, true},
	}
	for name, tc := range refusals {
		t.Run(name, func(t *testing.T) {
			f := newWitnessExecFixture(t, version3, 1000)
			requests := f.expectProcessProposal(len(tc.txs))
			block, parts := f.witnessBlock(t, tc.txs, tc.sidecar)
			_, err := f.blockExec.ProcessProposal(f.ctx, block, tc.witnesses(parts), 0, f.state, false,
				types.VerifiedCommit{})
			require.Error(t, err)
			assert.Equal(t, tc.invalid, errors.As(err, &sm.ErrInvalidBlock{}), err)
			assert.Empty(t, *requests, "the application must not see the block")
		})
	}
}

// Below CONSENSUS_VERSION_3 a block loaded from the store can carry a witness
// part set header, or a seed, that a byzantine proposer added; ProcessProposal
// and FinalizeBlock requests are sent as if they were absent.
func TestWitnessFieldsStrippedBeforeActivation(t *testing.T) {
	f := newWitnessExecFixture(t, 2, 0)
	requests := f.expectProcessProposal(1)
	var finalized []*abci.RequestFinalizeBlock
	f.app.On("FinalizeBlock", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			finalized = append(finalized, args.Get(1).(*abci.RequestFinalizeBlock))
		}).
		Return(&abci.ResponseFinalizeBlock{}, nil)

	legacy, _ := f.witnessBlock(t, types.Txs{types.Tx("plain=1")}, nil)
	withField, _ := f.witnessBlock(t, types.Txs{types.Tx("plain=1")}, nil)
	withField.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: rand.Bytes(crypto.HashSize)}
	withField.LastBlockSeed = &types.BlockSeed{Height: 1, Signature: rand.Bytes(types.SignatureSize)}
	require.Equal(t, legacy.Hash(), withField.Hash())

	commit := types.NewCommit(1, 0, legacy.BlockID(nil), nil, nil)
	for _, block := range []*types.Block{legacy, withField} {
		_, err := f.blockExec.ProcessProposal(f.ctx, block, sm.BlockWitnesses{Omitted: true}, 0, f.state, false,
			types.VerifiedCommit{})
		require.NoError(t, err)
		_, err = sm.ExecReplayedCommitBlock(f.ctx, f.client, block, commit, f.state.ConsensusParams, log.NewNopLogger())
		require.NoError(t, err)
	}
	require.Len(t, *requests, 2)
	require.Len(t, finalized, 2)
	assert.Equal(t, mustMarshal(t, (*requests)[0]), mustMarshal(t, (*requests)[1]))
	assert.Equal(t, mustMarshal(t, finalized[0]), mustMarshal(t, finalized[1]))

	_, err := f.blockExec.ProcessProposal(f.ctx, withField, sm.BlockWitnesses{Parts: &types.PartSet{}}, 0, f.state,
		false, types.VerifiedCommit{})
	assert.Error(t, err, "no witness is sent before activation")
}

func TestFinalizeBlockCarriesWitnessHeader(t *testing.T) {
	f := newWitnessExecFixture(t, version3, 1000)
	var finalized *abci.RequestFinalizeBlock
	f.app.On("FinalizeBlock", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { finalized = args.Get(1).(*abci.RequestFinalizeBlock) }).
		Return(&abci.ResponseFinalizeBlock{}, nil)
	w1 := []byte("witness one")
	block, parts := f.witnessBlock(t, types.Txs{witnessEnvelope(w1, "k=v")}, types.WitnessData{w1}.Encode())
	commit := types.NewCommit(1, 0, block.BlockID(nil), nil, nil)
	_, err := sm.ExecReplayedCommitBlock(f.ctx, f.client, block, commit, f.state.ConsensusParams, log.NewNopLogger())
	require.NoError(t, err)
	header := parts.Header()
	want := header.ToProto()
	assert.Equal(t, &want, finalized.Block.WitnessPartSetHeader)
}

type marshaler interface{ Marshal() ([]byte, error) }

func mustMarshal(t *testing.T, m marshaler) []byte {
	t.Helper()
	bz, err := m.Marshal()
	require.NoError(t, err)
	return bz
}

// A block with the same header as a validated one and another witness part set
// header is validated again, not served from the validation cache.
func TestValidateBlockCacheCoversWitnessHeader(t *testing.T) {
	f := newWitnessExecFixture(t, version3, 1000)
	w1 := []byte("witness one")
	block, _ := f.witnessBlock(t, types.Txs{witnessEnvelope(w1, "k=v")}, types.WitnessData{w1}.Encode())
	require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, block, types.VerifiedCommit{}))

	sameHeader := func(witnessHeader *types.PartSetHeader) *types.Block {
		pb, err := block.ToProto()
		require.NoError(t, err)
		other, err := types.BlockFromProto(pb)
		require.NoError(t, err)
		other.WitnessPartSetHeader = witnessHeader
		require.Equal(t, block.Hash(), other.Hash())
		return other
	}
	tooLarge := sameHeader(&types.PartSetHeader{Total: 1 << 20, Hash: block.WitnessPartSetHeader.Hash})
	assert.ErrorIs(t, f.blockExec.ValidateBlock(f.ctx, f.state, tooLarge, types.VerifiedCommit{}),
		types.ErrInvalidWitnessCommitment)
	assert.ErrorIs(t, f.blockExec.ValidateBlock(f.ctx, f.state, sameHeader(nil), types.VerifiedCommit{}),
		types.ErrInvalidWitnessCommitment)
}

// Before activation the witness part set header of a block stays unchecked, as
// in earlier releases.
func TestValidateBlockIgnoresWitnessHeaderBeforeActivation(t *testing.T) {
	f := newWitnessExecFixture(t, 2, 0)
	block, _ := f.witnessBlock(t, types.Txs{types.Tx("plain=1")}, nil)
	block.WitnessPartSetHeader = &types.PartSetHeader{Total: 1 << 20, Hash: rand.Bytes(crypto.HashSize)}
	require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, block, types.VerifiedCommit{}))
}

// BlockExecutor.FinalizeBlock strips the witness part set header of a block
// processed under the parameters of version 2, also at the height whose update
// activates version 3: the parameters in force at the block's height decide.
func TestFinalizeBlockStripsWitnessHeaderBeforeActivation(t *testing.T) {
	f := newWitnessExecFixture(t, 2, 0)
	zero := uint64(0)
	activation := *types.DefaultConsensusParams()
	activation.Version.ConsensusVersion = version3
	activation.Validator.VotingPowerThreshold = &zero
	activation.Timeout.ProposerHeartbeat, activation.Timeout.ProposerSilence = time.Second, 5*time.Second
	activation.Block.MaxWitnessBytes, activation.Block.WitnessRetention = 1<<20, 100
	update := activation.ToProto()

	f.pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).
		Return(types.Txs{}, types.WitnessData(nil)).Once()
	f.pool.On("Lock").Return()
	f.pool.On("Unlock").Return()
	f.pool.On("FlushAppConn", mock.Anything).Return(nil)
	f.pool.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything).Return(nil)
	f.app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		AppHash:               make([]byte, crypto.DefaultAppHashSize),
		AppVersion:            1,
		ConsensusParamUpdates: &update,
	}, nil).Once()
	var finalized *abci.RequestFinalizeBlock
	f.app.On("FinalizeBlock", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { finalized = args.Get(1).(*abci.RequestFinalizeBlock) }).
		Return(&abci.ResponseFinalizeBlock{}, nil).Once()

	proposer := f.state.GetProposerFromState(1, 0)
	ctx := dash.ContextWithProTxHash(f.ctx, proposer.ProTxHash)
	block, _, uncommitted, err := f.blockExec.CreateProposalBlock(ctx, 1, 0, f.state,
		types.NewCommit(0, 0, types.BlockID{}, nil, nil), nil, proposer.ProTxHash, 1)
	require.NoError(t, err)
	require.EqualValues(t, version3, uncommitted.NextConsensusParams.Version.ConsensusVersion)
	// as a block loaded from the store can carry it
	block.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: rand.Bytes(crypto.HashSize)}

	_, _, err = f.blockExec.FinalizeBlock(ctx, f.state, uncommitted, block.BlockID(nil), block, new(types.Commit),
		types.VerifiedCommit{})
	require.NoError(t, err)
	require.NotNil(t, finalized)
	assert.Nil(t, finalized.Block.WitnessPartSetHeader)
}
