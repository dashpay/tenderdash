package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/types"
)

func TestDefaultConfig(t *testing.T) {
	// set up some defaults
	cfg := DefaultConfig()
	assert.NotNil(t, cfg.P2P)
	assert.NotNil(t, cfg.Mempool)
	assert.NotNil(t, cfg.Consensus)

	// check the root dir stuff...
	cfg.SetRoot("/foo")
	cfg.Genesis = "bar"
	cfg.DBPath = "/opt/data"

	assert.Equal(t, "/foo/bar", cfg.GenesisFile())
	assert.Equal(t, "/opt/data", cfg.DBDir())
}

func TestDefaultP2PQueueTypeIsPriority(t *testing.T) {
	assert.Equal(t, "priority", DefaultConfig().P2P.QueueType)
}

func TestConfigValidateBasic(t *testing.T) {
	cfg := DefaultConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with unsafe-propose-timeout-override
	cfg.Consensus.UnsafeProposeTimeoutOverride = -10 * time.Second
	assert.Error(t, cfg.ValidateBasic())
}

func TestAbciConfigValidation(t *testing.T) {
	type testCase struct {
		name string
		*AbciConfig
		expectErr string // empty when no error, or error message to expect
	}
	// negative test cases that should fail on validator, but pass on seeds
	invalidCases := []testCase{
		{
			name:      "no abci config",
			expectErr: "",
		},
		{
			name:       "unexpected data",
			AbciConfig: &AbciConfig{Other: map[string]interface{}{"foo": "bar"}},
			expectErr:  "",
		},
		{
			name: "invalid transport",
			AbciConfig: &AbciConfig{
				Transport: "invalid",
				Address:   "tcp://127.0.0.1:1234",
			},
			expectErr: "",
		},
		{
			name: "missing address",
			AbciConfig: &AbciConfig{
				Transport: "invalid",
				Address:   "",
			},
			expectErr: "",
		},
	}

	for _, tc := range invalidCases {
		tc := tc

		t.Run(tc.name+" on validator", func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Mode = ModeValidator
			cfg.Abci = nil

			err := cfg.ValidateBasic()
			if tc.expectErr != "" {
				assert.ErrorContains(t, err, tc.expectErr)
			}
		})
		t.Run(tc.name+" on seed", func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Mode = ModeSeed
			cfg.Abci = nil

			err := cfg.ValidateBasic()
			assert.NoError(t, err)
		})
	}
}

func TestTLSConfiguration(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SetRoot("/home/user")

	cfg.RPC.TLSCertFile = "file.crt"
	assert.Equal(t, "/home/user/config/file.crt", cfg.RPC.CertFile())
	cfg.RPC.TLSKeyFile = "file.key"
	assert.Equal(t, "/home/user/config/file.key", cfg.RPC.KeyFile())

	cfg.RPC.TLSCertFile = "/abs/path/to/file.crt"
	assert.Equal(t, "/abs/path/to/file.crt", cfg.RPC.CertFile())
	cfg.RPC.TLSKeyFile = "/abs/path/to/file.key"
	assert.Equal(t, "/abs/path/to/file.key", cfg.RPC.KeyFile())
}

func TestBaseConfigValidateBasic(t *testing.T) {
	cfg := TestBaseConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with log format
	cfg.LogFormat = "invalid"
	assert.Error(t, cfg.ValidateBasic())

	cfg = TestBaseConfig()
	cfg.SidecarRetention = -1
	assert.Error(t, cfg.ValidateBasic(), "sidecar-retention is a non-negative number of blocks")
	cfg.SidecarRetention = 0
	assert.NoError(t, cfg.ValidateBasic())
}

func TestRPCConfigValidateBasic(t *testing.T) {
	cfg := TestRPCConfig()
	assert.NoError(t, cfg.ValidateBasic())

	fieldsToTest := []string{
		"MaxOpenConnections",
		"MaxConcurrentBroadcastTxAsync",
		"MaxSubscriptionClients",
		"MaxSubscriptionsPerClient",
		"TimeoutBroadcastTxCommit",
		"MaxBodyBytes",
		"MaxHeaderBytes",
	}

	for _, fieldName := range fieldsToTest {
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(-1)
		assert.Error(t, cfg.ValidateBasic())
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(0)
	}
}

