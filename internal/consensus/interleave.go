package consensus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/cosmos/gogoproto/proto"
	sync "github.com/sasha-s/go-deadlock"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/internal/eventbus"
	sm "github.com/dashpay/tenderdash/internal/state"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// Prototype: validators vote on the order of the next blocks while the
// application executes the last one.
//
// There are two chains. The blocks of the first, the orders, are what State
// decides: they hold transactions that nobody executed yet. A goroutine
// executes each of them after it is decided and builds the block that clients
// see, as the proposer of an ordinary chain does: with the application's hash
// and the results in its own header, and without the transactions that the
// application removes. The quorum signs that block as it signs any other (see
// Completions), and the application finalizes it only then.
//
// An order names the completed block InterleaveLag heights below and carries
// its commit, so the orders are never further ahead than that. The block store
// of the orders is the queue: a decided order is on disk before State goes on,
// and whatever was not completed is executed again.

const (
	// InterleaveLag is how many heights an order is ahead of the completed
	// block it names.
	InterleaveLag = 2
	// carrierMarker is the first byte of the transaction in an order that is
	// the commit of a completed block.
	carrierMarker = 0xfe
	// orderAppVersion is the application version in the header of every order.
	orderAppVersion = 1
)

var (
	genesisAnswerKey = []byte("interleave/genesis")
	errNoOrder       = errors.New("the decided order is not in the block store")
)

func signedBlockKey(height int64) []byte {
	return []byte(fmt.Sprintf("interleave/signed/%020d", height))
}

// InterleavedParts is what interleaving needs besides what a node has anyway.
type InterleavedParts struct {
	// App is the application.
	App abciclient.Client
	// GenDoc is the genesis of the chain that clients know.
	GenDoc *types.GenesisDoc
	// Orders is the block store that State writes. It is only read here.
	Orders sm.BlockStore
	// OrderStates is the state store that State writes. It is only read here.
	OrderStates sm.Store
	// Completed and CompletedStates store the chain that clients see.
	Completed       sm.BlockStore
	CompletedStates sm.Store
	// Records holds what this validator signed, one completed block for each
	// height, and the answer to InitChain.
	Records dbm.DB
	// EventBus gets the events of the completed blocks.
	EventBus *eventbus.EventBus
	// Completions gathers the votes that complete blocks.
	Completions *Completions
	// PrivValidator signs completed blocks. It must not share a last-signed
	// position with the one that signs orders, which is ahead of it.
	PrivValidator types.PrivValidator
}

// InterleaveProgress tells where the two chains are.
type InterleaveProgress struct {
	// Ordered is the last order that was decided.
	Ordered int64
	// Completed is the last block that the application finalized.
	Completed int64
	// MaxLag is the largest difference between the two there was.
	MaxLag int64
	// Overlaps counts the orders that were decided while the application
	// executed an earlier one.
	Overlaps int
	// LeftOut counts the ordered transactions that no completed block has.
	LeftOut int
	// Failure is why no more blocks are completed.
	Failure error
}

// finishedBlock is a completed block, as far as later orders depend on it.
type finishedBlock struct {
	mark     []byte
	carrier  []byte
	response *abci.ResponseProcessProposal
}

// Interleaved is the application as State sees it when it only orders.
// Nothing State asks it waits for the block directly below.
type Interleaved struct {
	abciclient.Client

	parts  InterleavedParts
	logger log.Logger
	exec   *sm.BlockExecutor
	first  *abci.ResponseInitChain
	done   chan struct{}

	// state and order belong to the goroutine that completes blocks.
	state sm.State
	order *types.Block

	mtx       sync.Mutex
	progress  InterleaveProgress
	executing bool
	finished  map[int64]finishedBlock
	changed   notice
}

// OrderGenesis returns the genesis of the chain of orders that belongs to the
// chain of genDoc.
func OrderGenesis(genDoc *types.GenesisDoc) *types.GenesisDoc {
	order := *genDoc
	order.ChainID += types.OrderChainSuffix
	order.AppHash = completedMark(nil)
	return &order
}

