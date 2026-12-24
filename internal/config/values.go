package config

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// forbiddenValueCharacters can break values in files and command lines.
const forbiddenValueCharacters = "\t\n\r\x00"

var memorySizePattern = regexp.MustCompile(`^[1-9][0-9]*[MG]$`)

const (
	minimumCPUCount            = 1
	maximumCPUCount            = 32
	minimumPort                = 1
	maximumPort                = 65535
	maximumAutoCheckpointLimit = 10000
	minimumDiskBytes           = 64 << 20
	maximumDiskBytes           = 16 << 40
)

const DefaultCPUs = 4

const DefaultMemory = "8G"

const DefaultWorkspaceMode = "mount"

const DefaultWorkspaceDisk = "64G"

const DefaultMaxAutoCheckpoints = 20

var DefaultPorts = []int{3000, 5173, 8000, 8080}

// RequireLine rejects empty strings and control characters (including newlines
// and ANSI escapes).
func RequireLine(key, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must be a non-empty string", key)
	}
	// ANSI escapes can rewrite approval prompts.
	if strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("%s must be a single line without control characters", key)
	}
	return nil
}

func requireSingleLine(description, value string) error {
	if strings.ContainsAny(value, forbiddenValueCharacters) {
		return fmt.Errorf("%s must be a single line without tabs", description)
	}
	return nil
}

func requireText(description, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must not be empty", description)
	}
	return requireSingleLine(description, value)
}

func validateCPUCount(description string, count int) error {
	if count < minimumCPUCount || count > maximumCPUCount {
		return fmt.Errorf("%s must be a number from %d to %d",
			description, minimumCPUCount, maximumCPUCount)
	}
	return nil
}

func validateMemorySize(description, size string) error {
	if !memorySizePattern.MatchString(size) {
		return fmt.Errorf(`%s must be a size such as "512M" or "8G"`, description)
	}
	return nil
}

func validatePort(description string, port int) error {
	if port < minimumPort || port > maximumPort {
		return fmt.Errorf("%s must be a number from %d to %d",
			description, minimumPort, maximumPort)
	}
	return nil
}

func ValidatePort(description string, port int) error {
	return validatePort(description, port)
}

func validateWorkspaceMode(description, mode string) error {
	if mode != "mount" && mode != "hostless" {
		return fmt.Errorf(`%s must be "mount" or "hostless"`, description)
	}
	return nil
}

func ValidateDiskSize(description, size string) error {
	if !memorySizePattern.MatchString(size) {
		return fmt.Errorf(`%s must be a size such as "512M" or "64G"`,
			description)
	}
	bytes, err := ParseSizeBytes(size)
	if err != nil {
		return fmt.Errorf("%s: %w", description, err)
	}
	if bytes < minimumDiskBytes {
		return fmt.Errorf("%s must be at least 64M", description)
	}
	if bytes > maximumDiskBytes {
		return fmt.Errorf("%s must be at most 16384G", description)
	}
	return nil
}

// ParseSizeBytes parses a configuration size such as "512M" or "64G" into
// bytes.
func ParseSizeBytes(size string) (int64, error) {
	if !memorySizePattern.MatchString(size) {
		return 0, fmt.Errorf(`size %q must look like "512M" or "64G"`, size)
	}
	unit := size[len(size)-1]
	amount, err := strconv.ParseInt(size[:len(size)-1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("size %q is too large", size)
	}
	var scale int64
	switch unit {
	case 'M':
		scale = 1 << 20
	case 'G':
		scale = 1 << 30
	default:
		return 0, fmt.Errorf("unsupported size unit in %q", size)
	}
	if amount > (1<<63-1)/scale {
		return 0, fmt.Errorf("size %q is too large", size)
	}
	return amount * scale, nil
}

func validateMaxAutoCheckpoints(description string, count int) error {
	if count < 0 || count > maximumAutoCheckpointLimit {
		return fmt.Errorf("%s must be a number from 0 to %d",
			description, maximumAutoCheckpointLimit)
	}
	return nil
}

// FormatEnvironmentValue converts a TOML scalar into a single-line environment
// variable value.
func FormatEnvironmentValue(description string, value any) (string, error) {
	var text string
	switch typed := value.(type) {
	case string:
		text = typed
	case int64:
		text = strconv.FormatInt(typed, 10)
	case int:
		text = strconv.Itoa(typed)
	case float64:
		text = strconv.FormatFloat(typed, 'g', -1, 64)
	case bool:
		text = strconv.FormatBool(typed)
	default:
		return "", fmt.Errorf(
			"%s must be a string, number, or boolean", description)
	}
	if err := requireSingleLine(description, text); err != nil {
		return "", err
	}
	return text, nil
}

// ValidateRelativePath rejects paths outside the root directory and trims
// trailing slashes.
func ValidateRelativePath(description, relativePath string) (string, error) {
	if err := RequireLine(description, relativePath); err != nil {
		return "", err
	}
	if strings.HasPrefix(relativePath, "/") {
		return "", fmt.Errorf("%s must be a relative path", description)
	}
	for _, segment := range strings.Split(relativePath, "/") {
		if segment == ".." {
			return "", fmt.Errorf(`%s must not contain ".."`, description)
		}
	}
	trimmed := strings.TrimRight(relativePath, "/")
	if trimmed == "." || path.Clean(trimmed) != trimmed ||
		!filepath.IsLocal(trimmed) {
		return "", fmt.Errorf("%s %q is not a clean path",
			description, relativePath)
	}
	return trimmed, nil
}
