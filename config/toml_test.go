package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ensureFiles(t *testing.T, rootDir string, files ...string) {
	for _, f := range files {
		p := rootify(rootDir, f)
		_, err := os.Stat(p)
		assert.NoError(t, err, p)
	}
}

func TestEnsureRoot(t *testing.T) {
	// setup temp dir for test
	tmpDir := t.TempDir()

	// create root dir
	EnsureRoot(tmpDir)

	require.NoError(t, WriteConfigFile(tmpDir, DefaultConfig()))

	// make sure config is set properly
	data, err := os.ReadFile(filepath.Join(tmpDir, defaultConfigFilePath))
	require.NoError(t, err)

	checkConfig(t, string(data))

	ensureFiles(t, tmpDir, "data")
}

func TestAsyncBroadcastConfiguration(t *testing.T) {
	cfg := DefaultConfig()
	require.Equal(t, 100, cfg.RPC.MaxConcurrentBroadcastTxAsync)
	rootDir := t.TempDir()
	EnsureRoot(rootDir)
	cfg.RPC.MaxConcurrentBroadcastTxAsync = 7
	require.NoError(t, WriteConfigFile(rootDir, cfg))
	data, err := os.ReadFile(filepath.Join(rootDir, defaultConfigFilePath))
	require.NoError(t, err)
	require.Contains(t, string(data), "max-concurrent-broadcast-tx-async = 7")
	cfg.RPC.MaxConcurrentBroadcastTxAsync = 0
	require.NoError(t, cfg.RPC.ValidateBasic())
}

func TestEnsureTestRoot(t *testing.T) {
	testName := "ensureTestRoot"

	// create root dir
	cfg, err := ResetTestRoot(t.TempDir(), testName)
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)
	rootDir := cfg.RootDir

	// make sure config is set properly
	data, err := os.ReadFile(filepath.Join(rootDir, defaultConfigFilePath))
	require.NoError(t, err)

	checkConfig(t, string(data))

	// TODO: make sure the cfg returned and testconfig are the same!
	baseConfig := DefaultBaseConfig()
	pvConfig := DefaultPrivValidatorConfig()
	ensureFiles(t, rootDir, defaultDataDir, baseConfig.Genesis, pvConfig.Key, pvConfig.State)
}

// The generated config.toml is the only statement of the rate limits most
// operators ever read. It quotes both the cost of the most expensive message and
// the smallest rate that can carry it, and a wrong number there is worse than no
// number: it makes valid settings look invalid and misstates the capacity an
// operator plans for. Both come from the constant the node validates against, so
// the file cannot say one thing while the node enforces another.
func TestGeneratedConfigQuotesTheRateLimitTheNodeEnforces(t *testing.T) {
	tmpDir := t.TempDir()
	EnsureRoot(tmpDir)
	require.NoError(t, WriteConfigFile(tmpDir, DefaultConfig()))

	data, err := os.ReadFile(filepath.Join(tmpDir, defaultConfigFilePath))
	require.NoError(t, err)
	rendered := string(data)

	limit := strconv.Itoa(MinVerificationRateLimit)
	require.Contains(t, rendered,
		"a precommit carrying the maximum vote extensions costs "+limit)
	require.Contains(t, rendered,
		"the value must be 0 (disabled) or at least "+limit)

	// The smallest rate the file calls valid has to be one the node accepts.
	cfg := DefaultConsensusConfig()
	cfg.VerificationRateLimit = float64(MinVerificationRateLimit)
	require.NoError(t, cfg.ValidateBasic())
}

