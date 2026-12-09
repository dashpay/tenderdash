//go:generate ../../scripts/mockery_generate.sh Executor

package state

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"time"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/libs/log"
	tmstate "github.com/dashpay/tenderdash/proto/tendermint/state"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

//-----------------------------------------------------------------------------
// BlockExecutor handles block execution and state updates.
// It exposes ApplyBlock(), which validates & executes the block, updates state w/ ABCI responses,
// then commits and updates the mempool atomically, then saves state.

type VoteExtender interface {
	ExtendVote(ctx context.Context, vote *types.Vote)
}

type Executor interface {
	VoteExtender
	// CreateProposalBlock returns the block to propose, the part set of its
	// witness sidecar, nil when it has none, and the application's result.
	CreateProposalBlock(
		ctx context.Context,
		height int64,
		round int32,
		state State,
		commit *types.Commit,
		proposerProTxHash []byte,
		proposedAppVersion uint64,
	) (*types.Block, *types.PartSet, CurrentRoundState, error)

	ProcessProposal(
		ctx context.Context,
		block *types.Block,
		witnesses BlockWitnesses,
		round int32,
		state State,
		verify bool,
		lastCommit types.VerifiedCommit,
	) (CurrentRoundState, error)

	// ValidateBlock, ValidateBlockWithRoundState, FinalizeBlock, ApplyBlock and
	// ProcessProposal (used only when verify is set) take lastCommit,
	// block.LastCommit with the proof of its verification if
	// the caller holds one. The proof spares the threshold verification only
	// when it covers exactly the verification the block's validation would run;
	// anything else, including a VerifiedCommit without proof, is verified in
	// full. block.LastCommit is always what is verified: the commit lastCommit
	// holds is never read in its place.
	ValidateBlock(ctx context.Context, state State, block *types.Block, lastCommit types.VerifiedCommit) error

	// VerifyCommit checks that commit is state.Validators' commit for the block
	// blockID at height. On success it returns commit with the proof of that
	// verification, which the caller can offer back as lastCommit when commit
	// reappears as the next block's LastCommit.
	VerifyCommit(
		state State,
		blockID types.BlockID,
		height int64,
		commit *types.Commit,
	) (types.VerifiedCommit, error)

	ValidateBlockWithRoundState(
		ctx context.Context,
		state State,
		uncommittedState CurrentRoundState,
		block *types.Block,
		lastCommit types.VerifiedCommit,
	) error

	// FinalizeBlock commits the block to the application and returns the new
	// state together with the application's ResponseFinalizeBlock, whose hints
	// that are not part of the state (propose_next_block_immediately) the
	// consensus engine acts on.
	FinalizeBlock(
		ctx context.Context,
		state State,
		uncommittedState CurrentRoundState,
		blockID types.BlockID,
		block *types.Block,
		commit *types.Commit,
		lastCommit types.VerifiedCommit,
	) (State, *abci.ResponseFinalizeBlock, error)

	ApplyBlock(
		ctx context.Context,
		state State,
		blockID types.BlockID,
		block *types.Block,
		commit *types.Commit,
		lastCommit types.VerifiedCommit,
	) (State, error)

	// VerifyVoteExtension asks the application to verify vote extensions: those
	// of one validator's precommit when vote.ValidatorProTxHash is set, or a
	// commit's threshold-recovered vector, after ProcessProposal of its block,
	// when it is empty. It returns ErrVoteExtensionRejected on REJECT and
	// panics if the ABCI call itself fails.
	VerifyVoteExtension(ctx context.Context, vote *types.Vote) error
}

// BlockExecutor provides the context and accessories for properly executing a block.
type BlockExecutor struct {
	// save state, validators, consensus params, abci responses here
	store Store

	// use blockstore for the pruning functions.
	blockStore BlockStore

	// execute the app against this
	appClient abciclient.Client

	// events
	eventPublisher types.BlockEventPublisher

	// manage the mempool lock during commit
	// and update both with block results after commit.
	mempool mempool.Mempool
	evpool  EvidencePool

	logger  log.Logger
	metrics *Metrics

	appHashSize int

	// cache the verification results over a single height
	cache map[string]struct{}

	// detect non-deterministic prepare proposal responses
	lastRequestPrepareProposalHash  []byte
	lastResponsePrepareProposalHash []byte

	// sidecarPruning lets the executor delete sidecars outside the effective
	// window, which sidecarRetention widens by a number of the latest blocks.
	sidecarPruning   bool
	sidecarRetention int64
}

// BlockExecWithLogger is an option function to set a logger to BlockExecutor
func BlockExecWithLogger(logger log.Logger) func(e *BlockExecutor) {
	return func(e *BlockExecutor) {
		e.logger = logger
	}
}

// BockExecWithMetrics is an option function to set a metrics to BlockExecutor
func BockExecWithMetrics(metrics *Metrics) func(e *BlockExecutor) {
	return func(e *BlockExecutor) {
		e.metrics = metrics
	}
}

// BlockExecWithAppClient sets application client to BlockExecutor
func BlockExecWithAppClient(appClient abciclient.Client) func(e *BlockExecutor) {
	return func(e *BlockExecutor) {
		e.appClient = appClient
	}
}

// BlockExecWithSidecarPruning turns sidecar pruning on: after each block the
// executor deletes the sidecars below its effective window, the retention
// window widened to at least the latest retention blocks.
func BlockExecWithSidecarPruning(retention int64) func(e *BlockExecutor) {
	return func(e *BlockExecutor) {
		e.sidecarPruning = true
		e.sidecarRetention = retention
	}
}

