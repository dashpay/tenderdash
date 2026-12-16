//go:generate ../../scripts/mockery_generate.sh Gossiper

package consensus

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/hashicorp/go-multierror"
	"github.com/jonboulle/clockwork"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// Gossiper is the interface that wraps the methods needed to gossip a state between connected peers
type Gossiper interface {
	GossipProposal(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState)
	GossipProposalBlockParts(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState)
	// GossipPartsForCatchup sends up to one missing block part and, when enabled,
	// one missing witness part per tick. Both sets share the quiet interval
	// between passes. Each peer's gossip worker calls this from one goroutine.
	GossipPartsForCatchup(ctx context.Context, prs *cstypes.PeerRoundState, witness bool)
	GossipVote(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState)
	GossipVoteSetMaj23(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState)
	GossipCommit(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState)
	// GossipWitnessPart sends the peer one part of parts, the sidecar it
	// collects, that it is not known to hold.
	GossipWitnessPart(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState, parts *types.PartSet)
}

// catchupResendInterval is the quiet gap between catch-up passes. Within a
// pass each gossip tick can send one block part and one witness part. The
// budgets start at the respective numbers of missing parts reported by the
// peer and can only shrink. The gap starts after the last send returns.
const catchupResendInterval = 500 * time.Millisecond

type msgGossiper struct {
	logger     log.Logger
	ps         *PeerState
	msgSender  *p2pMsgSender
	blockStore *blockRepository
	optimistic bool
	clock      clockwork.Clock

	// Each part set has a budget fixed at pass open. Spare slots for one set
	// cannot fund replays of the other. The shared retry deadline can only be
	// in the future when both budgets are spent.
	//
	// catchupRetrySticky distinguishes why catchupRetryAt is currently armed,
	// for the height-change branch: true means the pass that armed it did NOT
	// finish rendering service (interrupted before exhausting its own budget,
	// or ended by endCatchupPass) and the deadline must survive a height
	// change - including a chain of several in a row, none of which get a
	// chance to open a pass while it's still pending. false means the pass
	// closed because it had genuinely nothing left to do (spent its own
	// budget in full, or the peer reported complete) and a peer that then
	// reports a new height owes nothing carried over from it.
	catchupMu          sync.Mutex
	catchupHeight      int64
	catchupRemaining   catchupBudget
	catchupRetryAt     time.Time
	catchupRetrySticky bool
}

type catchupBudget struct {
	block, witness int
}

func newVoteSetMaj23(height int64, round int32, msgType tmproto.SignedMsgType, maj23 types.BlockID) *tmcons.VoteSetMaj23 {
	return &tmcons.VoteSetMaj23{
		Height:  height,
		Round:   round,
		Type:    msgType,
		BlockID: maj23.ToProto(),
	}
}

func newVoteSetMaj23FromCommit(commit *types.Commit, msgType tmproto.SignedMsgType) *tmcons.VoteSetMaj23 {
	return newVoteSetMaj23(commit.Height, commit.Round, msgType, commit.BlockID)
}

func newVoteSetMaj23FromPRS(prs *cstypes.PeerRoundState, msgType tmproto.SignedMsgType, maj23 types.BlockID) *tmcons.VoteSetMaj23 {
	return newVoteSetMaj23(prs.Height, prs.Round, msgType, maj23)
}

