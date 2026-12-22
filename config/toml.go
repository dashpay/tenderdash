package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"

	"github.com/dashpay/tenderdash/internal/test/factory"
	tmos "github.com/dashpay/tenderdash/libs/os"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
)

// defaultDirPerm is the default permissions used when creating directories.
const defaultDirPerm = 0700

var configTemplate *template.Template

func init() {
	var err error
	// The rate-limit guidance quotes the cost of the most expensive message and
	// the smallest rate that can carry it, which are the same number. Reading it
	// from the constant the node validates against keeps the file operators are
	// handed from telling them something the node disagrees with.
	tmpl := template.New("configFileTemplate").Funcs(template.FuncMap{
		"StringsJoin":               strings.Join,
		"MinVerificationRateLimit":  func() int { return MinVerificationRateLimit },
		"DefaultWitnessTrustAnchor": DefaultWitnessTrustAnchorConfig,
	})
	if configTemplate, err = tmpl.Parse(defaultConfigTemplate); err != nil {
		panic(err)
	}
}

/****** these are for production settings ***********/

// EnsureRoot creates the root, config, and data directories if they don't exist,
// and panics if it fails.
func EnsureRoot(rootDir string) {
	if err := tmos.EnsureDir(rootDir, defaultDirPerm); err != nil {
		panic(err.Error())
	}
	if err := tmos.EnsureDir(filepath.Join(rootDir, defaultConfigDir), defaultDirPerm); err != nil {
		panic(err.Error())
	}
	if err := tmos.EnsureDir(filepath.Join(rootDir, defaultDataDir), defaultDirPerm); err != nil {
		panic(err.Error())
	}
}

// WriteConfigFile renders config using the template and writes it to configFilePath.
// This function is called by cmd/tendermint/commands/init.go
func WriteConfigFile(rootDir string, config *Config) error {
	return config.WriteToTemplate(filepath.Join(rootDir, defaultConfigFilePath))
}

// WriteToTemplate writes the config to the exact file specified by
// the path, in the default toml template and does not mangle the path
// or filename at all.
func (cfg *Config) WriteToTemplate(path string) error {
	var buffer bytes.Buffer

	if err := configTemplate.Execute(&buffer, cfg); err != nil {
		return err
	}

	return writeFile(path, buffer.Bytes(), 0644)
}

func writeDefaultConfigFileIfNone(rootDir string) error {
	configFilePath := filepath.Join(rootDir, defaultConfigFilePath)
	if !tmos.FileExists(configFilePath) {
		return WriteConfigFile(rootDir, DefaultConfig())
	}
	return nil
}

