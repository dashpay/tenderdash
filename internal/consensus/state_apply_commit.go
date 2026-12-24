package consensus

import (
	"context"
	"errors"
	"fmt"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

type ApplyCommitEvent struct {
	Commit *types.Commit
}

// GetType returns ApplyCommitType event-type
func (e *ApplyCommitEvent) GetType() EventType {
	return ApplyCommitType
}

type ApplyCommitAction struct {
	logger log.Logger
	// store blocks and commits
	blockStore sm.BlockStore
	// create and execute blocks
	blockExec      *blockExecutor
	wal            WALWriteFlusher
	scheduler      *roundScheduler
	metrics        *Metrics
	eventPublisher *EventPublisher
	seeds          *seedWave
}

func (c *ApplyCommitAction) Execute(ctx context.Context, stateEvent StateEvent) error {
	event := stateEvent.Data.(*ApplyCommitEvent)
	stateData := stateEvent.StateData
	commit := event.Commit

	height := stateData.Height
	round := stateData.Round

	if commit != nil {
		height = commit.Height
		round = commit.Round
	}
	c.logger.Info("applying commit", "commit", commit, "height", height, "round", round)

	block, blockParts := stateData.ProposalBlock, stateData.ProposalBlockParts

	// Parked commits and locally assembled commits bypass TryAddCommit's block check.
	if commit != nil {
		ready, err := verifyCommitBlock(ctx, c.logger, stateData, commit)
		if err != nil {
			return err
		}
		if !ready {
			return errors.New("cannot apply commit without its proposal block")
		}
	}
	if !sidecarReady(&stateData.RoundState) {
		return errors.New("cannot apply commit without the valid witness sidecar of its block")
	}

	c.blockExec.mustEnsureProcess(ctx, &stateData.RoundState, round)
	c.blockExec.mustValidate(ctx, stateData)

	// Save to blockStore, together with the sidecar the block was processed with.
	if commit != nil {
		if w := stateData.proposalWitnessFor(); w != nil {
			c.saveBlockWithWitness(block, blockParts, commit, w.Parts)
		} else {
			c.blockStore.SaveBlock(block, blockParts, commit)
		}
		c.collectSeed(stateData, height)
	}

	// Write EndHeightMessage{} for this height, implying that the blockstore
	// has saved the block.
	//
	// If we crash before writing this EndHeightMessage{}, we will recover by
	// replaying the block during the ABCI handshake on restart. If we
	// didn't save the block to the blockstore before writing
	// EndHeightMessage{}, we'd have to change WAL replay -- currently it
	// complains about replaying for heights where an #ENDHEIGHT entry already
	// exists.
	//
	// Resume only after successfully finalizing the block here or during
	// the handshake on restart.
	endMsg := EndHeightMessage{height}
	if err := c.wal.WriteSync(endMsg); err != nil { // NOTE: fsync
		panic(fmt.Errorf(
			"failed to write %v msg to consensus WAL due to %w; check your file system and restart the node",
			endMsg, err,
		))
	}

	// Create a copy of the state for staging and an event cache for txs.
	stateCopy, finalizeResp, err := c.blockExec.finalize(ctx, stateData, commit)
	if err != nil {
		c.logger.Error("failed to apply block", "err", err)
		// If something went wrong within ABCI client, it can stop and we can't recover from it.
		// So, we panic here to ensure that the node will be restarted.
		panic(fmt.Errorf("failed to finalize block %X at height %d: %w", block.Hash(), block.Height, err))
	}

	lastBlockMeta := c.blockStore.LoadBlockMeta(height - 1)

	// must be called before we update state
	c.RecordMetrics(stateData, height, block, lastBlockMeta)

	// NewHeightStep!
	stateData.updateToState(stateCopy, commit, c.blockStore)

	// The application may ask us not to wait for transactions before proposing
	// the next height (ResponseFinalizeBlock.propose_next_block_immediately).
	// updateToState cleared the previous hint, so it only ever applies to the
	// height that follows the block just finalized.
	if finalizeResp.GetProposeNextBlockImmediately() {
		c.logger.Debug("application requested the next block without waiting for transactions",
			"height", stateData.Height)
		stateData.ProposeNextBlockImmediately = true
	}

	err = stateData.Save()
	if err != nil {
		return err
	}

	c.eventPublisher.PublishNewRoundStepEvent(stateData.RoundState)

	// c.StartTime is already set.
	// Schedule Round0 to start soon.
	c.scheduler.ScheduleRound0(stateData.RoundState)

	// By here,
	// * c.Height has been increment to height+1
	// * c.Step is now cstypes.RoundStepNewHeight
	// * c.StartTime is set to when we will start round0.
	return nil
}

// collectSeed starts collecting the seed of the block just saved, if the next
// block must carry it, without waiting for the application to finalize this one.
func (c *ApplyCommitAction) collectSeed(stateData *StateData, height int64) {
	if !stateData.CurrentRoundState.SeedRequired {
		return
	}
	target, err := newSeedTarget(c.blockStore, stateData.state.ChainID, height, stateData.Validators,
		stateData.CurrentRoundState.NextValidators, stateData.state.ConsensusParams.Timeout)
	if err != nil {
		// Tried again once the height is done (see State.followSeed).
		c.logger.Error("cannot collect the block's seed yet", "height", height, "err", err)
		return
	}
	c.seeds.start(target)
}

// saveBlockWithWitness saves a block that this node processed with its valid
// sidecar. Like a failed WAL write, a failure stops the node: the height is
// not applied without them.
func (c *ApplyCommitAction) saveBlockWithWitness(
	block *types.Block,
	blockParts *types.PartSet,
	commit *types.Commit,
	witnessParts *types.PartSet,
) {
	err := c.blockStore.SaveBlockWithWitness(block, blockParts, commit, witnessParts, types.WitnessStatusValidated)
	if err != nil {
		panic(fmt.Errorf("failed to save block %X at height %d with its witness sidecar: %w; check your file system and restart the node",
			block.Hash(), block.Height, err))
	}
}

func (c *ApplyCommitAction) RecordMetrics(stateData *StateData, height int64, block *types.Block, lastBlockMeta *types.BlockMeta) {
	totalValidators := stateData.Validators.Size()
	totalValidatorsPower := stateData.Validators.TotalVotingPower()

	c.metrics.Validators.Set(float64(totalValidators))
	c.metrics.ValidatorsPower.Set(float64(totalValidatorsPower))

	// Calculate validators that didn't sign

	// We initialize with total validators count and power, and then decrement as we find the validators
	// who have signed the precommit
	missingValidators := totalValidators
	missingValidatorsPower := totalValidatorsPower
	precommits := stateData.Votes.Precommits(stateData.CommitRound)

	for _, vote := range precommits.List() {
		if val := stateData.Validators.GetByIndex(vote.ValidatorIndex); val != nil {
			missingValidators--
			missingValidatorsPower -= val.VotingPower
		} else {
			c.logger.Error("precommit received from invalid validator",
				"val", val,
				"vote", vote,
				"height", vote.Height,
				"round", vote.Round)
		}
	}

	c.metrics.MissingValidators.Set(float64(missingValidators))
	c.metrics.MissingValidatorsPower.Set(float64(missingValidatorsPower))

	// NOTE: byzantine validators power and count is only for consensus evidence i.e. duplicate vote
	var (
		byzantineValidatorsPower int64
		byzantineValidatorsCount int64
	)

	for _, ev := range block.Evidence {
		if dve, ok := ev.(*types.DuplicateVoteEvidence); ok {
			if _, val := stateData.Validators.GetByProTxHash(dve.VoteA.ValidatorProTxHash); val != nil {
				byzantineValidatorsCount++
				byzantineValidatorsPower += val.VotingPower
			}
		}
	}
	c.metrics.ByzantineValidators.Set(float64(byzantineValidatorsCount))
	c.metrics.ByzantineValidatorsPower.Set(float64(byzantineValidatorsPower))

	if height > 1 && lastBlockMeta != nil {
		c.metrics.BlockIntervalSeconds.Observe(
			block.Time.Sub(lastBlockMeta.Header.Time).Seconds(),
		)
	}

	c.metrics.NumTxs.Set(float64(len(block.Data.Txs)))
	c.metrics.TotalTxs.Add(float64(len(block.Data.Txs)))
	c.metrics.BlockSizeBytes.Observe(float64(block.Size()))
	c.metrics.CommittedHeight.Set(float64(block.Height))
}
