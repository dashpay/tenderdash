//nolint:lll
package types

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

func TestGenesisBad(t *testing.T) {
	type testCase struct {
		jsonBlob            []byte
		expectErrorContains string
	}
	// test some bad ones from raw json
	testCases := []testCase{
		{ // empty
			nil,
			"unexpected end of JSON input",
		},
		{ // junk
			[]byte{1, 1, 1, 1, 1},
			"invalid character '\\x01' looking for beginning of value",
		},
		{ // empty
			[]byte(`{}`),
			"genesis doc must include non-empty chain_id",
		},
		{ // invalid validator
			[]byte(`{"chain_id":"mychain","validators":[{}],"validator_quorum_type":100}`),
			"the genesis file cannot contain validators with no voting power",
		},
		{ // negative initial height
			[]byte(`{"chain_id":"chain","initial_height":"-1"}`),
			"initial_height cannot be negative (got -1)",
		},
		{ // missing pub_key type
			[]byte(`{
			"validator_quorum_threshold_public_key": {
				"type": "tendermint/PubKeyBLS12381",
				"value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"
			},
			"validators":[
				{"pub_key":{"value":"AT/+aaL1eB0477Mud9JMm8Sh8BIvOYlPGC9KkIUmFaE="},
				"power":10,
				"name":"",
				"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
			}]}`,
			), "unknown type tag for *crypto.PubKey: \"\""},
		{ // missing threshold_public_key
			[]byte(`{
			"chain_id":"test",
			"validators":[{
				"pub_key":{"type": "tendermint/PubKeyBLS12381","value":"AT/+aaL1eB0477Mud9JMm8Sh8BIvOYlPGC9KkIUmFaE="},
				"power":10,
				"name":"",
				"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
			}],
			"validator_quorum_type":100}`,
			), "the threshold public key must be set if there are validators"},
		{ // missing threshold_public_key key type
			[]byte(`{
				"validator_quorum_threshold_public_key": {"value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
				"validators":[
					{"pub_key":{"value":"AT/+aaL1eB0477Mud9JMm8Sh8BIvOYlPGC9KkIUmFaE="},
					"power":10,
					"name":"",
					"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
				}]}`,
			), "unknown type tag for *crypto.PubKey: \"\""},
		{ // missing chain_id
			[]byte(`{
				"validators":[{
					"pub_key":{"type": "tendermint/PubKeyBLS12381","value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
					"power":10,
					"name":"",
					"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
				}]}`,
			), "genesis doc must include non-empty chain_id"},
		{ // too big chain_id
			[]byte(
				`{"chain_id": "Lorem ipsum dolor sit amet, consectetuer adipiscing",
				"validators": [
					{"pub_key":{"type": "tendermint/PubKeyBLS12381","value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
					"power":10,
					"name":"",
					"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
				}]}`,
			), "chain_id in genesis doc is too long"},
		{ // missing pro_tx_hash
			[]byte(`{
				"chain_id":"mychain",
				"validator_quorum_threshold_public_key":{"type": "tendermint/PubKeyBLS12381","value":"F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
				"validator_quorum_hash":"43FF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C4CC",
				"validator_quorum_type":100,
				"validators":[{
					"address": "A",
					"pub_key":{"type":"tendermint/PubKeyEd25519","value":"AT/+aaL1eB0477Mud9JMm8Sh8BIvOYlPGC9KkIUmFaE="},
					"power":10,
					"name":""
				}]}`,
			), "validators must all contain a pro_tx_hash"},
		{ // missing quorum_hash
			[]byte(`{
			"genesis_time": "0001-01-01T00:00:00Z",
			"chain_id": "test-chain-QDKdJr",
			"initial_height": "1000",
            "initial_core_chain_locked_height": 3000,
			"consensus_params": null,
			"validators": [{
				"pub_key":{"type": "tendermint/PubKeyBLS12381","value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
				"power":100,
				"name":"",
				"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
			}],
			"validator_quorum_type":100,
			"validator_quorum_threshold_public_key":{
				"type": "tendermint/PubKeyBLS12381",
				"value":"F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"
			}}`), "the quorum hash must be base64-encoded and 32 bytes long"},
		{ // quorum_hash too short
			[]byte(`{
				"genesis_time": "0001-01-01T00:00:00Z",
				"chain_id": "test-chain-QDKdJr",
				"initial_height": "1000",
				"initial_core_chain_locked_height": 3000,
				"consensus_params": null,
				"validators": [{
					"pub_key":{"type": "tendermint/PubKeyBLS12381","value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
					"power":100,
					"name":"",
					"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
				}],
				"validator_quorum_threshold_public_key":{"type": "tendermint/PubKeyBLS12381","value":"F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
				"validator_quorum_type":100,
				"validator_quorum_hash": "MDEyMzQ1Njc4OTAxMjM0NTY3OA=="
				}`), "the quorum hash must be base64-encoded and 32 bytes long, is 19 byte"},
		{ // validator power is not an int
			jsonBlob: []byte(`{
			"chain_id":"mychain",
			"validators":[{
				"address": "A",
				"pub_key":{"type":"tendermint/PubKeyEd25519","value":"AT/+aaL1eB0477Mud9JMm8Sh8BIvOYlPGC9KkIUmFaE="},
				"power":"10",
				"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F",
				"name":""
			}],
			"validator_quorum_hash":"43FF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C4CC",
			"validator_quorum_threshold_public_key": {
				"type": "tendermint/PubKeyBLS12381",
				"value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"
			}}`,
			), expectErrorContains: "cannot unmarshal string into Go struct field genesisValidatorJSON.power of type int64"},
		{
			jsonBlob:            []byte(`{"chain_id": "test-chain-QDKdJr"}`),
			expectErrorContains: "validator_quorum_type: unsupported quorum type 0",
		},
		{
			// Rejected at the field the operator mistyped, not later in the block replayer.
			jsonBlob:            []byte(`{"chain_id": "test-chain-QDKdJr", "validator_quorum_type": 200}`),
			expectErrorContains: "validator_quorum_type: unsupported quorum type 200",
		},
	}

	for tcID, testCase := range testCases {
		t.Run(fmt.Sprintf("%02d", tcID)+": "+testCase.expectErrorContains, func(t *testing.T) {
			gdoc, err := GenesisDocFromJSON(testCase.jsonBlob)
			assert.ErrorContains(t, err, testCase.expectErrorContains, "%+v", gdoc)
		})

	}
}