func TestMempoolConfigValidateBasic(t *testing.T) {
	cfg := TestMempoolConfig()
	assert.NoError(t, cfg.ValidateBasic())

	fieldsToTest := []string{
		"Size",
		"MaxTxsBytes",
		"CacheSize",
		"CommittedCacheSize",
		"MaxTxBytes",
	}

	for _, fieldName := range fieldsToTest {
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(-1)
		assert.Error(t, cfg.ValidateBasic())
		reflect.ValueOf(cfg).Elem().FieldByName(fieldName).SetInt(0)
	}
}

func TestStateSyncConfigValidateBasic(t *testing.T) {
	cfg := TestStateSyncConfig()
	require.NoError(t, cfg.ValidateBasic())
}

func TestWitnessTrustAnchorConfigUnmarshalMapstructure(t *testing.T) {
	cfg := WitnessTrustAnchorConfig{Hash: "unchanged"}
	require.NoError(t, cfg.UnmarshalMapstructure(map[string]any{
		"HEIGHT": "010", "Parts-Total": "008",
	}))
	require.Equal(t, WitnessTrustAnchorConfig{Height: 10, PartsTotal: 8, Hash: "unchanged"}, cfg)

	require.NoError(t, cfg.UnmarshalMapstructure(map[string]any{
		"height": uint64(math.MaxInt64), "parts-total": int64(math.MaxUint32),
	}))
	require.Equal(t, int64(math.MaxInt64), cfg.Height)
	require.Equal(t, uint32(math.MaxUint32), cfg.PartsTotal)

	for name, input := range map[string]map[string]any{
		"unknown key":     {"height": 42, "part-total": 2},
		"long s in key":   {"ſtate-id": "value"},
		"duplicate key":   {"height": 42, "HEIGHT": 43},
		"named integer":   {"height": time.Duration(42)},
		"named string":    {"parts-total": json.Number("3")},
		"height overflow": {"height": uint64(math.MaxInt64) + 1},
		"parts overflow":  {"height": 42, "parts-total": uint64(5_000_000_000)},
		"hex height":      {"height": "0x10"},
		"hex parts":       {"parts-total": "0x10"},
		"nil value":       {"height": nil},
		"non-string hash": {"hash": 1},
	} {
		t.Run(name, func(t *testing.T) {
			anchor := cfg
			require.Error(t, anchor.UnmarshalMapstructure(input))
			require.Equal(t, cfg, anchor)
		})
	}
}

