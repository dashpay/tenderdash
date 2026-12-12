package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/hashicorp/go-multierror"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmos "github.com/dashpay/tenderdash/libs/os"
	"github.com/dashpay/tenderdash/types"
)

const (
	// FuzzModeDrop is a mode in which we randomly drop reads/writes, connections or sleep
	FuzzModeDrop = iota
	// FuzzModeDelay is a mode in which we randomly sleep
	FuzzModeDelay

	// DefaultLogLevel defines a default log level as INFO.
	DefaultLogLevel = "info"

	ModeFull      = "full"
	ModeValidator = "validator"
	ModeSeed      = "seed"
)

// NOTE: Most of the structs & relevant comments + the
// default configuration options were used to manually
// generate the config.toml. Please reflect any changes
// made here in the defaultConfigTemplate constant in
// config/toml.go
// NOTE: libs/cli must know to look in the config dir!
var (
	DefaultTendermintDir = ".tenderdash"
	defaultConfigDir     = "config"
	defaultDataDir       = "data"

	defaultConfigFileName  = "config.toml"
	defaultGenesisJSONName = "genesis.json"

	defaultMode             = ModeFull
	defaultPrivValKeyName   = "priv_validator_key.json"
	defaultPrivValStateName = "priv_validator_state.json"

	defaultNodeKeyName = "node_key.json"

	defaultConfigFilePath   = filepath.Join(defaultConfigDir, defaultConfigFileName)
	defaultGenesisJSONPath  = filepath.Join(defaultConfigDir, defaultGenesisJSONName)
	defaultPrivValKeyPath   = filepath.Join(defaultConfigDir, defaultPrivValKeyName)
	defaultPrivValStatePath = filepath.Join(defaultDataDir, defaultPrivValStateName)

	defaultNodeKeyPath = filepath.Join(defaultConfigDir, defaultNodeKeyName)
)

// Config defines the top level configuration for a Tendermint node
type Config struct {
	// Top level options use an anonymous struct
	BaseConfig `mapstructure:",squash"`

	// Options for ABCI application connectivity
	Abci *AbciConfig `mapstructure:"abci"`

	// Options for services
	RPC                *RPCConfig                `mapstructure:"rpc"`
	P2P                *P2PConfig                `mapstructure:"p2p"`
	Mempool            *MempoolConfig            `mapstructure:"mempool"`
	StateSync          *StateSyncConfig          `mapstructure:"statesync"`
	Consensus          *ConsensusConfig          `mapstructure:"consensus"`
	TxIndex            *TxIndexConfig            `mapstructure:"tx-index"`
	Instrumentation    *InstrumentationConfig    `mapstructure:"instrumentation"`
	PrivValidator      *PrivValidatorConfig      `mapstructure:"priv-validator"`
	WitnessTrustAnchor *WitnessTrustAnchorConfig `mapstructure:"witness-trust-anchor"`
}

// DefaultConfig returns a default configuration for a Tendermint node
func DefaultConfig() *Config {
	return &Config{
		Abci:               DefaultAbciConfig(),
		BaseConfig:         DefaultBaseConfig(),
		RPC:                DefaultRPCConfig(),
		P2P:                DefaultP2PConfig(),
		Mempool:            DefaultMempoolConfig(),
		StateSync:          DefaultStateSyncConfig(),
		Consensus:          DefaultConsensusConfig(),
		TxIndex:            DefaultTxIndexConfig(),
		Instrumentation:    DefaultInstrumentationConfig(),
		PrivValidator:      DefaultPrivValidatorConfig(),
		WitnessTrustAnchor: DefaultWitnessTrustAnchorConfig(),
	}
}

// DefaultValidatorConfig returns default config with mode as validator
func DefaultValidatorConfig() *Config {
	cfg := DefaultConfig()
	cfg.Mode = ModeValidator
	return cfg
}

// TestConfig returns a configuration that can be used for testing
func TestConfig() *Config {
	return &Config{
		Abci:               TestAbciConfig(),
		BaseConfig:         TestBaseConfig(),
		RPC:                TestRPCConfig(),
		P2P:                TestP2PConfig(),
		Mempool:            TestMempoolConfig(),
		StateSync:          TestStateSyncConfig(),
		Consensus:          TestConsensusConfig(),
		TxIndex:            TestTxIndexConfig(),
		Instrumentation:    TestInstrumentationConfig(),
		PrivValidator:      DefaultPrivValidatorConfig(),
		WitnessTrustAnchor: DefaultWitnessTrustAnchorConfig(),
	}
}

// SetRoot sets the RootDir for all Config structs
func (cfg *Config) SetRoot(root string) *Config {
	cfg.BaseConfig.RootDir = root
	cfg.RPC.RootDir = root
	cfg.P2P.RootDir = root
	cfg.Mempool.RootDir = root
	cfg.Consensus.RootDir = root
	cfg.PrivValidator.RootDir = root
	return cfg
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *Config) ValidateBasic() error {
	var errs error

	if err := cfg.BaseConfig.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, err)
	}

	// ignore [abci] section on seed nodes
	if cfg.Mode != ModeSeed {
		if err := cfg.Abci.ValidateBasic(); err != nil {
			errs = multierror.Append(errs, fmt.Errorf("error in [abci] section: %w", err))
		}
	}

	if err := cfg.PrivValidator.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [priv-validator] section: %w", err))
	}
	if err := cfg.RPC.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [rpc] section: %w", err))
	}
	if err := cfg.P2P.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [p2p] section: %w", err))
	}
	if err := cfg.Mempool.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [mempool] section: %w", err))
	}
	if err := cfg.StateSync.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [statesync] section: %w", err))
	}
	if err := cfg.Consensus.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [consensus] section: %w", err))
	}
	if err := cfg.TxIndex.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [tx-index] section: %w", err))
	}
	if err := cfg.Instrumentation.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [instrumentation] section: %w", err))
	}
	if err := cfg.WitnessTrustAnchor.ValidateBasic(); err != nil {
		errs = multierror.Append(errs, fmt.Errorf("error in [witness-trust-anchor] section: %w", err))
	}

	return errs
}

func (cfg *Config) DeprecatedFieldWarning() error {
	return cfg.Consensus.DeprecatedFieldWarning()
}

//-----------------------------------------------------------------------------
// BaseConfig

// BaseConfig defines the base configuration for a Tendermint node
type BaseConfig struct { //nolint: maligned
	// chainID is unexposed and immutable but here for convenience
	chainID string

	// The root directory for all data.
	// This should be set in viper so it can unmarshal into this struct
	RootDir string `mapstructure:"home"`

	// A custom human readable name for this node
	Moniker string `mapstructure:"moniker"`

	// Mode of Node: full | validator | seed
	// * validator
	//   - all reactors
	//   - with priv_validator_key.json, priv_validator_state.json
	// * full
	//   - all reactors
	//   - No priv_validator_key.json, priv_validator_state.json
	// * seed
	//   - only P2P, PEX Reactor
	//   - No priv_validator_key.json, priv_validator_state.json
	Mode string `mapstructure:"mode"`

	// Database backend: only goleveldb is supported
	// * goleveldb (github.com/syndtr/goleveldb - most popular implementation)
	//   - pure go
	//   - stable
	//
	// Note: we don't remove it from config as we also use `memdb` in some tests.
	DBBackend string `mapstructure:"db-backend"`

	// Database directory
	DBPath string `mapstructure:"db-dir"`

	// Output level for logging
	LogLevel string `mapstructure:"log-level"`

	// Output format: 'plain' (colored text) or 'json'
	LogFormat string `mapstructure:"log-format"`

	// Path to the log file. This parameter is an additional option to the existing stderr output
	LogFilePath string `mapstructure:"log-file-path"`

	// Path to the JSON file containing the initial validator set and other meta data
	Genesis string `mapstructure:"genesis-file"`

	// A JSON file containing the private key to use for p2p authenticated encryption
	NodeKey string `mapstructure:"node-key-file"`

	// If true, query the ABCI app on connecting to a new peer
	// so the app can decide if we should keep the connection or not
	FilterPeers bool `mapstructure:"filter-peers"` // false

	// If set to positive duration, deadlock detection is enabled and set to the given time.
	// Use 0 to disable.
	//
	// Default: 0
	DeadlockDetection time.Duration `mapstructure:"deadlock-detection"`

	// UnsafeNoFsync makes block store and state store writes return before
	// they have reached the disk. It exists to take the cost of fsync out of a
	// block sync benchmark. Never enable it on a node whose data matters: a
	// power loss can leave the stores behind the application, and the node
	// will refuse to start. See store.WithUnsafeNoFsync.
	//
	// Default: false
	UnsafeNoFsync bool `mapstructure:"unsafe-no-fsync"`

	// SidecarPruning lets the node delete the witness sidecars of blocks below
	// its effective window: the retention window that Block.WitnessRetention
	// sets, widened by SidecarRetention. When false, the node keeps every
	// sidecar it holds.
	//
	// Default: false
	SidecarPruning bool `mapstructure:"sidecar-pruning"`

	// SidecarRetention is the number of the latest blocks whose sidecars a node
	// with SidecarPruning keeps, beyond the consensus minimum. It does not change
	// block pruning.
	//
	// Default: 0
	SidecarRetention int64 `mapstructure:"sidecar-retention"`

	Other map[string]interface{} `mapstructure:",remain"`
}