// GossipVoteSetMaj23 sends VoteSetMaj23 messages to the peer
func (g *msgGossiper) GossipVoteSetMaj23(
	ctx context.Context,
	rs cstypes.RoundState,
	prs *cstypes.PeerRoundState,
) {
	msgs := make([]*tmcons.VoteSetMaj23, 0, 4)
	if rs.Height == prs.Height {
		// maybe send Height/Round/Prevotes
		maj23, ok := rs.Votes.Prevotes(prs.Round).TwoThirdsMajority()
		if ok {
			msgs = append(msgs, newVoteSetMaj23FromPRS(prs, tmproto.PrevoteType, maj23))
		}
	}
	if rs.Height == prs.Height && prs.ProposalPOLRound >= 0 {
		// maybe send Height/Round/ProposalPOL
		maj23, ok := rs.Votes.Prevotes(prs.ProposalPOLRound).TwoThirdsMajority()
		if ok {
			msgs = append(msgs, newVoteSetMaj23FromPRS(prs, tmproto.PrevoteType, maj23))
		}
	}
	if rs.Height == prs.Height {
		// maybe send Height/Round/Precommits
		maj23, ok := rs.Votes.Precommits(prs.Round).TwoThirdsMajority()
		if ok {
			msgs = append(msgs, newVoteSetMaj23FromPRS(prs, tmproto.PrecommitType, maj23))
		}
	}
	// Little point sending LastCommitRound/LastCommit, these are fleeting and
	// non-blocking.
	if prs.CatchupCommitRound != -1 && prs.Height > 0 {
		bsHeight := g.blockStore.Height()
		bsBase := g.blockStore.Base()
		if prs.Height <= bsHeight && prs.Height >= bsBase {
			// maybe send Height/CatchupCommitRound/CatchupCommit
			commit := g.blockStore.loadCommit(prs.Height)
			if commit != nil {
				msgs = append(msgs, newVoteSetMaj23FromCommit(commit, tmproto.PrecommitType))
			}
		}
	}
	logger := g.logger.With([]any{
		"height", prs.Height,
		"round", prs.Round,
	})
	for _, msg := range msgs {
		logger.Trace("syncing vote set +2/3 message")
		err := g.msgSender.send(ctx, msg)
		if err != nil {
			logger.Error("failed to syncing vote set +2/3 message to the peer", "error", err)
		}
	}
}

// GossipProposalBlockParts sends a block part message to the peer
func (g *msgGossiper) GossipProposalBlockParts(
	ctx context.Context,
	rs cstypes.RoundState,
	prs *cstypes.PeerRoundState,
) {
	index, ok := rs.ProposalBlockParts.BitArray().Sub(prs.ProposalBlockParts.Copy()).PickRandom()
	if !ok {
		return
	}
	logger := g.logger.With([]any{
		"height", prs.Height,
		"round", prs.Round,
		"part_index", index,
	})
	logger.Trace("syncing proposal block part to the peer")
	part := rs.ProposalBlockParts.GetPart(index)
	// NOTE: A peer might have received a different proposal message, so this Proposal msg will be rejected!
	// This is regular (same-height) gossip: the peer is at our height and is
	// actively collecting parts, so we optimistically record the part as
	// delivered to avoid resending it on every tick.
	err := g.syncProposalBlockPart(ctx, part, rs.Height, rs.Round, true)
	if err != nil {
		logger.Error("failed to sync proposal block part to the peer", "error", err)
	}
}

// GossipProposal sends a proposal message to the peer
func (g *msgGossiper) GossipProposal(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState) {
	logger := g.logger.With([]any{
		"height", prs.Height,
		"round", prs.Round,
	})
	// Proposal: share the proposal metadata with peer.
	logger.Trace("syncing proposal")
	err := g.sync(ctx, rs.Proposal.ToProto(), updatePeerProposal(g.ps, rs.Proposal))
	if err != nil {
		logger.Error("failed to sync proposal to the peer", "error", err)
	}
	// ProposalPOL: lets peer know which POL votes we have so far. The peer
	// must receive ProposalMessage first.
	if rs.Proposal.POLRound < 0 {
		return
	}
	pPol := rs.Votes.Prevotes(rs.Proposal.POLRound).BitArray()
	pPolProto := pPol.ToProto()
	if pPolProto == nil {
		return
	}
	propPOLMsg := &tmcons.ProposalPOL{
		Height:           rs.Height,
		ProposalPolRound: rs.Proposal.POLRound,
		ProposalPol:      *pPolProto,
	}
	logger.Trace("syncing proposal POL")
	err = g.sync(ctx, propPOLMsg, nil)
	if err != nil {
		logger.Error("failed to sync proposal POL to the peer", "error", err)
	}
}

// GossipPartsForCatchup serves stored parts under a single catch-up pass.
func (g *msgGossiper) GossipPartsForCatchup(ctx context.Context, prs *cstypes.PeerRoundState, witness bool) {
	blockPart, witnessPart, lastSlot := g.beginCatchupAttempt(prs, witness)
	if !blockPart && !witnessPart {
		return
	}
	sent := false
	defer func() {
		// Store reads may panic and channel sends may block. Arm the shared
		// deadline when the attempt actually ends in either case.
		switch {
		case !sent:
			g.endCatchupPass()
		case lastSlot:
			g.completeCatchupPass()
		}
	}()
	meta, err := g.blockStore.loadMeta(prs.Height)
	if err != nil {
		return
	}
	if err := g.ensurePeerPartSetHeader(meta.BlockID.PartSetHeader, prs.ProposalBlockPartSetHeader); err != nil {
		g.logger.Error("block and peer part-set headers do not match", "height", prs.Height, "error", err)
		return
	}
	if blockPart && !g.sendCatchupBlockPart(ctx, prs, meta.Round) {
		return
	}
	if witnessPart && !g.sendCatchupWitnessPart(ctx, prs, meta.Round) {
		return
	}
	sent = true
}

