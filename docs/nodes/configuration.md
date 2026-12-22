---
order: 3
---

# Configuration

Tenderdash Core can be configured via a TOML file in
`$TMHOME/config/config.toml`. Some of these parameters can be overridden by
command-line flags. For most users, the options in the `##### main base configuration options #####` are intended to be modified while config options
further below are intended for advance power users.

## Private validator migration

Tenderdash v3 validators support the file PV and the Dash Core signer. Configure
`[priv-validator] core-rpc-host` for Dash Core; validators leave it empty to use
the file PV. Full nodes still require `core-rpc-host` for light-client verification.
The socket and gRPC remote signer and `--priv-validator-laddr` flag are removed.
A non-empty `[priv-validator] laddr` stops startup with a migration error, even
when `core-rpc-host` is set. Remove it after selecting a supported signer.
An empty `laddr` and the obsolete `client-certificate-file`, `client-key-file`,
and `root-ca-file` keys are ignored and can be deleted.

## Options

The default configuration file create by `tenderdash init` has all
the parameters set with their default values. It will look something
like the file below, however, double check by inspecting the
`config.toml` created with your version of `tenderdash` installed:

```toml
# This is a TOML config file.
# For more information, see https://github.com/toml-lang/toml

# NOTE: Any path below can be absolute (e.g. "/var/myawesomeapp/data") or
# relative to the home directory (e.g. "data"). The home directory is
# "$HOME/.tenderdash" by default, but could be changed via $TMHOME env variable
# or --home cmd flag.

#######################################################################
###                   Main Base Config Options                      ###
#######################################################################

# TCP or UNIX socket address of the ABCI application,
# or the name of an ABCI application compiled in with the Tenderdash binary
proxy-app = "tcp://127.0.0.1:26658"

# A custom human readable name for this node
moniker = "sidewinder"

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
mode = "validator"

# Database backend: goleveldb 
# * goleveldb (github.com/syndtr/goleveldb - most popular implementation)
#   - pure go
#   - stable
db-backend = "goleveldb"

# Database directory
db-dir = "data"

# Output level for logging, including package level options
log-level = "info"

# Output format: 'plain' (colored text) or 'json'
log-format = "plain"

##### additional base config options #####

# Path to the JSON file containing the initial validator set and other meta data
genesis-file = "config/genesis.json"

# Path to the JSON file containing the private key to use for node authentication in the p2p protocol
node-key-file = "config/node_key.json"

# Mechanism to connect to the ABCI application: socket | grpc
abci = "socket"

# If true, query the ABCI app on connecting to a new peer
# so the app can decide if we should keep the connection or not
filter-peers = false

# If set to positive duration, deadlock detection is enabled and set to the given time.
# Use 0 to disable.
# Default: 0
deadlock-detection = "0s"

# If true, block store and state store writes return before they have reached
# the disk. This exists to take the cost of fsync out of a block sync benchmark
# and nothing else. Never enable it on a node whose data matters: a power loss
# can leave the stores behind the application, and the node will refuse to start.
# Default: false
unsafe-no-fsync = false

# If true, the node deletes the witness sidecars of blocks below its effective
# window: the latest blocks that the consensus parameter
# block.witness_retention requires every node to keep, or the latest
# sidecar-retention blocks if that is more. Blocks are never deleted by this
# setting. If false, the node keeps every sidecar it holds.
# Default: false
sidecar-pruning = false

# Number of the latest blocks whose sidecars a node with sidecar-pruning keeps,
# beyond the consensus minimum. 0 keeps only the minimum.
# Default: 0
sidecar-retention = 0


#######################################################
###       Priv Validator Configuration              ###
#######################################################
[priv-validator]

# Path to the JSON file containing the private key to use as a validator in the consensus protocol
key-file = "config/priv_validator_key.json"

# Path to the JSON file containing the last sign state of a validator
state-file = "data/priv_validator_state.json"

# Dash Core RPC endpoint; validators can leave empty to use the file PV
core-rpc-host = ""
core-rpc-username = "rpcuser"
core-rpc-password = "rpcpassword"

#######################################################################
###                 Advanced Configuration Options                  ###
#######################################################################

#######################################################
###       RPC Server Configuration Options          ###
#######################################################
[rpc]

# TCP or UNIX socket address for the RPC server to listen on
laddr = "tcp://127.0.0.1:26657"

# A list of origins a cross-domain request can be executed from
# Default value '[]' disables cors support
# Use '["*"]' to allow any origin
cors-allowed-origins = []

# This list also permits browser WebSocket origins for `tenderdash light <chainID>`.
# An empty list rejects all requests carrying Origin, including same-host requests.
# Clients without Origin remain supported. Add explicit browser origins as needed;
# wildcard matching follows RPC CORS rules, and ["*"] explicitly allows any origin.

# A list of methods the client is allowed to use with cross-domain requests
cors-allowed-methods = ["HEAD", "GET", "POST", ]

# A list of non simple headers the client is allowed to use with cross-domain requests
cors-allowed-headers = ["Origin", "Accept", "Content-Type", "X-Requested-With", "X-Server-Time", ]

# Activate unsafe RPC commands like /dial-seeds and /unsafe-flush-mempool
unsafe = false

# Maximum number of simultaneous connections (including WebSocket).
# If you want to accept a larger number than the default, make sure
# you increase your OS limits.
# 0 - unlimited.
# Should be < {ulimit -Sn} - {MaxNumInboundPeers} - {MaxNumOutboundPeers} - {N of wal, db and other open files}
# 1024 - 40 - 10 - 50 = 924 = ~900
max-open-connections = 900

# Maximum number of unique clientIDs that can /subscribe
# If you're using /broadcast_tx_commit, set to the estimated maximum number
# of broadcast_tx_commit calls per block.
max-subscription-clients = 100

# Maximum number of unique queries a given client can /subscribe to
# If you're using a Local RPC client and /broadcast_tx_commit, set this
# to the estimated maximum number of broadcast_tx_commit calls per block.
max-subscriptions-per-client = 5

# If true, disable the websocket interface to the RPC service.  This has
# the effect of disabling the /subscribe, /unsubscribe, and /unsubscribe_all
# methods for event subscription.
#
# Event log settings; check support in your Tenderdash release.
experimental-disable-websocket = false

# The time window size for the event log. All events up to this long before
# the latest (up to EventLogMaxItems) will be available for subscribers to
# fetch via the /events method.  If 0 (the default) the event log and the
# /events RPC method are disabled.
event-log-window-size = "0s"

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
event-log-max-items = 0

# How long to wait for a tx to be committed during /broadcast_tx_commit.
# WARNING: Using a value larger than 10s will result in increasing the
# global HTTP write timeout, which applies to all connections and endpoints.
# See https://github.com/tendermint/tendermint/issues/3435
timeout-broadcast-tx-commit = "10s"

# Maximum size of request body, in bytes
max-body-bytes = 1000000

# Maximum size of request header, in bytes
max-header-bytes = 1048576

# The path to a file containing certificate that is used to create the HTTPS server.
# Might be either absolute path or path related to Tenderdash's config directory.
# If the certificate is signed by a certificate authority,
# the certFile should be the concatenation of the server's certificate, any intermediates,
# and the CA's certificate.
# NOTE: both tls-cert-file and tls-key-file must be present for Tenderdash to create HTTPS server.
# Otherwise, HTTP server is run.
tls-cert-file = ""

# The path to a file containing matching private key that is used to create the HTTPS server.
# Might be either absolute path or path related to Tenderdash's config directory.
# NOTE: both tls-cert-file and tls-key-file must be present for Tenderdash to create HTTPS server.
# Otherwise, HTTP server is run.
tls-key-file = ""

# pprof listen address (https://golang.org/pkg/net/http/pprof)
pprof-laddr = ""

#######################################################
###           P2P Configuration Options             ###
#######################################################
[p2p]

# Select the p2p internal queue.
# Options are: "fifo" and "priority",
# with the default being "priority".
queue-type = "priority"

# Address to listen for incoming connections
laddr = "tcp://0.0.0.0:26656"

# Address to advertise to peers for them to dial
# If empty, will use the same port as the laddr,
# and will introspect on the listener or use UPnP
# to figure out the address. ip and port are required
# example: 159.89.10.97:26656
external-address = ""

# Comma separated list of seed nodes to connect to
# We only use these if we can’t connect to peers in the addrbook
# NOTE: not used by the new PEX reactor. Please use BootstrapPeers instead.
# TODO: Remove once p2p refactor is complete
# ref: https:#github.com/tendermint/tendermint/issues/5670
seeds = ""

# Comma separated list of peers to be added to the peer store
# on startup. Either BootstrapPeers or PersistentPeers are
# needed for peer discovery
bootstrap-peers = ""

# Comma separated list of nodes to keep persistent connections to
persistent-peers = ""

# Comma-separated archive nodes in the format of persistent-peers.
# Block sync tries ordinary peers first. If none holds a required witness
# sidecar, it can dial one archive node within the normal connection limits.
# It releases that connection when the gap closes or block sync ends.
# Nodes also listed in bootstrap-peers or persistent-peers keep those roles.
# Block sync dials only the remaining archive nodes on demand.
witness-archive-peers = ""

# UPNP port forwarding
upnp = false

# Maximum number of connections (inbound and outbound).
max-connections = 64

# Rate limits the number of incoming connection attempts per IP address.
max-incoming-connection-attempts = 100

# Set true to enable the peer-exchange reactor
pex = true

# Comma separated list of peer IDs to keep private (will not be gossiped to other peers)
# Warning: IPs will be exposed at /net_info, for more information https://github.com/tendermint/tendermint/issues/3055
private-peer-ids = ""

# Toggle to disable guard against peers connecting from the same ip.
allow-duplicate-ip = false

# Peer connection configuration.
handshake-timeout = "20s"
dial-timeout = "3s"

# Time to wait before flushing messages out on the connection
# TODO: Remove once MConnConnection is removed.
flush-throttle-timeout = "100ms"

# Maximum size of a message packet payload, in bytes; must be greater than 0
# TODO: Remove once MConnConnection is removed.
max-packet-msg-payload-size = 1400

# Rate at which packets can be sent, in bytes/second
# TODO: Remove once MConnConnection is removed.
send-rate = 5120000

# Rate at which packets can be received, in bytes/second
# TODO: Remove once MConnConnection is removed.
recv-rate = 5120000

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
recv-budget-bytes = 536870912


#######################################################
###          Mempool Configuration Option          ###
#######################################################
[mempool]

recheck = true
broadcast = true

# Maximum number of transactions in the mempool
size = 5000

# Limit the total size of all txs in the mempool.
# This only accounts for raw transactions (e.g. given 1MB transactions and
# max-txs-bytes=5MB, mempool will only accept 5 transactions).
max-txs-bytes = 1073741824

# Size of the cache (used to filter transactions we saw earlier) in transactions
cache-size = 10000

# Size of the cache of committed transactions, in transactions. Resubmitting a
# transaction in this cache over RPC returns the error TxAlreadyCommitted
# (code -32006) with the commit height; peers' copies are dropped.
# 0 disables the cache.
committed-cache-size = 10000

# Do not remove invalid transactions from the cache (default: false)
# Set to true if it's not possible for any invalid transaction to become valid
# again in the future.
# When true, resubmitting a rejected transaction over RPC returns the CheckTx
# result that rejected it, as long as it stays in the cache.
keep-invalid-txs-in-cache = false

# Maximum size of a single transaction, together with its witness.
# NOTE: the max size of a tx transmitted over the network is {max-tx-bytes}.
max-tx-bytes = 1048576

# Maximum size of a batch of transactions to send to a peer
# Including space needed by encoding (one varint per transaction).
# XXX: Unused due to https://github.com/tendermint/tendermint/issues/5796
max-batch-bytes = 0

# ttl-duration, if non-zero, defines the maximum amount of time a transaction
# can exist for in the mempool.
#
# Note, if ttl-num-blocks is also defined, a transaction will be removed if it
# has existed in the mempool at least ttl-num-blocks number of blocks or if it's
# insertion time into the mempool is beyond ttl-duration.
ttl-duration = "0s"

# ttl-num-blocks, if non-zero, defines the maximum number of blocks a transaction
# can exist for in the mempool.
#
# Note, if ttl-duration is also defined, a transaction will be removed if it
# has existed in the mempool at least ttl-num-blocks number of blocks or if
# it's insertion time into the mempool is beyond ttl-duration.
ttl-num-blocks = 0

#######################################################
###         State Sync Configuration Options        ###
#######################################################
[statesync]
# State sync rapidly bootstraps a new node by discovering, fetching, and restoring a state machine
# snapshot from peers instead of fetching and replaying historical blocks. Requires some peers in
# the network to take and serve state machine snapshots. State sync is not attempted if the node
# has any local state (LastBlockHeight > 0). The node will have a truncated block history,
# starting from the height of the snapshot.
enable = false

# State sync uses light client verification to verify state. This can be done either through the
# P2P layer or RPC layer. Set this to true to use the P2P layer. If false (default), RPC layer
# will be used.
use-p2p = false

# If using RPC, at least two addresses need to be provided. They should be compatible with net.Dial,
# for example: "host.example.com:2125"
rpc-servers = ""

# Time to spend discovering snapshots before initiating a restore.
discovery-time = "15s"

# Number of completed snapshot discovery sweeps. When retries are exhausted, the node will
# fall back to the regular block sync. Set to 0 to retry
# indefinitely, never falling back to block sync. Default is 3.
# Note that in pessimistic case, it will take at least (discovery-time * retries) before
# falling back to block sync. Each sweep visits at most 1,024 peers in batches of 16;
# each batch takes one discovery interval. New peer arrivals do not extend a sweep.
retries = 3

# Temporary directory for state sync snapshot chunks, defaults to os.TempDir().
# The synchronizer will create a new, randomly named directory within this directory
# and remove it when the sync is complete.
temp-dir = ""

# The timeout duration before re-requesting a chunk, possibly from a different
# peer (default: 15 seconds).
chunk-request-timeout = "15s"

# The number of concurrent chunk and block fetchers to run (default: 4).
fetchers = "4"

#######################################################
###         Consensus Configuration Options         ###
#######################################################
[consensus]

wal-file = "data/cs.wal/wal"

# Legacy compatibility setting; currently unused by consensus.
# This does not provide double-sign protection. Preserve the signer's state
# and never run two active signers with the same consensus identity.
double-sign-check-height = 0

# EmptyBlocks mode and possible interval between empty blocks
create-empty-blocks = true
create-empty-blocks-interval = "0s"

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
peer-gossip-sleep-duration = "100ms"
peer-query-maj23-sleep-duration = "2s"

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
# unsafe-propose-timeout-override = 0s

# This field provides an unsafe override of the ProposeDelta timeout consensus parameter.
# This field configures how much the propose timeout increases with each round.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-propose-timeout-delta-override = 0s

# This field provides an unsafe override of the Vote timeout consensus parameter.
# This field configures how long the consensus engine will wait after
# receiving the configured voting threshold in a round.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-vote-timeout-override = 0s

# This field provides an unsafe override of the VoteDelta timeout consensus parameter.
# This field configures how much the vote timeout increases with each round.
# If this field is set to a value greater than 0, it will take effect.
# unsafe-vote-timeout-delta-override = 0s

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
#   2) "kv" - an indexer backed by key-value storage (see DBBackend).
# When "kv" is chosen "tx.height" and "tx.hash" will always be indexed.
indexer = ["kv"]


#######################################################
###       Instrumentation Configuration Options     ###
#######################################################
[instrumentation]

# When true, Prometheus metrics are served under /metrics on
# PrometheusListenAddr.
# Check out the documentation for the list of available metrics.
prometheus = false

# Address to listen for Prometheus collector(s) connections
prometheus-listen-addr = ":26660"

# Maximum number of simultaneous connections.
# If you want to accept a larger number than the default, make sure
# you increase your OS limits.
# 0 - unlimited.
max-open-connections = 3

# Instrumentation namespace
namespace = "tendermint"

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
height = 0
hash = ""
```