// DefaultBaseConfig returns a default base configuration for a Tendermint node
func DefaultBaseConfig() BaseConfig {
	return BaseConfig{
		Genesis:           defaultGenesisJSONPath,
		NodeKey:           defaultNodeKeyPath,
		Mode:              defaultMode,
		Moniker:           defaultMoniker,
		LogLevel:          DefaultLogLevel,
		LogFormat:         log.LogFormatPlain,
		FilterPeers:       false,
		DBBackend:         "goleveldb",
		DBPath:            "data",
		DeadlockDetection: 0,
	}
}

// TestBaseConfig returns a base configuration for testing a Tendermint node
func TestBaseConfig() BaseConfig {
	cfg := DefaultBaseConfig()
	cfg.chainID = factory.DefaultTestChainID
	cfg.Mode = ModeValidator
	cfg.DBBackend = "memdb"
	cfg.DeadlockDetection = 10 * time.Second
	return cfg
}

func (cfg BaseConfig) ChainID() string {
	return cfg.chainID
}

// GenesisFile returns the full path to the genesis.json file
func (cfg BaseConfig) GenesisFile() string {
	return rootify(cfg.Genesis, cfg.RootDir)
}

// NodeKeyFile returns the full path to the node_key.json file
func (cfg BaseConfig) NodeKeyFile() string {
	return rootify(cfg.NodeKey, cfg.RootDir)
}

// LoadNodeKey loads NodeKey located in filePath.
func (cfg BaseConfig) LoadNodeKeyID() (types.NodeID, error) {
	jsonBytes, err := os.ReadFile(cfg.NodeKeyFile())
	if err != nil {
		return "", err
	}
	nodeKey := types.NodeKey{}
	err = json.Unmarshal(jsonBytes, &nodeKey)
	if err != nil {
		return "", err
	}

	if err = nodeKey.Validate(); err != nil {
		return "", fmt.Errorf("invalid node key file %s: %w", cfg.NodeKeyFile(), err)
	}

	nodeKey.ID = types.NodeIDFromPubKey(nodeKey.PubKey())
	return nodeKey.ID, nil
}

// LoadOrGenNodeKey attempts to load the NodeKey from the given filePath. If
// the file does not exist, it generates and saves a new NodeKey.
func (cfg BaseConfig) LoadOrGenNodeKeyID() (types.NodeID, error) {
	if tmos.FileExists(cfg.NodeKeyFile()) {
		nodeKey, err := cfg.LoadNodeKeyID()
		if err != nil {
			return "", err
		}
		return nodeKey, nil
	}

	nodeKey := types.GenNodeKey()

	if err := nodeKey.SaveAs(cfg.NodeKeyFile()); err != nil {
		return "", err
	}

	return nodeKey.ID, nil
}

// DBDir returns the full path to the database directory
func (cfg BaseConfig) DBDir() string {
	return rootify(cfg.DBPath, cfg.RootDir)
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg BaseConfig) ValidateBasic() error {
	switch cfg.LogFormat {
	case log.LogFormatJSON, log.LogFormatText, log.LogFormatPlain:
	default:
		return errors.New("unknown log format (must be 'plain', 'text' or 'json')")
	}

	switch cfg.Mode {
	case ModeFull, ModeValidator, ModeSeed:
	case "":
		return errors.New("no mode has been set")

	default:
		return fmt.Errorf("unknown mode: %v", cfg.Mode)
	}

	if cfg.DeadlockDetection < 0 {
		return errors.New("deadlock-detection can't be negative")
	}

	if cfg.SidecarRetention < 0 {
		return errors.New("sidecar-retention can't be negative")
	}

	backends := map[string]bool{"goleveldb": true}
	if testing.Testing() {
		backends["memdb"] = true
	}
	// check if db_backends contains the db backend
	if !backends[cfg.DBBackend] {
		return fmt.Errorf("unsupported db backend: %s, only goleveldb is supported", cfg.DBBackend)
	}

	return nil
}

//-----------------------------------------------------------------------------
// PrivValidatorConfig

// PrivValidatorConfig defines the configuration parameters for running a validator
type PrivValidatorConfig struct {
	RootDir string `mapstructure:"home"`

	// Path to the JSON file containing the private key to use as a validator in the consensus protocol
	Key string `mapstructure:"key-file"`

	// Path to the JSON file containing the last sign state of a validator
	State string `mapstructure:"state-file"`

	// DeprecatedListenAddr is decoded only to reject configs selecting the removed signer.
	DeprecatedListenAddr string `mapstructure:"laddr"`

	// RPC port for Tendermint to query for
	// an external PrivValidator process
	CoreRPCHost string `mapstructure:"core-rpc-host"`

	// RPC username for Dash Core
	CoreRPCUsername string `mapstructure:"core-rpc-username"`

	// RPC password for Dash Core
	CoreRPCPassword string `mapstructure:"core-rpc-password"`
}

// DefaultBaseConfig returns a default private validator configuration
// for a Tendermint node.
func DefaultPrivValidatorConfig() *PrivValidatorConfig {
	return &PrivValidatorConfig{
		Key:   defaultPrivValKeyPath,
		State: defaultPrivValStatePath,

		CoreRPCHost:     "",
		CoreRPCUsername: "rpcuser",
		CoreRPCPassword: "rpcpassword",
	}
}

// KeyFile returns the full path to the priv_validator_key.json file
func (cfg *PrivValidatorConfig) KeyFile() string {
	return rootify(cfg.Key, cfg.RootDir)
}

// StateFile returns the full path to the priv_validator_state.json file
func (cfg *PrivValidatorConfig) StateFile() string {
	return rootify(cfg.State, cfg.RootDir)
}

// ValidateBasic rejects configuration selecting an unsupported signer.
func (cfg *PrivValidatorConfig) ValidateBasic() error {
	if cfg != nil && cfg.DeprecatedListenAddr != "" {
		return errors.New("priv-validator.laddr: the socket and gRPC remote signer has been removed; use core-rpc-host or the file PV")
	}
	return nil
}

//-----------------------------------------------------------------------------
// AbciConfig

// AbciConfig defines the configuration options for the ABCI client connection
type AbciConfig struct {
	// TCP or UNIX socket address of the ABCI application,or routing rules for routed ABCI client,
	// or the name of an ABCI application compiled in with the Tendermint binary
	Address string `mapstructure:"address"`

	// Transport protocol used to connect to the ABCI application: socket | grpc | routed
	Transport string `mapstructure:"transport"`

	// Maximum number of simultaneous connections to the ABCI application
	// per each method. Mapped method names, like "echo", to the number of concurrent requests.
	// Special method name "*" can be used to set the default limit for methods not explicitly listed.
	GrpcConcurrency map[string]uint16 `mapstructure:"grpc-concurrency"`

	// Other options should be empty
	Other map[string]interface{} `mapstructure:",remain"`
}

// DefaultAbciConfig returns a default ABCI configuration for a Tendermint node
func DefaultAbciConfig() *AbciConfig {
	return &AbciConfig{
		Address:         "tcp://127.0.0.1:26658",
		Transport:       "socket",
		GrpcConcurrency: map[string]uint16{"*": 0},
	}
}

