package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/code"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	tmtypes "github.com/dashpay/tenderdash/proto/tendermint/types"
	tmversion "github.com/dashpay/tenderdash/proto/tendermint/version"
	"github.com/dashpay/tenderdash/types"
)

func newApp(t *testing.T) *Application {
	dir := filepath.Join(os.TempDir(), t.Name())
	cfg := kvstore.DefaultConfig(dir)

	app, err := NewApplication(cfg)
	require.NoError(t, err)

	t.Cleanup(func() {
		app.Close()
		os.RemoveAll(dir)
	})

	return app
}

func TestPrepareFinalize(t *testing.T) {
	ctx := context.TODO()

	height := int64(1)
	app := newApp(t)
	now := time.Now()

	const (
		key   = "my-tx"
		value = "abc"
		tx    = key + "=" + value
	)

	reqPrep := &abci.RequestPrepareProposal{
		MaxTxBytes: 1024000,
		Height:     height,
		Txs: [][]byte{
			[]byte(tx),
		},
		Time: now,
	}
	respPrep, err := app.PrepareProposal(ctx, reqPrep)
	require.NoError(t, err)

	txs := make([][]byte, 0, len(respPrep.TxRecords))
	bz := &bytes.Buffer{}
	for _, tx := range respPrep.TxRecords {
		if tx.Action != abci.TxRecord_REMOVED && tx.Action != abci.TxRecord_DELAYED {
			txs = append(txs, tx.Tx)
			n, err := bz.Write(tx.Tx)
			assert.NoError(t, err)
			assert.Len(t, tx.Tx, n)
		}
	}
	_, err = bz.Write([]byte(strconv.FormatInt(height, 10)))
	assert.NoError(t, err)

	hash := crypto.Checksum(bz.Bytes())
	reqFinalized := abci.RequestFinalizeBlock{
		Height: height,
		Hash:   hash,
		Block: &tmtypes.Block{
			Header: tmtypes.Header{
				AppHash: respPrep.AppHash,
				Time:    now,
			},
			Data: tmtypes.Data{Txs: txs},
		},
	}

	_, err = app.FinalizeBlock(ctx, &reqFinalized)
	require.NoError(t, err)

	respQuery, err := app.Query(ctx, &abci.RequestQuery{
		Data: []byte(key),
	})
	require.NoError(t, err)
	assert.Equal(t, code.CodeTypeOK, respQuery.Code, respQuery.Log)
	assert.EqualValues(t, []byte(value), respQuery.Value)
}

func TestExtendVoteInitialHeight(t *testing.T) {
	for _, height := range []int64{1, 1000} {
		t.Run(strconv.FormatInt(height, 10), func(t *testing.T) {
			app := newApp(t)
			ctx := context.Background()
			extended, err := app.ExtendVote(ctx, &abci.RequestExtendVote{Height: height})
			require.NoError(t, err)
			require.Equal(t, expectedVoteExtensions(height), extended.VoteExtensions)
			verified, err := app.VerifyVoteExtension(ctx, &abci.RequestVerifyVoteExtension{
				Height: height, VoteExtensions: extended.VoteExtensions,
			})
			require.NoError(t, err)
			require.Equal(t, abci.ResponseVerifyVoteExtension_ACCEPT, verified.Status)
		})
	}
}

func TestVerifyCommitVoteExtensions(t *testing.T) {
	app := newApp(t)
	expected := expectedVoteExtensions(1)

	resp, err := app.VerifyVoteExtension(context.Background(), &abci.RequestVerifyVoteExtension{
		Height: 1, VoteExtensions: expected,
	})
	require.NoError(t, err)
	require.Equal(t, abci.ResponseVerifyVoteExtension_ACCEPT, resp.Status)

	resp, err = app.VerifyVoteExtension(context.Background(), &abci.RequestVerifyVoteExtension{
		Height: 1, VoteExtensions: expected[:1],
	})
	require.NoError(t, err)
	require.Equal(t, abci.ResponseVerifyVoteExtension_REJECT, resp.Status)
}

