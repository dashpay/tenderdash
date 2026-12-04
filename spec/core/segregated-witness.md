# Segregated Witness

> **Status: draft, not implemented.** This page specifies protocol changes
> proposed for `CONSENSUS_VERSION_3`. No released version implements them. Until
> they are implemented, the other pages of this specification describe the
> protocol in force and do not mention witnesses. The rationale, the rejected
> alternatives and the open questions are in
> [ADR D002](../../docs/architecture/adr-d002-segregated-witness.md).

## Overview

Today a transaction is one opaque byte string. Its signatures and proofs are
part of that string, so they count against the block size limit, are stored
with the block for as long as the block is stored, and are sent to every node
that syncs it.

Segregated witness splits what a client submits into two byte strings:

- the **transaction**, which says what to do and stays in the block;
- the **witness**, which proves that the transaction is authorized
  (signatures, public keys, proofs).

The witnesses of a block travel and are stored next to the block, in a
**witness sidecar**. The block commits to the sidecar, and validators need it
to vote. Once the block is committed, a node may delete the sidecar, and a node
that syncs old blocks may be configured to skip it.

Tenderdash does not interpret either byte string. The application defines the
split and validates witnesses.

The header, the header hash, `DataHash`, the transaction hash, light blocks and
state sync do not change. A block without witnesses has the same bytes and the
same hashes as today.

## Terms and digests