// Note: any changes to the comments/variables/mapstructure
// must be reflected in the appropriate struct in config/config.go
const defaultConfigTemplate = `# This is a TOML config file.
# For more information, see https://github.com/toml-lang/toml

# NOTE: Any path below can be absolute (e.g. "/var/myawesomeapp/data") or
# relative to the home directory (e.g. "data"). The home directory is
# "$HOME/.tendermint" by default, but could be changed via $TMHOME env variable
# or --home cmd flag.

#######################################################################
###                   Main Base Config Options                      ###
#######################################################################

# A custom human readable name for this node
moniker = "{{ .BaseConfig.Moniker }}"

# Mode of Node: full | validator | seed
# * validator node
#   - all reactors
#   - with priv_validator_key.json, priv_validator_state.json
# * full node
#   - all reactors
#   - No priv_validator_key.json, priv_validator_state.json
# * seed node
#   - only P2P, PEX Reactor
#   - No priv_validator_key.json, priv_validator_state.json
mode = "{{ .BaseConfig.Mode }}"

# Database backend: only goleveldb supported
# * goleveldb (github.com/syndtr/goleveldb - most popular implementation)
#   - pure go
#   - stable
db-backend = "{{ .BaseConfig.DBBackend }}"

# Database directory
db-dir = "{{ js .BaseConfig.DBPath }}"

# Output level for logging, including package level options
log-level = "{{ .BaseConfig.LogLevel }}"

# Output format: 'plain' (colored text) or 'json'
log-format = "{{ .BaseConfig.LogFormat }}"

# Path to the log file. This parameter is an additional option to the existing stderr output
log-file-path = "{{ .BaseConfig.LogFilePath }}"

##### additional base config options #####

# Path to the JSON file containing the initial validator set and other meta data
genesis-file = "{{ js .BaseConfig.Genesis }}"

# Path to the JSON file containing the private key to use for node authentication in the p2p protocol
node-key-file = "{{ js .BaseConfig.NodeKey }}"

# If true, query the ABCI app on connecting to a new peer
# so the app can decide if we should keep the connection or not
filter-peers = {{ .BaseConfig.FilterPeers }}


# If set to positive duration, deadlock detection is enabled and set to the given time.
# Use 0 to disable.
# Default: 0
deadlock-detection = "{{ .BaseConfig.DeadlockDetection }}"

# If true, block store and state store writes return before they have reached
# the disk. This exists to take the cost of fsync out of a block sync benchmark
# and nothing else. Never enable it on a node whose data matters: a power loss
# can leave the stores behind the application, and the node will refuse to start.
# Default: false
unsafe-no-fsync = {{ .BaseConfig.UnsafeNoFsync }}

# If true, the node deletes the witness sidecars of blocks below its effective
# window: the latest blocks that the consensus parameter
# block.witness_retention requires every node to keep, or the latest
# sidecar-retention blocks if that is more. Blocks are never deleted by this
# setting. If false, the node keeps every sidecar it holds.
# Default: false
sidecar-pruning = {{ .BaseConfig.SidecarPruning }}

# Number of the latest blocks whose sidecars a node with sidecar-pruning keeps,
# beyond the consensus minimum. 0 keeps only the minimum.
# Default: 0
sidecar-retention = {{ .BaseConfig.SidecarRetention }}

#######################################################
###       ABCI App Connection Options               ###
#######################################################


[abci]


# TCP or UNIX socket address of the ABCI application,
# or routing rules for routed multi-app setup,
# or the name of an ABCI application compiled in with the Tendermint binary
# Example for routed multi-app setup:
#   abci = "routed"
#   address = "Info:socket:unix:///tmp/socket.1,Info:socket:unix:///tmp/socket.2,CheckTx:socket:unix:///tmp/socket.1,*:socket:unix:///tmp/socket.3"

address = "{{ .Abci.Address }}"

# Transport mechanism to connect to the ABCI application: socket | grpc | routed
transport = "{{ .Abci.Transport }}"

# Maximum number of simultaneous connections to the ABCI application
# per each method. Map of a gRPC method name,like "echo", to the number of concurrent connections.
# Special value "*" can be used to set the default limit for methods not explicitly listed.
#
# Example:
#
# grpc-concurrency = [
#	{ "*" = 10 },
#	{ "echo" = 2 },
#	{ "info" = 2 },
#]
grpc-concurrency = [{{ range $key, $value := .Abci.GrpcConcurrency }}
	{ "{{ $key }}" = {{ $value }} },{{ end }}
]


#######################################################
###       Priv Validator Configuration              ###
#######################################################
[priv-validator]

# Path to the JSON file containing the private key to use as a validator in the consensus protocol
key-file = "{{ js .PrivValidator.Key }}"

# Path to the JSON file containing the last sign state of a validator
state-file = "{{ js .PrivValidator.State }}"

# Local Dash Core Host to connect to
# If this is set, the node follows a Dash Core PrivValidator process
core-rpc-host = "{{ .PrivValidator.CoreRPCHost }}"

# Local Dash Core RPC Username
core-rpc-username = "{{ .PrivValidator.CoreRPCUsername }}"

# Local Dash Core RPC Password
core-rpc-password = "{{ .PrivValidator.CoreRPCPassword }}"

#######################################################################
###                 Advanced Configuration Options                  ###
#######################################################################

#######################################################
###       RPC Server Configuration Options          ###
#######################################################
[rpc]

# TCP or UNIX socket address for the RPC server to listen on
laddr = "{{ .RPC.ListenAddress }}"

# A list of origins a cross-domain request can be executed from
# Default value '[]' disables cors support
# Use '["*"]' to allow any origin
cors-allowed-origins = [{{ range .RPC.CORSAllowedOrigins }}{{ printf "%q, " . }}{{end}}]

# A list of methods the client is allowed to use with cross-domain requests
cors-allowed-methods = [{{ range .RPC.CORSAllowedMethods }}{{ printf "%q, " . }}{{end}}]

# A list of non simple headers the client is allowed to use with cross-domain requests
cors-allowed-headers = [{{ range .RPC.CORSAllowedHeaders }}{{ printf "%q, " . }}{{end}}]

# Activate unsafe RPC commands like /dial-seeds and /unsafe-flush-mempool
unsafe = {{ .RPC.Unsafe }}

# Maximum number of simultaneous connections (including WebSocket).
# If you want to accept a larger number than the default, make sure
# you increase your OS limits.
# 0 - unlimited.
# Should be < {ulimit -Sn} - {MaxNumInboundPeers} - {MaxNumOutboundPeers} - {N of wal, db and other open files}
# 1024 - 40 - 10 - 50 = 924 = ~900
max-open-connections = {{ .RPC.MaxOpenConnections }}

# Maximum number of unique clientIDs that can /subscribe
# If you're using /broadcast_tx_commit, set to the estimated maximum number
# of broadcast_tx_commit calls per block.
max-subscription-clients = {{ .RPC.MaxSubscriptionClients }}

# Maximum number of unique queries a given client can /subscribe to
# If you're using a Local RPC client and /broadcast_tx_commit, set this
# to the estimated maximum number of broadcast_tx_commit calls per block.
max-subscriptions-per-client = {{ .RPC.MaxSubscriptionsPerClient }}

# If true, disable the websocket interface to the RPC service.  This has
# the effect of disabling the /subscribe, /unsubscribe, and /unsubscribe_all
# methods for event subscription.
#
# EXPERIMENTAL: This setting will be removed in Tendermint v0.37.
experimental-disable-websocket = {{ .RPC.ExperimentalDisableWebsocket }}

# The time window size for the event log. All events up to this long before
# the latest (up to EventLogMaxItems) will be available for subscribers to
# fetch via the /events method.  If 0 (the default) the event log and the
# /events RPC method are disabled.
event-log-window-size = "{{ .RPC.EventLogWindowSize }}"

# The maxiumum number of events that may be retained by the event log.  If
# this value is 0, no upper limit is set. Otherwise, items in excess of
# this number will be discarded from the event log.
#
# Warning: This setting is a safety valve. Setting it too low may cause
# subscribers to miss events.  Try to choose a value higher than the
# maximum worst-case expected event load within the chosen window size in
# ordinary operation.
#
# For example, if the window size is 10 minutes and the node typically
# averages 1000 events per ten minutes, but with occasional known spikes of
# up to 2000, choose a value > 2000.
event-log-max-items = {{ .RPC.EventLogMaxItems }}

# How long to wait for a tx to be committed during /broadcast_tx_commit.
# WARNING: Using a value larger than 10s will result in increasing the
# global HTTP write timeout, which applies to all connections and endpoints.
# See https://github.com/tendermint/tendermint/issues/3435
timeout-broadcast-tx-commit = "{{ .RPC.TimeoutBroadcastTxCommit }}"

# Timeout of transaction broadcast to mempool; 0 to disable.
#
# This setting affects timeout of CheckTX operations used before
# adding transaction to the mempool. If the operation takes longer,
# the transaction is rejected with an error.
timeout-broadcast-tx = "{{ .RPC.TimeoutBroadcastTx }}"

# Maximum unfinished async broadcasts per node; 0 uses the default of 100.
# New async broadcasts are rejected with "Too many requests" when full.
# Accepted broadcasts survive client disconnects and are canceled at node shutdown.
max-concurrent-broadcast-tx-async = {{ .RPC.MaxConcurrentBroadcastTxAsync }}

# Maximum size of request body, in bytes
max-body-bytes = {{ .RPC.MaxBodyBytes }}

# Maximum size of request header, in bytes
max-header-bytes = {{ .RPC.MaxHeaderBytes }}

# The path to a file containing certificate that is used to create the HTTPS server.
# Might be either absolute path or path related to Tendermint's config directory.
# If the certificate is signed by a certificate authority,
# the certFile should be the concatenation of the server's certificate, any intermediates,
# and the CA's certificate.
# NOTE: both tls-cert-file and tls-key-file must be present for Tendermint to create HTTPS server.
# Otherwise, HTTP server is run.
tls-cert-file = "{{ .RPC.TLSCertFile }}"

# The path to a file containing matching private key that is used to create the HTTPS server.
# Might be either absolute path or path related to Tendermint's config directory.
# NOTE: both tls-cert-file and tls-key-file must be present for Tendermint to create HTTPS server.
# Otherwise, HTTP server is run.
tls-key-file = "{{ .RPC.TLSKeyFile }}"

# pprof listen address (https://golang.org/pkg/net/http/pprof)
pprof-laddr = "{{ .RPC.PprofListenAddress }}"

#######################################################
###           P2P Configuration Options             ###
#######################################################
[p2p]

# Select the p2p internal queue.
# Options are: "fifo" and "priority",
# with the default being "priority".
queue-type = "{{ .P2P.QueueType }}"

# Address to listen for incoming connections
laddr = "{{ .P2P.ListenAddress }}"

# Address to advertise to peers for them to dial
# If empty, will use the same port as the laddr,
# and will introspect on the listener or use UPnP
# to figure out the address. ip and port are required
# example: 159.89.10.97:26656
external-address = "{{ .P2P.ExternalAddress }}"

# Comma separated list of peers to be added to the peer store
# on startup. Either BootstrapPeers or PersistentPeers are
# needed for peer discovery
bootstrap-peers = "{{ .P2P.BootstrapPeers }}"

# Comma separated list of nodes to keep persistent connections to
persistent-peers = "{{ .P2P.PersistentPeers }}"

# Comma-separated archive nodes in the format of persistent-peers.
# Block sync tries ordinary peers first. If none holds a required witness
# sidecar, it can dial one archive node within the normal connection limits.
# It releases that connection when the gap closes or block sync ends.
# Nodes also listed in bootstrap-peers or persistent-peers keep those roles.
# Block sync dials only the remaining archive nodes on demand.
witness-archive-peers = "{{ .P2P.WitnessArchivePeers }}"

# Allow only persistent-peers, bootstrap-peers and witness-archive-peers
# to connect (inbound and outbound). Startup requires at least one entry
# in persistent-peers or bootstrap-peers for peer discovery.
allowlist-only = {{ .P2P.AllowlistOnly }}

# UPNP port forwarding
upnp = {{ .P2P.UPNP }}

# Maximum number of connections (inbound and outbound); 0 uses the default of 64.
max-connections = {{ .P2P.MaxConnections }}

# Maximum number of outgoing connections. Must not exceed max-connections;
# 0 uses half of max-connections, rounded down; at max-connections = 1 that is 0,
# which leaves outgoing connections without a separate cap.
max-outgoing-connections = {{ .P2P.MaxOutgoingConnections }}

# Rate limits the number of incoming connection attempts per IP address.
max-incoming-connection-attempts = {{ .P2P.MaxIncomingConnectionAttempts }}

# Limits maximum duration after which incoming peer will be evicted.
# Defaults to 0 which disables this mechanism.
# Used on seed nodes to evict peers and make space for others.
max-incoming-connection-time = "{{ .P2P.MaxIncomingConnectionTime }}"

# incoming-connection-window describes how often an IP address
# can attempt to create a new connection. Defaults to 10
# milliseconds, and cannot be less than 1 millisecond.
incoming-connection-window = "{{ .P2P.IncomingConnectionWindow }}"

# Comma separated list of peer IDs to keep private (will not be gossiped to other peers)
# Warning: IPs will be exposed at /net_info, for more information https://github.com/tendermint/tendermint/issues/3055
private-peer-ids = "{{ .P2P.PrivatePeerIDs }}"

# Peer connection configuration.
handshake-timeout = "{{ .P2P.HandshakeTimeout }}"
dial-timeout = "{{ .P2P.DialTimeout }}"

# Time to wait before flushing messages out on the connection
# TODO: Remove once MConnConnection is removed.
flush-throttle-timeout = "{{ .P2P.FlushThrottleTimeout }}"

# Maximum size of a message packet payload, in bytes; must be greater than 0
# TODO: Remove once MConnConnection is removed.
max-packet-msg-payload-size = {{ .P2P.MaxPacketMsgPayloadSize }}

# Rate at which packets can be sent, in bytes/second
# TODO: Remove once MConnConnection is removed.
send-rate = {{ .P2P.SendRate }}

# Rate at which packets can be received, in bytes/second
# TODO: Remove once MConnConnection is removed.
recv-rate = {{ .P2P.RecvRate }}

# Shared memory limit in bytes for assembling incoming messages.
# From the first request for shared memory, a message has one pong timeout plus time
# to receive the channel maximum at recv-rate (only the timeout at recv-rate = 0).
# A failed reservation drops that message. Missing the deadline closes the
# connection even for a dropped message. 0 disables the shared limit, the
# deadline and each channel's inbound queue byte cap. These caps are fixed
# per channel and do not scale with this value.
# Each connection also has 2 MiB for channels with a message limit of 1 MiB or less.
# During growth both buffers count. Allow twice the channel's maximum message
# size per concurrent sync response to cover peak capacity during copying.
recv-budget-bytes = {{ .P2P.RecvBudgetBytes }}


#######################################################
###          Mempool Configuration Option          ###
#######################################################
[mempool]

# recheck has been moved from a config option to a global
# consensus param in v0.36
# See https://github.com/tendermint/tendermint/issues/8244 for more information.

# Set true to broadcast transactions in the mempool to other nodes
broadcast = {{ .Mempool.Broadcast }}

# Maximum number of transactions in the mempool
size = {{ .Mempool.Size }}

# Limit the total size of all txs in the mempool.
# This only accounts for raw transactions (e.g. given 1MB transactions and
# max-txs-bytes=5MB, mempool will only accept 5 transactions).
max-txs-bytes = {{ .Mempool.MaxTxsBytes }}

# Size of the cache (used to filter transactions we saw earlier) in transactions
# Should be much bigger than mempool size.
cache-size = {{ .Mempool.CacheSize }}

# Size of the cache of committed transactions, in transactions. Resubmitting a
# transaction in this cache over RPC returns the error TxAlreadyCommitted
# (code -32006) with the commit height; peers' copies are dropped.
# 0 disables the cache.
committed-cache-size = {{ .Mempool.CommittedCacheSize }}

# Do not remove invalid transactions from the cache (default: false)
# Set to true if it's not possible for any invalid transaction to become valid
# again in the future.
# When true, resubmitting a rejected transaction over RPC returns the CheckTx
# result that rejected it, as long as it stays in the cache.
keep-invalid-txs-in-cache = {{ .Mempool.KeepInvalidTxsInCache }}

# Maximum size of a single transaction, together with its witness.
# NOTE: the max size of a tx transmitted over the network is {max-tx-bytes}.
max-tx-bytes = {{ .Mempool.MaxTxBytes }}

# Maximum size of a batch of transactions to send to a peer
# Including space needed by encoding (one varint per transaction).
# XXX: Unused due to https://github.com/tendermint/tendermint/issues/5796
max-batch-bytes = {{ .Mempool.MaxBatchBytes }}

# ttl-duration, if non-zero, defines the maximum amount of time a transaction
# can exist for in the mempool.
#
# Note, if ttl-num-blocks is also defined, a transaction will be removed if it
# has existed in the mempool at least ttl-num-blocks number of blocks or if it's
# insertion time into the mempool is beyond ttl-duration.
ttl-duration = "{{ .Mempool.TTLDuration }}"

# ttl-num-blocks, if non-zero, defines the maximum number of blocks a transaction
# can exist for in the mempool.
#
# Note, if ttl-duration is also defined, a transaction will be removed if it
# has existed in the mempool at least ttl-num-blocks number of blocks or if
# it's insertion time into the mempool is beyond ttl-duration.
ttl-num-blocks = {{ .Mempool.TTLNumBlocks }}


# tx-send-rate-limit is the rate limit for sending transactions to peers, in transactions per second.
# This rate limit is individual for each peer.
# If zero, the rate limiter is disabled.
#
# Default: 0
tx-send-rate-limit = {{ .Mempool.TxSendRateLimit }}

# tx-recv-rate-limit is the rate limit for receiving transactions from peers, in transactions per second.
# This rate limit is individual for each peer.
# If zero, the rate limiter is disabled.
#
# Default: 0
tx-recv-rate-limit = {{ .Mempool.TxRecvRateLimit }}

# TxEnqueueTimeout defines how many nanoseconds new mempool transaction (received
# from other nodes) will wait when internal processing queue is full
# (most likely due to busy CheckTx execution).Once the timeout is reached, the transaction
# will be silently dropped. 
# 
# If set to 0, the timeout is disabled and transactions will wait indefinitely.
tx-enqueue-timeout = "{{ .Mempool.TxEnqueueTimeout }}"

# Timeout of check TX operations received from other nodes, using p2p protocol.
# Use 0 to disable.
timeout-check-tx = "{{ .Mempool.TimeoutCheckTx }}"

#######################################################
###         State Sync Configuration Options        ###
#######################################################
[statesync]
# State sync rapidly bootstraps a new node by discovering, fetching, and restoring a state machine
# snapshot from peers instead of fetching and replaying historical blocks. Requires some peers in
# the network to take and serve state machine snapshots. State sync is not attempted if the node
# has any local state (LastBlockHeight > 0). The node will have a truncated block history,
# starting from the height of the snapshot.
enable = {{ .StateSync.Enable }}

# State sync uses light client verification to verify state. This can be done either through the
# P2P layer or RPC layer. Set this to true to use the P2P layer. If false (default), RPC layer
# will be used.
use-p2p = {{ .StateSync.UseP2P }}

# If using RPC, at least two addresses need to be provided. They should be compatible with net.Dial,
# for example: "host.example.com:2125"
rpc-servers = "{{ StringsJoin .StateSync.RPCServers "," }}"

# Time to spend discovering snapshots before initiating a restore.
discovery-time = "{{ .StateSync.DiscoveryTime }}"

# Number of completed snapshot discovery sweeps. When retries are exhausted, the node will
# fall back to the regular block sync. Set to 0 to retry
# indefinitely, never falling back to block sync. Default is 3.
# Note that in pessimistic case, it will take at least (discovery-time * retries) before
# falling back to block sync. Each sweep visits at most 1,024 peers in batches of 16;
# each batch takes one discovery interval. New peer arrivals do not extend a sweep.
retries = {{ .StateSync.Retries }}

# Temporary directory for state sync snapshot chunks, defaults to os.TempDir().
# The synchronizer will create a new, randomly named directory within this directory
# and remove it when the sync is complete.
temp-dir = "{{ .StateSync.TempDir }}"

# The timeout duration before re-requesting a chunk, possibly from a different
# peer (default: 15 seconds).
chunk-request-timeout = "{{ .StateSync.ChunkRequestTimeout }}"

# The number of concurrent chunk and block fetchers to run (default: 4).
fetchers = "{{ .StateSync.Fetchers }}"

#######################################################
###         Consensus Configuration Options         ###
#######################################################
[consensus]

wal-file = "{{ js .Consensus.WalPath }}"
# wal-skip-rounds-to-last set to true will skip replaying all non-committed rounds stored in
# WAL, increasing performance in a significant way. It should be set to false by default, as it
# can have security side-effects. It has no effect on a chain that skips the rounds of silent
# proposers (consensus version 2), whose replay needs every round of the height.
wal-skip-rounds-to-last = "{{ .Consensus.WalSkipRoundsToLast }}"

# Legacy compatibility setting; currently unused by consensus.
# This does not provide double-sign protection. Preserve the signer's state
# and never run two active signers with the same consensus identity.
double-sign-check-height = {{ .Consensus.DoubleSignCheckHeight }}

# EmptyBlocks mode and possible interval between empty blocks
create-empty-blocks = {{ .Consensus.CreateEmptyBlocks }}
create-empty-blocks-interval = "{{ .Consensus.CreateEmptyBlocksInterval }}"

# Reactor sleep duration parameters. peer-gossip-sleep-duration also sets the
# tick rate a lagging peer's catch-up block-part replay is metered against
# (a fixed 500ms internal throttle): raising this above 500ms disables that
# throttle. peer-query-maj23-sleep-duration also sets how often the node
# re-announces its round state to each peer (recovery latency after a lost
# announcement) and paces the redelivery of votes a peer has not acknowledged:
# one interval after a vote went out, then doubling up to 8 intervals. Raising
# it slows stall recovery. Either duration under 1ms is run at 1ms, which only
# prevents a busy loop: well below the defaults, peers drop this node's state
# updates over their per-peer allowance.
peer-gossip-sleep-duration = "{{ .Consensus.PeerGossipSleepDuration }}"
peer-query-maj23-sleep-duration = "{{ .Consensus.PeerQueryMaj23SleepDuration }}"

# Per-second token budget for a single peer on the vote channel (votes and
# commits). Tokens are charged by verification cost: a prevote costs one, while
# a precommit carrying the maximum vote extensions costs {{ MinVerificationRateLimit }}, because that is how
# many signature verifications it forces. Messages over the budget are dropped
# before verification, bounding the CPU a single peer can force. It is a
# per-peer allowance and says nothing about what the peers can force between
# them; the node-wide bound is verification-rate-limit. 0 disables it.
peer-vote-rate-limit = {{ .Consensus.PeerVoteRateLimit }}

# Maximum BLS signature-verification work accepted from all peers per second,
# covering votes, commits and proposals. Block and threshold signatures cost one
# token, and vote extensions cost one token each. A message waits for the budget to cover its whole cost before it is
# verified, so a rate that cannot refill the most expensive message within a
# second is refused: the value must be 0 (disabled) or at least {{ MinVerificationRateLimit }}.
verification-rate-limit = {{ .Consensus.VerificationRateLimit }}

# Per-second token budget for a single peer on the data channel (proposals and
# block parts). Tokens are charged by verification cost: a proposal costs more
# than a block part because it forces a BLS verification. This leaves block-part
# gossip (including catch-up) generous headroom while keeping what one peer can
# spend on proposals low. What the peers can force between them is bounded by
# verification-rate-limit, which proposals are also charged against. 0 disables
# it.
peer-data-rate-limit = {{ .Consensus.PeerDataRateLimit }}

### Unsafe Timeout Overrides ###

# These fields provide temporary overrides for the Timeout consensus parameters.
# Use of these parameters is strongly discouraged. Using these parameters may have serious
# liveness implications for the validator and for the chain.
#
# Because they make a single node disagree with the rest of the network about
# timing, they are not intended for normal operation.

# This field provides an unsafe override of the Propose timeout consensus parameter.
# This field configures how long the consensus engine will wait for a proposal block before prevoting nil.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-propose-timeout-override = {{ .Consensus.UnsafeProposeTimeoutOverride }}

# This field provides an unsafe override of the ProposeDelta timeout consensus parameter.
# This field configures how much the propose timeout increases with each round.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-propose-timeout-delta-override = {{ .Consensus.UnsafeProposeTimeoutDeltaOverride }}

# This field provides an unsafe override of the Vote timeout consensus parameter.
# This field configures how long the consensus engine will wait after
# receiving the configured voting threshold in a round.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-vote-timeout-override = {{ .Consensus.UnsafeVoteTimeoutOverride }}

# This field provides an unsafe override of the VoteDelta timeout consensus parameter.
# This field configures how much the vote timeout increases with each round.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-vote-timeout-delta-override = {{ .Consensus.UnsafeVoteTimeoutDeltaOverride }}

#######################################################
###   Transaction Indexer Configuration Options     ###
#######################################################
[tx-index]

# The backend database list to back the indexer.
# An empty list or a list containing "null" disables indexing.
#
# The application will set which txs to index. In some cases a node operator will be able
# to decide which txs to index based on configuration set in the application.
#
# Options:
#   1) "null" (default) - no indexer services.
#   2) "kv" - a simple indexer backed by key-value storage (see DBBackend)
# When "kv" is chosen "tx.height" and "tx.hash" will always be indexed.
indexer = [{{ range $i, $e := .TxIndex.Indexer }}{{if $i}}, {{end}}{{ printf "%q" $e}}{{end}}]


#######################################################
###       Instrumentation Configuration Options     ###
#######################################################
[instrumentation]

# When true, Prometheus metrics are served under /metrics on
# PrometheusListenAddr.
# Check out the documentation for the list of available metrics.
prometheus = {{ .Instrumentation.Prometheus }}

# Address to listen for Prometheus collector(s) connections
prometheus-listen-addr = "{{ .Instrumentation.PrometheusListenAddr }}"

# Maximum number of simultaneous connections.
# If you want to accept a larger number than the default, make sure
# you increase your OS limits.
# 0 - unlimited.
max-open-connections = {{ .Instrumentation.MaxOpenConnections }}

# Instrumentation namespace
namespace = "{{ .Instrumentation.Namespace }}"

#######################################################
###      Witness Trust Anchor Configuration         ###
#######################################################
[witness-trust-anchor]

# Optional height and 32-byte header hash (hex) of a trusted block.
# Block sync omits the witnesses of the blocks up to and including this height.
# The node stops if the block committed at this height, or already held, has
# another header hash; the error tells what to do.
# Leave both fields unset (the default) to validate every witness.
# Releases ship no anchor. Until the anchor block is applied, block sync does not
# hand over to consensus. Working name: the section and keys may change before
# release.
{{- with or .WitnessTrustAnchor DefaultWitnessTrustAnchor }}
height = {{ .Height }}
hash = "{{ .Hash }}"
{{- end }}
`

