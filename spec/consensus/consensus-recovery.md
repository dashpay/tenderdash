---
order: 7
---

# Recovery and synchronisation

## Write-ahead log

The consensus WAL (`internal/consensus/wal.go`; file layout in
[WAL](./wal.md)) records, per height:

| Record | Written by | Durability |
| -------- | ------------ | ------------ |
| `msgInfo` — proposal, block part, vote or commit, with the peer id and receive time; a peer's vote only as in the next row | `walMiddleware` (`internal/consensus/msg_handlers.go`) | peer messages `Write` (buffered); the node's own messages `WriteSync` (fsync), **panic** on failure |
| `msgInfo` — a peer's vote, once its signatures verify and the vote set takes it or finds it conflicting, before anything acts on it | `recordPeerVote` (`internal/consensus/state_add_vote.go`) | `Write`; a failure is only logged |
| `msgInfo` — round skip certificate, once verified and news | `AddRoundSkipCertificateAction.Execute` | `Write`; a failure is only logged |
| `timeoutInfo` — every tock | `State.receiveRoutine` | `Write` |
| `EventDataRoundState` — every step change | `EventPublisher.PublishNewRoundStepEvent` | `Write` |
| `EndHeightMessage{h}` | `ApplyCommitAction.Execute`, after `SaveBlock` and before `FinalizeBlock` | `WriteSync`, **panic** on failure |

`verificationBudgetMiddleware` wraps `walMiddleware`, so a message dropped
for budget reasons leaves no WAL record; neither does a peer vote that is a
duplicate, for another height, or rejected by verification, the verification
budget or the application. Proposer heartbeats and round skip
votes are never written (`livenessMessage`). Before signing a proposal or a vote
the WAL is flushed and fsynced (`EnterProposeAction.Execute`,
`voteSigner.signVote`) so that replay reproduces the same message for the
private validator's double-sign protection. A failed sync stops the vote
(`signVote` returns the error, nothing is signed) but not the proposal:
`EnterProposeAction.Execute` logs it and proposes anyway. An empty WAL starts with
`EndHeightMessage{0}` (`BaseWAL.OnStart`).

## Start-up: ABCI handshake

`Handshaker.Handshake` (`internal/consensus/replay.go`) calls ABCI `Info` and
`BlockReplayer.Replay` (`internal/consensus/replayer.go`) with the
application's `(LastBlockHeight, LastBlockAppHash)`:

1. If the application height is 0: `InitChain` with the genesis validator
   set, parameters, `InitialCoreHeight`; when Tenderdash itself is at height
   0 the returned validator set, parameters, app hash and optional genesis
   time become the initial state (`execInitChain`).
2. `replayState.validate`: the application may not be ahead of the block
   store; the state may not be ahead of the store; the store may be at most
   one block ahead of the state; a truncated store must not have pruned the
   blocks the application needs.
3. Cases (`syncStateIfItIsEqualStore`, `syncStateIfItIsOneAheadOfStore`):

| Store vs state | App vs state | Action |
| ---------------- | -------------- | -------- |
| equal | behind | replay stored blocks into the application: per block `ProcessProposal(round = commit.Round)`, `VerifyCommitExtensions`, `FinalizeBlock` (`replayBlock`); the resulting app hash must equal the block's; a rejected commit vector stops replay (`commitExtensionsReplayError`) |
| equal | equal | app hash must equal `state.LastAppHash` |
| store = state + 1 | behind state | replay all but the last block as above, then apply the last one through `BlockExecutor.ApplyBlockWithWitnesses` with the real application |
| store = state + 1 | equal state | apply the last block with the real application (`syncStateAt`) |
| store = state + 1 | equal store | the application already finalized it: apply the last block against a **mock** application that replays the saved `ABCIResponses` (`newMockProxyApp`), so that state and store catch up without re-executing |

Each replayed block is processed with the consensus parameters in force at
its height. From `CONSENSUS_VERSION_3`, a block that has a witness sidecar is
processed as `spec/core/segregated-witness.md` ("ABCI handshake") requires
(`BlockReplayer.replayWitnesses`):

| Sidecar held | Witness status | Block applied (height ≤ state height) | `ProcessProposal` |
| -------------- | ---------------- | --------------------------------------- | ------------------- |
| yes | any | yes | with the sidecar |
| yes | `validated` or none | no | with the sidecar |
| yes | `omitted` | no | `witnesses_omitted` |
| no | `validated` or `omitted` | yes | `witnesses_omitted` |
| no | `omitted` | no | `witnesses_omitted` |
| no | none | either | replay stops |
| no | `validated` | no | replay stops |

`replayBlock` loads the validator set of each height at every consensus
version. From `CONSENSUS_VERSION_3` it also compares the `ProcessProposal` result with the stored header
(app hash, results hash, `NextValidatorsHash`, `NextConsensusHash`,
`ValidateHeaderWithRoundState`) before `FinalizeBlock`; for the last block,
`FinalizeBlock` does that comparison itself before it calls the application.
Below version 3 a loaded block's witness part set header is cleared.