// NewBlockExecutor returns a new BlockExecutor with the passed-in EventBus.
func NewBlockExecutor(
	stateStore Store,
	appClient abciclient.Client,
	pool mempool.Mempool,
	evpool EvidencePool,
	blockStore BlockStore,
	eventBus *eventbus.EventBus,
	opts ...func(e *BlockExecutor),
) *BlockExecutor {
	blockExec := &BlockExecutor{
		eventPublisher: eventBus,
		store:          stateStore,
		appClient:      appClient,
		mempool:        pool,
		evpool:         evpool,
		blockStore:     blockStore,
		cache:          make(map[string]struct{}),
		logger:         log.NewNopLogger(),
		metrics:        NopMetrics(),
		appHashSize:    crypto.DefaultAppHashSize,
	}
	for _, opt := range opts {
		opt(blockExec)
	}
	return blockExec
}

// Copy returns a new instance of BlockExecutor and applies option functions.
func (blockExec *BlockExecutor) Copy(opts ...func(e *BlockExecutor)) *BlockExecutor {
	copied := &BlockExecutor{
		eventPublisher: blockExec.eventPublisher,
		store:          blockExec.store,
		appClient:      blockExec.appClient,
		mempool:        blockExec.mempool,
		evpool:         blockExec.evpool,
		blockStore:     blockExec.blockStore,
		cache:          blockExec.cache,
		logger:         blockExec.logger,
		metrics:        blockExec.metrics,
		appHashSize:    blockExec.appHashSize,

		sidecarPruning:   blockExec.sidecarPruning,
		sidecarRetention: blockExec.sidecarRetention,
	}
	for _, opt := range opts {
		opt(copied)
	}
	return copied
}

// SidecarPruning reports whether the executor prunes sidecars, and the number
// of the latest blocks whose sidecars it keeps beyond the retention window.
func (blockExec *BlockExecutor) SidecarPruning() (enabled bool, retention int64) {
	return blockExec.sidecarPruning, blockExec.sidecarRetention
}

func (blockExec *BlockExecutor) Store() Store {
	return blockExec.store
}

// CreateProposalBlock calls state.MakeBlock with evidence from the evpool
// and txs from the mempool. The max bytes must be big enough to fit the commit.
// Up to 1/10th of the block space is allocated for maximum sized evidence.
// The rest is given to txs, up to the max gas. Their witnesses get
// Block.MaxWitnessBytes; the proposer builds the sidecar from the witnesses
// that PrepareProposal returns and returns its part set.
//
// Contract: application will not return more bytes than are sent over the wire.
func (blockExec *BlockExecutor) CreateProposalBlock(
	ctx context.Context,
	height int64,
	round int32,
	state State,
	commit *types.Commit,
	proposerProTxHash []byte,
	proposedAppVersion uint64,
) (*types.Block, *types.PartSet, CurrentRoundState, error) {
	params := state.ConsensusParams
	maxBytes := params.Block.MaxBytes
	maxGas := params.Block.MaxGas

	evidence, evSize := blockExec.evpool.PendingEvidence(params.Evidence.MaxBytes)

	// Fetch a limited amount of valid txs
	maxDataBytes, err := types.MaxDataBytes(maxBytes, commit, evSize, params.Block.MaxWitnessBytes)
	if err != nil {
		return nil, nil, CurrentRoundState{}, fmt.Errorf("create proposal block: %w", err)
	}
	var maxWitnessBytes int64
	if params.WitnessesAllowed() {
		maxWitnessBytes = params.Block.MaxWitnessBytes
	}

	txs, witnesses := blockExec.mempool.ReapMaxBytesMaxGas(maxDataBytes, maxGas, maxWitnessBytes)
	numRequestedTxs := txs.Len()
	block := state.MakeBlock(height, txs, commit, evidence, proposerProTxHash, proposedAppVersion)

	localLastCommit := buildLastCommitInfo(block, state.InitialHeight)
	version := block.Version.ToProto()
	version.App = state.lastCommittedAppVersion()
	request := abci.RequestPrepareProposal{
		MaxTxBytes:         maxDataBytes,
		Txs:                block.Txs.ToSliceOfBytes(),
		LocalLastCommit:    localLastCommit,
		Misbehavior:        block.Evidence.ToABCI(),
		Height:             block.Height,
		Round:              round,
		Time:               block.Time,
		NextValidatorsHash: block.NextValidatorsHash,

		// Dash's fields
		CoreChainLockedHeight: state.LastCoreChainLockedBlockHeight,
		ProposerProTxHash:     block.ProposerProTxHash,
		ProposedAppVersion:    block.ProposedAppVersion,
		Version:               &version,
		QuorumHash:            state.Validators.QuorumHash,
		Witnesses:             witnesses,
		MaxWitnessBytes:       maxWitnessBytes,
	}
	start := time.Now()
	response, err := blockExec.appClient.PrepareProposal(ctx, &request)
	if err != nil {
		// The App MUST ensure that only valid (and hence 'processable') transactions
		// enter the mempool. Hence, at this point, we can't have any non-processable
		// transaction causing an error.
		//
		// Also, the App can simply skip any transaction that could cause any kind of trouble.
		// Either way, we cannot recover in a meaningful way, unless we skip proposing
		// this block, repair what caused the error and try again. Hence, we return an
		// error for now (the production code calling this function is expected to panic).
		return nil, nil, CurrentRoundState{}, err
	}

	// ensure that the proposal response is deterministic
	reqHash, respHash := deterministicPrepareProposalHashes(&request, response)
	blockExec.logger.Debug("PrepareProposal executed",
		"request_hash", hex.EncodeToString(reqHash),
		"response_hash", hex.EncodeToString(respHash),
		"height", height,
		"round", round,
		"requested_txs", numRequestedTxs,
		"took", time.Since(start).String(),
	)
	if bytes.Equal(blockExec.lastRequestPrepareProposalHash, reqHash) &&
		!bytes.Equal(blockExec.lastResponsePrepareProposalHash, respHash) {
		// we don't panic here, as we don't want to break this node and
		// remove it from voting quorum
		blockExec.logger.Error("PrepareProposal response is non-deterministic",
			"request_hash", hex.EncodeToString(reqHash),
			"response_hash", hex.EncodeToString(respHash),
		)
	}

	if err := response.Validate(); err != nil {
		return nil, nil, CurrentRoundState{}, fmt.Errorf("PrepareProposal responded with invalid response: %w", err)
	}

	txrSet := types.NewTxRecordSet(response.TxRecords)

	if err := txrSet.Validate(maxDataBytes, block.Txs); err != nil {
		return nil, nil, CurrentRoundState{}, err
	}

	for _, rtx := range txrSet.RemovedTxs() {
		if err := blockExec.mempool.RemoveTxByKey(rtx.Key()); err != nil {
			blockExec.logger.Debug("error removing transaction from the mempool", "error", err, "tx hash", rtx.Hash())
		}
	}
	itxs := txrSet.IncludedTxs()

	if err := validateExecTxResults(response.TxResults, itxs); err != nil {
		return nil, nil, CurrentRoundState{}, fmt.Errorf("invalid tx results: %w", err)
	}

	witnessParts, err := makeWitnessParts(itxs, txrSet.IncludedWitnesses(), params)
	if err != nil {
		return nil, nil, CurrentRoundState{}, fmt.Errorf("PrepareProposal responded with invalid witnesses: %w", err)
	}

	block.SetTxs(itxs)
	if witnessParts != nil {
		header := witnessParts.Header()
		block.WitnessPartSetHeader = &header
	}

	block.Version.App = response.GetAppVersion()

	rp, err := RoundParamsFromPrepareProposal(response, round)
	if err != nil {
		return nil, nil, CurrentRoundState{}, err
	}
	// update some round state data
	stateChanges, err := state.NewStateChangeset(ctx, rp)
	if err != nil {
		return nil, nil, CurrentRoundState{}, err
	}
	err = stateChanges.UpdateBlock(block)
	if err != nil {
		return nil, nil, CurrentRoundState{}, err
	}
	// The response's limit sums raw transaction lengths, not the block's encoding.
	if params.Version.SegregatedWitnessEnabled() {
		pb, err := block.ToProto()
		if err != nil {
			return nil, nil, CurrentRoundState{}, fmt.Errorf("encode proposal block: %w", err)
		}
		if size := int64(pb.Size()); size > maxBytes {
			return nil, nil, CurrentRoundState{}, fmt.Errorf("proposal block of %d bytes exceeds the maximum %d", size, maxBytes)
		}
	}

	return block, witnessParts, stateChanges, nil
}

