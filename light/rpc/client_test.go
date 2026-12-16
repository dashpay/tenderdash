package rpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto/merkle"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	lcmock "github.com/dashpay/tenderdash/light/rpc/mocks"
	tmcrypto "github.com/dashpay/tenderdash/proto/tendermint/crypto"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	rpcclient "github.com/dashpay/tenderdash/rpc/client"
	rpcmock "github.com/dashpay/tenderdash/rpc/client/mocks"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

var errUnexpectedHeight = errors.New("light block not verified at this height")

// txResults builds a deterministic set of transaction results and its hash.
func txResults(t *testing.T) ([]*abci.ExecTxResult, tmbytes.HexBytes) {
	t.Helper()
	results := []*abci.ExecTxResult{
		{Code: 0, Data: []byte("first")},
		{Code: 1, Data: []byte("second")},
	}
	h, err := abci.TxResultsHash(results)
	require.NoError(t, err)
	return results, h
}

func headerLightBlock(height int64, appHash, resultsHash tmbytes.HexBytes) *types.LightBlock {
	return &types.LightBlock{
		SignedHeader: &types.SignedHeader{
			Header: &types.Header{Height: height, AppHash: appHash, ResultsHash: resultsHash},
		},
	}
}

// TestBlockResultsVerificationHeight verifies that BlockResults anchors the
// results hash to the trusted header at the same height (same-block execution),
// not the header at height+1.
func TestBlockResultsVerificationHeight(t *testing.T) {
	const height = int64(10)
	results, resultsHash := txResults(t)
	differentHash := tmbytes.HexBytes("a-different-results-hash")

	testCases := []struct {
		name string
		// answerHeight is the height the light client is configured to answer
		// for; if BlockResults queries any other height the mock returns an
		// error, so a successful run proves it anchored to answerHeight.
		answerHeight int64
		headerHash   tmbytes.HexBytes
		wantErr      bool
	}{
		{
			name:         "results verified against same-height header",
			answerHeight: height,
			headerHash:   resultsHash,
			wantErr:      false,
		},
		{
			name:         "results hash mismatch fails verification",
			answerHeight: height,
			headerHash:   differentHash,
			wantErr:      true,
		},
		{
			name:         "anchoring to height+1 header is not used",
			answerHeight: height + 1,
			headerHash:   resultsHash,
			wantErr:      true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			next := &rpcmock.Client{}
			next.On("BlockResults", mock.Anything, mock.Anything).
				Return(&coretypes.ResultBlockResults{Height: height, TxsResults: results}, nil)

			lc := &lcmock.LightClient{}
			lc.On("VerifyLightBlockAtHeight", mock.Anything, tc.answerHeight, mock.Anything).
				Return(headerLightBlock(tc.answerHeight, nil, tc.headerHash), nil)
			// Any other height is treated as "block not verified".
			lc.On("VerifyLightBlockAtHeight", mock.Anything, mock.Anything, mock.Anything).
				Return(nil, errUnexpectedHeight)

			c := NewClient(log.NewNopLogger(), next, lc)
			h := height
			_, err := c.BlockResults(ctx, &h)

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				lc.AssertCalled(t, "VerifyLightBlockAtHeight", mock.Anything, height, mock.Anything)
			}
		})
	}
}

// TestABCIQueryVerificationHeight verifies that ABCIQueryWithOptions anchors the
// value proof to the trusted header at the response height (same-block
// execution), not the header at height+1.
func TestABCIQueryVerificationHeight(t *testing.T) {
	const respHeight = int64(7)
	appHash := tmbytes.HexBytes("app-hash-for-height-7")

	ctx := context.Background()

	next := &rpcmock.Client{}
	next.On("ABCIQueryWithOptions", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&coretypes.ResultABCIQuery{
			Response: abci.ResponseQuery{
				Code:   0,
				Key:    []byte("key"),
				Value:  []byte("value"),
				Height: respHeight,
				ProofOps: &tmcrypto.ProofOps{
					Ops: []tmcrypto.ProofOp{{Type: "noop", Key: []byte("key")}},
				},
			},
		}, nil)

	var queriedHeight int64
	lc := &lcmock.LightClient{}
	lc.On("VerifyLightBlockAtHeight", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			queriedHeight = args.Get(1).(int64)
		}).
		Return(headerLightBlock(respHeight, appHash, nil), nil)

	c := NewClient(log.NewNopLogger(), next, lc,
		KeyPathFn(func(_ string, key []byte) (merkle.KeyPath, error) {
			return merkle.KeyPath{}.AppendKey(key, merkle.KeyEncodingURL), nil
		}))

	// The stub proof will not verify, but by then the light client has already
	// been asked for the trusted header at a specific height, which is the
	// behavior under test.
	_, _ = c.ABCIQueryWithOptions(ctx, "/store/x/key", []byte("key"),
		rpcclient.ABCIQueryOptions{Height: respHeight, Prove: true})

	require.Equal(t, respHeight, queriedHeight,
		"value proof must be anchored to the header at the response height, not height+1")
}