Replay stops, and the node does not start, when a sidecar it needs is not
held, a stored witness status or sidecar part is corrupt or cannot be read,
the stored sidecar does not match the block or is invalid, the application
rejects the block,
the `ProcessProposal` result does not match the header, or the parameters or
validators of a height are not stored. The error names the height, the failed
step and the remedy: check the application and the stores, or roll back and
re-sync the node; for a failed database read, check the database and disk
and restart. Replay never falls back to omitting witnesses. `LoadBlock`,
`LoadBlockMeta` and `LoadSeenCommitAt` panic on a corrupt or unreadable
record.

## Start-up: WAL catch-up

`State.OnStart` (`internal/consensus/state.go`) rebuilds `LastCommit` from
the stored seen commit (`updateStateFromStore`), opens the WAL, starts the
ticker and, unless `doWALCatchup` was disabled by block sync, runs
`State.catchupReplay`:

- the WAL must **not** contain `#ENDHEIGHT h` for the current height;
- it must contain `#ENDHEIGHT h − 1` (`0` at `InitialHeight`);
- every record after it is replayed through `readReplayMessage`: step
  events are only logged (except as below), `msgInfo`s are dispatched with `fromReplay` (no
  peer budgets, no evictions), tocks go through `handleTimeout`. With
  `WalSkipRoundsToLast`, a replayed proposal for a later round advances
  the round directly. The node instead replays the full height in WAL order
  if a vote arrives ahead of its round, a later round has votes before its
  proposal, or a propose step skips a round (`canSkipWALRounds`).
  On `CONSENSUS_VERSION_2` chains that skip rounds the setting
  is ignored, and a replayed `Propose` step event re-enters the recorded round
  and propose step (`State.replaySkipsRounds`, `State.readReplayMessage`;
  [Recovery](./consensus-proposer-liveness.md#recovery));
- replay mode: the node does not propose (`EnterProposeAction.Execute`) and
  does not refuse a proposal as received too late, only as received too early
  (`StateData.proposalIsTimely`), but it may still attempt to
  sign votes: replayed messages drive the normal actions, and neither
  `prevoter.Do` nor `voteSigner.signVote` checks replay mode, so a replayed
  step can also produce a vote that was never signed before the crash. Its
  earlier votes also come back from the WAL as internal messages. Conflicting
  block votes are prevented by the signer's persisted state: `FilePV` reuses
  the stored block signature for identical sign bytes at the same
  height/round/step (re-signing only precommit extensions) and refuses
  regressions and conflicting sign bytes (see [WAL](./wal.md)).
  `DashCoreSignerClient` keeps no such state in Tenderdash;
- a corrupted WAL is backed up to `<wal>.CORRUPTED`, repaired by truncating
  at the first undecodable record (`repairWalFile`), and replay is retried
  once; other errors are logged and the node starts anyway.

Then `receiveRoutine` starts and `ScheduleRound0` arms the first tock.

## Crash windows

| Crash point | Recovery |
| ------------- | ---------- |
| Before `SaveBlock` | WAL replay re-delivers the height's messages and timeouts; the node re-reaches the same step |
| After `SaveBlock`, before `FinalizeBlock` completed (with or without `EndHeightMessage{h}`) | handshake case "store = state + 1, app = state": `ApplyBlockWithWitnesses` with the real application; a block with a witness commitment was saved with its witness status in the same write, `validated` with its sidecar or `omitted` without one. After a crash in consensus without the marker, `catchupReplay(h + 1)` then fails with "WAL does not contain #ENDHEIGHT for h"; the error is not a corruption error, so `State.OnStart` logs it and starts without replay. After a crash during block sync, the node may apply further blocks before consensus starts |
| After `FinalizeBlock`, before `stateStore.Save` | handshake case "app = store": mock replay from saved `ABCIResponses` (`BlockExecutor.FinalizeBlock` saves them **before** calling the application) |

## Block-sync handover

`Reactor.SwitchToConsensus(state, skipWAL, targetHeight)`
(`internal/consensus/reactor.go`):

1. If `targetHeight > state.LastBlockHeight` (peers reported more blocks than
   were applied), arm `catchupTracker` so that `EnterPropose` refuses to
   propose until the node passes `targetHeight` or `maxCatchupSuppression`
   (10 min) elapses; a block built from present-day application state must
   not be proposed into a height the network committed long ago.
2. Rebuild `LastCommit` from the stored seen commit; `updateToState`; start
   `State`; publish the step; mark syncing complete; with `skipWAL`, disable
   WAL catch-up.

While the reactor is still in sync mode (`WaitSync`) it ignores data, vote
and vote-set-bits messages.

A node that restarts mid-height and re-joins through consensus (no block
sync) relies on peers' commit gossip for the heights it missed
([Commit gossip](./consensus-commit.md#commit-gossip)): the proposer-selector
reconstruction reads proposers from the block store to resynchronise the
round-robin (`proposerFromStore`).
