package main

import (
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"

	e2e "github.com/dashpay/tenderdash/test/e2e/pkg"
)

// The application decodes finalize_hold into a time.Duration; the runner must
// emit a form that round-trips, and nothing at all when the hold is disabled.
func TestMakeAppConfigFinalizeHold(t *testing.T) {
	testnet := &e2e.Testnet{Name: "test", ABCIProtocol: e2e.ProtocolBuiltin}
	for _, hold := range []time.Duration{0, 65 * time.Second} {
		node := &e2e.Node{Testnet: testnet, Mode: e2e.ModeFull, FinalizeHold: hold}
		data, err := MakeAppConfig(node)
		require.NoError(t, err)
		var cfg struct {
			FinalizeHold *time.Duration `toml:"finalize_hold"`
		}
		_, err = toml.Decode(string(data), &cfg)
		require.NoError(t, err)
		if hold == 0 {
			require.Nil(t, cfg.FinalizeHold)
			continue
		}
		require.NotNil(t, cfg.FinalizeHold)
		require.Equal(t, hold, *cfg.FinalizeHold)
	}
}

func TestSetupConsensusV3Manifests(t *testing.T) {
	for _, manifest := range []string{
		"../networks/consensus-v3-start.toml",
		"../networks/consensus-v3-upgrade.toml",
		"../networks/consensus-v3-reject-witnesses.toml",
	} {
		t.Run(manifest, func(t *testing.T) {
			tn, err := e2e.LoadTestnet(manifest)
			require.NoError(t, err)

			genDoc, err := MakeGenesis(tn, time.Unix(1700000000, 0).UTC())
			require.NoError(t, err)
			require.Equal(t, tn.InitialConsensusVersion, genDoc.ConsensusParams.Version.ConsensusVersion)
			if tn.InitialConsensusVersion >= 3 {
				require.Positive(t, genDoc.ConsensusParams.Timeout.ProposerHeartbeat)
				require.Positive(t, genDoc.ConsensusParams.Timeout.ProposerSilence)
				require.Equal(t, tn.MaxWitnessBytes, genDoc.ConsensusParams.Block.MaxWitnessBytes)
				require.Equal(t, tn.WitnessRetention, genDoc.ConsensusParams.Block.WitnessRetention)
			} else {
				require.Zero(t, genDoc.ConsensusParams.Block.MaxWitnessBytes)
				require.Zero(t, genDoc.ConsensusParams.Block.WitnessRetention)
			}

			for _, node := range tn.Nodes {
				cfg, err := MakeConfig(node)
				require.NoError(t, err)
				require.Equal(t, node.SidecarPruning, cfg.SidecarPruning)
				require.Equal(t, node.SidecarRetention, cfg.SidecarRetention)

				appData, err := MakeAppConfig(node)
				require.NoError(t, err)
				var appCfg struct {
					MaxWitnessBytes  int64  `toml:"max_witness_bytes"`
					WitnessRetention int64  `toml:"witness_retention"`
					WitnessMode      string `toml:"witness_mode"`
				}
				_, err = toml.Decode(string(appData), &appCfg)
				require.NoError(t, err)
				require.Equal(t, tn.MaxWitnessBytes, appCfg.MaxWitnessBytes)
				require.Equal(t, tn.WitnessRetention, appCfg.WitnessRetention)
				require.Equal(t, tn.WitnessMode, appCfg.WitnessMode)
			}
		})
	}
}