// completedMark is what an order has in place of the application's hash: it
// names the completed block the order builds on.
func completedMark(blockID *types.BlockID) []byte {
	hash := sha256.New()
	hash.Write([]byte("completed"))
	if blockID != nil {
		pb := blockID.ToProto()
		bz, err := pb.Marshal()
		if err != nil {
			panic(fmt.Errorf("encode a block ID: %w", err))
		}
		hash.Write(bz)
	}
	return hash.Sum(nil)
}

func carryCommit(commit *types.Commit) []byte {
	bz, err := commit.ToProto().Marshal()
	if err != nil {
		panic(fmt.Errorf("encode a commit: %w", err))
	}
	return append([]byte{carrierMarker}, bz...)
}

func isCarrier(tx []byte) bool { return len(tx) > 0 && tx[0] == carrierMarker }

// carriedCommit returns the commit of a completed block that an order carries,
// nil if it carries none.
func carriedCommit(txs types.Txs) *types.Commit {
	if len(txs) == 0 || !isCarrier(txs[0]) {
		return nil
	}
	var pb tmproto.Commit
	if err := pb.Unmarshal(txs[0][1:]); err != nil {
		return nil
	}
	commit, err := types.CommitFromProto(&pb)
	if err != nil {
		return nil
	}
	return commit
}

// orderedTxs returns the transactions of an order without the commit it
// carries.
func orderedTxs(order *types.Block) types.Txs {
	if len(order.Txs) > 0 && isCarrier(order.Txs[0]) {
		return order.Txs[1:]
	}
	return order.Txs
}

// orderMempool gives the block executor of the completed chain the
// transactions of the order that it executes.
type orderMempool struct {
	emptyMempool
	interleaved *Interleaved
}

func (m orderMempool) ReapMaxBytesMaxGas(_, _, _ int64) (types.Txs, types.WitnessData) {
	return orderedTxs(m.interleaved.order), nil
}

// OpenInterleaved brings the application to the last completed block and
// starts to complete the orders after it, until ctx ends.
func OpenInterleaved(ctx context.Context, logger log.Logger, parts InterleavedParts) (*Interleaved, error) {
	il := &Interleaved{
		Client:   parts.App,
		parts:    parts,
		logger:   logger,
		done:     make(chan struct{}),
		finished: make(map[int64]finishedBlock),
	}
	il.exec = sm.NewBlockExecutor(
		parts.CompletedStates,
		parts.App,
		orderMempool{interleaved: il},
		sm.EmptyEvidencePool{},
		parts.Completed,
		parts.EventBus,
		sm.BlockExecWithLogger(logger),
		sm.BlockExecWithProposalTime(func() time.Time { return il.order.Time }),
	)
	if err := il.synchronize(ctx); err != nil {
		return nil, err
	}
	if err := il.recall(); err != nil {
		return nil, err
	}
	if err := il.loadGenesisAnswer(); err != nil {
		return nil, err
	}
	logger.Info("interleaving", "ordered", il.progress.Ordered, "completed", il.progress.Completed)
	go il.run(ctx)
	return il, nil
}

// synchronize replays completed blocks the application does not have, as an
// ordinary node does when it starts.
func (il *Interleaved) synchronize(ctx context.Context) error {
	parts := il.parts
	state, err := parts.CompletedStates.Load()
	if err != nil {
		return fmt.Errorf("load the state of the completed chain: %w", err)
	}
	if state.IsEmpty() {
		if state, err = sm.MakeGenesisState(parts.GenDoc); err != nil {
			return err
		}
	}
	replayer := NewBlockReplayer(parts.App, parts.CompletedStates, parts.Completed, parts.GenDoc, parts.EventBus,
		NewReplayBlockExecutor(parts.App, parts.CompletedStates, parts.Completed, parts.EventBus),
		ReplayerWithLogger(il.logger))
	if _, err := NewHandshaker(replayer, il.logger, state).Handshake(ctx, parts.App); err != nil {
		return fmt.Errorf("replay the completed chain: %w", err)
	}
	il.state, err = parts.CompletedStates.Load()
	return err
}