/****** these are for test settings ***********/

func ResetTestRoot(dir, testName string) (*Config, error) {
	return ResetTestRootWithChainID(dir, testName, factory.DefaultTestChainID)
}

func ResetTestRootWithChainID(dir, testName string, chainID string) (*Config, error) {
	// create a unique, concurrency-safe test directory under os.TempDir()
	rootDir, err := os.MkdirTemp(dir, fmt.Sprintf("%s-%s_", chainID, testName))
	if err != nil {
		return nil, err
	}
	// ensure config and data subdirs are created
	if err := tmos.EnsureDir(filepath.Join(rootDir, defaultConfigDir), defaultDirPerm); err != nil {
		return nil, err
	}
	if err := tmos.EnsureDir(filepath.Join(rootDir, defaultDataDir), defaultDirPerm); err != nil {
		return nil, err
	}

	conf := DefaultConfig()
	genesisFilePath := filepath.Join(rootDir, conf.Genesis)
	privKeyFilePath := filepath.Join(rootDir, conf.PrivValidator.Key)
	privStateFilePath := filepath.Join(rootDir, conf.PrivValidator.State)

	// Write default config file if missing.
	if err := writeDefaultConfigFileIfNone(rootDir); err != nil {
		return nil, err
	}

	if !tmos.FileExists(genesisFilePath) {
		if chainID == "" {
			chainID = "tendermint_test"
		}
		testGenesis := fmt.Sprintf(testGenesisFmt, chainID)
		if err := writeFile(genesisFilePath, []byte(testGenesis), 0644); err != nil {
			return nil, err
		}
	}
	// we always overwrite the priv val
	if err := writeFile(privKeyFilePath, []byte(testPrivValidatorKey), 0644); err != nil {
		return nil, err
	}
	if err := writeFile(privStateFilePath, []byte(testPrivValidatorState), 0644); err != nil {
		return nil, err
	}

	config := TestConfig().SetRoot(rootDir)
	// Label names may contain ASCII letters, numbers, as well as underscores.
	metricChainID := regexp.MustCompile(`[^a-zA-Z0-9_]+`).ReplaceAllString(chainID, "_")
	config.Instrumentation.Namespace = fmt.Sprintf("%s_%s_%s", testName, metricChainID, tmrand.Str(16))
	return config, nil
}

