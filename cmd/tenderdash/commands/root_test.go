package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfg "github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/libs/cli"
	"github.com/dashpay/tenderdash/libs/log"
	tmos "github.com/dashpay/tenderdash/libs/os"
)

// The removed key is not in the config template; an environment override must
// still be rejected rather than ignored.
func TestParseConfigRemovedRemoteSignerFromEnv(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.SetEnvPrefix("TM")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	viper.AutomaticEnv()
	t.Setenv("TM_PRIV_VALIDATOR_LADDR", "tcp://127.0.0.1:1234")
	viper.SetConfigType("toml")
	require.NoError(t, viper.ReadConfig(strings.NewReader("[priv-validator]\ncore-rpc-host = \"127.0.0.1:19998\"\n")))
	_, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
	require.ErrorContains(t, err, "remote signer has been removed")
}

func TestParseConfigLegacyPostgreSQLSetting(t *testing.T) {
	for _, tc := range []struct {
		name        string
		indexers    string
		wantErr     bool
		wantIndexer string
	}{
		{"dashmate", `["kv"]`, false, "kv"},
		{"disabled", `["null"]`, false, "null"},
		{"removed", `["psql"]`, true, ""},
		{"removed with null", `["null", "PSQL"]`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.SetConfigType("toml")
			require.NoError(t, viper.ReadConfig(strings.NewReader(
				"db-backend = \"goleveldb\"\n[tx-index]\nindexer = "+tc.indexers+"\npsql-conn = \"\"\n")))
			conf := cfg.DefaultConfig().SetRoot(t.TempDir())
			parsed, err := ParseConfig(conf)
			if tc.wantErr {
				require.ErrorContains(t, err, "PostgreSQL event indexing has been removed")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "goleveldb", parsed.DBBackend)
			require.Equal(t, []string{tc.wantIndexer}, parsed.TxIndex.Indexer)
		})
	}
}

// writeConfigVals writes a toml file with the given values.
// It returns an error if writing was impossible.
func writeConfigVals(dir string, vals map[string]string) error {
	data := ""
	for k, v := range vals {
		data += fmt.Sprintf("%s = \"%s\"\n", k, v)
	}
	cfile := filepath.Join(dir, "config.toml")
	return os.WriteFile(cfile, []byte(data), 0600)
}

// clearConfig clears env vars, the given root dir, and resets viper.
func clearConfig(t *testing.T, dir string) *cfg.Config {
	t.Helper()
	require.NoError(t, os.Unsetenv("TMHOME"))
	require.NoError(t, os.Unsetenv("TM_HOME"))
	require.NoError(t, os.RemoveAll(dir))

	viper.Reset()
	conf := cfg.DefaultConfig()
	conf.RootDir = dir
	return conf
}

// prepare new rootCmd
func testRootCmd(conf *cfg.Config) *cobra.Command {
	logger := log.NewNopLogger()
	cmd := RootCommand(conf, logger)
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return nil }

	var l string
	cmd.PersistentFlags().String("log", l, "Log")
	return cmd
}

func testSetup(ctx context.Context, t *testing.T, conf *cfg.Config, args []string, env map[string]string) error {
	t.Helper()

	cmd := testRootCmd(conf)
	viper.Set(cli.HomeFlag, conf.RootDir)

	// run with the args and env
	args = append([]string{cmd.Use}, args...)
	return cli.RunWithArgs(ctx, cmd, args, env)
}

func TestRootHome(t *testing.T) {
	defaultRoot := t.TempDir()
	newRoot := filepath.Join(defaultRoot, "something-else")
	cases := []struct {
		args []string
		env  map[string]string
		root string
	}{
		{nil, nil, defaultRoot},
		{[]string{"--home", newRoot}, nil, newRoot},
		{nil, map[string]string{"TMHOME": newRoot}, newRoot},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			conf := clearConfig(t, tc.root)

			err := testSetup(ctx, t, conf, tc.args, tc.env)
			require.NoError(t, err)

			require.Equal(t, tc.root, conf.RootDir)
			require.Equal(t, tc.root, conf.P2P.RootDir)
			require.Equal(t, tc.root, conf.Consensus.RootDir)
			require.Equal(t, tc.root, conf.Mempool.RootDir)
		})
	}
}

