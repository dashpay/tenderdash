# Upgrading Tenderdash

This guide provides instructions for upgrading to specific versions of Tenderdash.

## Unreleased

### RPC: `broadcast_tx*` now returns errors when the mempool drops an accepted transaction

Previously the mempool reported a dropped transaction as accepted:
`broadcast_tx` and `broadcast_tx_sync` answered `code 0`, and
`broadcast_tx_commit` waited for a commit that never came, even when the
mempool discarded the transaction because another transaction from the same
sender was already pending or because the mempool was full with no
lower-priority victims to evict. A duplicate-sender drop also left the
discarded hash in the seen cache.

- `broadcast_tx`, `broadcast_tx_sync`, and `broadcast_tx_commit` now return a
  JSON-RPC error instead of reporting acceptance when the mempool does not
  admit the transaction:
  - `-32010` (`Tx from the same sender already exists in mempool`) when another
    transaction with the same non-empty sender is already pending. The
    discarded transaction is removed from its cache generation so resubmission
    can succeed once the pending transaction leaves the mempool.
  - `-32002` (`Mempool is full`) when the mempool is full and cannot evict
    enough lower-priority transactions.

**Mixed-version behavior (`rs-dapi` releases without the `-32010` / `-32002`
mappings):** Pairing this Tenderdash release with `rs-dapi` releases without
the `-32010` / `-32002` mappings causes `-32010` to surface as gRPC `Internal`
and `-32002` to surface as `ResourceExhausted` without a `ratelimit-reset`
header; both can trigger `rs-dapi-client`'s retry and ban policy (or evict
the address from rotation when banning is disabled), depending on client
settings.

### BREAKING: ABCI version is 2.0.0

`version.ABCISemVer`, sent as `RequestInfo.abci_version`, is `2.0.0` (`1.5.0` in
v2.0.0), because the application version leaves the consensus parameters and
`RequestPrepareProposal.version.app` changes meaning (see the next section).

- Applications that check the version with a SemVer caret rule, such as
  `check_version` in `rs-tenderdash-abci`, refuse this release at the `Info`
  handshake when built against ABCI 1.x. Rebuild them against ABCI 2.0; they then
  refuse older Tenderdash releases, so upgrade both together.
- Dash Platform (Drive) needs dashpay/platform#7087 and, in addition, its
  `rs-tenderdash-abci` dependency moved to a release built against ABCI 2.0; the
  revision pinned in that pull request is built against ABCI 1.5.0.
- Tenderdash does not compare ABCI versions. Applications that do not check
  `abci_version` still connect, but must handle the changes below.

### BREAKING: consensus parameters no longer carry an application version

`ConsensusParams.version.app_version` (protobuf field 1 of `VersionParams`) is
removed and reserved; `types.VersionParams.AppVersion` is gone.

- Applications must stop setting it. Older applications that still send it are
  not rejected: protobuf decoding drops the field.
- Node state preserves only the previous committed block's `Header.Version.App`
  (`0` before the first commit; handshake `ResponseInfo.app_version` is never
  stored in state, and legacy height-0 stores carrying it are cleared on load).
  `RequestPrepareProposal.version.app` conveys that previous committed block's
  `Header.Version.App` (`0` when there is no previous block). `Header.Version.App`
  for the proposed block comes only from `ResponsePrepareProposal.app_version`,
  which must be nonzero.
- Exception after an upgrade from 2.x: until the node applies its first block,
  `RequestPrepareProposal.version.app` can hold the version that 2.x stored,
  which can differ from the last block's version, for example after state sync or
  a version change. Do not derive `ResponsePrepareProposal.app_version` from it.
- `NodeInfo.protocol_version.app` (`/status` `node_info`) is the
  `ResponseInfo.app_version` returned at the startup handshake, also after a
  restart, which for Dash Platform is the version it wants to run, not the one
  in force. The application version in force is `sync_info.latest_app_version`
  in `/status`, the header version of the latest block. Seed nodes report 0.
- `RequestInitChain` carries no application version. The application must
  determine its initial protocol version itself, for example per network or
  from the genesis `app_state`. The Drive version deployed together with this
  release must do so.
- Genesis files containing `consensus_params.version.app_version` still load;
  the value is ignored.
- `/consensus_params`, `/genesis` and `/block_results` no longer report it.

This release supports `CONSENSUS_VERSION_3` (`types.MaxConsensusVersion = 3`).