// sendCatchupBlockPart sends the peer one part of its incomplete block, drawn
// at random from the parts it reports missing, and reports whether the part
// was handed to the p2p channel. A false result means either the send could
// not be enqueued (in practice, only on reactor shutdown — see
// internal/p2p/channel.go) or the block-store inputs were unusable; it is not
// a delivery acknowledgement from the peer.
func (g *msgGossiper) sendCatchupBlockPart(ctx context.Context, prs *cstypes.PeerRoundState, round int32) bool {
	logger := g.logger.With([]any{
		"height", prs.Height,
		"round", prs.Round,
	})
	index, ok := prs.ProposalBlockParts.Not().PickRandom()
	if !ok {
		// Defensive: prs is a per-tick deep copy, so the draw cannot come up empty.
		return false
	}
	logger = logger.With("part_index", index)
	part, err := g.blockStore.loadPart(prs.Height, index)
	if err != nil {
		return false
	}
	// Catch-up gossip: do NOT optimistically record the part as delivered.
	//
	// A lagging peer can be at a step where it is not yet expecting block parts
	// (e.g. RoundStepNewHeight/Propose with a nil ProposalBlockParts) and will
	// silently drop the part. If we optimistically marked it delivered, our view
	// of the peer would show the full part set and we would never resend it,
	// leaving the peer wedged with a stored commit but an incomplete block (it
	// learns the part-set header only once the catch-up commit arrives). The
	// part is instead replayed every pass until the peer applies the block and
	// advances its height.
	if err := g.syncProposalBlockPart(ctx, part, prs.Height, round, false); err != nil {
		logger.Error("failed to send catch-up block part to the peer", "error", err)
		return false
	}
	return true
}

// beginCatchupAttempt reserves at most one send per part set. A failed
// attempt or the last slot closes the pass after the send returns.
func (g *msgGossiper) beginCatchupAttempt(prs *cstypes.PeerRoundState, witness bool) (blockPart, witnessPart, lastSlot bool) {
	if prs.ProposalBlockParts == nil {
		return false, false, false
	}
	g.catchupMu.Lock()
	defer g.catchupMu.Unlock()
	now := g.clock.Now()
	if prs.Height != g.catchupHeight {
		// A peer only ever reports a higher height, so this cannot be replayed
		// to reopen a pass.
		switch {
		case g.catchupRemaining != (catchupBudget{}):
			// It can, though, interrupt a pass before that pass exhausts its own
			// budget, which (per the invariant above) means catchupRetryAt was
			// never armed for it. Arm it here too, or a peer advancing its height
			// every tick gets a fresh full-budget pass every tick forever. Marked
			// sticky: unrendered service, must survive further height changes too.
			g.catchupRetryAt = now.Add(catchupResendInterval)
			g.catchupRetrySticky = true
		case g.catchupRetrySticky && now.Before(g.catchupRetryAt):
			// No pass is open, but the currently-armed deadline is sticky and
			// hasn't elapsed - it may belong to THIS height change (a pass just
			// interrupted above), or it may be inherited from an earlier one in
			// a rapid chain that got no chance to open a pass at all before
			// advancing again. Leave it untouched either way: a peer hopping
			// through several heights before the deadline elapses must not be
			// able to shorten or clear it by hopping through one more.
		default:
			// A cleanly completed pass at the old height should not delay
			// service at the next height. Each new height must still match a
			// retained block's header, and heights advance monotonically.
			g.catchupRetryAt = time.Time{}
			g.catchupRetrySticky = false
		}
		g.catchupHeight = prs.Height
		g.catchupRemaining = catchupBudget{}
	}
	noOpenPass := g.catchupRemaining == (catchupBudget{})
	if noOpenPass && now.Before(g.catchupRetryAt) {
		// Still backed off: this tick cannot send regardless of what the peer
		// currently reports missing, so skip the bit-array scan below entirely.
		// Most ticks land here at the production defaults (one pass's worth of
		// backoff spans roughly catchupResendInterval / PeerGossipSleepDuration
		// ticks), and the peer-controlled bit-array can be up to
		// MaxBlockPartsCount bits.
		return false, false, false
	}

	missing := catchupBudget{block: prs.ProposalBlockParts.Size() - prs.ProposalBlockParts.CountTrueBits()}
	if witness && prs.WitnessPartSetHeader != nil && prs.WitnessParts != nil {
		missing.witness = prs.WitnessParts.Size() - prs.WitnessParts.CountTrueBits()
	}
	if noOpenPass {
		g.catchupRemaining = missing
	} else {
		// New peer announcements can shrink either budget, never increase it.
		g.catchupRemaining.block = min(g.catchupRemaining.block, missing.block)
		g.catchupRemaining.witness = min(g.catchupRemaining.witness, missing.witness)
	}
	blockPart = g.catchupRemaining.block > 0
	witnessPart = g.catchupRemaining.witness > 0
	if blockPart {
		g.catchupRemaining.block--
	}
	if witnessPart {
		g.catchupRemaining.witness--
	}
	if !noOpenPass && !blockPart && !witnessPart {
		// The peer now reports all remaining parts complete.
		g.catchupRetryAt = now.Add(catchupResendInterval)
		g.catchupRetrySticky = false
	}
	return blockPart, witnessPart, g.catchupRemaining == (catchupBudget{})
}