// TestPrimaryResponsesMustMatchTheTrustedBlockCompletely pins that the proxy
// checks a primary's block, header and block meta against every field of the
// trusted light block. The header hash does not cover CoreChainLockedHeight, so a
// response sharing it can still carry other data.
func TestPrimaryResponsesMustMatchTheTrustedBlockCompletely(t *testing.T) {
	block := types.MakeBlock(10, nil, &types.Commit{}, nil)
	block.Header = *factory.MakeHeader(t, &block.Header)
	block.CoreChainLockedHeight = 5
	block.CoreChainLock = &types.CoreChainLock{
		CoreBlockHeight: 5, CoreBlockHash: factory.RandomHash(), Signature: make([]byte, 96),
	}
	require.NoError(t, block.ValidateBasic())
	trustedHeader := block.Header
	trusted := &types.LightBlock{SignedHeader: &types.SignedHeader{
		Header: &trustedHeader,
		Commit: &types.Commit{Height: block.Height, BlockID: block.BlockID(nil)},
	}}

	twin := types.MakeBlock(block.Height, nil, &types.Commit{}, nil)
	twin.Header = block.Header
	twin.CoreChainLockedHeight++
	require.Equal(t, block.Hash(), twin.Hash(), "the header hash does not cover CoreChainLockedHeight")

	// The chain lock is outside the header: a block with another one, or none,
	// keeps the trusted header and the hash but is a different block.
	otherLock := types.MakeBlock(block.Height, nil, &types.Commit{}, nil)
	otherLock.Header = block.Header
	otherLock.CoreChainLock = &types.CoreChainLock{
		CoreBlockHeight: 5, CoreBlockHash: factory.RandomHash(), Signature: make([]byte, 96),
	}
	require.NoError(t, otherLock.ValidateBasic())
	noLock := types.MakeBlock(block.Height, nil, &types.Commit{}, nil)
	noLock.Header = block.Header
	require.Equal(t, block.Hash(), otherLock.Hash(), "the header hash does not cover the chain lock")

	otherParts := trusted.Commit.BlockID
	otherParts.PartSetHeader = types.PartSetHeader{Total: 1, Hash: factory.RandomHash()}

	for name, tc := range map[string]struct {
		block         *types.Block
		blockID       types.BlockID
		wantBlockErr  bool
		wantHeaderErr bool
		bodyOnly      bool // only the block body differs; block metas carry no body
	}{
		"trusted block":                  {block: block, blockID: trusted.Commit.BlockID},
		"other core chain locked height": {block: twin, blockID: twin.BlockID(nil), wantBlockErr: true, wantHeaderErr: true},
		"other part set header":          {block: block, blockID: otherParts, wantBlockErr: true},
		"other chain lock, trusted IDs":  {block: otherLock, blockID: trusted.Commit.BlockID, wantBlockErr: true, bodyOnly: true},
		"no chain lock, trusted IDs":     {block: noLock, blockID: trusted.Commit.BlockID, wantBlockErr: true, bodyOnly: true},
		"other header, trusted blockID":  {block: twin, blockID: trusted.Commit.BlockID, wantBlockErr: true, wantHeaderErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			res := &coretypes.ResultBlock{BlockID: tc.blockID, Block: tc.block}
			meta := &types.BlockMeta{BlockID: tc.blockID, Header: tc.block.Header}
			next := &rpcmock.Client{}
			next.On("Block", mock.Anything, mock.Anything).Return(res, nil)
			next.On("BlockByHash", mock.Anything, mock.Anything).Return(res, nil)
			next.On("HeaderByHash", mock.Anything, mock.Anything).
				Return(&coretypes.ResultHeader{Header: &tc.block.Header}, nil)
			next.On("BlockchainInfo", mock.Anything, mock.Anything, mock.Anything).
				Return(&coretypes.ResultBlockchainInfo{LastHeight: block.Height, BlockMetas: []*types.BlockMeta{meta}}, nil)
			lc := &lcmock.LightClient{}
			lc.On("VerifyLightBlockAtHeight", mock.Anything, block.Height, mock.Anything).Return(trusted, nil)
			lc.On("TrustedLightBlock", block.Height).Return(trusted, nil)
			c := NewClient(log.NewNopLogger(), next, lc)
			height := block.Height

			_, err := c.Block(ctx, &height)
			assert.Equal(t, tc.wantBlockErr, err != nil, "Block: %v", err)
			_, err = c.BlockByHash(ctx, block.Hash())
			assert.Equal(t, tc.wantBlockErr, err != nil, "BlockByHash: %v", err)
			_, err = c.BlockchainInfo(ctx, height, height)
			assert.Equal(t, tc.wantBlockErr && !tc.bodyOnly, err != nil, "BlockchainInfo: %v", err)
			_, err = c.HeaderByHash(ctx, block.Hash())
			assert.Equal(t, tc.wantHeaderErr, err != nil, "HeaderByHash: %v", err)
		})
	}
}

