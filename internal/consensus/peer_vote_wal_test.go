package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// A peer vote is written to the write-ahead log only once the vote set has
// verified and taken it. Replay re-verifies every record and adds only what
// verifies, so a vote the node rejected would change nothing on replay, and a
// vote dropped for want of verification budget would be added on replay, which
// draws on no budget.
func TestPeerVoteReachesWALOnlyOnceAccepted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	testCases := []struct {
		name string
		// stored is delivered first and must be taken and written once.
		stored func(h *floodHarness, sd *StateData) *types.Vote
		// probe is delivered next and must be rejected without a record.
		probe func(h *floodHarness, sd *StateData, stored *types.Vote) *types.Vote
	}{
		{
			name: "invalid signature",
			probe: func(h *floodHarness, sd *StateData, _ *types.Vote) *types.Vote {
				vote := honestVote(ctx, t, h.vss[2], sd, -1)
				vote.BlockSignature = wellFormedWrongSignature(ctx, t, h)
				return vote
			},
		},
		{
			name: "copy of a stored prevote",
			stored: func(h *floodHarness, sd *StateData) *types.Vote {
				return honestVote(ctx, t, h.vss[2], sd, -1)
			},
			probe: func(_ *floodHarness, _ *StateData, stored *types.Vote) *types.Vote {
				return stored.Copy()
			},
		},
		{
			name: "stored prevote with a different invalid signature",
			stored: func(h *floodHarness, sd *StateData) *types.Vote {
				return honestVote(ctx, t, h.vss[2], sd, -1)
			},
			probe: func(h *floodHarness, _ *StateData, stored *types.Vote) *types.Vote {
				vote := stored.Copy()
				vote.BlockSignature = wellFormedWrongSignature(ctx, t, h)
				return vote
			},
		},
		{
			name: "stored nil precommit with a different invalid signature",
			stored: func(h *floodHarness, sd *StateData) *types.Vote {
				return nilPrecommit(ctx, t, h.vss[2], sd)
			},
			probe: func(h *floodHarness, _ *StateData, stored *types.Vote) *types.Vote {
				vote := stored.Copy()
				vote.BlockSignature = wellFormedWrongSignature(ctx, t, h)
				return vote
			},
		},
		{
			name: "copy of a stored precommit",
			stored: func(h *floodHarness, sd *StateData) *types.Vote {
				return signPrecommitWithExtensions(ctx, t, h.vss[2], sd, 2)
			},
			probe: func(_ *floodHarness, _ *StateData, stored *types.Vote) *types.Vote {
				return stored.Copy()
			},
		},
		{
			name: "next height",
			probe: func(h *floodHarness, sd *StateData, _ *types.Vote) *types.Vote {
				vote := honestVote(ctx, t, h.vss[2], sd, -1)
				vote.Height++
				return vote
			},
		},
		{
			name: "invalid vote-extension signature",
			probe: func(h *floodHarness, sd *StateData, _ *types.Vote) *types.Vote {
				return precommitWithInvalidExtensionSignature(ctx, t, h, sd)
			},
		},
		{
			name: "altered vote-extension bytes",
			probe: func(h *floodHarness, sd *StateData, _ *types.Vote) *types.Vote {
				return precommitWithAlteredExtension(ctx, t, h, sd)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &lockedBuffer{}
			h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4, logger: newBufferLogger(t, logs)})
			sd := h.stateData()

			var stored *types.Vote
			if tc.stored != nil {
				stored = tc.stored(h, &sd)
				require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: stored}, "peer"))
				sd = h.stateData()
				require.NotNil(t, storedVote(&sd, stored), "the vote to compare against was not taken")
				require.Equal(t, 1, peerVoteRecords(h.wal), "an accepted peer vote is written once")
			}
			before := peerVoteRecords(h.wal)
			logs.Reset()

			probe := tc.probe(h, &sd, stored)
			require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: probe}, "peer"))

			assert.Equal(t, before, peerVoteRecords(h.wal), "a rejected peer vote must not reach the write-ahead log")
			assert.NotContains(t, logs.String(), `"level":"error"`, "a rejected peer vote must not log at Error")
			if stored != nil {
				sd = h.stateData()
				assert.Same(t, stored, storedVote(&sd, stored), "the stored vote must stay as it was")
			}
		})
	}
}