func TestRootFlagsEnv(t *testing.T) {
	// defaults
	defaults := cfg.DefaultConfig()
	defaultDir := t.TempDir()

	defaultLogLvl := defaults.LogLevel

	cases := []struct {
		args     []string
		env      map[string]string
		logLevel string
	}{
		{[]string{"--log", "debug"}, nil, defaultLogLvl},                 // wrong flag
		{[]string{"--log-level", "debug"}, nil, "debug"},                 // right flag
		{nil, map[string]string{"TM_LOW": "debug"}, defaultLogLvl},       // wrong env flag
		{nil, map[string]string{"MT_LOG_LEVEL": "debug"}, defaultLogLvl}, // wrong env prefix
		{nil, map[string]string{"TM_LOG_LEVEL": "debug"}, "debug"},       // right env
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			conf := clearConfig(t, defaultDir)

			err := testSetup(ctx, t, conf, tc.args, tc.env)
			require.NoError(t, err)

			assert.Equal(t, tc.logLevel, conf.LogLevel)
		})

	}
}

func TestRootConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// write non-default config
	nonDefaultLogLvl := "debug"
	cvals := map[string]string{
		"log-level": nonDefaultLogLvl,
	}

	cases := []struct {
		args   []string
		env    map[string]string
		logLvl string
	}{
		{nil, nil, nonDefaultLogLvl},                             // should load config
		{[]string{"--log-level=info"}, nil, "info"},              // flag over rides
		{nil, map[string]string{"TM_LOG_LEVEL": "info"}, "info"}, // env over rides
	}

	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			defaultRoot := t.TempDir()
			conf := clearConfig(t, defaultRoot)
			conf.LogLevel = tc.logLvl

			// XXX: path must match cfg.defaultConfigPath
			configFilePath := filepath.Join(defaultRoot, "config")
			err := tmos.EnsureDir(configFilePath, 0700)
			require.NoError(t, err)

			// write the non-defaults to a different path
			// TODO: support writing sub configs so we can test that too
			err = writeConfigVals(configFilePath, cvals)
			require.NoError(t, err)

			cmd := testRootCmd(conf)
			viper.Set(cli.HomeFlag, conf.RootDir)

			// run with the args and env
			tc.args = append([]string{cmd.Use}, tc.args...)
			err = cli.RunWithArgs(ctx, cmd, tc.args, tc.env)
			require.NoError(t, err)

			require.Equal(t, tc.logLvl, conf.LogLevel)
		})
	}
}

// WriteConfigVals writes a toml file with the given values.
// It returns an error if writing was impossible.
func WriteConfigVals(dir string, vals map[string]string) error {
	data := ""
	for k, v := range vals {
		data += fmt.Sprintf("%s = \"%s\"\n", k, v)
	}
	cfile := filepath.Join(dir, "config.toml")
	return os.WriteFile(cfile, []byte(data), 0600)
}

func TestParseConfigRemovedRemoteSigner(t *testing.T) {
	for _, addr := range []string{"", "tcp://127.0.0.1:1234", "unix:///tmp/signer.sock", "grpc://127.0.0.1:1234"} {
		t.Run(addr, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.SetConfigType("toml")
			require.NoError(t, viper.ReadConfig(strings.NewReader(fmt.Sprintf(`[priv-validator]
laddr = %q
core-rpc-host = "127.0.0.1:19998"
`, addr))))
			_, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
			if addr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "remote signer has been removed")
			}
		})
	}
}

