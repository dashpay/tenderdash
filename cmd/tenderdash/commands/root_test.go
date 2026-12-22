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

func TestParseConfigWitnessTrustAnchor(t *testing.T) {
	const hash = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	const hashField = `hash = "` + hash + `"`
	const anchor = "height = 42\n" + hashField
	for _, tc := range []struct {
		name       string
		fields     string
		noSection  bool
		envHeight  string
		envHash    string
		wantHeight int64
		wantErr    string
	}{
		{name: "TOML", fields: anchor, wantHeight: 42},
		{name: "environment override", fields: anchor, envHeight: "99", wantHeight: 99},
		{name: "environment only", noSection: true, envHeight: "99", envHash: hash, wantHeight: 99},
		{name: "environment height only", noSection: true, envHeight: "99", wantErr: "hash is required"},
		{name: "environment hash only", noSection: true, envHash: hash, wantErr: "height must be positive"},
		{name: "negative height", fields: anchor, envHeight: "-1", wantErr: "height must be positive"},
		{name: "missing height", fields: hashField, wantErr: "height must be positive"},
		{name: "missing hash", fields: "height = 42", wantErr: "hash is required"},
		{name: "invalid hash", fields: "height = 42\nhash = \"zz\"", wantErr: "invalid hex in hash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.SetEnvPrefix("TM")
			viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
			viper.AutomaticEnv()
			// An empty variable counts as unset.
			t.Setenv("TM_WITNESS_TRUST_ANCHOR_HEIGHT", tc.envHeight)
			t.Setenv("TM_WITNESS_TRUST_ANCHOR_HASH", tc.envHash)
			// A file written by an earlier release has no section.
			file := "moniker = \"node\"\n"
			if !tc.noSection {
				file += "[witness-trust-anchor]\n" + tc.fields
			}
			viper.SetConfigType("toml")
			require.NoError(t, viper.ReadConfig(strings.NewReader(file)))

			parsed, err := ParseConfig(cfg.DefaultConfig().SetRoot(t.TempDir()))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, "[witness-trust-anchor]")
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantHeight, parsed.WitnessTrustAnchor.Height)
			require.Equal(t, hash, parsed.WitnessTrustAnchor.Hash)
		})
	}
}