// A stored vote that comes again with another signature is checked before it
// is called non-deterministic: one whose signature does not verify is an
// invalid vote, not a validator signing twice.
func TestStoredVoteWithInvalidSignatureIsRejectedAsInvalid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for name, sign := range map[string]func(h *floodHarness, sd *StateData) *types.Vote{
		"prevote": func(h *floodHarness, sd *StateData) *types.Vote {
			return honestVote(ctx, t, h.vss[1], sd, -1)
		},
		"nil precommit": func(h *floodHarness, sd *StateData) *types.Vote {
			return nilPrecommit(ctx, t, h.vss[1], sd)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
			sd := h.stateData()
			stored := sign(h, &sd)
			require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: stored}, "peer"))

			copied := stored.Copy()
			copied.BlockSignature = wellFormedWrongSignature(ctx, t, h)
			err := addPeerVote(h, copied)

			require.ErrorIs(t, err, types.ErrVoteInvalidBlockSignature)
			require.NotErrorIs(t, err, types.ErrVoteNonDeterministicSignature)
			require.True(t, isPeerFloodableError(err), "%v", err)
		})
	}
}

// An invalid vote-extension signature is a typed, expected rejection, as an
// invalid block signature is.
func TestInvalidVoteExtensionSignatureIsTypedPeerRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for name, build := range map[string]func(h *floodHarness, sd *StateData) *types.Vote{
		"invalid signature": func(h *floodHarness, sd *StateData) *types.Vote {
			return precommitWithInvalidExtensionSignature(ctx, t, h, sd)
		},
		"altered extension": func(h *floodHarness, sd *StateData) *types.Vote {
			return precommitWithAlteredExtension(ctx, t, h, sd)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
			sd := h.stateData()

			err := addPeerVote(h, build(h, &sd))

			var invalid types.ErrVoteInvalidExtensionSignature
			require.ErrorAs(t, err, &invalid)
			require.True(t, isPeerFloodableError(err), "%v", err)
		})
	}
}

// A vote rejected because the verification budget could not cover it is a
// local overload, not a property of the vote, and is not written either.
func TestPeerVoteDeniedByVerificationBudgetIsNotWritten(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The whole-message wait passes and the vote set's own charge is denied, as
	// when budget is spent between the two.
	cs, vss := makeState(ctx, t, makeStateArgs{
		validators: 4,
		stateOpts:  []StateOption{WithVerificationBudget(denyingVerificationBudget{})},
	})
	wal := &recordingWAL{}
	cs.wal = wal
	sd := cs.GetStateData()
	vote := honestVote(ctx, t, vss[1], &sd, -1)

	h := &floodHarness{cs: cs, vss: vss, wal: wal}
	err := addPeerVote(h, vote)
	require.ErrorIs(t, err, types.ErrVerificationBudgetExhausted)

	require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: vote}, "peer"))
	require.Zero(t, peerVoteRecords(wal), "a vote the budget denied must not reach the write-ahead log")
}

// The record of a peer vote precedes everything the vote sets off. A prevote
// that completes a polka moves the node to precommit, and this node flushes the
// log and signs its own precommit: the prevotes that justify it must be in the
// log by then, or replay would meet this node's precommit without the polka
// behind it.
func TestPeerVoteRecordPrecedesTheTransitionItTriggers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
	wal := &orderedWAL{}
	h.cs.wal = wal

	sd := h.stateData()
	sd.updateRoundStep(0, cstypes.RoundStepPrevote)
	require.NoError(t, sd.Save())

	var last *types.Vote
	for _, vs := range h.vss[1:] {
		vote, err := vs.signVote(ctx, tmproto.PrevoteType, sd.state.ChainID, types.BlockID{},
			sd.Validators.QuorumType, sd.Validators.QuorumHash, nil)
		require.NoError(t, err)
		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: vote}, "peer"))
		last = vote
	}
	require.Equal(t, cstypes.RoundStepPrecommit, h.stateData().Step, "the polka must move the node to precommit")

	recorded := wal.indexOf(func(e walEntry) bool { return isPeerVoteRecord(last)(e.msg) })
	require.GreaterOrEqual(t, recorded, 0, "the prevote completing the polka was not written")
	signed := wal.indexOf(func(e walEntry) bool { return e.flush })
	require.GreaterOrEqual(t, signed, 0, "the node did not sign its precommit")

	assert.Less(t, recorded, signed, "the prevote must be written before this node signs on its strength")
}

