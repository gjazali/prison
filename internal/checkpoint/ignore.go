package checkpoint

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const maxGitIgnoreBytes = 1 << 20

var DefaultIgnores = []string{
	".git/",
	".DS_Store",
	"*.prison-partial",
	"*.partial",
}

type ignorePattern struct {
	text          string
	rooted        bool
	directoryOnly bool
}

type Ignore struct {
	patterns []ignorePattern
}

func NewIgnore(patterns []string) *Ignore {
	ignore := &Ignore{}
	for _, pattern := range patterns {
		directoryOnly := strings.HasSuffix(pattern, "/")
		cleaned := strings.TrimRight(pattern, "/")
		if cleaned == "" {
			continue
		}
		ignore.patterns = append(ignore.patterns, ignorePattern{
			text:          cleaned,
			rooted:        strings.Contains(cleaned, "/"),
			directoryOnly: directoryOnly,
		})
	}
	return ignore
}

func (ignore *Ignore) Matches(relativePath string, isDirectory bool) bool {
	if ignore == nil || relativePath == "" {
		return false
	}
	segments := strings.Split(relativePath, "/")
	for _, pattern := range ignore.patterns {
		if pattern.directoryOnly && !isDirectory {
			continue
		}
		if pattern.rooted {
			if matchesPattern(pattern.text, relativePath) {
				return true
			}
			for depth := 1; depth < len(segments); depth++ {
				if matchesPattern(pattern.text,
					strings.Join(segments[:depth], "/")) {
					return true
				}
			}
			continue
		}
		for _, segment := range segments {
			if matchesPattern(pattern.text, segment) {
				return true
			}
		}
	}
	return false
}

func matchesPattern(pattern, subject string) bool {
	matched, err := path.Match(pattern, subject)
	return err == nil && matched
}

// gitIgnoreRule represents a single parsed rule from `.gitignore` or
// `.git/info/exclude`, scoped to `baseDir` (empty for the project root).
type gitIgnoreRule struct {
	baseDir       string
	pattern       string
	segments      []string
	trailingDeep  bool
	negated       bool
	anchored      bool
	directoryOnly bool
}

type gitIgnoreStack struct {
	rules []gitIgnoreRule
}

func loadRootGitIgnoreRules(projectDir string) []gitIgnoreRule {
	_, commonDir, ok, err := resolveGitDir(projectDir)
	if err != nil || !ok {
		return nil
	}
	excludePath := filepath.Join(commonDir, "info", "exclude")
	info, err := os.Lstat(excludePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGitIgnoreBytes {
		return nil
	}
	data, err := os.ReadFile(excludePath)
	if err != nil {
		return nil
	}
	return parseGitIgnoreLines("", string(data))
}

func loadDirectoryGitIgnoreRules(project *os.Root, relativeDir string) []gitIgnoreRule {
	target := ".gitignore"
	if relativeDir != "" {
		target = relativeDir + "/.gitignore"
	}
	file, err := openRegularFile(project, target)
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxGitIgnoreBytes+1))
	if err != nil || len(data) > maxGitIgnoreBytes {
		return nil
	}
	return parseGitIgnoreLines(relativeDir, string(data))
}

func parseGitIgnoreLines(baseDir, content string) []gitIgnoreRule {
	var rules []gitIgnoreRule
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = trimUnescapedTrailingSpaces(line)
		if line == "" {
			continue
		}

		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\!`) || strings.HasPrefix(line, `\#`) {
			line = line[1:]
		}
		if line == "" {
			continue
		}

		directoryOnly := false
		if strings.HasSuffix(line, "/") && !strings.HasSuffix(line, `\/`) {
			directoryOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}

		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = strings.TrimLeft(line, "/")
		}
		if line == "" {
			continue
		}
		if strings.Contains(line, "/") {
			anchored = true
		}

		rawSegments := strings.Split(line, "/")
		trailingDeep := len(rawSegments) > 1 && rawSegments[len(rawSegments)-1] == "**"
		segments := make([]string, 0, len(rawSegments))
		for _, seg := range rawSegments {
			if seg == "" {
				continue
			}
			if seg == "**" {
				if len(segments) > 0 && segments[len(segments)-1] == "**" {
					continue
				}
				segments = append(segments, "**")
				continue
			}
			segments = append(segments, collapseInlineDoubleStars(seg))
		}
		if len(segments) == 0 {
			continue
		}

		rules = append(rules, gitIgnoreRule{
			baseDir:       baseDir,
			pattern:       segments[0],
			segments:      segments,
			trailingDeep:  trailingDeep,
			negated:       negated,
			anchored:      anchored,
			directoryOnly: directoryOnly,
		})
	}
	return rules
}

func trimUnescapedTrailingSpaces(line string) string {
	end := len(line)
	for end > 0 && line[end-1] == ' ' {
		backslashes := 0
		for i := end - 2; i >= 0 && line[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			// Remove the escaping backslash before the preserved trailing space.
			return line[:end-2] + " "
		}
		end--
	}
	return line[:end]
}

func collapseInlineDoubleStars(segment string) string {
	for strings.Contains(segment, "**") {
		segment = strings.ReplaceAll(segment, "**", "*")
	}
	return segment
}

func (stack gitIgnoreStack) withDirectory(project *os.Root, relativeDir string) gitIgnoreStack {
	added := loadDirectoryGitIgnoreRules(project, relativeDir)
	if len(added) == 0 {
		return stack
	}
	combined := make([]gitIgnoreRule, 0, len(stack.rules)+len(added))
	combined = append(combined, stack.rules...)
	combined = append(combined, added...)
	return gitIgnoreStack{rules: combined}
}

func (stack gitIgnoreStack) matches(relativePath string, isDirectory bool) bool {
	if len(stack.rules) == 0 || relativePath == "" {
		return false
	}
	ignored := false
	for _, rule := range stack.rules {
		if rule.matches(relativePath, isDirectory) {
			ignored = !rule.negated
		}
	}
	return ignored
}

func (rule gitIgnoreRule) matches(relativePath string, isDirectory bool) bool {
	if rule.directoryOnly && !isDirectory {
		return false
	}
	subPath := relativePath
	if rule.baseDir != "" {
		prefix := rule.baseDir + "/"
		if !strings.HasPrefix(relativePath, prefix) {
			return false
		}
		subPath = relativePath[len(prefix):]
	}
	if subPath == "" {
		return false
	}
	if !rule.anchored {
		return matchesPattern(rule.pattern, path.Base(subPath))
	}
	return matchGitSegments(rule.segments, strings.Split(subPath, "/"), rule.trailingDeep)
}

func matchGitSegments(patternSegments, pathSegments []string, trailingDeep bool) bool {
	if len(patternSegments) == 0 {
		return len(pathSegments) == 0
	}
	if patternSegments[0] == "**" {
		if len(patternSegments) == 1 {
			if trailingDeep {
				return len(pathSegments) >= 1
			}
			return true
		}
		if matchGitSegments(patternSegments[1:], pathSegments, trailingDeep) {
			return true
		}
		return len(pathSegments) > 0 &&
			matchGitSegments(patternSegments, pathSegments[1:], trailingDeep)
	}
	if len(pathSegments) == 0 {
		return false
	}
	if !matchesPattern(patternSegments[0], pathSegments[0]) {
		return false
	}
	return matchGitSegments(patternSegments[1:], pathSegments[1:], trailingDeep)
}
