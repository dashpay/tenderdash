package consensus

import (
	"context"
	"fmt"
	"time"

	"github.com/cosmos/gogoproto/proto"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	tmmath "github.com/dashpay/tenderdash/libs/math"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/types"
)

// roundStateGossipHandler re-announces this node's round state to the peer:
// its height, round and step and, when the round has block parts, which of
// them it holds. Those announcements are otherwise sent once, on a state
// change, and never acknowledged, so one lost after the channel accepted it —
// to a full router queue or the peer's state-channel allowance — would leave
// the peer gossiping for the round it last heard of until the next change, and
// the step this node is in may be waiting on exactly the votes, proposal or
// block parts the peer is holding back. A repeated round step is ignored by a
// peer whose picture is current; a repeated NewValidBlock re-applies it, which
// also corrects, within a pass, a stale copy that landed after a newer one
// (see PeerState.ApplyNewValidBlockMessage). A failed send is left to the next
// pass.
func roundStateGossipHandler(logger log.Logger, send func(context.Context, proto.Message) error) gossipHandlerFunc {
	return func(ctx context.Context, stateData StateData) {
		for _, msg := range roundStateMessages(stateData.RoundState) {
			if err := send(ctx, msg); err != nil {
				logger.Debug("refreshing round state for peer failed", "msg_type", fmt.Sprintf("%T", msg), "err", err)
				return
			}
		}
	}
}

// roundStateMessages returns what a peer needs to rebuild this node's round
// picture: the round step and, if the round has block parts, which of them it
// holds.
func roundStateMessages(rs cstypes.RoundState) []proto.Message {
	msgs := []proto.Message{rs.NewRoundStepMessage()}
	if rs.ProposalBlockParts != nil {
		msgs = append(msgs, rs.NewValidBlockMessage())
	}
	return msgs
}

func queryMaj23GossipHandler(ps *PeerState, gossiper Gossiper) gossipHandlerFunc {
	return func(ctx context.Context, stateData StateData) {
		// If peer is not a validator, we do nothing
		if !stateData.isValidator(ps.GetProTxHash()) {
			return
		}
		rs := stateData.RoundState
		prs := ps.GetRoundState()
		gossiper.GossipVoteSetMaj23(ctx, rs, prs)
	}
}

// roundSkipGossipHandler sends this node's round skip certificate to a peer at
// its height that is not known to hold it.
//
// Certificates are broadcast once, when a node first holds one, and nothing
// else moves a node past a round whose proposer went silent while everyone
// waited: there are no prevotes to follow into the next round, and the next
// proposal is sent only to peers already in its round. A peer that missed the
// broadcast would wait in the old round until the height ended.
//
// That goes for a peer in a later round too. It can have got there by
// following +2/3 prevotes of that round, without the certificate, and be the
// only link between this node and a peer still in the skipped round. So the
// certificate goes to every peer until it sends one back, which it does when
// it first holds it, or one for a later round.
func roundSkipGossipHandler(
	ps *PeerState,
	logger log.Logger,
	send func(ctx context.Context, msg proto.Message) error,
) gossipHandlerFunc {
	return func(ctx context.Context, stateData StateData) {
		certificate := stateData.RoundSkip
		if certificate == nil {
			return
		}
		prs := ps.GetRoundState()
		// A peer committing the height has no use for it.
		if prs.Height != certificate.Height || prs.Step >= cstypes.RoundStepApplyCommit ||
			ps.HasRoundSkip(certificate.Height, certificate.Round) {
			return
		}
		err := send(ctx, &tmcons.RoundSkipCertificate{Certificate: *certificate.ToProto()})
		if err != nil {
			logger.Debug("cannot send round skip certificate to a peer",
				"height", certificate.Height, "round", certificate.Round, "peer_round", prs.Round, "err", err)
		}
	}
}

// blockSeedGossipHandler sends the seed the block of this node's height must
// carry to a peer at that height that is not known to hold it.
//
// A seed is broadcast once, by each node that learns it. A peer that missed
// every broadcast, or connected later, would otherwise wait for it until the
// block arrives, and a node outside the quorum cannot recover it from shares.
func blockSeedGossipHandler(
	ps *PeerState,
	logger log.Logger,
	send func(ctx context.Context, msg proto.Message) error,
) gossipHandlerFunc {
	return func(ctx context.Context, stateData StateData) {
		seed := stateData.LastBlockSeed
		if seed == nil || ps.HasBlockSeed(seed.Height) {
			return
		}
		prs := ps.GetRoundState()
		committing := prs.Height == seed.Height && prs.Step == cstypes.RoundStepApplyCommit
		if prs.Height != stateData.Height && !committing {
			return
		}
		msg := (&BlockSeedMessage{Seed: seed, QuorumHash: stateData.LastValidators.QuorumHash}).toProto()
		if err := send(ctx, msg); err != nil {
			logger.Debug("cannot send block seed to a peer", "height", seed.Height, "err", err)
		}
	}
}