// This node's own vote is written and synced to disk before it is acted on,
// as it was before peer votes moved: it carries this node's signature.
func TestOwnVoteIsSyncedToWAL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
	wal := &orderedWAL{}
	h.cs.wal = wal
	sd := h.stateData()
	own := honestVote(ctx, t, h.vss[0], &sd, -1)

	require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: own}, ""))

	sd = h.stateData()
	require.NotNil(t, storedVote(&sd, own))
	i := wal.indexOf(func(e walEntry) bool { return isLocalVoteRecord(own)(e.msg) })
	require.GreaterOrEqual(t, i, 0, "this node's own vote was not written")
	assert.True(t, wal.entry(i).sync, "this node's own vote must be synced to disk")
}

// An equivocating peer vote verifies and is never stored. It is still written,
// so that replay after a restart reports it to the evidence pool again.
func TestEquivocatingPeerVoteIsWrittenAndReported(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	logs := &lockedBuffer{}
	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4, logger: newBufferLogger(t, logs)})
	sd := h.stateData()
	first := honestVote(ctx, t, h.vss[1], &sd, -1)
	second := honestVote(ctx, t, h.vss[1], &sd, -1)
	require.False(t, first.BlockID.Equals(second.BlockID))

	require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: first}, "peer"))
	require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: second}, "peer"))

	assert.Contains(t, logs.String(), "found and sent conflicting votes to the evidence pool")
	assert.True(t, h.wal.contains(isPeerVoteRecord(second)), "the conflicting vote must be written for replay")
}

// After a restart, replaying the record of a conflicting vote, as encoded on
// disk, reports the equivocation to the evidence pool again and rebuilds the
// same vote sets.
func TestReplayedConflictingVoteIsReportedAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
	sd := h.stateData()
	first := honestVote(ctx, t, h.vss[1], &sd, -1)
	second := honestVote(ctx, t, h.vss[1], &sd, -1)
	for _, vote := range []*types.Vote{first, second} {
		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: vote}, "peer"))
	}
	sd = h.stateData()
	live := voteSetsSnapshot(&sd, 0)

	var walBytes bytes.Buffer
	enc := NewWALEncoder(&walBytes)
	for _, mi := range h.wal.peerVoteMessages() {
		require.NoError(t, enc.Encode(&TimedWALMessage{Time: tmtime.Now(), Msg: mi}))
	}

	app, err := kvstore.NewMemoryApp()
	require.NoError(t, err)
	pool := &conflictRecordingPool{}
	restarted := newState(ctx, t, consensusLogger(t), sd.state, h.cs.privValidator.PrivValidator, app,
		func(cs *State) { cs.evpool = pool })
	runCtx := dash.ContextWithProTxHash(ctx, restarted.privValidator.ProTxHash)
	dec := NewWALDecoder(&walBytes)
	for {
		timed, err := dec.Decode()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		stateData := restarted.GetStateData()
		require.NoError(t, restarted.msgDispatcher.dispatch(runCtx, &stateData, timed.Msg.(msgInfo), msgFromReplay()))
		require.NoError(t, stateData.Save())
	}

	require.Len(t, pool.pairs, 1, "replay must report the equivocation once")
	assert.Equal(t, first.BlockSignature, pool.pairs[0][0].BlockSignature)
	assert.Equal(t, second.BlockSignature, pool.pairs[0][1].BlockSignature)
	replayed := restarted.GetStateData()
	assert.Equal(t, live, voteSetsSnapshot(&replayed, 0), "replay must rebuild the vote sets the node had")
}

// conflictRecordingPool keeps the conflicting-vote pairs reported to it.
type conflictRecordingPool struct{ pairs [][2]*types.Vote }

func (p *conflictRecordingPool) ReportConflictingVotes(a, b *types.Vote) {
	p.pairs = append(p.pairs, [2]*types.Vote{a, b})
}