// TestAbciConfig returns a configuration for testing the ABCI client
func TestAbciConfig() *AbciConfig {
	cfg := DefaultAbciConfig()
	cfg.Address = "kvstore"
	return cfg
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *AbciConfig) ValidateBasic() error {
	var err error

	if cfg == nil {
		err = multierror.Append(err, errors.New("[abci] config section is nil"))
		return err
	}

	for key := range cfg.Other {
		err = multierror.Append(err, fmt.Errorf("unknown field: %s", key))
	}

	// empty transport and address is allowed, as it means we use built in app
	if !(cfg.Transport == "" && cfg.Address == "") {
		switch cfg.Transport {
		case "socket", "grpc", "routed":
		default:
			err = multierror.Append(err, fmt.Errorf("unknown ABCI connection method: %v", cfg.Transport))
		}

		if len(cfg.Address) == 0 {
			err = multierror.Append(err, errors.New("address cannot be empty"))
		}
	}

	return err
}

//-----------------------------------------------------------------------------
// RPCConfig

// RPCConfig defines the configuration options for the Tendermint RPC server
type RPCConfig struct {
	RootDir string `mapstructure:"home"`

	// TCP or UNIX socket address for the RPC server to listen on
	ListenAddress string `mapstructure:"laddr"`

	// A list of origins a cross-domain request can be executed from.
	// If the special '*' value is present in the list, all origins will be allowed.
	// An origin may contain a wildcard (*) to replace 0 or more characters (i.e.: http://*.domain.com).
	// Only one wildcard can be used per origin.
	CORSAllowedOrigins []string `mapstructure:"cors-allowed-origins"`

	// A list of methods the client is allowed to use with cross-domain requests.
	CORSAllowedMethods []string `mapstructure:"cors-allowed-methods"`

	// A list of non simple headers the client is allowed to use with cross-domain requests.
	CORSAllowedHeaders []string `mapstructure:"cors-allowed-headers"`

	// Activate unsafe RPC commands like /dial-persistent-peers and /unsafe-flush-mempool
	Unsafe bool `mapstructure:"unsafe"`

	// Maximum number of simultaneous connections (including WebSocket).
	// If you want to accept a larger number than the default, make sure
	// you increase your OS limits.
	// 0 - unlimited.
	// Should be < {ulimit -Sn} - {MaxNumInboundPeers} - {MaxNumOutboundPeers} - {N of wal, db and other open files}
	// 1024 - 40 - 10 - 50 = 924 = ~900
	MaxOpenConnections int `mapstructure:"max-open-connections"`

	// Maximum number of unique clientIDs that can /subscribe
	// If you're using /broadcast_tx_commit, set to the estimated maximum number
	// of broadcast_tx_commit calls per block.
	MaxSubscriptionClients int `mapstructure:"max-subscription-clients"`

	// Maximum number of unique queries a given client can /subscribe to
	// If you're using a Local RPC client and /broadcast_tx_commit, set this
	// to the estimated maximum number of broadcast_tx_commit calls per block.
	MaxSubscriptionsPerClient int `mapstructure:"max-subscriptions-per-client"`

	// If true, disable the websocket interface to the RPC service.  This has
	// the effect of disabling the /subscribe, /unsubscribe, and /unsubscribe_all
	// methods for event subscription.
	//
	// EXPERIMENTAL: This setting will be removed in Tendermint v0.37.
	ExperimentalDisableWebsocket bool `mapstructure:"experimental-disable-websocket"`

	// The time window size for the event log. All events up to this long before
	// the latest (up to EventLogMaxItems) will be available for subscribers to
	// fetch via the /events method.  If 0 (the default) the event log and the
	// /events RPC method are disabled.
	EventLogWindowSize time.Duration `mapstructure:"event-log-window-size"`

	// The maxiumum number of events that may be retained by the event log.  If
	// this value is 0, no upper limit is set. Otherwise, items in excess of
	// this number will be discarded from the event log.
	//
	// Warning: This setting is a safety valve. Setting it too low may cause
	// subscribers to miss events.  Try to choose a value higher than the
	// maximum worst-case expected event load within the chosen window size in
	// ordinary operation.
	//
	// For example, if the window size is 10 minutes and the node typically
	// averages 1000 events per ten minutes, but with occasional known spikes of
	// up to 2000, choose a value > 2000.
	EventLogMaxItems int `mapstructure:"event-log-max-items"`

	// How long to wait for a tx to be committed during /broadcast_tx_commit
	// WARNING: Using a value larger than 10s will result in increasing the
	// global HTTP write timeout, which applies to all connections and endpoints.
	// See https://github.com/tendermint/tendermint/issues/3435
	TimeoutBroadcastTxCommit time.Duration `mapstructure:"timeout-broadcast-tx-commit"`

	// Timeout of transaction broadcast to mempool; 0 to disable.
	//
	// This setting affects timeout of CheckTX operations used before
	// adding transaction to the mempool. If the operation takes longer,
	// the transaction is rejected with an error.
	TimeoutBroadcastTx time.Duration `mapstructure:"timeout-broadcast-tx"`

	// Maximum unfinished async broadcasts per node; 0 uses the default of 100.
	// Saturated nodes reject new async broadcasts without queuing them.
	MaxConcurrentBroadcastTxAsync int `mapstructure:"max-concurrent-broadcast-tx-async"`

	// Maximum size of request body, in bytes
	MaxBodyBytes int64 `mapstructure:"max-body-bytes"`

	// Maximum size of request header, in bytes
	MaxHeaderBytes int `mapstructure:"max-header-bytes"`

	// The path to a file containing certificate that is used to create the HTTPS server.
	// Might be either absolute path or path related to Tendermint's config directory.
	//
	// If the certificate is signed by a certificate authority,
	// the certFile should be the concatenation of the server's certificate, any intermediates,
	// and the CA's certificate.
	//
	// NOTE: both tls-cert-file and tls-key-file must be present for Tendermint to create HTTPS server.
	// Otherwise, HTTP server is run.
	TLSCertFile string `mapstructure:"tls-cert-file"`

	// The path to a file containing matching private key that is used to create the HTTPS server.
	// Might be either absolute path or path related to tendermint's config directory.
	//
	// NOTE: both tls-cert-file and tls-key-file must be present for Tendermint to create HTTPS server.
	// Otherwise, HTTP server is run.
	TLSKeyFile string `mapstructure:"tls-key-file"`

	// pprof listen address (https://golang.org/pkg/net/http/pprof)
	PprofListenAddress string `mapstructure:"pprof-laddr"`
}

// DefaultRPCConfig returns a default configuration for the RPC server
func DefaultRPCConfig() *RPCConfig {
	return &RPCConfig{
		ListenAddress:      "tcp://127.0.0.1:26657",
		CORSAllowedOrigins: []string{},
		CORSAllowedMethods: []string{http.MethodHead, http.MethodGet, http.MethodPost},
		CORSAllowedHeaders: []string{"Origin", "Accept", "Content-Type", "X-Requested-With", "X-Server-Time"},

		Unsafe:             false,
		MaxOpenConnections: 900,

		// Settings for event subscription.
		MaxSubscriptionClients:       100,
		MaxSubscriptionsPerClient:    5,
		ExperimentalDisableWebsocket: false, // compatible with TM v0.35 and earlier
		EventLogWindowSize:           30 * time.Second,
		EventLogMaxItems:             0,

		TimeoutBroadcastTxCommit:      10 * time.Second,
		TimeoutBroadcastTx:            0,
		MaxConcurrentBroadcastTxAsync: 100,

		MaxBodyBytes:   int64(1000000), // 1MB
		MaxHeaderBytes: 1 << 20,        // same as the net/http default

		TLSCertFile: "",
		TLSKeyFile:  "",
	}
}

// TestRPCConfig returns a configuration for testing the RPC server
func TestRPCConfig() *RPCConfig {
	cfg := DefaultRPCConfig()
	cfg.ListenAddress = "tcp://127.0.0.1:36657"
	cfg.Unsafe = true
	return cfg
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *RPCConfig) ValidateBasic() error {
	if cfg.MaxOpenConnections < 0 {
		return errors.New("max-open-connections can't be negative")
	}
	if cfg.MaxSubscriptionClients < 0 {
		return errors.New("max-subscription-clients can't be negative")
	}
	if cfg.MaxSubscriptionsPerClient < 0 {
		return errors.New("max-subscriptions-per-client can't be negative")
	}
	if cfg.EventLogWindowSize < 0 {
		return errors.New("event-log-window-size must not be negative")
	}
	if cfg.EventLogMaxItems < 0 {
		return errors.New("event-log-max-items must not be negative")
	}
	if cfg.TimeoutBroadcastTxCommit < 0 {
		return errors.New("timeout-broadcast-tx-commit can't be negative")
	}
	if cfg.TimeoutBroadcastTx < 0 {
		return errors.New("timeout-broadcast-tx can't be negative")
	}
	if cfg.MaxConcurrentBroadcastTxAsync < 0 {
		return errors.New("max-concurrent-broadcast-tx-async can't be negative")
	}
	if cfg.MaxBodyBytes < 0 {
		return errors.New("max-body-bytes can't be negative")
	}
	if cfg.MaxHeaderBytes < 0 {
		return errors.New("max-header-bytes can't be negative")
	}
	return nil
}

