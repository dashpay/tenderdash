package consensus

import (
	"context"
	"time"

	"github.com/dashpay/tenderdash/config"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
)

// EnterNewRoundEvent ...
type EnterNewRoundEvent struct {
	Height int64
	Round  int32
}

// GetType returns EnterNewRoundType event-type
func (e *EnterNewRoundEvent) GetType() EventType {
	return EnterNewRoundType
}

// EnterNewRoundAction ...
// Enter: `timeoutNewHeight` by startTime (commitTime+timeoutCommit),
//
//	or, if SkipTimeoutCommit==true, after receiving all precommits from (height,round-1)
//
// Enter: `timeoutPrecommits` after any +2/3 precommits from (height,round-1)
// Enter: +2/3 precommits for nil at (height,round-1)
// Enter: +2/3 prevotes any or +2/3 precommits for block or any from (height, round)
// Enter: A valid commit came in from a future round
// NOTE: cs.StartTime was already set for height.
type EnterNewRoundAction struct {
	logger         log.Logger
	config         *config.ConsensusConfig
	scheduler      *roundScheduler
	eventPublisher *EventPublisher
}

// Execute ...
func (c *EnterNewRoundAction) Execute(ctx context.Context, stateEvent StateEvent) error {
	event := stateEvent.Data.(*EnterNewRoundEvent)
	stateData := stateEvent.StateData
	height := event.Height
	round := event.Round
	// TODO: remove panics in this function and return an error

	logger := c.logger.With("height", height, "round", round)

	if stateData.Height != height || round < stateData.Round || (stateData.Round == round && stateData.Step != cstypes.RoundStepNewHeight) {
		// this is quite common event
		logger.Trace("entering new round with invalid args",
			"height", stateData.Height,
			"round", stateData.Round,
			"step", stateData.Step)
		return nil
	}

	if now := tmtime.Now(); stateData.StartTime.After(now) {
		logger.Trace("need to set a buffer and log message here for sanity", "start_time", stateData.StartTime, "now", now)
	}

	logger.Debug("entering new round",
		"height", stateData.Height,
		"round", stateData.Round,
		"step", stateData.Step)

	// Update the round before resetting its proposal state and publishing events.
	stateData.updateRoundStep(round, cstypes.RoundStepNewRound)
	if round == 0 {
		// We've already reset these upon new height,
		// and meanwhile we might have received a proposal
		// for round 0.
	} else {
		logger.Trace("resetting proposal info")
		retainProposalWitnessParts(&stateData.RoundState)
		stateData.Proposal = nil
		stateData.ProposalReceiveTime = time.Time{}
		if stateData.Commit != nil {
			// The committed block remains the download target across rounds.
			stateData.retargetTo(stateData.Commit.BlockID, retargetOnParkCommit)
		} else {
			stateData.ProposalBlock = nil
			stateData.ProposalBlockParts = nil
			stateData.ProposalWitness = nil
		}
	}

	stateData.Votes.SetRound(round + 1) // also track next round (round+1) to allow round-skipping
	stateData.TriggeredTimeoutPrecommit = false
	err := stateData.Save()
	if err != nil {
		return err
	}

	c.eventPublisher.PublishNewRoundEvent(stateData.NewRoundEvent())
	if stateData.Commit != nil {
		// Advance peers before announcing the target, so a later Propose step
		// cannot clear it as part of their new-round reset.
		c.eventPublisher.PublishNewRoundStepEvent(stateData.RoundState)
		c.eventPublisher.PublishValidBlockEvent(stateData.RoundState)
	}
	// Wait for txs to be available in the mempool before we enterPropose in
	// round 0, unless the application asked for this block right away when it
	// finalized the previous one (ResponseFinalizeBlock.propose_next_block_immediately).
	// A round entered because +2/3 skipped a silent proposer's round waits too.
	waitForTxs := c.config.WaitForTxs() &&
		(round == 0 || stateData.waitsAfterRoundSkip(round)) &&
		stateData.state.InitialHeight != stateData.Height
	if waitForTxs && stateData.ProposeNextBlockImmediately {
		logger.Debug("not waiting for transactions: the application requested this block immediately")
		waitForTxs = false
	}
	// The last block left something for this one to settle, and only its seed is
	// waited for (see seedGateClosed).
	if waitForTxs && stateData.state.LastBlockSeedRequired {
		logger.Debug("not waiting for transactions: this block carries the seed of the last one")
		waitForTxs = false
	}
	// A proposal for round 0 can be taken while the node still waits out the
	// start of the height, and is kept above. It ends the wait as one taken
	// in the round does (see waitingForTxs): with it in hand the silence watch
	// stays off, so waiting would leave the round with no timeout running.
	if waitForTxs && stateData.Proposal != nil && roundSkipping(stateData) {
		logger.Debug("not waiting for transactions: the round's proposal is already here")
		waitForTxs = false
	}
	if waitForTxs {
		// Only a round entered through a skip certificate waits after round 0.
		// It announces itself, as entering the propose step would: peers send
		// a proposal only to a node they know is in its round.
		if round > 0 && stateData.Commit == nil {
			c.eventPublisher.PublishNewRoundStepEvent(stateData.RoundState)
		}
		if c.config.CreateEmptyBlocksInterval > 0 {
			wait := c.config.CreateEmptyBlocksInterval
			if round > 0 {
				// Counted from the start of the height, so a silent proposer
				// handed off while waiting does not push the empty block back.
				wait = max(wait-tmtime.Now().Sub(stateData.StartTime), 0)
			}
			c.scheduler.ScheduleTimeout(wait, height, round, cstypes.RoundStepNewRound)
		}
	} else if !c.config.DontAutoPropose {
		// DontAutoPropose should always be false, except for
		// specific tests where proposals are created manually
		err = stateEvent.Ctrl.Dispatch(ctx, &EnterProposeEvent{Height: height, Round: round}, stateData)
		if err != nil {
			return err
		}
	}
	return nil
}
