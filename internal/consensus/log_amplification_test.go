package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/dash"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// isPeerFloodableError classifies by error TYPE, not by whether a peer sent the
// message: a floodable validation error is logged at Debug, but an internal
// fault surfaced while handling a peer message (e.g. ErrPrivValidatorNotSet)
// must still be Error so it is not hidden under a flood.
func TestIsPeerFloodableError(t *testing.T) {
	// The production invalid-block-signature error, as wrapped in vote_set.go.
	floodWrapped := types.ErrInvalidVoteSignature(fmt.Errorf("failed to verify vote: %w", types.ErrVoteInvalidBlockSignature))

	assert.True(t, isPeerFloodableError(types.ErrVoteInvalidBlockSignature))
	assert.True(t, isPeerFloodableError(types.ErrVoteUnexpectedStep))
	assert.True(t, isPeerFloodableError(floodWrapped), "must see through the ErrInvalidVoteSignature wrapping")

	// Proposer liveness messages a peer can forge for nothing.
	assert.True(t, isPeerFloodableError(types.ErrProposerHeartbeatInvalidSignature))
	assert.True(t, isPeerFloodableError(errProposerHeartbeatWrongProposer))
	assert.True(t, isPeerFloodableError(types.ErrRoundSkipVoteInvalidSignature))
	assert.True(t, isPeerFloodableError(errRoundSkipVoteWrongValidator))
	assert.True(t, isPeerFloodableError(errSeedShareWrongValidator))
	assert.True(t, isPeerFloodableError(types.ErrRoundSkipCertificateInvalidSignature))
	assert.True(t, isPeerFloodableError(fmt.Errorf("%w: AB12, expected CD34", types.ErrRoundSkipCertificateWrongQuorum)),
		"a certificate naming another quorum is refused before any signature is read")

	assert.True(t, isPeerFloodableError(fmt.Errorf("verifying precommit: %w", sm.ErrVoteExtensionRejected)),
		"a precommit the application refuses is never stored, so it is replayed and re-sent for the rest of the round")

	assert.False(t, isPeerFloodableError(ErrPrivValidatorNotSet),
		"an internal fault must not be treated as floodable")
	assert.False(t, isPeerFloodableError(errors.New("some other internal error")))
	assert.False(t, isPeerFloodableError(nil))
}

// A heartbeat, skip vote or certificate that does not even decode costs its
// sender nothing, so its rejection is floodable. Other malformed messages keep
// their classification.
func TestMalformedLivenessMessagesAreFloodable(t *testing.T) {
	for _, msg := range []proto.Message{
		&tmcons.ProposerHeartbeat{},
		&tmcons.RoundSkipVote{},
		&tmcons.RoundSkipCertificate{},
		&tmcons.ProposerHeartbeat{Heartbeat: tmproto.ProposerHeartbeat{Height: 3, ProposerProTxHash: []byte{1}}},
		&tmcons.RoundSkipCertificate{Certificate: tmproto.RoundSkipCertificate{Height: 3, QuorumHash: []byte{1}}},
	} {
		_, err := MsgFromProto(msg)
		require.Error(t, err, "%T", msg)
		assert.ErrorIs(t, err, errMalformedLivenessMessage, "%T", msg)
		assert.True(t, isPeerFloodableError(err), "%T: %v", msg, err)
	}

	_, err := MsgFromProto(&tmcons.HasVote{Height: -1})
	require.Error(t, err)
	assert.NotErrorIs(t, err, errMalformedLivenessMessage)
}

