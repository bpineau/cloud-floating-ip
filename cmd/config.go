package cmd

import (
	"errors"
	"fmt"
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
	v.AutomaticEnv()
	if err := v.BindPFlags(flags); err != nil {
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
	if cfg.Timeout <= 0 {
		return settings{}, errors.New("--timeout must be greater than zero")
	}
	return cfg, cfg.Validate()
}