func TestGenesisCorrect(t *testing.T) {
	type testCase struct {
		name   string
		genDoc string
	}

	testCases := []testCase{
		{
			"minimal genesis file",
			`{
				"chain_id": "test-chain-QDKdJr",
				"validator_quorum_type":100
			}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := GenesisDocFromJSON([]byte(tc.genDoc))
			assert.NoError(t, err, "test %s failed for json: %s", tc.name, tc.genDoc)

		})
	}
}

func TestBasicGenesisDoc(t *testing.T) {
	// test a good one by raw json
	//
	// The timeout block below deliberately carries "commit" and
	// "bypass_commit_timeout", two consensus parameters that no longer exist.
	// They pin the guarantee that a genesis file written for an older release
	// still loads, because unknown keys are ignored rather than rejected.
	// Do not remove them.
	appState := base64.StdEncoding.AppendEncode(nil, []byte(`{"account_owner": "Bob"}`))
	genDocBytes := []byte(fmt.Sprintf(
		`{
			"genesis_time": "0001-01-01T00:00:00Z",
			"chain_id": "test-chain-QDKdJr",
			"initial_height": "1000",
            "initial_core_chain_locked_height": 3000,
			"validators": [{
				"pub_key":{"type": "tendermint/PubKeyBLS12381","value": "F5BjXeh0DppqaxX7a3LzoWr6CXPZcZeba6VHYdbiUCxQ23b00mFD8FRZpCz9Ug1E"},
				"power":100,
				"name":"",
				"pro_tx_hash":"51BF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C45F"
			}],
			"validator_quorum_threshold_public_key": {
				"type": "tendermint/PubKeyBLS12381",
				"value": "rK8dtUyUYi5wCgjEFL2t8AKRfhbVnCu2C3cchusRyWfkapjRX6Wc2FL5fvJkahq6"
			},
			"validator_quorum_hash":"43FF39CC1F41B9FC63DFA5B1EDF3F0CA3AD5CAFAE4B12B4FE9263B08BB50C4CC",
			"validator_quorum_type":100,
			"app_hash":"",
			"app_state":"%s",
			"consensus_params": {
				"synchrony":  {"precision": "1", "message_delay": "10"},
				"timeout": {
					"propose": "30000000000",
					"propose_delta": "50000000",
					"vote": "30000000000",
					"vote_delta": "50000000",
					"commit": "10000000000",
					"bypass_commit_timeout": false
				},
				"validator": {"pub_key_types":["ed25519"]},
				"block": {"max_bytes": "100"},
				"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
			}
		}`, appState,
	))
	legacyGenDoc, err := GenesisDocFromJSON(genDocBytes)
	require.NoError(t, err, "expected no error for good genDoc json")
	// The timeouts that still exist must survive alongside the removed keys:
	// tolerating the old keys is worthless if it costs the operator the values
	// they did set.
	assert.Equal(t, 30*time.Second, legacyGenDoc.ConsensusParams.Timeout.Propose)
	assert.Equal(t, 50*time.Millisecond, legacyGenDoc.ConsensusParams.Timeout.ProposeDelta)
	assert.Equal(t, 30*time.Second, legacyGenDoc.ConsensusParams.Timeout.Vote)
	assert.Equal(t, 50*time.Millisecond, legacyGenDoc.ConsensusParams.Timeout.VoteDelta)

	pubkey := bls12381.GenPrivKey().PubKey()
	// create a base gendoc from struct
	baseGenDoc := &GenesisDoc{
		ChainID:            "abc",
		Validators:         []GenesisValidator{{pubkey, 100, "myval", crypto.RandProTxHash()}},
		ThresholdPublicKey: pubkey,
		QuorumHash:         crypto.RandQuorumHash(),
		QuorumType:         btcjson.LLMQType_5_60,
	}
	genDocBytes, err = json.Marshal(baseGenDoc)
	assert.NoError(t, err, "error marshaling genDoc")

	// test base gendoc and check consensus params were filled
	genDoc, err := GenesisDocFromJSON(genDocBytes)
	assert.NoError(t, err, "expected no error for valid genDoc json")
	assert.NotNil(t, genDoc.ConsensusParams, "expected consensus params to be filled in")

	// check validator's proTxHash is filled
	assert.NotNil(t, genDoc.Validators[0].ProTxHash, "expected validator's proTxHash to be filled in")

	// create json with consensus params filled
	genDocBytes, err = json.Marshal(genDoc)
	assert.NoError(t, err, "error marshaling genDoc")
	genDoc, err = GenesisDocFromJSON(genDocBytes)
	require.NoError(t, err, "expected no error for valid genDoc json")

	// test with invalid consensus params
	genDoc.ConsensusParams.Block.MaxBytes = 0
	genDocBytes, err = json.Marshal(genDoc)
	assert.NoError(t, err, "error marshaling genDoc")
	_, err = GenesisDocFromJSON(genDocBytes)
	assert.Error(t, err, "expected error for genDoc json with block size of 0")

	// Genesis doc from raw json
	missingValidatorsTestCases := [][]byte{
		[]byte(`{"chain_id":"mychain","validator_quorum_type":100}`),                   // missing validators
		[]byte(`{"chain_id":"mychain","validator_quorum_type":100,"validators":[]}`),   // missing validators
		[]byte(`{"chain_id":"mychain","validator_quorum_type":100,"validators":null}`), // nil validator
	}

	for _, tc := range missingValidatorsTestCases {
		_, err := GenesisDocFromJSON(tc)
		assert.NoError(t, err)
	}
}

// A genesis whose only timeout entries are consensus parameters that no longer
// exist must load on the default timeouts instead of being rejected for the
// timeouts it does not set. The removed keys are dropped during decoding, so
// every timeout keeps the default it was decoded onto.
func TestGenesisDocFromJSON_OnlyRemovedTimeoutKeys(t *testing.T) {
	genDocBytes := []byte(`{
		"chain_id": "test-chain-removed-timeouts",
		"validator_quorum_type": 100,
		"consensus_params": {
			"synchrony": {"precision": "1", "message_delay": "10"},
			"timeout": {
				"commit": "10000000000",
				"bypass_commit_timeout": true
			},
			"validator": {"pub_key_types":["ed25519"]},
			"block": {"max_bytes": "100"},
			"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
		}
	}`)

	genDoc, err := GenesisDocFromJSON(genDocBytes)
	require.NoError(t, err)
	assert.Equal(t, DefaultTimeoutParams(), genDoc.ConsensusParams.Timeout)
	// The supplied consensus parameters must have been decoded, otherwise the
	// defaults above would only prove that the whole block was skipped.
	assert.EqualValues(t, 100, genDoc.ConsensusParams.Block.MaxBytes)
}

// A genesis written while consensus parameters carried an application version
// must still load. The key is ignored on decoding and not written back.
func TestGenesisDocFromJSON_IgnoresRemovedAppVersion(t *testing.T) {
	genDocBytes := []byte(`{
		"chain_id": "test-chain-removed-app-version",
		"validator_quorum_type": 100,
		"consensus_params": {
			"version": {"app_version": "5", "consensus": "1"},
			"synchrony": {"precision": "1", "message_delay": "10"},
			"validator": {"pub_key_types":["ed25519"]},
			"block": {"max_bytes": "100"},
			"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
		}
	}`)

	genDoc, err := GenesisDocFromJSON(genDocBytes)
	require.NoError(t, err)
	assert.EqualValues(t, 1, genDoc.ConsensusParams.Version.ConsensusVersion)

	encoded, err := json.Marshal(genDoc.ConsensusParams)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "app_version")
}

func TestGenesisSaveAs(t *testing.T) {
	tmpfile, err := os.CreateTemp(t.TempDir(), "genesis")
	require.NoError(t, err)
	defer os.Remove(tmpfile.Name())

	genDoc := randomGenesisDoc()

	// save
	err = genDoc.SaveAs(tmpfile.Name())
	require.NoError(t, err)
	stat, err := tmpfile.Stat()
	require.NoError(t, err)
	if err != nil && stat.Size() <= 0 {
		t.Fatalf("SaveAs failed to write any bytes to %v", tmpfile.Name())
	}

	err = tmpfile.Close()
	require.NoError(t, err)

	// load
	genDoc2, err := GenesisDocFromFile(tmpfile.Name())
	require.NoError(t, err)
	assert.EqualValues(t, genDoc2, genDoc)
	assert.Equal(t, genDoc2.Validators, genDoc.Validators)
}

func TestGenesisValidatorHash(t *testing.T) {
	genDoc := randomGenesisDoc()
	assert.NotEmpty(t, genDoc.ValidatorHash())
}

func randomGenesisDoc() *GenesisDoc {
	pubkey := bls12381.GenPrivKey().PubKey()
	return &GenesisDoc{
		GenesisTime:        tmtime.Now(),
		ChainID:            "abc",
		InitialHeight:      1000,
		Validators:         []GenesisValidator{{pubkey, DefaultDashVotingPower, "myval", crypto.RandProTxHash()}},
		ConsensusParams:    DefaultConsensusParams(),
		ThresholdPublicKey: pubkey,
		QuorumType:         100,
		QuorumHash:         crypto.RandQuorumHash(),
		AppHash:            []byte{1, 2, 3},
	}
}

// A genesis that starts at consensus version 3 or later must set the proposer
// liveness pair explicitly, so InitChain carries every duration. Older
// genesis files may still leave it unset.
func TestGenesisDocProposerLivenessRequiredFromVersion3(t *testing.T) {
	genesis := func(version, pair string) []byte {
		threshold := ""
		witness := ""
		if version == "3" || version == "4" {
			threshold = `, "threshold": 0`
			witness = `, "max_witness_bytes": "1048576", "witness_retention": "100"`
		}
		return []byte(`{
			"chain_id": "test-chain-liveness-pair",
			"validator_quorum_type": 100,
			"consensus_params": {
				"version": {"consensus": "` + version + `"},
				"synchrony": {"precision": "1", "message_delay": "10"},
				"timeout": {"propose": "3000000000", "propose_delta": "500000000", "vote": "1000000000", "vote_delta": "500000000"` + pair + `},
				"validator": {"pub_key_types":["ed25519"]` + threshold + `},
				"block": {"max_bytes": "100"` + witness + `},
				"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
			}
		}`)
	}
	const both = `, "proposer_heartbeat": "1000000000", "proposer_silence": "5000000000"`
	const pairErr = "proposer_heartbeat and proposer_silence"
	for _, tc := range []struct {
		version, pair, err string
	}{
		{"2", "", ""},
		{"2", `, "proposer_heartbeat": "1000000000"`, ""},
		{"3", both, ""},
		{"4", both, "unknown consensus version 4"},
		{"3", "", pairErr},
		{"3", `, "proposer_heartbeat": "1000000000"`, pairErr},
		{"3", `, "proposer_silence": "5000000000"`, pairErr},
	} {
		t.Run("v"+tc.version+tc.pair, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON(genesis(tc.version, tc.pair))
			if tc.err != "" {
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			// Nothing is filled in: the document keeps the values as written.
			if tc.pair == "" {
				assert.Zero(t, genDoc.ConsensusParams.Timeout.ProposerHeartbeat)
				assert.Zero(t, genDoc.ConsensusParams.Timeout.ProposerSilence)
			}
		})
	}
}

// A genesis that starts at consensus version 3 or later must set
// validator.threshold explicitly (0 for quorum default, positive for an
// override). Older genesis files may still leave it omitted.
func TestGenesisDocValidatorThresholdRequiredFromVersion3(t *testing.T) {
	genesis := func(version, threshold string) []byte {
		witness := ""
		if version == "3" || version == "4" {
			witness = `, "max_witness_bytes": "1048576", "witness_retention": "100"`
		}
		return []byte(`{
			"chain_id": "test-chain-validator-threshold",
			"validator_quorum_type": 100,
			"consensus_params": {
				"version": {"consensus": "` + version + `"},
				"synchrony": {"precision": "1", "message_delay": "10"},
				"timeout": {
					"propose": "3000000000",
					"propose_delta": "500000000",
					"vote": "1000000000",
					"vote_delta": "500000000",
					"proposer_heartbeat": "1000000000",
					"proposer_silence": "5000000000"
				},
				"validator": {"pub_key_types":["ed25519"]` + threshold + `},
				"block": {"max_bytes": "100"` + witness + `},
				"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
			}
		}`)
	}
	ptr := func(v uint64) *uint64 { return &v }

	for _, tc := range []struct {
		name, version, threshold, err string
		want                          *uint64
		roundTrip                     bool
	}{
		{"v0 omitted", "0", "", "", nil, false},
		{"v2 omitted", "2", "", "", nil, false},
		{"v2 zero", "2", `, "threshold": 0`, "", ptr(0), false},
		{"v2 positive", "2", `, "threshold": 150`, "", ptr(150), false},
		{"v3 omitted rejected", "3", "", "validator.threshold", nil, false},
		{"v3 null rejected", "3", `, "threshold": null`, "validator.threshold", nil, false},
		{"v3 zero accepted", "3", `, "threshold": 0`, "", ptr(0), true},
		{"v3 positive accepted", "3", `, "threshold": 150`, "", ptr(150), true},
		{"v4 omitted rejected before version limit", "4", "", "validator.threshold", nil, false},
		{"v4 null rejected before version limit", "4", `, "threshold": null`, "validator.threshold", nil, false},
		{"v4 zero fails only version limit", "4", `, "threshold": 0`, "unknown consensus version 4", nil, false},
		{"v4 positive fails only version limit", "4", `, "threshold": 150`, "unknown consensus version 4", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON(genesis(tc.version, tc.threshold))
			if tc.err != "" {
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, genDoc.ConsensusParams.Validator.VotingPowerThreshold)

			if tc.roundTrip {
				// Round-trip through JSON preserves explicit 0 vs positive.
				bz, err := json.Marshal(genDoc)
				require.NoError(t, err)
				reloaded, err := GenesisDocFromJSON(bz)
				require.NoError(t, err)
				assert.Equal(t, tc.want, reloaded.ConsensusParams.Validator.VotingPowerThreshold)
			}
		})
	}
}

// A genesis at consensus version 3 or later activates segregated witnesses, so
// it states both witness limits above 0; one below 3 keeps both at 0.
func TestGenesisDocWitnessLimitsRequiredFromVersion3(t *testing.T) {
	genesis := func(version, witness string) []byte {
		threshold := ""
		if version >= "3" {
			threshold = `, "threshold": 0`
		}
		return []byte(`{
			"chain_id": "test-chain-witness-limits",
			"validator_quorum_type": 100,
			"consensus_params": {
				"version": {"consensus": "` + version + `"},
				"timeout": {"propose": "3000000000", "propose_delta": "500000000", "vote": "1000000000", "vote_delta": "500000000",
					"proposer_heartbeat": "1000000000", "proposer_silence": "5000000000"},
				"validator": {"pub_key_types":["ed25519"]` + threshold + `},
				"block": {"max_bytes": "100"` + witness + `},
				"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
			}
		}`)
	}
	const (
		both      = `, "max_witness_bytes": "1048576", "witness_retention": "100"`
		bytesOnly = `, "max_witness_bytes": "1048576"`
		retOnly   = `, "witness_retention": "100"`
		zeros     = `, "max_witness_bytes": "0", "witness_retention": "0"`
	)
	for _, tc := range []struct {
		name, version, witness, err string
	}{
		{"v2 without limits", "2", "", ""},
		{"v2 with zero limits", "2", zeros, ""},
		{"v3 with both", "3", both, ""},
		{"v3 without limits", "3", "", "block.max_witness_bytes, block.witness_retention"},
		{"v3 with zero limits", "3", zeros, "block.max_witness_bytes, block.witness_retention"},
		{"v3 without retention", "3", bytesOnly, "missing: block.witness_retention"},
		{"v3 without max witness bytes", "3", retOnly, "missing: block.max_witness_bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON(genesis(tc.version, tc.witness))
			if tc.err != "" {
				require.ErrorContains(t, err, "must set block witness limits above 0")
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			if tc.version < "3" {
				assert.Zero(t, genDoc.ConsensusParams.Block.MaxWitnessBytes)
				assert.Zero(t, genDoc.ConsensusParams.Block.WitnessRetention)
			}
		})
	}
}

// A complete genesis at consensus version 3 loads with an explicit
// validator.threshold (0 quorum default or positive override), commits its
// params by the full hash, and InitChain carries every group, duration and the
// threshold. A synchrony group left out or stated empty is filled with
// defaults when the genesis loads, a stated message_delay alone keeps the
// default precision, and a stated zero precision fails validation; omitting
// validator.threshold is rejected, and a full v3 InitChain snapshot without an
// explicit threshold is rejected by ValidateActivation.
func TestGenesisDocCompleteVersion3(t *testing.T) {
	genesis := func(synchrony, threshold string) []byte {
		return []byte(`{
			"chain_id": "test-chain-version-3",
			"validator_quorum_type": 100,
			"consensus_params": {
				"version": {"consensus": "3"},` + synchrony + `
				"timeout": {"propose": "3000000000", "propose_delta": "500000000", "vote": "1000000000", "vote_delta": "500000000",
					"proposer_heartbeat": "1000000000", "proposer_silence": "5000000000"},
				"validator": {"pub_key_types":["bls12381"]` + threshold + `},
				"block": {"max_bytes": "100", "max_witness_bytes": "1048576", "witness_retention": "100"},
				"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
			}
		}`)
	}
	stated := SynchronyParams{Precision: 1, MessageDelay: 10}
	delayOnly := SynchronyParams{Precision: DefaultSynchronyParams().Precision, MessageDelay: 3 * time.Second}
	for _, tc := range []struct {
		name          string
		synchrony     string
		threshold     string
		wantThreshold uint64
		wantSynchrony SynchronyParams
		wantErr       string
	}{
		{"every group, zero threshold", `"synchrony": {"precision": "1", "message_delay": "10"},`, `, "threshold": 0`, 0, stated, ""},
		{"every group, positive threshold", `"synchrony": {"precision": "1", "message_delay": "10"},`, `, "threshold": 7`, 7, stated, ""},
		{"synchrony left out, zero threshold", "", `, "threshold": 0`, 0, DefaultSynchronyParams(), ""},
		{"synchrony stated empty, zero threshold", `"synchrony": {},`, `, "threshold": 0`, 0, DefaultSynchronyParams(), ""},
		{"synchrony message_delay only", `"synchrony": {"message_delay": "3000000000"},`, `, "threshold": 0`, 0, delayOnly, ""},
		{"synchrony stated zero precision", `"synchrony": {"precision": "0", "message_delay": "10"},`, `, "threshold": 0`, 0,
			SynchronyParams{}, "synchrony.Precision must be greater than 0"},
		{"every group, omitted threshold", `"synchrony": {"precision": "1", "message_delay": "10"},`, "", 0, SynchronyParams{}, "validator.threshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON(genesis(tc.synchrony, tc.threshold))
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			params := *genDoc.ConsensusParams
			require.EqualValues(t, 3, params.Version.ConsensusVersion)
			require.NotNil(t, params.Validator.VotingPowerThreshold)
			assert.Equal(t, tc.wantThreshold, *params.Validator.VotingPowerThreshold)
			assert.Equal(t, tc.wantSynchrony, params.Synchrony)

			hash, err := params.Hash()
			require.NoError(t, err)
			legacy, err := params.legacyHash()
			require.NoError(t, err)
			assert.NotEqual(t, legacy, hash, "version 3 params are committed by the full hash")

			request := params.ToProto()
			assert.NoError(t, ConsensusParams{}.ValidateActivation(&request),
				"InitChain carries every group, duration and threshold")

			request.Validator.XVotingPowerThreshold = nil
			assert.ErrorContains(t, ConsensusParams{}.ValidateActivation(&request),
				"missing: validator.voting_power_threshold")
		})
	}
}

// genesisWithParams returns a genesis whose consensus_params holds the given
// members, each a raw JSON value keyed by its group name. A value may continue
// with further `, "key": value` members to repeat a group.
func genesisWithParams(groups map[string]string) []byte {
	members := make([]string, 0, len(groups))
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		members = append(members, fmt.Sprintf("%q: %s", name, groups[name]))
	}
	return []byte(`{"chain_id": "test-chain-group-presence", "validator_quorum_type": 100,
		"consensus_params": {` + strings.Join(members, ", ") + `}}`)
}

// Genesis decoding applies the rule of presence of the consensus parameter
// commitment DIP: an omitted or null group takes its default, and a stated
// group replaces it, so a block, evidence, ABCI or validator member it omits
// is zero. Only the synchrony and timeout durations and the voting power
// threshold keep their default when omitted; a stated zero is validated and
// the error names the field. Repeated and differently cased groups merge as
// encoding/json merges them, and a later null group is a no-op.
func TestGenesisDocGroupPresence(t *testing.T) {
	threshold := func(v uint64) *uint64 { return &v }
	for _, tc := range []struct {
		name   string
		groups map[string]string
		// want adjusts the defaults to the expected decoded parameters.
		want func(cp *ConsensusParams)
		err  string
	}{
		{name: "every group omitted"},
		{name: "every group null", groups: map[string]string{"block": "null", "evidence": "null",
			"validator": "null", "version": "null", "synchrony": "null", "timeout": "null", "abci": "null"}},
		{name: "synchrony partial", groups: map[string]string{"synchrony": `{"precision": "7"}`},
			want: func(cp *ConsensusParams) { cp.Synchrony.Precision = 7 }},
		{name: "timeout heartbeat only", groups: map[string]string{"timeout": `{"proposer_heartbeat": "2000000000"}`},
			want: func(cp *ConsensusParams) { cp.Timeout.ProposerHeartbeat = 2 * time.Second }},
		{name: "synchrony zero precision", groups: map[string]string{"synchrony": `{"precision": "0"}`},
			err: "synchrony.Precision must be greater than 0"},
		{name: "timeout zero propose", groups: map[string]string{"timeout": `{"propose": "0"}`},
			err: "timeout.Propose must be greater than 0"},
		{name: "block max_bytes only", groups: map[string]string{"block": `{"max_bytes": "22020096"}`},
			want: func(cp *ConsensusParams) { cp.Block = BlockParams{MaxBytes: 22020096} }},
		{name: "block empty", groups: map[string]string{"block": "{}"},
			err: "block.MaxBytes must be greater than 0"},
		{name: "evidence without max_bytes",
			groups: map[string]string{"evidence": `{"max_age_num_blocks": "100", "max_age_duration": "10"}`},
			want:   func(cp *ConsensusParams) { cp.Evidence = EvidenceParams{MaxAgeNumBlocks: 100, MaxAgeDuration: 10} }},
		{name: "evidence without max_age_duration", groups: map[string]string{"evidence": `{"max_age_num_blocks": "100"}`},
			err: "evidence.MaxAgeDuration must be greater than 0"},
		{name: "validator threshold only", groups: map[string]string{"validator": `{"threshold": 0}`},
			err: "len(Validator.PubKeyTypes) must be greater than 0"},
		{name: "abci empty", groups: map[string]string{"abci": "{}"},
			want: func(cp *ConsensusParams) { cp.ABCI.RecheckTx = false }},
		{name: "abci explicit false", groups: map[string]string{"abci": `{"recheck_tx": false}`},
			want: func(cp *ConsensusParams) { cp.ABCI.RecheckTx = false }},
		{name: "block repeated with different case merges",
			groups: map[string]string{"block": `{"max_gas": "5"}, "BLOCK": {"max_bytes": "22020096"}`},
			want:   func(cp *ConsensusParams) { cp.Block = BlockParams{MaxBytes: 22020096, MaxGas: 5} }},
		{name: "abci then null", groups: map[string]string{"abci": `{}, "ABCI": null`},
			want: func(cp *ConsensusParams) { cp.ABCI.RecheckTx = false }},
		{name: "validator repeated keeps threshold",
			groups: map[string]string{"validator": `{"pub_key_types": ["ed25519", "bls12381"], "threshold": 5},
				"Validator": {"pub_key_types": ["bls12381"]}`},
			want: func(cp *ConsensusParams) {
				cp.Validator = ValidatorParams{PubKeyTypes: []string{"bls12381"}, VotingPowerThreshold: threshold(5)}
			}},
		// A repeated key list is decoded afresh, so a null key does not keep
		// the key type stated before it.
		{name: "validator key list repeated with null key",
			groups: map[string]string{"validator": `{"pub_key_types": ["bls12381"]}, "validator": {"pub_key_types": [null]}`},
			err:    "params.Validator.PubKeyTypes[0], , is an unknown pubkey type"},
		{name: "validator key list of wrong type", groups: map[string]string{"validator": `{"pub_key_types": "bls12381"}`},
			err: "validator.pub_key_types"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON(genesisWithParams(tc.groups))
			if tc.err != "" {
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			want := DefaultConsensusParams()
			if tc.want != nil {
				tc.want(want)
			}
			assert.Equal(t, want, genDoc.ConsensusParams)
		})
	}
}

// A null consensus_params discards everything decoded before it, while a
// repeated object merges into the earlier one.
func TestGenesisDocConsensusParamsRepeated(t *testing.T) {
	const v3 = `{
		"version": {"consensus": "3"},
		"timeout": {"proposer_heartbeat": "1000000000", "proposer_silence": "5000000000"},
		"validator": {"pub_key_types": ["bls12381"], "threshold": 0},
		"block": {"max_bytes": "22020096", "max_witness_bytes": "1048576", "witness_retention": "100"}
	}`
	for _, tc := range []struct {
		name, earlier string
		wantPrecision time.Duration
		wantRecheckTx bool
	}{
		{"null resets", `{"synchrony": {"precision": "0"}, "abci": {}}, "consensus_params": null`,
			DefaultSynchronyParams().Precision, true},
		{"object merges", `{"synchrony": {"precision": "7"}, "abci": {}}`, 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON([]byte(`{"chain_id": "test-chain-repeated-params",
				"validator_quorum_type": 100,
				"consensus_params": ` + tc.earlier + `, "Consensus_Params": ` + v3 + `}`))
			require.NoError(t, err)
			cp := genDoc.ConsensusParams
			assert.Equal(t, tc.wantPrecision, cp.Synchrony.Precision)
			assert.Equal(t, tc.wantRecheckTx, cp.ABCI.RecheckTx)
			// Evidence is omitted, so it keeps its default at version 3 too.
			assert.Equal(t, DefaultEvidenceParams(), cp.Evidence)
		})
	}
}

// A genesis document encodes its consensus params as ConsensusParams does and
// decodes them back unchanged, zero, false and nil members included.
func TestGenesisDocConsensusParamsRoundTrip(t *testing.T) {
	v3 := DefaultConsensusParams()
	v3.Version.ConsensusVersion = 3
	v3.Validator.VotingPowerThreshold = new(uint64)
	v3.Timeout.ProposerHeartbeat, v3.Timeout.ProposerSilence = time.Second, 5*time.Second
	v3.Block.MaxWitnessBytes, v3.Block.WitnessRetention = 1048576, 100
	v3.ABCI.RecheckTx = false
	v3.Evidence.MaxBytes = 0

	for name, params := range map[string]*ConsensusParams{"v3": v3, "zero": {}} {
		t.Run(name, func(t *testing.T) {
			bz, err := json.Marshal(GenesisDoc{ChainID: "test-chain-round-trip", ConsensusParams: params})
			require.NoError(t, err)

			var encoded struct {
				ConsensusParams json.RawMessage `json:"consensus_params"`
			}
			require.NoError(t, json.Unmarshal(bz, &encoded))
			want, err := json.Marshal(params)
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(encoded.ConsensusParams))

			var decoded GenesisDoc
			require.NoError(t, json.Unmarshal(bz, &decoded))
			assert.Equal(t, params, decoded.ConsensusParams)
		})
	}
}

// The genesis files dashmate renders for a new node must keep resolving to
// these parameters: a node that resolves others does not agree with its network.
// The documents are the merged defaults of dashpay/platform
// packages/dashmate/configs/defaults, with the keys Tenderdash ignores.
func TestGenesisDocDashmateConsensusParams(t *testing.T) {
	const common = `
		"block": {"max_bytes": "2097152", "max_gas": "57631392000", "time_iota_ms": "5000"},
		"validator": {"pub_key_types": ["bls12381"]},
		"abci": {"recheck_tx": true},`
	const base = common + `
		"evidence": {"max_age": "100000", "max_age_num_blocks": "100000", "max_age_duration": "172800000000000"},
		"timeout": {"propose": "50000000000", "propose_delta": "5000000000", "vote": "10000000000", "vote_delta": "1000000000"},
		"synchrony": {"message_delay": "70000000000", "precision": "1000000000"}`
	const testnet = common + `
		"evidence": {"max_age": "100000", "max_age_num_blocks": "100000", "max_age_duration": "172800000000000", "max_bytes": "512000"},
		"timeout": {"propose": "30000000000", "propose_delta": "1000000000", "vote": "2000000000", "vote_delta": "500000000",
			"commit": "0", "bypass_commit_timeout": false},
		"synchrony": {"message_delay": "32000000000", "precision": "500000000"},
		"version": {"app_version": "1", "consensus": "0"}`

	// Every value is written out, so a changed default cannot move both sides.
	wantBase := ConsensusParams{
		Block:     BlockParams{MaxBytes: 2097152, MaxGas: 57631392000},
		Evidence:  EvidenceParams{MaxAgeNumBlocks: 100000, MaxAgeDuration: 48 * time.Hour, MaxBytes: 0},
		Validator: ValidatorParams{PubKeyTypes: []string{"bls12381"}},
		Synchrony: SynchronyParams{Precision: time.Second, MessageDelay: 70 * time.Second},
		Timeout:   TimeoutParams{Propose: 50 * time.Second, ProposeDelta: 5 * time.Second, Vote: 10 * time.Second, VoteDelta: time.Second},
		ABCI:      ABCIParams{RecheckTx: true},
	}
	wantTestnet := wantBase
	wantTestnet.Evidence.MaxBytes = 512000
	wantTestnet.Synchrony = SynchronyParams{Precision: 500 * time.Millisecond, MessageDelay: 32 * time.Second}
	wantTestnet.Timeout = TimeoutParams{Propose: 30 * time.Second, ProposeDelta: time.Second, Vote: 2 * time.Second, VoteDelta: 500 * time.Millisecond}

	for _, tc := range []struct {
		chainID        string
		quorumType     btcjson.LLMQType
		params         string
		want           ConsensusParams
		activationHash string
	}{
		{"evo1", btcjson.LLMQType_100_67, base + `, "version": {"app_version": "1"}`, wantBase,
			"b70bc006b06c08313954c2d19cc8e748b86d6e70cdae419ccdbec2f9cfd29e37"},
		{"dash-testnet-51", btcjson.LLMQType_25_67, testnet, wantTestnet,
			"5ed2b564420605f0159f08f75679e210366a13c2767048881de78bc58bf17930"},
		{"dashmate_local_1", btcjson.LLMQType_TEST_PLATFORM, base, wantBase, ""},
	} {
		t.Run(tc.chainID, func(t *testing.T) {
			genDoc, err := GenesisDocFromJSON(fmt.Appendf(nil,
				`{"chain_id": %q, "validator_quorum_type": %d, "consensus_params": {%s}}`, tc.chainID, tc.quorumType, tc.params))
			require.NoError(t, err)
			assert.Equal(t, tc.want, *genDoc.ConsensusParams)
			// At consensus version 0 the hash covers only the block limits, which
			// are the same on every network.
			assert.Equal(t, "B4D0A9E84951CADD77E296448003737176B25948ADF668AC6EC06926C81FAC86",
				genDoc.ConsensusParams.HashConsensusParams().String())

			if tc.activationHash == "" {
				return
			}
			t.Run("DrivePV16Activation", func(t *testing.T) {
				// Platform v15 raises the consensus version above the genesis value.
				current := *genDoc.ConsensusParams
				current.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)

				// Drive's PV16 activation snapshot uses the network's Dashmate timings.
				activation := ConsensusParams{
					Block: BlockParams{
						MaxBytes: 1_048_576, MaxGas: 57_631_392_000,
						MaxWitnessBytes: 1_048_576, WitnessRetention: 100_000,
					},
					Evidence:  EvidenceParams{MaxAgeNumBlocks: 100_000, MaxAgeDuration: 48 * time.Hour, MaxBytes: 0},
					Validator: ValidatorParams{PubKeyTypes: []string{"bls12381"}, VotingPowerThreshold: new(uint64)},
					Version:   VersionParams{ConsensusVersion: int32(tmproto.VersionParams_CONSENSUS_VERSION_3)},
					Synchrony: tc.want.Synchrony,
					Timeout:   tc.want.Timeout,
					ABCI:      ABCIParams{RecheckTx: true},
				}
				activation.Timeout.ProposerHeartbeat = time.Second
				activation.Timeout.ProposerSilence = 5 * time.Second
				update := activation.ToProto()

				require.NoError(t, current.ValidateActivation(&update))
				next := current.UpdateConsensusParams(&update)
				require.NoError(t, next.ValidateConsensusParams())
				require.NoError(t, current.ValidateUpdate(next))
				hash := hex.EncodeToString(next.HashConsensusParams())
				require.Equal(t, tc.activationHash, hash)
				t.Logf("FullHash: %s", hash)

				update.Abci = nil
				require.ErrorContains(t, current.ValidateActivation(&update), "missing: abci")
			})
		})
	}
}
