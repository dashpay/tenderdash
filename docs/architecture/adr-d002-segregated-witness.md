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
Tenderdash carries, hashes and stores them, because a transaction is one opaque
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
public key grows by 3,732 bytes. Authorization data becomes about nine tenths
of every block. With the current design all of it:

* counts against `Block.MaxBytes`, so blocks hold an order of magnitude fewer
  transactions;
* is stored for as long as the block is stored;
* is downloaded and verified by every node that syncs blocks;
* is part of the transaction hash, so the identifier of a transaction changes
  with its signature.

A signature matters while the network decides whether to accept the
transaction. After the block is committed, the commit vouches for it. That
makes it possible to keep signatures out of the long-lived part of the chain.

## Goals

* G1. Large witnesses do not reduce the space for transactions in a block.
* G2. A node can delete the witnesses of committed blocks and still store,
  serve and prove those blocks.
* G3. A node can sync blocks without downloading or verifying witnesses.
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

## Decision

Summary of the design. The specification has the exact rules.

* **D1. The client and the application split the transaction; Tenderdash
  carries two byte strings.** A submitted transaction is a pair `(tx,
  witness)`. Tenderdash interprets neither.
* **D2. Witnesses travel in a sidecar next to the block.** The block keeps its
  encoding, its part set and its `BlockID`. The sidecar has its own part set.
* **D3. The header commits to the witnesses** with a new field, `WitnessHash`,
  the Merkle root of one `WTxID` per transaction. `DataHash` and the
  transaction hash (`TxID`) do not change.
* **D4. The block carries the sidecar's part-set header**, so witness parts
  are checked as they arrive, against a value that validators sign through
  the block.
* **D5. The header hash gains a leaf only when `WitnessHash` is set.** Headers
  without witnesses hash as before, and a header can be hashed without
  knowing the consensus version.
* **D6. Witnesses have their own size limit**, `Block.MaxWitnessBytes`,
  outside `Block.MaxBytes`.
* **D7. Activation is `CONSENSUS_VERSION_3`**, set by the application through
  a consensus parameter update, like versions 1 and 2.
* **D8. A validator votes only with the sidecar; a committed block can be
  executed without it.** `ProcessProposal` gets a `witnesses_omitted` flag
  that Tenderdash sets only for a block with a verified commit.
* **D9. The application guarantees that witnesses decide validity and nothing
  else**, and that a block containing an invalid witness is rejected.
* **D10. The mempool deduplicates by `WTxID` and holds one entry per `TxID`.**
* **D11. The application may replace witnesses in `PrepareProposal`.** This
  leaves room for one aggregated proof in place of many signatures.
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
be served for catch-up either. With a sidecar, none of the existing block
machinery changes.

### A2. The application splits the transaction over ABCI

Tenderdash keeps receiving one byte string and asks the application where the
witness starts.

Rejected. Every structural check of a block (its hashes, its size) would need
an ABCI call, and block structure would depend on application code. Two
explicit byte strings keep Tenderdash independent of the transaction format.

### A3. Commit to the witnesses through `DataHash`

`DataHash` becomes the hash of the transaction root and the witness root; the
header does not change.

Rejected. It changes the meaning of `DataHash` and breaks existing transaction
proofs. A separate header field leaves them intact.

### A4. The sidecar's part-set header in `BlockID` or in the proposal

In `BlockID` it would be signed by every vote and available from a commit
alone. Rejected because it changes the vote sign bytes, which the signers and
their double-sign protection depend on, to save one step.

In the `Proposal` message it would let block parts and witness parts download
in parallel. Unsigned, a relaying peer could alter it and make a node reject
honest parts; signed, it changes the proposal sign bytes. Not adopted for now;
see Q4.

### A5. One commitment for transport and for content

Use the root of the sidecar's part set as `WitnessHash`.

Rejected. A proof for one witness would be a 64 kB part, and the commitment
would depend on how the sidecar was cut.

### A6. Raise `Block.MaxBytes` and compress

No protocol change. It meets none of G2 to G4, and signatures do not compress.

### A7. Keep signatures out of Tenderdash entirely

The application strips signatures and distributes them on its own.

Rejected. Validators must hold the signatures before they vote, so the
application would need its own gossip tied to consensus rounds. That is the
sidecar, built a second time.

## Consequences

### Positive

* A node that prunes witnesses stores roughly a tenth of the block data, for
  the sizes above.
* Syncing without witnesses saves the same share of download and all the
  signature verification.
* Transaction identifiers are stable.
* Chains without witnesses see no change, and nothing is paid before
  activation.
* The signature scheme can change again later without touching Tenderdash.

### Negative

* Consensus gossip gets a second part set to track per proposal.
* The application has new obligations (D9). Breaking them forks nodes that
  omit witnesses from nodes that validate them.
* A node that omits witnesses no longer checks transaction authorization
  itself.
* ABCI, P2P and RPC grow new fields and one new message; every implementation
  of the header hash must learn the leaf rule.

### Limitations

* **Consensus stays classical.** Commits are BLS threshold signatures produced
  with Dash Core quorums. An attacker able to forge them can forge commits,
  and execution without witnesses relies on the commit alone. Moving consensus
  signatures to a post-quantum scheme is a separate, larger project that
  involves Dash Core. This design neither blocks nor provides it.
* **No availability guarantee.** After pruning, the authorization of an old
  transaction can be audited only on nodes that kept the sidecar.

## Rollout

1. **Tenderdash.** Implement the specification behind `CONSENSUS_VERSION_3`.
   The release is breaking for the header hash, the wire messages and the
   stores.
2. **ABCI bindings** (`rs-tenderdash-abci`). Regenerate with the new fields.
3. **Application** (Drive). Define the witness format, split state
   transitions, validate witnesses in `CheckTx` and `ProcessProposal`, honour
   `witnesses_omitted`, meet the application requirements.
4. **Gateways and clients** (DAPI, SDKs). Submit `(tx, witness)`; hash headers
   with the leaf rule where headers are hashed.
5. **Activation.** After every node runs the new software, a protocol upgrade
   of the application sets `consensus_version = 3` and a positive
   `max_witness_bytes`.

Proposed order of implementation in Tenderdash: types, hashes and parameters;
ABCI and mempool; consensus gossip and proposal completeness; storage and
pruning; block sync and handshake replay; RPC.

## Open questions

* **Q1. Retention window.** How many recent blocks must keep their sidecars,
  and is that a node setting, a fixed protocol value or a consensus parameter?
* **Q2. Block sync default.** Should a node ask for witnesses when peers have
  them, or omit them unless configured otherwise?
* **Q3. Version numbers.** Which of `BlockProtocol`, `P2PProtocol` and the ABCI
  version change, decided at release.
* **Q4. Parallel download.** Is signing the sidecar's part-set header in the
  proposal worth a change to the proposal sign bytes?
* **Q5. Limits.** The value of `max_witness_bytes` for Dash Platform, and the
  resulting propose timeout.
* **Q6. Commit without sidecar.** May a validator at the tip apply a committed
  block whose sidecar it has not finished downloading (as specified), or must
  it wait for the sidecar?
* **Q7. Indexer.** Should the transaction index store witnesses?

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
