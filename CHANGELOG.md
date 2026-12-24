## [3.0.0-dev.1] - 2026-12-22

First prerelease of the 3.0 line, prepared from `168459bc7685f620360bafaf605f83a1a8e484c0`. It adds consensus version 3: a commitment to every consensus parameter and prunable signatures, which carry transaction signatures ("witnesses") beside the block so that nodes can delete them later.

The version 3 rules apply only after the application activates that version. The other ABCI, RPC, genesis and configuration changes apply as soon as you run this release.

This section lists the changes since 2.1.0-dev.1. When upgrading from 2.0.0, also read the [2.1.0-dev.1](#210-dev1---2026-12-17) section, including its breaking changes. [UPGRADING.md](UPGRADING.md) has more detail on most of them.

### Upgrade Order

1. On each node, stop Tenderdash and the application and replace both together. See [Dash Platform Integration](#dash-platform-integration) for the versions that work together.
2. Finish this on every validator and full node before the application submits the update that activates version 3. The block that carries this update already contains the new parameter hash for the next height, so older nodes fail at that block, not one block later.
3. Prepare applications, transaction producers and archive nodes for witnesses before the same point (see Migration Notes).

After activation, a node cannot return to an earlier version.

### Breaking Changes

- Consensus: new `CONSENSUS_VERSION_3` (#1715). From version 3:
    - the header's `ConsensusHash` commits to every consensus parameter (#1694);
    - a block can carry a witness sidecar, and validators vote for that block only with the sidecar (#1697, #1706);
    - a transaction that starts with the byte `0xff` is a witness envelope and is refused without its witness (#1697, #1704).
- Consensus: a parameter update that lowers the consensus version is refused, before version 3 too. An update that includes the version group without `consensus_version` counts as version 0; omit the group to keep the version (#1692).
- Consensus: an update that activates version 3 must state every parameter group and duration, the voting power threshold and positive witness limits (#1695, #1715).
- ABCI: the version is 2.0.0 (1.5.0 in 2.0.0 and 2.1.0-dev.1). An application that checks the version by SemVer and was built for ABCI 1.x refuses this release when it connects. Rebuild it for ABCI 2.0; it then refuses older Tenderdash releases.
- ABCI: consensus parameters no longer carry `version.app_version`. `RequestInitChain` gives the application no version, so it must determine its initial protocol version itself (#1689).
- ABCI: `RequestPrepareProposal.version.app` is the application version of the last committed block, or 0 when there is none (#1696). Known limitation: until a node applies its first block after an upgrade from 2.x, the field can hold the version that 2.x stored, which can differ from the last block's version, for example after state sync or a version change. Block headers are not affected if the application chooses `ResponsePrepareProposal.app_version` without using this field.
- RPC: `/consensus_params`, `/genesis`, `/genesis_chunked` and `/block_results` no longer report `app_version` (#1689). `node_info.protocol_version.app` in `/status` is the version the application returned at startup; read the version in force from `sync_info.latest_app_version` (#1696).
- Genesis: a parameter group that the file leaves out takes its defaults. A file without the `abci` group now enables `recheck_tx`; set `abci.recheck_tx` to `false` to keep the old behavior. A synchrony or timeout group that states only zeros is refused instead of being replaced by the defaults. The merged values apply to a chain start and to a sync from genesis; a node that already has blocks keeps its stored parameters. The file is validated at every start, so a refused file also stops an existing node (#1755).

### Migration Notes

Before activating version 3:

- Check that no existing transaction format starts with the byte `0xff`, and update transaction producers (#1697).
- The application must return the matching witness for every envelope it includes in `PrepareProposal`. When `RequestProcessProposal.witnesses_omitted` is set, it must execute the block as if every transaction were authorized, without checking witnesses. This happens in block sync up to a trust anchor and in replay of blocks whose sidecar was deleted (#1705, #1709, #1716).
- Tenderdash accepts ABCI messages up to 100 MiB, which cannot be configured. Make sure that the application's own limits fit `max_bytes + max_witness_bytes` and its whole proposal response; custom gRPC servers must accept at least 100 MiB (#1705).
- `max_bytes + max_witness_bytes` can be at most 99 MiB. A later update of the `block` group must repeat both witness limits, or they become 0 (#1692, #1715).
- Provide archive nodes: nodes that synced from the initial height without a trust anchor and keep every block and sidecar. New nodes need them to fetch sidecars that other peers have deleted (#1708).

To start a new chain at version 3, the genesis file must set both proposer timeouts, `validator.threshold` and positive witness limits (#1689, #1692, #1715).

Configuration and metrics:

- `sidecar-pruning` (default `false`) lets a node delete sidecars older than both the network's `witness_retention` and its own `sidecar-retention` (default 0). Block pruning also keeps at least `witness_retention` blocks (#1710).
- `p2p.witness-archive-peers` lists archive nodes that block sync dials only when no connected peer has a sidecar it needs (#1708, #1753).
- `[witness-trust-anchor]` names a block you trust. Block sync skips the sidecars up to and including that block and does not hand over to consensus before it has applied it, so a height that is too high keeps a validator out of consensus. The node stops if it holds a different block at that height. It is unset by default, and the setting's name may still change. See [configuration](docs/nodes/configuration.md#witness-trust-anchor) for checks and recovery (#1716, #1758).
- `p2p.queue-type` defaults to `priority`. The `simple-priority` queue is removed; the old value still works, selects `priority` and logs a warning (#1690).
- `mempool.max-tx-bytes` limits a transaction together with its witness (#1704).
- New metrics `consensus_witness_parts` and `consensus_witness_gossip_parts_received`; `consensus_block_part_proof_drops` also counts witness parts (#1707).

Go API:

- `types.MaxDataBytes` takes `maxWitnessBytes`; pass 0 for the previous result (#1697). `ConsensusParams.Complete` (#1755) and `VersionParams.AppVersion` (#1689) are removed.

### Dash Platform Integration

- Required: a Drive build that includes [dashpay/platform#7087](https://github.com/dashpay/platform/pull/7087) and also uses the matching `rs-tenderdash-abci` release, 3.0.0-dev.1 ([rs-tenderdash-abci#240](https://github.com/dashpay/rs-tenderdash-abci/pull/240)), built for ABCI 2.0. The revision that platform#7087 uses is built for ABCI 1.5.0 and refuses this version. When this prerelease was prepared, no Drive build met both requirements.
- platform#7087 makes Drive independent of `app_version`. On mainnet and testnet it always starts at protocol version 1. On other networks it reads the initial version from the genesis `app_state`, so private networks must keep their original version there; dashmate writes it for local networks and devnets.
- Drive 5.1.2 and earlier do not work with this version: they are built for ABCI 1.x and refuse it when Tenderdash connects. A Drive built for ABCI 2.0 refuses Tenderdash 2.0.0 and 2.1.0-dev.1 in the same way, so replace both together on each node. This follows from the code of these projects and was not tested by running them. See [UPGRADING.md](UPGRADING.md#breaking-abci-version-is-200).
- Witness support in Drive and the activation of version 3 are separate Platform changes.

### Protocol Versions

- ABCI 2.0.0 (was 1.5.0). It is a major version because it removes `version.app_version` (#1689) and changes the meaning of `RequestPrepareProposal.version.app` (#1696). It also adds `CONSENSUS_VERSION_3`, the witness fields and the `max_witness_bytes` and `witness_retention` block parameters (#1697, #1715).
- P2P protocol stays 12 (11 in 2.0.0). New witness messages are sent only from consensus version 3 (#1697, #1707, #1708).
- Block protocol stays 14. The consensus version selects the new block field and parameter hash. Existing blocks keep their encoding and hashes (#1694, #1697).

### Features

- Carry transactions and their witnesses through the mempool, block proposals, consensus, block sync, storage and replay at start-up (#1698, #1704, #1705, #1706, #1707, #1708, #1709)
- Accept a `witness` parameter in `broadcast_tx*` and `check_tx`. Except for `broadcast_tx_async`, which only logs refusals, they return `-32007` for a malformed pair, `-32008` while witnesses are not enabled and `-32001` for a witness that is too large. For a transaction that the node knows is committed, the broadcast methods return `-32006` instead of `-32008` or `-32001`; `check_tx` does not (#1704)
- Return witnesses from `/tx`, or `witness_not_held` when the node does not hold them, and from `/unconfirmed_txs` and `/unconfirmed_tx` (#1711)
- Serve sidecars from the new `/block_witness`; error `-32009` means that the node does not hold the sidecar (#1711)
- Report `witness_part_set_header` in blocks, `witness_base` and `validated_base` in `/status`, and both witness limits in `/consensus_params` and `/genesis` (#1692, #1711)

### Bug Fixes

- Reject a light block response without a header at once instead of waiting for the request to time out (#1756)
- Keep the defaults of synchrony and timeout durations that a genesis file leaves out of a stated group (#1755)

### Documentation

- Drop the upgrade notes for versions before Tendermint Core 1.0 (#1729)

### Build

- Bump google.golang.org/grpc to 1.86.0 (#1732)
- Bump golang.org/x/crypto to 0.62.0 (#1770)
- Bump golang.org/x/net to 0.65.0 (#1736)
- Bump golang.org/x/sys to 0.51.0 (#1731)
- Bump github.com/oasisprotocol/oasis-core/go to 0.2606.0 (#1730)
- Bump github.com/bufbuild/buf to 1.76.0 (#1685)

## [2.1.0] - 2026-12-23

First stable release of the 2.1 line, promoting the unchanged `v2.1.0-dev.1` source (`881b58a1c`). This section covers every change since 2.0.0; the `2.1.0-dev.1` section below lists the same changes from the prerelease. Breaking Changes and Migration Notes are the complete list; [UPGRADING.md](UPGRADING.md) has detailed steps for selected changes.

The release owner approved a one-time exception to the [versioning policy](RELEASES.md#versioning-policy) for the 2.1 line. The broadcast RPC changes in #1691 and #1749 normally require a major version. Clients must handle the new errors before deploying 2.1.0.

### Breaking Changes

- `broadcast_tx`, `broadcast_tx_sync` and `broadcast_tx_commit` return JSON-RPC error `-32006` for transactions the node knows are committed, regardless of the execution result. Read the commit height from the decimal string in `data`. Clients that handle `-32000` for cached duplicates must also handle `-32006` (#1691).
- The same methods now report a mempool rejection even when `CheckTx` succeeds. Error `-32010` means another transaction from the same non-empty sender is pending. Error `-32002` means the mempool cannot free enough space. Retry when the pending transaction leaves or space becomes available. `broadcast_tx_async` remains unchanged (#1749).
- Tenderdash removed the socket and gRPC remote signers and the `--priv-validator-laddr` flag. A non-empty `priv-validator.laddr` prevents startup. Remove it and use Dash Core through `priv-validator.core-rpc-host` or the file signer. Dashmate's standard Dash Core RPC setup remains supported (#1647).

### Migration Notes

- Building from source now requires Go 1.27.5 or later. The build uses `golang.org/x/net` v0.64.0 (#1717).
- Coordinate the rollout with DAPI. Before upgrading Tenderdash from `2.0` to `2.1`, verify that DAPI handles both committed transactions (`-32006`, backported for Dash Platform `v5.1.3` and included in `v5.2`) and admission failures (`-32010` and `-32002`, shipped in Dash Platform `v5.1.2`). Note that Dash Platform `v5.1.2` does not map `-32006` yet and must stay on `dashpay/tenderdash:2.0`; older mappings can trigger retries and address bans. See [UPGRADING.md](UPGRADING.md) for client and service lifecycle changes.
- `mempool.committed-cache-size` defaults to 10,000 transactions. Setting it to zero disables the cache. Nodes with the `kv` transaction index can still identify committed transactions from the index (#1691).
- `p2p.recv-budget-bytes` defaults to 512 MiB shared across connections for message assembly, with a separate 2 MiB allowance per connection for small messages. Exhausting the budget or a channel's inbound byte cap drops messages while keeping the peer connected. Missing the assembly deadline disconnects the peer. Zero disables the shared limit, deadline and channel byte caps (#1671, #1672, #1747).
- Go applications implementing `WSRPCConnection` must add `Go(func(context.Context)) bool`. Shutdown now waits for workers and reconnect callbacks, so return promptly on cancellation (#1515). Replace `Block.HashesTo` with `Block.IsIdentifiedBy` and supply the part set and full block ID (#1702).

### Dash Platform Integration

- Drive: ABCI stays 1.5.0, so Drive built on `rs-tenderdash-abci` `^1.5` (including Dash Platform `v5.1.2`, `v5.1.3`, and `rs-tenderdash-abci v2.1.0`) accepts Tenderdash `v2.1.0` without a protocol upgrade or manual storage migration.
- DAPI: Dash Platform `v5.1.2` includes only the `-32010` and `-32002` admission-refusal mappings (`dashpay/platform#7084`) and does **not** map `-32006` (committed transactions). Upgrade DAPI to a release that maps all three codes (`-32006`, `-32010`, and `-32002` — Dash Platform `v5.1.3` or `v5.2`) before migrating nodes from `dashpay/tenderdash:2.0` to `dashpay/tenderdash:2.1`.
- Dashmate: existing `v5.1.2` nodes pinned to `dashpay/tenderdash:2.0` do not pull `2.1.0` automatically; the Platform `v5.1-dev` rollout for `v5.1.3` backports `-32006` DAPI handling and bumps dashmate to `dashpay/tenderdash:2.1` alongside `rs-tenderdash-abci` / `tenderdash-proto` `v2.1.0`.

### Protocol Versions

- P2P protocol 12 (was 11) reflects changes to block part delivery, receive limits and socket deadlines (#1600, #1671, #1672, #1701, #1747). Message formats and channel IDs are unchanged. Peer compatibility checks allow different P2P versions.
- ABCI remains 1.5.0. Applications using the 2.0 release's ABCI handshake still accept this version. Block protocol remains 14 because block encoding, hashes and signing rules are unchanged.

### Features

- `/status` reports the latest stored block header's application version in `sync_info.latest_app_version`, or `"0"` before the first block (#1683).

### Bug Fixes

- Validators can recover and process a missing block after a two-thirds prevote majority, even when peers have moved to a later round (#1600).
- During recovery of a block with a two-thirds prevote majority, a malformed `ProcessProposal` response stops retries. Transient call failures remain retryable (#1662).
- Consensus and the light RPC client check the complete block ID. Consensus rejects unsupported consensus versions and selects the sole remaining validator as proposer after a quorum rotation (#1702, #1684, #1654).
- The write-ahead log records verified peer votes, including conflicting votes, and skips duplicates and votes dropped before verification. Replay preserves early votes (#1703).
- State storage preserves quorum and threshold key changes even when validator membership stays the same. Validators can recover public keys after an update omitted them (#1719, #1656).
- The mempool keeps a single copy of a pending transaction after its entry leaves the seen cache (#1682).
- P2P queues respect channel priorities under load, and the pong timeout bounds socket writes. State sync handles failed requests and surplus light block responses without blocking (#1627, #1678, #1701, #1664, #1578).
- WebSocket clients release obsolete subscriptions and keep processing events during resubscription (#1639, #1641, #1642).

## [2.1.0-dev.1] - 2026-12-17

The release owner approved a one-time exception to the [versioning policy](RELEASES.md#versioning-policy) for this prerelease. The broadcast RPC changes in #1691 and #1749 normally require a major version. Clients must handle the new errors before deploying this 2.1 build.

### Breaking Changes

- `broadcast_tx`, `broadcast_tx_sync` and `broadcast_tx_commit` return JSON-RPC error `-32006` for transactions the node knows are committed, regardless of the execution result. Read the commit height from the decimal string in `data`. Clients that handle `-32000` for cached duplicates must also handle `-32006` (#1691).
- The same methods now report a mempool rejection even when `CheckTx` succeeds. Error `-32010` means another transaction from the same non-empty sender is pending. Error `-32002` means the mempool cannot free enough space. Retry when the pending transaction leaves or space becomes available. `broadcast_tx_async` remains unchanged (#1749).
- Tenderdash removed the socket and gRPC remote signers and the `--priv-validator-laddr` flag. A non-empty `priv-validator.laddr` prevents startup. Remove it and use Dash Core through `priv-validator.core-rpc-host` or the file signer. Dashmate's standard Dash Core RPC setup remains supported (#1647).

### Migration Notes

- Building from source now requires Go 1.27.5 or later. The build uses `golang.org/x/net` v0.64.0 (#1717).
- Coordinate the rollout with DAPI. Before upgrading Tenderdash, verify that DAPI recognizes committed transactions (`-32006`) and handles admission failures (`-32010` and `-32002`). Older mappings can trigger retries and address bans. See [UPGRADING.md](UPGRADING.md) for client and service lifecycle changes.
- `mempool.committed-cache-size` defaults to 10,000 transactions. Setting it to zero disables the cache. Nodes with the `kv` transaction index can still identify committed transactions from the index (#1691).
- `p2p.recv-budget-bytes` defaults to 512 MiB shared across connections for message assembly, with a separate 2 MiB allowance per connection for small messages. Exhausting the budget or a channel's inbound byte cap drops messages while keeping the peer connected. Missing the assembly deadline disconnects the peer. Zero disables the shared limit, deadline and channel byte caps (#1671, #1672, #1747).
- Go applications implementing `WSRPCConnection` must add `Go(func(context.Context)) bool`. Shutdown now waits for workers and reconnect callbacks, so return promptly on cancellation (#1515). Replace `Block.HashesTo` with `Block.IsIdentifiedBy` and supply the part set and full block ID (#1702).

### Protocol Versions

- P2P protocol 12 (was 11) reflects changes to block part delivery, receive limits and socket deadlines (#1600, #1671, #1672, #1701, #1747). Message formats and channel IDs are unchanged. Peer compatibility checks allow different P2P versions.
- ABCI remains 1.5.0. Applications using the 2.0 release's ABCI handshake still accept this version. Block protocol remains 14 because block encoding, hashes and signing rules are unchanged.

### Features

- `/status` reports the latest stored block header's application version in `sync_info.latest_app_version`, or `"0"` before the first block (#1683).

### Bug Fixes

- Validators can recover and process a missing block after a two-thirds prevote majority, even when peers have moved to a later round (#1600).
- During recovery of a block with a two-thirds prevote majority, a malformed `ProcessProposal` response stops retries. Transient call failures remain retryable (#1662).
- Consensus and the light RPC client check the complete block ID. Consensus rejects unsupported consensus versions and selects the sole remaining validator as proposer after a quorum rotation (#1702, #1684, #1654).
- The write-ahead log records verified peer votes, including conflicting votes, and skips duplicates and votes dropped before verification. Replay preserves early votes (#1703).
- State storage preserves quorum and threshold key changes even when validator membership stays the same. Validators can recover public keys after an update omitted them (#1719, #1656).
- The mempool keeps a single copy of a pending transaction after its entry leaves the seen cache (#1682).
- P2P queues respect channel priorities under load, and the pong timeout bounds socket writes. State sync handles failed requests and surplus light block responses without blocking (#1627, #1678, #1701, #1664, #1578).
- WebSocket clients release obsolete subscriptions and keep processing events during resubscription (#1639, #1641, #1642).

## [2.0.0] - 2026-11-26

First stable release of the 2.0 line. This section covers every change since 1.8.2; the `2.0.0-dev.N` sections below list the same changes per prerelease. Breaking Changes and Migration Notes are the complete list; [UPGRADING.md](UPGRADING.md) has detailed steps for selected changes.

### Breaking Changes

- Consensus: new `CONSENSUS_VERSION_2` (proposer liveness and round skipping); once a chain enables it, only nodes running 2.0.0 or later can follow it, so every node must upgrade before activation (#1572)
- ABCI: Tenderdash calls `VerifyVoteExtension` for the vote extensions of a commit, with an empty `validator_pro_tx_hash`, after `ProcessProposal` and before it saves the block; an application that does not return `ACCEPT` for a valid commit stops block production, so deploy application support first (#1520)
- RPC: `broadcast_tx`, `broadcast_tx_sync` and `broadcast_tx_commit` return the original `CheckTx` rejection, not "tx already exists in cache", for resubmitted invalid transactions when `keep-invalid-txs-in-cache` is enabled (#1530)
- RPC: `broadcast_evidence` returns `ErrEvidenceDisabled` while the committed `evidence.max_bytes` is zero (#1547)

### Migration Notes

- Invalid `[p2p]` configuration prevents startup: an `incoming-connection-window` below 1ms (including an explicit zero), a `max-packet-msg-payload-size` of zero or less, `max-outgoing-connections` above `max-connections`, negative rates or durations, and `allowlist-only` without persistent or bootstrap peers; the defaults pass (#1550)
- The PostgreSQL event sink and `tx-index.psql-conn` are removed; `indexer = ["psql"]` or any other unsupported indexer prevents startup, so select `kv` or `null`; a leftover `psql-conn` key is ignored and existing PostgreSQL data is untouched (#1553)
- The CLI waits up to `--shutdown-timeout` (default 30s) for cleanup after a termination signal and exits with an error on timeout; the Docker entrypoint now waits for that shutdown, so give `docker stop`, orchestrators and supervisors a grace period longer than 30s (Docker's default is 10s) to avoid a SIGKILL during cleanup (#1513, #1607)
- On a chain at consensus version 2, a validator using a socket or gRPC remote signer cannot sign proposer heartbeats or round skip votes, so the other validators skip its rounds that wait for transactions; the Dash Core and file signers sign both (#1572)
- `consensus.wal-skip-rounds-to-last` has no effect on a chain at consensus version 2 (#1572)
- `consensus.peer-query-maj23-sleep-duration` (default 2s) also paces round state re-announcements and the redelivery of votes and commits a peer has not acknowledged; raising it slows recovery from lost consensus messages (#1598, #1599, #1624)
- When a peer's outbound queue is full, consensus state-channel messages to that peer are dropped instead of blocking delivery to other peers; drops are counted in `p2p_router_channel_queue_dropped_msgs` with `ch_id="32"` (#1625)
- New metrics `consensus_proposer_heartbeats_sent`, `consensus_proposer_heartbeats_received`, `consensus_proposer_silences` and `consensus_round_skips`; new `consensus_block_sync_apply_stage_duration` stage `decode` and `state_block_apply_stage_duration` stage `process_proposal_prevalidate` (#1572, #1595, #1616)
- `consensus_commit_verify_failures` gains `reason="extensions_rejected"` and also counts commits refused in block sync and the commit built from the node's own precommits (#1520)
- ABCI: Tenderdash may call `ProcessProposal` again at the same height, for another round or for the same round and block, and finalizes only the round processed last; `ExtendVote` must be free of side effects and return the vote extensions that commit-level `VerifyVoteExtension` accepts (#1520)
- ABCI: on a chain at consensus version 2, a proposer that waits for transactions sends heartbeats only while the application answers `Echo`, on every backend that receives `PrepareProposal`, within the heartbeat interval; otherwise the other validators skip its idle rounds (#1572)
- ABCI: an `ExtendVote` response with `DEFAULT` vote extensions makes the node panic with a clear error before it signs the vote; such a response previously crashed the signer or produced votes peers rejected (#1565)
- Go API: `types.PrivValidator` gains `SignProposerHeartbeat` and `SignRoundSkipVote`; signer implementations outside this repository must add them (#1572)
- Go API: exported database APIs use Tenderdash's own `libs/db` interfaces; custom providers must update imports and `Batch`/`Iterator` return types (#1551, #1566)
- Go API: services embedding `libs/service.BaseService` get an `OnStart` context that is cancelled before `OnStop`; callers must `Stop` then `Wait` before releasing resources, and `TimeoutTicker` implementations must provide `Wait` (#1513)
- Go API: the generated type `blocksync.BlockResponse.Block` is `[]byte` (the serialized block) instead of `*types.Block`; the wire format is unchanged (#1595)
- The Go module path stays `github.com/dashpay/tenderdash`, so Go tooling does not resolve `v2.x` tags; Go consumers pin commit pseudo-versions

### Dash Platform Integration

- Drive: applications built on `rs-tenderdash-abci` accept `^major.minor` of the ABCI version they link; Drive 5.1.0-rc.1 links ABCI 1.5, so it accepts Tenderdash 2.0.0 and rejects 1.8.x (ABCI 1.4.0)
- Drive 5.1.0-rc.1 handles the commit-level `VerifyVoteExtension` call; upgrade Drive and Tenderdash together, as dashmate does
- ABCI stays 1.5.0 with the commit-level `VerifyVoteExtension` call (#1520), because Drive, the only ABCI application, handles it from 5.1.0-rc.1; the version handshake does not check this, as an application built for ABCI 1.4 (`^1.4`) accepts 1.5.0
- dashmate: set the Tenderdash image to `dashpay/tenderdash:2.0.0`; the configuration dashmate 5.1.0-rc.1 generates passes the new validation (`kv` indexer, no `psql-conn`, valid `[p2p]` limits), and it stops the container with a 40s grace period
- Before activation: on a chain at consensus version 0 or 1, 2.0.0 nodes keep block protocol 14, pass the peer compatibility check of 1.8.x nodes (it compares the block protocol, not the P2P protocol) and do not send the new consensus messages, so a network upgrades node by node
- Activation: Drive enables consensus version 2 with Platform protocol version 15, through a consensus parameter update that applies from the next height; every validator and full node must run 2.0.0 before that, and a node cannot return to 1.8.x afterwards

### Protocol Versions

- ABCI 1.5.0 (was 1.4.0): consensus params add `CONSENSUS_VERSION_2` and the `proposer_heartbeat`/`proposer_silence` timeouts (#1572)
- P2P protocol 11 (was 10): new `ProposerHeartbeat`, `RoundSkipVote` and `RoundSkipCertificate` state-channel messages, sent only on chains at consensus version 2 (#1572)
- Block protocol stays 14: no block, vote or commit format changes; `BlockResponse.block` changes from an embedded block message to its bytes, which is the same encoding on the wire (#1595); at consensus version 2 the proposer liveness timeouts are hashed into the header's `ConsensusHash`, which is unchanged at versions 0 and 1 (#1572)

### Features

- Hand a silent proposer's idle round to the next proposer; activated by consensus version 2, which every node must support before a chain enables it (#1572)
- Follow live chain evidence settings (#1547)
- Return the cached `CheckTx` rejection for resubmitted transactions (#1530)
- Add `--shutdown-timeout` to `tenderdash start` (#1513)

### Bug Fixes

- Validate a fresh block's proposer before prevoting (#1527)
- Validate a proposed block against the committed state before `ProcessProposal`, so a block that does not continue the chain gets a nil prevote without reaching the application; WAL replay judges proposal timeliness again (#1616)
- Never extend a relock precommit without `ProcessProposal` for the round (#1523)
- Propose a freshly built block without a POL round (#1564)
- Verify commit vote extensions before a commit is taken (#1520)
- Replay blocks with their historical quorum (#1567)
- Re-announce round state to each peer periodically, so a peer that missed an announcement still receives proposals (#1598)
- Stop a previous-height precommit from marking the peer's current-height votes as received (#1601)
- Resend same-round votes the peer never acknowledged (#1599)
- Resend a commit the peer has not acknowledged (#1624)
- Wait for consensus and block sync workers to stop before the node closes its stores on shutdown (#1513)
- Keep healthy block sync peers during slow local application (#1548)
- Schedule block sync peers by active response service (#1549)
- Serve block sync blocks as the bytes they were committed with, so blocks with unknown fields or non-canonical encoding can be synced (#1595)
- Hand over from block sync to consensus at the chain tip despite peers claiming heights they do not serve (#1618)
- Enforce peer penalties and validate network settings (#1550)
- Stop router dialing when the context deadline expires (#1588)
- Trim the simple priority queue on every push (#1596)
- Stop a congested peer from stalling consensus round-state gossip to other peers (#1625)
- Stop a JSON-RPC batch whose caller has disconnected (#1610)
- Stop the RPC WebSocket client from resubscribing subscription IDs as queries after a reconnect, which stalled event delivery (#1623)
- Wait for Tenderdash to exit after the Docker entrypoint forwards a signal (#1607)

### Refactor

- Own GoLevelDB and memory database adapters (#1551, #1566)
- Remove the PostgreSQL event sink (#1553)

### Documentation

- Add a source-derived consensus protocol specification (#1562)
- Document proposer liveness and round skipping (#1606)
- Migrate generated documentation to mdBook (#1585)
- Align consensus references and guides with current behavior (#1586)
- Version releases by RPC, ABCI, P2P/consensus and block-format contracts (#1603)
- Document running targeted tests with BLS cgo flags (#1622)

### Testing

- Exercise block sync during slow local application (#1560)
- Wait for goroutines before first-commit cleanup (#1507)
- Build block sync handover tests against `BlockResponse.Height` (#1621)
- Assert real budget contention under a sustained vote flood (#1626)

### Build

- Update Go to 1.27.4 (#1617)
- Use supported Alpine 3.24 Docker bases (#1591)
- Bump google.golang.org/grpc to 1.85.0 (#1580)
- Bump golang.org/x/crypto to 0.59.0 (#1631)
- Bump golang.org/x/net to 0.63.0 (#1638)
- Bump golang.org/x/sync to 0.25.0 (#1614)
- Bump golang.org/x/sys to 0.50.0 (#1613)
- Bump github.com/fxamacker/cbor/v2 to 2.10.0 (#1539, #1579)
- Bump github.com/prometheus/common to 0.74.0 (#1542, #1581, #1629)
- Bump github.com/prometheus/client_golang to 1.25.0 (#1538)
- Bump github.com/oasisprotocol/oasis-core/go to 0.2605.0 (#1531, #1615, #1637)
- Bump github.com/bufbuild/buf to 1.75.0 (#1556, #1570)

### Miscellaneous Tasks

- Replace the release script and GoReleaser workflow with the Dash Platform release process (#1552)
- Align dev checks and Docker release versions; manual Docker runs build only existing release tags (#1594)
- Make `dev` the only development branch (#1608)
- Assign merged pull requests to their release line's milestone (#1619)
- Gate govulncheck on an allowlist; GO-2026-6278 (gorilla/websocket client frame-mask PRNG) is accepted until gorilla/websocket tags a fixed release (#1640)
- Build and test on Ubuntu 26.04 (#1590)
- Pin Docker workflow actions to commit SHAs and restrict token permissions (#1589)
- Replace Janitor with native PR concurrency (#1592)
- Migrate proto lint to buf-action (#1561)
- Migrate the golangci-lint configuration to gomodguard_v2 (#1524)
- Check Markdown links on every PR and fix dead links (#1609)
- Run Claudius reviews after green tests, on push or label (#1512, #1516, #1525, #1526)
- Align the PR template with the TL;DR / user story / scenario structure (#1529)
- Let PR Hygiene post its verdicts to the dashboard (#1634)
- Update CI actions and PR Hygiene pins (#1505, #1508, #1510, #1511, #1514, #1517, #1518, #1519, #1521, #1528, #1533, #1557, #1571, #1611, #1612, #1632, #1633, #1635, #1636)

## [2.0.0-dev.3] - 2026-11-17

### Migration Notes

- `consensus.peer-query-maj23-sleep-duration` (default 2s) also paces round state re-announcements and the redelivery of votes and commits a peer has not acknowledged; raising it slows recovery from lost consensus messages (#1598, #1599, #1624)
- When a peer's outbound queue is full, consensus state-channel messages to that peer are dropped instead of blocking delivery to other peers; drops are counted in `router_channel_queue_dropped_msgs` with `ch_id="32"` (#1625)

### Protocol Versions

- ABCI stays 1.5.0, P2P protocol stays 11 and block protocol stays 14: no message, field or block-format changes; nodes send existing consensus messages more often, and receivers ignore round state copies that do not advance (#1598, #1599, #1624)

### Bug Fixes

- Re-announce round state to each peer periodically, so a peer that missed an announcement still receives proposals (#1598)
- Stop a previous-height precommit from marking the peer's current-height votes as received (#1601)
- Resend same-round votes the peer never acknowledged (#1599)
- Resend a commit the peer has not acknowledged (#1624)
- Stop a congested peer from stalling consensus round-state gossip to other peers (#1625)

### Documentation

- Document running targeted tests with BLS cgo flags (#1622)

### Miscellaneous Tasks

- Assign merged pull requests to their release line's milestone (#1619)

## [2.0.0-dev.2] - 2026-11-12

### Migration Notes

- The Docker entrypoint waits for Tenderdash to finish its shutdown after forwarding a signal, so `--shutdown-timeout` (default 30s) now applies in containers; give `docker stop`/orchestrators a longer grace period than Docker's 10s default to avoid a SIGKILL during cleanup (#1607)
- The generated Go type `blocksync.BlockResponse.Block` is `[]byte` (the serialized block) instead of `*types.Block`; the wire format is unchanged (#1595)
- New `consensus_block_sync_apply_stage_duration` stage `decode` and `state_block_apply_stage_duration` stage `process_proposal_prevalidate` (#1595, #1616)

### Protocol Versions

- ABCI stays 1.5.0, P2P protocol stays 11 and block protocol stays 14: `BlockResponse.block` changes from an embedded block message to its bytes, which is the same encoding on the wire (#1595)

### Bug Fixes

- Validate a proposed block against the committed state before `ProcessProposal`, so a block that does not continue the chain gets a nil prevote without reaching the application; WAL replay judges proposal timeliness again (#1616)
- Serve block sync blocks as the bytes they were committed with, so blocks with unknown fields or non-canonical encoding can be synced (#1595)
- Hand over from block sync to consensus at the chain tip despite peers claiming heights they do not serve (#1618)
- Stop a JSON-RPC batch whose caller has disconnected (#1610)
- Wait for Tenderdash to exit after the Docker entrypoint forwards a signal (#1607)

### Documentation

- Version releases by RPC, ABCI, P2P/consensus and block-format contracts (#1603)
- Document proposer liveness and round skipping (#1606)

### Build

- Update Go to 1.27.4 (#1617)
- Bump golang.org/x/sync to 0.25.0 (#1614)
- Bump golang.org/x/sys to 0.50.0 (#1613)
- Bump github.com/oasisprotocol/oasis-core/go to 0.2604.0 (#1615)

### Miscellaneous Tasks

- Make `dev` the only development branch (#1608)
- Check Markdown links on every PR and fix dead links (#1609)
- Update CI actions (#1611, #1612)

## [2.0.0-dev.1] - 2026-11-09

### Breaking Changes

- Consensus: new `CONSENSUS_VERSION_2` (proposer liveness and round skipping); once a chain enables it, only nodes running this version or later can follow it, so every node must upgrade before activation (#1572)
- RPC: `broadcast_tx*` return the original `CheckTx` rejection, not "Tx already exists in cache", for resubmitted invalid transactions when `keep-invalid-txs-in-cache` is enabled (#1530)
- RPC: `broadcast_evidence` returns `ErrEvidenceDisabled` while the committed `evidence.max_bytes` is zero (#1547)

### Migration Notes

- `types.PrivValidator` gains `SignProposerHeartbeat` and `SignRoundSkipVote`; signer implementations outside this repository must add them (#1572)
- Exported database APIs use Tenderdash's own `libs/db` interfaces; custom providers must update imports and `Batch`/`Iterator` return types (#1551)
- The PostgreSQL event sink and `tx-index.psql-conn` are removed; select `kv` or `null` indexing explicitly (#1553)
- Invalid P2P configuration prevents startup; an explicit zero `incoming-connection-window` is rejected (#1550)
- `ExtendVote` responses with `DEFAULT` vote extensions are rejected with a clear error; they previously crashed the signer or produced votes peers rejected (#1565)
- The CLI waits up to `--shutdown-timeout` (default 30s) for cleanup after cancellation; supervisors need a longer termination grace period, and embedded `service` callers must `Stop` then `Wait` (#1513)
- The Go module path stays `github.com/dashpay/tenderdash`, so Go tooling does not resolve `v2.x` tags; Go consumers pin commit pseudo-versions

### Protocol Versions

- ABCI 1.5.0: consensus params add `CONSENSUS_VERSION_2` and the `proposer_heartbeat`/`proposer_silence` timeouts (#1572)
- P2P protocol 11: new `ProposerHeartbeat`, `RoundSkipVote` and `RoundSkipCertificate` state-channel messages, sent only on chains at consensus version 2 (#1572)
- Block protocol stays 14

### Features

- Hand a silent proposer's idle round to the next proposer; activated by consensus version 2, which every node must support before a chain enables it (#1572)
- Follow live chain evidence settings (#1547)

### Bug Fixes

- Validate a fresh block's proposer before prevoting (#1527)
- Never extend a relock precommit without `ProcessProposal` for the round (#1523)
- Propose a freshly built block without a POL round (#1564)
- Verify commit vote extensions before a commit is taken (#1520)
- Replay blocks with their historical quorum (#1567)
- Enforce peer penalties and validate network settings (#1550)
- Stop router dialing when the context deadline expires (#1588)
- Trim the simple priority queue on every push (#1596)
- Keep healthy block sync peers during slow local application (#1548)
- Schedule block sync peers by active response service (#1549)

### Refactor

- Own GoLevelDB and memory database adapters (#1551)
- Remove the PostgreSQL event sink (#1553)

### Documentation

- Add a source-derived consensus protocol specification (#1562)
- Migrate generated documentation to mdBook (#1585)
- Align consensus references and guides with current behavior (#1586)

### Testing

- Exercise block sync during slow local application (#1560)
- Wait for goroutines before first-commit cleanup (#1507)

### Build

- Use supported Alpine 3.24 Docker bases (#1591)
- Bump google.golang.org/grpc to 1.85.0 (#1580)
- Bump github.com/fxamacker/cbor/v2 to 2.10.0 (#1539, #1579)
- Bump github.com/prometheus/common to 0.73.1 (#1542, #1581)
- Bump github.com/prometheus/client_golang to 1.25.0 (#1538)
- Bump github.com/oasisprotocol/oasis-core/go to 0.2603.0 (#1531)
- Bump github.com/bufbuild/buf to 1.75.0 (#1556, #1570)

### Miscellaneous Tasks

- Replace the release script and GoReleaser workflow with the Dash Platform release process (#1552)
- Align dev checks and Docker release versions; manual Docker runs build only existing release tags (#1594)
- Build and test on Ubuntu 26.04 (#1590)
- Pin Docker workflow actions to commit SHAs and restrict token permissions (#1589)
- Replace Janitor with native PR concurrency (#1592)
- Migrate proto lint to buf-action (#1561)
- Pin golangci-lint to v2.14.0 and migrate to gomodguard_v2 (#1524)
- Run Claudius reviews after green tests, on push or label (#1512, #1516, #1525, #1526)
- Align the PR template with the TL;DR / user story / scenario structure (#1529)
- Update CI actions and PR Hygiene pins (#1505, #1508, #1510, #1511, #1514, #1522, #1528, #1533, #1557, #1571)

## [1.8.2] - 2026-10-30

### Bug Fixes

- Disable MPTCP listeners by default (#1573)
- Update vulnerable Go dependencies (#1574)

### Miscellaneous Tasks

- Update Go to 1.27.3 (#1575)

## [1.8.1] - 2026-09-23

### Bug Fixes

- Preserve catch-up allowance for rejected votes (#1479)
- Preserve in-flight finalization during handover (#1488)
- Bound asynchronous transaction broadcasts (#1478)
- Unblock chunk delivery during sync teardown (#1489)
- Correlate consensus parameter replies with pending requests (#1491)
- Reconnect persistent peers at outgoing capacity (#1490)
- Allow node startup retry after listener failure (#1494)
- Bound retained snapshot discovery resources (#1492)
- Prevent sync handover and restart failures (#1500)

### Testing

- Check large transaction batches without assuming order (#1493)

### Build

- Bump golang.org/x/crypto from 0.56.0 to 0.57.0 (#1472)
- Bump golang.org/x/term from 0.45.0 to 0.46.0 (#1471)
- Bump golang.org/x/net from 0.58.0 to 0.59.0 (#1470)
- Bump github.com/bufbuild/buf from 1.72.0 to 1.73.0 (#1469)
- Bump docker/build-push-action from 7.3.0 to 7.4.0 (#1501)
- Bump docker/setup-buildx-action from 4.3.0 to 4.4.1 (#1502)
- Bump github.com/fxamacker/cbor/v2 from 2.9.3 to 2.9.4 (#1504)

### Ci

- Re-pin PR Hygiene to read each pull request once (#1480)
- Wake PR Hygiene only for a comment that can change the answer (#1481)
- Re-pin PR Hygiene to clone this repository only on its sweep (#1482)
- Re-pin PR Hygiene to require a green build before asking a human (#1483)
- PR Hygiene is the merge gate; CODEOWNERS carries no rules (#1486)
- Re-pin PR Hygiene for state labels and /skip-bots (#1487)
- Re-pin PR Hygiene for the checklist in the description (#1495)
- Re-pin PR Hygiene so a bot line says everything about that bot (#1496)
- Re-pin PR Hygiene to ask a flaky read once more (#1497)
- Re-pin PR Hygiene for one name for the author limit (#1498)
- Add Claudius AI code review workflow (#1499)

## [1.8.0] - 2026-09-16

### Bug Fixes

- Block ID validation and proposal handling (#1439)
- Do not apply a commit whose block we no longer hold (#1437)
- Apply late commits for completed blocks (#1441)
- Full-node privval error, backfill failure visibility, docs refresh (#1425)
- Bound catch-up block-part resends and restore round timeouts in reactor test (#1418)
- Report the offending height, not the parsed zero
- Format the node-ID resolver address with JoinHostPort
- Detect lint base and pass CGO flags to local gates
- Bound backfill backpressure, spare honest peers on extension-count mismatch, patch grpc CVE (#1451)
- Harden remote input handling (#1442)
- Recover committed blocks across stale proposals and round changes (#1415)
- [**breaking**] Require configured WebSocket origins (#1453)
- Don't propose at historical heights after a bad block-sync handover (#1416)
- Wire the never-connected state sync metrics into /status (#1426)
- Initialize peer routing before publishing readiness (#1464)
- Restore state sync and fix the p2p startup race that slow the test networks (#1460)

### Documentation

- File post-1.7.0 entries under 1.8.0

### Features

- Route PR reviews through shared ownership policy (#1455)
- Let the application ask for the next block without waiting for transactions (#1466)

### Miscellaneous Tasks

- Bump Go to 1.27.1 (#1438)
- Bump Go to 1.26.6 (#1417)
- Merge v1.8-dev into synchronization branch
- Merge v1.7-dev into v1.8-dev
- Update changelog and version to 1.8.0

### Performance

- Per-stage apply histograms and an unsafe-no-fsync switch for profiling (#1430)
- Verify a commit once, not again as the next block's LastCommit (#1427)

### Testing

- Freeze clocks in vote rate burst tests (#1454)
- Deflake TestWALRoundsSkipper (#1457)

### Build

- Bump docker/login-action from 4.5.2 to 4.6.0 (#1407)
- Bump docker/setup-buildx-action from 4.2.0 to 4.3.0 (#1424)
- Bump github.com/fxamacker/cbor/v2 from 2.9.2 to 2.9.3 (#1421)
- Bump google.golang.org/grpc from 1.82.1 to 1.83.2 (#1433)
- Bump github.com/golangci/golangci-lint/v2 (#1432)
- Bump github.com/go-pkgz/jrpc from 0.4.0 to 0.4.2 (#1423)
- Make the lint target reproduce the CI gate
- Drop the unused BASE_BRANCH variable
- Bump golang.org/x/time from 0.15.0 to 0.16.0 (#1445)
- Bump golang.org/x/crypto from 0.55.0 to 0.56.0 (#1446)
- Bump golang.org/x/sys from 0.47.0 to 0.48.0 (#1449)
- Bump github.com/prometheus/common from 0.70.1 to 0.71.0 (#1447)
- Bump github.com/prometheus/client_model from 0.6.2 to 0.6.3 (#1448)
- Bump golang.org/x/sync from 0.22.0 to 0.23.0 (#1444)
- Sync Makefile golangci-lint pin with CI (v2.12 -> v2.13)

### Ci

- Vet every package, including the ones no workflow builds
- Replace abandoned github/super-linter fork with upstream, pinned by SHA (#1450)
- Re-pin the shared review engine and drop the redundant input (#1461)
- Re-pin PR Hygiene and adopt the suite name (#1462)
- Re-pin PR Hygiene (#1463)
- Cut avoidable setup time from the e2e workflow (#1459)
- Re-pin PR Hygiene (#1465)
- Restore the Go cache in build, govulncheck and check-generated (#1458)
- Re-pin PR Hygiene (#1467)
- Re-pin PR Hygiene to cut its GitHub request volume (#1468)
- Re-pin PR Hygiene so the sweep reaches every pull request (#1473)
- Re-pin PR Hygiene so its runs queue instead of cancelling (#1474)

## [1.7.0] - 2026-08-17

### Bug Fixes

- Don't punish peers for duplicate block responses (#1393)
- Survive transient peer failures and stalls (#1396)
- Drop the unsafe commit-timeout override knobs (#33)
- Bound inbound peer-supplied values (#19)
- Verify the commit before persisting a backfilled header (#31)
- Reject unknown vote-extension types in Commit.ValidateBasic (#32)
- Attribute a light block that will not decode to the peer that sent it
- Do not disconnect a peer this build merely cannot decode
- Give each commit refusal the severity its own cause earns
- Stop killing the node on late and duplicate responses
- Tie retained request IDs to in-flight requests, not throughput
- Remember cancelled requests too, not just timed-out ones
- Stop a status refresh from erasing a peer's request state
- Give the peer store one synchronisation domain
- Judge a stall by who holds the block, not by advertised height
- Don't wait on a peer that can never be asked again
- Bound the responses held waiting on a missing height
- Bound the backlog by what it costs, not only by how many

### Documentation

- State the backlog ceiling as a formula, and make it true
- Anchor the backlog ceiling on what a peer may send
- File the upgrade notes under v1.7.0
- Write alert labels as block mappings

### Features

- Bound and fairly share peer verification work (vote-flood DoS, phase 1) (#17)

### Miscellaneous Tasks

- Bump Go to 1.26.5 (#1395)
- Update changelog and version to 1.7.0

### Performance

- Remove redundant work from the block apply path (#1394)

### Styling

- Satisfy the lint gate on the code this branch adds
- Clear the last findings this branch adds
- Clear the six findings the working lint gate reports

### Testing

- Pin peer attribution for an undecodable commit, which #17 could not
- Meter the data-channel limit tests against a frozen clock

### Build

- Bump docker/login-action from 4.2.0 to 4.4.0 (#1378)
- Bump docker/setup-buildx-action from 4.1.0 to 4.2.0 (#1380)
- Bump docker/build-push-action from 7.2.0 to 7.3.0 (#1379)
- Bump google.golang.org/grpc from 1.82.0 to 1.82.1 (#1392)
- Bump golang.org/x/sync from 0.21.0 to 0.22.0 (#1387)
- Bump github.com/adlio/schema from 1.5.0 to 1.5.1 (#1381)
- Bump golang.org/x/sys from 0.46.0 to 0.47.0 (#1384)
- Bump github.com/creachadair/atomicfile from 0.4.1 to 0.4.2 (#1388)
- Bump docker/login-action from 4.4.0 to 4.5.2 (#1400)
- Bump actions/stale from 10 to 11 (#1401)
- Bump golang.org/x/crypto from 0.53.0 to 0.54.0 (#1383)
- Bump golang.org/x/net from 0.56.0 to 0.57.0 (#1385)
- Bump github.com/prometheus/client_golang (#1398)
- Bump github.com/bufbuild/buf from 1.71.0 to 1.72.0 (#1397)
- Bump actions/setup-go from 6.5.0 to 7.0.0 (#1390)
- Stamp the version the linker can actually see

### Ci

- Give golangci-lint the history its diff needs
- Filter new issues against the base branch directly
- Stop only-new-issues and --new-from-rev fighting each other

## [1.6.0] - 2026-06-26

### Bug Fixes

- Improve address validation rules (#1245)
- Validate vote validator index against the active validator set (#1329)
- Guard nil/out-of-range validator lookup in vote index validation (#1331)
- Validate quorum threshold against canonical LLMQ type (#1314) (#1328)
- Guard nil receiver in ValidatorSet.Size/TotalVotingPower (follow-up to #1331) (#1334)
- Guard concurrent access to the tx index (#1341)
- Fix concurrency bugs behind chronic CI flakes (#1340)
- Input validation and bounds checks (#1342)
- Correctness and robustness in client verification (#1353)
- Validate chain ID and reject invalid ephemeral keys (#1344)
- Add input validation and request bounds (#1343)
- Propagate tx indexer database errors (#1357)
- Remove dead websocket-disconnect eventBus cleanup (#1354)
- Validate peer block and status responses (#1355)
- Format light-provider height errors and document chunk-ID integrity (#1358)
- Bound inbound connection tracking (#1356)
- Restore ABCI IP-based peer filter dropped in #1248 (GO-004) (#1364)
- Resend catch-up block parts to prevent lagging-peer wedge (#1365)
- Prevent TempDir cleanup race in TestHandshakeReplayNone (#1367)
- Prevent vote-extension count mismatch from halting consensus (SEC-001) (#1362)
- Make evidence sync resilient to peer-routing race (#1366)

### Documentation

- Adjust CONTRIBUTING and similar documentation with AGENTS (#1252)
- Replace dead ethereum/wiki Proof-of-Stake-FAQ link (#1338)

### Features

- Allowlist-only limits connection only to allowed nodes (#1248)
- Better error handling for access denied errors (#1249)
- Add --no-wait/--finalize/--non-interactive flags for agent-driven releases (#1360)

### Miscellaneous Tasks

- Add AI agent instructions and streamline style guide (#1250)
- Update Go to 1.25.7 and bump dependencies (#1258)
- Bump grpc, golangci-lint, atomicfile, build-push-action, bls-signatures (#1263)
- Fix release.sh bugs and rewrite RELEASES.md (#1336)
- Update changelog and version to 1.6.0-dev.1 (#1337)
- Disable CodeRabbit automatic reviews (#1345)
- Update changelog and version to 1.6.0-dev.2 (#1361)
- Update changelog and version to 1.6.0-dev.3 (#1372)
- Update changelog and version to 1.6.0

### Refactor

- Replace creachadair/taskgroup with x/sync/errgroup and ban it (#1333)

### Testing

- Stabilize flaky tests (rate-limit, evidence, privval-tcp) (#1339)
- Stabilize four flaky CI tests (#1352)

### Build

- Bump github.com/lib/pq from 1.10.9 to 1.11.1
- Bump docker/login-action from 3.6.0 to 3.7.0
- Bump github.com/lib/pq from 1.11.1 to 1.11.2 (#1253)
- Bump github.com/bufbuild/buf from 1.65.0 to 1.66.0 (#1265)
- Bump goreleaser/goreleaser-action from 6 to 7 (#1264)
- Bump github.com/adlio/schema from 1.3.9 to 1.4.0 (#1266)
- Bump actions/download-artifact from 7 to 8 (#1268)
- Bump actions/upload-artifact from 6 to 7 (#1270)
- Bump actions/setup-go from 6.2.0 to 6.3.0 (#1269)
- Bump docker/metadata-action from 5 to 6 (#1275)
- Bump github.com/golangci/golangci-lint/v2 (#1276)
- Bump golang.org/x/sys from 0.41.0 to 0.42.0 (#1277)
- Bump github.com/sasha-s/go-deadlock from 0.3.6 to 0.3.7 (#1280)
- Bump docker/setup-buildx-action from 3.12.0 to 4.0.0 (#1273)
- Bump docker/build-push-action from 6.19.2 to 7.0.0 (#1271)
- Bump docker/login-action from 3.7.0 to 4.0.0 (#1272)
- Bump golang.org/x/time from 0.14.0 to 0.15.0 (#1281)
- Bump github.com/bufbuild/buf from 1.66.0 to 1.66.1 (#1278)
- Bump google.golang.org/grpc from 1.79.1 to 1.79.2 (#1279)
- Bump styfle/cancel-workflow-action from 0.13.0 to 0.13.1 (#1282)
- Bump golang.org/x/term from 0.40.0 to 0.41.0 (#1285)
- Bump golang.org/x/net from 0.51.0 to 0.52.0 (#1284)
- Upgrade Go toolchain from 1.25.7 to 1.26.4 (#1287)
- Bump google.golang.org/grpc from 1.79.2 to 1.81.1 (#1326)
- Bump golang.org/x/net from 0.52.0 to 0.55.0 (#1323)
- Bump docker/login-action from 4.0.0 to 4.2.0 (#1317)
- Bump github.com/fxamacker/cbor/v2 from 2.9.0 to 2.9.2 (#1305)
- Bump golangci/golangci-lint-action from 9.2.0 to 9.2.1 (#1319)
- Bump golang.org/x/crypto from 0.51.0 to 0.53.0 (#1325)
- Bump docker/build-push-action from 7.0.0 to 7.2.0 (#1318)
- Bump github.com/rs/zerolog from 1.34.0 to 1.35.1 (#1306)
- Bump docker/setup-buildx-action from 4.0.0 to 4.1.0 (#1320)
- Bump github.com/golangci/golangci-lint/v2 (#1311)
- Bump github.com/bufbuild/buf from 1.66.1 to 1.70.0 (#1321)
- Bump github.com/quic-go/quic-go (#1332)
- Bump pgregory.net/rapid from 1.2.0 to 1.3.0 (#1349)
- Bump github.com/prometheus/common from 0.67.5 to 0.68.1 (#1348)
- Bump github.com/oasisprotocol/oasis-core/go (#1346)
- Bump github.com/btcsuite/btcd/btcec/v2 from 2.3.6 to 2.5.0 (#1351)
- Bump github.com/adlio/schema from 1.4.0 to 1.5.0 (#1350)
- Bump golang.org/x/net from 0.55.0 to 0.56.0 (#1347)
- Remove Windows support (unsupported platform) (#1363)
- Bump github.com/prometheus/common from 0.68.1 to 0.69.0 (#1370)
- Bump actions/checkout from 6 to 7 (#1368)
- Bump github.com/bufbuild/buf from 1.70.0 to 1.71.0 (#1369)
- Bump github.com/opencontainers/runc (#1371)
- Bump golangci/golangci-lint-action from 9.2.1 to 9.3.0 (#1374)
- Bump actions/setup-go from 6.3.0 to 6.5.0 (#1375)
- Bump google.golang.org/grpc from 1.81.1 to 1.82.0 (#1376)

### Ci

- Add govulncheck vulnerability scanning (#1335)

## [1.5.4] - 2026-01-28

### Bug Fixes

- Ignore invalid peer db records (#1243)

### Miscellaneous Tasks

- Update changelog and version to 1.5.4

### Build

- Bump the npm_and_yarn group across 1 directory with 26 updates (#1239)

## [1.5.3] - 2026-01-27

### Miscellaneous Tasks

- Update changelog and version to 1.5.3

### Build

- Id command fails to lookup uid 100 (#1236)
- Bump golang to 1.25.6, alpine to 3.23, bls-signatures to 1.3.6 (#1237)
- Bump github.com/opencontainers/runc (#1238)

## [1.5.2] - 2026-01-27

### Bug Fixes

- Docker build fails when base image has no klogd user (#1205)

### Miscellaneous Tasks

- Update changelog and version to 1.5.2

### Refactor

- More granular rpc error codes (#1206)

### Testing

- Fix flaky validator set changes test (#1204)
- Fix flaky TestReactor_NoBlockResponse (#1203)

### Build

- Bump golang.org/x/term from 0.35.0 to 0.36.0 (#1184)
- Bump google.golang.org/grpc from 1.75.1 to 1.76.0 (#1187)
- Bump github.com/creachadair/atomicfile from 0.3.8 to 0.4.0 (#1190)
- Bump actions/download-artifact from 5 to 6 (#1192)
- Bump actions/upload-artifact from 4 to 5 (#1191)
- Bump golangci/golangci-lint-action from 8.0.0 to 9.0.0 (#1195)
- Bump golang.org/x/sync from 0.17.0 to 0.18.0 (#1199)
- Bump github.com/creachadair/taskgroup from 0.14.0 to 0.14.2 (#1194)
- Bump golang.org/x/time from 0.13.0 to 0.14.0 (#1183)
- Bump github.com/btcsuite/btcd/btcec/v2 from 2.3.5 to 2.3.6 (#1193)
- Bump golang.org/x/crypto from 0.42.0 to 0.44.0 (#1200)
- Bump golang to 1.25.4 (#1202)
- Bump golang.org/x/net from 0.44.0 to 0.47.0 (#1196)
- Bump github.com/oasisprotocol/oasis-core/go from 0.2505.0 to 0.2507.0 (#1201)
- Bump github.com/golangci/golangci-lint/v2 from 2.5.0 to 2.6.1 (#1197)
- Bump github.com/bufbuild/buf from 1.57.2 to 1.59.0 (#1189)
- Bump github.com/bufbuild/buf from 1.59.0 to 1.60.0 (#1214)
- Bump google.golang.org/grpc from 1.76.0 to 1.77.0 (#1213)
- Bump golang.org/x/crypto from 0.44.0 to 0.45.0 (#1212)
- Bump github.com/oasisprotocol/oasis-core/go (#1211)
- Bump actions/checkout from 5 to 6 (#1209)
- Bump actions/setup-go from 6.0.0 to 6.1.0 (#1207)
- Bump styfle/cancel-workflow-action from 0.12.1 to 0.13.0 (#1229)
- Bump docker/setup-buildx-action from 3.11.1 to 3.12.0 (#1227)
- Bump actions/upload-artifact from 5 to 6 (#1223)
- Bump actions/download-artifact from 6 to 7 (#1222)
- Bump actions/checkout to from 2 to 6 (#1230)
- Bump github.com/BurntSushi/toml from 1.5.0 to 1.6.0 (#1228)
- Bump golang.org/x/crypto from 0.45.0 to 0.46.0 (#1226)
- Bump golangci/golangci-lint-action from 9.0.0 to 9.2.0 (#1217)
- Bump golang.org/x/sync from 0.18.0 to 0.19.0 (#1218)
- Bump golang.org/x/net from 0.47.0 to 0.48.0 (#1225)
- Bump github.com/spf13/cobra from 1.10.1 to 1.10.2 (#1221)
- Bump github.com/golangci/golangci-lint/v2 (#1219)
- Bump github.com/oasisprotocol/oasis-core/go (#1216)
- Bump github.com/go-pkgz/jrpc from 0.3.1 to 0.4.0 (#1220)
- Bump actions/setup-go from 6.1.0 to 6.2.0 (#1231)
- Bump google.golang.org/grpc from 1.77.0 to 1.78.0 (#1232)
- Bump github.com/bufbuild/buf from 1.60.0 to 1.64.0 (#1233)

## [1.5.1] - 2025-10-01

### Bug Fixes

- Blockstore.db permission denied after upgrade (#1179)
- Potential deadlock in updateMonitor (#1176)

### Build

- Bump docker/login-action from 3.5.0 to 3.6.0 (#1178)

## [1.5.0] - 2025-09-24

### Bug Fixes

- Statesync is unstable and doesn't time out (#1059)
- Retry dash core requests when they fail (#1139)

### Features

- Filter unconfirmed txs by tx hash (#1053)
- Allow defining validator power threshold in consensus params (#1052)
- Rollback --store flag to to include block store in rollback (#1137)

### Miscellaneous Tasks

- Update changelog and version to 1.5.0-dev.1 (#1101)
- Update changelog and version to 1.5.0-dev.2 (#1108)
- Remove shumkov from CODEOWNERS (#1119)
- Update secp256k1 to use new version of btcsuite/btcd/btcec/v2 (#1118)
- Update changelog and version to 1.5.0-dev.3 (#1140)
- Update changelog and version to 1.5.0

### Build

- Optional jobs must report success to merge PR (#993)
- Bump actions/setup-go from 5.1.0 to 5.2.0 (#1003)
- Bump docker/setup-buildx-action from 3.7.1 to 3.8.0 (#1007)
- Bump google.golang.org/grpc from 1.68.1 to 1.69.0 (#1006)
- Bump golang.org/x/crypto from 0.30.0 to 0.31.0 (#1005)
- Bump google.golang.org/grpc from 1.69.0 to 1.69.4 (#1025)
- Bump docker/build-push-action from 6.10.0 to 6.11.0 (#1023)
- Bump golang.org/x/net from 0.32.0 to 0.34.0 (#1021)
- Bump golang.org/x/term from 0.27.0 to 0.28.0 (#1016)
- Bump github.com/creachadair/atomicfile from 0.3.6 to 0.3.7 (#1015)
- Bump golang.org/x/time from 0.8.0 to 0.9.0 (#1020)
- Bump github.com/creachadair/tomledit from 0.0.23 to 0.0.27 (#1019)
- Bump github.com/golangci/golangci-lint from 1.62.2 to 1.63.4 (#1018)
- Bump github.com/vektra/mockery/v2 from 2.50.0 to 2.50.4 (#1017)
- Bump github.com/prometheus/common from 0.61.0 to 0.62.0 (#1031)
- Bump docker/build-push-action from 6.11.0 to 6.12.0 (#1029)
- Bump golangci/golangci-lint-action from 6.1.1 to 6.2.0 (#1028)
- Bump github.com/bufbuild/buf from 1.47.2 to 1.50.0 (#1027)
- Bump github.com/jonboulle/clockwork from 0.3.0 to 0.5.0 (#1032)
- Bump github.com/go-pkgz/jrpc from 0.2.0 to 0.3.1 (#1033)
- Bump actions/setup-go from 5.2.0 to 5.3.0 (#1035)
- Bump docker/build-push-action from 6.12.0 to 6.13.0 (#1036)
- Bump google.golang.org/grpc from 1.69.4 to 1.70.0 (#1037)
- Bump alpine to 3.21, golang to 1.23.6 (#1042)
- Bump golang.org/x/sync from 0.10.0 to 0.11.0 (#1050)
- Bump golang.org/x/term from 0.28.0 to 0.29.0 (#1051)
- Bump golang.org/x/time from 0.9.0 to 0.10.0 (#1048)
- Bump docker/setup-buildx-action from 3.8.0 to 3.9.0 (#1046)
- Bump golangci/golangci-lint-action from 6.2.0 to 6.3.2 (#1045)
- Bump github.com/cometbft/cometbft-db from 1.0.1 to 1.0.3 (#1044)
- Bump github.com/oasisprotocol/oasis-core/go (#1047)
- Bump golang.org/x/crypto from 0.32.0 to 0.33.0 (#1049)
- Replace gogo/protobuf with cosmos/gogoproto (#1054)
- Bump golangci/golangci-lint-action from 6.3.2 to 6.5.0 (#1058)
- Bump golang.org/x/net from 0.34.0 to 0.35.0 (#1055)
- Bump github.com/spf13/cobra from 1.8.1 to 1.9.1 (#1056)
- Bump github.com/golangci/golangci-lint (#1057)
- Bump docker/build-push-action from 6.13.0 to 6.14.0 (#1063)
- Bump github.com/prometheus/client_golang (#1062)
- Bump github.com/google/go-cmp from 0.6.0 to 0.7.0 (#1060)
- Bump golang.org/x/crypto from 0.33.0 to 0.34.0 (#1061)
- Bump docker/setup-buildx-action from 3.9.0 to 3.10.0 (#1064)
- Bump docker/build-push-action from 6.14.0 to 6.15.0 (#1065)
- Update actions/cache in gha (#1070)
- Bump golang.org/x/crypto from 0.34.0 to 0.35.0 (#1069)
- Bump github.com/golangci/golangci-lint (#1068)
- Bump github.com/cometbft/cometbft-db from 1.0.3 to 1.0.4 (#1067)
- Bump pgregory.net/rapid from 0.4.8 to 1.2.0 (#1066)
- Bump golang.org/x/net from 0.35.0 to 0.37.0 (#1073)
- Bump google.golang.org/grpc from 1.70.0 to 1.71.0 (#1071)
- Bump github.com/prometheus/client_golang (#1072)
- Bump golang.org/x/time from 0.10.0 to 0.11.0 (#1076)
- Bump docker/login-action from 3.2.0 to 3.4.0 (#1078)
- Bump actions/setup-go from 5.3.0 to 5.4.0 (#1079)
- Bump github.com/creachadair/tomledit from 0.0.27 to 0.0.28 (#1083)
- Bump github.com/prometheus/common from 0.62.0 to 0.63.0 (#1085)
- Bump github.com/BurntSushi/toml (#1081)
- Bump github.com/spf13/viper from 1.19.0 to 1.20.1 (#1091)
- Bump golangci/golangci-lint-action from 6.5.0 to 7.0.0 (#1080)
- Bump github.com/creachadair/atomicfile from 0.3.7 to 0.3.8 (#1082)
- Bump google.golang.org/grpc from 1.71.0 to 1.71.1 (#1098)
- Bump golang.org/x/term from 0.30.0 to 0.31.0 (#1096)
- Bump github.com/rs/zerolog from 1.29.0 to 1.34.0 (#1087)
- Bump github.com/prometheus/client_golang (#1097)
- Bump golang.org/x/net from 0.37.0 to 0.39.0 (#1095)
- Bump github.com/golangci/golangci-lint (#1088)
- Bump github.com/fxamacker/cbor/v2 from 2.4.0 to 2.8.0 (#1103)
- Bump github.com/prometheus/client_model from 0.6.1 to 0.6.2 (#1104)
- Bump google.golang.org/grpc from 1.71.1 to 1.72.0 (#1105)
- Bump github.com/bufbuild/buf from 1.50.0 to 1.53.0 (#1102)
- Update go to 1.24.2 (#1106)
- Major update of mockery to 3.2.4 (#1107)
- Bump github.com/oasisprotocol/oasis-core/go (#1089)
- Bump github.com/oasisprotocol/oasis-core/go (#1110)
- Bump docker/build-push-action from 6.15.0 to 6.16.0 (#1109)
- Bump golangci/golangci-lint-action from 7.0.0 to 8.0.0 (#1112)
- Bump golang.org/x/sync from 0.13.0 to 0.14.0 (#1111)
- Bump actions/setup-go from 5.4.0 to 5.5.0 (#1116)
- Bump bls-signatures go-grpc-* weightedrand snappy x/net x/crypto buf and others (#1117)
- Bump docker/build-push-action from 6.16.0 to 6.17.0 (#1123)
- Bump google.golang.org/grpc from 1.72.0 to 1.72.2 (#1124)
- Bump github.com/prometheus/common from 0.63.0 to 0.64.0 (#1120)
- Bump github.com/oasisprotocol/oasis-core/go (#1125)
- Bump golang.org/x/time from 0.11.0 to 0.12.0 (#1131)
- Bump google.golang.org/grpc from 1.72.2 to 1.73.0 (#1129)
- Bump docker/build-push-action from 6.17.0 to 6.18.0 (#1126)
- Bump golang.org/x/crypto from 0.38.0 to 0.39.0 (#1130)
- Bump golang.org/x/sync from 0.14.0 to 0.15.0 (#1128)
- Bump docker/setup-buildx-action from 3.10.0 to 3.11.1 (#1136)
- Bump github.com/prometheus/common from 0.64.0 to 0.65.0 (#1135)
- Bump github.com/oasisprotocol/oasis-core/go (#1134)
- Bump github.com/bufbuild/buf from 1.54.0 to 1.55.1 (#1133)
- Bump github.com/adlio/schema from 1.3.6 to 1.3.9 (#1147)
- Bump docker/login-action from 3.4.0 to 3.5.0 (#1149)
- Bump actions/checkout from 4 to 5 (#1153)
- Bump golang.org/x/net from 0.41.0 to 0.43.0 (#1156)
- Bump github.com/spf13/cobra from 1.9.1 to 1.10.1 (#1160)
- Bump actions/setup-go from 5.5.0 to 6.0.0 (#1162)
- Bump actions/github-script from 6 to 8 (#1163)
- Bump actions/download-artifact from 4 to 5 (#1154)
- Bump github.com/creachadair/taskgroup from 0.13.2 to 0.14.0 (#1151)
- Bump github.com/bufbuild/buf from 1.55.1 to 1.57.0 (#1158)
- Bump github.com/spf13/viper from 1.20.1 to 1.21.0 (#1173)
- Bump github.com/oasisprotocol/oasis-core/go (#1170)
- Bump actions/stale from 9 to 10 (#1169)
- Bump golang.org/x/time from 0.12.0 to 0.13.0 (#1168)
- Bump github.com/sasha-s/go-deadlock from 0.3.5 to 0.3.6 (#1172)
- Bump google.golang.org/grpc from 1.73.0 to 1.75.0 (#1157)
- Bump github.com/stretchr/testify from 1.10.0 to 1.11.1 (#1161)
- Bump github.com/prometheus/common from 0.65.0 to 1.20.99 (#1171)
- Bump github.com/prometheus/client_golang from 1.22.0 to 1.23.2 (#1164)
- Bump github.com/bufbuild/buf from 1.57.0 to 1.57.2 (#1175)
- Bump github.com/creachadair/tomledit from 0.0.28 to 0.0.29 (#1174)
- Update go to 1.25.1 and other dependencies (#1167)

## [1.4.0] - 2024-12-11

### Bug Fixes

- Validators endpoint fail during quorum rotation (#959)
- Node stalled after client has stopped (#1001)

### Miscellaneous Tasks

- [**breaking**] Docker log to stdout and minor logging tweaks (#951)
- Tune stale and dependabot settings (#967)
- Update changelog and version to 1.4.0

### Refactor

- [**breaking**] Remove support for cleveldb, boltdb, rocksdb, badgerdb (#974)

### Testing

- Update mockery configuration and regenerate mocks (#955)

### Build

- Bump actions/setup-go from 5.0.1 to 5.1.0 (#965)
- Bump github.com/creachadair/taskgroup from 0.3.2 to 0.12.0 (#961)
- Bump github.com/prometheus/common from 0.37.0 to 0.60.1 (#964)
- Bump github.com/oasisprotocol/oasis-core/go (#962)
- Replace tendermint/tm-db with cometbft/cometbft-db (#973)
- Bump golang.org/x/sync from 0.8.0 to 0.9.0 (#976)
- Bump github.com/creachadair/taskgroup from 0.12.0 to 0.13.2 (#986)
- Bump golang.org/x/crypto from 0.28.0 to 0.29.0 (#981)
- Bump bufbuild/buf-setup-action from 1.35.0 to 1.46.0 (#969)
- Bump golang.org/x/time from 0.6.0 to 0.8.0 (#980)
- Bump github.com/vektra/mockery/v2 from 2.46.3 to 2.49.1 (#988)
- Bump golang.org/x/net from 0.30.0 to 0.31.0 (#979)
- Bump github.com/golangci/golangci-lint from 1.61.0 to 1.62.2 (#985)
- Bump github.com/bufbuild/buf from 1.35.1 to 1.47.2 (#982)
- Bump google.golang.org/grpc from 1.67.1 to 1.68.0 (#977)
- Bump docker/build-push-action from 6.9.0 to 6.10.0 (#991)
- Bump github.com/oasisprotocol/oasis-core/go (#990)
- Bump bufbuild/buf-setup-action from 1.46.0 to 1.47.2 (#992)
- Bump github.com/creachadair/atomicfile from 0.2.6 to 0.3.6 (#989)
- Bump golang.org/x/term from 0.26.0 to 0.27.0 (#1000)
- Bump google.golang.org/grpc from 1.68.0 to 1.68.1 (#998)
- Bump golang.org/x/sync from 0.9.0 to 0.10.0 (#995)
- Bump golang.org/x/crypto from 0.29.0 to 0.30.0 (#996)
- Bump github.com/vektra/mockery/v2 from 2.49.1 to 2.50.0 (#999)
- Bump golang.org/x/net from 0.31.0 to 0.32.0 (#994)
- Bump github.com/prometheus/common from 0.60.1 to 0.61.0 (#997)

## [1.3.1] - 2024-11-02

### Bug Fixes

- Num of validators that didn't sign is always 0 (#905)
- We should panic if finalize block on apply commit fails (#966)

### Documentation

- Update readme (#934)
- Fix broken links (#940)

### Miscellaneous Tasks

- Update changelog and version to 1.3.1

### Testing

- Update tests for new proposal selection algo (#925)
- Fix proposer selection test (#926)

### Build

- Bump golangci/golangci-lint-action from 6.0.1 to 6.1.1 (#950)
- Bump docker/setup-buildx-action from 3.3.0 to 3.7.1 (#949)
- Bump golang.org/x/crypto from 0.25.0 to 0.28.0 (#945)
- Bump golang.org/x/term from 0.22.0 to 0.25.0 (#942)
- Bump docker/build-push-action from 6.0.0 to 6.9.0 (#935)
- Go 1.23, mockery 2.46.2, golangci-lint 1.61 (#954)

## [1.3.0] - 2024-09-19

### Bug Fixes

- Address already in use (#845)
- Active validators not always connected to each other (#844)
- Validators form islands on genesis (#850)
- Panic on block_results when consensus params change (#923)

### Features

- [**breaking**] Replace dash core quorum sign with quorum platformsign (#828)
- Allow overriding genesis time in InitChain (#847)

### Miscellaneous Tasks

- Update changelog and version to 1.1.0-dev.1 (#842)
- Update changelog and version to 1.1.0-dev.2 (#846)
- Update changelog and version to 1.1.0-dev.3 (#848)
- Update changelog and version to 1.3.0

### Build

- Bump bufbuild/buf-setup-action from 1.33.0 to 1.35.0 (#841)
- Run dependabot on default branch, not master (#843)

## [1.2.1] - 2024-08-29

### Bug Fixes

- Genesis.json not loaded on restart before genesis block is mined
- Panic when loading invalid node key file (#888)

### Miscellaneous Tasks

- Update changelog and version to 1.2.1-dev.1
- Update changelog and version to 1.2.1

### Build

- Bump git-cliff to 2.4 and remove history before 1.0 (#882)

## [1.2.0] - 2024-08-15

### Bug Fixes

- Proposal not generated after waiting for last block time to pass (#849)
- Build of dev releases fails due to invalid tags (#859)
- Msg queue is too small for mainnet (#863)
- Non-active validators can't verify evidence signatures (#865)
- Vote extensions verified multiple times (#867)

### Features

- Configuration of deadlock detection (#880)

### Miscellaneous Tasks

- Update changelog and version to 1.2.0-dev.1 (#858)
- Update changelog and version to 1.2.0-dev.2 (#861)
- Improve logs (#866)
- Update changelog and version to 1.2.0-dev.3 (#868)
- Update changelog and version to 1.2.0

### Build

- Add signed binaries to releases (#854)
- E2e tests fail due to lack of docker-compose command (#860)

## [1.1.0] - 2024-07-29

### Bug Fixes

- Address already in use (#845)
- Active validators not always connected to each other (#844)
- Validators form islands on genesis (#850)

### Features

- [**breaking**] Replace dash core quorum sign with quorum platformsign (#828)
- Allow overriding genesis time in InitChain (#847)

### Miscellaneous Tasks

- Update changelog and version to 1.1.0-dev.1 (#842)
- Update changelog and version to 1.1.0-dev.2 (#846)
- Update changelog and version to 1.1.0-dev.3 (#848)
- Update changelog and version to 1.1.0

### Build

- Bump bufbuild/buf-setup-action from 1.33.0 to 1.35.0 (#841)
- Run dependabot on default branch, not master (#843)

## [1.0.0] - 2024-07-01

### Bug Fixes

- Ineffective PROXY_APP and ABCI env in entrypoint (#805)

### Miscellaneous Tasks

- Update changelog and version to 1.0.0-dev.2 (#806)
- Update changelog and version to 1.0.0

### Build

- Bump github.com/stretchr/testify from 1.8.2 to 1.9.0 (#817)