func checkConfig(t *testing.T, configFile string) {
	t.Helper()
	// list of words we expect in the config
	var elems = []string{
		"moniker",
		"seeds",
		"address",
		"create-empty-blocks",
		"verification-rate-limit",
		"peer",
		"timeout",
		"broadcast",
		"send",
		"addr",
		"wal",
		"propose",
		"max",
		"genesis",
	}
	for _, e := range elems {
		if !strings.Contains(configFile, e) {
			t.Errorf("config file was expected to contain %s but did not", e)
		}
	}

	// Overrides for consensus parameters that no longer exist must not be
	// offered to operators: the values would be silently ignored.
	for _, e := range []string{
		"unsafe-commit-timeout-override",
		"unsafe-bypass-commit-timeout-override",
	} {
		if strings.Contains(configFile, e) {
			t.Errorf("config file must not offer %s, it overrides a removed consensus parameter", e)
		}
	}
}

// The no-fsync switch removes durability, so the generated file must show it
// off by default and carry the warning next to it, where an operator reading
// the file will see it before turning it on.
func TestGeneratedConfigShowsUnsafeNoFsyncOffWithWarning(t *testing.T) {
	tmpDir := t.TempDir()
	EnsureRoot(tmpDir)
	require.NoError(t, WriteConfigFile(tmpDir, DefaultConfig()))

	data, err := os.ReadFile(filepath.Join(tmpDir, defaultConfigFilePath))
	require.NoError(t, err)
	rendered := string(data)

	require.Contains(t, rendered, "unsafe-no-fsync = false")
	require.Contains(t, rendered, "Never enable it on a node whose data matters")
	require.False(t, DefaultConfig().UnsafeNoFsync, "the default must be durable writes")
}

func TestGeneratedConfigOmitsRemoteSigner(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, configTemplate.Execute(&buf, DefaultConfig()))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&buf))
	for _, key := range []string{"laddr", "client-certificate-file", "client-key-file", "root-ca-file"} {
		require.False(t, v.IsSet("priv-validator."+key), key)
	}
	require.True(t, v.IsSet("priv-validator.core-rpc-host"))
	require.True(t, v.IsSet("priv-validator.key-file"))
	require.True(t, v.IsSet("priv-validator.state-file"))
}

// The generated configuration round-trips witness-archive-peers.
func TestGeneratedConfigHasWitnessArchivePeers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.P2P.WitnessArchivePeers = "tcp://aaaa@127.0.0.1:26656"
	var buf bytes.Buffer
	require.NoError(t, configTemplate.Execute(&buf, cfg))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&buf))
	require.Equal(t, cfg.P2P.WitnessArchivePeers, v.GetString("p2p.witness-archive-peers"))
	require.Empty(t, DefaultConfig().P2P.WitnessArchivePeers, "no archive peers by default")
}

// The generated file carries both sidecar pruning settings at their defaults,
// pruning off, and a node reads back what an operator sets there.
func TestGeneratedConfigSidecarPruning(t *testing.T) {
	cfg := DefaultConfig()
	require.False(t, cfg.SidecarPruning, "sidecar pruning is off by default")
	require.Zero(t, cfg.SidecarRetention)

	var buf bytes.Buffer
	require.NoError(t, configTemplate.Execute(&buf, cfg))
	rendered := buf.String()
	require.Contains(t, rendered, "\nsidecar-pruning = false\n")
	require.Contains(t, rendered, "\nsidecar-retention = 0\n")

	cfg.SidecarPruning = true
	cfg.SidecarRetention = 1234
	buf.Reset()
	require.NoError(t, configTemplate.Execute(&buf, cfg))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&buf))
	read := DefaultConfig()
	require.NoError(t, v.Unmarshal(read))
	require.True(t, read.SidecarPruning)
	require.EqualValues(t, 1234, read.SidecarRetention)
}