## Empty blocks

`create-empty-blocks = false` makes round 0 wait for transactions above the
initial height. A positive `create-empty-blocks-interval` starts a proposal after
that interval even without transactions. Later rounds do not wait for
transactions, except on a chain with consensus version 2, where a round entered
because the validators skipped a silent proposer's waiting round may wait too,
unless the node holds a locked or valid block, the mempool has already reported
transactions at this height, a polka exists at the height, or a prevote of that
round was recorded; its interval counts from the start of the height. See
[Proposer liveness and round skipping](../../spec/consensus/consensus-proposer-liveness.md).

The application can bypass that wait for the next height by setting
`ResponseFinalizeBlock.propose_next_block_immediately`. The hint is local,
consumed once and not persisted across restarts. There is no commit timeout
before the next height starts.

Tenderdash uses same-block execution: block H's `AppHash` describes the state
after executing H. An application hash change does not require an additional
"proof block" at H+1.

See the canonical [empty-block rules](../../spec/consensus/consensus-alternative-flows.md#mempool-and-empty-blocks),
[execution order](../../spec/consensus/consensus-happy-path.md#9-commit-and-apply)
and [timeout parameters](../../spec/consensus/consensus.md#timeouts-and-consensus-parameters).

## Witness trust anchor

The `[witness-trust-anchor]` section is an optional operator shortcut for
block sync on a chain that uses segregated witnesses. Set `height` and the
header `hash` (32 bytes in hex) of a block you trust. No anchor is set by
default, and none is shipped. The section and key names may change before
release.

The environment variables `TM_WITNESS_TRUST_ANCHOR_HEIGHT` and
`TM_WITNESS_TRUST_ANCHOR_HASH` override the section, and work with a
`config.toml` that does not have it. Write the height in decimal digits without
leading zeros.

Take both values from a source you trust, such as a node you operate, and check
them before you start: a syncing node compares the hash only once it reaches the
anchor's height, and a mistyped anchor also stops a healthy node that is already
past it.

The anchor height must be at least the chain's initial height. If it is lower,
the node reports both heights and stops before block sync. Correct the anchor
or remove the section before restarting.

With an anchor above its last applied height, block sync:

- verifies every block as it does without an anchor: the quorum's commit for the
  complete block ID, and the link to the previous block;
- skips the sidecars of the blocks up to and including the anchor's height, and
  records the witness status `omitted` for those with a witness commitment;
- compares, at the anchor's height, the header hash of the verified block with
  `hash`;
- does not hand over to consensus until it has applied the anchor's block, so a
  validator does not join consensus before that.

Blocks above the anchor, and every block consensus processes, are validated with
their witnesses.

A node synced with an anchor never holds the sidecars it omitted, so it cannot
serve them and is not an archive node.

Until it has applied the anchor's block, the node logs every 10 seconds that
`block sync does not hand over to consensus`. This is an error once blocks stop
arriving, and while the anchor's height is above the highest height peers
report: `no peer has reached the witness trust anchor height`, with both heights.
Such an anchor keeps the node in block sync, with witnesses omitted, until the
network reaches it.

If the hashes differ there, the node stops with `witness trust anchor mismatch`,
naming both, before it applies the block. After every restart it stops again
once it has fetched that block. The witnesses of the blocks below may not have
been validated. First check the configured height and hash against a trusted
source, and correct them if they are wrong. Then wipe the node's data, the
application's included, and resync.

A node already at or above the anchor's height omits nothing more. It compares
`hash` with the header hash it holds at that height when block sync starts, and
if they differ it stops with `witness trust anchor mismatch` on every start.
Check the configured height and hash against a trusted source, correct the anchor
or remove it if it is wrong, and restart the node. A node stopped right after
state sync, before it applied a block, may still fail to start, for example if it
stored no header, and then has to be wiped. If the anchor is right, the
node holds another chain. A node that no longer holds that header, for example
after pruning, ignores the anchor. See `spec/core/segregated-witness.md`
("Block sync", added by #1673).

## P2P settings

This section will cover settings within the p2p section of the `config.toml`.

- `external-address` = is the address that will be advertised for other nodes to use. We recommend setting this field with your public IP and p2p port.
    - > We recommend setting an external address. When used in a private network, Tenderdash Core currently doesn't advertise the node's public address. There is active and ongoing work to improve the P2P system, but this is a helpful workaround for now.
- `persistent-peers` = is a list of comma separated peers that you will always want to be connected to. If you're already connected to the maximum number of peers, persistent peers will not be added.
- `witness-archive-peers` lists fallback nodes that retain every sidecar from the chain's initial height. Use the same address format as `persistent-peers`. The list is empty by default. Block sync tries ordinary peers first. When no connected peer holds the sidecar of a verified block, it can dial one archive node on demand. This uses a normal connection slot. Block sync releases that connection when it no longer needs the archive or when sync stops.
    - Nodes also listed in `bootstrap-peers` or `persistent-peers` keep those roles. They still serve as fallback sources for sidecars when connected. Block sync dials only the remaining archive nodes on demand.
- `pex` = turns the peer exchange reactor on or off. Validator node will want the `pex` turned off so it would not begin gossiping to unknown peers on the network. PeX can also be turned off for statically configured networks with fixed network connectivity. For full nodes on open, dynamic networks, it should be turned on.
- `allowlist-only` = if true, only peers from `persistent-peers`, `bootstrap-peers` and `witness-archive-peers` are allowed to connect (inbound and outbound). Startup requires at least one entry in `persistent-peers` or `bootstrap-peers` for peer discovery.
- `private-peer-ids` = is a comma-separated list of node ids that will _not_ be exposed to other peers (i.e., you will not tell other peers about the ids in this list). This can be filled with a validator's node id.

The P2P configuration includes parameters for the router and legacy networking
implementations. Check the configuration generated by your installed version.

We will cover the new and deprecated parameters below.

### New Parameters

There are three new parameters.

- `queue-type` = sets the type of queue the p2p layer uses: `fifo` or `priority`. The default is `priority`. The deprecated `simple-priority` is treated as `priority` and logs a warning at startup.
- `bootstrap-peers` = is a list of comma seperated peers which will be used to bootstrap the address book.
- `max-connections` = is the max amount of allowed inbound and outbound connections.

### Deprecated Parameters

> These legacy settings differ from the router settings above. Use the settings
> supported by the networking implementation in your Tenderdash release.

- `max-num-inbound-peers` = is the maximum number of peers you will accept inbound connections from at one time (where they dial your address and initiate the connection). _This was replaced by `max-connections`_
- `max-num-outbound-peers` = is the maximum number of peers you will initiate outbound connects to at one time (where you dial their address and initiate the connection)._This was replaced by `max-connections`_
- `unconditional-peer-ids` = is similar to `persistent-peers` except that these peers will be connected to even if you are already connected to the maximum number of peers. This can be a validator node ID on your sentry node. _Deprecated_
- `seeds` = is a list of comma separated seed nodes that you will connect upon a start and ask for peers. A seed node is a node that does not participate in consensus but only helps propagate peers to nodes in the networks _Deprecated, replaced by bootstrap peers_

## Indexing Settings

Operators can configure indexing via the `[tx-index]` section. The `indexer`
field takes a series of supported indexers. If `null` is included, indexing will
be turned off. All configured indexer names must still be supported.

### Supported Indexers

#### KV

The `kv` indexer type is an embedded key-value store supported by the main
underlying Tenderdash database. Using the `kv` indexer type allows you to query
for block and transaction events directly against Tenderdash's RPC. However, the
query syntax is limited to the supported event-query operators.

#### Removed PostgreSQL indexer

The `psql` event indexer is no longer supported. Selecting it, including alongside
`kv` or `null`, returns a configuration error. Choose `indexer = ["kv"]` for local
indexing and RPC searches, or `["null"]` to disable indexing. The obsolete
`psql-conn` key is ignored, so existing Dashmate configurations with an empty
value remain compatible.

Existing PostgreSQL data is not deleted or migrated, and SQL consumers no longer
receive new events. To populate KV indexes, explicitly run `tenderdash
reindex-event` against the retained local blocks and results after selecting `kv`.
Pruned history cannot be reconstructed by this command.

## Unsafe Consensus Timeout Overrides

Tenderdash provides a set of unsafe overrides for the consensus timing
parameters. They are a safety measure for unusual timing issues, letting an
operator override the timings for a single node. Because they make one node
disagree with the rest of the network about timing, they are unsafe and are
not intended for normal operation.

- `unsafe-propose-timeout-override`: How long the Tenderdash consensus engine
  will wait for a proposal block before prevoting nil.
- `unsafe-propose-timeout-delta-override`: How much the propose timeout
  increases with each round.
- `unsafe-vote-timeout-override`: How long the consensus engine will wait after
  receiving the configured voting threshold in a round.
- `unsafe-vote-timeout-delta-override`: How much the vote timeout increases with
  each round.