func writeFile(filePath string, contents []byte, mode os.FileMode) error {
	if err := os.WriteFile(filePath, contents, mode); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	return nil
}

const testGenesisFmt = `{
  "genesis_time": "2018-10-10T08:20:13.695Z",
  "chain_id": "%s",
  "initial_height": "1",
  "initial_core_chain_locked_height": 1,
	"consensus_params": {
		"block": {
			"max_bytes": "22020096",
			"max_gas": "-1",
			"time_iota_ms": "10"
		},
		"synchrony": {
			"message_delay": "500000123",
			"precision": "10000456"
		},
		"timeout": {
			"propose": "30000000",
			"propose_delta": "50000",
			"vote": "30000000",
			"vote_delta": "50000"
		},
		"evidence": {
			"max_age_num_blocks": "100000",
			"max_age_duration": "172800000000000",
			"max_bytes": "1048576"
		},
		"validator": {
			"pub_key_types": [
				"bls12381"
			]
		},
		"version": {}
	},
  "validators": [
    {
      "pub_key": {
        "type": "tendermint/PubKeyBLS12381",
        "value":"rK8dtUyUYi5wCgjEFL2t8AKRfhbVnCu2C3cchusRyWfkapjRX6Wc2FL5fvJkahq6"
      },
      "power": 100,
      "name": "",
      "pro_tx_hash": "51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
    }
  ],
  "validator_quorum_hash": "28405D978AE15B97876411212E3ABD66515A285D901ACE06758DC1012030DA07",
  "validator_quorum_threshold_public_key": {
    "type": "tendermint/PubKeyBLS12381",
	"value": "rK8dtUyUYi5wCgjEFL2t8AKRfhbVnCu2C3cchusRyWfkapjRX6Wc2FL5fvJkahq6"
  },
  "validator_quorum_type":100,
  "app_hash": ""
}`

var testPrivValidatorKey = `{
	"private_keys" : {
		"28405D978AE15B97876411212E3ABD66515A285D901ACE06758DC1012030DA07" : {
		  "pub_key": {
			"type": "tendermint/PubKeyBLS12381",
			"value": "rK8dtUyUYi5wCgjEFL2t8AKRfhbVnCu2C3cchusRyWfkapjRX6Wc2FL5fvJkahq6"
		  },
		  "priv_key": {
			"type": "tendermint/PrivKeyBLS12381",
			"value": "Oq97Zo3vcR/rpVC/ain9UaqK38CL1+1utuJ9svs+PHA="
		  },
		  "threshold_public_key": {
			"type": "tendermint/PubKeyBLS12381",
			"value": "rK8dtUyUYi5wCgjEFL2t8AKRfhbVnCu2C3cchusRyWfkapjRX6Wc2FL5fvJkahq6"
		  }
		}
    },
  "update_heights":{},
  "first_height_of_quorums":{},
  "pro_tx_hash": "51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
}`

const testPrivValidatorState = `{
  "height": "0",
  "round": 0,
  "step": 0
}`
