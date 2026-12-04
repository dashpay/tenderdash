# ADR D002: Segregated witness

## Changelog

* 2026-12-04: Initial draft

## Status

Proposed. Nothing in this record is implemented. The protocol changes are
specified in the draft [Segregated Witness](../../spec/core/segregated-witness.md)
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
  application;
* is part of the transaction hash, so the identifier of a transaction changes
  with its signature.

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
* G4. The identifier of a transaction does not depend on its witness.
* G5. Chains and transactions that use no witnesses are not affected: same
  bytes, same hashes.
* G6. Activation on a running chain, without a restart from genesis.

## Non-goals

* Post-quantum signatures for consensus: votes, commits, vote extensions, core
  chain locks, the P2P handshake. See [Limitations](#limitations).
* The signature schemes, the format and the versioning of witnesses. They
  belong to the application.
* Fee policy for witness bytes.
* Compact proofs that a transaction was committed with a given witness.

## Decision

Summary of the design. The specification has the exact rules.

* **D1. The client and the application split the transaction; Tenderdash
  carries two byte strings.** A submitted transaction is a pair `(tx,
  witness)`. Tenderdash interprets neither. The transaction hash stays
  `SHA256(tx)`.
* **D2. Witnesses travel in a sidecar next to the block.** The block keeps its
  encoding, its part set and its `BlockID`. The sidecar has its own part set.
* **D3. The block commits to the sidecar with one field**, the sidecar's
  part-set header. The header and its hash do not change. The encoding of the
  sidecar is canonical, so the part-set header fixes its content.
* **D4. The proposal carries and signs the same part-set header**, so witness
  parts download together with block parts and are checked on arrival.
* **D5. Witnesses have their own size limit**, `Block.MaxWitnessBytes`,
  outside `Block.MaxBytes`. The two together stay below the present maximum
  block size.
* **D6. Activation is `CONSENSUS_VERSION_3`**, set by the application through
  a consensus parameter update, like versions 1 and 2. The version never goes
  back.
* **D7. In consensus, every block is processed with its witnesses.** A
  validator needs the valid sidecar to vote and to apply a commit.
* **D8. Witnesses are omitted only by the operator's choice.** A syncing node
  validates witnesses unless its operator configured a trust anchor (height
  and block hash); it may execute proven ancestors of the anchor with
  `witnesses_omitted`. Peers cannot cause omission.
* **D9. The application guarantees that witnesses decide validity and nothing
  else**, and that a block containing an unauthorized transaction is rejected.
* **D10. The mempool holds one pair per `TxID` and remembers rejected pairs by
  `WTxID`.**
* **D11. The application assigns meaning to witness positions** and may return
  different witnesses from `PrepareProposal`. One entry may authorize several
  transactions of a block.
* **D12. Pruning witnesses is a node's local choice**, reported to peers as a
  witness base.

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

Committing through `DataHash` instead was rejected for the same reason and
because it breaks existing transaction proofs.

### A4. The sidecar's part-set header in `BlockID`

It would be signed by every vote and available from a commit alone. Rejected:
it changes the vote sign bytes for no benefit that the block field and the
proposal field do not already give.

An unsigned field in the proposal was also rejected. A relaying peer could
alter it and make a node reject honest witness parts.

### A5. Omit witnesses whenever they are missing

A node that holds a commit but not the sidecar executes the block without
witnesses, also in consensus.

Rejected. Whoever can produce a commit decides who receives the sidecar. A
forged commit, which is exactly what a quantum attacker can produce while
consensus signatures are classical, would then make honest nodes execute
unauthorized transactions instead of rejecting the block. Omission is limited
to history that the operator explicitly trusts (D8).

### A6. Raise `Block.MaxBytes` and compress

No protocol change. It meets none of G2 to G4, and signatures do not compress.

### A7. Keep signatures out of Tenderdash entirely

The application strips signatures and distributes them on its own.

Rejected. Validators must hold the signatures before they vote, so the
application would need its own gossip with the same availability guarantee.
That is the sidecar, built a second time.

## Consequences

### Positive

* A node that prunes witnesses stores a fraction of the block data: roughly a
  tenth for the transaction sizes above.
* Syncing below a trust anchor saves the same share of download and all the
  signature verification.
* Transaction identifiers are stable.
* Headers, light clients and state sync are untouched. Chains without
  witnesses see no change.
* The signature scheme can change again later without touching Tenderdash.

### Negative

* Consensus gossip gets a second part set to track per proposal, and commit
  handling a second thing to wait for.
* The proposal sign bytes gain an optional field.
* The application has new obligations (D9). Breaking them makes nodes that
  omit witnesses stop, or diverge silently in results that are not hashed.
* ABCI, P2P and RPC grow new fields and messages.
* A sidecar can be authenticated only with the bytes of its block, and the
  block hash alone no longer identifies everything the application validated.
* A node that validates witnesses and falls behind further than its peers
  keep sidecars needs state sync, an archive peer or a trust anchor to catch
  up.

### Limitations

* **Consensus stays classical.** Commits and vote extensions are BLS threshold
  signatures produced with Dash Core quorums. Validator sets and core chain
  locks come from Dash Core, and the P2P handshake is classical too. An
  attacker able to forge BLS signatures can forge commits and impersonate
  peers. Nodes that validate witnesses still reject forged transactions then;
  light clients, state sync and nodes below their trust anchor rely on the
  commit alone. Moving consensus signatures to a post-quantum scheme is a
  separate, larger project that involves Dash Core. This design neither
  blocks nor provides it.
* **Pruning discards evidence.** A pruned sidecar is the only post-quantum
  evidence that an old transaction was authorized. History can be re-validated
  after a break of BLS only from nodes that kept the sidecars. The chain does
  not guarantee that such nodes exist.

## Rollout

1. **Tenderdash, before activation is possible.** Release the rule that a node
   refuses a parameter update to a consensus version it does not implement.
2. **Tenderdash.** Implement the specification behind `CONSENSUS_VERSION_3`.
   This includes the reference applications (kvstore, the end-to-end test
   application), which must either support witnesses or reject them
   explicitly, the tools that decode protocol messages (`abcidump`, the
   inspect command), separate metrics for sidecar size and witness-part
   latency, and node settings for witness retention and the trust anchor.
3. **ABCI bindings** (`rs-tenderdash-abci`). Regenerate with the new fields.
4. **Application** (Drive). Define the witness format, split state
   transitions, validate witnesses in `CheckTx` and `ProcessProposal`, honour
   `witnesses_omitted`, meet the application requirements.
5. **Gateways and clients** (DAPI, SDKs). Submit `(tx, witness)`.
6. **Activation.** After every node runs the new software, a protocol upgrade
   of the application sets `consensus_version = 3` and a positive
   `max_witness_bytes`. The application's own upgrade voting should gate it.

Proposed order of implementation in Tenderdash: types, encoding and
parameters; ABCI and mempool; consensus gossip, the processing rule and commit
handling; storage, witness status and pruning; block sync and handshake replay;
RPC.

A test mode that runs `ProcessProposal` with and without witnesses and
compares the complete responses would catch applications that break D9 before
they reach a live network.

## Open questions

* **Q1. Retention window.** How many recent blocks must keep their sidecars,
  and is that a node setting, a fixed protocol value or a consensus parameter?
  This has to be settled before activation.
* **Q2. Limits.** The value of `max_witness_bytes` for Dash Platform, and the
  resulting propose timeout.
* **Q3. Version numbers.** Which of `P2PProtocol` and the ABCI version change
  is decided at release. `BlockProtocol` is compared with every header of the
  chain, so it cannot change at an activation height.
* **Q4. Trust anchor distribution.** Is the anchor only an operator setting,
  or should releases ship a recent one?
* **Q5. Archival.** Should some nodes be expected to keep every sidecar, so
  that history can be re-validated later?

## References

* [Segregated Witness](../../spec/core/segregated-witness.md), draft
  specification
* [BIP 141](https://github.com/bitcoin/bips/blob/master/bip-0141.mediawiki),
  Segregated Witness (consensus layer)
* [BIP 339](https://github.com/bitcoin/bips/blob/master/bip-0339.mediawiki),
  WTXID-based transaction relay
* [EIP-4844](https://eips.ethereum.org/EIPS/eip-4844), blob sidecars
* [FIPS 204](https://csrc.nist.gov/pubs/fips/204/final), ML-DSA
* [FIPS 205](https://csrc.nist.gov/pubs/fips/205/final), SLH-DSA
