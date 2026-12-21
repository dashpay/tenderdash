//nolint:lll
package types

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	tmtime "github.com/dashpay/tenderdash/libs/time"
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
// timeouts it does not set. The removed keys are dropped during decoding, which
// leaves the timeout block empty and lets ConsensusParams.Complete fill it in.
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
// threshold. A synchrony group left out is filled with defaults when the
// genesis loads; omitting validator.threshold is rejected, and a full v3
// InitChain snapshot without an explicit threshold is rejected by
// ValidateActivation.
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
	for _, tc := range []struct {
		name          string
		synchrony     string
		threshold     string
		wantThreshold uint64
		wantErr       string
	}{
		{"every group, zero threshold", `"synchrony": {"precision": "1", "message_delay": "10"},`, `, "threshold": 0`, 0, ""},
		{"every group, positive threshold", `"synchrony": {"precision": "1", "message_delay": "10"},`, `, "threshold": 7`, 7, ""},
		{"synchrony left out, zero threshold", "", `, "threshold": 0`, 0, ""},
		{"every group, omitted threshold", `"synchrony": {"precision": "1", "message_delay": "10"},`, "", 0, "validator.threshold"},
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

// From consensus version 3, a synchrony or timeout group that the genesis JSON
// states with every field zero is rejected, while an omitted one still takes
// defaults. Below version 3 both take defaults.
func TestGenesisDocStatedZeroGroupsFromVersion3(t *testing.T) {
	const (
		synchrony = `{"precision": "1", "message_delay": "10"}`
		timeout   = `{"propose": "3000000000", "propose_delta": "500000000", "vote": "1000000000", "vote_delta": "500000000",
			"proposer_heartbeat": "1000000000", "proposer_silence": "5000000000"}`
	)
	// The zero groups are what MarshalJSON writes for them, so they decode
	// without a duration error and reach validation.
	zeroJSON := func(v any) string {
		bz, err := json.Marshal(v)
		require.NoError(t, err)
		return string(bz)
	}
	zeroSynchrony, zeroTimeout := zeroJSON(SynchronyParams{}), zeroJSON(TimeoutParams{})
	require.Contains(t, zeroSynchrony, `"precision":"0"`)
	require.Contains(t, zeroTimeout, `"proposer_silence":"0"`)

	genesis := func(version, synchrony, timeout string) []byte {
		groups, extra := "", ""
		if synchrony != "" {
			groups += `"synchrony": ` + synchrony + `,`
		}
		if timeout != "" {
			groups += `"timeout": ` + timeout + `,`
		}
		threshold := ""
		if version == "3" {
			threshold = `, "threshold": 0`
			extra = `, "max_witness_bytes": "1048576", "witness_retention": "100"`
		}
		return []byte(`{
			"chain_id": "test-chain-stated-zero-groups",
			"validator_quorum_type": 100,
			"consensus_params": {
				"version": {"consensus": "` + version + `"},` + groups + `
				"validator": {"pub_key_types":["bls12381"]` + threshold + `},
				"block": {"max_bytes": "100"` + extra + `},
				"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
			}
		}`)
	}
	const (
		synchronyErr = "must not state consensus_params.synchrony with every field zero"
		timeoutErr   = "must not state consensus_params.timeout with every field zero"
	)
	for _, tc := range []struct {
		name, version, synchrony, timeout, err string
		defaultSynchrony, defaultTimeout       bool
	}{
		{"v3 every group", "3", synchrony, timeout, "", false, false},
		{"v3 synchrony omitted", "3", "", timeout, "", true, false},
		{"v3 synchrony null", "3", "null", timeout, "", true, false},
		{"v3 synchrony empty", "3", "{}", timeout, synchronyErr, false, false},
		{"v3 synchrony zero", "3", zeroSynchrony, timeout, synchronyErr, false, false},
		{"v3 synchrony partial", "3", `{"precision": "1"}`, timeout, "synchrony.MessageDelay", false, false},
		{"v3 timeout omitted", "3", synchrony, "", "proposer_heartbeat and proposer_silence", false, false},
		{"v3 timeout empty", "3", synchrony, "{}", timeoutErr, false, false},
		{"v3 timeout zero", "3", synchrony, zeroTimeout, timeoutErr, false, false},
		{"v3 both zero", "3", zeroSynchrony, zeroTimeout, synchronyErr, false, false},
		// A later null leaves the decoded group in place, so it stays stated.
		{"v3 synchrony empty then null", "3", `{}, "synchrony": null`, timeout, synchronyErr, false, false},
		{"v3 synchrony empty then cased null", "3", `{}, "Synchrony": null`, timeout, synchronyErr, false, false},
		{"v3 synchrony null then empty", "3", `null, "synchrony": {}`, timeout, synchronyErr, false, false},
		{"v3 synchrony empty then set", "3", `{}, "synchrony": ` + synchrony, timeout, "", false, false},
		{"v3 timeout empty then null", "3", synchrony, `{}, "timeout": null`, timeoutErr, false, false},
		{"v3 timeout empty then cased null", "3", synchrony, `{}, "TIMEOUT": null`, timeoutErr, false, false},
		{"v2 both empty then null", "2", `{}, "synchrony": null`, `{}, "Timeout": null`, "", true, true},
		{"v2 both omitted", "2", "", "", "", true, true},
		{"v2 both empty", "2", "{}", "{}", "", true, true},
		{"v2 both zero", "2", zeroSynchrony, zeroTimeout, "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var genDoc GenesisDoc
			require.NoError(t, json.Unmarshal(genesis(tc.version, tc.synchrony, tc.timeout), &genDoc))
			err := genDoc.ValidateAndComplete()
			if tc.err != "" {
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			cp := genDoc.ConsensusParams
			if tc.defaultSynchrony {
				assert.Equal(t, DefaultSynchronyParams(), cp.Synchrony)
			}
			if tc.defaultTimeout {
				assert.Equal(t, DefaultTimeoutParams(), cp.Timeout)
			}
		})
	}
}

// A null consensus_params discards the groups stated before it, as it does
// for the decoded params; a later object without a null merges into them.
func TestGenesisDocStatedZeroGroupsRepeatedConsensusParams(t *testing.T) {
	const (
		zeroGroups = `"synchrony": {}, "timeout": {}`
		params     = `{
			"version": {"consensus": "3"},
			"timeout": {"propose": "3000000000", "propose_delta": "500000000", "vote": "1000000000",
				"vote_delta": "500000000", "proposer_heartbeat": "1000000000", "proposer_silence": "5000000000"},
			"validator": {"pub_key_types":["bls12381"], "threshold": 0},
			"block": {"max_bytes": "100", "max_witness_bytes": "1048576", "witness_retention": "100"},
			"evidence": {"max_age_num_blocks": "100", "max_age_duration": "10"}
		}`
	)
	for _, tc := range []struct {
		name, consensusParams, err string
	}{
		{"null resets", `{` + zeroGroups + `}, "consensus_params": null, "consensus_params": ` + params, ""},
		{"object merges", `{"synchrony": {}}, "consensus_params": ` + params,
			"must not state consensus_params.synchrony with every field zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var genDoc GenesisDoc
			require.NoError(t, json.Unmarshal([]byte(`{
				"chain_id": "test-chain-repeated-consensus-params",
				"validator_quorum_type": 100,
				"consensus_params": `+tc.consensusParams+`
			}`), &genDoc))
			err := genDoc.ValidateAndComplete()
			if tc.err != "" {
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, DefaultSynchronyParams(), genDoc.ConsensusParams.Synchrony)
		})
	}
}