// endCatchupPass abandons the rest of the current pass and starts its retry
// interval now. Without it a pass that cannot send costs a block-store read
// and an error log on every gossip tick until its budget runs out. Marked
// sticky: ending here means an attempt failed to render service (as opposed
// to a pass that closed because it had nothing left to do), so the deadline
// must survive a height change - a peer cannot dodge it by claiming a new
// height right after triggering the failure.
func (g *msgGossiper) endCatchupPass() {
	g.settleCatchupPass(true)
}

// completeCatchupPass closes a pass whose last slot was just spent on a
// successful send and starts its retry interval now: at the pass's end rather
// than its start (a multi-part pass outlasts the interval, so a deadline armed
// at open has elapsed before the budget runs out) and after that send returned
// rather than before it (a send blocked on channel backpressure must not spend
// the quiet gap it is supposed to precede). Non-sticky: every part the peer
// reported missing when the pass opened got a send, so a peer that then
// reports a new height owes nothing carried over.
func (g *msgGossiper) completeCatchupPass() {
	g.settleCatchupPass(false)
}

// settleCatchupPass closes the current pass and arms its retry deadline an
// interval from now; sticky marks a pass that ended without rendering the
// service it opened for. Called only once an attempt has finished, so the
// deadline it arms is measured from the moment the pass really stopped
// working.
func (g *msgGossiper) settleCatchupPass(sticky bool) {
	g.catchupMu.Lock()
	defer g.catchupMu.Unlock()
	g.catchupRemaining = catchupBudget{}
	g.catchupRetryAt = g.clock.Now().Add(catchupResendInterval)
	g.catchupRetrySticky = sticky
}

// GossipWitnessPart sends the peer a part of parts it lacks, marked as the
// peer's under its own round, as GossipProposalBlockParts marks block parts.
func (g *msgGossiper) GossipWitnessPart(
	ctx context.Context,
	rs cstypes.RoundState,
	prs *cstypes.PeerRoundState,
	parts *types.PartSet,
) {
	index, ok := parts.BitArray().Sub(prs.WitnessParts).PickRandom()
	if !ok {
		return
	}
	if err := g.syncWitnessPart(ctx, parts.GetPart(index), rs.Height, rs.Round, prs.Round); err != nil {
		g.logger.Error("failed to sync witness part to the peer",
			"height", rs.Height, "round", rs.Round, "part_index", index, "error", err)
	}
}

// sendCatchupWitnessPart sends one missing part of the sidecar the peer
// announced. A later announcement can offer a lost part again.
func (g *msgGossiper) sendCatchupWitnessPart(ctx context.Context, prs *cstypes.PeerRoundState, round int32) bool {
	index, ok := prs.WitnessParts.Not().PickRandom()
	if !ok {
		return false
	}
	part := g.blockStore.LoadWitnessPart(prs.Height, index)
	if part == nil || types.VerifyWitnessPart(*prs.WitnessPartSetHeader, part) != nil {
		return false
	}
	if err := g.syncWitnessPart(ctx, part, prs.Height, round, prs.Round); err != nil {
		g.logger.Error("failed to send catch-up witness part to the peer",
			"height", prs.Height, "part_index", index, "error", err)
		return false
	}
	return true
}