// Replaying what the log holds rebuilds the vote sets the node had: every vote
// it took, including one for a round it had not reached, a conflicting vote
// still found conflicting, and nothing it rejected. Replay itself writes nothing.
func TestReplayOfPeerVoteRecordsRebuildsTheVoteSets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
	sd := h.stateData()

	prevote := honestVote(ctx, t, h.vss[1], &sd, -1)
	conflicting := honestVote(ctx, t, h.vss[1], &sd, -1)
	precommit := signPrecommitWithExtensions(ctx, t, h.vss[2], &sd, 2)
	invalidSig := honestVote(ctx, t, h.vss[2], &sd, -1)
	invalidSig.BlockSignature = wellFormedWrongSignature(ctx, t, h)
	resigned := prevote.Copy()
	resigned.BlockSignature = wellFormedWrongSignature(ctx, t, h)
	badExtension := precommitWithInvalidExtensionSignature(ctx, t, h, &sd)
	incrementRound(h.vss[3])
	catchUp := honestVote(ctx, t, h.vss[3], &sd, -1)
	require.Greater(t, catchUp.Round, sd.Round)

	delivered := []*types.Vote{
		prevote, precommit, conflicting, catchUp, invalidSig,
		prevote.Copy(), resigned, badExtension, precommit.Copy(),
	}
	for _, vote := range delivered {
		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: vote}, "peer"))
	}
	sd = h.stateData()
	taken := storedVotes(&sd, delivered)
	require.Equal(t, []*types.Vote{prevote, precommit, catchUp}, taken, "the test needs the valid votes taken")
	require.Nil(t, storedVote(&sd, conflicting), "a conflicting vote is not stored without a +2/3 claim")
	live := voteSetsSnapshot(&sd, catchUp.Round)

	records := h.wal.peerVoteMessages()
	require.Len(t, records, len(taken)+1, "exactly the votes taken and the conflicting one must be written")
	require.True(t, h.wal.contains(isPeerVoteRecord(conflicting)), "the conflicting vote must be written")

	resetVotes(h)
	written := h.wal.count()
	for _, mi := range records {
		require.NoError(t, h.dispatchReplayed(ctx, t, mi.Msg, mi.PeerID))
	}
	sd = h.stateData()
	assert.Equal(t, live, voteSetsSnapshot(&sd, catchUp.Round), "replay must rebuild the vote sets the node had")
	assert.Equal(t, written, h.wal.count(), "replay must not write")
}

// restartVoteWAL serves the records after the initial height marker.
type restartVoteWAL struct {
	nilWAL
	buf bytes.Buffer
}

func (w *restartVoteWAL) SearchForEndHeight(height int64, _ *WALSearchOptions) (io.ReadCloser, bool, error) {
	if height != 0 {
		return nil, false, nil
	}
	return io.NopCloser(bytes.NewReader(w.buf.Bytes())), true, nil
}

func TestReplayLogsCorruptedHeight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var buf bytes.Buffer
	logger, err := log.NewLogger("error", &buf)
	require.NoError(t, err)
	h := newFloodHarness(ctx, t, floodHarnessArgs{logger: logger})
	sd := h.stateData()
	sd.state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_1)
	h.cs.config.WalSkipRoundsToLast = true
	require.True(t, h.cs.replaySkipsRounds(&sd))

	var wal restartVoteWAL
	wal.buf.Write(make([]byte, 4)) // checksum without the length or payload
	h.cs.wal = &wal
	err = h.cs.catchupReplay(h.runCtx(ctx), sd)
	require.True(t, IsDataCorruptionError(err))
	require.Contains(t, buf.String(), "data has been corrupted in last height of consensus WAL")
	require.Contains(t, buf.String(), fmt.Sprintf(`"height":%d`, sd.Height))
}

func TestLastRoundReplayKeepsEarlyPeerVote(t *testing.T) {
	for _, beforeStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("before round zero=%v", beforeStart), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
			sd := h.stateData()
			sd.state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_1)
			app, err := kvstore.NewMemoryApp()
			require.NoError(t, err)
			cs := newState(ctx, t, consensusLogger(t), sd.state, h.cs.privValidator.PrivValidator, app)
			cs.config.WalSkipRoundsToLast = true
			cs.config.DontAutoPropose = true
			ctx = dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash)
			start := cs.GetStateData()
			require.True(t, cs.replaySkipsRounds(&start))

			var wal restartVoteWAL
			cs.wal = &wal
			enc := NewWALEncoder(&wal.buf)
			write := func(m WALMessage) {
				t.Helper()
				require.NoError(t, enc.Encode(&TimedWALMessage{Time: tmtime.Now(), Msg: m}))
			}
			write(newEventDataRoundState(sd.Height, 0, cstypes.RoundStepNewHeight))
			if !beforeStart {
				write(timeoutInfo{Height: sd.Height, Step: cstypes.RoundStepNewHeight})
				write(newEventDataRoundState(sd.Height, 0, cstypes.RoundStepPropose))
			}
			incrementRound(h.vss[1])
			vote := honestVote(ctx, t, h.vss[1], &sd, -1)
			write(msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: "peer"})
			if !beforeStart {
				for r := int32(0); r < 2; r++ {
					write(timeoutInfo{Height: sd.Height, Round: r, Step: cstypes.RoundStepPrecommitWait})
					write(newEventDataRoundState(sd.Height, r+1, cstypes.RoundStepPropose))
					incrementRound(h.vss[1])
					vote = honestVote(ctx, t, h.vss[1], &sd, -1)
					write(msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: "peer"})
				}
			}
			require.NoError(t, cs.catchupReplay(ctx, start))
			replayed := cs.GetStateData()
			for r := int32(1); r <= vote.Round; r++ {
				require.NotNil(t, replayed.Votes.Prevotes(r).GetByIndex(vote.ValidatorIndex))
			}
			if beforeStart {
				require.Zero(t, replayed.Votes.Round())
			} else {
				require.Equal(t, int32(2), replayed.Round)
				require.Equal(t, replayed.Round+1, replayed.Votes.Round())
			}
			cs.handleTimeout(ctx, timeoutInfo{Height: sd.Height, Step: cstypes.RoundStepNewHeight}, &replayed)
			require.Equal(t, replayed.Round+1, replayed.Votes.Round())
		})
	}
}