- **Activation and full snapshots.** Upgrades from below 3 to 3 or later
  (including `ResponseInitChain.consensus_params`) and all full version 3
  snapshots require all seven parameter groups, every duration and an explicit
  `validator.voting_power_threshold` (`0` for the quorum default, positive to
  override). Set `evidence.max_age_duration`, `timeout.proposer_heartbeat`
  and `timeout.proposer_silence` above 0. Version 3 genesis also requires
  both positive proposer timeouts.
- **Witness limits.** Version 3 genesis, activating updates and the merged
  version 3 InitChain result require positive `block.max_witness_bytes` and
  `block.witness_retention`.
- **After activation.** Partial block updates may omit the voting threshold.
  Setting `block.max_witness_bytes` to 0 disables witnesses. Later full
  snapshots may set both witness limits to 0.

### BREAKING: genesis parameters are merged over the defaults

When a genesis file states only some of `consensus_params`, the rest is filled
in by these rules, at every consensus version:

- A parameter group that is omitted or `null` takes its default. A file without
  the `abci` group now enables `recheck_tx`; to keep the previous behavior, set
  `consensus_params.abci.recheck_tx` to `false`.
- A stated `block`, `evidence`, `version` or `abci` group replaces its default:
  a field that it omits is zero. The same applies to `validator.pub_key_types`.
- An omitted `synchrony` or `timeout` duration keeps its default, also inside a
  stated group. A `synchrony` or `timeout` group whose values are all zero is
  refused instead of being replaced by the defaults.

The merged values apply when a chain starts and when a node syncs from genesis; a
node that already has blocks keeps its stored parameters. The genesis file is
still validated at every start, so check it before upgrading: a node whose file
is refused does not start. In Go, `ConsensusParams.Complete` is removed.

### BREAKING: consensus parameter updates cannot lower the consensus version

Tenderdash refuses a consensus parameter update, including
`ResponseInitChain.consensus_params`, whose result has a lower
`version.consensus_version` than the parameters it updates. Protobuf cannot
tell an omitted enum from 0, so a present version group without
`consensus_version` lowers a non-zero version and is refused; omit the group to
keep the version.

`BlockParams.max_witness_bytes` and `witness_retention` (protobuf fields 4 and
5; genesis JSON `consensus_params.block.max_witness_bytes` and
`witness_retention`) must be non-negative. Both must be 0 before version 3.
`max_witness_bytes > 0` requires `witness_retention > 0` and
`max_bytes + max_witness_bytes <= MaxBlockSizeBytes - 1 MiB`. A supplied
block group replaces both limits, `max_bytes` and `max_gas`. Omitted fields
become 0. `/consensus_params` and `/genesis` report both limits.

From consensus version 3, an update merges `timeout.proposer_heartbeat` and
`timeout.proposer_silence` one at a time, like the other durations: an omitted
one keeps its value, and an update setting either to 0 is refused. Below
version 3 an update naming either still sets the pair from the update alone,
deriving the one it omits.

A genesis at consensus version 3 or later, any explicitly supplied
`ResponseInitChain.consensus_params` update resulting in version 3 or later
(including when genesis is already at version 3), and any block update
activating version 3 must set `validator.threshold` explicitly (`0` for the
quorum default or a positive override); omitting `validator` or
`validator.threshold` cannot inherit the previous value and is refused. An
explicitly empty `ResponseInitChain.consensus_params` object is therefore
rejected, while an omitted message retains the threshold from a valid version 3
genesis. Subsequent version 3 partial block updates preserve the effective
threshold when the `validator` group or `threshold` field is omitted. Lower
consensus versions are unchanged.

### BREAKING: wire schema and `types.MaxDataBytes` for prunable signatures (similar to Bitcoin's Segregated Witness, BIP 141)