// A flood of invalid votes must not emit Error-level logs (one per message was
// the observed amplification). A floodable validation error logs at Debug; an
// internal fault surfaced while handling a peer message stays at Error.
func TestLoggingMiddleware_FloodableIsDebug_InternalIsError(t *testing.T) {
	vote := &types.Vote{
		Type:               tmproto.PrecommitType,
		Height:             1,
		ValidatorProTxHash: make([]byte, 32),
	}
	env := msgEnvelope{msgInfo: msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: "peerX"}}

	run := func(t *testing.T, handlerErr error) string {
		t.Helper()
		var buf bytes.Buffer
		logger, err := log.NewLogger("debug", &buf)
		require.NoError(t, err)
		mw := loggingMiddleware(logger)(func(_ context.Context, _ *StateData, _ msgEnvelope) error {
			return handlerErr
		})
		require.NoError(t, mw(context.Background(), &StateData{}, env))
		return buf.String()
	}

	t.Run("floodable error -> Debug, no Error", func(t *testing.T) {
		out := run(t, types.ErrVoteInvalidBlockSignature)
		assert.NotContains(t, out, `"level":"error"`, "a floodable validation error must not log at Error")
		assert.Contains(t, out, `"level":"debug"`)
	})

	t.Run("internal fault on a peer message -> Error", func(t *testing.T) {
		// The bug Codex caught: an internal fault surfacing while handling a
		// peer vote must not be silenced.
		out := run(t, ErrPrivValidatorNotSet)
		assert.Contains(t, out, `"level":"error"`, "an internal fault must stay at Error even for a peer message")
	})
}

// addVoteLoggingMw must not log a not-added vote at Error; a peer can flood
// those. Notable cases (non-deterministic / conflicting) are still logged at
// Error by addVoteErrorMw.
func TestAddVoteLoggingMw_NotAddedIsDebugNotError(t *testing.T) {
	var buf bytes.Buffer
	logger, err := log.NewLogger("debug", &buf)
	require.NoError(t, err)

	next := func(_ context.Context, _ *StateData, _ *types.Vote) (bool, error) {
		return false, errors.New("invalid signature")
	}
	mw := addVoteLoggingMw()(next)
	ctx := log.CtxWithLogger(context.Background(), logger)

	added, err := mw(ctx, &StateData{}, &types.Vote{Type: tmproto.PrecommitType})
	assert.False(t, added)
	require.Error(t, err)

	assert.NotContains(t, buf.String(), `"level":"error"`, "a not-added vote must not log at Error")
}

// A peer can force a proposal to be rejected at will — a forged signature, a
// stale core-chain height, an out-of-range POL round — and nothing about that
// says the sender is at fault. Logging one Error line per rejection turns a
// proposal flood into a log flood, so these are Debug.
func TestProposalRejectionsAreFloodable(t *testing.T) {
	for _, err := range []error{
		ErrInvalidProposalSignature,
		ErrInvalidProposalPOLRound,
		ErrInvalidProposalCoreHeight,
		ErrInvalidProposalForCommit,
		ErrUnableToVerifyProposal,
	} {
		assert.True(t, isPeerFloodableError(err), "%v is peer-triggerable at will", err)
	}
}

// A vote names the validator it claims to come from twice: by index and by
// pro-tx hash. A peer can put any pro-tx hash it likes on a vote it copied off
// the wire, and the disagreement is caught before the signatures are read, so
// producing one costs the sender nothing and it must not reach the log at
// Error.
//
// A missing or malformed public key is deliberately absent: that is this node's
// own validator set being wrong, which no peer can cause and which must stay
// visible.
func TestVoteValidatorIdentityRejectionsAreFloodable(t *testing.T) {
	assert.True(t, isPeerFloodableError(types.ErrVoteInvalidValidatorProTxHash),
		"a mismatched validator pro-tx hash is peer-triggerable at will")
	assert.True(t,
		isPeerFloodableError(fmt.Errorf("vote.ValidatorProTxHash does not match: %w",
			types.ErrVoteInvalidValidatorProTxHash)),
		"must see through wrapping")

	assert.False(t, isPeerFloodableError(types.ErrVoteMissingValidatorPubKey),
		"a validator set without a public key is this node's fault, not a sender's")
	assert.False(t, isPeerFloodableError(types.ErrVoteInvalidValidatorPubKeySize),
		"a validator set with a malformed public key is this node's fault, not a sender's")
}

// The same for a block part: an invalid proof, an out-of-range index or an
// index that disagrees with its proof are all free for a peer to produce.
func TestBlockPartRejectionsAreFloodable(t *testing.T) {
	for _, err := range []error{
		types.ErrPartSetInvalidProof,
		types.ErrPartSetUnexpectedIndex,
		types.ErrPartSetIndexMismatch,
	} {
		assert.True(t, isPeerFloodableError(err), "%v is peer-triggerable at will", err)
	}
	assert.True(t,
		isPeerFloodableError(fmt.Errorf("adding part: %w", types.ErrPartSetInvalidProof)),
		"must see through wrapping")
}

