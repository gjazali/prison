package config

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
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
)

const DefaultCPUs = 4

const DefaultMemory = "8G"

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

func validateMaxAutoCheckpoints(description string, count int) error {
	if count < 0 || count > maximumAutoCheckpointLimit {
		return fmt.Errorf("%s must be a number from 0 to %d",
			description, maximumAutoCheckpointLimit)
	}
	return nil
}

func validateRelativePath(description, relativePath string) (string, error) {
	if err := requireText(description, relativePath); err != nil {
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
		return "", fmt.Errorf("%s %q is not a clean path in the project",
			description, relativePath)
	}
	return trimmed, nil
}
