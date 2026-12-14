package consensus

import (
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	dbm "github.com/dashpay/tenderdash/libs/db"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// Replay across a CONSENSUS_VERSION_3 activation whose first heights carry
// sidecars: heights below the activation replay without witness fields, heights
// from it with the stored sidecar (or omitted when pruned), on every replay path.
// The parameter guard still refuses MaxWitnessBytes > 0 in an update, so the
// witness parameters are set on both nodes' state after the activating block.
func TestReplayAcrossVersion3ActivationWithSidecars(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	ctx := t.Context()
	const (
		chainSize   = 6
		raiseHeight = 2 // returns version 2, used from height 3
		activation  = 5 // the update returned at activation-1 raises the version to 3
	)
	zeroThreshold := uint64(0)
	params := factory.ConsensusParams()
	full := *params
	full.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	full.Validator.VotingPowerThreshold = &zeroThreshold
	full.Timeout.ProposerHeartbeat, full.Timeout.ProposerSilence = 2e9, 9e9
	updates := map[int64]tmproto.ConsensusParams{
		raiseHeight:    {Version: &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_2}},
		activation - 1: full.ToProto(),
	}
	withUpdates := func(app *kvstore.Application) error {
		for height, update := range updates {
			app.AddConsensusParamsUpdate(update, height)
		}
		return nil
	}
	envelopeFrom := prepareWithEnvelope(testWitnessSize)
	prepare := func(req abci.RequestPrepareProposal) ([]*abci.TxRecord, error) {
		if req.Height >= activation {
			return envelopeFrom(req)
		}
		records := make([]*abci.TxRecord, 0, len(req.Txs))
		for _, tx := range req.Txs {
			records = append(records, &abci.TxRecord{Action: abci.TxRecord_UNMODIFIED, Tx: tx})
		}
		return records, nil
	}

	genDoc, privVals := factory.RandGenesisDoc(1, params)
	genesis, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	proposer := newChainNode(t, genesis, withUpdates, kvstore.WithPrepareTxsFunc(prepare))
	validator := newChainNode(t, genesis, withUpdates)

	var (
		states    []sm.State
		blocks    []*types.Block
		parts     []*types.PartSet
		witnesses []*types.PartSet
		commits   []*types.Commit
	)
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for height := int64(1); height <= chainSize; height++ {
		proTxHash := proposer.state.GetProposerFromState(height, 0).ProTxHash
		block, witnessParts, proposed, err := proposer.exec.CreateProposalBlock(ctx, height, 0, proposer.state,
			lastCommit, proTxHash, kvstore.ProtocolVersion)
		require.NoError(t, err, "height %d", height)
		require.Equal(t, height >= activation, witnessParts != nil, "height %d", height)
		blockParts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		blockID := block.BlockID(blockParts)
		processed, err := validator.exec.ProcessProposal(ctx, block, sm.BlockWitnesses{Parts: witnessParts}, 0,
			validator.state, true, types.VerifiedCommit{})
		require.NoError(t, err, "height %d", height)

		vals := proposer.state.Validators
		commit, err := factory.MakeCommit(ctx, blockID, height, 0,
			types.NewVoteSet(genDoc.ChainID, height, 0, tmproto.PrecommitType, vals), vals, privVals)
		require.NoError(t, err)
		for _, step := range []struct {
			node    *chainNode
			changes sm.CurrentRoundState
		}{{proposer, proposed}, {validator, processed}} {
			if witnessParts != nil {
				require.NoError(t, step.node.blockStore.SaveBlockWithWitness(block, blockParts, commit, witnessParts,
					types.WitnessStatusValidated))
			} else {
				step.node.blockStore.SaveBlock(block, blockParts, commit)
			}
			step.node.state, _, err = step.node.exec.FinalizeBlock(ctx, step.node.state, step.changes, blockID, block,
				commit, types.VerifiedCommit{})
			require.NoError(t, err, "height %d", height)
			if height == activation-1 {
				step.node.state.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
				step.node.state.ConsensusParams.Block.WitnessRetention = 10
				require.NoError(t, step.node.stateStore.Save(step.node.state))
			}
		}
		states = append(states, validator.state)
		blocks = append(blocks, block)
		parts = append(parts, blockParts)
		witnesses = append(witnesses, witnessParts)
		commits = append(commits, commit)
		lastCommit = commit
	}
	atActivation, err := validator.stateStore.LoadConsensusParams(activation)
	require.NoError(t, err)
	require.True(t, atActivation.Version.SegregatedWitnessEnabled())
	require.Positive(t, atActivation.Block.MaxWitnessBytes)
	beforeActivation, err := validator.stateStore.LoadConsensusParams(activation - 1)
	require.NoError(t, err)
	require.False(t, beforeActivation.Version.SegregatedWitnessEnabled())

	// storeUpTo holds the chain's first n blocks; hidden heights lose their sidecar.
	storeUpTo := func(t *testing.T, n int64, hidden map[int64]bool) sm.BlockStore {
		t.Helper()
		bs := store.NewBlockStore(dbm.NewMemDB())
		for h := int64(1); h <= n; h++ {
			i := h - 1
			if witnesses[i] == nil {
				bs.SaveBlock(blocks[i], parts[i], commits[i])
				continue
			}
			require.NoError(t, bs.SaveBlockWithWitness(blocks[i], parts[i], commits[i], witnesses[i],
				types.WitnessStatusValidated))
		}
		return sidecarStore{BlockStore: bs, hidden: hidden}
	}
	node := replayNode{genDoc: genDoc, genesis: genesis, stateStore: validator.stateStore}
	zero := make([]byte, crypto.DefaultAppHashSize)

	for _, tc := range []struct {
		name      string
		storeTop  int64
		state     sm.State
		appHeight int64
		hidden    map[int64]bool
	}{
		{"state at the store height", chainSize, states[chainSize-1], 0, nil},
		{"state at the store height, first sidecar pruned", chainSize, states[chainSize-1], 0,
			map[int64]bool{activation: true}},
		{"store one block ahead of the state", chainSize, states[chainSize-2], 0, nil},
		{"first activated block saved and not applied", activation, states[activation-2], 0, nil},
		{"first activated block saved and not applied, application at the state height", activation,
			states[activation-2], activation - 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updateStateStoreWithState(tc.state, validator.stateStore)
			opts := []kvstore.OptFunc{withUpdates}
			appHash := zero
			if tc.appHeight > 0 {
				appHash = states[tc.appHeight-1].LastAppHash
				opts = append(opts, kvstore.WithState(tc.appHeight, appHash),
					kvstore.WithValidatorSetUpdates(map[int64]abci.ValidatorSetUpdate{
						0: types.TM2PB.ValidatorUpdates(genesis.Validators),
					}))
			}
			app := newReplayApp(t, opts...)
			n := node
			n.blockStore = storeUpTo(t, tc.storeTop, tc.hidden)
			_, got, err := n.replay(t, app, tc.state, tc.appHeight, appHash)
			require.NoError(t, err)
			assert.Equal(t, states[tc.storeTop-1].LastAppHash, tmbytes.HexBytes(got))

			app.mtx.Lock()
			defer app.mtx.Unlock()
			heights := make([]int64, 0, len(app.processed))
			for _, req := range app.processed {
				heights = append(heights, req.Height)
				msg := fmt.Sprintf("height %d", req.Height)
				if req.Height < activation {
					assert.Nil(t, req.WitnessPartSetHeader, msg)
					assert.Empty(t, req.Witnesses, msg)
					assert.False(t, req.WitnessesOmitted, msg)
					continue
				}
				want := blocks[req.Height-1].WitnessPartSetHeader.ToProto()
				require.NotNil(t, req.WitnessPartSetHeader, msg)
				assert.Equal(t, want, *req.WitnessPartSetHeader, msg)
				if tc.hidden[req.Height] {
					assert.True(t, req.WitnessesOmitted, msg)
					assert.Empty(t, req.Witnesses, msg)
					continue
				}
				assert.False(t, req.WitnessesOmitted, msg)
				sidecar, err := io.ReadAll(witnesses[req.Height-1].GetReader())
				require.NoError(t, err)
				assert.Equal(t, sidecar, types.WitnessData(req.Witnesses).Encode(), msg)
			}
			wantHeights := make([]int64, 0, tc.storeTop-tc.appHeight)
			for h := tc.appHeight + 1; h <= tc.storeTop; h++ {
				wantHeights = append(wantHeights, h)
			}
			assert.Equal(t, wantHeights, heights)
		})
	}
}