func TestGeneratedConfigWitnessTrustAnchor(t *testing.T) {
	cfg := DefaultConfig()
	_, _, ok, err := cfg.WitnessTrustAnchor.Parse()
	require.NoError(t, err)
	require.False(t, ok, "no trust anchor by default")

	var buf bytes.Buffer
	require.NoError(t, configTemplate.Execute(&buf, cfg))
	rendered := buf.String()
	require.Contains(t, rendered, "[witness-trust-anchor]")
	require.Contains(t, rendered, "\nheight = 0\n")

	cfg.WitnessTrustAnchor = &WitnessTrustAnchorConfig{
		Height:     123,
		Hash:       "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20",
		PartsTotal: 3,
		PartsHash:  "2122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f40",
		StateID:    "4142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f60",
	}
	buf.Reset()
	require.NoError(t, configTemplate.Execute(&buf, cfg))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&buf))
	read := DefaultConfig()
	require.NoError(t, v.Unmarshal(read))
	require.Equal(t, cfg.WitnessTrustAnchor, read.WitnessTrustAnchor)
	require.NoError(t, read.ValidateBasic())
}

func TestWriteToTemplateWithNilWitnessTrustAnchor(t *testing.T) {
	defaultPath := filepath.Join(t.TempDir(), "default.toml")
	require.NoError(t, DefaultConfig().WriteToTemplate(defaultPath))
	defaultBytes, err := os.ReadFile(defaultPath)
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.WitnessTrustAnchor = nil
	require.NoError(t, cfg.ValidateBasic())

	nilPath := filepath.Join(t.TempDir(), "nil-anchor.toml")
	require.NoError(t, cfg.WriteToTemplate(nilPath))
	require.Nil(t, cfg.WitnessTrustAnchor, "exporting must not mutate caller config")

	nilBytes, err := os.ReadFile(nilPath)
	require.NoError(t, err)
	require.Equal(t, string(defaultBytes), string(nilBytes))

	rootDir := t.TempDir()
	EnsureRoot(rootDir)
	require.NoError(t, WriteConfigFile(rootDir, cfg))
	writtenBytes, err := os.ReadFile(filepath.Join(rootDir, defaultConfigFilePath))
	require.NoError(t, err)
	require.Equal(t, string(defaultBytes), string(writtenBytes))

	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(bytes.NewReader(nilBytes)))
	read := DefaultConfig()
	require.NoError(t, v.Unmarshal(read))
	require.NoError(t, read.ValidateBasic())
	_, _, ok, err := read.WitnessTrustAnchor.Parse()
	require.NoError(t, err)
	require.False(t, ok)

	configured := DefaultConfig()
	configured.WitnessTrustAnchor = &WitnessTrustAnchorConfig{
		Height:     456,
		Hash:       "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20",
		PartsTotal: 2,
		PartsHash:  "2122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f40",
		StateID:    "4142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f60",
	}
	configuredPath := filepath.Join(t.TempDir(), "configured.toml")
	require.NoError(t, configured.WriteToTemplate(configuredPath))
	configuredBytes, err := os.ReadFile(configuredPath)
	require.NoError(t, err)

	vConfigured := viper.New()
	vConfigured.SetConfigType("toml")
	require.NoError(t, vConfigured.ReadConfig(bytes.NewReader(configuredBytes)))
	readConfigured := DefaultConfig()
	require.NoError(t, vConfigured.Unmarshal(readConfigured))
	require.Equal(t, configured.WitnessTrustAnchor, readConfigured.WitnessTrustAnchor)
	require.NoError(t, readConfigured.ValidateBasic())
	height, blockID, ok, err := readConfigured.WitnessTrustAnchor.Parse()
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(456), height)
	require.True(t, blockID.IsComplete())
}

func TestRecvBudgetConfigRoundTrip(t *testing.T) {
	for _, limit := range []int64{0, 256 << 20} {
		cfg := DefaultConfig()
		cfg.P2P.RecvBudgetBytes = limit
		var buf bytes.Buffer
		require.NoError(t, configTemplate.Execute(&buf, cfg))
		v := viper.New()
		v.SetConfigType("toml")
		require.NoError(t, v.ReadConfig(&buf))
		got := DefaultP2PConfig()
		require.NoError(t, v.UnmarshalKey("p2p", got))
		require.Equal(t, limit, got.RecvBudgetBytes)
		require.NoError(t, got.ValidateBasic())
	}
}
