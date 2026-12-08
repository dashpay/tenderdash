package consensus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/privval"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// echoInitChainApp returns the request's consensus params in ResponseInitChain.
type echoInitChainApp struct {
	initChainApp
}

func (a *echoInitChainApp) InitChain(ctx context.Context, req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	resp, err := a.initChainApp.InitChain(ctx, req)
	if err != nil {
		return nil, err
	}
	resp.ConsensusParams = req.ConsensusParams
	return resp, nil
}

// handshakeStoredParams runs the genesis handshake against app and returns the
// consensus params Tenderdash stores afterwards.
func handshakeStoredParams(t *testing.T, name string, timeout types.TimeoutParams, version int32, app abci.Application) types.ConsensusParams {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	conf, err := ResetConfig(t, name)
	require.NoError(t, err)
	privVal, err := privval.LoadFilePV(conf.PrivValidator.KeyFile(), conf.PrivValidator.StateFile())
	require.NoError(t, err)
	proTxHash, err := privVal.GetProTxHash(ctx)
	require.NoError(t, err)

	genDoc, err := sm.MakeGenesisDocFromFile(conf.GenesisFile())
	require.NoError(t, err)
	genDoc.ConsensusParams.Timeout.ProposerHeartbeat = timeout.ProposerHeartbeat
	genDoc.ConsensusParams.Timeout.ProposerSilence = timeout.ProposerSilence
	genDoc.ConsensusParams.Version.ConsensusVersion = version
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)

	stateDB := dbm.NewMemDB()
	stateStore := sm.NewStore(stateDB)
	require.NoError(t, stateStore.Save(state))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	replayer := newBlockReplayer(stateStore, newMockBlockStore(t), genDoc, eventBus, proxyApp, proTxHash)
	_, err = NewHandshaker(replayer, logger, state).Handshake(ctx, proxyApp)
	require.NoError(t, err)

	stored, err := stateStore.Load()
	require.NoError(t, err)
	return stored.ConsensusParams
}

// An application that echoes the completed InitChain params must not change the
// consensus hash, the effective durations, or the hash after later updates.
func TestHandshakeInitChainEchoKeepsHashes(t *testing.T) {
	hb := 2 * time.Second
	sil := 3 * time.Second
	heartbeat := func(d time.Duration) *time.Duration { return &d }
	updates := map[string]*tmproto.ConsensusParams{
		"none":           nil,
		"heartbeat-only": {Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: heartbeat(4 * time.Second)}},
		"activate-v2":    {Version: &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_2}},
	}
	for _, version := range []int32{0, 1, 2} {
		for tname, tp := range map[string]types.TimeoutParams{
			"unset":          {},
			"heartbeat-only": {ProposerHeartbeat: hb},
			"silence-only":   {ProposerSilence: sil},
			"both":           {ProposerHeartbeat: hb, ProposerSilence: 4 * hb},
		} {
			t.Run(fmt.Sprintf("v%d-%s", version, tname), func(t *testing.T) {
				plain := handshakeStoredParams(t, "echo_plain", tp, version, &initChainApp{})
				echo := handshakeStoredParams(t, "echo_echo", tp, version, &echoInitChainApp{})

				assert.Equal(t, tp.ProposerHeartbeat, plain.Timeout.ProposerHeartbeat, "plain stores genesis heartbeat")
				assert.Equal(t, tp.ProposerSilence, plain.Timeout.ProposerSilence, "plain stores genesis silence")
				// Echoing stores the completed pair explicitly; only the hash must match.
				assert.NotZero(t, echo.Timeout.ProposerHeartbeat, "echo stores heartbeat")
				assert.NotZero(t, echo.Timeout.ProposerSilence, "echo stores silence")
				assert.Equal(t, plain.HashConsensusParams(), echo.HashConsensusParams(), "hash at genesis")
				assert.Equal(t, plain.Timeout.TimeoutParamsOrDefaults(), echo.Timeout.TimeoutParamsOrDefaults())
				assert.Equal(t, plain.Synchrony.SynchronyParamsOrDefaults(), echo.Synchrony.SynchronyParamsOrDefaults())
				for uname, u := range updates {
					p := plain.UpdateConsensusParams(u)
					e := echo.UpdateConsensusParams(u)
					assert.Equal(t, p.HashConsensusParams(), e.HashConsensusParams(), "hash after update %s", uname)
					assert.Equal(t, p.Timeout.TimeoutParamsOrDefaults(), e.Timeout.TimeoutParamsOrDefaults(), "timeouts after update %s", uname)
				}
			})
		}
	}
}