// roundVoteResendGossipHandler sends a validator peer at this node's height
// one vote of the peer's round at every pass, while the peer waits for
// transactions in this node's round, which a skip certificate began, or is in
// a round this node has left.
//
// Vote gossip takes a vote as the peer's once the channel takes it; one lost
// after that is offered again only after a redelivery interval, then with
// backoff (see PeerState.ReofferUnackedVotes), and a later round's votes are
// not offered to a peer in an earlier round at all. On a chain that skips
// rounds, a peer that lost the votes of its round waits all that time: a
// waiting round has no timeout and its proposer's heartbeats keep arriving,
// and the prevote and precommit steps start their timeouts only on votes.
// Votes are picked at random, so over the passes the peer gets each one this
// node has.
//
// A peer waiting in this node's round, after round 0, is sent the round's
// prevotes: one ends the wait (see StateData.waitsAfterRoundSkip). A peer in a
// round this node has left is sent that round's prevotes and precommits by
// turns, until it announces a later round: +2/3 precommits of any kind move it
// to the next round from any step (see addVoteDispatchPrecommitMw), and a
// prevote ends its wait there as in this node's round. It is sent too, by
// turns, the votes of the latest round after its own that +2/3 of any kind
// prevoted or precommitted in (see laterRoundVotes): this node may have
// reached its round on those alone, holding no vote of the peer's round.
func roundVoteResendGossipHandler(
	ps *PeerState,
	logger log.Logger,
	send func(ctx context.Context, msg proto.Message) error,
) gossipHandlerFunc {
	// The worker runs a handler on one goroutine (see runHandler), so its
	// passes need no lock.
	passes := 0
	return func(ctx context.Context, stateData StateData) {
		if !roundSkipping(&stateData) || !stateData.isValidator(ps.GetProTxHash()) {
			return
		}
		rs := stateData.RoundState
		prs := ps.GetRoundState()
		if prs.Height != rs.Height || prs.Round < 0 {
			return
		}
		var voteSets []*types.VoteSet
		switch {
		case prs.Round < rs.Round:
			later := laterRoundVotes(rs.Votes, prs.Round, rs.Round)
			voteSets = make([]*types.VoteSet, 0, 2+len(later))
			voteSets = append(voteSets, rs.Votes.Prevotes(prs.Round), rs.Votes.Precommits(prs.Round))
			voteSets = append(voteSets, later...)
		case prs.Round == rs.Round && prs.Round > 0 && prs.Step == cstypes.RoundStepNewRound:
			voteSets = []*types.VoteSet{rs.Votes.Prevotes(prs.Round)}
		default:
			return
		}
		passes++
		vote := pickRandomVote(voteSets, passes)
		if vote == nil {
			return
		}
		if err := send(ctx, vote.ToProto()); err != nil {
			logger.Debug("cannot resend a vote of its round to a peer",
				"height", vote.Height, "round", vote.Round, "type", vote.Type, "peer_round", prs.Round, "err", err)
		}
	}
}

// laterRoundVotes returns the vote sets of the latest round after from, up to
// round, that hold +2/3 of any kind, or none.
//
// A node goes on to a later round from any round before it once +2/3 of any
// kind prevoted or precommitted there (see addVoteDispatchPrevoteMw and
// addVoteDispatchPrecommitMw), so those votes take a peer from round from to
// that round, or the one after it, in one step. A peer keeps a vote of a round
// it has not reached as a catch-up round of its voter, two per voter at a
// height (see HeightVoteSet.AddVote), and drops any more without blame.
func laterRoundVotes(votes *cstypes.HeightVoteSet, from, round int32) []*types.VoteSet {
	voteSets := make([]*types.VoteSet, 0, 2)
	for ; round > from && len(voteSets) == 0; round-- {
		for _, voteSet := range []*types.VoteSet{votes.Prevotes(round), votes.Precommits(round)} {
			if voteSet.HasTwoThirdsAny() {
				voteSets = append(voteSets, voteSet)
			}
		}
	}
	return voteSets
}

