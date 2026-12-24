package consensus

import (
	"context"
	"fmt"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	"github.com/dashpay/tenderdash/types"
)

// AddBlockSeedEvent carries the seed of the last committed block.
type AddBlockSeedEvent struct {
	Seed *types.BlockSeed
	// Verified is set for a seed the seed wave, or the validation of a
	// proposal, has checked.
	Verified bool
	// Record is the message written to the WAL, nil for one replayed from it.
	Record WALMessage
}

// GetType returns AddBlockSeedType event-type
func (e *AddBlockSeedEvent) GetType() EventType {
	return AddBlockSeedType
}

// AddBlockSeedAction takes the seed of the last committed block, which the
// block of this height must carry. A node that waits for it before the propose
// step moves on, and one that is there and has yet to propose does so.
type AddBlockSeedAction struct {
	logger         log.Logger
	blockStore     sm.BlockStore
	wal            WALWriter
	eventPublisher *EventPublisher
	propose        *EnterProposeAction
}

// Execute verifies, stores and applies the seed.
func (c *AddBlockSeedAction) Execute(ctx context.Context, stateEvent StateEvent) error {
	event := stateEvent.Data.(*AddBlockSeedEvent)
	stateData := stateEvent.StateData
	seed := event.Seed
	if !seedMissing(stateData) || seed.Height != stateData.state.LastBlockHeight {
		return nil
	}
	if !event.Verified {
		err := seed.Verify(stateData.state.ChainID, stateData.state.LastBlockID, stateData.state.LastValidators)
		if err != nil {
			return err
		}
	}
	// Neither record needs to survive a crash: a seed holds no signature of this
	// node's alone, and the quorum signs the same one again.
	if event.Record != nil {
		if err := c.wal.Write(event.Record); err != nil {
			c.logger.Error("failed writing block seed to WAL", "err", err)
		}
	}
	if err := c.blockStore.SaveBlockSeed(seed); err != nil {
		c.logger.Error("failed saving block seed", "height", seed.Height, "err", err)
	}
	stateData.LastBlockSeed = seed
	if err := c.eventPublisher.PublishBlockSeedEvent(seed); err != nil {
		c.logger.Error("failed publishing block seed", "height", seed.Height, "err", err)
	}

	switch stateData.Step {
	case cstypes.RoundStepNewRound:
		return stateEvent.Ctrl.Dispatch(ctx, &EnterProposeEvent{Height: stateData.Height, Round: stateData.Round}, stateData)
	case cstypes.RoundStepPropose:
		return c.propose.proposeLate(ctx, stateData)
	}
	return nil
}

// seedMissing reports whether the block of this height must carry a seed this
// node does not know.
func seedMissing(stateData *StateData) bool {
	return stateData.state.LastBlockSeedRequired && stateData.LastBlockSeed == nil
}

// seedGateClosed reports whether the node may not enter the propose step of its
// round yet, because nobody could propose in it: the block needs the seed of the
// last one, and this node does not know it. Without a timeout running the round
// is not lost to the time the quorum takes to sign the seed.
//
// Only round 0 waits, and only until something else shows the seed is out: a
// complete proposal, which carries it, or +2/3 prevotes of the round. A node
// that has the commit of the height does not wait for its own round at all.
func seedGateClosed(stateData *StateData) bool {
	if !seedMissing(stateData) || stateData.Round != 0 || stateData.Commit != nil || stateData.isProposalComplete() {
		return false
	}
	_, polka := stateData.Votes.Prevotes(0).TwoThirdsMajority()
	return !polka
}

// waitingForSeed reports whether the node waits in its round for the seed gate.
func waitingForSeed(stateData *StateData) bool {
	return stateData.Step == cstypes.RoundStepNewRound && stateData.Round == 0 && seedMissing(stateData)
}

// adoptStoredSeed takes the seed of the last block from the store, where an
// earlier run of the node left it.
func (cs *State) adoptStoredSeed(stateData *StateData) {
	if !seedMissing(stateData) {
		return
	}
	if seed := cs.blockStore.LoadBlockSeed(stateData.state.LastBlockHeight); seed != nil {
		if err := seed.Verify(stateData.state.ChainID, stateData.state.LastBlockID, stateData.state.LastValidators); err != nil {
			cs.logger.Error("ignoring the stored block seed", "height", seed.Height, "err", err)
			return
		}
		stateData.LastBlockSeed = seed
	}
}

// followSeed points the seed wave at the last committed block if the block of
// this height must carry its seed, and hands the seed to the state machine once
// it is known. The receive routine runs it after every input and once before
// the first.
func (cs *State) followSeed(ctx context.Context) {
	stateData := cs.stateDataStore.Get()
	if !stateData.state.ConsensusParams.Version.BlockSeedEnabled() {
		return
	}
	cs.seeds.follow(stateData.Height, stateData.Validators)
	if !stateData.state.LastBlockSeedRequired {
		cs.seeds.stop()
		return
	}
	height := stateData.state.LastBlockHeight
	if !cs.seeds.collecting(height) {
		target, err := newSeedTarget(cs.blockStore, stateData.state.ChainID, height,
			stateData.state.LastValidators, stateData.Validators, stateData.state.ConsensusParams.Timeout)
		if err == nil && !target.blockID.Equals(stateData.state.LastBlockID) {
			err = fmt.Errorf("stored commit is for block %v, state has %v", target.blockID, stateData.state.LastBlockID)
		}
		if err != nil {
			// Tried again after every input, but one line says it all.
			if cs.seedErrorHeight != height {
				cs.seedErrorHeight = height
				cs.logger.Error("cannot collect the seed of the last block", "height", height, "err", err)
			}
			return
		}
		cs.seeds.start(target)
	}
	if stateData.LastBlockSeed == nil {
		seed := cs.knownSeed(&stateData)
		if seed == nil {
			return
		}
		mi := msgInfo{
			Msg:         &BlockSeedMessage{Seed: seed, QuorumHash: stateData.state.LastValidators.QuorumHash},
			ReceiveTime: tmtime.Now(),
		}
		if err := cs.msgDispatcher.dispatch(ctx, &stateData, mi); err != nil {
			cs.logger.Error("cannot apply block seed", "seed", seed, "err", err)
		}
		if err := stateData.Save(); err != nil {
			cs.logger.Error("failed update state-data", "err", err)
		}
	}
	if stateData.LastBlockSeed != nil {
		cs.seeds.learn(stateData.LastBlockSeed)
	}
}

// knownSeed returns the seed of the last block from the seed wave, or from a
// proposal that passed validation.
func (cs *State) knownSeed(stateData *StateData) *types.BlockSeed {
	if seed := cs.seeds.seedOf(stateData.state.LastBlockHeight); seed != nil {
		return seed
	}
	if stateData.ProposalBlock != nil && stateData.ProposalBlockHasID(stateData.ProcessedBlockID) {
		return stateData.ProposalBlock.LastBlockSeed
	}
	return nil
}
