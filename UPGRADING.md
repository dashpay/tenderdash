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
- `NodeInfo.protocol_version.app` (`/status` `node_info`) is the
  `ResponseInfo.app_version` returned at the startup handshake, also after a
  restart, which for Dash Platform is the version it wants to run, not the one
  in force. The application version in force is `sync_info.latest_app_version`
  in `/status`, the header version of the latest block. Seed nodes report 0.
- `RequestInitChain` carries no application version. The application must
  determine its initial protocol version itself, for example per network or
  from the genesis `app_state`. Dash Platform must do so before upgrading.
- Genesis files containing `consensus_params.version.app_version` still load;
  the value is ignored.
- `/consensus_params`, `/genesis` and `/block_results` no longer report it.

This release enables `CONSENSUS_VERSION_3` (`types.MaxConsensusVersion = 3`).
An update that raises the consensus version from below 3 to 3 or later,
including an upgrade in `ResponseInitChain.consensus_params`, must supply
all seven parameter groups, every duration, and
`validator.voting_power_threshold` (`0` for the quorum default or a positive
override). Every full version 3 parameter snapshot must include the same
fields. In both cases, `evidence.max_age_duration`, `timeout.proposer_heartbeat`
and `timeout.proposer_silence` must be positive. Later partial block updates
may omit `validator.voting_power_threshold`.

A version 3 genesis must set `timeout.proposer_heartbeat` and
`timeout.proposer_silence` above 0. Both a version 3 genesis and an update
activating version 3 must set `block.max_witness_bytes` and
`block.witness_retention` above 0. The effective version 3 parameters after
merging `ResponseInitChain.consensus_params` must also keep both limits
positive.

After activation, a block update can disable witnesses by setting
`block.max_witness_bytes` to `0`. A subsequent full version 3 parameter
snapshot with both witness limits set to `0` is valid.

### BREAKING: consensus parameter updates cannot lower the consensus version

Tenderdash refuses a consensus parameter update, including
`ResponseInitChain.consensus_params`, whose result has a lower
`version.consensus_version` than the parameters it updates. Protobuf cannot
tell an omitted enum from 0, so a present version group without
`consensus_version` lowers a non-zero version and is refused; omit the group to
keep the version.

`BlockParams.max_witness_bytes` and `witness_retention` (protobuf fields 4 and
5; genesis JSON `consensus_params.block.max_witness_bytes` and
`witness_retention`) are carried and validated: both must be non-negative,
positive values require `CONSENSUS_VERSION_3` or later, and `max_witness_bytes > 0`
requires `witness_retention > 0` and
`max_bytes + max_witness_bytes <= MaxBlockSizeBytes - 1 MiB`. A present block
group sets them as it sets `max_bytes` and `max_gas`, so an omitted one becomes
0. `/consensus_params` and `/genesis` report both.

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
`witness_part_set_header`, `WitnessData`, and new P2P messages (Envelope tags
34–37). Before `CONSENSUS_VERSION_3` activates, Tenderdash does not set witness
fields on ABCI requests and does not send P2P Envelope tags 34–37.

### BREAKING: `CONSENSUS_VERSION_3` enabled and operator upgrade notes

`types.MaxConsensusVersion` is raised to 3 (`CONSENSUS_VERSION_3`), enabling
the full consensus parameter commitment (`HashedParamsV2`) and prunable
signatures once the application activates version 3. `version.ABCISemVer` is
raised to `1.6.0` so applications can distinguish this release in
`RequestInfo.abci_version`. `BlockProtocol` remains 14. `P2PProtocol` is 12
for the changes to block part delivery, receive limits and socket deadlines.
Envelope tags 34–37 require no further bump. No peer compares the P2P version,
an earlier release drops the new messages, and a node sends none of them
before `CONSENSUS_VERSION_3` activates.

Operator rollout checklist:

1. **Upgrade all nodes before activation.** Deploy this release to every
   validator and full node before the application submits the activating
   parameter update. Only releases that refuse a consensus version they do not
   implement (this release onward) stop at an unsupported update. Earlier
   releases, v2.0.0 included, accept the version-3 update without implementing
   it and then disagree with upgraded nodes on `ConsensusHash`, so they stop
   following the chain or, with enough voting power, halt it at activation.
2. **ABCI transport limits.** Ensure both Tenderdash and the application
   configure ABCI transport message limits large enough for
   `max_bytes + max_witness_bytes` and the proposer's `ResponsePrepareProposal`
   before activation.
3. **Archive nodes and sidecar syncing.** New or late-joining nodes syncing
   blocks older than peers' retention windows fetch historical sidecars from
   archive nodes (ordinary nodes with `sidecar-pruning = false`, no block
   pruning, synced from initial height; peers recognize them automatically by
   `witness_base` in `StatusResponse` / `/status`). Ensure the network maintains
   archive nodes with sufficient inbound capacity before activation. No trust
   anchor is shipped or required for activation.
4. **Storage and sidecar pruning.** `sidecar-pruning` is `false` by default, so
   nodes retain every sidecar they receive unless configured otherwise. Enabling
   `sidecar-pruning = true` allows deleting sidecars older than the effective
   window (the wider of the consensus `witness_retention` window and the
   node-local `sidecar-retention` setting, 0 by default). Sidecars of unapplied
   blocks and blocks inside the retention window are never pruned, and block
   pruning (`retain_height`) is also bounded by the retention window. Deleting a
   sidecar does not alter its block, block hash, or proofs.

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

From consensus version 3 on, `RequestPrepareProposal` carries the reaped
witnesses and `max_witness_bytes`, and `RequestProcessProposal` the sidecar's
witnesses, `witnesses_omitted` and `witness_part_set_header`. Every
`UNMODIFIED` or `ADDED` record of an envelope must return its witness, and the
witnesses of the included records must fit in `max_witness_bytes`; otherwise
the response is invalid. Below version 3 these fields are never set, also for
blocks replayed from the store.

The gRPC ABCI server and client in `abci/` receive messages up to
`abci/types.MaxMessageSize` (100 MiB), the limit of the socket transport,
instead of grpc-go's default of 4 MiB. An application with its own gRPC server
must accept requests of that size before witnesses are enabled.

### RPC: witnesses in `/tx`, `/block`, `/block_witness` and `/status`

The state store records each consensus version's first effective activation
height in a small non-pruned table so `/tx` can determine whether prunable
signatures applied at an indexed transaction's height even after blocks and
consensus parameters are pruned. Existing pre-v3 transaction indexes need no
migration: when no consensus version 3 activation height is recorded on a
pre-v3 chain, `/tx` treats indexed transactions as having no witnesses (even
after their blocks are pruned), and once consensus version 3 activates, its
activation height is persisted so pre-activation transactions remain without
witness fields after pruning. A node bootstrapped via state sync after
consensus version 3 is already active persists a separate non-pruned bootstrap
lower bound so heights executed locally at or after bootstrap stay attested
across pruning and restarts without backdating older heights.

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
