package consensus

import (
	"context"
	"fmt"
	"time"

	"github.com/cosmos/gogoproto/proto"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/service"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const (
	// CompletionChannel carries the votes and commits that complete blocks.
	CompletionChannel = p2p.ChannelID(0x70)

	// completionRound is the round that completion votes name.
	completionRound = int32(0)
	// completionsKept is how many heights are kept for peers that are behind.
	completionsKept = int64(8)
	// completionsAhead is how far ahead of this node votes of peers are kept.
	completionsAhead = int64(4)
	// completionsRepeat is how often to repeat what peers may have missed.
	completionsRepeat = 250 * time.Millisecond
)

// notice wakes everybody who waits for a change. Its owner's mutex guards it.
type notice struct{ ch chan struct{} }

func (n *notice) wait() <-chan struct{} {
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	return n.ch
}

func (n *notice) notify() {
	if n.ch != nil {
		close(n.ch)
		n.ch = nil
	}
}

type completionHeight struct {
	validators *types.ValidatorSet
	// votes is nil on a node that does not have the validators' public keys.
	// It takes a commit whole.
	votes  *types.VoteSet
	commit *types.Commit
}

type earlyVote struct {
	height    int64
	proTxHash string
}

// Completions gathers the votes that complete blocks: ordinary precommits of
// round 0 for a block that was executed after its order was decided. They
// belong to no round and can be two heights behind the ordering, so they do
// not go through State.
type Completions struct {
	chainID string
	logger  log.Logger

	mtx     sync.Mutex
	heights map[int64]*completionHeight
	newest  int64
	// Votes and commits for heights whose validators this node does not know
	// yet: one of each, not verified.
	earlyVotes   map[earlyVote]*types.Vote
	earlyCommits map[int64]*types.Commit
	own          map[int64]*types.Vote
	completed    notice
	// load returns the commit of a completed block, nil if there is none.
	load func(height int64) *types.Commit

	// news has an entry when there is something new to send.
	news chan struct{}
}

// NewCompletions returns the completion votes of the chain that clients know
// as chainID.
func NewCompletions(logger log.Logger, chainID string) *Completions {
	return &Completions{
		chainID:      chainID,
		logger:       logger,
		heights:      make(map[int64]*completionHeight),
		earlyVotes:   make(map[earlyVote]*types.Vote),
		earlyCommits: make(map[int64]*types.Commit),
		own:          make(map[int64]*types.Vote),
		load:         func(int64) *types.Commit { return nil },
		news:         make(chan struct{}, 1),
	}
}

// serve answers for heights that are not kept any more with what load returns.
func (c *Completions) serve(load func(height int64) *types.Commit) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.load = load
}

// expect begins to count the votes for height.
func (c *Completions) expect(height int64, validators *types.ValidatorSet) {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	if _, ok := c.heights[height]; !ok {
		entry := &completionHeight{validators: validators}
		if validators.HasPublicKeys {
			entry.votes = types.NewVoteSet(c.chainID, height, completionRound, tmproto.PrecommitType, validators)
		}
		c.heights[height] = entry
	}
	c.newest = max(c.newest, height)
	for kept := range c.heights {
		if kept <= height-completionsKept {
			delete(c.heights, kept)
			delete(c.own, kept)
		}
	}
	for key, vote := range c.earlyVotes {
		if key.height == height {
			c.count(vote)
		}
		if key.height <= height {
			delete(c.earlyVotes, key)
		}
	}
	for early, commit := range c.earlyCommits {
		if early == height {
			c.take(commit)
		}
		if early <= height {
			delete(c.earlyCommits, early)
		}
	}
}

func (c *Completions) count(vote *types.Vote) {
	entry := c.heights[vote.Height]
	if entry == nil || entry.votes == nil || entry.commit != nil {
		return
	}
	if _, err := entry.votes.AddVote(vote); err != nil {
		// Whoever sent it need not have made it.
		c.logger.Debug("a completion vote is not good", "height", vote.Height, "error", err)
		return
	}
	if entry.votes.HasTwoThirdsMajority() {
		entry.commit = entry.votes.MakeCommit()
		c.completed.notify()
		c.tell()
	}
}

func (c *Completions) take(commit *types.Commit) {
	entry := c.heights[commit.Height]
	if entry == nil || entry.commit != nil || commit.Round != completionRound {
		return
	}
	if err := entry.validators.VerifyCommit(c.chainID, commit.BlockID, commit.Height, commit); err != nil {
		c.logger.Debug("a completion commit is not good", "height", commit.Height, "error", err)
		return
	}
	entry.commit = commit
	c.completed.notify()
}

// offer takes a commit that an order carries. A node that comes back completes
// blocks with those in its own orders: it may have no peers yet, or all of
// them may wait for the same votes.
func (c *Completions) offer(commit *types.Commit) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if _, ok := c.heights[commit.Height]; ok {
		c.take(commit)
	} else if commit.Height > c.newest {
		c.earlyCommits[commit.Height] = commit
	}
}

// addOwn adds this validator's vote and sends it to all peers.
func (c *Completions) addOwn(vote *types.Vote) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.own[vote.Height] = vote
	c.count(vote)
	c.tell()
}

func (c *Completions) tell() {
	select {
	case c.news <- struct{}{}:
	default:
	}
}