// TestConsensusParamsValidation verifies that Client.ConsensusParams validates
// peer responses before querying the light client and checks the verified hash
// without panicking, rejecting FULL snapshots with missing proposer liveness
// durations while keeping v0-2 behavior unchanged.
func TestConsensusParamsValidation(t *testing.T) {
	const height = int64(10)
	const v2 = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	const v3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	types.SetMaxConsensusVersionForTesting(t, v3)

	var zero uint64
	v2Params := *types.DefaultConsensusParams()
	v2Params.Version.ConsensusVersion = v2
	v2Hash, err := v2Params.Hash()
	require.NoError(t, err)

	v3Valid := *types.DefaultConsensusParams()
	v3Valid.Version.ConsensusVersion = v3
	v3Valid.Validator.VotingPowerThreshold = &zero
	v3Valid.Timeout.ProposerHeartbeat = time.Second
	v3Valid.Timeout.ProposerSilence = 5 * time.Second
	v3Hash, err := v3Valid.Hash()
	require.NoError(t, err)

	v3MissingHeartbeat := v3Valid
	v3MissingHeartbeat.Timeout.ProposerHeartbeat = 0

	v3MissingSilence := v3Valid
	v3MissingSilence.Timeout.ProposerSilence = 0

	v3MissingBoth := v3Valid
	v3MissingBoth.Timeout.ProposerHeartbeat = 0
	v3MissingBoth.Timeout.ProposerSilence = 0

	testCases := []struct {
		name          string
		params        types.ConsensusParams
		trustedHash   tmbytes.HexBytes
		expectLCCall  bool
		wantErrSubstr string
	}{
		{
			name:         "v2 with omitted liveness durations succeeds",
			params:       v2Params,
			trustedHash:  v2Hash,
			expectLCCall: true,
		},
		{
			name:         "v3 complete snapshot succeeds",
			params:       v3Valid,
			trustedHash:  v3Hash,
			expectLCCall: true,
		},
		{
			name:          "v3 complete snapshot with mismatched hash fails",
			params:        v3Valid,
			trustedHash:   tmbytes.HexBytes("wrong-consensus-hash"),
			expectLCCall:  true,
			wantErrSubstr: "does not match trusted hash",
		},
		{
			name:          "v3 missing proposer heartbeat fails validation",
			params:        v3MissingHeartbeat,
			trustedHash:   v3Hash,
			wantErrSubstr: "must be greater than 0",
		},
		{
			name:          "v3 missing proposer silence fails validation",
			params:        v3MissingSilence,
			trustedHash:   v3Hash,
			wantErrSubstr: "must be greater than 0",
		},
		{
			name:          "v3 missing both liveness durations fails validation",
			params:        v3MissingBoth,
			trustedHash:   v3Hash,
			wantErrSubstr: "must be greater than 0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			next := &rpcmock.Client{}
			next.On("ConsensusParams", mock.Anything, mock.Anything).
				Return(&coretypes.ResultConsensusParams{
					BlockHeight:     height,
					ConsensusParams: tc.params,
				}, nil)

			lc := &lcmock.LightClient{}
			if tc.expectLCCall {
				lb := &types.LightBlock{
					SignedHeader: &types.SignedHeader{
						Header: &types.Header{
							Height:        height,
							ConsensusHash: tc.trustedHash,
						},
					},
				}
				lc.On("VerifyLightBlockAtHeight", mock.Anything, height, mock.Anything).Return(lb, nil)
			}

			c := NewClient(log.NewNopLogger(), next, lc)
			h := height

			var res *coretypes.ResultConsensusParams
			var callErr error
			require.NotPanics(t, func() {
				res, callErr = c.ConsensusParams(ctx, &h)
			})

			if tc.wantErrSubstr != "" {
				require.ErrorContains(t, callErr, tc.wantErrSubstr)
				assert.Nil(t, res)
				if !tc.expectLCCall {
					lc.AssertNotCalled(t, "VerifyLightBlockAtHeight", mock.Anything, mock.Anything, mock.Anything)
				}
				return
			}
			require.NoError(t, callErr)
			require.NotNil(t, res)
			assert.Equal(t, tc.params, res.ConsensusParams)
			lc.AssertCalled(t, "VerifyLightBlockAtHeight", mock.Anything, height, mock.Anything)
		})
	}
}