// The proposal that fails verification is attacker-controlled and unbounded in
// size, so echoing it into the log is an amplification vector on its own —
// independently of the level the line is written at.
func TestRejectedProposalIsNotEchoedIntoTheLog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var buf bytes.Buffer
	logger, err := log.NewLogger("debug", &buf)
	require.NoError(t, err)

	cs, _ := makeState(ctx, t, makeStateArgs{validators: 4, logger: logger})
	stateData := cs.GetStateData()
	ctx = dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash)

	proposal := forgedProposal(&stateData)
	buf.Reset()
	require.NoError(t, cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{
		Msg:         &ProposalMessage{Proposal: proposal},
		PeerID:      "peer",
		ReceiveTime: tmtime.Now(),
	}))

	out := buf.String()
	assert.NotContains(t, out, `"level":"error"`,
		"a rejected proposal must not write an Error line")
	assert.NotContains(t, out, fmt.Sprintf("%X", proposal.Signature),
		"the rejected proposal's payload must not be echoed into the log")
}

// A HasVote message names a validator index, and a peer may name any index it
// likes: the one that is out of range is rejected against the validator set
// this node has for that height, which costs the sender nothing to provoke.
// Announcing votes is also the cheapest thing on the state channel, so an Error
// line per rejection is a log flood for the asking.
func TestHasVoteIndexRejectionIsFloodable(t *testing.T) {
	assert.True(t, isPeerFloodableError(ErrPeerStateInvalidVoteIndex),
		"a vote index outside our validator set is peer-triggerable at will")
}

// A commit is verified against its own BlockID, so every peer commit that clears
// ValidateBasic reaches the quorum-hash and vote-extension-count rejections. Both
// are what an honest peer on a different quorum rotation or vote-extension
// configuration produces, and copying a commit off the wire costs the sender
// nothing. A commit extension signature failure stays at Error.
func TestCommitRejectionsAreFloodable(t *testing.T) {
	assert.True(t, isPeerFloodableError(types.ErrInvalidCommitQuorumHash{}),
		"a commit naming another quorum is peer-triggerable at will")
	assert.True(t, isPeerFloodableError(types.ErrVoteExtensionCountMismatch{Extensions: 1, Signatures: 0}),
		"a vote-extension count disagreement is peer-triggerable at will")
	assert.True(t,
		isPeerFloodableError(fmt.Errorf("error verifying commit: %w", types.ErrInvalidCommitQuorumHash{})),
		"must see through the verifyCommit wrapping")

	assert.True(t, isPeerFloodableError(fmt.Errorf("commit extensions rejected: %w", sm.ErrCommitExtensionsRejected)),
		"a genuine commit with an altered extension vector is peer-triggerable at will")

	assert.False(t, isPeerFloodableError(types.ErrInvalidCommitSignature{}),
		"a commit signature error without a routine rejection cause stays at Error")
}

func TestCommitSignatureFailureLogLevel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		level string
	}{
		{"extension", types.ErrVoteInvalidExtensionSignature{Index: 0}, "error"},
		{"block", types.ErrVoteInvalidBlockSignature, "debug"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger, err := log.NewLogger("debug", &buf)
			require.NoError(t, err)
			handler := loggingMiddleware(logger)(func(_ context.Context, _ *StateData, _ msgEnvelope) error {
				return fmt.Errorf("error verifying commit: %w", types.ErrInvalidCommitSignature{Err: tc.cause})
			})
			env := msgEnvelope{msgInfo: msgInfo{Msg: &CommitMessage{Commit: &types.Commit{}}, PeerID: "peer"}}
			require.NoError(t, handler(context.Background(), &StateData{}, env))
			assert.Contains(t, buf.String(), `"level":"`+tc.level+`"`)
		})
	}
}