// syncWitnessPart sends part, of the sidecar of the block at height, under
// round, and marks it as the peer's under peerRound.
func (g *msgGossiper) syncWitnessPart(ctx context.Context, part *types.Part, height int64, round, peerRound int32) error {
	protoPart, err := part.ToProto()
	if err != nil {
		return fmt.Errorf("failed to convert witness part to proto, error: %w", err)
	}
	msg := &tmcons.WitnessPart{Height: height, Round: round, Part: *protoPart}
	return g.sync(ctx, msg, updatePeerWitnessPart(g.ps, height, peerRound, int(part.Index)))
}

// GossipCommit sends a commit message to the peer
func (g *msgGossiper) GossipCommit(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState) {
	if prs.HasCommit {
		return
	}
	logger := g.logger.With(
		"height", rs.Height,
		"peer_height", prs.Height,
	)
	var commit *types.Commit
	blockStoreBase := g.blockStore.Base()
	if rs.Height == prs.Height+1 {
		commit = rs.LastCommit
	}
	if rs.Height >= prs.Height+2 && prs.Height >= blockStoreBase {
		// Load the block commit for prs.Height, which contains precommit
		// signatures for prs.Height.
		commit = g.blockStore.LoadBlockCommit(prs.Height)
	}
	if commit == nil {
		if prs.Height == 0 {
			return // not an error when we are at genesis
		}
		logger.Error("commit not found")
		return
	}
	logger.Debug("syncing commit")
	err := g.sync(ctx, commit.ToProto(), updatePeerCommit(g.ps, commit))
	if err != nil {
		logger.Error("failed to sync commit to the peer", "error", err)
	}
}

// GossipVote sends a vote message to the peer
func (g *msgGossiper) GossipVote(ctx context.Context, rs cstypes.RoundState, prs *cstypes.PeerRoundState) {
	// Sent votes are marked as the peer's on the spot; votes it never confirmed
	// are periodically put back on offer so a copy lost in transit is resent.
	g.ps.ReofferUnackedVotes()
	vote, found := g.pickVoteForGossip(rs, prs)
	if !found {
		return
	}
	protoVote := vote.ToProto()
	logger := g.logger.With([]any{
		"vote", vote,
		"val_proTxHash", vote.ValidatorProTxHash.ShortString(),
		"vote_height", vote.Height,
		"vote_round", vote.Round,
		"proto_vote_size", protoVote.Size(),
	})
	logger.Trace("syncing vote message")
	err := g.sync(ctx, protoVote, updatePeerVote(g.ps, vote))
	if err != nil {
		logger.Error("failed to sync vote message to the peer", "error", err)
	}
}

// syncProposalBlockPart sends a single block part to the peer. When
// markPeerHasPart is true the peer's round state is optimistically updated to
// record that it now has the part; callers performing catch-up should pass
// false so the part keeps being resent until the peer actually applies it.
func (g *msgGossiper) syncProposalBlockPart(ctx context.Context, part *types.Part, height int64, round int32, markPeerHasPart bool) error {
	protoPart, err := part.ToProto()
	if err != nil {
		return fmt.Errorf("failed to convert block part to proto, error: %w", err)
	}
	logger := g.logger.With([]any{
		"height", height,
		"round", round,
		"part_index", part.Index,
	})
	protoBlockPart := &tmcons.BlockPart{
		Height: height, // not our height, so it does not matter
		Round:  round,  // not our height, so it does not matter
		Part:   *protoPart,
	}
	var syncFunc func() error
	if markPeerHasPart {
		syncFunc = updatePeerProposalBlockPart(g.ps, height, round, int(part.Index))
	}
	logger.Debug("syncing proposal block part")
	return g.sync(ctx, protoBlockPart, syncFunc)
}

func (g *msgGossiper) sync(ctx context.Context, protoMsg proto.Message, syncFunc func() error) error {
	err := g.msgSender.send(ctx, protoMsg)
	if err != nil {
		if !g.optimistic {
			return err
		}
	}
	if syncFunc == nil {
		return err
	}
	syncErr := syncFunc()
	if syncErr != nil {
		err = multierror.Append(syncErr)
	}
	return err
}