// IsCorsEnabled returns true if cross-origin resource sharing is enabled.
func (cfg *RPCConfig) IsCorsEnabled() bool {
	return len(cfg.CORSAllowedOrigins) != 0
}

func (cfg RPCConfig) KeyFile() string {
	path := cfg.TLSKeyFile
	if filepath.IsAbs(path) {
		return path
	}
	return rootify(filepath.Join(defaultConfigDir, path), cfg.RootDir)
}

func (cfg RPCConfig) CertFile() string {
	path := cfg.TLSCertFile
	if filepath.IsAbs(path) {
		return path
	}
	return rootify(filepath.Join(defaultConfigDir, path), cfg.RootDir)
}

func (cfg RPCConfig) IsTLSEnabled() bool {
	return cfg.TLSCertFile != "" && cfg.TLSKeyFile != ""
}

//-----------------------------------------------------------------------------
// P2PConfig

// P2PConfig defines the configuration options for the Tendermint peer-to-peer networking layer
type P2PConfig struct { //nolint: maligned
	RootDir string `mapstructure:"home"`

	// Address to listen for incoming connections
	ListenAddress string `mapstructure:"laddr"`

	// Address to advertise to peers for them to dial
	ExternalAddress string `mapstructure:"external-address"`

	// Comma separated list of peers to be added to the peer store
	// on startup. Either BootstrapPeers or PersistentPeers are
	// needed for peer discovery
	BootstrapPeers string `mapstructure:"bootstrap-peers"`

	// Comma separated list of nodes to keep persistent connections to
	PersistentPeers string `mapstructure:"persistent-peers"`

	// Comma separated list of archive nodes, in the format of PersistentPeers,
	// that block sync asks for witness sidecars older than its other peers keep.
	// They are persistent peers.
	WitnessArchivePeers string `mapstructure:"witness-archive-peers"`

	// If true, only peers from persistent-peers and bootstrap-peers are allowed
	// to connect (inbound and outbound).
	AllowlistOnly bool `mapstructure:"allowlist-only"`

	// UPNP port forwarding
	UPNP bool `mapstructure:"upnp"`

	// MaxConnections defines the maximum number of connected peers (inbound and
	// outbound); 0 uses the default. Read it through EffectiveMaxConnections.
	MaxConnections uint16 `mapstructure:"max-connections"`

	// MaxOutgoingConnections defines the maximum number of outgoing connections. It must
	// not exceed MaxConnections; 0 uses half of MaxConnections, rounded down. At
	// MaxConnections = 1 that is 0, which leaves outgoing without a separate cap.
	MaxOutgoingConnections uint16 `mapstructure:"max-outgoing-connections"`

	// MaxIncomingConnectionAttempts rate limits the number of incoming connection
	// attempts per IP address.
	MaxIncomingConnectionAttempts uint `mapstructure:"max-incoming-connection-attempts"`

	// MaxIncomingConnectionTime limits maximum duration after which incoming peer will be evicted.
	// Defaults to 0 which disables this mechanism.
	// Used on seed nodes to evict peers and make space for others.
	MaxIncomingConnectionTime time.Duration `mapstructure:"max-incoming-connection-time"`

	// IncomingConnectionWindow describes how often an IP address
	// can attempt to create a new connection. Defaults to 10
	// milliseconds, and cannot be less than 1 millisecond.
	IncomingConnectionWindow time.Duration `mapstructure:"incoming-connection-window"`

	// Comma separated list of peer IDs to keep private (will not be gossiped to
	// other peers)
	PrivatePeerIDs string `mapstructure:"private-peer-ids"`

	// Time to wait before flushing messages out on the connection
	FlushThrottleTimeout time.Duration `mapstructure:"flush-throttle-timeout"`

	// Maximum size of a message packet payload, in bytes
	MaxPacketMsgPayloadSize int `mapstructure:"max-packet-msg-payload-size"`

	// Rate at which packets can be sent, in bytes/second
	SendRate int64 `mapstructure:"send-rate"`

	// Rate at which packets can be received, in bytes/second
	RecvRate int64 `mapstructure:"recv-rate"`

	// RecvBudgetBytes bounds the memory shared by receive-path message assembly
	// buffers across all connections, on top of a 2 MiB allowance per
	// connection for channels whose messages are at most 1 MiB. A failed
	// reservation drops the message. The first shared reservation attempt
	// starts a deadline of one pong timeout plus time to receive the channel
	// maximum at RecvRate (only the timeout if zero).
	// A zero budget disables the shared limit, the deadline and the per-channel
	// inbound queue byte caps.
	RecvBudgetBytes int64 `mapstructure:"recv-budget-bytes"`

	// Peer connection configuration.
	HandshakeTimeout time.Duration `mapstructure:"handshake-timeout"`
	DialTimeout      time.Duration `mapstructure:"dial-timeout"`

	// Makes it possible to configure which queue backend the p2p
	// layer uses. Options are: "fifo" and "priority", with the default
	// being "priority". The deprecated "simple-priority" selects "priority".
	QueueType string `mapstructure:"queue-type"`
}

// DefaultP2PConfig returns a default configuration for the peer-to-peer layer
func DefaultP2PConfig() *P2PConfig {
	return &P2PConfig{
		ListenAddress:                 "tcp://0.0.0.0:26656",
		ExternalAddress:               "",
		UPNP:                          false,
		MaxConnections:                64,
		MaxOutgoingConnections:        12,
		MaxIncomingConnectionAttempts: 100,
		MaxIncomingConnectionTime:     0,
		IncomingConnectionWindow:      10 * time.Millisecond,
		FlushThrottleTimeout:          100 * time.Millisecond,
		// The MTU (Maximum Transmission Unit) for Ethernet is 1500 bytes.
		// The IP header and the TCP header take up 20 bytes each at least (unless
		// optional header fields are used) and thus the max for (non-Jumbo frame)
		// Ethernet is 1500 - 20 -20 = 1460
		// Source: https://stackoverflow.com/a/3074427/820520
		MaxPacketMsgPayloadSize: 1400,
		SendRate:                5120000,   // 5 mB/s
		RecvRate:                5120000,   // 5 mB/s
		RecvBudgetBytes:         536870912, // 512 MiB
		HandshakeTimeout:        20 * time.Second,
		DialTimeout:             3 * time.Second,
		QueueType:               "priority",
		AllowlistOnly:           false,
	}
}

// EffectiveMaxConnections returns the connection limit the node enforces, which is
// the default when max-connections is 0.
func (cfg *P2PConfig) EffectiveMaxConnections() uint16 {
	if cfg.MaxConnections == 0 {
		return DefaultP2PConfig().MaxConnections
	}
	return cfg.MaxConnections
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *P2PConfig) ValidateBasic() error {
	if cfg.FlushThrottleTimeout < 0 {
		return fmt.Errorf("flush-throttle-timeout must be a non-negative duration, got %s",
			cfg.FlushThrottleTimeout)
	}
	if cfg.MaxPacketMsgPayloadSize <= 0 {
		// Zero would make MConnection emit empty, non-final fragments forever.
		return fmt.Errorf("max-packet-msg-payload-size must be > 0, got %d",
			cfg.MaxPacketMsgPayloadSize)
	}
	if cfg.SendRate < 0 {
		return fmt.Errorf("send-rate must be >= 0 bytes/second, got %d", cfg.SendRate)
	}
	if cfg.RecvRate < 0 {
		return fmt.Errorf("recv-rate must be >= 0 bytes/second, got %d", cfg.RecvRate)
	}
	if cfg.RecvBudgetBytes < 0 {
		return fmt.Errorf("recv-budget-bytes must be >= 0 bytes (0 disables it), got %d", cfg.RecvBudgetBytes)
	}
	maxConnections := cfg.EffectiveMaxConnections()
	if cfg.MaxOutgoingConnections > maxConnections {
		return fmt.Errorf("max-outgoing-connections must be <= effective max-connections (%d), got %d",
			maxConnections, cfg.MaxOutgoingConnections)
	}
	if cfg.MaxIncomingConnectionTime < 0 {
		return fmt.Errorf("max-incoming-connection-time must be a non-negative duration (0 disables it), got %s",
			cfg.MaxIncomingConnectionTime)
	}
	if cfg.IncomingConnectionWindow < 1*time.Millisecond {
		return fmt.Errorf("incoming-connection-window must be at least 1ms, got %s;"+
			" omit the key to use the default of %s",
			cfg.IncomingConnectionWindow, DefaultP2PConfig().IncomingConnectionWindow)
	}
	if cfg.AllowlistOnly && strings.TrimSpace(cfg.PersistentPeers) == "" && strings.TrimSpace(cfg.BootstrapPeers) == "" {
		return errors.New("allowlist-only requires at least one of persistent-peers or bootstrap-peers to be set")
	}
	return nil
}