func TestPrepareProposal(t *testing.T) {
	testCases := []struct {
		request       abci.RequestPrepareProposal
		expectTxCount int
	}{
		// valid
		{
			expectTxCount: 2, // one added due to vote extensions
			request: abci.RequestPrepareProposal{
				Height:     1,
				Time:       time.Now(),
				MaxTxBytes: 1024000,
				Txs: [][]byte{b64(`bG9hZC0zMT1Fd3FuaUNTVlNwWXdBZFI0MGZXbVZJam1qWjR5M0JMdFY3cjVWRUVjaXE2bjlzYVVaY2gzdlZYY3g1MU9STXFpRE1RSVZxSjRCdDlDbzB3NEEySTloT0pvR
nRWcmFmaGdQMk1SOEw3djRscHFYdnQ5dTFZcXFpa0dMOTRCbUZBZk14RVBlVUE0ckxMN1ExSW5KVHJQVUM5akFwUjRDTmNGc1dpSGREMXlWaEFUdjl0c0JjTFhtS043c3BXWmEx
c092bXcyMXB6YkVubm9qYzZoM1ZTMWlyZFkzdnptOGhGVFlSTGhTZFI4SFBYd0U1U2xaYUNHVkF6ODBNbVFsazA3WmF2dTNrZmVibm1HQ1J2cUZRYk9FaDF4UVQwWWw5VW1yenh
0V3YyYjJXbDV5TXVlajBKRzdXczFFV2dUQmlkSEZsM1RhOVBpREZ0WHp0cGdWeGlyMjc4d080S1M2Nmd0M1EweGdRTVJiVTg2UURTNE5pbVNGOVNrNmNkNnJjV3VQWldmMEU5dm
4yaWF2aXI5NEFNNjlHRER4ZW51cndwMWNweHUyUzRReEd1dFZObm1WdVNtUzBVSjUzS1haNDhLVWx3TE9GRjVDaURXTW9WSUo4MGdxSFhzdEpCTWRUVWhobUkzZEdIbDA2bnFtV
XBSZUFOcEtudzBXdEk1dHZMcHJxbWhpTkxocExaQmpKYUdWNDVtSENZOWxVbVFWT0hJeUhvbFVTbWw3RWtyQXpHQjdjNG1QNnRHcUJucHNkcDZNV1B6ZjlvbVV3aDlmZnlwUERj
V1ZMbHhjR0xmSzE1czlhVER1ZkVuQlFlSWFUb0hDVFA2Ykd1dXc4eHE0Zlpjcms1WXlCVDNDODVKU2ptek1ESTFOSkd6cXVtWGJIVzBzVnloRjZBY2FkSmJDMVRyUks1dlRXdGR
CRTh3SnZkYXlCMXJIckh4cEQ1MVdJb3AwUUlPTElkNWZxRm5UYlV6RG9WS0JqbDQ3WVo3S2NKTlJVZGRxenQwa1NrMU01OU5HTWozekQxcHptRmxUQWFrZmJtTjdMR1I2cklTWF
JlV2MyNEVGNWhEd2p2WVpOZXU3aUV1VHEzTUt4ZUN0Q3pFelFYU1p2T1BBVDFLeXZ2WlVVV1hpaUl1c09zRmFEeUFkODZMdVZNd0tLbEVwRVBxRFI0UXBlRGVvYnNYbnRDOW1QW
jlUczRFT1lEWnkxVjNuWlRpOUFWOUkxSEF2RVo4b1ZVTW9OcUtIVUxpSFNPc2lNZFdJTFRoQVVmZU1yTGhVN25DekJIem81R3Jmb2dGZTdYQ2hib2puV1p1VXFOMGhxSWFHZEJl
Ym1saWRueGJDSmpZdXBUTkNNdFpMcUdC`)},
				LocalLastCommit: abci.CommitInfo{
					ThresholdVoteExtensions: []*tmtypes.VoteExtension{
						{
							Type:      tmtypes.VoteExtensionType_THRESHOLD_RECOVER,
							Extension: b64("dGhyZXNob2xkLTI="),
							Signature: b64(`iLtq+qk8Rg5Y7bT0lMS+d3BC3RaxBstC7PnFOFESzu/F0il9zo+eR7MWlwsHlctMGR6sG0AgdJ/FdIySA3ueiwUc
							7gG50RjMBgjbb/4ogADm/ON3N9aLFwAABzD+523p`),
						},
					},
				},
			},
		},
		// too many txs
		{
			expectTxCount: 5,
			request: abci.RequestPrepareProposal{
				Height:     1,
				Time:       time.Now(),
				MaxTxBytes: 32,
				Txs: [][]byte{
					{1, 2, 3, 4, 5, 6, 7, 8}, // 8 bytes
					{2, 2, 3, 4, 5, 6, 7, 8}, // 8+8=16 bytes
					{3, 2, 3, 4, 5, 6, 7, 8}, // 16+8=24 bytes
					{4, 2, 3, 4, 5, 6, 7},    // 24+7=31 bytes
					{5, 2, 3, 4, 5, 6, 7, 8}, // 31+8=39 bytes - this one does not fit
					{6},                      // 31+1=32 bytes - this one fits
					{7},                      // 32+1=33 bytes - this one does not fit
				},
				LocalLastCommit: abci.CommitInfo{},
			},
		},
	}
	ctx := context.TODO()

	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			app := newApp(t)
			respPrep, err := app.PrepareProposal(ctx, &tc.request)
			require.NoError(t, err)
			assert.NotEmpty(t, respPrep.AppHash)

			txCount := 0
			for _, tx := range respPrep.TxRecords {
				if tx.Action != abci.TxRecord_REMOVED && tx.Action != abci.TxRecord_DELAYED {
					txCount++
				} else {
					t.Logf("removed or delayed tx: %+v", tx)
				}
			}
			assert.Equal(t, tc.expectTxCount, txCount)
		})
	}

}
func b64(s string) []byte {
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "\t", "")
	bz, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic("cannot base64-decode '" + s + "': " + err.Error())
	}
	return bz
}