func TestWitnessTrustAnchorConfigValidateBasic(t *testing.T) {
	validHash := "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	validPartsHash := "2122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f40"
	validStateID := "4142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f60"

	// Default has no anchor.
	def := DefaultWitnessTrustAnchorConfig()
	require.NoError(t, def.ValidateBasic())
	_, _, ok, err := def.Parse()
	require.NoError(t, err)
	require.False(t, ok)

	// Nil receiver is treated as unset.
	var nilCfg *WitnessTrustAnchorConfig
	require.NoError(t, nilCfg.ValidateBasic())
	_, _, ok, err = nilCfg.Parse()
	require.NoError(t, err)
	require.False(t, ok)

	valid := func() *WitnessTrustAnchorConfig {
		return &WitnessTrustAnchorConfig{
			Height:     42,
			Hash:       validHash,
			PartsTotal: 2,
			PartsHash:  validPartsHash,
			StateID:    validStateID,
		}
	}

	// Valid complete anchor parses to exact height and BlockID.
	cfg := valid()
	require.NoError(t, cfg.ValidateBasic())
	h, blockID, ok, err := cfg.Parse()
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(42), h)
	require.True(t, blockID.IsComplete())
	require.Equal(t, uint32(2), blockID.PartSetHeader.Total)
	require.Equal(t, strings.ToUpper(validHash), blockID.Hash.String())
	require.Equal(t, strings.ToUpper(validPartsHash), blockID.PartSetHeader.Hash.String())
	require.Equal(t, strings.ToUpper(validStateID), blockID.StateID.String())

	// Uppercase hex is accepted.
	upper := valid()
	upper.Hash = strings.ToUpper(validHash)
	upper.PartsHash = strings.ToUpper(validPartsHash)
	upper.StateID = strings.ToUpper(validStateID)
	require.NoError(t, upper.ValidateBasic())

	testcases := map[string]func(*WitnessTrustAnchorConfig){
		"negative height":      func(c *WitnessTrustAnchorConfig) { c.Height = -1 },
		"zero height":          func(c *WitnessTrustAnchorConfig) { c.Height = 0 },
		"height only":          func(c *WitnessTrustAnchorConfig) { *c = WitnessTrustAnchorConfig{Height: 10} },
		"missing hash":         func(c *WitnessTrustAnchorConfig) { c.Hash = "" },
		"invalid hex hash":     func(c *WitnessTrustAnchorConfig) { c.Hash = "zzzz" },
		"short hash":           func(c *WitnessTrustAnchorConfig) { c.Hash = validHash[:62] },
		"long hash":            func(c *WitnessTrustAnchorConfig) { c.Hash = validHash + "00" },
		"zero parts-total":     func(c *WitnessTrustAnchorConfig) { c.PartsTotal = 0 },
		"too many parts":       func(c *WitnessTrustAnchorConfig) { c.PartsTotal = types.MaxBlockPartsCount + 1 },
		"missing parts-hash":   func(c *WitnessTrustAnchorConfig) { c.PartsHash = "" },
		"invalid parts-hash":   func(c *WitnessTrustAnchorConfig) { c.PartsHash = "not-hex" },
		"short parts-hash":     func(c *WitnessTrustAnchorConfig) { c.PartsHash = validPartsHash[:62] },
		"missing state-id":     func(c *WitnessTrustAnchorConfig) { c.StateID = "" },
		"invalid state-id":     func(c *WitnessTrustAnchorConfig) { c.StateID = "not-hex" },
		"short state-id":       func(c *WitnessTrustAnchorConfig) { c.StateID = validStateID[:62] },
		"only parts-total set": func(c *WitnessTrustAnchorConfig) { *c = WitnessTrustAnchorConfig{PartsTotal: 1} },
	}
	for name, mutate := range testcases {
		t.Run(name, func(t *testing.T) {
			c := valid()
			mutate(c)
			require.Error(t, c.ValidateBasic())
			_, _, _, err := c.Parse()
			require.Error(t, err)
		})
	}

	// Config.ValidateBasic surfaces [witness-trust-anchor] errors.
	rootCfg := TestConfig()
	rootCfg.WitnessTrustAnchor.Height = 10
	require.ErrorContains(t, rootCfg.ValidateBasic(), "witness-trust-anchor")
}