// TestP2PConfig returns a configuration for testing the peer-to-peer layer
func TestP2PConfig() *P2PConfig {
	cfg := DefaultP2PConfig()
	cfg.ListenAddress = "tcp://127.0.0.1:36656"
	cfg.FlushThrottleTimeout = 10 * time.Millisecond
	return cfg
}

//-----------------------------------------------------------------------------
// MempoolConfig

// MempoolConfig defines the configuration options for the Tendermint mempool.
type MempoolConfig struct {
	RootDir string `mapstructure:"home"`

	// Whether to broadcast transactions to other nodes
	Broadcast bool `mapstructure:"broadcast"`

	// Maximum number of transactions in the mempool
	Size int `mapstructure:"size"`

	// Limit the total size of all txs in the mempool.
	// This only accounts for raw transactions (e.g. given 1MB transactions and
	// max-txs-bytes=5MB, mempool will only accept 5 transactions).
	MaxTxsBytes int64 `mapstructure:"max-txs-bytes"`

	// Size of the cache (used to filter transactions we saw earlier) in transactions
	// Should be much bigger than mempool size.
	CacheSize int `mapstructure:"cache-size"`

	// Size of the cache of committed transactions, in transactions.
	// Resubmitting a transaction in this cache over RPC returns the error
	// TxAlreadyCommitted with the commit height; peers' copies are dropped.
	// 0 disables the cache.
	CommittedCacheSize int `mapstructure:"committed-cache-size"`

	// Do not remove invalid transactions from the cache (default: false)
	// Set to true if it's not possible for any invalid transaction to become
	// valid again in the future.
	// When true, resubmitting a rejected transaction over RPC returns the
	// CheckTx result that rejected it, as long as it stays in the cache.
	KeepInvalidTxsInCache bool `mapstructure:"keep-invalid-txs-in-cache"`

	// Maximum size of a single transaction, together with its witness
	// NOTE: the max size of a tx transmitted over the network is {max-tx-bytes}.
	MaxTxBytes int `mapstructure:"max-tx-bytes"`

	// Maximum size of a batch of transactions to send to a peer
	// Including space needed by encoding (one varint per transaction).
	// XXX: Unused due to https://github.com/tendermint/tendermint/issues/5796
	MaxBatchBytes int `mapstructure:"max-batch-bytes"`

	// TTLDuration, if non-zero, defines the maximum amount of time a transaction
	// can exist for in the mempool.
	//
	// Note, if TTLNumBlocks is also defined, a transaction will be removed if it
	// has existed in the mempool at least TTLNumBlocks number of blocks or if it's
	// insertion time into the mempool is beyond TTLDuration.
	TTLDuration time.Duration `mapstructure:"ttl-duration"`

	// TTLNumBlocks, if non-zero, defines the maximum number of blocks a transaction
	// can exist for in the mempool.
	//
	// Note, if TTLDuration is also defined, a transaction will be removed if it
	// has existed in the mempool at least TTLNumBlocks number of blocks or if
	// it's insertion time into the mempool is beyond TTLDuration.
	TTLNumBlocks int64 `mapstructure:"ttl-num-blocks"`

	// TxSendRateLimit is the rate limit for sending transactions to peers, in
	// transactions per second. If zero, the rate limiter is disabled.
	//
	// Default: 0
	TxSendRateLimit float64 `mapstructure:"tx-send-rate-limit"`

	// TxRecvRateLimit is the rate limit for receiving transactions from peers, in
	// transactions per second. If zero, the rate limiter is disabled.
	//
	// Default: 0
	TxRecvRateLimit float64 `mapstructure:"tx-recv-rate-limit"`

	// TxEnqueueTimeout defines how long new mempool transaction will wait when internal
	// processing queue is full (most likely due to busy CheckTx execution).
	// Once the timeout is reached, the transaction will be silently dropped.
	// If set to 0, the timeout is disabled and transactions will wait indefinitely.
	TxEnqueueTimeout time.Duration `mapstructure:"tx-enqueue-timeout"`

	// Timeout of check TX operations received from other nodes.
	// Use 0 to disable.
	TimeoutCheckTx time.Duration `mapstructure:"timeout-check-tx"`
}

// DefaultMempoolConfig returns a default configuration for the Tendermint mempool.
func DefaultMempoolConfig() *MempoolConfig {
	return &MempoolConfig{
		Broadcast: true,
		// Each signature verification takes .5ms, Size reduced until we implement
		// ABCI Recheck
		Size:               5000,
		MaxTxsBytes:        1024 * 1024 * 1024, // 1GB
		CacheSize:          10000,
		CommittedCacheSize: 10000,
		MaxTxBytes:         1024 * 1024, // 1MB
		TTLDuration:        0 * time.Second,
		TTLNumBlocks:       0,
		TimeoutCheckTx:     0,
	}
}

// TestMempoolConfig returns a configuration for testing the Tendermint mempool
func TestMempoolConfig() *MempoolConfig {
	cfg := DefaultMempoolConfig()
	cfg.CacheSize = 1000
	return cfg
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *MempoolConfig) ValidateBasic() error {
	if cfg.Size < 0 {
		return errors.New("size can't be negative")
	}
	if cfg.MaxTxsBytes < 0 {
		return errors.New("max-txs-bytes can't be negative")
	}
	if cfg.CacheSize < 0 {
		return errors.New("cache-size can't be negative")
	}
	if cfg.CommittedCacheSize < 0 {
		return errors.New("committed-cache-size can't be negative")
	}
	if cfg.MaxTxBytes < 0 {
		return errors.New("max-tx-bytes can't be negative")
	}
	if cfg.TTLDuration < 0 {
		return errors.New("ttl-duration can't be negative")
	}
	if cfg.TTLNumBlocks < 0 {
		return errors.New("ttl-num-blocks can't be negative")
	}
	if cfg.TxEnqueueTimeout < 0 {
		return errors.New("tx-enqueue-timeout can't be negative")
	}
	if cfg.TimeoutCheckTx < 0 {
		return errors.New("timeout-check-tx can't be negative")
	}
	return nil
}

//-----------------------------------------------------------------------------
// StateSyncConfig

// StateSyncConfig defines the configuration for the Tendermint state sync service
type StateSyncConfig struct {
	// State sync rapidly bootstraps a new node by discovering, fetching, and restoring a
	// state machine snapshot from peers instead of fetching and replaying historical
	// blocks. Requires some peers in the network to take and serve state machine
	// snapshots. State sync is not attempted if the node has any local state
	// (LastBlockHeight > 0). The node will have a truncated block history, starting from
	// the height of the snapshot.
	Enable bool `mapstructure:"enable"`

	// State sync uses light client verification to verify state. This can be done either
	// through the P2P layer or the RPC layer. Set this to true to use the P2P layer. If
	// false (default), the RPC layer will be used.
	UseP2P bool `mapstructure:"use-p2p"`

	// If using RPC, at least two addresses need to be provided. They should be compatible
	// with net.Dial, for example: "host.example.com:2125".
	RPCServers []string `mapstructure:"rpc-servers"`

	// Time to spend discovering snapshots before initiating a restore.
	DiscoveryTime time.Duration `mapstructure:"discovery-time"`

	// Number of completed snapshot discovery sweeps. When retries are exhausted, the node will
	// fall back to the regular block sync. Set to 0 to retry
	// indefinitely, never falling back to block sync. Default is 3.
	//
	// Note that in pessimistic case, it will take at least `discovery-time * retries` before
	// falling back to block sync. Each sweep visits at most 1,024 peers in batches of 16;
	// each batch takes one discovery interval. New peer arrivals do not extend a sweep.
	Retries int `mapstructure:"retries"`

	// Temporary directory for state sync snapshot chunks, defaults to os.TempDir().
	// The synchronizer will create a new, randomly named directory within this directory
	// and remove it when the sync is complete.
	TempDir string `mapstructure:"temp-dir"`

	// The timeout duration before re-requesting a chunk, possibly from a different
	// peer (default: 15 seconds).
	ChunkRequestTimeout time.Duration `mapstructure:"chunk-request-timeout"`

	// The number of concurrent chunk and block fetchers to run (default: 4).
	Fetchers int `mapstructure:"fetchers"`
}