// recall loads what later orders, and peers that are behind, need of the last
// completed blocks, and the commits that the open orders carry.
func (il *Interleaved) recall() error {
	parts, last := il.parts, il.state.LastBlockHeight
	parts.Completions.serve(parts.Completed.LoadSeenCommitAt)
	for height := max(parts.Completed.Base(), last-completionsKept+1, 1); height <= last; height++ {
		meta, commit := parts.Completed.LoadBlockMeta(height), parts.Completed.LoadSeenCommitAt(height)
		validators, err := parts.CompletedStates.LoadValidators(height, parts.Completed)
		if err != nil {
			return fmt.Errorf("load the validators of height %d: %w", height, err)
		}
		responses, err := parts.CompletedStates.LoadABCIResponses(height)
		if err != nil {
			return fmt.Errorf("load the responses of height %d: %w", height, err)
		}
		if meta == nil || commit == nil {
			return fmt.Errorf("the completed block %d is not in the store", height)
		}
		parts.Completions.offer(commit)
		parts.Completions.expect(height, validators)
		il.finished[height] = newFinishedBlock(meta.BlockID, commit, responses.ProcessProposal)
	}
	il.progress.Completed = last
	il.progress.Ordered = parts.Orders.Height()
	for height := last + 1; height <= il.progress.Ordered; height++ {
		order := parts.Orders.LoadBlock(height)
		if order == nil {
			return fmt.Errorf("height %d: %w", height, errNoOrder)
		}
		if commit := carriedCommit(order.Txs); commit != nil && commit.Height > last {
			parts.Completions.offer(commit)
		}
	}
	return nil
}

func newFinishedBlock(blockID types.BlockID, commit *types.Commit, response *abci.ResponseProcessProposal) finishedBlock {
	return finishedBlock{mark: completedMark(&blockID), carrier: carryCommit(commit), response: response}
}

// loadGenesisAnswer makes the answer to the InitChain of the orders, or loads
// it: a node may stop before State saves its first order, and the validators
// can have changed in the first completed block by then.
func (il *Interleaved) loadGenesisAnswer() error {
	il.first = &abci.ResponseInitChain{}
	bz, err := il.parts.Records.Get(genesisAnswerKey)
	if err != nil {
		return err
	}
	if len(bz) != 0 {
		return proto.Unmarshal(bz, il.first)
	}
	params := il.state.ConsensusParams.ToProto()
	il.first = &abci.ResponseInitChain{
		ConsensusParams:    &params,
		AppHash:            completedMark(nil),
		ValidatorSetUpdate: types.TM2PB.ValidatorUpdates(il.state.Validators),
		InitialCoreHeight:  il.state.LastCoreChainLockedBlockHeight,
		XGenesisTime:       &abci.ResponseInitChain_GenesisTime{GenesisTime: &il.state.LastBlockTime},
	}
	if bz, err = proto.Marshal(il.first); err != nil {
		return err
	}
	return il.parts.Records.SetSync(genesisAnswerKey, bz)
}

// Progress tells where the two chains are.
func (il *Interleaved) Progress() InterleaveProgress {
	il.mtx.Lock()
	defer il.mtx.Unlock()
	return il.progress
}

// Drain waits until no more blocks are completed, after the context that
// OpenInterleaved got has ended.
func (il *Interleaved) Drain() { <-il.done }

func (il *Interleaved) change(change func()) {
	il.mtx.Lock()
	defer il.mtx.Unlock()
	change()
	il.changed.notify()
}

func (il *Interleaved) run(ctx context.Context) {
	defer close(il.done)
	// The stores panic when they cannot write, as they do when a node stops.
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); !ok || ctx.Err() == nil {
				panic(r)
			} else {
				il.logger.Info("stopped to complete blocks", "error", err)
			}
		}
	}()
	for {
		height := max(il.state.LastBlockHeight+1, il.state.InitialHeight)
		err := il.waitOrdered(ctx, height)
		if err == nil {
			err = il.complete(ctx, height)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			il.logger.Error("cannot complete blocks any more", "height", height, "error", err)
			il.change(func() { il.progress.Failure = fmt.Errorf("complete block %d: %w", height, err) })
			return
		}
	}
}

