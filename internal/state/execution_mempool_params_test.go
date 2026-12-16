package state_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/internal/eventbus"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	sf "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// The mempool update after a commit carries the consensus parameters in force
// for the next height, from which the mempool takes its witness rules.
func TestApplyBlockPassesNextParamsToMempool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := &testApp{}
	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, _ := makeState(t, 1, 1)
	ctx = dash.ContextWithProTxHash(ctx, state.Validators.Validators[0].ProTxHash)
	app.ValidatorSetUpdate = state.Validators.ABCIEquivalentValidatorUpdates()

	var got *types.ConsensusParams
	mp := mpmocks.NewMempool(t)
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { got = args.Get(6).(*types.ConsensusParams) }).
		Return(nil).Once()

	blockExec := sm.NewBlockExecutor(sm.NewStore(stateDB), proxyApp, mp, sm.EmptyEvidencePool{},
		store.NewBlockStore(dbm.NewMemDB()), eventBus)

	block, err := sf.MakeBlock(state, 1, new(types.Commit), 1)
	require.NoError(t, err)
	bps, err := block.MakePartSet(testPartSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: bps.Header()}

	next, err := blockExec.ApplyBlockWithWitnesses(
		ctx, state, blockID, block, sm.BlockWitnesses{}, new(types.Commit), types.VerifiedCommit{},
	)
	require.NoError(t, err)

	require.NotNil(t, got, "the mempool update carries no consensus parameters")
	require.Equal(t, next.ConsensusParams, *got)
}