func deterministicPrepareProposalHashes(request *abci.RequestPrepareProposal, response *abci.ResponsePrepareProposal) (requestHash, responseHash []byte) {
	deterministicReq := *request
	deterministicReq.Round = 0

	reqBytes, err := deterministicReq.Marshal()
	if err != nil {
		// should never happen, as we just marshaled it before sending
		panic("failed to marshal RequestPrepareProposal: " + err.Error())
	}
	respBytes, err := response.Marshal()
	if err != nil {
		// should never happen, as we just marshaled it before sending
		panic("failed to marshal ResponsePrepareProposal: " + err.Error())
	}
	return crypto.Checksum(reqBytes), crypto.Checksum(respBytes)
}

// ProcessProposal sends the proposal to ABCI App and verifies the response.
// With verify, the block is validated against state before the app sees it,
// and against the app's response afterwards; a failure returns ErrInvalidBlock.
// A status other than ACCEPT or REJECT, a response failing its own validation
// (e.g. an app hash of the wrong size), tx results not matching the
// transactions or an invalid consensus-parameter or validator-set update return
// an error wrapping ErrMalformedResponse. witnesses is the block's sidecar (see
// BlockWitnesses); an invalid sidecar returns ErrInvalidBlock.
func (blockExec *BlockExecutor) ProcessProposal(
	ctx context.Context,
	block *types.Block,
	witnesses BlockWitnesses,
	round int32,
	state State,
	verify bool,
	lastCommit types.VerifiedCommit,
) (CurrentRoundState, error) {
	stages := blockExec.metrics.startStages()
	// The app may fail, rather than reject, on a block that does not continue
	// state, and consensus treats such a failure as fatal.
	if verify {
		if err := blockExec.ValidateBlock(ctx, state, block, lastCommit); err != nil {
			return CurrentRoundState{}, ErrInvalidBlock{fmt.Errorf("validate block before ProcessProposal: %w", err)}
		}
		stages.done("process_proposal_prevalidate")
	}
	witnessFields, err := proposalWitnesses(block, witnesses, state.ConsensusParams)
	if err != nil {
		return CurrentRoundState{}, err
	}
	version := block.Version.ToProto()
	resp, err := blockExec.appClient.ProcessProposal(ctx, &abci.RequestProcessProposal{
		Hash:               block.Header.Hash(),
		Height:             block.Header.Height,
		Round:              round,
		Time:               block.Header.Time,
		Txs:                block.Data.Txs.ToSliceOfBytes(),
		ProposedLastCommit: buildLastCommitInfo(block, state.InitialHeight),
		Misbehavior:        block.Evidence.ToABCI(),
		NextValidatorsHash: block.NextValidatorsHash,

		// Dash's fields
		ProposerProTxHash:     block.ProposerProTxHash,
		CoreChainLockedHeight: block.CoreChainLockedHeight,
		CoreChainLockUpdate:   block.CoreChainLock.ToProto(),
		ProposedAppVersion:    block.ProposedAppVersion,
		Version:               &version,
		QuorumHash:            state.Validators.QuorumHash,
		Witnesses:             witnessFields.witnesses,
		WitnessesOmitted:      witnessFields.omitted,
		WitnessPartSetHeader:  witnessFields.header,
	})
	if err != nil {
		return CurrentRoundState{}, fmt.Errorf("ProcessProposal abci method: %w", err)
	}
	if resp.Status != abci.ResponseProcessProposal_ACCEPT && resp.Status != abci.ResponseProcessProposal_REJECT {
		return CurrentRoundState{}, fmt.Errorf("%w: ProcessProposal responded with status %s",
			ErrMalformedResponse, resp.Status.String())
	}
	if !resp.IsAccepted() {
		return CurrentRoundState{}, ErrBlockRejected
	}
	if err := resp.Validate(); err != nil {
		return CurrentRoundState{}, fmt.Errorf("%w: ProcessProposal responded with invalid response: %w",
			ErrMalformedResponse, err)
	}
	if err := validateExecTxResults(resp.TxResults, block.Data.Txs); err != nil {
		return CurrentRoundState{}, fmt.Errorf("%w: invalid tx results: %w", ErrMalformedResponse, err)
	}

	stages.done("process_proposal_abci")

	rp := RoundParamsFromProcessProposal(resp, block.CoreChainLock, round)

	// update some round state data
	stateChanges, err := state.NewStateChangeset(ctx, rp)
	if err != nil {
		return stateChanges, fmt.Errorf("%w: invalid state changes: %w", ErrMalformedResponse, err)
	}
	stateChanges.WitnessesOmitted = witnessFields.omitted
	// we force the abci app to return only 32 byte app hashes (set to 20 temporarily)
	if resp.AppHash != nil && len(resp.AppHash) != blockExec.appHashSize {
		blockExec.logger.Error(
			"Client returned invalid app hash size", "bytesLength", len(resp.AppHash),
		)
		return stateChanges, fmt.Errorf("%w: invalid App Hash size", ErrMalformedResponse)
	}

	stages.done("process_proposal_changeset")

	if verify {
		// Here we check if the ProcessProposal response matches
		// block received from proposer, eg. if `uncommittedState`
		// fields are the same as `block` fields
		err = blockExec.ValidateBlockWithRoundState(ctx, state, stateChanges, block, lastCommit)
		if err != nil {
			return stateChanges, ErrInvalidBlock{err}
		}
		stages.done("process_proposal_validate")
	}

	return stateChanges, nil
}