// wait returns the commit that completes height.
func (c *Completions) wait(ctx context.Context, height int64) (*types.Commit, error) {
	for {
		c.mtx.Lock()
		var commit *types.Commit
		if entry := c.heights[height]; entry != nil {
			commit = entry.commit
		}
		completed := c.completed.wait()
		c.mtx.Unlock()
		if commit != nil {
			return commit, nil
		}
		select {
		case <-completed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// receive handles a message of a peer. It returns the answer for a peer that
// lacks a commit.
func (c *Completions) receive(msg proto.Message) (proto.Message, error) {
	switch msg := msg.(type) {
	case *tmcons.Vote:
		vote, err := types.VoteFromProto(msg.Vote)
		if err != nil {
			return nil, err
		}
		if err := vote.ValidateBasic(); err != nil {
			return nil, err
		}
		if vote.Type != tmproto.PrecommitType || vote.Round != completionRound || vote.BlockID.IsNil() {
			return nil, fmt.Errorf("a vote that completes nothing: %v", vote)
		}
		c.mtx.Lock()
		defer c.mtx.Unlock()
		if vote.Height > c.newest {
			key := earlyVote{vote.Height, string(vote.ValidatorProTxHash)}
			if _, ok := c.earlyVotes[key]; !ok && vote.Height <= c.newest+completionsAhead {
				c.earlyVotes[key] = vote
			}
			return nil, nil
		}
		var commit *types.Commit
		if entry := c.heights[vote.Height]; entry != nil {
			commit = entry.commit
		} else {
			commit = c.load(vote.Height)
		}
		if commit != nil {
			return &tmcons.Commit{Commit: commit.ToProto()}, nil
		}
		c.count(vote)
		return nil, nil
	case *tmcons.Commit:
		commit, err := types.CommitFromProto(msg.Commit)
		if err != nil {
			return nil, err
		}
		if commit.Round != completionRound {
			return nil, fmt.Errorf("a commit of round %d completes nothing", commit.Round)
		}
		c.mtx.Lock()
		defer c.mtx.Unlock()
		if commit.Height <= c.newest {
			c.take(commit)
		} else if _, ok := c.earlyCommits[commit.Height]; !ok && commit.Height <= c.newest+completionsAhead {
			c.earlyCommits[commit.Height] = commit
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected message %T on the completion channel", msg)
	}
}

// toSend returns this validator's votes that no commit made needless, and the
// newest commit.
func (c *Completions) toSend() []proto.Message {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	var msgs []proto.Message
	for height, vote := range c.own {
		if entry := c.heights[height]; entry == nil || entry.commit == nil {
			msgs = append(msgs, &tmcons.Vote{Vote: vote.ToProto()})
		}
	}
	for height := c.newest; height > c.newest-completionsKept; height-- {
		if entry := c.heights[height]; entry != nil && entry.commit != nil {
			return append(msgs, &tmcons.Commit{Commit: entry.commit.ToProto()})
		}
	}
	return msgs
}

// CompletionReactor passes completion votes and commits on: what is new at
// once, and again until it is not needed.
type CompletionReactor struct {
	service.BaseService
	logger      log.Logger
	completions *Completions
	chCreator   p2p.ChannelCreator
	ch          p2p.Channel
}

// NewCompletionReactor returns the reactor for completions.
func NewCompletionReactor(logger log.Logger, completions *Completions, chCreator p2p.ChannelCreator) *CompletionReactor {
	r := &CompletionReactor{logger: logger, completions: completions, chCreator: chCreator}
	r.BaseService = *service.NewBaseService(logger, "Completions", r)
	return r
}

// CompletionChannelDescriptor describes the channel of completion votes. No
// node opens it unless it orders blocks ahead of their execution.
func CompletionChannelDescriptor() *p2p.ChannelDescriptor {
	return &p2p.ChannelDescriptor{
		ID:                  CompletionChannel,
		Priority:            21,
		SendQueueCapacity:   64,
		RecvBufferCapacity:  1024,
		RecvMessageCapacity: maxMsgSize,
		Name:                "completion",
	}
}

// OnStart opens the channel and starts to send and to receive.
func (r *CompletionReactor) OnStart(ctx context.Context) (err error) {
	if r.ch, err = r.chCreator(ctx, CompletionChannelDescriptor()); err != nil {
		return err
	}
	r.Go(ctx, r.receive)
	r.Go(ctx, r.send)
	return nil
}

// OnStop implements service.Implementation.
func (r *CompletionReactor) OnStop() {}

func (r *CompletionReactor) receive(ctx context.Context) {
	iter := r.ch.Receive(ctx)
	for iter.Next(ctx) {
		envelope := iter.Envelope()
		answer, err := r.completions.receive(envelope.Message)
		if err != nil {
			err = r.ch.SendError(ctx, p2p.PeerError{NodeID: envelope.From, Err: err, ConnID: envelope.ConnID})
		} else if answer != nil {
			err = r.ch.Send(ctx, p2p.Envelope{To: envelope.From, Message: answer})
		}
		if err != nil {
			return
		}
	}
}

func (r *CompletionReactor) send(ctx context.Context) {
	ticker := time.NewTicker(completionsRepeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.completions.news:
		case <-ticker.C:
		}
		for _, msg := range r.completions.toSend() {
			if err := r.ch.Send(ctx, p2p.Envelope{Broadcast: true, Message: msg}); err != nil {
				return
			}
		}
	}
}