// A peer resending a genuine commit with an altered extension vector gets it
// refused each time, first by the application and then from its remembered
// expectation. Neither refusal may log at Error, or the resends become a log
// flood.
func TestCommitExtensionRejectionLogsAtDebug(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newCommitExtFixture(ctx, t)
	ctx = dash.ContextWithProTxHash(ctx, f.node.privValidator.ProTxHash)
	f.checker.round = -1
	future := *f.sign(ctx, t, 2, withdrawalExtension)
	future.ThresholdVoteExtensions = nil
	f.holdBlock(ctx, t)

	var buf bytes.Buffer
	logger, err := log.NewLogger("debug", &buf)
	require.NoError(t, err)
	handler := loggingMiddleware(logger)(func(ctx context.Context, sd *StateData, env msgEnvelope) error {
		commit := env.Msg.(*CommitMessage).Commit
		return f.node.ctrl.Dispatch(ctx, &TryAddCommitEvent{Commit: commit, PeerID: env.PeerID}, sd)
	})
	f.node.msgInfoQueue.admitPeer("attacker")
	// The application's rejection, then a refusal from the expectation it
	// taught: round 2 is processed last when round 0's commit comes back.
	for _, commit := range []*types.Commit{f.bad, &future, f.bad} {
		env := msgEnvelope{msgInfo: msgInfo{Msg: &CommitMessage{Commit: commit}, PeerID: "attacker"}}
		require.NoError(t, handler(ctx, &f.stateData, env))
	}
	require.Equal(t, []string{"verify", "process", "verify"}, f.checker.calls)
	out := buf.String()
	assert.NotContains(t, out, `"level":"error"`, "a rejected peer commit must not log at Error")
	assert.Contains(t, out, "differ from those the application expects")
	assert.Contains(t, out, `"level":"debug"`)
}

// TestLoggingMiddlewareSeparatesLocalFaultsFromReplay pins the two conditions on
// the warn arm. A floodable rejection of a message this node produced is a local
// fault worth surfacing -- our own proposal refused means the node has stopped
// being able to propose, and debug would bury it. The same rejection during
// replay says nothing about what the node can do now: replay re-plays the past,
// and warning there would fire on every restart.
func TestLoggingMiddlewareSeparatesLocalFaultsFromReplay(t *testing.T) {
	vote := &types.Vote{
		Type:               tmproto.PrecommitType,
		Height:             1,
		ValidatorProTxHash: make([]byte, 32),
	}
	run := func(t *testing.T, peerID types.NodeID, fromReplay bool) string {
		t.Helper()
		var buf bytes.Buffer
		logger, err := log.NewLogger("debug", &buf)
		require.NoError(t, err)
		env := msgEnvelope{
			msgInfo:    msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: peerID},
			fromReplay: fromReplay,
		}
		mw := loggingMiddleware(logger)(func(_ context.Context, _ *StateData, _ msgEnvelope) error {
			return types.ErrVoteInvalidBlockSignature
		})
		require.NoError(t, mw(context.Background(), &StateData{}, env))
		return buf.String()
	}

	t.Run("this node, live -> Warn", func(t *testing.T) {
		out := run(t, "", false)
		assert.Contains(t, out, `"level":"warn"`, "a local fault must not be filed as peer noise")
	})

	t.Run("this node, replay -> Debug", func(t *testing.T) {
		out := run(t, "", true)
		assert.NotContains(t, out, `"level":"warn"`, "replay re-plays the past and warns about nothing")
		assert.Contains(t, out, `"level":"debug"`)
	})

	t.Run("a peer -> Debug", func(t *testing.T) {
		out := run(t, "peerX", false)
		assert.NotContains(t, out, `"level":"warn"`)
		assert.Contains(t, out, `"level":"debug"`)
	})
}

// voteExtensionRejectingApp refuses every vote extension, as an application
// does for a precommit of a block it has not processed.
type voteExtensionRejectingApp struct{ abci.Application }

func (voteExtensionRejectingApp) VerifyVoteExtension(
	context.Context, *abci.RequestVerifyVoteExtension,
) (*abci.ResponseVerifyVoteExtension, error) {
	return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_REJECT}, nil
}