// ValidateBlock validates the given block against the given state.
// If the block is invalid, it returns an error.
// Validation does not mutate state, but does require historical information from the stateDB,
// ie. to verify evidence from a validator at an old height.
func (blockExec *BlockExecutor) ValidateBlock(
	ctx context.Context,
	state State,
	block *types.Block,
	lastCommit types.VerifiedCommit,
) error {
	key, err := validationCacheKey(block)
	if err != nil {
		return err
	}
	// The key does not cover state, so a hit counts only for a block that still
	// continues state.
	if _, ok := blockExec.cache[key]; ok && validateBlockPosition(state, block) == nil {
		return nil
	}

	err = validateBlock(state, block, lastCommit, blockExec.metrics)
	if err != nil {
		return err
	}

	err = blockExec.evpool.CheckEvidence(ctx, block.Evidence)
	if err != nil {
		return err
	}

	blockExec.cache[key] = struct{}{}
	return nil
}

// validationCacheKey identifies the block content ValidateBlock checks: the
// block hash, which covers the data and evidence, and in full the header, the
// last commit, the chain lock and the witness part set header, which the hash
// covers only in part or not at all.
func validationCacheKey(block *types.Block) (string, error) {
	hash := block.Hash() // fills the header's data, evidence and commit hashes
	pb := tmproto.Block{
		Header:        *block.Header.ToProto(),
		LastCommit:    block.LastCommit.ToProto(),
		CoreChainLock: block.CoreChainLock.ToProto(),
	}
	if block.WitnessPartSetHeader != nil {
		psh := block.WitnessPartSetHeader.ToProto()
		pb.WitnessPartSetHeader = &psh
	}
	uncovered, err := pb.Marshal()
	if err != nil {
		return "", fmt.Errorf("encode block for validation cache: %w", err)
	}
	return hash.String() + hex.EncodeToString(crypto.Checksum(uncovered)), nil
}

// VerifyCommit verifies commit against state.Validators as the commit for the
// block blockID at height. On success it returns commit with the proof of that
// verification, which the caller offers back as lastCommit when the same commit
// comes back one height later as the next block's LastCommit.
func (blockExec *BlockExecutor) VerifyCommit(
	state State,
	blockID types.BlockID,
	height int64,
	commit *types.Commit,
) (types.VerifiedCommit, error) {
	return types.VerifyCommitSignatures(state.Validators, state.ChainID, blockID, height, commit, nil)
}

