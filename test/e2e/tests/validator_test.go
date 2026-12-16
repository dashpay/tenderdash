package e2e_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	cryptoenc "github.com/dashpay/tenderdash/crypto/encoding"
	"github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	e2e "github.com/dashpay/tenderdash/test/e2e/pkg"
	"github.com/dashpay/tenderdash/types"
)

// Tests that validator sets are available and correct according to
// scheduled validator updates.
func TestValidator_Sets(t *testing.T) {
	testNode(t, func(ctx context.Context, t *testing.T, node e2e.Node) {
		client, err := node.Client()
		require.NoError(t, err)
		status, err := client.Status(ctx)
		require.NoError(t, err)

		first := status.SyncInfo.EarliestBlockHeight

		// for nodes that have to catch up, we should only
		// check the validator sets for nodes after this
		// point, to avoid inconsistencies with backfill.
		if node.StartAt > first {
			first = node.StartAt
		}

		last := status.SyncInfo.LatestBlockHeight
		// limit the test to 100 blocks, to avoid long test times
		if last > first+100 {
			last = first + 100
		}

		// skip first block if node is pruning blocks, to avoid race conditions
		if node.RetainBlocks > 0 {
			first++
		}

		valSchedule := newValidatorSchedule(*node.Testnet)
		require.NoError(t, valSchedule.Increment(first-node.Testnet.InitialHeight))

		for h := first; h <= last; h++ {
			validators := []*types.Validator{}
			var thresholdPublicKey crypto.PubKey
			perPage := 100
			for page := 1; ; page++ {
				requestQuorumInfo := page == 1
				resp, err := client.Validators(ctx, &(h), &(page), &perPage, &requestQuorumInfo)
				require.NoError(t, err)
				validators = append(validators, resp.Validators...)
				if requestQuorumInfo {
					thresholdPublicKey = *resp.ThresholdPublicKey
				}
				if len(validators) == resp.Total {
					break
				}
			}
			// fmt.Printf("node %s(%X) validator set for height %d is %v\n",
			//	node.Name, node.ProTxHash, h, valSchedule.Set)
			expected := valSchedule.ValidatorProposer.ValidatorSet().Validators
			// Full nodes get a genesis without validator public keys unless
			// FULLNODE_PUBKEY_KEEP is set, so one that block-synced from genesis
			// has none for the genesis validator set.
			if node.Mode == e2e.ModeFull && len(validators) > 0 && validators[0].PubKey == nil {
				expected = withoutPubKeys(expected)
			}
			for i, valScheduleValidator := range expected {
				validator := validators[i]
				require.Equal(t, valScheduleValidator.ProTxHash, validator.ProTxHash,
					"mismatching validator proTxHashes at height %v (%X <=> %X", h,
					valScheduleValidator.ProTxHash, validator.ProTxHash)
				require.Equal(t, pubKeyBytes(valScheduleValidator.PubKey), pubKeyBytes(validator.PubKey),
					"mismatching validator %X publicKey at height %v (%X <=> %X",
					valScheduleValidator.ProTxHash, h, pubKeyBytes(valScheduleValidator.PubKey), pubKeyBytes(validator.PubKey))

				// Validators in the schedule don't contain addresses
				validator.NodeAddress = types.ValidatorAddress{}
			}
			require.Equal(t, expected, validators,
				"incorrect validator set at height %v", h)
			require.Equal(t, valSchedule.ValidatorProposer.ValidatorSet().ThresholdPublicKey, thresholdPublicKey,
				"incorrect thresholdPublicKey at height %v", h)
			require.NoError(t, valSchedule.Increment(1))
		}
	})
}

// withoutPubKeys returns copies of validators with their public keys removed.
func withoutPubKeys(validators []*types.Validator) []*types.Validator {
	stripped := make([]*types.Validator, len(validators))
	for i, v := range validators {
		stripped[i] = v.Copy()
		stripped[i].PubKey = nil
	}
	return stripped
}

// pubKeyBytes returns the key bytes, or nil for a missing key.
func pubKeyBytes(key crypto.PubKey) []byte {
	if key == nil {
		return nil
	}
	return key.Bytes()
}