| Term | Definition |
| --- | --- |
| Transaction (`tx`) | An entry of [`Data.Txs`](./data_structures.md#data). Unchanged. |
| Witness | Bytes attached to one transaction. May be empty. |
| `TxID` | `SHA256(tx)`. This is the existing transaction hash (`Tx.Hash`). It does not depend on the witness. |
| `WTxID` | `SHA256("tenderdash/wtxid" ‖ TxID ‖ SHA256(witness))`. Identifies a transaction together with one witness. Used by the [mempool](#mempool) only. |
| Witness sidecar | The encoded [`WitnessData`](#witnessdata) of one block: one witness per transaction. |

A block **has a sidecar** when at least one of its transactions has a non-empty
witness.

## Data structures

### WitnessData

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witnesses | repeated bytes | Witness of each transaction of the block, in the order of `Data.Txs`. | 1 |

Content rules:

- `len(witnesses) == len(Data.Txs)`; entry `i` is at the position of
  transaction `i`.
- Entries may be empty, but at least one is not.

Encoding rules. The sidecar is the canonical protobuf encoding of
`WitnessData`: for each entry in order, the byte `0x0a`, the entry's length as
a minimal varint, and the entry's bytes, an empty entry included. Nothing else
is allowed. A node accepts sidecar bytes only if they are identical to the
canonical encoding of the value they decode to. This makes acceptance
independent of how lenient a protobuf decoder is, and leaves no room for bytes
the application never sees.

Part rules. Let `L` be the length of the sidecar; `0 < L <= Block.MaxWitnessBytes`.
The sidecar is cut into [parts](./data_structures.md#part) like a block
([MakeParts](./encoding.md#makeparts)), and the cut is fixed:

- `Total = ceil(L / BlockPartSizeBytes)`;
- every part except the last is exactly `BlockPartSizeBytes` (65,536 bytes)
  long, and the last is between 1 and `BlockPartSizeBytes` bytes long;
- for every part, `Proof.Index == Part.Index < Total` and
  `Proof.Total == Total`.

A node rejects a witness part that breaks these rules. Consensus and block sync
therefore derive the same part-set header from the same bytes. A node stores
and serves the sidecar as the bytes that were committed.

### Block

One optional field is added to the [Block](./data_structures.md#block):

| Name | Type | Description | Validation | Field Number |
| --- | --- | --- | --- | --- |
| WitnessPartSetHeader | [PartSetHeader](./data_structures.md#partsetheader) | Part count and Merkle root of the parts of the sidecar. | Absent, and not encoded, when the block has no sidecar. Otherwise `Hash` is of length 32 and `0 < Total <= ceil(Block.MaxWitnessBytes / BlockPartSizeBytes)`. | 6 |

This field is the block's commitment to its witnesses. It is part of the
encoded block, so the block's own part-set header covers it, and with it the
`BlockID` that validators sign and the next header's `LastBlockID`.

The sidecar itself is not part of the block. It is not counted in
`Block.MaxBytes` and its bytes are not covered by `BlockID.PartSetHeader`.

### Proposal

One optional field is added to the
[Proposal](./data_structures.md#proposal) and to its sign bytes:

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `Proposal` | witness_part_set_header | [PartSetHeader](./data_structures.md#partsetheader) | Equal to `Block.WitnessPartSetHeader` of the proposed block. Absent when the block has no sidecar. | 10 |
| `CanonicalProposal` | witness_part_set_header | `CanonicalPartSetHeader` | The same value, covered by the proposer's signature. Absent, and not encoded, when the block has no sidecar. | 8 |

A proposal for a block without a sidecar has the same sign bytes as today. The
field lets a node download witness parts and block parts at the same time, and
check each witness part against a value the proposer signed.

### ConsensusParams

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| [BlockParams](./data_structures.md#blockparams) | max_witness_bytes | int64 | Maximum length of the sidecar of one block. `0` forbids witnesses. | 4 |
| [VersionParams](./data_structures.md#versionparams) | `CONSENSUS_VERSION_3` | enum value | Enables the rules on this page. | 3 |
| `HashedParams` | block_max_witness_bytes | int64 | `Block.MaxWitnessBytes`, hashed into `Header.ConsensusHash`. | 6 |

- `max_witness_bytes >= 0`.
- `max_bytes + max_witness_bytes <= MaxBlockSizeBytes - 1,048,576`, that is,
  at most 103,809,024 bytes. A block together with its sidecar is then
  smaller than a block alone may be today, and the limits that are sized for
  one block keep holding: the memory a node needs for one proposal, and the
  ABCI message size, with 1 MiB left for the other fields of the message.
- `max_witness_bytes > 0` requires `consensus_version >= CONSENSUS_VERSION_3`.
- A zero `block_max_witness_bytes` is not encoded. With every other parameter
  equal, `ConsensusHash` is the same as without the field.
- Field number 3 of `BlockParams` is left unused: upstream Tendermint used it
  for `time_iota_ms`.

`Block.MaxBytes` keeps its meaning. While `max_witness_bytes > 0`, the space
for transactions (`MaxDataBytes`) is reduced by 42 bytes, the largest encoding
of `Block.WitnessPartSetHeader`. While it is zero, `MaxDataBytes` is computed
as today.

## Activation

The rules on this page apply to the block at height `H` when the consensus
parameters in force at `H` have
`Version.ConsensusVersion >= CONSENSUS_VERSION_3`. The application turns them on
with a consensus parameter update.

| Height | Parameters in force | Effect |
| --- | --- | --- |
| `A` | old | The application returns the update. `Header(A).NextConsensusHash` commits to the new parameters. Block `A` follows the old rules and has no sidecar. |
| `A + 1` and later | new | The rules on this page apply. Blocks may have sidecars once `Block.MaxWitnessBytes > 0`. |

- Every validator must run software that implements `CONSENSUS_VERSION_3`
  before height `A`: block `A` already commits to the new parameters.
- A node MUST refuse a parameter update to a consensus version it does not
  implement, and stop. Software released before this rule does not behave
  that way, which is one more reason to upgrade every node first.
- Once `CONSENSUS_VERSION_3` is in force, an update to a lower version is
  invalid. `max_witness_bytes` may be set back to `0`; this forbids witnesses
  in new blocks and changes nothing about stored ones.
- A chain may start at `CONSENSUS_VERSION_3` from genesis.
- Proposer selection and proposer liveness under version 3 are those of
  version 2.
- Replay and sync apply to each height the parameters that were in force at
  that height.

While witnesses are forbidden (`consensus_version < 3` or
`max_witness_bytes == 0`):

- a block with a `WitnessPartSetHeader`, or a proposal with a
  `witness_part_set_header`, is invalid;
- the mempool rejects a transaction that arrives with a non-empty witness;
- no ABCI request carries a witness, and no node accepts a witness part.

## Block validity

These checks are added to the
[proposal-validity summary](../consensus/consensus-transitions.md#proposal-validity-summary).

On the block alone, wherever a block is validated:

1. `Block.WitnessPartSetHeader` is absent, or witnesses are allowed at this
   height and the field is within its bounds.

On the sidecar, wherever a sidecar is validated:

1. Every part passes the [part rules](#witnessdata) and its Merkle proof
   against `Block.WitnessPartSetHeader`.
2. The assembled bytes are at most `Block.MaxWitnessBytes` long and are the
   canonical encoding of a `WitnessData`. The number of entries is checked
   against `len(Data.Txs)` while decoding, before memory is allocated for
   them.
3. `len(witnesses) == len(Data.Txs)`, and at least one witness is not empty.

A sidecar whose parts pass check 1 and which fails check 2 or 3 makes the block
invalid. No peer is blamed for it: the bytes are the ones the block commits to.

Two blocks can have the same header, and so the same hash, and different
sidecars. They differ in `Block.WitnessPartSetHeader` and therefore in
`BlockID.PartSetHeader`. Consequently:

- a cached result of block validation says nothing about the sidecar; sidecar
  validity is established for the exact block each time it is needed;
- a `ProcessProposal` result is reused only for the same complete `BlockID`,
  never for the same header hash alone, in consensus and in block sync.

Whether the witnesses authorize the transactions is decided by the application
in [`ProcessProposal`](#processproposal).

## Consensus

Changes to the [consensus protocol](../consensus/consensus.md).

### Creating the proposal

Changes to [Creating the proposal](../consensus/consensus-happy-path.md#3a-creating-the-proposal-proposer-only):

1. The mempool is reaped within the block's byte and gas budget, as today, and
   within `Block.MaxWitnessBytes` for the witnesses, counted as they will be
   encoded in the sidecar.
2. `PrepareProposal` receives the witnesses and the witness budget, and
   returns one witness with every transaction record
   ([PrepareProposal](#prepareproposal)).
3. The proposer builds the sidecar from the included records, in their final
   order. If at least one witness is not empty, it encodes the sidecar, cuts
   it into parts and sets `Block.WitnessPartSetHeader`. The block is then cut
   into parts as today.
4. The proposal carries `witness_part_set_header` and is signed.
5. The proposer sends the `Proposal`, the block parts and the
   [witness parts](#consensus-channel). Its own witness parts go through the
   write-ahead log like its own block parts.
6. A recorded valid block is proposed again only if the proposer also holds
   its sidecar (`checkValidBlock`). Otherwise the proposer builds a new block,
   as it does today when the valid block is not timely.

### Receiving the proposal

Changes to [Receiving the proposal and block](../consensus/consensus-happy-path.md#4-receiving-the-proposal-and-block):

1. When a proposal with a `witness_part_set_header` is accepted, the node
   creates a witness part set from it, unless one for the same header is
   under way.
2. A witness part is accepted only into a witness part set that is under way.
   Its Merkle proof and the part rules are checked on arrival. A failure is
   charged to the sender's invalid-proof budget, as for block parts. A witness
   part that arrives when no witness part set is under way is dropped, like a
   block part in the same situation.
3. When the block is assembled, the proposal's `witness_part_set_header` must
   equal `Block.WitnessPartSetHeader`, both absent included. If they differ,
   the proposal is dropped, as it is when the block hash differs. A node that
   downloads a block for a commit, without a proposal, creates the witness
   part set from the assembled block.
4. When the last witness part arrives, the sidecar is validated
   ([Block validity](#block-validity)).
5. The proposal is complete when, in addition to the present conditions, the
   block has no sidecar or its sidecar is held and valid:

   `complete() ≡ Proposal ≠ nil ∧ ProposalBlock ≠ nil ∧ (¬hasSidecar(ProposalBlock) ∨ ProposalWitness ≠ nil) ∧ (Proposal.POLRound < 0 ∨ Prevotes(POLRound).HasTwoThirdsMajority())`

`Block.MaxWitnessBytes` adds to the data that must reach validators within the
propose timeout. The application has to account for it when it sets
`TimeoutParams` and `SynchronyParams`.

### Processing a block

**Rule.** In consensus, a block that has a sidecar is passed to
`ProcessProposal` only together with its valid sidecar. Consensus never sets
[`witnesses_omitted`](#processproposal).

The rule holds on every path that processes a block, not only when a proposal
completes:

- prevote, including the prevote sent when the propose timeout expires: a
  block whose sidecar is not held and valid gets a nil prevote;
- precommit and relock, including for a block that arrived after the node's
  own prevote;
- polka processing and vote-extension processing;
- applying a commit.

A validator therefore never signs a non-nil prevote, a precommit or a vote
extension for a block with a sidecar unless the application accepted that
block with its witnesses. A proposer that withholds the sidecar gets nil
prevotes, like a proposer that withholds block parts.

The arrival of the last valid witness part re-evaluates whatever was waiting
for the block, exactly as the arrival of the last block part does today,
including when the node has already prevoted nil.

A sidecar belongs to one block, identified by its `BlockID`. It is kept for as
long as that block's parts are kept: as the proposal block, the valid block,
the locked block or the target of a commit. It is discarded with them and never
attached to another block.

### Applying a commit

Changes to [Commit handling](../consensus/consensus-commit.md).

A commit is verified against the block as today; the sidecar plays no part in
that. A node applies a committed block that has a sidecar only when it holds
the valid sidecar. Until then the commit stays parked, as it does today while
the block is missing, and the node downloads witness parts for the commit's
block like block parts.

A node whose peers cannot supply the sidecar cannot advance through consensus.
Consensus does not fall back to block sync on its own, so the operator has to
restart the node into [block sync](#block-sync) or state sync. Whether such a
node can then catch up depends on peers that still hold the sidecars, or on a
trust anchor; see [Storage and pruning](#storage-and-pruning).

For a committed block, a sidecar that matches `Block.WitnessPartSetHeader` and
is invalid, or a `ProcessProposal` rejection with the witnesses supplied, means
that the signers committed an invalid block. The node reports it the way it
reports a committed block that the application rejects today, and stops. It
MUST NOT process that block with witnesses omitted.

### Gossip

Witness parts are gossiped like block parts. For every peer, a node tracks the
witness part-set header and the witness parts the peer holds for its current
target, next to the block part-set header and block parts it tracks today. It
learns them from the proposals it exchanges with the peer and from
[`NewValidBlock`](#consensus-channel), refreshes them on the same occasions,
and serves witness parts from the same sources: the current proposal, the valid
or locked block, and, for a committed height, the store.

### Write-ahead log and storage

Witness parts, the node's own and those received from peers, are logged and
replayed like block parts.

When a block is saved, its sidecar and its [witness status](#storage-and-pruning)
are saved in the same atomic write, before the end of the height is logged.
After a crash a node can then tell a sidecar that was never stored from one
that was lost.

## ABCI

All additions are new protobuf fields, so an application built against the
earlier ABCI version keeps working until activation, which it controls.
`witnesses_omitted` is an assertion by Tenderdash on its own application
connection; it is not a proof.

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
| `RequestPrepareProposal` | max_witness_bytes | int64 | Budget for the sidecar of this block. | 15 |
| `TxRecord` | witness | bytes | Witness to include at this transaction's position. | 3 |

Changes to [`PrepareProposal`](../abci/methods.md#prepareproposal):

- `max_tx_bytes` keeps its meaning and counts transactions only.
- The sidecar built from the `UNMODIFIED` and `ADDED` records must fit in
  `max_witness_bytes`. Tenderdash validates this like the other response
  limits.
- A record is matched to a mempool transaction by its `tx` bytes alone. The
  application MAY return a witness that differs from the one it received
  ([requirement 6](#application-requirements)). The mempool entry is not
  changed.
- `witness` is ignored in `REMOVED` and `DELAYED` records.
- The application MUST mark a transaction that the block's witnesses do not
  authorize as `REMOVED`.

### ProcessProposal

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `RequestProcessProposal` | witnesses | repeated bytes | Witnesses of `txs`. Either empty or one entry per transaction. | 15 |
| `RequestProcessProposal` | witnesses_omitted | bool | The block has a sidecar and Tenderdash does not supply it. | 16 |
| `RequestProcessProposal` | witness_part_set_header | [PartSetHeader](./data_structures.md#partsetheader) | `Block.WitnessPartSetHeader` of the block. Absent when the block has no sidecar. | 17 |

Changes to [`ProcessProposal`](../abci/methods.md#processproposal):

- With `witnesses_omitted = false`, the application validates the witnesses.
  If any transaction is not authorized it MUST answer `REJECT`.
- With `witnesses_omitted = true`, `witnesses` is empty. The application MUST
  NOT validate witnesses and MUST NOT reject the block for lacking them. It
  executes the block as if every transaction were authorized.

Tenderdash sets `witnesses_omitted` only in the two cases defined under
[Synchronization](#synchronization).

### FinalizeBlock

`RequestFinalizeBlock.block` is the block without its sidecar. It carries
`Block.WitnessPartSetHeader`. Witnesses are not sent to
[`FinalizeBlock`](../abci/methods.md#finalizeblock).

### Application requirements

These are added to the [application requirements](../abci/app-requirements.md).

1. **Witnesses decide validity and nothing else.** For a block the application
   accepts, execution is a function of the request without `witnesses` and
   `witnesses_omitted`, and of the last committed state. This covers every
   field of `ResponseProcessProposal`, the events included, and the execution
   context that later calls for the same block rely on: `ExtendVote`,
   `VerifyVoteExtension` and `FinalizeBlock`.
2. **An unauthorized transaction invalidates the block.** The application never
   accepts a block that contains a transaction its witnesses do not authorize,
   not even with an error code for that transaction. Otherwise a node that
   executes the block without witnesses could not reproduce the result.
3. **Anything execution depends on is in the transaction.** If fees depend on
   the size or kind of a witness, the transaction declares it and the
   application checks the declaration against the witness when the witness is
   present.
4. **Witnesses are not malleable.** The application MUST ensure that nobody
   without the signing keys can turn a valid witness into a different valid
   one for the same transaction. That takes strict parsing with no padding and
   no ignored bytes, and signature checks that exclude equivalent encodings of
   one signature. Otherwise a relaying node can change a witness, its `WTxID`
   and the space it takes in a block.
5. **A witness cannot be reused.** What the witnesses of a block prove MUST
   cover the bytes of every transaction they authorize, so that a witness
   cannot authorize any other transaction.
6. **The meaning of a position belongs to the application.** Tenderdash only
   requires one entry per transaction. The application decides what the entry
   at a position authorizes. It MAY let one entry authorize several
   transactions of the same block, the others having empty entries, as long
   as requirements 1 to 5 hold for the block as a whole.
7. **A verdict belongs to a block and its witnesses.** `hash` does not
   identify the witnesses. An application that keeps a verdict or an
   execution context for a block keys it on `hash` together with
   `witness_part_set_header`.

A divergence between validated and omitted execution in a hashed result (the
app hash, the code, data and gas of a transaction result, the validator and
parameter updates) stops the node that omits witnesses, because the header no
longer matches. A divergence in events or in other fields that are not hashed
goes unnoticed on that node. Applications should test both paths against each other and
compare the complete responses.

## Mempool

- A mempool entry is a pair `(tx, witness)`. `mempool.max-tx-bytes` limits the
  sum of their lengths, and the pool's total size counts both. The capacity of
  the mempool channel is computed for one pair of that size.
- A pair whose witness cannot fit in `Block.MaxWitnessBytes` is not admitted,
  and is evicted on recheck if the limit shrinks.
- The mempool holds at most one pair for a `TxID`, and installs it atomically:
  two pairs with the same `TxID` that are checked at the same time cannot both
  be admitted.
- A received pair whose `TxID` is already held is dropped before `CheckTx` is
  called, and is not remembered.
- A pair that fails `CheckTx` is remembered by its `WTxID`, in a bounded cache,
  and only that exact pair is refused later. A pair with the same `TxID` and a
  different witness is checked on its own. Otherwise anyone could block a
  transaction by sending it first with a broken witness.
- When a block is committed, its transactions are removed from the mempool by
  `TxID`, whatever witness the block carried. A committed `TxID` SHOULD be
  refused afterwards, with a cache keyed by `TxID` that is separate from the
  `WTxID` cache.
- Transactions are gossiped with their witnesses
  ([Mempool channel](#mempool-channel)).

## Storage and pruning

- A node stores the sidecar separately from the block, as the bytes that were
  committed.
- For every stored block that has a sidecar, the node records its **witness
  status**: `validated`, when this node processed the block with its
  witnesses, or `omitted`.
- A node MAY delete sidecars. Deleting one does not change its block, the
  block's hash or parts, the witness status, or anything a block proves.
- The **witness base** of a node is the lowest height such that the node holds
  the sidecar of every block that has one, from that height up to its latest
  block. Deleting a block deletes its sidecar, so the witness base is never
  below the block store's base.
- A node SHOULD keep the sidecars of recent blocks, so that peers a few
  heights behind can still complete proposals and commits. The length of that
  window is an open parameter of this draft. It has to be settled before
  activation: a node that validates witnesses and falls behind further than
  its peers' windows can catch up only through state sync, an archive peer or
  a trust anchor.

## Synchronization

### Block sync

By default a node that syncs validates witnesses. For every block that has a
sidecar it [requests the sidecar](#block-sync-channel) and processes the block
with its witnesses. If no peer supplies it, the node waits and tries other
peers. It MUST NOT omit witnesses because peers lack them: peers are not
trusted to decide what a node validates.

A node omits witnesses only for the block of its **witness trust anchor** and
for that block's ancestors. The anchor is a height and block hash that the
operator configured, like the trust height and hash of state sync. No anchor is
configured by default.

- Before it omits any witness, the node establishes the hash of every block
  from its current height up to the anchor. It fetches headers backwards from
  the anchor's hash and checks each `LastBlockID` link, as backwards
  verification of light blocks does.
- The node MAY process a block with `witnesses_omitted`, without requesting
  the sidecar, only if the block's hash is the one established for its
  height. Omission therefore applies only to proven ancestors of the anchor.
  A peer that serves a different block for such a height is faulty.
- An anchor that the node cannot connect to its own chain this way is an
  error reported to the operator. It is never a reason to omit.
- Block sync does not hand over to consensus below the anchor's height.
- Above the anchor's height the node validates witnesses.

The steps for one block:

1. The block and its commit are verified exactly as today: the part-set
   header is rebuilt from the served block bytes, and the commit for this
   height is verified against the validator set of this height for the
   resulting `BlockID`. This comes before `ProcessProposal` in both modes.
2. With a sidecar: the node cuts the served sidecar bytes into parts and
   compares the resulting part-set header with `Block.WitnessPartSetHeader`.
   If they differ, the peer is faulty, as a peer that serves a wrong block is,
   and the node asks another. If they match, the node validates the sidecar
   ([Block validity](#block-validity)) and processes the block with its
   witnesses. An invalid sidecar or a rejection by the application stops the
   node, as in [Applying a commit](#applying-a-commit); it never falls back to
   omitting.
3. When the node did not request the sidecar, which it may do only for the
   anchor block and its proven ancestors: it processes the block with
   `witnesses_omitted`.
4. The application's verdict on the commit's vote extensions follows
   processing, as today.

Sidecars count against block sync's limits for data in flight. A witness
response that was not requested is refused.

When block sync hands over to consensus, consensus validates every block with
its witnesses, whatever the anchor.

### ABCI handshake

When stored blocks are replayed into the application at start-up
([ABCI handshake](../consensus/consensus-recovery.md#start-up-abci-handshake)),
each block that has a sidecar is processed with the sidecar if the node holds
it. Otherwise it is processed with `witnesses_omitted`, provided the store
records a witness status for it. Replay relies on the node's own store, as it
does today: these are blocks the node already applied, and their witness
status says how. A block with a sidecar and no recorded witness status is
treated as not yet validated: the node obtains the sidecar or stops.

An operator who starts a node from a store produced elsewhere trusts that
store as a whole, as with a trust anchor at its latest height.

A block that was saved and not yet applied was saved together with its sidecar
([Write-ahead log and storage](#write-ahead-log-and-storage)), so it is
processed with its witnesses, unless its witness status is `omitted`.

### State sync

State sync is unchanged. It transfers light blocks and application snapshots,
no block bodies and no witnesses. Blocks below the snapshot are never executed,
so they have no witness status.

## P2P messages

### Consensus channel

A new message on the `DataChannel`, next to
[BlockPart](../p2p/messages/consensus.md#blockpart). Its tag is 34 in the P2P
`Envelope` and 15 in the consensus `Message` that the write-ahead log uses.

**WitnessPart**

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| height | int64 | Height of the corresponding block. | 1 |
| round | int32 | Round of the corresponding proposal. | 2 |
| part | [Part](./data_structures.md#part) | A part of the sidecar. | 3 |

As for block parts, the round of a witness part is not checked.

Two fields are added to [NewValidBlock](../p2p/messages/consensus.md#newvalidblock):

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witness_part_set_header | [PartSetHeader](./data_structures.md#partsetheader) | Witness part-set header of the announced block. Absent when the block has no sidecar or the node does not know it yet. | 6 |
| witness_parts | BitArray | Witness parts the node holds for that header. Its length must equal `witness_part_set_header.Total`. | 7 |

### Block sync channel

New messages, with the P2P `Envelope` tags 35, 36 and 37:

| Message | Name | Type | Description | Field Number |
| --- | --- | --- | --- | --- |
| `WitnessRequest` | height | int64 | Height of the block whose sidecar is requested. | 1 |
| `WitnessResponse` | height | int64 | Height of the block. | 1 |
| `WitnessResponse` | witness | bytes | The sidecar of the block, as committed. Never empty. | 2 |
| `NoWitnessResponse` | height | int64 | The peer does not hold a sidecar for this height. | 1 |

A `WitnessResponse` is at most `MaxBlockSizeBytes` long, like a
`BlockResponse`. The requester knows from the block whether a sidecar exists,
so it never asks for one that does not.

One field is added to `StatusResponse`:

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witness_base | int64 | [Witness base](#storage-and-pruning) of the peer. | 3 |

A peer that advertises a witness base and then answers `NoWitnessResponse` at
or above it is faulty.

### Mempool channel

One field is added to [Txs](../p2p/messages/mempool.md#txs):

| Name | Type | Description | Field Number |
| --- | --- | --- | --- |
| witnesses | repeated bytes | Witnesses of `txs`. Either empty or one entry per transaction. | 2 |

## RPC

Changes to the [RPC](../rpc/README.md). A transaction hash is the `TxID`
everywhere, as today. Events and the transaction index are unchanged and do not
contain witnesses.

| Route | Change |
| --- | --- |
| `broadcast_tx` and its deprecated variants, `check_tx` | New optional parameter `witness`. |
| `unconfirmed_txs`, `unconfirmed_tx` | The result includes the witness of each transaction. |
| `tx`, `tx_search` | The result includes the witness the transaction was committed with, read from the stored sidecar by height and index. The result distinguishes an empty witness from a sidecar the node does not hold. |
| `block`, `block_by_hash` | They return the block, which carries `witness_part_set_header`, without witnesses. |
| `block_witness` (new) | Returns the sidecar of a height, or an error when the node does not hold it. |
| `status` | The sync information reports the witness base and the lowest height from which every block has the witness status `validated`. |

A witness returned over RPC is not authenticated: the proof returned by `tx`
with `prove = true` covers the transaction only. See
[Light clients](#light-clients).

## Light clients

Light clients are not affected. Headers and their hashes do not change, commits
and `DataHash` proofs are verified as today, and no sidecar is needed.

A sidecar can be authenticated only with the bytes of its block, through
`Block.WitnessPartSetHeader`, or, before the block is assembled, by the
proposer's signature on the proposal. The header does not commit to witnesses, so there
is no compact proof that a transaction was committed with a given witness.

## Security considerations

1. **Validation before voting.** Safety rests on validators validating
   witnesses before they sign. The rule in
   [Processing a block](#processing-a-block) covers every path to a signature.
2. **Consensus never omits.** A node that follows consensus validates every
   witness, also when a commit arrives before the sidecar. An attacker who
   withholds the sidecar can delay such a node; it cannot make it execute a
   transaction without checking its authorization.
3. **Omission is an operator's decision.** Witnesses are omitted only for
   proven ancestors of a trust anchor the operator configured, and on replay
   of blocks the node itself stored. Peers cannot cause omission, and cannot
   feed a node blocks outside the anchor's chain without witnesses. For those
   ancestors the node relies on the anchor and on the commits, as state sync
   and light clients rely on their trusted block.
4. **Evidence of an invalid committed block is never discarded.** See
   [Applying a commit](#applying-a-commit).
5. **This page does not make consensus post-quantum.** Witnesses can carry
   post-quantum signatures. Everything else a node relies on stays classical:
   commits and vote extensions (BLS threshold signatures), the validator sets
   and core chain locks that come from Dash Core, light blocks, and the P2P
   handshake.
   An attacker who can forge BLS signatures can forge commits and can
   impersonate peers. A node that validates witnesses still rejects forged
   transactions in that case; a node below its trust anchor does not. After
   sidecars are pruned, the post-quantum evidence that old transactions were
   authorized is gone, and that history can be re-validated only from nodes
   that kept the sidecars.
6. **Mempool poisoning.** See the `WTxID` rules in [Mempool](#mempool).
7. **Witness malleability.** Tenderdash cannot tell a canonical witness from a
   padded one. See application requirement 4.
8. **Divergent execution.** An application that breaks requirement 1 or 2
   makes nodes that omit witnesses stop, or diverge silently in results that
   are not hashed.
9. **Availability.** The chain does not guarantee that anyone keeps old
   sidecars.
10. **Resource bounds.** Witness parts are accepted only into a part set whose
    header the proposer signed or the block commits to. The sidecar is bounded
    by `Block.MaxWitnessBytes`, and a block with its sidecar by
    `MaxBlockSizeBytes`.

## Out of scope

- Post-quantum signatures for consensus itself: votes, commits, vote
  extensions, core chain locks and the P2P handshake.
- The format, the versioning and the signature schemes of witnesses. They
  belong to the application.
- Fees and discounts for witness bytes.
- Proofs that a sidecar is available, such as erasure coding or sampling.
- A commitment to witnesses in the header, for compact witness proofs.

## Test vectors

To be added with the implementation: `WTxID`; canonical and non-canonical
sidecar encodings with empty and non-empty entries; sidecars of one part, of
exactly one full part and of several parts; proposal sign bytes with and
without `witness_part_set_header`; `ConsensusHash` with a zero and a positive
`max_witness_bytes`; a `RequestProcessProposal` at the size limits.