func (blockExec *BlockExecutor) ValidateBlockWithRoundState(
	ctx context.Context,
	state State,
	uncommittedState CurrentRoundState,
	block *types.Block,
	lastCommit types.VerifiedCommit,
) error {
	err := blockExec.ValidateBlock(ctx, state, block, lastCommit)
	if err != nil {
		return err
	}

	if err := validateResultHashes(uncommittedState, block); err != nil {
		return err
	}

	// ValidateBlock above normally verifies block.LastCommit, but a hit on its
	// cache re-checks only the block's position against state, not whether
	// LastCommit verifies against it. That is why this second verification
	// exists. lastCommit's proof is safe to skip on instead: it names
	// the verified data itself, not a block hash.
	if block.Height > state.InitialHeight {
		if err := verifyLastCommit(state, block, lastCommit, blockExec.metrics); err != nil {
			return err
		}
	}
	return validateNextHashes(uncommittedState, block)
}

// ValidateHeaderWithRoundState checks the fields of block's header that
// uncommittedState, the result of its ProcessProposal, determines: the app
// hash, the results hash, the next validators hash and the next consensus
// params hash.
func ValidateHeaderWithRoundState(uncommittedState CurrentRoundState, block *types.Block) error {
	if err := validateResultHashes(uncommittedState, block); err != nil {
		return err
	}
	return validateNextHashes(uncommittedState, block)
}

func validateResultHashes(uncommittedState CurrentRoundState, block *types.Block) error {
	if uncommittedState.AppHash != nil && !bytes.Equal(block.AppHash, uncommittedState.AppHash) {
		return fmt.Errorf(
			"wrong Block.Header.AppHash of the block at height %d, checked against the round state for height %d. Expected %X, got %X",
			block.Height,
			uncommittedState.GetHeight(),
			uncommittedState.AppHash,
			block.AppHash,
		)
	}
	if uncommittedState.ResultsHash != nil && !bytes.Equal(block.ResultsHash, uncommittedState.ResultsHash) {
		return fmt.Errorf("wrong Block.Header.ResultsHash.  Expected %X, got %X",
			uncommittedState.ResultsHash,
			block.ResultsHash,
		)
	}
	return nil
}

func validateNextHashes(uncommittedState CurrentRoundState, block *types.Block) error {
	if !bytes.Equal(block.NextValidatorsHash, uncommittedState.NextValidators.Hash()) {
		return fmt.Errorf("wrong Block.Header.NextValidatorsHash. Expected %X, got %v",
			uncommittedState.NextValidators.Hash(),
			block.NextValidatorsHash,
		)
	}
	nextConsensusHash, err := uncommittedState.NextConsensusParams.Hash()
	if err != nil {
		return fmt.Errorf("next consensus params hash: %w", err)
	}
	if !block.NextConsensusHash.Equal(nextConsensusHash) {
		return fmt.Errorf(
			"wrong Block.Header.NextConsensusHash. Expected %X, got %X",
			nextConsensusHash, block.NextConsensusHash,
		)
	}
	return nil
}

// FinalizeBlock validates the block against the state, fires the relevant events,
// calls FinalizeBlock ABCI endpoint, and saves the new state and responses.
// It returns the new state.
//
// It takes a blockID to avoid recomputing the parts hash.
//
// CONTRACT: The block was already delivered to the ABCI app using either PrepareProposal or ProcessProposal,
// and uncommittedState is the result of the latest such call, for commit.Round. The application must have
// accepted commit's extension vector through VerifyCommitExtensions; FinalizeBlock does not check it.
// See also ApplyBlock() to deliver proposal and finalize it in one step.

func (blockExec *BlockExecutor) FinalizeBlock(
	ctx context.Context,
	state State,
	uncommittedState CurrentRoundState,
	blockID types.BlockID,
	block *types.Block,
	commit *types.Commit,
	lastCommit types.VerifiedCommit,
) (State, *abci.ResponseFinalizeBlock, error) {
	// This is the only ValidateBlockWithRoundState on the ApplyBlock path, so it
	// must not be removed: ApplyBlock deliberately calls ProcessProposal with
	// verify=false and relies on this call instead. The consensus path validates
	// separately before calling in, via blockExecutor.mustValidate.
	//
	// It is not a gate on the block reaching the application or the stores. By
	// the time block sync gets here the block has already been delivered to the
	// app by ProcessProposal and written by blockApplier.Apply; what this guards
	// is the state and ABCI responses written below.
	stages := blockExec.metrics.startStages()
	if err := blockExec.ValidateBlockWithRoundState(ctx, state, uncommittedState, block, lastCommit); err != nil {
		return state, nil, ErrInvalidBlock{err}
	}
	stages.done("finalize_validate")

	// Save ResponseProcessProposal before FinalizeBlock to be able to recover when app state is ahead of tenderdash state
	// (eg. when tenderdash fails just after receiving ResponseFinalizeBlock).
	abciResponses := tmstate.ABCIResponses{
		ProcessProposal: uncommittedState.Params.ToProcessProposal(),
	}
	if err := blockExec.store.SaveABCIResponses(block.Height, abciResponses); err != nil {
		return state, nil, err
	}
	stages.done("finalize_save_abci_responses")

	startTime := time.Now().UnixNano()
	fbResp, err := execBlockWithoutState(ctx, blockExec.appClient, block, commit, state.ConsensusParams, blockExec.logger)
	if err != nil {
		return state, nil, ErrInvalidBlock{err}
	}
	endTime := time.Now().UnixNano()
	blockExec.metrics.BlockProcessingTime.Observe(float64(endTime-startTime) / 1000000)
	stages.done("finalize_block_abci")

	if state, err = state.Update(blockID, &block.Header, &uncommittedState); err != nil {
		return state, nil, fmt.Errorf("commit failed for application: %w", err)
	}
	stages.done("finalize_state_update")

	// Lock mempool, commit app state, update mempoool.
	err = blockExec.flushMempool(ctx, state, block, uncommittedState.TxResults)
	if err != nil {
		return state, nil, fmt.Errorf("commit failed for application: %w", err)
	}
	stages.done("finalize_mempool")

	// Update evpool with the latest state.
	blockExec.evpool.Update(ctx, state, block.Evidence)
	stages.done("finalize_evidence_pool")

	if err = blockExec.store.Save(state); err != nil {
		return state, nil, err
	}
	stages.done("finalize_save_state")

	// Prune old heights, if requested by ABCI app, and sidecars, if enabled
	blockExec.pruneBlocks(state, fbResp.RetainHeight)
	stages.done("finalize_prune")

	// reset the verification cache
	blockExec.cache = make(map[string]struct{})

	// Events are fired after everything else.
	// NOTE: if we crash between Commit and Save, events wont be fired during replay
	es := NewFullEventSet(block, blockID, uncommittedState, state.Validators)
	if err = es.Publish(blockExec.eventPublisher); err != nil {
		blockExec.logger.Error("failed publishing event", "err", err)
	}
	stages.done("finalize_publish_events")

	return state, fbResp, nil
}

