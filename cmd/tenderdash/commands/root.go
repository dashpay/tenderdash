package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/libs/cli"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/node"
)

const ctxTimeout = 4 * time.Second

// ParseConfig retrieves the default environment configuration,
// sets up the Tendermint root and ensures that the root exists
func ParseConfig(conf *config.Config) (*config.Config, error) {
	// The removed remote signer's key is no longer in the config template, so
	// bind its environment variable explicitly for ValidateBasic to reject it.
	if err := viper.BindEnv("priv-validator.laddr"); err != nil {
		return nil, err
	}
	// A config file written by an earlier release has no witness-trust-anchor
	// section, and an unbound variable would be ignored without it.
	for _, key := range []string{"witness-trust-anchor.height", "witness-trust-anchor.hash"} {
		if err := viper.BindEnv(key); err != nil {
			return nil, err
		}
	}
	if err := viper.Unmarshal(conf); err != nil {
		return nil, err
	}

	conf.SetRoot(conf.RootDir)

	if err := conf.ValidateBasic(); err != nil {
		return nil, fmt.Errorf("error in config file: %w", err)
	}
	return conf, nil
}

// RootCommand constructs the root command-line entry point for Tendermint core.
func RootCommand(conf *config.Config, logger log.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tendermint",
		Short: "BFT state machine replication for applications in any programming languages",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Name() == VersionCmd.Name() {
				return nil
			}

			if err := cli.BindFlagsLoadViper(cmd, args); err != nil {
				return err
			}

			pconf, err := ParseConfig(conf)
			if err != nil {
				return err
			}
			*conf = *pconf
			config.EnsureRoot(conf.RootDir)
			if err := log.OverrideWithNewLogger(logger, conf.LogFormat, conf.LogLevel, conf.LogFilePath); err != nil {
				return err
			}
			if warning := pconf.DeprecatedFieldWarning(); warning != nil {
				logger.Warn("deprecated configuration", "warning", warning)
			}

			node.SetupDeadlockDetection(&conf.BaseConfig)

			return nil
		},
	}
	cmd.PersistentFlags().StringP(cli.HomeFlag, "", os.ExpandEnv(filepath.Join("$HOME", config.DefaultTendermintDir)), "directory for config and data")
	cmd.PersistentFlags().Bool(cli.TraceFlag, false, "print out full stack trace on errors")
	cmd.PersistentFlags().String("log-level", conf.LogLevel, "log level")
	cobra.OnInitialize(func() { cli.InitEnv("TM") })
	return cmd
}