// pickRandomVote returns a vote picked at random from the first of voteSets,
// counted from turn, that holds one. The gossip goroutine reads the vote sets
// while the consensus goroutine adds to them, so only through their locked
// accessors.
func pickRandomVote(voteSets []*types.VoteSet, turn int) *types.Vote {
	for i := range voteSets {
		voteSet := voteSets[(turn+i)%len(voteSets)]
		index, ok := voteSet.BitArray().PickRandom()
		if !ok {
			continue
		}
		valIndex, err := tmmath.SafeConvertInt32(index)
		if err != nil {
			continue
		}
		if vote := voteSet.GetByIndex(valIndex); vote != nil {
			return vote
		}
	}
	return nil
}

func votesAndCommitGossipHandler(
	ps *PeerState,
	blockStore sm.BlockStore,
	gossiper Gossiper,
	commitResendInterval time.Duration,
) gossipHandlerFunc {
	return func(ctx context.Context, stateData StateData) {
		// Before the round state is read: a re-offered commit is sent this pass.
		ps.ReofferUnackedCommit(commitResendInterval)
		rs := stateData.RoundState
		prs := ps.GetRoundState()
		isValidator := stateData.isValidator(ps.GetProTxHash())
		//	If there are lastCommits to send
		if shouldCommitBeGossiped(rs, prs) {
			gossiper.GossipCommit(ctx, rs, prs)
			return
		}
		// if height matches, then send LastCommit, Prevotes, and Precommits
		if shouldVoteBeGossiped(rs, prs, isValidator) {
			gossiper.GossipVote(ctx, rs, prs)
			return
		}
		// catchup logic -- if peer is lagging by more than 1, syncProposalBlockPart Commit
		// note that peer can ignore a commit if it doesn't have a complete block,
		// so we might need to resend it until it notifies us that it's all right
		if shouldCommitBeGossipedForCatchup(rs, prs, blockStore.Base()) {
			gossiper.GossipCommit(ctx, rs, prs)
		}
	}
}

func dataGossipHandler(ps *PeerState, logger log.Logger, blockStore sm.BlockStore, gossiper Gossiper) gossipHandlerFunc {
	return func(ctx context.Context, stateData StateData) {
		isValidator := stateData.isValidator(ps.GetProTxHash())
		rs := stateData.RoundState
		prs := ps.GetRoundState()
		witnessGossip := witnessGossipFor(&stateData, prs)

		// A witness part goes out next to a block part, not instead of one.
		if witnessGossip {
			if parts := witnessPartsFor(rs, prs, isValidator); parts != nil {
				gossiper.GossipWitnessPart(ctx, rs, prs, parts)
			}
		}

		// Send proposal Block parts?
		if shouldBlockPartsBeGossiped(rs, prs, isValidator) {
			if !isValidator && prs.HasCommit && prs.ProposalBlockParts == nil {
				// We can assume if they have the commit then they should have the same part set header
				ps.UpdateProposalBlockParts(rs.ProposalBlockParts)
				prs = ps.GetRoundState()
			}
			_, ok := rs.ProposalBlockParts.BitArray().Sub(prs.ProposalBlockParts.Copy()).PickRandom()
			if ok {
				gossiper.GossipProposalBlockParts(ctx, rs, prs)
				return
			}
		}
		if parts := heldBlockPartsFor(rs, prs, isValidator); parts != nil {
			// rs is this handler's copy of the snapshot. The gossiper serves its
			// part set and marks each part sent as the peer's under its round
			// (see PeerState.SetHasProposalBlockPart), the peer's own here.
			rs.ProposalBlockParts, rs.Round = parts, prs.Round
			gossiper.GossipProposalBlockParts(ctx, rs, prs)
			return
		}

		// if the peer is on a previous height that we have, help catch up
		blockStoreBase := blockStore.Base()
		if shouldPeerBeCaughtUp(rs, prs, blockStoreBase) {
			if prs.ProposalBlockParts != nil {
				gossiper.GossipPartsForCatchup(ctx, prs, witnessGossip)
				// GossipPartsForCatchup is rate-limited between passes, not
				// per tick (see catchupResendInterval); GossipCommit runs
				// regardless, so the peer still gets its missing commit while a
				// part-set pass is between replays.
				gossiper.GossipCommit(ctx, rs, prs)
				return
			}
			// If we never received the commit message from the peer, the block parts
			// will not be initialized.
			blockMeta := blockStore.LoadBlockMeta(prs.Height)
			if blockMeta != nil {
				ps.InitProposalBlockParts(blockMeta.BlockID.PartSetHeader)
				// Stop this handling iteration since prs is a copy and not effected by this
				// initialization.
				return
			}
			logger.Error(
				"failed to load block meta",
				"height", prs.Height,
				"blockstore_base", blockStoreBase,
				"blockstore_height", blockStore.Height(),
			)
			return
		}

		// if height and round don't match
		if (rs.Height != prs.Height) || (rs.Round != prs.Round) {
			return
		}

		// By here, height and round match.
		// Proposal block parts were already matched and sent if any were wanted.
		// (These can match on hash so the round doesn't matter)
		// Now consider sending other things, like the Proposal itself.

		// Send Proposal && ProposalPOL BitArray?
		if shouldProposalBeGossiped(rs, prs, isValidator) {
			gossiper.GossipProposal(ctx, rs, prs)
		}
	}
}