func TestConsensusConfig_ValidateBasic(t *testing.T) {
	testcases := map[string]struct {
		modify    func(*ConsensusConfig)
		expectErr bool
	}{
		"UnsafeProposeTimeoutOverride":               {func(c *ConsensusConfig) { c.UnsafeProposeTimeoutOverride = time.Second }, false},
		"UnsafeProposeTimeoutOverride negative":      {func(c *ConsensusConfig) { c.UnsafeProposeTimeoutOverride = -1 }, true},
		"UnsafeProposeTimeoutDeltaOverride":          {func(c *ConsensusConfig) { c.UnsafeProposeTimeoutDeltaOverride = time.Second }, false},
		"UnsafeProposeTimeoutDeltaOverride negative": {func(c *ConsensusConfig) { c.UnsafeProposeTimeoutDeltaOverride = -1 }, true},
		"UnsafePrevoteTimeoutOverride":               {func(c *ConsensusConfig) { c.UnsafeVoteTimeoutOverride = time.Second }, false},
		"UnsafePrevoteTimeoutOverride negative":      {func(c *ConsensusConfig) { c.UnsafeVoteTimeoutOverride = -1 }, true},
		"UnsafePrevoteTimeoutDeltaOverride":          {func(c *ConsensusConfig) { c.UnsafeVoteTimeoutDeltaOverride = time.Second }, false},
		"UnsafePrevoteTimeoutDeltaOverride negative": {func(c *ConsensusConfig) { c.UnsafeVoteTimeoutDeltaOverride = -1 }, true},
		"PeerGossipSleepDuration":                    {func(c *ConsensusConfig) { c.PeerGossipSleepDuration = time.Second }, false},
		"PeerGossipSleepDuration negative":           {func(c *ConsensusConfig) { c.PeerGossipSleepDuration = -1 }, true},
		"PeerQueryMaj23SleepDuration":                {func(c *ConsensusConfig) { c.PeerQueryMaj23SleepDuration = time.Second }, false},
		"PeerQueryMaj23SleepDuration negative":       {func(c *ConsensusConfig) { c.PeerQueryMaj23SleepDuration = -1 }, true},
		"DoubleSignCheckHeight negative":             {func(c *ConsensusConfig) { c.DoubleSignCheckHeight = -1 }, true},
	}
	for desc, tc := range testcases {
		tc := tc // appease linter
		t.Run(desc, func(t *testing.T) {
			cfg := DefaultConsensusConfig()
			tc.modify(cfg)

			err := cfg.ValidateBasic()
			if tc.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Dropping the override keys from the generated template leaves an operator who
// already set them with no signal at all, because unknown keys decode silently.
// The keys are therefore still decoded into deprecated fields purely so that
// setting one is reported at startup.
// The config is decoded the way the node decodes it, rather than by assigning
// the fields directly, so that the mapstructure keys themselves are covered: a
// field that no longer matches the key an operator writes would report nothing.
func TestConsensusConfig_RemovedCommitTimeoutOverridesAreReported(t *testing.T) {
	decode := func(t *testing.T, consensusSection string) *Config {
		t.Helper()
		v := viper.New()
		v.SetConfigType("toml")
		require.NoError(t, v.ReadConfig(bytes.NewBufferString("[consensus]\n"+consensusSection)))

		cfg := DefaultConfig()
		require.NoError(t, v.Unmarshal(cfg))
		return cfg
	}

	t.Run("absent", func(t *testing.T) {
		cfg := decode(t, "")
		assert.NoError(t, cfg.Consensus.DeprecatedFieldWarning())
	})

	t.Run("set", func(t *testing.T) {
		cfg := decode(t, `unsafe-commit-timeout-override = "5s"
unsafe-bypass-commit-timeout-override = true
`)

		warning := cfg.Consensus.DeprecatedFieldWarning()
		require.Error(t, warning)
		assert.Contains(t, warning.Error(), "unsafe-commit-timeout-override")
		assert.Contains(t, warning.Error(), "unsafe-bypass-commit-timeout-override")
	})

	// Disabling the bypass was as much an operator decision as enabling it, so
	// it has to be reported as well. Decoding it is what tells the two apart
	// from the key being absent, which is why the field is a pointer.
	t.Run("bypass set to false", func(t *testing.T) {
		cfg := decode(t, "unsafe-bypass-commit-timeout-override = false\n")

		require.NotNil(t, cfg.Consensus.DeprecatedUnsafeBypassCommitTimeoutOverride)
		warning := cfg.Consensus.DeprecatedFieldWarning()
		require.Error(t, warning)
		assert.Contains(t, warning.Error(), "unsafe-bypass-commit-timeout-override")
	})
}

func TestInstrumentationConfigValidateBasic(t *testing.T) {
	cfg := TestInstrumentationConfig()
	assert.NoError(t, cfg.ValidateBasic())

	// tamper with maximum open connections
	cfg.MaxOpenConnections = -1
	assert.Error(t, cfg.ValidateBasic())
}

func TestP2PConfigValidateBasic(t *testing.T) {
	cfg := TestP2PConfig()
	assert.NoError(t, cfg.ValidateBasic())

	fieldsToTest := []string{
		"FlushThrottleTimeout",
		"MaxPacketMsgPayloadSize",
		"SendRate",
		"RecvRate",
	}

	for _, fieldName := range fieldsToTest {
		field := reflect.ValueOf(cfg).Elem().FieldByName(fieldName)
		valid := field.Int() // restore a valid value: zero is not valid for every field
		field.SetInt(-1)
		assert.Error(t, cfg.ValidateBasic())
		field.SetInt(valid)
	}

	cfg.AllowlistOnly = true
	cfg.PersistentPeers = ""
	cfg.BootstrapPeers = ""
	assert.Error(t, cfg.ValidateBasic())

	cfg.PersistentPeers = "id@127.0.0.1:26656"
	assert.NoError(t, cfg.ValidateBasic())
}

// Given some invalid node key file, when I try to load it, I get an error
func TestLoadNodeKeyID(t *testing.T) {

	testCases := []string{
		`{
  "type": "tendermint/PrivKeyEd25519",
  "value": "wIVaBy3v4bKcrBxGsgFen9qJeqXiK4h18iWCM2LSYxMyH8PomXsANUb3KoucY9EBDj0NQi4LqrmG8DyT5D6xWQ=="
}`,
		`{
	"id":"0d846d89021b617026c3a3d4051ebcf4cdd09f7c",
	"priv_key":{
		"type":"tendermint/PrivKeyEd25519",
		"value":"J5EWnwSixAZuuw2Gf5nbXXNbyliaURFgBawfwN+zU/N7ucjnxu0GLcVi107XEj2Myq95101jcPPcJE+dCncY1A=="
	}
}`,
	}

	for _, tc := range testCases {
		t.Run("", func(t *testing.T) {
			cfg := DefaultBaseConfig()
			tmpDir := t.TempDir()

			// create invalid node key file
			cfg.NodeKey = tmpDir + "/node_key.json"
			err := os.WriteFile(cfg.NodeKey, []byte(tc), 0600)
			require.NoError(t, err)

			// when I try to load the node key
			_, err = cfg.LoadNodeKeyID()

			// then I get an error
			assert.Error(t, err)
		})
	}
}

func TestConsensusConfig_PeerVoteRateLimitValidation(t *testing.T) {
	cfg := DefaultConsensusConfig()
	require.NoError(t, cfg.ValidateBasic(), "default must be valid")

	cfg.PeerVoteRateLimit = 0
	require.NoError(t, cfg.ValidateBasic(), "0 (disabled) is valid")

	for _, bad := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		cfg.PeerVoteRateLimit = bad
		require.Error(t, cfg.ValidateBasic(), "peer-vote-rate-limit=%v must be rejected", bad)
	}
}

func TestConsensusConfig_VerificationRateLimitValidation(t *testing.T) {
	cfg := DefaultConsensusConfig()
	require.Equal(t, 300.0, cfg.VerificationRateLimit)
	require.NoError(t, cfg.ValidateBasic(), "default must be valid")

	cfg.VerificationRateLimit = 0
	require.NoError(t, cfg.ValidateBasic(), "0 (disabled) is valid")

	for _, bad := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		cfg.VerificationRateLimit = bad
		require.Error(t, cfg.ValidateBasic(), "verification-rate-limit=%v must be rejected", bad)
	}

	// A rate that cannot refill the most expensive message within a second
	// leaves every one of them waiting, which stalls the vote path instead of
	// bounding it.
	for _, tooSlow := range []float64{0.5, 1, MinVerificationRateLimit - 1} {
		cfg.VerificationRateLimit = tooSlow
		require.Error(t, cfg.ValidateBasic(), "verification-rate-limit=%v must be rejected", tooSlow)
	}
	cfg.VerificationRateLimit = MinVerificationRateLimit
	require.NoError(t, cfg.ValidateBasic())
}

func TestPrivValidatorLegacyConfig(t *testing.T) {
	for _, addr := range []string{"", "tcp://127.0.0.1:1234", "unix:///tmp/signer.sock", "grpc://127.0.0.1:1234", "127.0.0.1:1234"} {
		for _, core := range []string{"", "127.0.0.1:19998"} {
			t.Run(addr+"/"+core, func(t *testing.T) {
				v := viper.New()
				v.SetConfigType("toml")
				require.NoError(t, v.ReadConfig(bytes.NewBufferString(fmt.Sprintf(`[priv-validator]
laddr = %q
core-rpc-host = %q
client-certificate-file = "unused.crt"
client-key-file = "unused.key"
root-ca-file = "unused-ca.crt"
`, addr, core))))
				cfg := DefaultConfig()
				require.NoError(t, v.Unmarshal(cfg))
				err := cfg.ValidateBasic()
				if addr != "" {
					require.ErrorContains(t, err, "remote signer has been removed")
					require.ErrorContains(t, err, "priv-validator.laddr")
					require.ErrorContains(t, err, "core-rpc-host")
					require.ErrorContains(t, err, "file PV")
					return
				}
				require.NoError(t, err)
				require.Equal(t, core, cfg.PrivValidator.CoreRPCHost)
			})
		}
	}
}

func TestSeedConfigWithoutPrivateValidator(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = ModeSeed
	cfg.PrivValidator = nil
	require.NoError(t, cfg.ValidateBasic())
}