// A precommit the application refuses is never stored, so no HasVote answers it
// and its sender re-offers it for the rest of the round (see
// PeerState.ReofferUnackedVotes); any peer can also replay it for free. A
// refusal of a block this node has not processed is expected and logs at Debug
// only, on every copy. Once the block is processed, the same refusal is a
// disagreement over the extensions: its first copy is worth one Warn line to an
// operator, every further copy logs at Debug, and none logs at Error.
func TestRejectedVoteExtensionLogsOnceThenDebug(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	inner, err := kvstore.NewMemoryApp()
	require.NoError(t, err)
	h := newFloodHarness(ctx, t, floodHarnessArgs{validators: 4, application: voteExtensionRejectingApp{inner}})
	ctx = h.runCtx(ctx)
	sd := h.stateData()
	_, block := decideProposal(ctx, t, h.cs, h.vss[0], sd.Height, 0)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := block.BlockID(parts)
	precommit := func(blockID types.BlockID) *types.Vote {
		// Signing writes into the extensions, so each vote gets its own.
		vote, err := h.vss[1].signVote(ctx, tmproto.PrecommitType, sd.state.ChainID, blockID,
			sd.Validators.QuorumType, sd.Validators.QuorumHash, testPrecommitVote(1).VoteExtensions)
		require.NoError(t, err)
		return vote
	}
	vote := precommit(blockID)
	otherBlock := precommit(factory.MakeBlockID())
	incrementRound(h.vss[1])
	laterRound := precommit(blockID)

	var buf bytes.Buffer
	logger, err := log.NewLogger("debug", &buf)
	require.NoError(t, err)
	handler := loggingMiddleware(logger)(func(ctx context.Context, sd *StateData, env msgEnvelope) error {
		return h.cs.ctrl.Dispatch(ctx, &AddVoteEvent{Vote: env.Msg.(*VoteMessage).Vote, PeerID: env.PeerID}, sd)
	})
	deliverVote := func(vote *types.Vote) string {
		buf.Reset()
		env := msgEnvelope{msgInfo: msgInfo{Msg: &VoteMessage{Vote: vote}, PeerID: "peer"}}
		require.NoError(t, handler(ctx, &sd, env))
		require.Nil(t, storedVote(&sd, vote), "a rejected precommit is not stored")
		return buf.String()
	}
	deliver := func() string { return deliverVote(vote) }

	for range 2 {
		unprocessed := deliver()
		assert.NotContains(t, unprocessed, `"level":"error"`, "a rejected peer precommit must not log at Error")
		assert.NotContains(t, unprocessed, `"level":"warn"`, "refusing a block not processed yet is expected:\n%s", unprocessed)
		assert.Contains(t, unprocessed, `"level":"debug"`)
	}

	sd.ProposalBlock, sd.ProposalBlockParts = block, parts
	require.NoError(t, h.cs.blockExecutor.ensureProcess(ctx, &sd.RoundState, sd.Round))
	require.True(t, processedFor(&sd.RoundState, sd.Round))

	first := deliver()
	assert.NotContains(t, first, `"level":"error"`, "a rejected peer precommit must not log at Error")
	assert.Equal(t, 1, strings.Count(first, `"level":"warn"`), "the first refusal of a processed block is reported once:\n%s", first)

	for range 3 {
		again := deliver()
		assert.NotContains(t, again, `"level":"error"`, "a redelivered rejected precommit must not log at Error")
		assert.NotContains(t, again, `"level":"warn"`, "a redelivered rejected precommit is not news")
		assert.Contains(t, again, `"level":"debug"`)
	}

	// Only the processed block, for the round it was processed for, is in
	// context: a refusal of another block, or of the block for another round,
	// is still the expected kind.
	for name, vote := range map[string]*types.Vote{"another block": otherBlock, "another round": laterRound} {
		out := deliverVote(vote)
		assert.NotContains(t, out, `"level":"error"`, name)
		assert.NotContains(t, out, `"level":"warn"`, "%s: refusing what is not processed is expected:\n%s", name, out)
		assert.Contains(t, out, `"level":"debug"`, name)
	}
}