func TestPrepareProposalKeepsWitnesses(t *testing.T) {
	app := newApp(t)
	witness := []byte("witness")
	resp, err := app.PrepareProposal(context.TODO(), &abci.RequestPrepareProposal{
		Height:     1,
		Time:       time.Now(),
		MaxTxBytes: 1024,
		Txs:        [][]byte{[]byte("a=1"), []byte("b=2")},
		Witnesses:  [][]byte{nil, witness},
	})
	require.NoError(t, err)
	require.Len(t, resp.TxRecords, 2)
	assert.Empty(t, resp.TxRecords[0].Witness)
	assert.Equal(t, witness, resp.TxRecords[1].Witness)
}

// genesisParamsConfig returns the genesis_consensus_params value of a CONSENSUS_VERSION_2
// genesis with non-default evidence and block limits, as the runner writes it.
func genesisParamsConfig(t *testing.T) (types.ConsensusParams, string) {
	genesis := *types.DefaultConsensusParams()
	genesis.Validator.PubKeyTypes = append(genesis.Validator.PubKeyTypes, types.ABCIPubKeyTypeBLS12381)
	genesis.Version.ConsensusVersion = 2
	genesis.Evidence.MaxAgeNumBlocks = 7
	genesis.Evidence.MaxAgeDuration = 500 * time.Millisecond
	genesis.Evidence.MaxBytes = 52428
	genesis.Block.MaxBytes = 262144
	pb := genesis.ToProto()
	bz, err := pb.Marshal()
	require.NoError(t, err)
	return genesis, base64.StdEncoding.EncodeToString(bz)
}

func TestConsensusVersion3UpdateIsComplete(t *testing.T) {
	genesis, encoded := genesisParamsConfig(t)
	cfg := kvstore.DefaultConfig(t.TempDir())
	cfg.ConsensusVersionUpdates = map[string]int32{"1": 3}
	cfg.GenesisConsensusParams = encoded
	cfg.MaxWitnessBytes = 1048576
	cfg.WitnessRetention = 5
	app, err := NewApplication(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = app.Close() })

	resp, err := app.PrepareProposal(context.Background(), &abci.RequestPrepareProposal{
		Height:     1,
		Time:       time.Now(),
		MaxTxBytes: 1024,
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ConsensusParamUpdates)
	require.NotNil(t, resp.ConsensusParamUpdates.Version)
	assert.EqualValues(t, 3, resp.ConsensusParamUpdates.Version.ConsensusVersion)
	require.NotNil(t, resp.ConsensusParamUpdates.Block)
	assert.EqualValues(t, 1048576, resp.ConsensusParamUpdates.Block.MaxWitnessBytes)
	assert.EqualValues(t, 5, resp.ConsensusParamUpdates.Block.WitnessRetention)

	require.NoError(t, genesis.ValidateActivation(resp.ConsensusParamUpdates))
	merged := genesis.UpdateConsensusParams(resp.ConsensusParamUpdates)
	require.NoError(t, merged.ValidateConsensusParams())
	require.NoError(t, genesis.ValidateUpdate(merged))
	// Activation changes only the version, the durations, the witness fields and
	// an unset voting threshold (explicit 0 for the quorum default).
	assert.Equal(t, genesis.Evidence, merged.Evidence)
	assert.Equal(t, genesis.Block.MaxBytes, merged.Block.MaxBytes)
	assert.Equal(t, genesis.Validator.PubKeyTypes, merged.Validator.PubKeyTypes)
	require.NotNil(t, merged.Validator.VotingPowerThreshold)
	assert.Zero(t, *merged.Validator.VotingPowerThreshold)
}

