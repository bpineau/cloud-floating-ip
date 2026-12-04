package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

type settings struct {
	route.Options `mapstructure:",squash"`
	Config        string
	DryRun        bool `mapstructure:"dry-run"`
	Quiet         bool
	Timeout       time.Duration
}

func readConfig(flags *pflag.FlagSet) (settings, error) {
	v := viper.New()
	v.SetEnvPrefix("CFI")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AllowEmptyEnv(true)
	v.AutomaticEnv()
	if err := v.BindPFlag("config", flags.Lookup("config")); err != nil {
		return settings{}, err
	}
	file := v.GetString("config")
	if file == "" {
		v.AddConfigPath("/etc")
		v.SetConfigName("cloud-floating-ip")
	} else {
		v.SetConfigFile(file)
	}
	var missing viper.ConfigFileNotFoundError
	if err := v.ReadInConfig(); err != nil && (file != "" || !errors.As(err, &missing)) {
		return settings{}, fmt.Errorf("read configuration: %w", err)
	}

	// Capture explicit file keys before bound flag defaults appear in AllKeys.
	fileKeys := v.AllKeys()
	if err := v.BindPFlags(flags); err != nil {
		return settings{}, err
	}
	var cfg settings
	// An empty YAML object would otherwise decode to an absent interface selector.
	if _, ok := v.Get("target-ip").(string); !ok {
		return settings{}, errors.New("--target-ip requires an IPv4 or IPv6 address")
	}
	decode := mapstructure.ComposeDecodeHookFunc(
		mapstructure.TextUnmarshallerHookFunc(),
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
	)
	if err := v.UnmarshalExact(&cfg, viper.DecodeHook(decode)); err != nil {
		return settings{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if err := validateExplicitOptions(v, fileKeys, cfg.Tables); err != nil {
		return settings{}, err
	}
	if cfg.Timeout <= 0 {
		return settings{}, errors.New("--timeout must be greater than zero")
	}
	return cfg, cfg.Validate()
}

// An empty setting must not select the local VM, widen the set of route tables,
// or turn a preview into a write. Omitted settings keep their defaults.
func validateExplicitOptions(v *viper.Viper, fileKeys, tables []string) error {
	for _, key := range []string{
		"hoster", "instance", "interface", "subnet", "target-ip", "region", "project",
		"zone", "table", "dry-run",
	} {
		if !v.IsSet(key) {
			if slices.Contains(fileKeys, key) {
				return fmt.Errorf("--%s cannot be null", key)
			}
			continue
		}
		if key == "table" {
			if len(tables) == 0 || slices.ContainsFunc(tables, func(id string) bool {
				return strings.TrimSpace(id) == ""
			}) {
				return errors.New("--table requires a nonempty route table ID")
			}
		} else if strings.TrimSpace(v.GetString(key)) == "" {
			return fmt.Errorf("--%s requires a nonempty value", key)
		}
	}
	return nil
}
