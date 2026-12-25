package ecosystem

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const maxInspectBytes = 1 << 20

type Detection struct {
	Matched          []*Ecosystem
	Shadow           []string
	SetupCommands    []string
	CheckpointIgnore []string
	EgressHosts      []string
	EgressDocs       []string
}

func (d *Detection) Empty() bool {
	return len(d.Shadow) == 0 && len(d.SetupCommands) == 0 &&
		len(d.CheckpointIgnore) == 0 && len(d.EgressHosts) == 0 &&
		len(d.EgressDocs) == 0
}

func Detect(projectDir string, catalog *Catalog) (*Detection, error) {
	probe := &projectProbe{dir: projectDir}
	var candidates []*Ecosystem
	for _, eco := range catalog.Ecosystems {
		matched, err := probe.matches(eco.Detect)
		if err != nil {
			return nil, err
		}
		if matched {
			candidates = append(candidates, eco)
		}
	}

	bestByGroup := map[string]*Ecosystem{}
	var ungrouped []*Ecosystem
	for _, eco := range candidates {
		if eco.Group == "" {
			ungrouped = append(ungrouped, eco)
			continue
		}
		current := bestByGroup[eco.Group]
		if current == nil || eco.Priority > current.Priority ||
			(eco.Priority == current.Priority && eco.Name < current.Name) {
			bestByGroup[eco.Group] = eco
		}
	}

	matched := make([]*Ecosystem, 0, len(bestByGroup)+len(ungrouped))
	for _, eco := range bestByGroup {
		matched = append(matched, eco)
	}
	matched = append(matched, ungrouped...)
	sort.Slice(matched, func(i, j int) bool {
		if (matched[i].Group != "") != (matched[j].Group != "") {
			return matched[i].Group != ""
		}
		return matched[i].Name < matched[j].Name
	})

	result := &Detection{Matched: matched}
	var seenShadow, seenHosts map[string]bool
	result.Shadow, seenShadow = collectUnique(matched,
		func(e *Ecosystem) []string { return e.Box.Shadow }, nil)
	result.SetupCommands, _ = collectUnique(matched,
		func(e *Ecosystem) []string { return e.Setup.Commands }, nil)
	result.EgressHosts, seenHosts = collectUnique(matched,
		func(e *Ecosystem) []string { return e.Egress.Hosts }, nil)
	result.EgressDocs, _ = collectUnique(matched,
		func(e *Ecosystem) []string { return e.Egress.Docs },
		func(host string) bool { return seenHosts[host] })
	result.CheckpointIgnore, _ = collectUnique(matched,
		func(e *Ecosystem) []string { return e.Checkpoint.Ignore },
		func(pattern string) bool {
			// Shadowed directories are automatically ignored by checkpoints.
			return seenShadow[strings.TrimSuffix(pattern, "/")]
		})
	return result, nil
}

func collectUnique(
	ecosystems []*Ecosystem,
	items func(*Ecosystem) []string,
	skip func(string) bool,
) ([]string, map[string]bool) {
	seen := map[string]bool{}
	var out []string
	for _, eco := range ecosystems {
		for _, value := range items(eco) {
			if (skip != nil && skip(value)) || seen[value] {
				continue
			}
			seen[value] = true
			out = append(out, value)
		}
	}
	return out, seen
}

type projectProbe struct {
	dir        string
	fileExists map[string]bool
	fileText   map[string]cachedFile
}

type cachedFile struct {
	present bool
	text    string
}

func (p *projectProbe) matches(rule DetectTable) (bool, error) {
	if len(rule.AllFiles) > 0 {
		for _, pattern := range rule.AllFiles {
			if !p.hasFile(pattern) {
				return false, nil
			}
		}
		if len(rule.Files) == 0 && len(rule.Match) == 0 {
			return true, nil
		}
	}
	for _, pattern := range rule.Files {
		if p.hasFile(pattern) {
			return true, nil
		}
	}
	for _, matcher := range rule.Match {
		text, ok := p.readFile(matcher.File)
		if !ok {
			continue
		}
		expression, err := matcher.matcher()
		if err != nil {
			return false, err
		}
		if expression.MatchString(text) {
			return true, nil
		}
	}
	return false, nil
}

func (p *projectProbe) hasFile(pattern string) bool {
	if p.fileExists == nil {
		p.fileExists = map[string]bool{}
	}
	if cached, ok := p.fileExists[pattern]; ok {
		return cached
	}
	found := false
	if strings.ContainsAny(pattern, "*?[") {
		matches, err := filepath.Glob(
			filepath.Join(p.dir, filepath.FromSlash(pattern)))
		found = err == nil && len(matches) > 0
	} else {
		_, err := os.Stat(filepath.Join(p.dir, filepath.FromSlash(pattern)))
		found = err == nil
	}
	p.fileExists[pattern] = found
	return found
}

func (p *projectProbe) readFile(relative string) (string, bool) {
	if p.fileText == nil {
		p.fileText = map[string]cachedFile{}
	}
	if cached, ok := p.fileText[relative]; ok {
		return cached.text, cached.present
	}
	file, err := os.Open(filepath.Join(p.dir, filepath.FromSlash(relative)))
	if err != nil {
		p.fileText[relative] = cachedFile{}
		return "", false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxInspectBytes))
	if err != nil {
		p.fileText[relative] = cachedFile{}
		return "", false
	}
	cached := cachedFile{present: true, text: string(data)}
	p.fileText[relative] = cached
	return cached.text, true
}
