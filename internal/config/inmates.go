package config

import (
	"fmt"
	"maps"
	"slices"
)

// InmateConfig holds declarative per-inmate plugin settings under
// `[inmates.<name>]` in `~/.prison/config.toml` or `prison.toml`.
type InmateConfig struct {
	Marketplaces []string `toml:"marketplaces"`
	Plugins      []string `toml:"plugins"`
}

func validateInmatesConfig(inmates map[string]InmateConfig) error {
	for _, name := range slices.Sorted(maps.Keys(inmates)) {
		if err := ValidateName("inmate", name); err != nil {
			return err
		}
		cfg := inmates[name]
		for _, marketplace := range cfg.Marketplaces {
			if err := RequireLine(fmt.Sprintf("inmates.%s.marketplaces", name), marketplace); err != nil {
				return err
			}
		}
		for _, plugin := range cfg.Plugins {
			if err := RequireLine(fmt.Sprintf("inmates.%s.plugins", name), plugin); err != nil {
				return err
			}
		}
	}
	return nil
}