// ApplyBlock validates the block against the state, executes it against the app using ProcessProposal ABCI request,
// asks the app to accept the commit's extension vector (VerifyCommitExtensions), fires the relevant events,
// finalizes with FinalizeBlock, and saves the new state and responses.
// It returns the new state. A rejected vector returns an error wrapping ErrCommitExtensionsRejected before
// FinalizeBlock, with nothing finalized or saved.
// It's the only function that needs to be called
// from outside this package to process and commit an entire block.
// It takes a blockID to avoid recomputing the parts hash.
func (blockExec *BlockExecutor) ApplyBlock(
	ctx context.Context,
	state State,
	blockID types.BlockID,
	block *types.Block,
	commit *types.Commit,
	lastCommit types.VerifiedCommit,
) (State, error) {
	return blockExec.ApplyBlockWithWitnesses(ctx, state, blockID, block, BlockWitnesses{}, commit, lastCommit)
}

// ApplyBlockWithWitnesses is ApplyBlock for a block whose ProcessProposal
// takes witnesses, the block's sidecar (see BlockWitnesses).
func (blockExec *BlockExecutor) ApplyBlockWithWitnesses(
	ctx context.Context,
	state State,
	blockID types.BlockID,
	block *types.Block,
	witnesses BlockWitnesses,
	commit *types.Commit,
	lastCommit types.VerifiedCommit,
) (State, error) {
	// verify is false because FinalizeBlock below runs ValidateBlockWithRoundState
	// with the same arguments and wraps failures in the same ErrInvalidBlock.
	// Verifying here as well would validate every block twice, and each pass costs
	// a threshold signature verification of block.LastCommit.
	uncommittedState, err := blockExec.ProcessProposal(ctx, block, witnesses, commit.Round, state, false, lastCommit)
	if err != nil {
		return state, err
	}
	if err := VerifyCommitExtensions(ctx, blockExec, commit); err != nil {
		return state, err
	}
	// Replay never proposes, so the response hints are not needed here.
	state, _, err = blockExec.FinalizeBlock(ctx, state, uncommittedState, blockID, block, commit, lastCommit)
	return state, err
}

// VerifyCommitExtensions asks the application to accept commit's
// threshold-recovered extension vector. Callers run it after ProcessProposal of
// the committed block and before saving or finalizing it. The canonical vote it
// sends has an empty ValidatorProTxHash, which tells the application that this
// is a commit rather than one validator's precommit.
func VerifyCommitExtensions(ctx context.Context, executor Executor, commit *types.Commit) error {
	vote, err := commit.GetCanonicalVote()
	if err != nil {
		return fmt.Errorf("invalid commit extensions at height %d round %d block %X: %w",
			commit.Height, commit.Round, commit.BlockID.Hash, err)
	}
	if err := executor.VerifyVoteExtension(ctx, vote); err != nil {
		return fmt.Errorf("commit extensions rejected at height %d round %d block %X: %w: %w",
			commit.Height, commit.Round, commit.BlockID.Hash, ErrCommitExtensionsRejected, err)
	}
	return nil
}

// ExtendVote gets vote-extensions from ABCI and updates vote.VoteExtensions with this value
func (blockExec *BlockExecutor) ExtendVote(ctx context.Context, vote *types.Vote) {
	resp, err := blockExec.appClient.ExtendVote(ctx, &abci.RequestExtendVote{
		Hash:   bytes.Clone(vote.BlockID.Hash),
		Height: vote.Height,
		Round:  vote.Round,
	})
	if err != nil {
		panic(fmt.Errorf("ExtendVote call failed: %w", err))
	}
	// INTENTIONAL(abci-panic-on-unknown-extension-type): ABCI app/tenderdash type-set mismatch
	// is treated as a local bug, not a network fault — panic gives the strongest signal so the
	// app/tenderdash mismatch is caught immediately rather than silently degrading consensus.
	extensions, err := types.NewVoteExtensionsFromABCIExtended(resp.VoteExtensions)
	if err != nil {
		panic(fmt.Errorf("ExtendVote returned an invalid vote extension: %w", err))
	}
	vote.VoteExtensions = extensions
}