func (g *msgGossiper) ensurePeerPartSetHeader(blockPartSetHeader types.PartSetHeader, peerPartSetHeader types.PartSetHeader) error {
	// ensure that the peer's PartSetHeader is correct
	if blockPartSetHeader.Equals(peerPartSetHeader) {
		return nil
	}
	g.logger.Debug(
		"peer ProposalBlockPartSetHeader mismatch",
		"block_part_set_header", blockPartSetHeader,
		"peer_block_part_set_header", peerPartSetHeader,
	)
	return fmt.Errorf("peer block part-set header %s is mismatch with block part-set header %s",
		peerPartSetHeader.String(),
		blockPartSetHeader.String())
}

// pickVoteForGossip picks a vote to sends it to the peer. It will return (*types.Vote and true) if
// there is a vote to send and (nil,false) otherwise.
func (g *msgGossiper) pickVoteForGossip(rs cstypes.RoundState, prs *cstypes.PeerRoundState) (*types.Vote, bool) {
	var voteSets []*types.VoteSet
	if prs.Round != -1 && prs.Round <= rs.Round {
		// if there are POL prevotes to send
		if prs.Step <= cstypes.RoundStepPropose && prs.ProposalPOLRound != -1 {
			voteSets = append(voteSets, rs.Votes.Prevotes(prs.ProposalPOLRound))
		}
		// if there are prevotes to send
		if prs.Step <= cstypes.RoundStepPrevoteWait {
			voteSets = append(voteSets, rs.Votes.Prevotes(prs.Round))
		}
		// if there are precommits to send
		if prs.Step <= cstypes.RoundStepPrecommitWait {
			voteSets = append(voteSets, rs.Votes.Precommits(prs.Round))
		}
		// if there are prevotes to send (which are needed because of validBlock mechanism)
		voteSets = append(voteSets, rs.Votes.Prevotes(prs.Round))
	}
	// if there are POLPrevotes to send
	if prs.ProposalPOLRound != -1 {
		voteSets = append(voteSets, rs.Votes.Prevotes(prs.ProposalPOLRound))
	}
	for _, voteSet := range voteSets {
		vote, ok := g.ps.PickVoteToSend(voteSet)
		if ok {
			return vote, true
		}
	}
	return nil, false
}

type blockRepository struct {
	sm.BlockStore
	logger log.Logger
}

// LoadCommit loads the commit for a given height.
func (r *blockRepository) loadCommit(height int64) *types.Commit {
	if height == r.Height() {
		commit := r.LoadSeenCommit()
		// NOTE: Retrieving the height of the most recent block and retrieving
		// the most recent commit does not currently occur as an atomic
		// operation. We check the height and commit here in case a more recent
		// commit has arrived since retrieving the latest height.
		if commit != nil && commit.Height == height {
			return commit
		}
	}

	return r.LoadBlockCommit(height)
}

func (r *blockRepository) loadMeta(height int64) (*types.BlockMeta, error) {
	// ensure that the peer's PartSetHeader is correct
	blockMeta := r.LoadBlockMeta(height)
	if blockMeta != nil {
		return blockMeta, nil
	}
	r.logger.Error(
		"failed to load block meta",
		"our_height", height,
		"blockstore_base", r.Base(),
		"blockstore_height", r.Height(),
	)
	return nil, fmt.Errorf("failed to load block meta at height %d", height)
}

func (r *blockRepository) loadPart(height int64, index int) (*types.Part, error) {
	part := r.LoadBlockPart(height, index)
	if part != nil {
		return part, nil
	}
	r.logger.Error(
		"failed to load block part",
		"height", height,
		"index", index,
	)
	return nil, errFailedLoadBlockPart
}

func updatePeerProposal(ps *PeerState, proposal *types.Proposal) func() error {
	return func() error {
		ps.SetHasProposal(proposal)
		return nil
	}
}

func updatePeerCommit(ps *PeerState, commit *types.Commit) func() error {
	return func() error {
		ps.SetCommitSent(commit)
		return nil
	}
}

func updatePeerVote(ps *PeerState, vote *types.Vote) func() error {
	return func() error {
		return ps.SetVoteSent(vote)
	}
}

func updatePeerProposalBlockPart(ps *PeerState, height int64, round int32, index int) func() error {
	return func() error {
		ps.SetHasProposalBlockPart(height, round, index)
		return nil
	}
}

func updatePeerWitnessPart(ps *PeerState, height int64, round int32, index int) func() error {
	return func() error {
		ps.SetHasWitnessPart(height, round, index)
		return nil
	}
}