// A different signature on a stored vote is verified before it is called
// non-deterministic, and that verification is charged to the verification
// budget like any other.
func TestStoredVoteWithDifferentSignatureIsChargedToBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
	sd := h.stateData()
	stored := honestVote(ctx, t, h.vss[1], &sd, -1)
	require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: stored}, "peer"))
	before := len(h.budget.charges())

	resigned := stored.Copy()
	resigned.BlockSignature = wellFormedWrongSignature(ctx, t, h)
	require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: resigned}, "peer"))

	assert.Equal(t, []int{baseMessageCost}, h.budget.charges()[before:],
		"verifying the different signature must be charged once to the verification budget")
}

// The record of a peer vote is written before anything acts on the vote: the
// vote event that announces it to peers, and the evidence report of a
// conflicting vote. Transitions and this node's own votes are covered by
// TestPeerVoteRecordPrecedesTheTransitionItTriggers.
func TestPeerVoteIsWrittenBeforeAnythingActsOnIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("vote event", func(t *testing.T) {
		h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
		sd := h.stateData()
		vote := honestVote(ctx, t, h.vss[1], &sd, -1)
		announced, writtenFirst := false, false
		h.cs.emitter.AddListener(types.EventVoteValue, func(data eventemitter.EventData) error {
			if data.(*types.Vote) == vote {
				announced, writtenFirst = true, h.wal.contains(isPeerVoteRecord(vote))
			}
			return nil
		})

		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: vote}, "peer"))

		require.True(t, announced, "the vote was never announced, so the test proves nothing")
		assert.True(t, writtenFirst, "the vote must be written before it is announced to peers")
	})

	t.Run("evidence report", func(t *testing.T) {
		logs := &lockedBuffer{}
		h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4, logger: newBufferLogger(t, logs)})
		sd := h.stateData()
		first := honestVote(ctx, t, h.vss[1], &sd, -1)
		second := honestVote(ctx, t, h.vss[1], &sd, -1)
		const reported = "found and sent conflicting votes to the evidence pool"
		wal := &hookedWAL{onWrite: func(msg WALMessage) {
			if isPeerVoteRecord(second)(msg) && strings.Contains(logs.String(), reported) {
				t.Errorf("the conflicting vote was reported before it was written")
			}
		}}
		h.cs.wal = wal

		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: first}, "peer"))
		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: second}, "peer"))

		require.Contains(t, logs.String(), reported, "the conflict was never reported, so the test proves nothing")
		require.True(t, wal.contains(isPeerVoteRecord(second)), "the conflicting vote must be written")
	})
}

// addPeerVote runs a peer vote through the vote path alone and returns its
// rejection, which the message dispatcher logs and drops.
func addPeerVote(h *floodHarness, vote *types.Vote) error {
	sd := h.stateData()
	ctx := msgInfoWithCtx(h.runCtx(context.Background()),
		msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: "peer", ReceiveTime: tmtime.Now()})
	err := h.cs.ctrl.Dispatch(ctx, &AddVoteEvent{Vote: vote, PeerID: "peer"}, &sd)
	_ = sd.Save()
	return err
}

// precommitWithInvalidExtensionSignature is a genuine precommit whose first
// extension carries a well-formed signature over something else.
func precommitWithInvalidExtensionSignature(ctx context.Context, t *testing.T, h *floodHarness, sd *StateData) *types.Vote {
	t.Helper()
	vote := signPrecommitWithExtensions(ctx, t, h.vss[3], sd, 2)
	vote.VoteExtensions[0].SetSignature(wellFormedWrongSignature(ctx, t, h))
	return vote
}