func TestParseConfigWitnessTrustAnchorRawValues(t *testing.T) {
	const (
		validHash      = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
		validPartsHash = "2122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f40"
		validStateID   = "4142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f60"
	)

	validTOML := func(heightExpr, partsTotalExpr string) string {
		return fmt.Sprintf(`moniker = "anchor-node"
[witness-trust-anchor]
height = %s
hash = %q
parts-total = %s
parts-hash = %q
state-id = %q
`, heightExpr, validHash, partsTotalExpr, validPartsHash, validStateID)
	}

	t.Run("valid TOML anchor", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		viper.SetConfigType("toml")
		require.NoError(t, viper.ReadConfig(strings.NewReader(validTOML("42", "2"))))

		parsed, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
		require.NoError(t, err)
		require.Equal(t, "anchor-node", parsed.Moniker)
		require.Equal(t, int64(42), parsed.WitnessTrustAnchor.Height)
		require.Equal(t, uint32(2), parsed.WitnessTrustAnchor.PartsTotal)
	})

	t.Run("valid integral env overrides", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		viper.SetEnvPrefix("TM")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
		viper.AutomaticEnv()
		t.Setenv("TM_WITNESS_TRUST_ANCHOR_HEIGHT", "99")
		t.Setenv("TM_WITNESS_TRUST_ANCHOR_PARTS_TOTAL", "3")
		viper.SetConfigType("toml")
		require.NoError(t, viper.ReadConfig(strings.NewReader(validTOML("0", "0"))))

		parsed, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
		require.NoError(t, err)
		require.Equal(t, int64(99), parsed.WitnessTrustAnchor.Height)
		require.Equal(t, uint32(3), parsed.WitnessTrustAnchor.PartsTotal)
	})

	invalidTOML := map[string]string{
		"unknown anchor field":                    validTOML("42", "2") + "part-total = 3\n",
		"parts-total overflows uint32 to 1":       validTOML("42", "4294967297"),
		"parts-total overflows uint32 to 0":       validTOML("42", "4294967296"),
		"parts-total overflows uint32 to 0 unset": "[witness-trust-anchor]\nparts-total = 4294967296\n",
		"parts-total negative":                    validTOML("42", "-1"),
		"parts-total negative wraps to 1":         validTOML("42", "-4294967295"),
		"parts-total fractional float":            validTOML("42", "1.5"),
		"parts-total integral float":              validTOML("42", "2.0"),
		"parts-total bool true":                   validTOML("42", "true"),
		"parts-total bool false unset anchor":     "[witness-trust-anchor]\nparts-total = false\n",
		"parts-total empty string":                "[witness-trust-anchor]\nparts-total = \"\"\n",
		"parts-total non-numeric string":          validTOML("42", `"abc"`),
		"parts-total overflowing string":          validTOML("42", `"4294967297"`),
		"parts-total array":                       validTOML("42", "[1]"),
		"height fractional float":                 validTOML("1.5", "2"),
		"height bool true":                        validTOML("true", "2"),
		"height bool false unset anchor":          "[witness-trust-anchor]\nheight = false\n",
	}
	for name, tomlDoc := range invalidTOML {
		t.Run(name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.SetConfigType("toml")
			require.NoError(t, viper.ReadConfig(strings.NewReader(tomlDoc)))

			_, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
			require.Error(t, err)
		})
	}

	invalidEnv := map[string]string{
		"env parts-total overflows uint32": "4294967297",
		"env parts-total negative":         "-1",
		"env parts-total float":            "1.5",
		"env parts-total bool":             "true",
	}
	for name, val := range invalidEnv {
		t.Run(name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.SetEnvPrefix("TM")
			viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
			viper.AutomaticEnv()
			t.Setenv("TM_WITNESS_TRUST_ANCHOR_PARTS_TOTAL", val)
			viper.SetConfigType("toml")
			require.NoError(t, viper.ReadConfig(strings.NewReader(validTOML("42", "2"))))

			_, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
			require.Error(t, err)
		})
	}
}
