# Block seeds

A block seed is a threshold signature that the quorum of a height releases once
the height is committed. Nobody can know it, or influence it, before the block is
decided, and everybody can check it afterwards. An application can use it as
randomness for what the block contains.

Block seeds exist from `CONSENSUS_VERSION_4`, and only for blocks for which the
application asks for one.

## What is signed

The quorum that committed block `h` signs, with the scheme it uses for votes
(see [signing](signing.md)):

```text
block_id_hash = SHA256(CanonicalBlockID{hash, part_set_header})
request_id    = SHA256("dpbseed" || le64(h))
message       = "dash-platform-block-seed-v1" || le64(h) || block_id_hash || chain_id
```

`block_id_hash` is the hash that the precommits for the block sign. The message
names no round: a block has one seed, whichever round committed it. A BLS
signature is unique, and only its canonical compressed encoding of 96 bytes is
accepted, so the seed of a block is one byte string.

`types/testdata/block_seed_v1.json` holds test vectors.

## When a seed is due

The application sets `seed_required` in `ResponsePrepareProposal` and
`ResponseProcessProposal`. It must be deterministic, like the app hash. Below
`CONSENSUS_VERSION_4` it is ignored.

A response that sets `seed_required` and changes to another quorum is invalid.
The quorum that signs the seed of `h` is therefore the one that must commit
`h+1`, and the seed needs no more live validators than the next block does.

The value is part of the saved state (`State.LastBlockSeedRequired`).
`ResponseInfo.last_block_seed_required` reports the application's view. A node
whose state and application disagree about the same height does not start. State
sync takes the value from the application after it checked the app hash.

## Releasing shares

A member signs its share for block `h` only if

1. a seed is due for `h`;
2. the block and its verified commit are in the block store. The block ID that is
   signed is read back from there;
3. `h` is the last committed height, and the node is neither block syncing nor
   replaying its WAL.

It need not wait for `FinalizeBlock`. The signature is made off the consensus
routine and retried if it fails. A member that restarts signs again and gets the
same bytes.

Fewer members than the threshold can neither compute the seed nor learn it
early, and a member that follows the rules signs only for a block whose commit
exists. So the seed is unknown to everybody until the block is final.

## Gossip

Two messages travel on the state channel:

- `SeedShare` goes to the members of the quorum. A member sends its own share at
  once and again every `timeout.propose / 8`, but between 250 ms and 1 s, until it
  knows the seed. It passes on every share it counts once, and again when a copy arrives at
  least half an interval later, a time that doubles with each repetition up to 16 intervals.
- `BlockSeed` goes to every peer, once, from each node that learns the seed, and
  to each peer at the next height that has not sent it.

A node checks shares for the last block it stored. It keeps a bounded number of
unchecked shares for the block after, since other members may have stored it
first. A share or seed that does not verify costs its sender the connection.
With enough shares a node recovers the seed, checks it against the quorum's
public key and stores it.

## The next block

Block `h+1` carries the seed in `Block.last_block_seed`. The block is valid only
if the field is present exactly when a seed is due, names height `h`, and
verifies for the last block ID under the public key of the quorum that committed
it. The header hash does not cover the field. The part set header does, like it
covers the witness part set header, and votes sign the whole block ID.

The field has one valid encoding: once in the block, holding the height and the
signature in this order and nothing else. A block with an unknown field in it is
invalid, so a later version can add one without changing which blocks are valid
under this version.

Below `CONSENSUS_VERSION_4` the field is ignored.

The application gets the seed in `RequestPrepareProposal.last_block_seed` and
`RequestProcessProposal.last_block_seed`. It must reject a proposal in which its
presence does not match what it asked for.

## Waiting for the seed

A node that lacks a seed that is due does not enter the propose step of round 0.
It stays in the new round step without a timeout, so the time the quorum needs
to sign is not taken from the proposer. It goes on when

- it knows the seed,
- it has a complete proposal, which carries the seed, or
- +2/3 of the validators prevoted for one block, or for nil, in the round.

Votes of later rounds move the node on as always. Rounds after 0 do not wait. A
proposer that enters its propose step without the seed proposes as soon as it
gets it, if the round still runs.

A block that carries a seed never waits for transactions, and nobody sends or
expects [proposer heartbeats](consensus-proposer-liveness.md) before it.

## Access

- The RPC method `block_seed` returns the seed of a height with the block ID hash
  and the quorum that signed it. To check it, a client builds the message from
  that block ID hash, and takes the chain ID, height and quorum from a proof it
  has verified. It need not know the block. A member that follows the rules signs
  one seed per height, and a valid seed needs more such members than could have
  signed another, so there is only one block ID hash for which a valid seed of a
  height exists.
- The event `BlockSeed` is published when the node learns the seed of the last
  block.
