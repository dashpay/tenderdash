# ADR D002: Prunable signatures

## Changelog

* 2026-12-04: Initial draft

## Status

Proposed. Prunable signatures (similar to Bitcoin's Segregated Witness, BIP 141)
are implemented in Tenderdash on `dev` behind
`CONSENSUS_VERSION_3`, in no released version, except the witness trust anchor
([#1716](https://github.com/dashpay/tenderdash/pull/1716)). The protocol changes are
specified in the draft [Prunable signatures](../../spec/core/prunable-signatures.md)
page of the specification.

## Context

Dash Platform has to move its transaction signatures to post-quantum schemes.
Tenderdash does not verify those signatures, the application does, but
Tenderdash carries, limits and stores them, because a transaction is one opaque
byte string that includes its signatures.

Post-quantum signatures are large:

| Scheme | Public key (bytes) | Signature (bytes) |
| --- | --- | --- |
| ECDSA secp256k1, in use today | 33 | 65 |
| BLS12-381, in use today | 48 | 96 |
| FN-DSA-512 (Falcon-512) | 897 | about 666 |
| ML-DSA-44 (FIPS 204) | 1,312 | 2,420 |
| ML-DSA-65 (FIPS 204) | 1,952 | 3,309 |
| SLH-DSA-SHA2-128s (FIPS 205) | 32 | 7,856 |

A transaction of a few hundred bytes that carries an ML-DSA-44 signature and
public key grows by 3,732 bytes. For such transactions, authorization data is
about nine tenths of a block. With the current design all of it:

* counts against `Block.MaxBytes`, so blocks hold an order of magnitude fewer
  transactions;
* is stored for as long as the block is stored;
* is downloaded by every node that syncs blocks, and handed to its
  application.

A signature matters while the network decides whether to accept the
transaction. After the block is committed, the commit vouches for it. That
makes it possible to keep signatures out of the long-lived part of the chain.

The figures above depend on the application's transaction mix and on how long
nodes keep witnesses. They are estimates, not measurements.

## Goals

* G1. Large witnesses do not reduce the space for transactions in a block.
* G2. A node can delete the witnesses of committed blocks and still store,
  serve and prove those blocks.
* G3. A node can sync old blocks without downloading or verifying witnesses,
  when its operator chooses to.
* G4. The identifier of a transaction commits to its witness, and a relay that holds one complete pair cannot change it.
* G5. Chains and transactions that use no witnesses are not affected. A chain
  that does not activate the new rules keeps the same bytes and hashes. After
  activation, a block without witnesses is encoded and hashed as today, and a
  chain with a zero witness limit keeps today's limits.
* G6. Activation on a running chain, without a restart from genesis.

## Non-goals

* Making consensus post-quantum. No signature scheme of consensus or of the
  P2P layer changes; the sign bytes of a proposal gain one field.
* The signature schemes, the format and the versioning of witnesses. They
  belong to the application.
* Fee policy for witness bytes.
* A header commitment to witnesses. The transaction's own commitment gives
  compact witness proofs through `DataHash`.

## Decision

Summary of the design. The specification has the exact rules.

* **D1. The client and the application split the transaction; Tenderdash
  carries two byte strings.** A submitted transaction is a pair `(tx,
  witness)`. A transaction with a witness is an envelope that Tenderdash
  defines: a marker byte, a version byte, the SHA-256 hash of the witness,
  then the application's bytes. Tenderdash checks the hash and interprets
  nothing else. The transaction hash stays `SHA256(tx)` and names the
  witness too, so it names one pair only.
* **D2. Witnesses travel in a sidecar next to the block.** The block is
  encoded, cut into parts and identified as today, with one optional field
  more (D3). The sidecar has its own part set.
* **D3. The block commits to the sidecar with one field**, the sidecar's
  part-set header. The header gets no new field and is hashed as today. The
  encoding of the sidecar is canonical, so the part-set header fixes its
  content.
* **D4. The proposal carries and signs the same part-set header**, so witness
  parts download together with block parts and are checked on arrival.
* **D5. Witnesses have their own size limit**, `Block.MaxWitnessBytes`,
  outside `Block.MaxBytes`. While witnesses are allowed, the two together stay
  below the present maximum block size.
* **D6. Activation is `CONSENSUS_VERSION_3`**, set by the application through
  a consensus parameter update, like versions 1 and 2. The version never goes
  back. It is one hard fork with the full consensus parameter commitment
  ([#1593](https://github.com/dashpay/tenderdash/pull/1593)), and the new
  block parameters are fields of that commitment's `HashedParamsV2`.
  Same-block randomness
  ([#1583](https://github.com/dashpay/tenderdash/pull/1583)) follows at
  `CONSENSUS_VERSION_4`.
* **D7. In consensus, every block is processed with its witnesses.** A
  validator needs the valid sidecar to vote and to apply a commit.
* **D8. Witnesses are omitted only in two cases.** First, by the operator's
  choice: a syncing node validates witnesses unless its operator configured a
  trust anchor: a height and the header hash of the block at that height.
  Block sync verifies forward as usual, the commit for the complete block ID
  and the complete `LastBlockID`, and processes every block with a sidecar up
  to and including the anchor's height with `witnesses_omitted`. At that height
  it compares the header hash with the anchor's; on a mismatch the node
  panics, again after every restart with that anchor, and the operator has to
  check the configured anchor, then wipe the node and resync.
  It hands over to consensus only after the anchor's block has matched and is
  applied. An anchor at or below the last applied height does not hold the
  handover, but the node panics in the same way if the header hash it holds at
  that height differs. The cost is that a mistyped anchor stops a healthy node,
  until the operator corrects or removes the anchor. An attacker who holds a quorum's threshold keys, current or
  historic, is out of scope, because such an attacker breaks the system as a
  whole; a linked chain with verified commits is therefore the honest chain.
  Second, when a node replays blocks from its own store at start-up, by their
  recorded witness status: a block it already applied whose sidecar it no
  longer holds, and a block it saved with the status `omitted` and has not yet
  applied, are processed with `witnesses_omitted`.
  Peers cannot cause omission.
* **D9. The application guarantees that witnesses decide validity and nothing
  else**, and that a block containing an unauthorized transaction is rejected.
  Neither the witnesses nor their part-set header affect results, the
  execution context or vote extensions; the header is an input only to the
  accept or reject verdict. Witnesses are checked in `CheckTx`,
  `PrepareProposal` and `ProcessProposal`; `FinalizeBlock` relies on the
  verdict and executes every transaction as authorized.
* **D10. The mempool checks the envelope first, then works as today.** A
  pair whose witness does not match its envelope is dropped before
  `CheckTx` and leaves no trace. Every other pair is the only pair of its
  `TxID`, so `TxID` is the only identifier, and the cache of the mempool,
  `keep-invalid-txs-in-cache` included, applies to pairs as it does to
  transactions today.
* **D11. The entry at a position authorizes the transaction at that
  position**, and only the witness its transaction commits to is valid there.
  `PrepareProposal` returns the witnesses it received.
* **D12. Every node keeps the sidecars it holds of the latest blocks;
  pruning older ones is an operator's opt-in.** The number of blocks is a consensus parameter,
  `Block.WitnessRetention`, hashed like the other block parameters and set by
  each network. A block stays in the window under the largest value in force
  since it, and every later block stays with it, so the window has no gap, so lowering the parameter releases no sidecar early, and a block
  group update resends all four block parameters. A node setting would promise peers nothing, and a protocol
  constant could change only with a release. What a node holds is reported to
  peers as a witness base, an availability hint, not a promise. The
  parameter is a minimum: a node with sidecar pruning on may keep more by a
  node-local setting, `sidecar-retention`, which is neither hashed nor
  promised and shows to peers only as a lower witness base.
* **D13. Archive nodes keep every sidecar, and the network relies on them.**
  Sidecar pruning is a node setting, off by default: a node keeps a sidecar
  it holds for as long as its block unless its operator turns it on. Block pruning stays
  driven by the application's `retain_height` and deletes the sidecar with its
  block. An archive node is an ordinary node
  that prunes neither and synced from the initial height without a trust
  anchor; no setting or
  `NodeInfo` flag declares it, and peers recognise it by a witness base at
  the initial height. A node that syncs blocks older than
  its peers' retention windows obtains their sidecars from archive nodes and
  validates every witness. An optional further setting lists archive peers;
  they are persistent peers, which
  hold reserved slots, and no node refuses to start without them.
  If no connected peer holds a sidecar, the node reports that, naming the
  setting, and replaces peers that cannot serve the missing height, except
  persistent peers and reserved validator-quorum slots, with other known ones;
  a replaced peer may come back after a growing, bounded delay. Without a trust
  anchor sync is best effort: the node keeps looking. A trust anchor stays an
  optional shortcut. Tenderdash cannot enforce how many archive nodes exist,
  or their inbound capacity; running enough of them is an operational
  requirement of each network.

## Alternatives considered

### A1. Witnesses inside the block

The witnesses become a field of `Block`, as in Bitcoin's serialization, and a
"stripped" block is served to nodes that do not want them.

Rejected. `BlockID.PartSetHeader` covers the encoded block, and block sync
checks it against the block bytes as they were stored. A stripped block has
different bytes, so that check, and the byte-exact storage it relies on, would
have to be given up for every pruned block. Parts of a pruned block could not
be served for catch-up either. With a sidecar, blocks are encoded, stored,
served and verified as today.

### A2. The application splits the transaction over ABCI

Tenderdash keeps receiving one byte string and asks the application where the
witness starts.

Rejected. Block structure, hashes and size limits would depend on application
code, and a node could not check a block's structure without the application.
Two explicit byte strings keep Tenderdash independent of the transaction
format.

### A3. Commit to the witnesses in the header

A new header field holds the Merkle root of one hash per `(tx, witness)` pair,
in addition to the part-set header in the block.

Not adopted. It would give compact proofs that a transaction was committed
with a given witness, which no goal requires. Its cost is a change to the
header hash: every implementation that hashes headers (light clients, state
sync, external tools) would have to be upgraded before activation or reject
the chain. A header field can be added later, in another consensus version,
without changing this design.

Changing the leaves of `DataHash` to cover witnesses was rejected for the same
reason and because it breaks existing transaction proofs. The witness
envelope at the start of the transaction (D1) needs neither: the existing
`DataHash` proof of the transaction covers it.

### A4. The sidecar's part-set header in `BlockID`

It would be signed by every vote and available from a commit alone. Rejected:
it changes the vote sign bytes for no benefit that the block field and the
proposal field do not already give.

An unsigned field in the proposal was also rejected. A relaying peer could
alter it and make a node reject honest witness parts.

### A5. Omit witnesses whenever they are missing

A node that holds a commit but not the sidecar executes the block without
witnesses, also in consensus.

Rejected. Peers that do not serve a sidecar would decide what a node
validates, instead of its operator (D8). Nodes would also apply blocks without
ever obtaining their sidecars, so the retention window and archive nodes (D12,
D13) could no longer be relied on to hold them. Forged commits are not the
reason: they take a quorum's threshold keys, which are out of scope (D8).

### A6. Raise `Block.MaxBytes` and compress

No protocol change. It meets neither G2 nor G3, and signatures do not
compress.

### A7. Keep signatures out of Tenderdash entirely

The application strips signatures and distributes them on its own.

Rejected. Validators must hold the signatures before they vote, so the
application would need its own gossip with the same availability guarantee.
That is the sidecar, built a second time.

### A8. An identifier that does not depend on the witness

The transaction carries no commitment to its witness, so its identifier stays
the same when it is signed again, and a block may carry any valid witnesses for
its transactions. The Core witness draft
([dashpay/dips#203](https://github.com/dashpay/dips/pull/203)) works this way:
its txid does not cover the witness; a second identifier, the wtxid, does.

Rejected. With the commitment, one identifier is enough; a
`DataHash` proof together with the witness bytes proves which witness was
committed, also after the sidecar is pruned; a block hash names the witnesses
of its valid sidecar; and a relay that holds one complete pair cannot swap its
witness. The cost is one hash per transaction
in the block, and a new identifier when a transaction is signed again with a
signature scheme that is not deterministic.

### A9. A commitment that the application defines

Each application puts a hash of the witness into its transactions in its own
format and checks it in `CheckTx`; Tenderdash interprets neither byte string.

Rejected. Tenderdash could not tell a pair with a wrong witness from the
matching one before calling the application, so the mempool could not
remember anything by `TxID`: a stripped or altered copy would block the
valid pair. It would lose the de-duplication of copies in flight and
`keep-invalid-txs-in-cache`, and every copy of an expensive invalid pair
would be verified again. A fixed envelope costs every application one
reserved first byte and gives a check that needs only SHA-256, also for
light clients.

## Consequences

### Positive

* A node that prunes witnesses stores a fraction of the block data: roughly a
  tenth for the transaction sizes above.
* Syncing up to a trust anchor saves the same share of download and the
  verification of all witnesses. Commits are still verified.
* A transaction identifier commits to its witness, and a `DataHash` proof
  with the witness bytes proves which witness was committed. Checking its
  signatures also needs the keys it names.
* For witnesses, the header layout and light clients are untouched. State
  sync is not supported with these rules. Chains that
  do not activate the new rules see no change.
* The signature scheme can change again later without touching Tenderdash.

### Negative

* Consensus gossip gets a second part set to track per proposal, and commit
  handling a second thing to wait for.
* The proposal sign bytes gain an optional field.
* From `CONSENSUS_VERSION_3` an application cannot give a transaction that
  starts with the envelope marker `0xff` any other meaning, and the
  envelope's layout is fixed by Tenderdash; a new layout needs a new
  envelope version.
* The application has new obligations (D9). Breaking them makes nodes that
  omit witnesses stop, or diverge silently in results that are not hashed.
* ABCI, P2P and RPC grow new fields and messages. ABCI messages grow by the
  sidecar, and the ABCI transports have to carry them.
* A wrong trust anchor above the last applied height, a mistyped hash
  included, is found only at its height, after the blocks below are applied,
  and costs a full resync.
* A sidecar can be authenticated only with the bytes of its block. The block
  hash names the witnesses of the block's valid sidecar, but not the sidecar a
  proposal carries, which may not match.
* A node that falls behind further than the retention window catches up
  from archive nodes, or skips their
  witnesses with a trust anchor.
* By default a node stores the sidecar it holds of every block it stores;
  deleting a block deletes its sidecar. A node with sidecar pruning on stores
  those of its effective window, the larger of the retention window and
  `sidecar-retention`: with constant limits, up to that many blocks times
  `Block.MaxWitnessBytes`; after a limit decreases, the sum of the limits in
  force at each height of the window.

### Limitations

* **History depends on archive nodes.** After a sidecar is pruned elsewhere,
  the transaction still commits to its witness, and archive nodes, or anyone
  else who kept the witness bytes, can show that an old transaction was
  authorized. Tenderdash cannot enforce that archive nodes exist.
* **Evidence of an invalid committed block is not guaranteed to survive.** A
  node reports such a block and stops; keeping the offending bytes is
  recommended, not required.

## Rollout

1. **Tenderdash, before activation is possible.** Release the rule that a node
   refuses a parameter update to a consensus version it does not implement.
2. **Tenderdash.** Implement the specification behind `CONSENSUS_VERSION_3`,
   together with the full parameter commitment that activates with it.
   This includes the reference applications (kvstore, the end-to-end test
   application), which must either support witnesses or reject them
   explicitly, the tools that decode protocol messages (`abcidump`, the
   inspect command), separate metrics for sidecar size and witness-part
   latency, and node settings for the trust anchor, for sidecar pruning and
   its local retention, and for the list of archive peers.
   It also sizes the ABCI transports for the largest request the consensus
   parameters allow. The parameters do not bound responses; the application
   keeps them, the witness fields of `ResponsePrepareProposal` included,
   within the configured transport limit. The socket transport and the gRPC
   server and client in `abci/` receive messages up to 100 MiB
   (`abci/types/messages.go`); an application with its own gRPC server sets its
   own limit. Tests cover both transports at the
   limits. A test checks that a node sends no message with the P2P `Envelope`
   tags 34 to 37 before activation.
3. **ABCI bindings** (`rs-tenderdash-abci`). Regenerate with the new fields.
4. **Application** (Drive). Define the witness format and the body of the
   envelope, split state transitions, validate witnesses in `CheckTx`,
   `PrepareProposal` and `ProcessProposal`, honour `witnesses_omitted`, meet the application
   requirements.
5. **Gateways and clients** (DAPI, SDKs). Submit `(tx, witness)`.
6. **Activation.** After every node runs the new software, and the ABCI
   transports of every node, the application's end included, carry the
   requests the new limits allow and a proposer's `ResponsePrepareProposal`
   at those limits, a protocol upgrade of the application sets
   `consensus_version = 3`, a positive `max_witness_bytes` and a positive
   `witness_retention`, in an update that satisfies the activation rule of
   the full commitment (the DIP [dashpay/dips#207](https://github.com/dashpay/dips/pull/207),
   "Activation and ordinary updates", and [#1593](https://github.com/dashpay/tenderdash/pull/1593)): all seven parameter groups, every duration and an explicit voting-power threshold.
   Later updates may be partial. The application's own upgrade voting
   should gate it.

Proposed order of implementation in Tenderdash: types, encoding and
parameters; ABCI and mempool; consensus gossip, the processing rule and commit
handling; storage, witness status and pruning; block sync and handshake replay;
RPC.

A test mode that runs `ProcessProposal` with and without witnesses, and with
witnesses that do not match for the same header, and compares the complete
responses and the vote extensions would catch applications that break D9 before
they reach a live network.

## Open questions

* **Q1. Retention window.** The value of `witness_retention` for Dash
  Platform: at least as many blocks as a validator may be offline and still
  catch up through block sync. That it is a consensus parameter is decided
  (D12).
* **Q2. Limits.** The value of `max_witness_bytes` for Dash Platform, and the
  resulting propose timeout.
* **Q3. Version numbers.** Decided: only the ABCI version changes, so that an
  application can refuse an older Tenderdash in `Info`. `P2PProtocol` stays:
  no peer compares it, and an earlier release tolerates the new fields.
  `BlockProtocol` stays: it is compared with every header of the chain, so it
  cannot change at an activation height. An earlier release drops the new
  P2P messages and lowers the sender's peer score, so a node sends none of
  them before activation; a test checks that.
* **Q4. Trust anchor distribution.** Decided: the anchor is only an operator
  setting, and releases ship none. The first activation does not need it, since
  a node syncs from archive nodes without one; the setting may follow in a
  later release.
* **Q5. Removing or changing a trust anchor.** Decided: it adds no new state.
  After a mismatch while syncing up to the anchor, the operator checks the
  anchor and wipes the node. The node does not enforce this: once the anchor is
  removed or changed, it continues from the blocks it holds, those applied with
  witnesses omitted included. The exception is a changed anchor that names a
  height whose header the node already holds with another hash: the node panics
  until the operator corrects or removes that anchor, if it is wrong (D8).

## References

* [Prunable signatures](../../spec/core/prunable-signatures.md), draft
  specification
* [BIP 141](https://github.com/bitcoin/bips/blob/master/bip-0141.mediawiki),
  Segregated Witness (consensus layer)
* [EIP-4844](https://eips.ethereum.org/EIPS/eip-4844), blob sidecars
* [FIPS 204](https://csrc.nist.gov/pubs/fips/204/final), ML-DSA
* [FIPS 205](https://csrc.nist.gov/pubs/fips/205/final), SLH-DSA
