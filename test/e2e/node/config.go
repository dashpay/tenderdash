package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
)

// Config is the application configuration.
type Config struct {
	ChainID          string `toml:"chain_id"`
	Listen           string
	Protocol         string
	Dir              string
	Mode             string                       `toml:"mode"`
	PersistInterval  uint64                       `toml:"persist_interval"`
	SnapshotInterval uint64                       `toml:"snapshot_interval"`
	RetainBlocks     int64                        `toml:"retain_blocks"`
	ValidatorUpdates map[string]map[string]string `toml:"validator_update"`
	PrivValServer    string                       `toml:"privval_server"`
	KeyType          string                       `toml:"key_type"`
	// ProposeNextBlockImmediately makes every FinalizeBlock response ask Tenderdash
	// to propose the next height without waiting for transactions.
	ProposeNextBlockImmediately bool `toml:"propose_next_block_immediately"`
	// BlockSeedInterval makes the application ask for the seed of every block
	// whose height is a multiple of it.
	BlockSeedInterval int64 `toml:"block_seed_interval"`
	// FinalizeHold holds the first FinalizeBlock call for this long while the
	// node keeps networking; zero disables it. Requires the builtin protocol.
	FinalizeHold time.Duration `toml:"finalize_hold"`

	// dash parameters
	ThesholdPublicKeyUpdate map[string]string `toml:"threshold_public_key_update"`
	QuorumHashUpdate        map[string]string `toml:"quorum_hash_update"`
	ChainLockUpdates        map[string]string `toml:"chainlock_updates"`
	PrivValServerType       string            `toml:"privval_server_type"`
	ConsensusVersionUpdates map[string]int32  `toml:"consensus_version_updates"`
	GenesisConsensusParams  string            `toml:"genesis_consensus_params"`
	MaxWitnessBytes         int64             `toml:"max_witness_bytes"`
	WitnessRetention        int64             `toml:"witness_retention"`
	WitnessMode             string            `toml:"witness_mode"`
}

// App extracts out the application specific configuration parameters
func (cfg *Config) App() *kvstore.Config {
	return &kvstore.Config{
		Dir:              cfg.Dir,
		SnapshotInterval: cfg.SnapshotInterval,
		RetainBlocks:     cfg.RetainBlocks,
		KeyType:          cfg.KeyType,
		ValidatorUpdates: cfg.ValidatorUpdates,
		PersistInterval:  cfg.PersistInterval,

		ProposeNextBlockImmediately: cfg.ProposeNextBlockImmediately,
		BlockSeedInterval:           cfg.BlockSeedInterval,
		// dash params
		ThesholdPublicKeyUpdate: cfg.ThesholdPublicKeyUpdate,
		QuorumHashUpdate:        cfg.QuorumHashUpdate,
		ChainLockUpdates:        cfg.ChainLockUpdates,
		PrivValServerType:       cfg.PrivValServerType,
		ConsensusVersionUpdates: cfg.ConsensusVersionUpdates,
		GenesisConsensusParams:  cfg.GenesisConsensusParams,
		MaxWitnessBytes:         cfg.MaxWitnessBytes,
		WitnessRetention:        cfg.WitnessRetention,
		WitnessMode:             cfg.WitnessMode,
	}
}

// LoadConfig loads the configuration from disk.
func LoadConfig(file string) (*Config, error) {
	cfg := &Config{
		Listen:          "unix:///var/run/app.sock",
		Protocol:        "socket",
		PersistInterval: 1,
	}
	_, err := toml.DecodeFile(file, &cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from %q: %w", file, err)
	}
	return cfg, cfg.Validate()
}

// Validate validates the configuration. We don't do exhaustive config
// validation here, instead relying on Testnet.Validate() to handle it.
func (cfg Config) Validate() error {
	switch {
	case cfg.PrivValServer != "" && cfg.PrivValServerType != "dashcore":
		return errors.New("privval_server_type must be dashcore")
	case cfg.ChainID == "":
		return errors.New("chain_id parameter is required")
	case cfg.Listen == "" && cfg.Protocol != "builtin":
		return errors.New("listen parameter is required")
	default:
		return nil
	}
}