func TestConsensusVersion3UpdateRequiresGenesisParams(t *testing.T) {
	cfg := kvstore.DefaultConfig(t.TempDir())
	cfg.ConsensusVersionUpdates = map[string]int32{"1": 3}
	_, err := NewApplication(cfg)
	require.ErrorContains(t, err, "genesis_consensus_params")
}

// witnessEnvelope returns a version-1 envelope of body committing to witness.
func witnessEnvelope(witness []byte, body string) []byte {
	hash := sha256.Sum256(witness)
	tx := append([]byte{types.EnvelopeMarker, types.EnvelopeVersion1}, hash[:]...)
	return append(tx, body...)
}

// witnessProposal returns a ProcessProposal request for a block with a sidecar:
// one envelope and its witness.
func witnessProposal(t *testing.T) abci.RequestProcessProposal {
	witness := []byte("witness-bytes")
	tx := witnessEnvelope(witness, "a=1")
	require.NoError(t, types.ValidateWitnessPair(tx, witness))
	return abci.RequestProcessProposal{
		Height:               1,
		Time:                 time.Now().UTC(),
		Version:              &tmversion.Consensus{Block: 14, App: kvstore.ProtocolVersion},
		Txs:                  [][]byte{tx},
		Witnesses:            [][]byte{witness},
		WitnessPartSetHeader: &tmtypes.PartSetHeader{Total: 1, Hash: crypto.Checksum(witness)},
	}
}

func newAppFactory(t *testing.T, mode string) func() (abci.Application, error) {
	return func() (abci.Application, error) {
		cfg := kvstore.DefaultConfig(t.TempDir())
		cfg.WitnessMode = mode
		a, err := NewApplication(cfg)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = a.Close() })
		return a, nil
	}
}

func TestWitnessRejectMode(t *testing.T) {
	app, err := newAppFactory(t, "reject")()
	require.NoError(t, err)
	req := witnessProposal(t)

	// Plain tx without witness is accepted.
	checkPlain, err := app.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: []byte("a=1")})
	require.NoError(t, err)
	assert.Zero(t, checkPlain.Code)

	// An envelope with its witness is explicitly rejected.
	checkWitness, err := app.CheckTx(context.Background(), &abci.RequestCheckTx{
		Tx:      req.Txs[0],
		Witness: req.Witnesses[0],
	})
	require.NoError(t, err)
	assert.NotZero(t, checkWitness.Code)

	// A block with a sidecar is rejected alike with witnesses supplied or omitted.
	err = VerifyWitnessOmissionDeterminism(context.Background(), newAppFactory(t, "reject"), req,
		&abci.RequestExtendVote{Height: 1}, [][]byte{nil})
	require.NoError(t, err)
	procResp, err := app.ProcessProposal(context.Background(), &req)
	require.NoError(t, err)
	assert.Equal(t, abci.ResponseProcessProposal_REJECT, procResp.Status)
}

// witnessIgnoringApp answers every ProcessProposal as if witnesses were omitted.
type witnessIgnoringApp struct{ abci.Application }

func (a witnessIgnoringApp) ProcessProposal(ctx context.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	r := *req
	r.Witnesses, r.WitnessesOmitted = nil, true
	return a.Application.ProcessProposal(ctx, &r)
}

func TestVerifyWitnessOmissionDeterminism(t *testing.T) {
	req := witnessProposal(t)
	extReq := &abci.RequestExtendVote{Height: 1}
	// The envelope without its witness does not match.
	mismatched := [][]byte{nil}

	err := VerifyWitnessOmissionDeterminism(context.Background(), newAppFactory(t, "allow"), req, extReq, mismatched)
	require.NoError(t, err)

	ignoring := func() (abci.Application, error) {
		a, err := newAppFactory(t, "allow")()
		return witnessIgnoringApp{a}, err
	}
	err = VerifyWitnessOmissionDeterminism(context.Background(), ignoring, req, extReq, mismatched)
	require.ErrorContains(t, err, "did not reject mismatched witnesses")
}