// DefaultStateSyncConfig returns a default configuration for the state sync service
func DefaultStateSyncConfig() *StateSyncConfig {
	return &StateSyncConfig{
		DiscoveryTime:       15 * time.Second,
		ChunkRequestTimeout: 15 * time.Second,
		Fetchers:            4,
		Retries:             3,
	}
}

// TestStateSyncConfig returns a default configuration for the state sync service
func TestStateSyncConfig() *StateSyncConfig {
	return DefaultStateSyncConfig()
}

// ValidateBasic performs basic validation.
func (cfg *StateSyncConfig) ValidateBasic() error {
	if !cfg.Enable {
		return nil
	}

	// If we're not using the P2P stack then we need to validate the
	// RPCServers
	if !cfg.UseP2P {
		if len(cfg.RPCServers) < 2 {
			return errors.New("at least two rpc-servers must be specified")
		}

		for _, server := range cfg.RPCServers {
			if server == "" {
				return errors.New("found empty rpc-servers entry")
			}
		}
	}

	if cfg.DiscoveryTime != 0 && cfg.DiscoveryTime < 5*time.Second {
		return errors.New("discovery time must be 0s or greater than five seconds")
	}

	if cfg.Retries < 0 {
		return errors.New("retries must be greater than or equal to zero")
	}

	if cfg.ChunkRequestTimeout < 5*time.Second {
		return errors.New("chunk-request-timeout must be at least 5 seconds")
	}

	if cfg.Fetchers <= 0 {
		return errors.New("fetchers is required")
	}
	return nil
}

//-----------------------------------------------------------------------------
// WitnessTrustAnchorConfig

// WitnessTrustAnchorConfig identifies a block whose witnesses, and those of its
// proven ancestors, block sync may omit. All fields are empty/zero by default
// (no anchor). While the anchor height is above the synced height, block sync
// does not hand over to consensus. The section and key names are working names.
type WitnessTrustAnchorConfig struct {
	Height     int64  `mapstructure:"height"`
	Hash       string `mapstructure:"hash"`
	PartsTotal uint32 `mapstructure:"parts-total"`
	PartsHash  string `mapstructure:"parts-hash"`
	StateID    string `mapstructure:"state-id"`
}

// DefaultWitnessTrustAnchorConfig returns an unset witness trust anchor config.
func DefaultWitnessTrustAnchorConfig() *WitnessTrustAnchorConfig {
	return &WitnessTrustAnchorConfig{}
}

// UnmarshalMapstructure decodes the [witness-trust-anchor] table without
// mapstructure's lossy weak conversions (such as narrowing uint32, truncating
// floats, or coercing booleans), while preserving integral string environment
// overrides.
func (cfg *WitnessTrustAnchorConfig) UnmarshalMapstructure(input any) error {
	switch raw := input.(type) {
	case WitnessTrustAnchorConfig:
		*cfg = raw
		return nil
	case *WitnessTrustAnchorConfig:
		if raw != nil {
			*cfg = *raw
		}
		return nil
	case map[string]any:
		norm := make(map[string]any, len(raw))
		for k, v := range raw {
			norm[strings.ToLower(k)] = v
		}
		decoded := *cfg
		if val, ok := norm["height"]; ok {
			v, err := decodeAnchorInt64("height", val)
			if err != nil {
				return err
			}
			decoded.Height = v
		}
		if val, ok := norm["hash"]; ok {
			v, err := decodeAnchorString("hash", val)
			if err != nil {
				return err
			}
			decoded.Hash = v
		}
		if val, ok := norm["parts-total"]; ok {
			v, err := decodeAnchorUint32("parts-total", val)
			if err != nil {
				return err
			}
			decoded.PartsTotal = v
		}
		if val, ok := norm["parts-hash"]; ok {
			v, err := decodeAnchorString("parts-hash", val)
			if err != nil {
				return err
			}
			decoded.PartsHash = v
		}
		if val, ok := norm["state-id"]; ok {
			v, err := decodeAnchorString("state-id", val)
			if err != nil {
				return err
			}
			decoded.StateID = v
		}
		*cfg = decoded
		return nil
	default:
		return fmt.Errorf("witness-trust-anchor must be a table, got %T", input)
	}
}

func decodeAnchorUint32(field string, raw any) (uint32, error) {
	switch v := raw.(type) {
	case int:
		if v < 0 || uint64(v) > math.MaxUint32 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case int8:
		if v < 0 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case int16:
		if v < 0 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case int32:
		if v < 0 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case int64:
		if v < 0 || v > math.MaxUint32 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case uint:
		if uint64(v) > math.MaxUint32 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case uint8:
		return uint32(v), nil
	case uint16:
		return uint32(v), nil
	case uint32:
		return v, nil
	case uint64:
		if v > math.MaxUint32 {
			return 0, fmt.Errorf("%s out of uint32 range: %d", field, v)
		}
		return uint32(v), nil
	case string:
		parsed, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return 0, fmt.Errorf("%s must be a non-negative 32-bit integer, got %q: %w", field, v, err)
		}
		return uint32(parsed), nil
	default:
		return 0, fmt.Errorf("%s must be an integer, got %T", field, raw)
	}
}

func decodeAnchorInt64(field string, raw any) (int64, error) {
	switch v := raw.(type) {
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case int64:
		return v, nil
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, fmt.Errorf("%s out of int64 range: %d", field, v)
		}
		return int64(v), nil
	case uint8:
		return int64(v), nil
	case uint16:
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("%s out of int64 range: %d", field, v)
		}
		return int64(v), nil
	case string:
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s must be a 64-bit integer, got %q: %w", field, v, err)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("%s must be an integer, got %T", field, raw)
	}
}

func decodeAnchorString(field string, raw any) (string, error) {
	v, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string, got %T", field, raw)
	}
	return v, nil
}

// ValidateBasic checks that the anchor is either completely unset or a valid
// height and complete BlockID.
func (cfg *WitnessTrustAnchorConfig) ValidateBasic() error {
	_, _, _, err := cfg.Parse()
	return err
}

// Parse decodes the anchor into a height and complete BlockID. It reports
// ok == false when no anchor is configured.
func (cfg *WitnessTrustAnchorConfig) Parse() (int64, types.BlockID, bool, error) {
	if cfg == nil || (cfg.Height == 0 && cfg.Hash == "" && cfg.PartsTotal == 0 && cfg.PartsHash == "" && cfg.StateID == "") {
		return 0, types.BlockID{}, false, nil
	}
	if cfg.Height <= 0 {
		return 0, types.BlockID{}, false, errors.New("height must be positive")
	}
	hash, err := decodeAnchorHash("hash", cfg.Hash)
	if err != nil {
		return 0, types.BlockID{}, false, err
	}
	if cfg.PartsTotal == 0 {
		return 0, types.BlockID{}, false, errors.New("parts-total must be positive")
	}
	partsHash, err := decodeAnchorHash("parts-hash", cfg.PartsHash)
	if err != nil {
		return 0, types.BlockID{}, false, err
	}
	stateID, err := decodeAnchorHash("state-id", cfg.StateID)
	if err != nil {
		return 0, types.BlockID{}, false, err
	}
	blockID := types.BlockID{
		Hash: hash,
		PartSetHeader: types.PartSetHeader{
			Total: cfg.PartsTotal,
			Hash:  partsHash,
		},
		StateID: stateID,
	}
	if err := blockID.ValidateBasic(); err != nil {
		return 0, types.BlockID{}, false, fmt.Errorf("invalid block ID: %w", err)
	}
	if !blockID.IsComplete() {
		return 0, types.BlockID{}, false, errors.New("block ID must be complete")
	}
	return cfg.Height, blockID, true, nil
}