// precommitWithAlteredExtension is a genuine precommit whose first extension
// was changed after signing.
func precommitWithAlteredExtension(ctx context.Context, t *testing.T, h *floodHarness, sd *StateData) *types.Vote {
	t.Helper()
	vote := signPrecommitWithExtensions(ctx, t, h.vss[3], sd, 2)
	exts := vote.VoteExtensions.ToProto()
	exts[0].Extension = []byte("altered")
	altered, err := types.VoteExtensionsFromProto(exts...)
	require.NoError(t, err)
	vote.VoteExtensions = altered
	return vote
}

// voteSetsSnapshot lists every vote the node holds in rounds up to maxRound.
func voteSetsSnapshot(sd *StateData, maxRound int32) []string {
	var out []string
	for round := int32(0); round <= maxRound; round++ {
		for _, voteType := range []tmproto.SignedMsgType{tmproto.PrevoteType, tmproto.PrecommitType} {
			voteSet := sd.Votes.GetVoteSet(round, voteType)
			if voteSet == nil {
				continue
			}
			out = append(out, fmt.Sprintf("%d/%v: %v", round, voteType, voteSet.BitArray()))
			for _, vote := range voteSet.List() {
				out = append(out, fmt.Sprintf("%d/%v/%d: %X %X", round, voteType, vote.ValidatorIndex,
					vote.BlockID.Key(), vote.BlockSignature))
			}
		}
	}
	return out
}

// resetVotes empties the node's vote set, as a restart does before replay.
func resetVotes(h *floodHarness) {
	sd := h.stateData()
	sd.Votes.Reset(sd.Height, sd.Validators)
	_ = sd.Save()
}

func storedVotes(sd *StateData, votes []*types.Vote) []*types.Vote {
	var stored []*types.Vote
	for _, vote := range votes {
		if v := storedVote(sd, vote); v != nil && v == vote {
			stored = append(stored, v)
		}
	}
	return stored
}

func peerVoteRecords(w *recordingWAL) int { return len(w.peerVoteMessages()) }

func (w *recordingWAL) peerVoteMessages() []msgInfo {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	var out []msgInfo
	for _, msg := range w.msgs {
		if mi, ok := msg.(msgInfo); ok && mi.PeerID != "" {
			if _, ok := mi.Msg.(*VoteMessage); ok {
				out = append(out, mi)
			}
		}
	}
	return out
}

// denyingVerificationBudget lets every message through the whole-message wait
// and then covers no verification at all.
type denyingVerificationBudget struct{}

func (denyingVerificationBudget) Allow(int) bool                    { return false }
func (denyingVerificationBudget) waitFor(context.Context, int) bool { return true }

type walEntry struct {
	msg   WALMessage
	sync  bool
	flush bool
}

// hookedWAL is a recordingWAL that runs onWrite before keeping each record.
type hookedWAL struct {
	recordingWAL
	onWrite func(WALMessage)
}

func (w *hookedWAL) Write(msg WALMessage) error {
	w.onWrite(msg)
	return w.recordingWAL.Write(msg)
}

// orderedWAL keeps writes, synced writes and flushes in the order they came.
type orderedWAL struct {
	nilWAL
	mtx     sync.Mutex
	entries []walEntry
}

func (w *orderedWAL) add(e walEntry) error {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	w.entries = append(w.entries, e)
	return nil
}

func (w *orderedWAL) Write(msg WALMessage) error     { return w.add(walEntry{msg: msg}) }
func (w *orderedWAL) WriteSync(msg WALMessage) error { return w.add(walEntry{msg: msg, sync: true}) }
func (w *orderedWAL) FlushAndSync() error            { return w.add(walEntry{flush: true}) }

func (w *orderedWAL) indexOf(match func(walEntry) bool) int {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	for i, e := range w.entries {
		if match(e) {
			return i
		}
	}
	return -1
}

func (w *orderedWAL) entry(i int) walEntry {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.entries[i]
}

// lockedBuffer is a log sink the node may write to from several goroutines.
type lockedBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	b.buf.Reset()
}

func newBufferLogger(t *testing.T, buf *lockedBuffer) log.Logger {
	t.Helper()
	logger, err := log.NewLogger("debug", buf)
	require.NoError(t, err)
	return logger
}
