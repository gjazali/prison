package config

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"prison/internal/policy"
)

var projectSchema = tableSchema{
	"prison":      {"inmates"},
	"box":         {"cpus", "memory", "ports", "sudo", "shadow", "workspace", "disk"},
	"setup":       {"commands"},
	"checkpoint":  {"ignore", "auto", "max_auto", "gitignore"},
	"egress":      {"hosts"},
	"secrets":     {"require"},
	"environment": nil,
	"inmates":     nil,
	"inmates.*":   {"marketplaces", "plugins"},
	"mcp":         {"servers"},
	"mcp.servers": {"name", "enabled", "url", "transport", "secret", "headers", "command", "args", "env", "secrets", "inmates"},
}

const secretNameTheBrokerUses = "prison"

// ProjectPrison holds the `[prison]` table. A nil list falls back to the
// global file. An empty list means no inmates.
type ProjectPrison struct {
	Inmates *[]string `toml:"inmates"`
}

// ProjectBox holds the `[box]` table. An empty ports list publishes no ports.
type ProjectBox struct {
	CPUs      *int     `toml:"cpus"`
	Memory    *string  `toml:"memory"`
	Ports     *[]int   `toml:"ports"`
	Sudo      *bool    `toml:"sudo"`
	Shadow    []string `toml:"shadow"`
	Workspace *string  `toml:"workspace"`
	Disk      *string  `toml:"disk"`
}

type ProjectSetup struct {
	Commands []string `toml:"commands"`
}

type ProjectCheckpoint struct {
	Ignore    []string `toml:"ignore"`
	Auto      *bool    `toml:"auto"`
	MaxAuto   *int     `toml:"max_auto"`
	Gitignore *bool    `toml:"gitignore"`
}

type ProjectEgress struct {
	Hosts []string `toml:"hosts"`
}

// ProjectSecrets declares the secrets that the project needs. It does not
// grant access to them.
type ProjectSecrets struct {
	Require []string `toml:"require"`
}

// Project is a project's `prison.toml`. It takes effect only after the user
// trusts it.
type Project struct {
	Prison      ProjectPrison           `toml:"prison"`
	Box         ProjectBox              `toml:"box"`
	Setup       ProjectSetup            `toml:"setup"`
	Checkpoint  ProjectCheckpoint       `toml:"checkpoint"`
	Egress      ProjectEgress           `toml:"egress"`
	Secrets     ProjectSecrets          `toml:"secrets"`
	Environment map[string]string       `toml:"-"`
	Inmates     map[string]InmateConfig `toml:"inmates"`
	MCP         MCPConfig               `toml:"mcp"`
}

// projectDocument holds the raw `[environment]` values before they become
// strings.
type projectDocument struct {
	Project
	Environment map[string]any `toml:"environment"`
}

// LoadProject uses the path only in error messages.
func LoadProject(path string, content []byte) (*Project, error) {
	document := &projectDocument{}
	if err := decodeText(path, content, document, projectSchema); err != nil {
		return nil, err
	}
	project := &document.Project
	environment, err := readEnvironment(document.Environment)
	if err != nil {
		return nil, unusable(path, err)
	}
	project.Environment = environment
	if err := project.validate(); err != nil {
		return nil, unusable(path, err)
	}
	return project, nil
}

// validate also normalizes the shadow paths in place.
func (project *Project) validate() error {
	if project.Prison.Inmates != nil {
		for _, inmate := range *project.Prison.Inmates {
			if err := ValidateInmateSpec(inmate); err != nil {
				return err
			}
		}
	}
	if err := project.validateBox(); err != nil {
		return err
	}
	for _, command := range project.Setup.Commands {
		if err := requireText("every setup command", command); err != nil {
			return err
		}
	}
	for _, pattern := range project.Checkpoint.Ignore {
		_, err := validateRelativePath("every entry in checkpoint.ignore", pattern)
		if err != nil {
			return err
		}
	}
	if project.Checkpoint.MaxAuto != nil {
		err := validateMaxAutoCheckpoints(
			"checkpoint.max_auto", *project.Checkpoint.MaxAuto)
		if err != nil {
			return err
		}
	}
	for _, host := range project.Egress.Hosts {
		if err := requireText("every entry in egress.hosts", host); err != nil {
			return err
		}
		if _, err := policy.ParsePattern(host); err != nil {
			return fmt.Errorf("egress.hosts: %w", err)
		}
	}
	if err := project.validateSecrets(); err != nil {
		return err
	}
	if err := validateInmatesConfig(project.Inmates); err != nil {
		return err
	}
	return validateMCPConfig(project.MCP)
}

func (project *Project) validateBox() error {
	box := &project.Box
	if box.CPUs != nil {
		if err := validateCPUCount("box.cpus", *box.CPUs); err != nil {
			return err
		}
	}
	if box.Memory != nil {
		if err := validateMemorySize("box.memory", *box.Memory); err != nil {
			return err
		}
	}
	if box.Workspace != nil {
		if err := validateWorkspaceMode("box.workspace", *box.Workspace); err != nil {
			return err
		}
	}
	if box.Disk != nil {
		if err := ValidateDiskSize("box.disk", *box.Disk); err != nil {
			return err
		}
	}
	if box.Ports != nil {
		for _, port := range *box.Ports {
			if err := validatePort("every entry in box.ports", port); err != nil {
				return err
			}
		}
	}
	// `ShadowDir` maps "/" to "_", so "a/b" and "a_b" will share a directory.
	shadowByFlattenedName := map[string]string{}
	for index, path := range box.Shadow {
		cleaned, err := validateRelativePath("every entry in box.shadow", path)
		if err != nil {
			return err
		}
		if cleaned == ".git" || strings.HasPrefix(cleaned, ".git/") {
			return fmt.Errorf("box.shadow cannot contain .git")
		}
		flattened := strings.ReplaceAll(cleaned, "/", "_")
		if other, found := shadowByFlattenedName[flattened]; found {
			return fmt.Errorf("box.shadow entries %q and %q "+
				"use the same shadow directory. Remove or rename one",
				other, cleaned)
		}
		shadowByFlattenedName[flattened] = cleaned
		box.Shadow[index] = cleaned
	}
	return nil
}

func (project *Project) validateSecrets() error {
	for _, name := range project.Secrets.Require {
		if err := ValidateName("secret", name); err != nil {
			return err
		}
		if name == secretNameTheBrokerUses {
			return fmt.Errorf("secret name %q is reserved for the broker", name)
		}
	}
	return nil
}

func readEnvironment(table map[string]any) (map[string]string, error) {
	environment := make(map[string]string, len(table))
	for _, name := range slices.Sorted(maps.Keys(table)) {
		if err := ValidateBoxEnvironmentName(name); err != nil {
			return nil, err
		}
		value, err := environmentText(name, table[name])
		if err != nil {
			return nil, err
		}
		description := fmt.Sprintf("environment.%s", name)
		if err := requireSingleLine(description, value); err != nil {
			return nil, err
		}
		environment[name] = value
	}
	return environment, nil
}

func environmentText(name string, value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return typed, nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case int:
		return strconv.Itoa(typed), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	case bool:
		return strconv.FormatBool(typed), nil
	}
	return "", fmt.Errorf(
		"environment.%s must be a string, number, or boolean", name)
}
