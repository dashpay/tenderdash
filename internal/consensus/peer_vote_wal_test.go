package consensus

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// A peer vote is written to the write-ahead log only once the vote set has
// verified and taken it. Replay re-verifies every record and adds only what
// verifies, so a vote the node rejected would change nothing on replay; it
// would only cost a disk write per message, and a vote dropped for want of
// verification budget would be added on replay, which draws on no budget.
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
// invalid vote, which a peer can send for free, not a validator signing twice.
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

// An invalid vote-extension signature is a typed rejection a peer can send for
// the price of a genuine precommit, as an invalid block signature is.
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

// Replaying what the log holds rebuilds the vote set the node had: every vote
// it took, and nothing it rejected. Replay itself writes nothing.
func TestReplayOfPeerVoteRecordsRebuildsTheVoteSet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4})
	sd := h.stateData()

	prevote := honestVote(ctx, t, h.vss[1], &sd, -1)
	precommit := signPrecommitWithExtensions(ctx, t, h.vss[2], &sd, 2)
	invalidSig := honestVote(ctx, t, h.vss[3], &sd, -1)
	invalidSig.BlockSignature = wellFormedWrongSignature(ctx, t, h)
	resigned := prevote.Copy()
	resigned.BlockSignature = wellFormedWrongSignature(ctx, t, h)
	badExtension := precommitWithInvalidExtensionSignature(ctx, t, h, &sd)

	delivered := []*types.Vote{prevote, precommit, invalidSig, prevote.Copy(), resigned, badExtension, precommit.Copy()}
	for _, vote := range delivered {
		require.NoError(t, h.dispatch(ctx, t, &VoteMessage{Vote: vote}, "peer"))
	}
	sd = h.stateData()
	taken := storedVotes(&sd, delivered)
	require.Len(t, taken, 2, "the test needs the valid votes taken")

	records := h.wal.peerVoteMessages()
	require.Len(t, records, len(taken), "exactly the votes taken must be written")

	resetVotes(h)
	written := h.wal.count()
	for _, mi := range records {
		require.NoError(t, h.dispatchReplayed(ctx, t, mi.Msg, mi.PeerID))
	}
	sd = h.stateData()
	assert.Equal(t, taken, storedVotes(&sd, delivered), "replay must rebuild exactly the votes taken")
	assert.Equal(t, written, h.wal.count(), "replay must not write")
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