func (blockExec *BlockExecutor) VerifyVoteExtension(ctx context.Context, vote *types.Vote) error {
	var extensions []*abci.ExtendVoteExtension
	if vote.VoteExtensions != nil {
		extensions = vote.VoteExtensions.ToExtendProto()
	}

	// The byte fields are copied rather than shared. An application reached
	// through the in-process client gets the request struct itself, so anything
	// it writes through these slices would land in the vote — a vote that is on
	// its way to being stored, and whose signatures have already been checked.
	resp, err := blockExec.appClient.VerifyVoteExtension(ctx, &abci.RequestVerifyVoteExtension{
		Hash:               bytes.Clone(vote.BlockID.Hash),
		Height:             vote.Height,
		Round:              vote.Round,
		ValidatorProTxHash: bytes.Clone(vote.ValidatorProTxHash),
		VoteExtensions:     extensions,
	})
	if err != nil {
		panic(fmt.Errorf("VerifyVoteExtension call failed: %w", err))
	}

	if !resp.IsOK() {
		return ErrVoteExtensionRejected
	}

	return nil
}

// flushMempool locks the mempool, runs the ABCI flushMempool message, and updates the
// mempool.
// It returns the result of calling abci.flushMempool (the AppHash) and the height to retain (if any).
// The Mempool must be locked during commit and update because state is
// typically reset on flushMempool and old txs must be replayed against committed
// state before new txs are run in the mempool, lest they be invalid.
func (blockExec *BlockExecutor) flushMempool(
	ctx context.Context,
	state State,
	block *types.Block,
	txResults []*abci.ExecTxResult,
) error {
	blockExec.mempool.Lock()
	defer blockExec.mempool.Unlock()

	// while mempool is Locked, flush to ensure all async requests have completed
	// in the ABCI app before flushMempool.
	err := blockExec.mempool.FlushAppConn(ctx)
	if err != nil {
		blockExec.logger.Error("client error during mempool.FlushAppConn", "err", err)
		return err
	}

	blockExec.logger.Info(
		"committed state",
		"height", block.Height,
		"core_height", block.CoreChainLockedHeight,
		"num_txs", len(block.Txs),
		"block_app_hash", fmt.Sprintf("%X", block.AppHash),
	)

	// Update mempool.
	err = blockExec.mempool.Update(
		ctx,
		block.Height,
		block.Txs,
		txResults,
		TxPreCheckForState(state),
		TxPostCheckForState(state),
		&state.ConsensusParams,
		state.ConsensusParams.ABCI.RecheckTx,
	)

	return err
}

func buildLastCommitInfo(block *types.Block, initialHeight int64) abci.CommitInfo {
	if block.Height == initialHeight {
		// there is no last commit for the initial height.
		// return an empty value.
		return abci.CommitInfo{}
	}
	return abci.CommitInfo{
		Round:                   block.LastCommit.Round,
		QuorumHash:              block.LastCommit.QuorumHash,
		BlockSignature:          block.LastCommit.ThresholdBlockSignature,
		ThresholdVoteExtensions: block.LastCommit.ThresholdVoteExtensions,
	}
}

// Update returns a copy of state with the fields set using the arguments passed in.
func (state State) Update(
	blockID types.BlockID,
	header *types.Header,
	candidateState *CurrentRoundState,
) (State, error) {

	nextVersion := state.Version

	// NOTE: LastBlockRound, LastStateIDHash, AppHash and VoteExtension has not been populated.
	// It will be filled on state.Save.
	newState := State{
		Version:                          nextVersion,
		ChainID:                          state.ChainID,
		InitialHeight:                    state.InitialHeight,
		LastBlockHeight:                  header.Height,
		LastBlockID:                      blockID,
		LastBlockTime:                    header.Time,
		LastBlockAppVersion:              header.Version.App,
		LastCoreChainLockedBlockHeight:   state.LastCoreChainLockedBlockHeight,
		Validators:                       state.Validators.Copy(),
		LastValidators:                   state.Validators.Copy(),
		LastHeightValidatorsChanged:      state.LastHeightValidatorsChanged,
		ConsensusParams:                  state.ConsensusParams,
		LastHeightConsensusParamsChanged: state.LastHeightConsensusParamsChanged,
		LastResultsHash:                  nil,
		LastAppHash:                      nil,
	}
	err := candidateState.UpdateState(&newState)
	if err != nil {
		return State{}, err
	}
	return newState, nil
}

// AppReady reports whether the application backends that build a block
// answer, as a proposer checks before telling validators it could propose. A
// routed ABCI client may send PrepareProposal to other backends than Echo, so
// those are the ones probed.
func (blockExec *BlockExecutor) AppReady(ctx context.Context) error {
	return abciclient.EchoRoute(ctx, blockExec.appClient, "PrepareProposal", "proposer heartbeat")
}

// SetAppHashSize ...
func (blockExec *BlockExecutor) SetAppHashSize(size int) {
	blockExec.appHashSize = size
}