// Tests that a validator proposes blocks when it's supposed to. It tolerates some
// missed blocks, e.g. due to testnet perturbations.
func TestValidator_Propose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	blocks := fetchBlockChain(ctx, t)

	// check if proposer order is correct, that it:
	// - validators don't vote twice in a row
	// - validators vote in ascending proTxHash order
	// - validators vote in round-robin order
	var prevProposer tmbytes.HexBytes
	var prevBlock *types.Block
	for _, block := range blocks {
		currentProposer := block.ProposerProTxHash
		require.NotEmpty(t, currentProposer, "block %v has no proposer", block.Height)

		// don't verify heights where validator rotation happens
		if prevBlock != nil && prevBlock.ValidatorsHash.Equal(block.ValidatorsHash) {
			assert.NotEqual(t, prevProposer, currentProposer,
				"validator %s proposed two blocks in a row", currentProposer.ShortString())
			assert.Less(t, prevProposer, currentProposer,
				"previous proposer %s is higher than proposer %s at height %d",
				prevProposer.ShortString(), currentProposer.ShortString(), block.Header.Height)
		}

		prevBlock = block
	}

	testNode(t, func(_ctx context.Context, t *testing.T, node e2e.Node) {
		if node.Mode != e2e.ModeValidator {
			return
		}
		proTxHash := node.ProTxHash
		valSchedule := newValidatorSchedule(*node.Testnet)

		expectCount := 0
		proposeCount := 0
		for i, block := range blocks {
			round := int32(0)
			if i+1 < len(blocks) { // we might be missing the last commit, we'll assume round 0
				round = blocks[i+1].LastCommit.Round
			}
			expectedProposer := valSchedule.ValidatorProposer.MustGetProposer(block.Height, round).ProTxHash
			if bytes.Equal(expectedProposer, proTxHash) {
				expectCount++
				if bytes.Equal(block.ProposerProTxHash, proTxHash) {
					proposeCount++
				}
			}
			require.NoError(t, valSchedule.Increment(1))
		}

		require.False(t, proposeCount == 0 && expectCount > 0,
			"node with proTxHash %s did not propose any blocks (expected %v)",
			proTxHash.ShortString(),
			expectCount,
		)
		if expectCount > 5 {
			require.GreaterOrEqual(t, proposeCount, 3, "validator didn't propose even 3 blocks")
		}
	})
}

func TestValidatorScheduleAcrossActivation(t *testing.T) {
	manifest := e2e.Manifest{
		InitialHeight: 1, InitialConsensusVersion: 2,
		ConsensusVersionUpdates: map[string]int32{"2": 3},
		MaxWitnessBytes:         1 << 20, WitnessRetention: 5,
		Nodes: map[string]*e2e.ManifestNode{"a": {}, "b": {}, "c": {}, "d": {}},
	}
	path := filepath.Join(t.TempDir(), "upgrade.toml")
	require.NoError(t, manifest.Save(path))
	tn, err := e2e.LoadTestnet(path)
	require.NoError(t, err)
	s := newValidatorSchedule(*tn)
	// A round-one commit consumes two proposer turns, including across activation.
	for i, version := range []int32{2, 2, 3} {
		h := int64(i + 1)
		proposer := s.ValidatorProposer.MustGetProposer(h, 1)
		assert.Equal(t, version, s.ConsensusParams().Version.ConsensusVersion)
		require.NoError(t, s.Increment(1))
		next := s.ValidatorProposer.MustGetProposer(h+1, 0)
		assert.NotEqual(t, proposer.ProTxHash, next.ProTxHash)
	}
}

// validatorSchedule is a validator set iterator, which takes into account
// validator set updates.
type validatorSchedule struct {
	ValidatorProposer         selectproposer.ProposerSelector
	height                    int64
	updates                   map[int64]e2e.ValidatorsMap
	thresholdPublicKeyUpdates map[int64]crypto.PubKey
	quorumHashUpdates         map[int64]crypto.QuorumHash
	consensusVersionUpdates   map[int64]int32

	consensusVersions map[int64]int32
}