func decodeAnchorHash(field, raw string) ([]byte, error) {
	if raw == "" {
		return nil, fmt.Errorf("%s is required when witness-trust-anchor is set", field)
	}
	bz, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid hex in %s: %w", field, err)
	}
	if len(bz) != crypto.HashSize {
		return nil, fmt.Errorf("%s must be %d bytes, got %d", field, crypto.HashSize, len(bz))
	}
	return bz, nil
}

//-----------------------------------------------------------------------------
// ConsensusConfig

// MinVerificationRateLimit is the smallest usable non-zero VerificationRateLimit.
// The most expensive message the protocol permits carries the maximum vote
// extensions, costing one verification for its block signature and one for each
// extension; a budget that cannot refill that much work within a second leaves
// such a message waiting seconds to minutes, which stalls the vote path rather
// than shedding load. 0 still disables the limit entirely.
const MinVerificationRateLimit = 1 + types.MaxVoteExtensions

// ConsensusConfig defines the configuration for the Tendermint consensus service,
// including timeouts and details about the WAL and the block structure.
type ConsensusConfig struct {
	RootDir string `mapstructure:"home"`
	WalPath string `mapstructure:"wal-file"`
	walFile string // overrides WalPath if set
	// Use "true" to skip the rounds to the last during WAL replay messages.
	// Ignored on a chain that skips the rounds of silent proposers.
	WalSkipRoundsToLast bool `mapstructure:"wal-skip-rounds-to-last"`

	// EmptyBlocks mode and possible interval between empty blocks
	CreateEmptyBlocks         bool          `mapstructure:"create-empty-blocks"`
	CreateEmptyBlocksInterval time.Duration `mapstructure:"create-empty-blocks-interval"`

	// Don't propose a block if the node is set to the proposer, the block proposal instead
	// has to be manual (useful for tests)
	DontAutoPropose bool `mapstructure:"dont-auto-propose'"`

	// Reactor sleep duration parameters. PeerGossipSleepDuration also sets the
	// gossip tick a lagging peer's catch-up part-set replay is metered against
	// (internal/consensus/gossiper.go's catchupResendInterval, currently a fixed
	// 500ms quiet gap between passes that does NOT scale with this value):
	// raising this past that value disables the throttle entirely, since every
	// tick then already exceeds the gap it is meant to enforce. Lowering it
	// does not shrink the gap — it only fits more ticks (and so more sends of
	// a multi-part block) into that same fixed window before it applies.
	//
	// Either duration under 1ms is run at 1ms, which only prevents a busy loop:
	// well below the defaults, peers drop this node's state updates over their
	// per-peer allowance.
	PeerGossipSleepDuration time.Duration `mapstructure:"peer-gossip-sleep-duration"`
	// PeerQueryMaj23SleepDuration is the cadence of the per-peer majority-claim
	// gossip and of the repairs paced against it: round state re-announces
	// (which bound how long a peer's view of this node stays stale after a lost
	// announcement), round skip certificate and round vote resends, and the
	// redelivery of votes a peer has not acknowledged (one interval after a
	// vote went out, then doubling up to 8 intervals). Raising it to cut
	// majority-claim chatter slows stall recovery.
	PeerQueryMaj23SleepDuration time.Duration `mapstructure:"peer-query-maj23-sleep-duration"`

	// PeerVoteRateLimit bounds the per-second token budget a single peer may
	// spend on the vote channel (votes and commits). Tokens are charged by
	// verification work, not message count: a prevote costs one, while a
	// precommit carrying the maximum vote extensions costs 33, because that is
	// how many signature verifications it forces. Messages over the budget are
	// dropped before verification. It is a per-peer allowance and says nothing
	// about what the peers can force between them; the node-wide bound is
	// VerificationRateLimit. 0 disables the limit.
	PeerVoteRateLimit float64 `mapstructure:"peer-vote-rate-limit"`

	// VerificationRateLimit bounds BLS signature verification work for peer
	// Vote, Commit and Proposal messages, in verification operations per second.
	// Block signatures cost one token, and vote extensions cost one token each.
	// A message waits for the budget to cover its whole cost before it is
	// verified, so the limit must be at least MinVerificationRateLimit. 0
	// disables the limit.
	VerificationRateLimit float64 `mapstructure:"verification-rate-limit"`

	// PeerDataRateLimit bounds the per-second token budget a single peer may
	// spend on the data channel (proposals and block parts). Tokens are charged
	// by verification cost, not message count: a proposal costs
	// proposalTokenCost tokens because it forces a BLS verification, while a
	// block part costs one. Block-part gossip is therefore left generous
	// headroom while what one peer can spend on proposals stays low. Like the
	// vote channel's, this is a per-peer allowance; what the peers can force
	// between them is bounded by VerificationRateLimit, which proposals are also
	// charged against. 0 disables the limit.
	PeerDataRateLimit float64 `mapstructure:"peer-data-rate-limit"`

	DoubleSignCheckHeight int64 `mapstructure:"double-sign-check-height"`

	DeprecatedQuorumType btcjson.LLMQType `mapstructure:"quorum-type"`

	// These two overrode the Commit and BypassCommitTimeout consensus
	// parameters, which no longer exist. They are decoded only so that an
	// operator who still sets them is told they stopped working, instead of
	// having the value silently ignored.
	//
	// Each is reported on the same condition that used to make it take effect:
	// a non-zero duration, and a bypass value that was written at all. So a
	// commit-timeout override of "0s" is not reported, matching the fact that
	// it never overrode anything either.
	DeprecatedUnsafeCommitTimeoutOverride       time.Duration `mapstructure:"unsafe-commit-timeout-override"`
	DeprecatedUnsafeBypassCommitTimeoutOverride *bool         `mapstructure:"unsafe-bypass-commit-timeout-override"`

	// The following fields let a single node override the Timeout consensus
	// parameters it received. They exist as an escape hatch for timing trouble,
	// and make that node disagree with the rest of the network about timing,
	// so they are not intended for normal operation.

	// UnsafeProposeTimeoutOverride provides an unsafe override of the Propose
	// timeout consensus parameter. It configures how long the consensus engine
	// will wait to receive a proposal block before prevoting nil.
	UnsafeProposeTimeoutOverride time.Duration `mapstructure:"unsafe-propose-timeout-override"`
	// UnsafeProposeTimeoutDeltaOverride provides an unsafe override of the
	// ProposeDelta timeout consensus parameter. It configures how much the
	// propose timeout increases with each round.
	UnsafeProposeTimeoutDeltaOverride time.Duration `mapstructure:"unsafe-propose-timeout-delta-override"`
	// UnsafeVoteTimeoutOverride provides an unsafe override of the Vote timeout
	// consensus parameter. It configures how long the consensus engine will wait
	// to gather additional votes after receiving +2/3 votes in a round.
	UnsafeVoteTimeoutOverride time.Duration `mapstructure:"unsafe-vote-timeout-override"`
	// UnsafeVoteTimeoutDeltaOverride provides an unsafe override of the VoteDelta
	// timeout consensus parameter. It configures how much the vote timeout
	// increases with each round.
	UnsafeVoteTimeoutDeltaOverride time.Duration `mapstructure:"unsafe-vote-timeout-delta-override"`
}

// DefaultConsensusConfig returns a default configuration for the consensus service
func DefaultConsensusConfig() *ConsensusConfig {
	return &ConsensusConfig{
		WalPath:                     filepath.Join(defaultDataDir, "cs.wal", "wal"),
		WalSkipRoundsToLast:         false,
		CreateEmptyBlocks:           true,
		CreateEmptyBlocksInterval:   0 * time.Second,
		PeerGossipSleepDuration:     100 * time.Millisecond,
		PeerQueryMaj23SleepDuration: 2000 * time.Millisecond,
		DoubleSignCheckHeight:       int64(0),
		DontAutoPropose:             false,
		// Denominated in verification work. A Dash-realistic precommit (four
		// vote extensions) costs 10, so this admits ~60 of them per second from
		// one peer — well above the 10-20 vote-channel messages/s an honest peer
		// gossips. Provisional: the value must be confirmed against catch-up
		// bursts on a busy testnet.
		PeerVoteRateLimit: 600,
		// Offline measurements put the single consensus verifier near 370
		// operations/s. Keep headroom for consensus transitions and other work.
		VerificationRateLimit: 300,
		// The honest data-channel rate is one message per gossip tick per peer
		// (the gossiper sends at most one part or proposal per iteration), i.e.
		// 10/s at the 100ms default and 200/s at the 5ms used by test configs.
		// 500 leaves room for both while still bounding what one peer can send;
		// proposals are charged proposalTokenCost tokens each, so a single peer
		// buys far fewer of them than of block parts.
		PeerDataRateLimit: 500,
	}
}