// execBlock sends block to FinalizeBlock under params, the consensus parameters
// in force at its height.
func execBlock(
	ctx context.Context,
	appConn abciclient.Client,
	block *types.Block,
	commit *types.Commit,
	params types.ConsensusParams,
	logger log.Logger,
) (*abci.ResponseFinalizeBlock, error) {
	blockHash := block.Hash()
	evidence := block.Evidence.ToABCI()
	protoBlock, err := block.ToProto()
	if err != nil {
		return nil, err
	}
	// A stored block can carry the field before activation; the request is
	// sent as earlier releases send it.
	if !params.Version.SegregatedWitnessEnabled() {
		protoBlock.WitnessPartSetHeader = nil
	}
	// The commit's block ID, not block.BlockID(nil): the block may have been
	// committed with parts that re-encoding it does not reproduce.
	protoBlockID := commit.BlockID.ToProto()

	responseFinalizeBlock, err := appConn.FinalizeBlock(
		ctx,
		&abci.RequestFinalizeBlock{
			Hash:        blockHash,
			Height:      block.Height,
			Round:       commit.Round,
			Commit:      commit.ToCommitInfo(),
			Misbehavior: evidence,
			Block:       protoBlock,
			BlockID:     &protoBlockID,
		},
	)
	if err != nil {
		logger.Error("executing block", "err", err)
		return responseFinalizeBlock, err
	}
	logger.Debug("executed block", "height", block.Height)

	return responseFinalizeBlock, nil
}

// ----------------------------------------------------------------------------------------------------
// Execute block without state. TODO: eliminate
// ExecReplayedCommitBlock executes and commits a block on the proxyApp without validating or mutating the state.
// It returns the application root hash (apphash - result of abci.flushMempool).
//
// params are the consensus parameters in force at the block's height.
//
// CONTRACT: Block should already be delivered to the app with PrepareProposal or ProcessProposal
func ExecReplayedCommitBlock(
	ctx context.Context,
	appConn abciclient.Client,
	block *types.Block,
	commit *types.Commit,
	params types.ConsensusParams,
	logger log.Logger,
) (*abci.ResponseFinalizeBlock, error) {
	fbResp, err := execBlockWithoutState(ctx, appConn, block, commit, params, logger)
	if err != nil {
		return nil, err
	}

	return fbResp, nil
}

func execBlockWithoutState(
	ctx context.Context,
	appConn abciclient.Client,
	block *types.Block,
	commit *types.Commit,
	params types.ConsensusParams,
	logger log.Logger,
) (*abci.ResponseFinalizeBlock, error) {
	return execBlock(ctx, appConn, block, commit, params, logger)
}

// pruneBlocks prunes the blocks below the application's retain height and,
// with sidecar pruning on, the sidecars below the effective window. Neither
// reaches into the retention window. state is the state after its latest block.
func (blockExec *BlockExecutor) pruneBlocks(state State, retainHeight int64) {
	if retainHeight <= 0 && !blockExec.sidecarPruning {
		return
	}
	base := blockExec.blockStore.Base()
	if retainHeight <= base && !blockExec.sidecarPruning {
		return
	}
	height := blockExec.blockStore.Height()
	if height != state.LastBlockHeight {
		// The window of a block that is saved and not yet applied is unknown.
		blockExec.logger.Debug("skipped pruning until the stored blocks are applied",
			"store_height", height, "state_height", state.LastBlockHeight)
		return
	}
	windowStart, err := blockExec.store.LoadRetentionWindowStart(height, max(base, 1))
	if err != nil {
		blockExec.logger.Error("failed to find the retention window, nothing pruned", "height", height, "err", err)
		return
	}

	if retainHeight = min(retainHeight, windowStart); retainHeight > base {
		pruned, err := blockExec.blockStore.PruneBlocks(retainHeight)
		if err != nil {
			blockExec.logger.Error("failed to prune blocks", "retain_height", retainHeight, "err", err)
			return
		}
		err = blockExec.Store().PruneStates(retainHeight)
		if err != nil {
			blockExec.logger.Error("failed to prune state store", "retain_height", retainHeight, "err", err)
			return
		}
		blockExec.logger.Debug("pruned blocks", "pruned", pruned, "retain_height", retainHeight)
	}

	if blockExec.sidecarPruning {
		below := effectiveWindowStart(windowStart, height, state.InitialHeight, blockExec.sidecarRetention)
		pruned, err := blockExec.blockStore.PruneSidecars(below)
		if err != nil {
			blockExec.logger.Error("failed to prune sidecars", "below_height", below, "err", err)
			return
		}
		if pruned > 0 {
			blockExec.logger.Debug("pruned sidecars", "pruned", pruned, "below_height", below)
		}
	}
}

// effectiveWindowStart returns the lowest height of the effective window: the
// lower of windowStart, the start of the retention window, and the start of
// the local range of the latest retention blocks, which is empty for 0.
func effectiveWindowStart(windowStart, height, initialHeight, retention int64) int64 {
	if retention <= 0 {
		return windowStart
	}
	return min(windowStart, max(initialHeight, height-retention+1))
}

func validatePubKey(pk crypto.PubKey) error {
	v, ok := pk.(crypto.Validator)
	if !ok {
		return nil
	}
	if err := v.Validate(); err != nil {
		return err
	}
	return nil
}

// validateExecTxResults ensures that tx results are correct.
func validateExecTxResults(txResults []*abci.ExecTxResult, acceptedTxs []types.Tx) error {
	if len(txResults) != len(acceptedTxs) {
		return fmt.Errorf("got %d tx results when there are %d accepted transactions", len(txResults), len(acceptedTxs))
	}
	return nil
}
