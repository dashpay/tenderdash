# Segregated Witness

> **Status: draft, not implemented.** This page specifies protocol changes
> proposed for `CONSENSUS_VERSION_3`. No released version implements them. Until
> they are implemented, the other pages of this specification describe the
> protocol in force and do not mention witnesses. The rationale, the rejected
> alternatives and the open questions are in
> [ADR D002](../../docs/architecture/adr-d002-segregated-witness.md).

## Overview

Today a transaction is one opaque byte string. Its signatures and proofs are
part of that string, so they are hashed into `Header.DataHash`, stored with the
block for as long as the block is stored, and sent to every node that syncs it.

Segregated witness splits what a client submits into two byte strings:

- the **transaction**, which says what to do and is still committed by
  `Header.DataHash`;
- the **witness**, which proves that the transaction is authorized
  (signatures, public keys, proofs) and is committed by a new header field,
  `Header.WitnessHash`.

The witnesses of a block travel and are stored next to the block, in a
**witness sidecar**, not inside it. A node needs the sidecar to validate a
proposed block. Once the block is committed, the sidecar is no longer needed to
follow the chain: a node may delete it, and a node that syncs may skip it.

Tenderdash does not interpret either byte string. The application defines the
split and validates witnesses.

## Terms and digests

| Term | Definition |
| --- | --- |
| Transaction (`tx`) | An entry of [`Data.Txs`](./data_structures.md#data). Unchanged. |
| Witness | Bytes attached to one transaction. May be empty. |
| `TxID` | `SHA256(tx)`. This is the existing transaction hash (`Tx.Hash`). |
| `WTxID` | `SHA256(TxID ‖ SHA256(witness))`, a hash of a fixed 64-byte input. |
| Witness sidecar | The [`WitnessData`](#witnessdata) of one block: one witness per transaction. |
| Witness root | [MerkleRoot](./encoding.md#merkleroot) of the block's `WTxID` values, in transaction order. |

`TxID` does not depend on the witness. A transaction with an empty witness has
the same `TxID`, and contributes the same leaf to `DataHash`, as it does today.

`TxID` and `WTxID` identify different things. An implementation MUST NOT use one
key space for both: a 64-byte transaction can be built so that its `TxID` equals
the `WTxID` of another pair.

A block **has a sidecar** when at least one of its transactions has a non-empty
witness. A block without a sidecar is encoded, hashed and validated exactly as
before this change.

## Data structures

### WitnessData

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witnesses | repeated bytes | Witness of each transaction of the block, in the order of `Data.Txs`. | 1 |

Rules:

- `len(witnesses) == len(Data.Txs)`; entry `i` belongs to transaction `i`.
- Entries may be empty, but at least one is not. A block whose witnesses are
  all empty has no sidecar.
- The protobuf encoding of `WitnessData` is at most
  [`Block.MaxWitnessBytes`](#consensusparams) long.

The encoded sidecar is cut into [parts](./data_structures.md#part) the same
way a block is ([MakeParts](./encoding.md#makeparts)). The cut is fixed: every
part is `BlockPartSizeBytes` (64 kB) long except the last. A node rejects a
witness part of any other size. The sidecar is stored and served as the bytes
that were committed, not re-encoded.

### Header

One field is added to the [Header](./data_structures.md#header):

| Name | Type | Description | Validation | Field Number |
| --- | --- | --- | --- | --- |
| WitnessHash | slice of bytes (`[]byte`) | Witness root of the block. | Empty when the block has no sidecar, otherwise of length 32; must equal the witness root computed from the sidecar whenever the sidecar is held. | 18 |

Header hash: when `WitnessHash` is not empty, `cdcEncode(WitnessHash)` is
appended as the last leaf of the header Merkle tree, after
`ProposedAppVersion`. When it is empty, no leaf is added. The hash of a header
without a witness root is therefore unchanged, and the header hash stays a
function of the header alone: a light client does not need to know the
consensus version in force.

### Block

One field is added to the [Block](./data_structures.md#block):

| Name | Type | Description | Validation | Field Number |
| --- | --- | --- | --- | --- |
| WitnessPartSetHeader | [PartSetHeader](./data_structures.md#partsetheader) | Part count and Merkle root of the parts of the encoded sidecar. | Zero (`Total == 0`, empty `Hash`) exactly when `Header.WitnessHash` is empty. Otherwise `Hash` is of length 32 and `0 < Total <= Block.MaxWitnessBytes / BlockPartSizeBytes + 1`. | 6 |

`WitnessPartSetHeader` is inside the block, so the block's own part-set header,
and through it the `BlockID` that validators sign, commits to it. It lets a
node check each witness part as it arrives. `Header.WitnessHash` is the
commitment that outlives the transport: it binds each witness to its
transaction and does not depend on how the sidecar was cut.

The sidecar is not part of the block. It is not counted in `Block.MaxBytes` and
is not covered by `BlockID.PartSetHeader`.

### ConsensusParams

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| [BlockParams](./data_structures.md#blockparams) | max_witness_bytes | int64 | Maximum size of the encoded sidecar of one block. `0` forbids witnesses. | 4 |
| [VersionParams](./data_structures.md#versionparams) | `CONSENSUS_VERSION_3` | enum value | Enables the rules on this page. | 3 |
| `HashedParams` | block_max_witness_bytes | int64 | `Block.MaxWitnessBytes`, hashed into `Header.ConsensusHash`. | 6 |

- `0 <= max_witness_bytes <= MaxBlockSizeBytes` (100 MB).
- `max_witness_bytes > 0` requires `consensus_version >= CONSENSUS_VERSION_3`.
- A zero `block_max_witness_bytes` is not encoded, so `ConsensusHash` is
  unchanged while witnesses are forbidden.
- Field number 3 of `BlockParams` is left unused: upstream Tendermint used it
  for `time_iota_ms`.

`Block.MaxBytes` keeps its meaning. The space for transactions
(`MaxDataBytes`) is reduced by the maximum encoded size of
`Block.WitnessPartSetHeader`.

## Activation

The rules on this page apply to a block at height `H` when the consensus
parameters in force at `H` have
`Version.ConsensusVersion >= CONSENSUS_VERSION_3`. The application turns them on
with a consensus parameter update, which takes effect at the next height like
any other. Witnesses can be included once `Block.MaxWitnessBytes` is also
positive.

Below `CONSENSUS_VERSION_3`:

- a block with a non-empty `Header.WitnessHash` or a non-zero
  `Block.WitnessPartSetHeader` is invalid;
- the mempool rejects a transaction that arrives with a non-empty witness;
- no ABCI request carries a witness, and no node sends or accepts a witness
  part.

A node whose software does not know `CONSENSUS_VERSION_3` cannot follow the
chain after activation. Every node must be upgraded first.

## Block validity

These checks are added to the
[proposal-validity summary](../consensus/consensus-transitions.md#proposal-validity-summary).

On the block alone, wherever a block is validated:

1. `Header.WitnessHash` is empty or 32 bytes long.
2. `Block.WitnessPartSetHeader` is zero exactly when `Header.WitnessHash` is
   empty, and otherwise is within its bounds.

On the sidecar, wherever a sidecar is held:

1. Every part passes its Merkle proof against `Block.WitnessPartSetHeader` and
   has the fixed size.
2. The assembled bytes are at most `Block.MaxWitnessBytes` long and decode to
   a `WitnessData`.
3. `len(witnesses) == len(Data.Txs)`, and at least one witness is not empty.
4. The witness root equals `Header.WitnessHash`.

A sidecar that passes check 1 and fails check 2, 3 or 4 was built by the
proposer, so the block is invalid, whichever peer delivered it.

Whether a witness authorizes its transaction is decided by the application in
[`ProcessProposal`](#processproposal).

## Consensus

Changes to the [primary flow of a height](../consensus/consensus-happy-path.md).

### Creating the proposal

Changes to [Creating the proposal](../consensus/consensus-happy-path.md#3a-creating-the-proposal-proposer-only):

1. The mempool is reaped within the block's byte and gas budget, as today, and
   also within `Block.MaxWitnessBytes` for the witnesses.
2. `PrepareProposal` receives the witnesses and the witness budget, and
   returns one witness with every transaction record
   ([PrepareProposal](#prepareproposal)).
3. The proposer builds the sidecar from the returned records. If it is not
   empty, the proposer sets `Header.WitnessHash`, cuts the sidecar into parts
   and sets `Block.WitnessPartSetHeader`. The block is then cut into parts and
   the proposal is signed as today; the signed fields do not change.
4. The proposer sends the `Proposal`, the block parts and the
   [witness parts](#consensus-channel).

### Receiving the proposal

Changes to [Receiving the proposal and block](../consensus/consensus-happy-path.md#4-receiving-the-proposal-and-block):

1. When the block is assembled and has a sidecar, the node creates a witness
   part set from `Block.WitnessPartSetHeader`.
2. A witness part is accepted only into that part set. Its Merkle proof is
   checked on arrival, and an invalid proof is charged to the sender's
   invalid-proof budget, as for block parts. A witness part that arrives before
   the block is assembled cannot be checked; it is ignored and the sender is
   not charged.
3. When the last witness part arrives, the sidecar is validated
   ([Block validity](#block-validity)).
4. The proposal is complete when, in addition to the present conditions, the
   block has no sidecar or its sidecar is held and valid:

   `complete() ≡ Proposal ≠ nil ∧ ProposalBlock ≠ nil ∧ (¬hasSidecar(ProposalBlock) ∨ ProposalWitness ≠ nil) ∧ (Proposal.POLRound < 0 ∨ Prevotes(POLRound).HasTwoThirdsMajority())`

A validator never prevotes or precommits a block with a sidecar unless it holds
the sidecar and the application accepted the block with its witnesses. A
proposer that withholds the sidecar gets nil prevotes when the propose timeout
expires, like a proposer that withholds block parts.

The valid block and the locked block are kept together with their sidecars. A
block proposed again in a later round is gossiped with its sidecar. As for
block parts, the round of a witness part is not checked.

`Block.MaxWitnessBytes` adds to the data that must reach validators within the
propose timeout. The application has to account for it when it sets
`TimeoutParams` and `SynchronyParams`.

### Applying a commit

Changes to [Commit handling](../consensus/consensus-commit.md).

A commit is verified against the block as today; the sidecar plays no part in
that. A node that holds a verified commit and the block, and has not processed
the block with its witnesses, applies it as follows:

- if it holds the sidecar, it processes the block with the witnesses;
- otherwise it MAY process the block with
  [`witnesses_omitted`](#processproposal). It then stores no sidecar for that
  height.

**Invariant.** Tenderdash sets `witnesses_omitted` only for a block for which it
holds a verified commit. A block that is not committed is never processed
without its witnesses.

### Write-ahead log

Witness parts received from peers are logged and replayed like block parts.

## ABCI

All additions are new protobuf fields, so an application built against the
earlier ABCI version keeps working until activation, which it controls.

### CheckTx

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestCheckTx` | witness | bytes | Witness of the transaction. Empty if it has none. | 3 |

The application validates the witness in [`CheckTx`](../abci/methods.md#checktx),
both for `CheckTx_New` and for `CheckTx_Recheck`.

### PrepareProposal

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestPrepareProposal` | witnesses | repeated bytes | Witnesses of `txs`. Either empty, when no transaction has a witness, or one entry per transaction. | 14 |
| `RequestPrepareProposal` | max_witness_bytes | int64 | Budget for the encoded sidecar of this block. | 15 |
| `TxRecord` | witness | bytes | Witness to include with this transaction. | 3 |

Changes to [`PrepareProposal`](../abci/methods.md#prepareproposal):

- `max_tx_bytes` keeps its meaning and counts transactions only.
- The sidecar built from the `UNMODIFIED` and `ADDED` records must fit in
  `max_witness_bytes`. As for `max_tx_bytes`, the request may exceed the
  budget and the response must not.
- A record is matched to a mempool transaction by its `tx` bytes alone. The
  application MAY return a witness that differs from the one it received, for
  example one proof that replaces many signatures. The mempool entry is not
  changed.
- `witness` is ignored in `REMOVED` and `DELAYED` records.
- The application MUST mark a transaction whose witness is invalid as
  `REMOVED`.

### ProcessProposal

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestProcessProposal` | witnesses | repeated bytes | Witnesses of `txs`. Either empty or one entry per transaction. | 15 |
| `RequestProcessProposal` | witnesses_omitted | bool | The block is committed and Tenderdash does not supply its witnesses. | 16 |

Changes to [`ProcessProposal`](../abci/methods.md#processproposal):

- With `witnesses_omitted = false`, the application validates every witness.
  If any witness is invalid it MUST answer `REJECT`.
- With `witnesses_omitted = true`, `witnesses` is empty. The application MUST
  NOT validate witnesses and MUST NOT reject the block for lacking them. It
  executes the block as if every witness were valid.

### FinalizeBlock

`RequestFinalizeBlock.block` is the block without its sidecar. It carries
`Header.WitnessHash` and `Block.WitnessPartSetHeader`. Witnesses are not sent
to [`FinalizeBlock`](../abci/methods.md#finalizeblock).

### Application requirements

These are added to the [application requirements](../abci/app-requirements.md).

1. **Witnesses decide validity and nothing else.** For a block the application
   accepts, every field of `ResponseProcessProposal` is a function of the
   request without its witnesses and of the last committed state. The app
   hash, the transaction results, the events and the validator and parameter
   updates are the same whether the witnesses were validated or omitted.
2. **An invalid witness invalidates the block.** The application never accepts
   a block that contains a transaction with an invalid witness, not even with
   an error code for that transaction. Otherwise a node that executes the
   block without witnesses could not reproduce the result.
3. **Anything execution depends on is in the transaction.** If fees depend on
   the size or kind of the witness, the transaction declares it and the
   application checks the declaration against the witness when the witness is
   present.
4. **Witnesses are canonical.** The application SHOULD accept exactly one
   encoding of a witness for a given transaction and reject padding and unused
   bytes. Otherwise a relaying node can change a witness, and with it the
   `WTxID` and the space it takes in a block, without invalidating it.
5. **A witness is bound to its transaction.** What a witness signs or proves
   MUST cover the transaction bytes, so that a witness cannot be moved to
   another transaction.

A divergence between validated and omitted execution shows up as a different
app hash on the node that omits witnesses, which stops that node. Applications
should test both paths against each other.

## Mempool

- A mempool entry is a pair `(tx, witness)`. `mempool.max-tx-bytes` limits the
  sum of their lengths.
- Deduplication of received pairs is keyed by `WTxID`. A pair that fails
  `CheckTx` MUST NOT prevent another pair with the same `TxID` and a different
  witness from being checked. Otherwise anyone could block a transaction by
  sending it first with a broken witness.
- The mempool holds at most one entry for a `TxID`. A second pair with the
  same `TxID` is dropped while the first is held.
- When a block is committed, its transactions are removed from the mempool by
  `TxID`. An implementation MAY refuse to admit a committed `TxID` again.
- Transactions are gossiped with their witnesses
  ([Mempool channel](#mempool-channel)).

## Storage and pruning

- A node stores the sidecar separately from the block, as the bytes that were
  committed.
- A node MAY delete sidecars. Its **witness base** is the lowest height from
  which it keeps them. Deleting a block deletes its sidecar, so the witness
  base is never below the block store's base.
- A node SHOULD keep the sidecars of recent blocks, so that peers a few
  heights behind can still complete proposals and catch up. The length of that
  window is an open parameter of this draft.
- A sidecar above the witness base can be missing, when the node applied that
  block with witnesses omitted.

Deleting a sidecar does not change the block, its hash, its parts or anything
a block proves.

## Synchronization

### Block sync

A node that syncs chooses, per block, whether to ask for the sidecar
([messages](#block-sync-channel)).

- The block and its commit are verified exactly as today, including the
  part-set header check on the served block bytes. This does not involve the
  sidecar.
- With a sidecar: the node cuts the served bytes into parts, checks the
  resulting part-set header against `Block.WitnessPartSetHeader`, validates the
  sidecar ([Block validity](#block-validity)) and processes the block with its
  witnesses.
- Without a sidecar: the node processes the block with `witnesses_omitted`.
  The invariant holds, because block sync applies a block only with its
  verified commit.

A node that wants to validate every witness syncs from peers whose witness
base is low enough.

### ABCI handshake

When stored blocks are replayed into the application at start-up
([ABCI handshake](../consensus/consensus-recovery.md#start-up-abci-handshake)),
each block is processed with its sidecar if the node holds it, and with
`witnesses_omitted` otherwise. Every stored block has a commit.

### State sync

State sync is unchanged. It transfers no blocks and no witnesses.

## P2P messages

### Consensus channel

A new message on the `DataChannel`, next to
[BlockPart](../p2p/messages/consensus.md#blockpart):

**WitnessPart**

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| height | int64 | Height of the corresponding block. | 1 |
| round | int32 | Round of the corresponding proposal. | 2 |
| part | [Part](./data_structures.md#part) | A part of the encoded sidecar. | 3 |

One field is added to [NewValidBlock](../p2p/messages/consensus.md#newvalidblock):

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witness_parts | BitArray | Witness parts the node holds for this block. Empty when the block has no sidecar or the node does not know yet. | 6 |

A node sends a witness part to a peer only when, as far as it knows, the peer
holds every part of that block. Catch-up gossip for a committed height serves
witness parts only at or above the sender's witness base.

### Block sync channel

Fields added to the [block sync messages](../p2p/messages/block-sync.md):

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `BlockRequest` | with_witness | bool | Ask for the sidecar as well. | 2 |
| `BlockResponse` | witness | bytes | Encoded sidecar of the block, as committed. Empty when the block has none, when it was not requested or when the peer does not hold it. | 3 |
| `StatusResponse` | witness_base | int64 | Witness base of the peer. | 3 |

A peer that does not hold a requested sidecar still answers with the block.
The requester decides whether to ask another peer or to omit the witnesses.

### Mempool channel

One field is added to [Txs](../p2p/messages/mempool.md#txs):

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witnesses | repeated bytes | Witnesses of `txs`. Either empty or one entry per transaction. | 2 |

## RPC

Changes to the [RPC](../rpc/README.md). A transaction hash is the `TxID`
everywhere, as today.

| Route | Change |
| --- | --- |
| `broadcast_tx_async`, `broadcast_tx_sync`, `broadcast_tx_commit`, `check_tx` | New optional parameter `witness`. |
| `unconfirmed_txs` | The result lists the witness of each transaction. |
| `tx` | The result includes the witness when the node holds it. |
| `block`, `block_by_hash` | Unchanged. They return the block, which carries `witness_hash` and `witness_part_set_header`, without witnesses. |
| `block_witness` (new) | Returns the sidecar of a height, or an error when the node does not hold it. |
| `status` | The sync information reports the witness base. |

Events and the transaction index are unchanged and do not contain witnesses.

## Light clients

A light client hashes headers with the leaf rule in [Header](#header). Nothing
else changes: it verifies commits and `DataHash` proofs as today and never
needs a sidecar. A witness can be proven against `Header.WitnessHash` with a
Merkle proof of its `WTxID`; this draft defines no RPC for that.

## Security considerations

1. **Validation before voting.** Safety rests on validators validating
   witnesses before they prevote. The proposal-completeness rule and the
   invariant in [Applying a commit](#applying-a-commit) keep that unchanged.
2. **Omitted witnesses trust the commit.** A node that processes a block
   without witnesses relies on the validator set that signed its commit, as
   state sync and light clients already do. It no longer detects a committed
   block that contains an unauthorized transaction.
3. **The commit is not post-quantum.** Commits are BLS threshold signatures.
   Witnesses can carry post-quantum signatures, but an attacker who can forge
   BLS signatures can forge a commit, and a node that omits witnesses then has
   nothing else to check. Segregated witness makes large signatures affordable;
   it does not make consensus post-quantum.
4. **Mempool poisoning.** See the `WTxID` rule in [Mempool](#mempool).
5. **Witness malleability.** Tenderdash cannot tell a canonical witness from a
   padded one. See application requirement 4.
6. **Divergent execution.** An application that breaks requirement 1 or 2
   forks nodes that omit witnesses away from nodes that validate them.
7. **Availability.** After pruning, a transaction's authorization can be
   audited only on nodes that kept the sidecar. The chain does not guarantee
   that such nodes exist.
8. **Resource bounds.** Witness parts are accepted only for a block that
   declares a sidecar, are checked against a root that validators sign through
   the block, and are bounded by `Block.MaxWitnessBytes`.

## Out of scope

- Post-quantum signatures for consensus itself: votes, commits, vote
  extensions, core chain locks and the P2P handshake.
- The format, the versioning and the signature schemes of witnesses. They
  belong to the application.
- Fees and discounts for witness bytes.
- Proofs that a sidecar is available, such as erasure coding or sampling.