// TestConsensusConfig returns a configuration for testing the consensus service
func TestConsensusConfig() *ConsensusConfig {
	cfg := DefaultConsensusConfig()
	cfg.PeerGossipSleepDuration = 5 * time.Millisecond
	cfg.PeerQueryMaj23SleepDuration = 250 * time.Millisecond
	cfg.DoubleSignCheckHeight = int64(0)
	return cfg
}

// WaitForTxs returns true if the consensus should wait for transactions before entering the propose step
func (cfg *ConsensusConfig) WaitForTxs() bool {
	return !cfg.CreateEmptyBlocks || cfg.CreateEmptyBlocksInterval > 0
}

// WalFile returns the full path to the write-ahead log file
func (cfg *ConsensusConfig) WalFile() string {
	if cfg.walFile != "" {
		return cfg.walFile
	}
	return rootify(cfg.WalPath, cfg.RootDir)
}

// SetWalFile sets the path to the write-ahead log file
func (cfg *ConsensusConfig) SetWalFile(walFile string) {
	cfg.walFile = walFile
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *ConsensusConfig) ValidateBasic() error {
	if cfg.UnsafeProposeTimeoutOverride < 0 {
		return errors.New("unsafe-propose-timeout-override can't be negative")
	}
	if cfg.UnsafeProposeTimeoutDeltaOverride < 0 {
		return errors.New("unsafe-propose-timeout-delta-override can't be negative")
	}
	if cfg.UnsafeVoteTimeoutOverride < 0 {
		return errors.New("unsafe-vote-timeout-override can't be negative")
	}
	if cfg.UnsafeVoteTimeoutDeltaOverride < 0 {
		return errors.New("unsafe-vote-timeout-delta-override can't be negative")
	}
	if cfg.CreateEmptyBlocksInterval < 0 {
		return errors.New("create-empty-blocks-interval can't be negative")
	}
	if cfg.PeerGossipSleepDuration < 0 {
		return errors.New("peer-gossip-sleep-duration can't be negative")
	}
	if cfg.PeerQueryMaj23SleepDuration < 0 {
		return errors.New("peer-query-maj23-sleep-duration can't be negative")
	}
	if cfg.DoubleSignCheckHeight < 0 {
		return errors.New("double-sign-check-height can't be negative")
	}
	if math.IsNaN(cfg.PeerVoteRateLimit) || math.IsInf(cfg.PeerVoteRateLimit, 0) || cfg.PeerVoteRateLimit < 0 {
		return errors.New("peer-vote-rate-limit must be a finite, non-negative number")
	}
	if math.IsNaN(cfg.VerificationRateLimit) || math.IsInf(cfg.VerificationRateLimit, 0) || cfg.VerificationRateLimit < 0 {
		return errors.New("verification-rate-limit must be a finite, non-negative number")
	}
	if cfg.VerificationRateLimit > 0 && cfg.VerificationRateLimit < MinVerificationRateLimit {
		return fmt.Errorf("verification-rate-limit must be 0 or at least %d", MinVerificationRateLimit)
	}
	if math.IsNaN(cfg.PeerDataRateLimit) || math.IsInf(cfg.PeerDataRateLimit, 0) || cfg.PeerDataRateLimit < 0 {
		return errors.New("peer-data-rate-limit must be a finite, non-negative number")
	}
	return nil
}

func (cfg *ConsensusConfig) DeprecatedFieldWarning() error {
	var fields []string

	// Each entry says where the setting went, because "removed" alone sends an
	// operator looking for a replacement that may not exist.
	if cfg.DeprecatedQuorumType != 0 {
		fields = append(fields, "quorum-type (moved to the genesis document)")
	}
	if cfg.DeprecatedUnsafeCommitTimeoutOverride != 0 {
		fields = append(fields, "unsafe-commit-timeout-override (the consensus "+
			"parameter it overrode no longer exists, there is no replacement)")
	}
	if cfg.DeprecatedUnsafeBypassCommitTimeoutOverride != nil {
		fields = append(fields, "unsafe-bypass-commit-timeout-override (the consensus "+
			"parameter it overrode no longer exists, there is no replacement)")
	}
	if len(fields) != 0 {
		return fmt.Errorf("the following deprecated fields were set in the "+
			"configuration file and are ignored: %s",
			strings.Join(fields, ", "))
	}
	return nil
}

// -----------------------------------------------------------------------------
// TxIndexConfig
// Remember that Event has the following structure:
// type: [
//
//	key: value,
//	...
//
// ]
//
// CompositeKeys are constructed by `type.key`
// TxIndexConfig defines the configuration for the transaction indexer,
// including composite keys to index.
type TxIndexConfig struct {
	// The backend database list to back the indexer.
	// If list contains `null`, meaning no indexer service will be used.
	//
	// Options:
	//   1) "null" (default) - no indexer services.
	//   2) "kv" - a simple indexer backed by key-value storage (see DBBackend)
	Indexer []string `mapstructure:"indexer"`
}

// ValidateBasic checks that every configured indexer is supported.
func (cfg *TxIndexConfig) ValidateBasic() error {
	for _, indexer := range cfg.Indexer {
		switch strings.ToLower(indexer) {
		case "kv", "null":
		case "psql":
			return errors.New(`PostgreSQL event indexing has been removed; set tx-index.indexer to ["kv"] or ["null"]`)
		default:
			return fmt.Errorf("unsupported event sink type %q; use \"kv\" or \"null\"", indexer)
		}
	}
	return nil
}

// DefaultTxIndexConfig returns a default configuration for the transaction indexer.
func DefaultTxIndexConfig() *TxIndexConfig {
	return &TxIndexConfig{Indexer: []string{"null"}}
}

// TestTxIndexConfig returns a default configuration for the transaction indexer.
func TestTxIndexConfig() *TxIndexConfig {
	return &TxIndexConfig{Indexer: []string{"kv"}}
}

//-----------------------------------------------------------------------------
// InstrumentationConfig

// InstrumentationConfig defines the configuration for metrics reporting.
type InstrumentationConfig struct {
	// When true, Prometheus metrics are served under /metrics on
	// PrometheusListenAddr.
	// Check out the documentation for the list of available metrics.
	Prometheus bool `mapstructure:"prometheus"`

	// Address to listen for Prometheus collector(s) connections.
	PrometheusListenAddr string `mapstructure:"prometheus-listen-addr"`

	// Maximum number of simultaneous connections.
	// If you want to accept a larger number than the default, make sure
	// you increase your OS limits.
	// 0 - unlimited.
	MaxOpenConnections int `mapstructure:"max-open-connections"`

	// Instrumentation namespace.
	Namespace string `mapstructure:"namespace"`
}

// DefaultInstrumentationConfig returns a default configuration for metrics
// reporting.
func DefaultInstrumentationConfig() *InstrumentationConfig {
	return &InstrumentationConfig{
		Prometheus:           false,
		PrometheusListenAddr: ":26660",
		MaxOpenConnections:   3,
		Namespace:            "tendermint",
	}
}

// TestInstrumentationConfig returns a default configuration for metrics
// reporting.
func TestInstrumentationConfig() *InstrumentationConfig {
	return DefaultInstrumentationConfig()
}

// ValidateBasic performs basic validation (checking param bounds, etc.) and
// returns an error if any check fails.
func (cfg *InstrumentationConfig) ValidateBasic() error {
	if cfg.MaxOpenConnections < 0 {
		return errors.New("max-open-connections can't be negative")
	}
	return nil
}

//-----------------------------------------------------------------------------
// Utils

// helper function to make config creation independent of root dir
func rootify(path, root string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

//-----------------------------------------------------------------------------
// Moniker

var defaultMoniker = getDefaultMoniker()

// getDefaultMoniker returns a default moniker, which is the host name. If runtime
// fails to get the host name, "anonymous" will be returned.
func getDefaultMoniker() string {
	moniker, err := os.Hostname()
	if err != nil {
		moniker = "anonymous"
	}
	return moniker
}