// witnessGossipFor reports whether witness parts may go to the peer: it
// collects a sidecar, and this node is at CONSENSUS_VERSION_3 or later, which
// no later height undoes. Before activation a node sends no witness part (S
// "Sending before activation").
func witnessGossipFor(stateData *StateData, prs *cstypes.PeerRoundState) bool {
	return prs.WitnessPartSetHeader != nil && prs.WitnessParts != nil &&
		stateData.state.ConsensusParams.Version.SegregatedWitnessEnabled()
}

// witnessPartsFor returns the sidecar a peer at this node's height collects,
// held for the round's proposal, valid or locked block, when the peer lacks a
// part of it: to a validator, or to a peer that has the commit, as for block
// parts. The witness part set header names the sidecar, so the round does not
// matter.
func witnessPartsFor(rs cstypes.RoundState, prs *cstypes.PeerRoundState, isValidator bool) *types.PartSet {
	if rs.Height != prs.Height || (!isValidator && !prs.HasCommit) {
		return nil
	}
	for _, w := range []*cstypes.BlockWitness{rs.ProposalWitness, rs.ValidWitness, rs.LockedWitness} {
		if w == nil || !w.Parts.HasHeader(*prs.WitnessPartSetHeader) {
			continue
		}
		if !w.Parts.BitArray().Sub(prs.WitnessParts).IsEmpty() {
			return w.Parts
		}
	}
	return nil
}

func shouldProposalBeGossiped(rs cstypes.RoundState, prs *cstypes.PeerRoundState, isValidator bool) bool {
	return rs.Proposal != nil && !prs.Proposal && isValidator
}

// heldBlockPartsFor returns the complete part set of this node's valid or
// locked block when a validator peer at this height, in an earlier round, is
// collecting that block and rs.ProposalBlockParts does not hold it complete.
// Entering a later round drops the proposal part set, and a peer whose polka
// retargeted it at the block (see addVoteUpdateValidBlockMw) has nowhere else
// to get the parts from: without them it rejects every precommit for the block,
// counts none of them towards leaving its round, and stays there for good. The
// part set header is the block's identity; a round or a hash alone names no
// bytes.
func heldBlockPartsFor(rs cstypes.RoundState, prs *cstypes.PeerRoundState, isValidator bool) *types.PartSet {
	if !isValidator || rs.Height != prs.Height || prs.Round >= rs.Round ||
		(rs.ProposalBlockParts.HasHeader(prs.ProposalBlockPartSetHeader) && rs.ProposalBlockParts.IsComplete()) {
		return nil
	}
	for _, parts := range []*types.PartSet{rs.ValidBlockParts, rs.LockedBlockParts} {
		if parts.HasHeader(prs.ProposalBlockPartSetHeader) && parts.IsComplete() {
			return parts
		}
	}
	return nil
}

func shouldBlockPartsBeGossiped(rs cstypes.RoundState, prs *cstypes.PeerRoundState, isValidator bool) bool {
	if rs.Height != prs.Height || rs.Round < prs.Round {
		return false
	}

	if isValidator && rs.ProposalBlockParts.HasHeader(prs.ProposalBlockPartSetHeader) {
		return true
	}

	return prs.HasCommit && rs.ProposalBlockParts != nil
}

func shouldPeerBeCaughtUp(rs cstypes.RoundState, prs *cstypes.PeerRoundState, blockStoreBase int64) bool {
	return blockStoreBase > 0 && 0 < prs.Height && prs.Height < rs.Height && prs.Height >= blockStoreBase
}

func shouldCommitBeGossipedForCatchup(rs cstypes.RoundState, prs *cstypes.PeerRoundState, blockStoreBase int64) bool {
	return rs.Height >= prs.Height+2 && prs.Height >= blockStoreBase && !prs.HasCommit
}

func shouldCommitBeGossiped(rs cstypes.RoundState, prs *cstypes.PeerRoundState) bool {
	return prs.Height > 0 && prs.Height+1 == rs.Height && !prs.HasCommit
}

func shouldVoteBeGossiped(rs cstypes.RoundState, prs *cstypes.PeerRoundState, isValidator bool) bool {
	return isValidator && rs.Height == prs.Height
}
