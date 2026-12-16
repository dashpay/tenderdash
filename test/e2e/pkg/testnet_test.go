package e2e

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/types"
)

func TestValidateFinalizeHold(t *testing.T) {
	held := func(edit func(*Testnet, *Node)) error {
		testnet := Testnet{ABCIProtocol: ProtocolBuiltin}
		node := Node{
			Mode:         ModeFull,
			StartAt:      1010,
			StateSync:    StateSyncDisabled,
			QueueType:    "priority",
			FinalizeHold: 65 * time.Second,
		}
		edit(&testnet, &node)
		return node.validateFinalizeHold(testnet)
	}
	require.NoError(t, held(func(*Testnet, *Node) {}))
	require.NoError(t, held(func(_ *Testnet, n *Node) { n.FinalizeHold, n.Mode = 0, ModeSeed }))
	for name, edit := range map[string]func(*Testnet, *Node){
		"negative":     func(_ *Testnet, n *Node) { n.FinalizeHold = -time.Second },
		"socket app":   func(tn *Testnet, _ *Node) { tn.ABCIProtocol = ProtocolUNIX },
		"validator":    func(_ *Testnet, n *Node) { n.Mode = ModeValidator },
		"initial node": func(_ *Testnet, n *Node) { n.StartAt = 0 },
		"state sync":   func(_ *Testnet, n *Node) { n.StateSync = StateSyncP2P },
		"fifo queue":   func(_ *Testnet, n *Node) { n.QueueType = "fifo" },
		"perturbed":    func(_ *Testnet, n *Node) { n.Perturbations = []Perturbation{PerturbationRestart} },
	} {
		require.Error(t, held(edit), name)
	}
}

func TestValidatePrivvalProtocol(t *testing.T) {
	ip, network, err := net.ParseCIDR("10.0.0.1/24")
	require.NoError(t, err)
	testnet := Testnet{IP: network}
	for _, protocol := range []Protocol{ProtocolFile, ProtocolDashCore, ProtocolTCP, ProtocolUNIX, ProtocolGRPC} {
		t.Run(string(protocol), func(t *testing.T) {
			node := Node{Name: "node", IP: ip, Mode: ModeFull, Database: "goleveldb", PrivvalProtocol: protocol}
			node.Testnet = &testnet
			err := node.Validate(testnet)
			if protocol == ProtocolFile || protocol == ProtocolDashCore {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "invalid privval protocol")
			}
		})
	}
}

func TestLoadConsensusV3Manifests(t *testing.T) {
	t.Run("start at version 3", func(t *testing.T) {
		tn, err := LoadTestnet("../networks/consensus-v3-start.toml")
		require.NoError(t, err)
		require.EqualValues(t, 3, tn.InitialConsensusVersion)
		require.EqualValues(t, 1048576, tn.MaxWitnessBytes)
		require.EqualValues(t, 5, tn.WitnessRetention)
		require.Equal(t, "allow", tn.WitnessMode)

		byName := map[string]*Node{}
		for _, n := range tn.Nodes {
			byName[n.Name] = n
		}
		require.False(t, byName["validator01"].SidecarPruning)
		require.True(t, byName["validator03"].SidecarPruning)
		require.EqualValues(t, 2, byName["validator03"].SidecarRetention)
		require.Equal(t, ModeFull, byName["full01"].Mode)
		require.EqualValues(t, 10, byName["full01"].StartAt)
		require.False(t, byName["full01"].SidecarPruning)
	})

	t.Run("upgrade 2 to 3", func(t *testing.T) {
		tn, err := LoadTestnet("../networks/consensus-v3-upgrade.toml")
		require.NoError(t, err)
		require.EqualValues(t, 2, tn.InitialConsensusVersion)
		require.EqualValues(t, 3, tn.ConsensusVersionUpdates[12])
		require.EqualValues(t, 1048576, tn.MaxWitnessBytes)
		require.EqualValues(t, 5, tn.WitnessRetention)
		require.Equal(t, "allow", tn.WitnessMode)

		byName := map[string]*Node{}
		for _, n := range tn.Nodes {
			byName[n.Name] = n
		}
		require.Contains(t, byName["validator03"].Perturbations, PerturbationRestart)
		// A late joiner would delay the restart until after activation.
		for _, n := range tn.Nodes {
			require.Zero(t, n.StartAt, "node %s", n.Name)
		}
		require.EqualValues(t, 1000, tn.FinalizeBlockDelayMS)
	})

	t.Run("reject witnesses mode", func(t *testing.T) {
		tn, err := LoadTestnet("../networks/consensus-v3-reject-witnesses.toml")
		require.NoError(t, err)
		require.EqualValues(t, 3, tn.InitialConsensusVersion)
		// Consensus allows witnesses, so the application's refusal is reachable.
		require.Positive(t, tn.MaxWitnessBytes)
		require.Positive(t, tn.WitnessRetention)
		require.Equal(t, "reject", tn.WitnessMode)
		require.False(t, tn.LoadsWitnesses())
	})
}

func TestWitnessEnvelope(t *testing.T) {
	witness := []byte("witness")
	tx := types.NewWitnessEnvelope(witness, []byte("k=v"))
	require.NoError(t, types.ValidateWitnessPair(tx, witness))
	require.Error(t, types.ValidateWitnessPair(tx, []byte("other")))

	require.True(t, Testnet{MaxWitnessBytes: 1, WitnessMode: "allow"}.LoadsWitnesses())
	require.False(t, Testnet{MaxWitnessBytes: 1, WitnessMode: "reject"}.LoadsWitnesses())
	require.False(t, Testnet{WitnessMode: "allow"}.LoadsWitnesses())
}

// A testnet that starts at or activates consensus version 3 states both witness
// limits above 0.
func TestValidateWitnessLimitsForVersion3(t *testing.T) {
	for _, manifest := range []string{
		"../networks/consensus-v3-start.toml",
		"../networks/consensus-v3-upgrade.toml",
		"../networks/consensus-v3-reject-witnesses.toml",
	} {
		tn, err := LoadTestnet(manifest)
		require.NoError(t, err)
		require.NoError(t, tn.Validate())
		for name, edit := range map[string]func(*Testnet){
			"no max_witness_bytes": func(tn *Testnet) { tn.MaxWitnessBytes = 0 },
			"no witness_retention": func(tn *Testnet) { tn.WitnessRetention = 0 },
		} {
			bad := *tn
			edit(&bad)
			require.ErrorContains(t, bad.Validate(), "consensus version 3 needs max_witness_bytes and witness_retention",
				"%s: %s", manifest, name)
		}
	}
	tn, err := LoadTestnet("../networks/dashcore.toml")
	require.NoError(t, err)
	require.NoError(t, tn.Validate(), "a testnet below version 3 needs no witness limits")
}
