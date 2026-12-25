package config

import "fmt"

const secretNameTheBrokerUses = "prison"

// PrisonConfig represents the `[prison]` table in project and global
// configuration files. A nil list falls back to the next layer, and an empty
// list means no inmates.
type PrisonConfig struct {
	Inmates *[]string `toml:"inmates"`
}

func validateSharedSections(
	prison PrisonConfig,
	maxAuto *int,
	inmates map[string]InmateConfig,
	mcp MCPConfig,
) error {
	if prison.Inmates != nil {
		for _, inmate := range *prison.Inmates {
			if err := ValidateInmateSpec(inmate); err != nil {
				return err
			}
		}
	}
	if maxAuto != nil {
		err := validateMaxAutoCheckpoints("checkpoint.max_auto", *maxAuto)
		if err != nil {
			return err
		}
	}
	if err := validateInmatesConfig(inmates); err != nil {
		return err
	}
	return validateMCPConfig(mcp)
}

func validateSecretName(name string) error {
	if err := ValidateName("secret", name); err != nil {
		return err
	}
	if name == secretNameTheBrokerUses {
		return fmt.Errorf("secret name %q is reserved for the broker", name)
	}
	return nil
}