func (il *Interleaved) waitOrdered(ctx context.Context, height int64) error {
	for {
		il.mtx.Lock()
		ordered, changed := il.progress.Ordered, il.changed.wait()
		il.mtx.Unlock()
		if ordered >= height {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// complete executes the order of height, gets the quorum's commit for the
// block that comes of it, and has the application finalize that.
func (il *Interleaved) complete(ctx context.Context, height int64) error {
	if il.order = il.parts.Orders.LoadBlock(height); il.order == nil {
		return errNoOrder
	}
	il.change(func() { il.executing = true })
	block, parts, changes, err := il.build(ctx, height)
	il.change(func() { il.executing = false })
	if err != nil {
		return err
	}

	blockID := block.BlockID(parts)
	il.parts.Completions.expect(height, il.state.Validators.Copy())
	if err := il.vote(ctx, blockID); err != nil {
		return err
	}
	commit, err := il.parts.Completions.wait(ctx, height)
	if err != nil {
		return err
	}
	if !commit.BlockID.Equals(blockID) {
		// The application finalized nothing, so the order can be executed again.
		return fmt.Errorf("the quorum completed %v, this node %v", commit.BlockID, blockID)
	}
	if err := sm.VerifyCommitExtensions(ctx, il.exec, commit); err != nil {
		return err
	}
	il.parts.Completed.SaveBlock(block, parts, commit)
	state, _, err := il.exec.FinalizeBlock(ctx, il.state, changes, blockID, block, commit, types.VerifiedCommit{})
	if err != nil {
		return err
	}
	il.state = state

	response := changes.Params.ToProcessProposal()
	il.logger.Info("completed a block", "height", height, "hash", block.Hash(), "txs", len(block.Txs))
	il.change(func() {
		il.finished[height] = newFinishedBlock(blockID, commit, response)
		delete(il.finished, height-completionsKept)
		il.progress.Completed = height
		il.progress.LeftOut += max(len(orderedTxs(il.order))-len(block.Txs), 0)
	})
	return nil
}

// build executes the order as the proposer of an ordinary chain executes the
// block it makes, and then as the other validators do. Every node gets the
// same block.
func (il *Interleaved) build(ctx context.Context, height int64) (*types.Block, *types.PartSet, sm.CurrentRoundState, error) {
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	if height > il.state.InitialHeight {
		if lastCommit = il.parts.Completed.LoadSeenCommitAt(height - 1); lastCommit == nil {
			return nil, nil, sm.CurrentRoundState{}, errors.New("the last completed block has no commit")
		}
	}
	block, _, _, err := il.exec.CreateProposalBlock(ctx, height, completionRound, il.state, lastCommit,
		il.order.ProposerProTxHash, il.order.ProposedAppVersion)
	if err != nil {
		return nil, nil, sm.CurrentRoundState{}, err
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	if err != nil {
		return nil, nil, sm.CurrentRoundState{}, err
	}
	changes, err := il.exec.ProcessProposal(ctx, block, sm.BlockWitnesses{}, completionRound, il.state, true, types.VerifiedCommit{})
	if err != nil {
		return nil, nil, sm.CurrentRoundState{}, fmt.Errorf("the application's own block is not good: %w", err)
	}
	return block, parts, changes, nil
}

// vote signs the completed block as an ordinary precommit, if this node is a
// validator. The others can do without a vote that is not made.
func (il *Interleaved) vote(ctx context.Context, blockID types.BlockID) error {
	pv := il.parts.PrivValidator
	if pv == nil {
		return nil
	}
	proTxHash, err := pv.GetProTxHash(ctx)
	if err != nil {
		return err
	}
	validators := il.state.Validators
	index, validator := validators.GetByProTxHash(proTxHash)
	if validator == nil {
		return nil
	}
	vote := &types.Vote{
		Type:               tmproto.PrecommitType,
		Height:             max(il.state.LastBlockHeight+1, il.state.InitialHeight),
		Round:              completionRound,
		BlockID:            blockID,
		ValidatorProTxHash: proTxHash,
		ValidatorIndex:     index,
	}
	il.exec.ExtendVote(ctx, vote)
	if ok, err := il.record(vote.Height, blockID); err != nil {
		return err
	} else if !ok {
		il.logger.Error("this validator signed another completed block before", "height", vote.Height, "block", blockID)
		return nil
	}
	pb := vote.ToProto()
	if err := pv.SignVote(ctx, il.state.ChainID, validators.QuorumType, validators.QuorumHash, pb, il.logger); err != nil {
		il.logger.Error("cannot sign a completed block", "height", vote.Height, "error", err)
		return nil
	}
	if err := vote.PopulateSignsFromProto(pb); err != nil {
		return err
	}
	il.parts.Completions.addOwn(vote)
	return nil
}

// record writes down that this validator signs blockID, before it does. It
// returns false if it signed another block at height.
func (il *Interleaved) record(height int64, blockID types.BlockID) (bool, error) {
	key, value := signedBlockKey(height), []byte(blockID.Key())
	known, err := il.parts.Records.Get(key)
	if err != nil {
		return false, err
	}
	if len(known) != 0 {
		return bytes.Equal(known, value), nil
	}
	return true, il.parts.Records.SetSync(key, value)
}

// WaitReady waits until this node has the completed block that the next order
// names. State must not start before that, and peers must be reachable by then:
// State replays its WAL while it starts, that may ask for a proposal, and the
// votes that the block lacks come from peers.
func (il *Interleaved) WaitReady(ctx context.Context) error {
	state, err := il.parts.OrderStates.Load()
	if err != nil {
		return err
	}
	_, err = il.base(ctx, max(state.LastBlockHeight+1, il.parts.GenDoc.InitialHeight))
	return err
}

// base returns the completed block that the order of height names, nil for the
// first orders. It waits for it: the order carries its commit, so what is
// missing is this node's own execution. If that failed, the node stands still,
// and Progress tells why.
func (il *Interleaved) base(ctx context.Context, height int64) (*finishedBlock, error) {
	below := height - InterleaveLag
	if below < il.parts.GenDoc.InitialHeight {
		return nil, nil
	}
	for {
		il.mtx.Lock()
		finished, ok := il.finished[below]
		changed := il.changed.wait()
		il.mtx.Unlock()
		if ok {
			return &finished, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func orderAnswer(base *finishedBlock, txs int) *abci.ResponseProcessProposal {
	answer := &abci.ResponseProcessProposal{
		Status:    abci.ResponseProcessProposal_ACCEPT,
		AppHash:   completedMark(nil),
		TxResults: make([]*abci.ExecTxResult, txs),
	}
	for i := range answer.TxResults {
		answer.TxResults[i] = &abci.ExecTxResult{}
	}
	if base != nil {
		answer.AppHash = base.mark
		answer.ConsensusParamUpdates = base.response.ConsensusParamUpdates
		answer.ValidatorSetUpdate = base.response.ValidatorSetUpdate
	}
	return answer
}

// previousTxs returns the transactions of the order below height.
func (il *Interleaved) previousTxs(height int64) map[types.TxKey]struct{} {
	known := make(map[types.TxKey]struct{})
	if order := il.parts.Orders.LoadBlock(height - 1); order != nil {
		for _, tx := range orderedTxs(order) {
			known[tx.Key()] = struct{}{}
		}
	}
	return known
}

// orderFault tells why an order is not good, by what needs no application: it
// holds the commit of the block it names, and nothing that the order before it
// has.
func (il *Interleaved) orderFault(height int64, txs types.Txs, base *finishedBlock) string {
	own := txs
	if base != nil {
		if len(txs) == 0 || !bytes.Equal(txs[0], base.carrier) {
			return "it holds another commit"
		}
		own = txs[1:]
	}
	known := il.previousTxs(height)
	for _, tx := range own {
		if isCarrier(tx) {
			return "it holds a commit it should not"
		}
		if _, ok := known[tx.Key()]; ok {
			return "it repeats a transaction"
		}
	}
	return ""
}

// Info returns where the orders are.
func (il *Interleaved) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	state, err := il.parts.OrderStates.Load()
	if err != nil {
		return nil, err
	}
	return &abci.ResponseInfo{
		LastBlockHeight:  state.LastBlockHeight,
		LastBlockAppHash: state.LastAppHash,
		AppVersion:       orderAppVersion,
	}, nil
}

// InitChain starts the chain of orders.
func (il *Interleaved) InitChain(context.Context, *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	return il.first, nil
}

// PrepareProposal makes an order. It executes nothing.
func (il *Interleaved) PrepareProposal(ctx context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	base, err := il.base(ctx, req.Height)
	if err != nil {
		return nil, err
	}
	records := make([]*abci.TxRecord, 0, len(req.Txs)+1)
	room, included := req.MaxTxBytes, 0
	if base != nil {
		records = append(records, &abci.TxRecord{Action: abci.TxRecord_ADDED, Tx: base.carrier})
		room -= int64(len(base.carrier))
		included++
	}
	known := il.previousTxs(req.Height)
	for _, tx := range req.Txs {
		action := abci.TxRecord_UNMODIFIED
		if _, repeated := known[types.Tx(tx).Key()]; repeated || isCarrier(tx) {
			action = abci.TxRecord_REMOVED
		} else if int64(len(tx)) > room {
			action = abci.TxRecord_DELAYED
		} else {
			room -= int64(len(tx))
			included++
		}
		records = append(records, &abci.TxRecord{Action: action, Tx: tx})
	}
	answer := orderAnswer(base, included)
	return &abci.ResponsePrepareProposal{
		TxRecords:             records,
		AppHash:               answer.AppHash,
		TxResults:             answer.TxResults,
		ConsensusParamUpdates: answer.ConsensusParamUpdates,
		ValidatorSetUpdate:    answer.ValidatorSetUpdate,
		AppVersion:            orderAppVersion,
	}, nil
}

// ProcessProposal checks an order. It executes nothing.
func (il *Interleaved) ProcessProposal(ctx context.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	txs := types.NewTxs(req.Txs)
	if commit := carriedCommit(txs); commit != nil && commit.Height == req.Height-InterleaveLag {
		il.parts.Completions.offer(commit)
	}
	base, err := il.base(ctx, req.Height)
	if ctx.Err() != nil {
		// Consensus panics with the text of an error of ProcessProposal, which
		// would end the process. It takes a panic with an error for a shutdown.
		panic(ctx.Err())
	}
	if err != nil {
		return nil, err
	}
	answer := orderAnswer(base, len(txs))
	if fault := il.orderFault(req.Height, txs, base); fault != "" {
		il.logger.Error("refusing an order", "height", req.Height, "fault", fault)
		answer.Status = abci.ResponseProcessProposal_REJECT
	}
	return answer, nil
}

// ExtendVote adds nothing to a vote on an order.
func (il *Interleaved) ExtendVote(context.Context, *abci.RequestExtendVote) (*abci.ResponseExtendVote, error) {
	return &abci.ResponseExtendVote{}, nil
}

// VerifyVoteExtension refuses anything that ExtendVote does not add.
func (il *Interleaved) VerifyVoteExtension(_ context.Context, req *abci.RequestVerifyVoteExtension) (*abci.ResponseVerifyVoteExtension, error) {
	status := abci.ResponseVerifyVoteExtension_ACCEPT
	if len(req.VoteExtensions) != 0 {
		status = abci.ResponseVerifyVoteExtension_REJECT
	}
	return &abci.ResponseVerifyVoteExtension{Status: status}, nil
}

// FinalizeBlock lets the goroutine that completes blocks know that an order is
// decided. The order is on disk already.
func (il *Interleaved) FinalizeBlock(_ context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	il.change(func() {
		if il.executing {
			il.progress.Overlaps++
		}
		il.progress.Ordered = max(il.progress.Ordered, req.Height)
		il.progress.MaxLag = max(il.progress.MaxLag, il.progress.Ordered-il.progress.Completed)
	})
	return &abci.ResponseFinalizeBlock{}, nil
}
