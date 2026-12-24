package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	cryptoenc "github.com/dashpay/tenderdash/crypto/encoding"
	"github.com/dashpay/tenderdash/dash"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

func TestReplayUsesHistoricalQuorumAfterRotation(t *testing.T) {
	for _, scenario := range []string{"same quorum", "rotated quorum", "missing historical validators"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newCommitFixture(ctx, t, configSetup(t), types.BlockPartSizeBytes, 0)
			ctx = dash.ContextWithProTxHash(ctx, f.node.privValidator.ProTxHash)
			latest := f.node.GetStateData().state.Copy()
			latest.LastBlockHeight = f.block.Height + 2
			if scenario != "same quorum" {
				latest.Validators.QuorumHash = crypto.Checksum([]byte("new quorum"))
				require.NotEqual(t, f.commit.QuorumHash, latest.Validators.QuorumHash)
			}
			latestQuorum := latest.Validators.QuorumHash.Copy()

			app := &replayQuorumApp{t: t, block: f.block, quorumHash: f.commit.QuorumHash}
			client := abciclient.NewLocalClient(log.NewNopLogger(), app)
			exec := sm.NewBlockExecutor(nil, client, nil, nil, nil, nil)
			f.node.blockStore.SaveBlock(f.block, f.parts, f.commit)
			history := f.node.stateStore
			if scenario == "missing historical validators" {
				history = sm.NewStore(dbm.NewMemDB())
			}
			replayer := NewBlockReplayer(client, history, f.node.blockStore, nil, nil, exec)

			_, err := replayer.replayBlock(ctx, f.block, f.commit, latest, f.block.Height)
			if scenario == "missing historical validators" {
				var missing sm.ErrNoValSetForHeight
				require.ErrorAs(t, err, &missing)
				require.False(t, app.processed)
				require.False(t, app.finalized)
			} else {
				require.NoError(t, err)
				require.True(t, app.finalized)
			}
			require.EqualValues(t, latestQuorum, latest.Validators.QuorumHash, "replay must preserve the latest state")
		})
	}
}

// Replay fails closed when the state store holds no params for a replayed
// height, rather than processing the block against the latest params.
func TestReplayBlockRequiresParamsAtHeight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newCommitFixture(ctx, t, configSetup(t), types.BlockPartSizeBytes, 0)
	ctx = dash.ContextWithProTxHash(ctx, f.node.privValidator.ProTxHash)
	latest := f.node.GetStateData().state.Copy()
	require.EqualValues(t, f.commit.QuorumHash, latest.Validators.QuorumHash)

	app := &replayQuorumApp{t: t, block: f.block, quorumHash: f.commit.QuorumHash}
	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	exec := sm.NewBlockExecutor(nil, client, nil, nil, nil, nil)
	f.node.blockStore.SaveBlock(f.block, f.parts, f.commit)
	// The validators of the height are there; its params are not.
	replayer := NewBlockReplayer(client, noParamsStore{f.node.stateStore}, f.node.blockStore, nil, nil, exec)

	_, err := replayer.replayBlock(ctx, f.block, f.commit, latest, f.block.Height)
	require.ErrorContains(t, err, fmt.Sprintf("blockReplayer load consensus params at height %d", f.block.Height))
	require.False(t, app.processed)
	require.False(t, app.finalized)
	require.Zero(t, replayer.nBlocks)
}

// noParamsStore is a state store that holds no consensus params.
type noParamsStore struct{ sm.Store }

func (noParamsStore) LoadConsensusParams(int64) (types.ConsensusParams, error) {
	return types.ConsensusParams{}, errors.New("no consensus params")
}

type replayQuorumApp struct {
	abci.BaseApplication
	t          *testing.T
	block      *types.Block
	quorumHash crypto.QuorumHash
	processed  bool
	finalized  bool
}

func (a *replayQuorumApp) ProcessProposal(_ context.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	a.processed = true
	require.EqualValues(a.t, a.quorumHash, req.QuorumHash,
		"withdrawal transactions must be rebuilt with the quorum that signed this block")
	return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT, AppHash: a.block.AppHash,
		TxResults: factory.ExecTxResults(types.NewTxs(req.Txs))}, nil
}

func (a *replayQuorumApp) FinalizeBlock(_ context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	require.EqualValues(a.t, a.quorumHash, req.Commit.QuorumHash)
	a.finalized = true
	return &abci.ResponseFinalizeBlock{}, nil
}

func TestReplayAfterQuorumMetadataChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f := newCommitFixture(ctx, t, configSetup(t), types.BlockPartSizeBytes, 0)
	ctx = dash.ContextWithProTxHash(ctx, f.node.privValidator.ProTxHash)

	stateStore, blockStore := f.node.stateStore, f.node.blockStore
	curState := f.node.GetStateData().state.Copy()
	oldQuorumHash := curState.Validators.QuorumHash.Copy()
	height2QuorumHash := crypto.QuorumHash(crypto.Checksum([]byte("rotated-quorum-hash")))
	height3QuorumHash := crypto.QuorumHash(crypto.Checksum([]byte("rotated-quorum-hash-3")))
	require.NotEqual(t, oldQuorumHash, height2QuorumHash)
	require.NotEqual(t, oldQuorumHash, height3QuorumHash)
	require.NotEqual(t, height2QuorumHash, height3QuorumHash)

	appHashes := map[int64][]byte{1: crypto.Checksum([]byte("app-hash-1")), 2: crypto.Checksum([]byte("app-hash-2"))}
	thresholdPubKey := cryptoenc.MustPubKeyToProto(curState.Validators.ThresholdPublicKey)
	updates := map[int64]*abci.ValidatorSetUpdate{
		1: {QuorumHash: height2QuorumHash, ThresholdPublicKey: thresholdPubKey},
		2: {QuorumHash: height3QuorumHash, ThresholdPublicKey: thresholdPubKey},
	}
	app := &quorumMetadataApp{appHashes: appHashes, updates: updates}
	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	replayer := newBlockReplayer(stateStore, blockStore, nil, f.node.eventBus, client, f.node.privValidator.ProTxHash)

	commitBlock := func(height int64, lastCommit *types.Commit) (*types.Block, *types.Commit) {
		t.Helper()
		block, _, roundState, err := replayer.blockExec.CreateProposalBlock(
			ctx, height, 0, curState, lastCommit, nil, curState.Validators.Proposer().ProTxHash, 1)
		require.NoError(t, err)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		blockID := block.BlockID(parts)
		voteSet := types.NewVoteSet(curState.ChainID, height, 0, tmproto.PrecommitType, curState.Validators)
		commit, err := factory.MakeCommit(ctx, blockID, height, 0, voteSet, curState.Validators, f.privVals)
		require.NoError(t, err)
		curState, _, err = replayer.blockExec.FinalizeBlock(ctx, curState, roundState, blockID, block, commit, types.VerifiedCommit{})
		require.NoError(t, err)
		blockStore.SaveBlock(block, parts, commit)
		return block, commit
	}

	_, commit1 := commitBlock(1, &types.Commit{})
	for _, pv := range f.privVals {
		mpv := pv.(*types.MockPV)
		pk, err := mpv.GetPrivateKey(ctx, oldQuorumHash)
		require.NoError(t, err)
		mpv.UpdatePrivateKey(ctx, pk, height2QuorumHash, curState.Validators.ThresholdPublicKey, 2)
	}
	block2, _ := commitBlock(2, commit1)

	reloaded, err := stateStore.Load()
	require.NoError(t, err)
	require.Equal(t, int64(3), reloaded.LastHeightValidatorsChanged)
	require.Equal(t, height3QuorumHash, reloaded.Validators.QuorumHash)
	storedAtHeight2, err := stateStore.LoadValidators(2, blockStore)
	require.NoError(t, err)
	require.Equal(t, height2QuorumHash, storedAtHeight2.QuorumHash)
	require.True(t, curState.Validators.ThresholdPublicKey.Equals(storedAtHeight2.ThresholdPublicKey))
	require.Equal(t, block2.ValidatorsHash, storedAtHeight2.Hash())

	app.processQuorum, app.finalizeQuorum = nil, nil
	appHash, err := replayer.Replay(ctx, reloaded, appHashes[1], 1)
	require.NoError(t, err)
	require.Equal(t, appHashes[2], appHash)
	require.Equal(t, 1, replayer.nBlocks)
	require.EqualValues(t, height2QuorumHash, app.processQuorum)
	require.EqualValues(t, height2QuorumHash, app.finalizeQuorum)
}

type quorumMetadataApp struct {
	abci.BaseApplication
	appHashes                     map[int64][]byte
	updates                       map[int64]*abci.ValidatorSetUpdate
	processQuorum, finalizeQuorum []byte
}

func (a *quorumMetadataApp) PrepareProposal(_ context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	return &abci.ResponsePrepareProposal{
		AppHash:            a.appHashes[req.Height],
		AppVersion:         req.ProposedAppVersion,
		ValidatorSetUpdate: a.updates[req.Height],
	}, nil
}

func (a *quorumMetadataApp) ProcessProposal(_ context.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	a.processQuorum = bytes.Clone(req.QuorumHash)
	return &abci.ResponseProcessProposal{
		Status:             abci.ResponseProcessProposal_ACCEPT,
		AppHash:            a.appHashes[req.Height],
		ValidatorSetUpdate: a.updates[req.Height],
	}, nil
}

func (a *quorumMetadataApp) FinalizeBlock(_ context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	a.finalizeQuorum = bytes.Clone(req.Commit.QuorumHash)
	return &abci.ResponseFinalizeBlock{}, nil
}