`types.MaxDataBytes` takes a fourth argument, `maxWitnessBytes`; pass
`ConsensusParams.Block.MaxWitnessBytes` (0 keeps today's result).

The protobuf schema gains the fields and messages for prunable signatures: ABCI
`RequestCheckTx.witness`, `RequestPrepareProposal.witnesses` and
`max_witness_bytes`, `TxRecord.witness`, `RequestProcessProposal.witnesses`,
`witnesses_omitted` and `witness_part_set_header`; `Block` and `Proposal`
`witness_part_set_header`, `WitnessData`, and P2P Envelope tags 34–37.
Before activation, Tenderdash sends no such tags and leaves ABCI request
witness fields unset. Those fields also stay unset on replay of pre-v3 blocks.

### BREAKING: `CONSENSUS_VERSION_3` enabled and operator upgrade notes

Activating version 3 enables full parameter commitment (`HashedParamsV2`)
and prunable signatures. Applications can identify this release by
`RequestInfo.abci_version` (`version.ABCISemVer` is `2.0.0`). `BlockProtocol`
stays 14. `P2PProtocol` is 12 for the changes to block part delivery, receive
limits and socket deadlines. Peers do not compare `P2PProtocol`,
and older releases drop the new messages.

Complete these steps before the application submits the activating update.

1. **Upgrade every validator and full node.** Older releases fail at the block
   that carries the activating update, because its `NextConsensusHash` already
   uses the version 3 rules: v2.0.0 accepts the update but computes a different
   hash, and v2.1.0-dev.1 refuses the update. Such nodes lose sync, or the chain
   halts if they hold enough voting power.
2. **Check the application's ABCI message limits.** They must fit
   `max_bytes + max_witness_bytes` and the proposer's whole
   `ResponsePrepareProposal`. Tenderdash's own limit is fixed at 100 MiB per
   message and cannot be configured.
3. **Provide archive nodes** with sufficient inbound capacity for new and
   late joiners fetching sidecars beyond peers' retention windows. An archive
   is an ordinary node that syncs from the initial height with block pruning
   disabled and `sidecar-pruning = false`.
   Peers identify archives automatically by `witness_base` in
   `StatusResponse` and `/status`. No trust anchor is shipped or required
   for activation.

The consensus `witness_retention` window bounds block pruning (`retain_height`)
regardless of local sidecar settings. Pruning a block also deletes its sidecar.

For retained blocks, `sidecar-pruning = false` (the default) keeps every received
sidecar. With `sidecar-pruning = true`, nodes may delete sidecars of applied blocks
older than both the consensus window and the local `sidecar-retention` window
(default 0). Sidecar deletion preserves the block, its hash and proofs.

### Service lifecycle

`WSRPCConnection` implementations must provide `Go(func(context.Context)) bool`
so the server owns subscription workers.

`WSClient.Stop` is safe to call repeatedly and concurrently, including after
reconnect attempts run out. During a reconnect it now blocks until the context
ends or the attempts run out, instead of returning while a reconnect could still
start workers. Dials now observe that context and fail after ten seconds, including
the one in `Start`, so a peer that never answers the handshake cannot block either
call. Once the context ends, `Stop` waits at most for a write in progress to hit
its ten-second deadline. It also joins `OnReconnect` callbacks, which must return
once the context ends, and `Send` fails once the client has shut down. Stopping the
HTTP RPC client also joins its event listener and resubscriptions.

`rpc/jsonrpc/server.Serve` and `ServeTLS` always close the listener before
returning, including when TLS setup fails. Cancellation now reaches request
contexts, rejects new requests with 503, closes active connections instead of a
one-second graceful shutdown, and returns only after every handler, including
hijacked WebSocket sessions, has finished. They no longer log a startup line;
one "RPC server stopped" line is logged on return.

A node that fails after reserving its RPC listeners, or a seed node that fails
startup, closes its databases and rejects another `Start`; construct a new node.
In the same process that panics with `duplicate metrics collector registration
attempted` for a seed, or for a node with Prometheus enabled, unless
`Instrumentation.Namespace` differs. An RPC listener bind failure stays retryable
and keeps the stores open, with no `service.Service` call to release them if you
give up. Do not call a Dash Core `RPCClient` after `Close`: requests can block
forever. Its `Close` waits at most five seconds for an in-flight request, but that
does not bound node shutdown: a reactor stuck in a Dash Core call still blocks
`Wait`, because the client has no HTTP timeout. `--shutdown-timeout` limits the
node command's wait, not `Start` or embedders.

Node shutdown keeps application connections, the event bus and the indexer on a
dependency context until reactors have been joined, then releases them and the
stores. After a node startup failure past RPC listener reservation, construct a
fresh node graph.

### RPC: resubmitting a committed transaction returns TxAlreadyCommitted

`broadcast_tx`, `broadcast_tx_sync` and `broadcast_tx_commit` answer a
transaction this node knows as committed with the new JSON-RPC error -32006,
"Tx already committed", instead of -32000, "Tx already exists in cache", or a
stored `CheckTx` rejection. The error's `data` is the commit height in decimal,
for example `"12345"`. This holds whatever result the transaction was
committed with. `broadcast_tx_async` reports no duplicates, as before.

The node knows a committed transaction from a new cache of committed
transactions, sized by `mempool.committed-cache-size` (default 10000, 0
disables it), and, with the `kv` transaction index enabled, from the index,
which keeps the answer available after the cache evicted the transaction.
Peers' copies of a cached committed transaction are dropped without `CheckTx`.
In Go, the mempool returns `types.ErrTxAlreadyCommitted`, which wraps
`types.ErrTxInCache`.

**Before you upgrade:** clients that treat -32000 as "this transaction is
already known" must also handle -32006.

### ABCI: witnesses in PrepareProposal and ProcessProposal

From version 3, `RequestPrepareProposal` carries reaped witnesses and
`max_witness_bytes`. Return a witness for every `UNMODIFIED` or `ADDED`
envelope. The response is invalid if any witness is missing or the included
witnesses together exceed `max_witness_bytes`.
`RequestProcessProposal` carries the sidecar's witnesses,
`witnesses_omitted` and `witness_part_set_header`.

The `abci/` gRPC client and server match the socket receive limit of
100 MiB (`abci/types.MaxMessageSize`). Before activation, raise custom
gRPC servers' receive limit from grpc-go's 4 MiB default to at least 100 MiB.

### RPC: witnesses in `/tx`, `/block`, `/block_witness` and `/status`

Pre-v3 indexes need no migration. `/tx` omits witness fields for pre-v3
transactions, even before activation is recorded or after block and
parameter pruning. The state store permanently records each consensus
version's first effective height in a small table.

After version 3 activates, state sync persists a separate lower bound
for locally executed heights from bootstrap onward. It survives pruning
and restarts without extending witness rules to earlier heights.

### RPC and mempool: transactions with witnesses

`broadcast_tx`, its deprecated variants and `check_tx` take an optional
`witness` parameter, which the mempool holds, checks (`RequestCheckTx.witness`)
and gossips (`Txs.witnesses`) with its transaction. Witnesses are refused until
the consensus parameters enable prunable signatures (consensus version 3 with a
positive `block.max_witness_bytes`); until then no new field is sent to the
application or to peers. Pairs refused before `CheckTx` get their own JSON-RPC
errors: -32007, "Tx malformed", for a pair that is not well formed, including,
from consensus version 3, a transaction that starts with the byte `0xff` and
has no witness; -32008, "Witnesses forbidden", for a witness while witnesses
are forbidden; and -32001, "Tx too large", for a witness above
`block.max_witness_bytes`. A malformed pair gets no duplicate answer; a
transaction known as committed gets -32006 even when its witness is forbidden
or too large. In the mempool, `mempool.max-tx-bytes` limits a transaction and
its witness together.

A copy of a transaction that `CheckTx` accepted while another copy was
installed, or while a block committed it, is answered with -32000 or -32006
instead of its `CheckTx` result.

### P2P: `simple-priority` queue removed, `priority` is the default

The `[p2p] queue-type` option now has one priority queue implementation:
`priority`, which is also the new default. The options are `fifo` and
`priority`.

A node whose configuration still sets `queue-type = "simple-priority"` starts
and uses `priority`, logging a warning at startup. Set
`queue-type = "priority"`, or remove the key, to keep the same behaviour
without the warning. Any other unknown value still fails node startup.

When a full inbound channel queue holds up a message that fits its limits,
the peer's receive loop waits for room. If the channel has an enqueue timeout,
the router drops a message that cannot enter the queue before that timeout.
Outbound peer queues make room for higher-priority messages by dropping the
oldest queued messages of the lowest priority first. They drop the incoming
message if removing lower-priority messages cannot make enough room. The
scheduler limits queued messages by count and bytes. It drops a message that
exceeds the byte limit even when the queue is empty.

### Receive-path memory is now bounded by default

A new `[p2p]` key, `recv-budget-bytes` (default `536870912`, i.e. 512 MiB),
caps the total memory held in receive-path message assembly buffers across all
connections. A message stays counted until the router takes it, and a buffer
that grows counts both its old and new size while it is copied. Each
connection may also use 2 MiB of its own for channels whose messages are at
most 1 MiB (such as consensus, evidence and peer exchange), so those messages
are still accepted while large ones hold the shared budget, as long as the
connection's own 2 MiB has room for them (including while a buffer grows).

If you lower the shared limit, allow twice the sync channel's maximum message
size per concurrent response, plus room for other traffic. This covers both
buffers during growth, even if the response itself is smaller. If the node
cannot reserve the next buffer, it releases the current buffer and skips
the rest of that message. Other channels on the connection keep working.

From its first request for shared memory, an unfinished message has one pong
timeout (90 seconds by default) plus the time to receive the channel's
largest message at `recv-rate`, rounded up to whole seconds. With
`recv-rate = 0`, only the pong timeout applies. The node disconnects the
peer if the final fragment misses this deadline, even when the node is
skipping the message. Set `recv-budget-bytes = 0` to disable both the shared
limit and this assembly deadline.

### Inbound channel queues are bounded by bytes

Each p2p channel also bounds the bytes the router accounts for inbound messages
it holds for that channel, from receipt until the channel's reactor takes them.
Each message is accounted, before it is decoded, as its receive buffer
capacity plus the larger of its encoded length plus 1 KiB and the
estimated memory for decoding it. These are accounted bytes, not a
heap measurement. One peer may hold at most two thirds of a channel's cap, or
one maximum-size message plus 1 MiB if that is more (block sync: half of the
cap), so that messages of other peers still fit in the cap. With the default
`queue-type = "priority"`, one peer may also hold at most two thirds of the
messages that a channel's queue has room for. The messages of a peer that
disconnects count until they are taken, also if it reconnects. Messages that do not fit in what is left of a
channel's cap, or of the sender's share, are dropped and counted in
`p2p_router_channel_recv_bytes_dropped_msgs`; other channels and the sender's
connection are unaffected.
`p2p_router_channel_recv_bytes` reports the bytes accounted for each channel.

The block sync cap follows the consensus parameters in force at the next height
to apply. It has room for two responses of the maximum size, one of them from
one peer. That size is `block.max_bytes` plus 1 MiB for the commit, or
`block.max_witness_bytes` if that is more. The cap is at least 64 MiB, which it
is for blocks of up to about 9 MiB, for example with the 2 MiB blocks of Dash
Platform. It is 134 MiB with the default `block.max_bytes` of 21 MiB and at most
402 MiB. When the parameters lower it, messages already held stay, and new ones
are dropped until they fit.

When `block.max_bytes` is raised to more than about 9 MiB, a node that is block
syncing across the change may drop larger blocks that it fetched ahead, until
the change is applied. It requests them again after a timeout of 60 seconds. A
peer with five failed requests in a row is removed from block sync and, if still
connected, returns with its next status. With three or fewer peers serving
blocks, the node can then switch to consensus before it has caught up; restart
it to continue block sync. The 2 MiB blocks of Dash Platform are not affected.

The byte limit of the `priority` queue, 20 MB, is separate and is not divided
between peers. When one peer's messages reach it, for example on the consensus
data and chunk channels, or on block sync with large blocks, the router stops
reading from every peer that sends on that channel until the reactor takes some.
It also drops any single response over 20 MB, so block sync needs
`queue-type = "fifo"` to receive larger blocks.

The other caps are fixed per channel and do not scale with `recv-budget-bytes`:
100 MiB for consensus block parts, 96 MiB for consensus votes, room for three
maximum-size messages (at least 24 MiB) for mempool, snapshots and chunks, and
room for two (at least 16 MiB) on every other channel. The node logs each
channel's cap and the share of one peer at debug level when it opens.
The vote cap is sized for votes carrying `THRESHOLD_RECOVER_RAW` (signature
request) extensions, which Dash Platform uses. An application whose vote
extensions are larger, such as `THRESHOLD_RECOVER`, can raise
`RecvQueueBytes` in the vote channel's descriptor
(`internal/p2p/channel_params.go`) in its build.
`recv-budget-bytes = 0` disables the caps and shares as well.

## v2.0.0

### BREAKING: the `[p2p]` config section is now validated at startup

`P2PConfig.ValidateBasic` existed but was never called, so the rules below were
never enforced and a node with a violating `[p2p]` section started normally.
`Config.ValidateBasic` now checks the section, and a violation **stops the node
from starting**. Every default value passes, so a config generated by
`tenderdash init` is unaffected.

Rules now enforced, and the values that fail:

| Key | Accepted range | Fails |
| --- | --- | --- |
| `flush-throttle-timeout` | duration >= 0 | any negative duration |
| `max-packet-msg-payload-size` | > 0 bytes | `0` and any negative value |
| `send-rate` | >= 0 bytes/second | any negative value |
| `recv-rate` | >= 0 bytes/second | any negative value |
| `max-outgoing-connections` | <= effective `max-connections` (`0` uses the default of 64) | any larger value |
| `max-incoming-connection-time` | duration >= 0 (`0` disables it) | any negative duration |
| `incoming-connection-window` | duration >= `1ms` | `0s`, and anything under `1ms` |
| `allowlist-only` | `true` requires `persistent-peers` or `bootstrap-peers` | `true` with both empty |

#### If you set `incoming-connection-window = "0s"`, your node will not start

`0` was previously rewritten in silence to `100ms` — which did not even match the
documented default of `10ms` — so a node configured to disable incoming
connection rate limiting was quietly rate limiting anyway, just with a different
window than the documentation described.

**Remedy:** remove the `incoming-connection-window` key to take the documented
default of `10ms`, or set an explicit duration of at least `1ms`. There is no
supported way to disable the incoming connection window; it is a denial of
service control.

### Service lifecycle

All implementations embedding `libs/service.BaseService` receive a context in
`OnStart` that is canceled by either the caller or manual `Stop`. Cancellation
now precedes `OnStop`, including for implementations that have not adopted
managed workers. Audit shutdown callbacks that require a live context; preserve
the appropriate owner context explicitly instead of using the canceled work context.

Register owned workers with `BaseService.Go`. `OnStop` must unblock them, not
wait for them; move shared-resource cleanup to optional `OnDrain`, which runs
after those workers exit. Call `Stop` then `Wait` before releasing resources.
Plain goroutines and their existing joins remain the implementation's responsibility.
`TimeoutTicker` implementations must now provide `Wait`.

A stop requested during startup cancels work immediately but defers `OnStop`
until successful startup returns. Failed startup must roll back its resources;
BaseService joins registered work without calling shutdown hooks. Retry requires
recreating any child that already started successfully and then stopped.

Direct consensus `State.Stop` drains a commit already in progress using the
context originally passed to `State.Start`. Cancel that parent to abort it;
reactor/node shutdown still cancels that parent and can require WAL recovery.
This is not an unconditional durable-finalization guarantee for node shutdown.
Once admitted, a consensus handoff belongs to its reactor. Canceling the caller
releases its wait; reactor shutdown cancels and joins the admitted handoff.
Router disconnect notifications during shutdown are best effort; subscribers
must terminate on their own context, not wait for a final `PeerStatusDown`.

Autofile groups require explicit `Close`, even if never started. Canceling the
opening context or calling `Stop`/`Wait` alone does not close the head file.
See [service lifecycle](docs/architecture/service-lifecycle.md) for ownership
and migration boundaries.

### ABCI: commit vote-extension verification

Tenderdash now calls `VerifyVoteExtension` after `ProcessProposal` and before it
saves or finalizes a block. An empty `validator_pro_tx_hash` identifies this
commit-level call. Applications must compare the supplied extensions, in order,
with the threshold-recoverable extensions expected for the processed block and
return `REJECT` on any difference.

Check for an empty `validator_pro_tx_hash` before applying individual-validator
validation. For this request, return `ACCEPT` or `REJECT`: any status other than
`ACCEPT`, including `UNKNOWN`, is treated as `REJECT`, and only an ABCI-level
error (including a transport failure) is fatal and causes Tenderdash to panic.
Applications that keep the default unconditional `ACCEPT` remain compatible but
do not gain protection against altered commit extension vectors.

**Before you upgrade:** an application that returns anything but `ACCEPT` for an
empty or unknown `validator_pro_tx_hash`, or validates extensions against a
per-validator key, will reject every commit once Tenderdash is upgraded, and the
network stops producing blocks. Ship the application's commit-level handling
first: older Tenderdash never sends this call, so that order is safe.

Consensus discards a rejected commit before saving anything, like a commit with
an invalid signature but without blaming its sender. A commit whose block the
node already holds is checked before anything else and never changes the round.
A commit for a later round whose block has not arrived moves the node to that
round on its authentic threshold signature alone, as before; the application's
check runs when the block completes. A commit that arrived before its block is
checked when the block arrives, followed by the commits other peers sent
meanwhile, one queue slot per connected peer, so an attacker cannot push an
honest peer's commit out; a copy of the parked commit, or of the commit its
sender already queued, is dropped, while a copy of another peer's queued commit
takes the sender's own slot. If the commit assembled from the node's own +2/3
precommits is rejected, the node logs the error `application rejected the commit
of this node's own precommits; waiting for a peer's commit`, persists nothing and
waits at the height, with no timeout, for a peer's commit instead of panicking
into a restart loop. Ordinary consensus WAL replay behaves like consensus. Block
sync removes the peer that served the rejected commit and retries the height
from another peer. During handshake catch-up of application state to blocks
already in the block store, rejection stops startup because the commit is
already persisted. The error identifies the failing height, round and hash.

Every rejection is counted by the `consensus_commit_verify_failures` counter
with `reason="extensions_rejected"` (see [metrics](docs/nodes/metrics.md)); a
sustained rate means the application and the network disagree on extension
vectors.

**`ExtendVote` is now also a commit oracle.** After the application rejects a
commit's vote extensions in a commit-level `VerifyVoteExtension`, which follows
`ProcessProposal` of that block and round, Tenderdash calls `ExtendVote` for that
block, height and round, on any node including non-validators. A commit's extension list is not covered by any signature beyond
each entry's own, so one genuine commit yields any number of signature-valid
vectors; Tenderdash refuses, without processing the block again or calling the
application, a later commit of that block and round that would need the block
processed again, when its threshold-recoverable vector (type, extension and sign
request ID, in order; an empty sign request ID equals an unset one) differs from
what `ExtendVote` returned, or equals it and was rejected. A commit of the round
processed last still goes to the application. This bounds the `ProcessProposal` executions commits can force
per height to 2·G, plus the one that finalizes, where G is the number of rounds
other than the node's own holding a commit with a valid threshold block
signature for the held block, independent of peers and vectors. Applications
must therefore keep `ExtendVote` free of side effects and return exactly the
vector their commit-level `VerifyVoteExtension` accepts; an ABCI error or an
invalid response from this call is fatal. Extensions that are not
threshold-recoverable can still be non-deterministic. Drive and the e2e application do; kvstore extends with no
vector and accepts any. With an application whose `ExtendVote` returns another
vector than it accepts, a node may be unable to finalize from a peer's commit
of a round at which it already rejected one.

Before verifying a peer's precommit, and before extending its own precommit
when relocking, Tenderdash has the round's proposal block processed for the
current round again if a rejected commit of another round left the application
on that round.

Tenderdash processes a block again with `ProcessProposal` when it returns to a
round after processing another round at the same height, and may repeat
`ProcessProposal` for the same height, round and block, for example after the
application rejected a commit's vote extensions or when block sync hands over
to consensus. It finalizes only the round processed last. An application may
keep a single execution context per height, but must treat either call as
re-execution that replaces that context, not as an error. Drive does; the
reference kvstore application errors only on a repeat of the round processed
last with a different block hash.

For a catch-up failure, first ensure the application implements verification for
the failing historical height; re-sync cannot fix incompatible application logic.
Restore a consistent application and Tenderdash backup, or use the application's
supported state-sync or genesis-sync procedure with fresh stores. Preserve the
validator keys and signing state to avoid double-signing.

If the block store is exactly one height ahead of consensus state and the
application has not applied the rejected block, `tenderdash rollback --store`
can remove that last block and its stored commit without rolling consensus state
back. Restarting then allows the node to fetch and verify a replacement.
Without `--store`, rollback does not remove the stored block or commit. Rollback
never rolls back application state; verify the application height before using it.
For multi-block application catch-up, rollback is not a general repair: it
requires consensus state to be at the block-store height or one below, and deleting
the last block cannot remove an offending commit earlier in the store.

This check protects the commit supplied for the block being finalized. It does
not authenticate the extension vector embedded in a proposal's `LastCommit`;
applications must not trust that vector solely on its block threshold signature.

### RPC: resubmitting a rejected transaction returns its CheckTx result

With `mempool.keep-invalid-txs-in-cache = true`, `broadcast_tx`,
`broadcast_tx_sync` and `broadcast_tx_commit` no longer answer a resubmitted
transaction that CheckTx rejected with the JSON-RPC error
`tx already exists in cache`. They return the CheckTx result that rejected it
(`code`, `codespace`, `info`, `data`) for as long as the transaction stays in
the mempool cache; `broadcast_tx_commit` reports it the same way as a first
rejection. The result is the one recorded at rejection time: the transaction is
not checked again.

A transaction that is pending in the mempool or already committed still returns
`tx already exists in cache`, as does a rejected one whose result is larger than
2048 bytes (`codespace`, `info` and `data` combined). Nodes with
`keep-invalid-txs-in-cache = false` are not affected.

**Before you upgrade:** clients that treat `tx already exists in cache` as "this
transaction is already known" must also handle a non-zero `code` in a successful
response to a resubmission.

## v1.7.0

### Consensus DoS hardening (peer verification limits)

This release bounds the signature-verification work an unauthenticated peer can
force on a node and shares the remaining budget fairly between peers. Most of it
needs no operator action. Two config values, however, change behaviour in a way
that can stop a node from starting or quietly cost it votes. **Both affect only
hand-written `config.toml` files** — nodes whose config is generated by dashmate
receive the new defaults and are unaffected.

#### `verification-rate-limit` has a minimum and will now reject a too-low value

The node-wide budget for peer signature verification, in verification operations
per second (`[consensus] verification-rate-limit`, default `300`), must now be
either `0` (disabled) or at least `1 + MaxVoteExtensions` — currently **33**. A
config that sets it to any value between `0` and `33` will fail validation and
**the node will not start**. Raise it to at least `33`, or remove the line to
take the default.

#### `peer-vote-rate-limit` changed default *and* units

The per-peer limit on the vote channel (`[consensus] peer-vote-rate-limit`)
previously counted **messages per second** and defaulted to `100`. It now counts
**verification work per second** and defaults to `600`. In the new units a
prevote costs 1, a typical four-extension precommit costs 10, and a
maximum-extension precommit costs 33.

A config file that still carries the old `peer-vote-rate-limit = 100` keeps the
number under the new meaning, which allows only about ten realistic precommits
per second from each peer and will silently drop the rest during vote gossip and
catch-up. **Remove the line to take the new default, or set it in the new units**
(≈ 600 for the previous headroom). A node exceeding the limit is never punished —
its messages are dropped locally — so the symptom is missed votes and slower
rounds, not disconnection.

#### Metrics

One metric is removed and several are added; see
[docs/nodes/metrics.md](docs/nodes/metrics.md). The removed
`consensus_vote_gate_fail_open` gauge accompanied a vote-relay filter that this
release deletes. If you built alerts or dashboards on it, drop them; nothing in
the shipped tooling references it.

### State sync: `statesync.fetchers` now trades memory for backfill speed

State-sync backfill verifies the threshold signature on every commit it walks back
over, where it previously compared hashes only. That verification runs in a single
loop while `[statesync] fetchers` (default `4`) workers fetch ahead of it, and
nothing throttles the fetchers when verification falls behind: blocks already
fetched but not yet verified are held in memory, bounded only by the length of the
backfill, which is one evidence window (`MaxAgeNumBlocks`).

At the default the two sides run at roughly comparable rates and the held set stays
small. Raising `fetchers`, or syncing from unusually fast or nearby peers, lets
fetching outrun verification, and the held set then grows toward the whole window —
so a wider evidence window costs proportionally more memory. **No action is needed
to take the default.** If you raise `fetchers` to shorten a long backfill, size the
node's memory for the window it will be walking.

### Vote-extension type validation

`Commit.ValidateBasic` now rejects commits whose threshold vote extensions carry a
type not defined in the protobuf schema (proto3 enums are open, so such values
previously decoded — and could be persisted — unchallenged). Operator-visible
consequences:

- Peer-supplied commits carrying an undefined vote-extension type are rejected at
  the p2p message boundary and never reach the WAL or the block store.
- A block store that already contains such a commit (persisted by an earlier
  version) fails when that record is read. Where the failure surfaces depends on
  which record it is, and the two cases look very different to an operator:
  - **The last-height seen commit, or the latest block's `LastCommit`**, is read
    during startup, so the node fails to start with `converting commit from proto:
    unknown vote extension type` (or the equivalent from seen-commit or block
    loading). There is no repair tool for this state; the node must be resynced.
  - **A historical commit**, such as one written by statesync backfill, is not read
    at startup. The node starts normally, and the record is reached only later,
    when a peer requests that height or an RPC client asks for it. Gossip handlers
    recover and log the failure, so one unreadable record degrades to a logged
    error rather than terminating the node, but that height cannot be served. A
    node logging `panic in gossip handler` with this conversion error has such a
    record and should be resynced.
- A WAL written by an earlier version can also carry such a record. Replay reports
  it as corruption and the node repairs the WAL automatically, truncating from that
  record onwards. Note the repair rewrites only the most recent WAL file — if the
  record sits in an older segment the node will not start, and the WAL must be
  removed.
- **Rollback hazard**: once a future release defines a new vote-extension type, a
  node that has stored commits carrying that type can no longer roll back to this
  version — reading those records fails as described above.