func newValidatorSchedule(testnet e2e.Testnet) *validatorSchedule {
	valMap := testnet.Validators // genesis validators
	thresholdPublicKey := testnet.ThresholdPublicKey
	quorumHash := testnet.QuorumHash
	quorumType := btcjson.LLMQType_5_60
	if thresholdPublicKey == nil {
		panic("threshold public key must be set")
	}
	if v, ok := testnet.ValidatorUpdates[0]; ok { // InitChain validators
		valMap = v
		thresholdPublicKey, ok = testnet.ThresholdPublicKeyUpdates[0]
		if !ok { // InitChain threshold public key
			panic("threshold public key must be set for height 0 if validator changes")
		}
		quorumHash, ok = testnet.QuorumHashUpdates[0]
		if !ok { // InitChain threshold public key
			panic("quorum hash key must be set for height 0 if validator changes")
		}
	}

	vs := types.NewValidatorSet(makeVals(valMap), thresholdPublicKey, quorumType, quorumHash, true, nil)
	cp := types.DefaultConsensusParams()
	cp.Version.ConsensusVersion = testnet.InitialConsensusVersion
	ps, err := selectproposer.NewProposerSelector(*cp, vs, testnet.InitialHeight, 0, nil, nil)
	if err != nil {
		panic(err)
	}

	return &validatorSchedule{
		height:                    testnet.InitialHeight,
		ValidatorProposer:         ps,
		updates:                   testnet.ValidatorUpdates,
		thresholdPublicKeyUpdates: testnet.ThresholdPublicKeyUpdates,
		quorumHashUpdates:         testnet.QuorumHashUpdates,
		consensusVersions:         map[int64]int32{testnet.InitialHeight: testnet.InitialConsensusVersion},
		consensusVersionUpdates:   testnet.ConsensusVersionUpdates,
	}
}

func (s *validatorSchedule) consensusVersionUpdate() int32 {
	var version int32
	ok := false

	// find last consensus params
	for h := s.height; h > 0 && !ok; h-- {
		if version, ok = s.consensusVersions[h]; !ok {
			var updatedVersion int32
			// A version update returned at height H takes effect at H+1.
			if updatedVersion, ok = s.consensusVersionUpdates[h-1]; ok {
				version = updatedVersion
				s.consensusVersions[h] = version
			}
		}
	}

	// save it
	s.consensusVersions[s.height] = version

	return version
}

func (s *validatorSchedule) ConsensusParams() types.ConsensusParams {
	ver := s.consensusVersionUpdate()

	cp := *types.DefaultConsensusParams()
	cp.Version.ConsensusVersion = ver

	return cp
}

func (s *validatorSchedule) Increment(heights int64) error {
	for i := int64(0); i < heights; i++ {
		s.height++

		// consensus params update - for now, we only support consensus version updates
		s.consensusVersionUpdate()
		cp := s.ConsensusParams()

		// validator set update
		if s.height > 1 {
			// validator set updates are offset by 1, since they only take effect
			// 1 block after they're returned.
			if update, ok := s.updates[s.height-1]; ok {
				if thresholdPublicKeyUpdate, ok := s.thresholdPublicKeyUpdates[s.height-1]; ok {
					if quorumHashUpdate, ok := s.quorumHashUpdates[s.height-1]; ok {
						currentQuorumHash := s.ValidatorProposer.ValidatorSet().QuorumHash
						if bytes.Equal(quorumHashUpdate, currentQuorumHash) {
							vs := s.ValidatorProposer.ValidatorSet()

							if err := vs.UpdateWithChangeSet(makeVals(update), thresholdPublicKeyUpdate, quorumHashUpdate); err != nil {
								return err
							}
						} else {
							vs := types.NewValidatorSet(makeVals(update), thresholdPublicKeyUpdate, btcjson.LLMQType_5_60,
								quorumHashUpdate, true, &cp.Validator)

							ps, err := selectproposer.NewProposerSelector(cp, vs, s.height, 0, nil, nil)
							if err != nil {
								return err
							}
							if cp.Version.ConsensusVersion == 0 {
								//consensus version 0 had an issue where first proposer didn't propose
								ps.ValidatorSet().IncProposerIndex(1)
							}
							s.ValidatorProposer = ps
						}
					}
				}
			}
		}
		if err := s.ValidatorProposer.UpdateHeightRound(s.height, 0); err != nil {
			return err
		}
	}
	return nil
}

func makeVals(valMap e2e.ValidatorsMap) []*types.Validator {
	vals := make([]*types.Validator, 0, len(valMap))
	for node, valUpdate := range valMap {
		pubkey := valUpdate.PubKey
		pk, err := cryptoenc.PubKeyFromProto(*pubkey)
		if err != nil {
			panic(err)
		}
		vals = append(vals, types.NewValidatorDefaultVotingPower(pk, node.ProTxHash))
	}
	return vals
}
