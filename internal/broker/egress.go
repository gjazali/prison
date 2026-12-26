package broker

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"

	"prison/internal/broker/control"
	"prison/internal/policy"
)

type tempEgressRule struct {
	pattern   policy.Pattern
	expiresAt time.Time
	timer     *time.Timer
}

type tempEgressTable struct {
	mutex     sync.Mutex
	byProject map[string]map[string]*tempEgressRule
	notify    func(projectID string)
	now       func() time.Time
}

func newTempEgressTable(
	now func() time.Time, notify func(projectID string),
) *tempEgressTable {
	return &tempEgressTable{
		byProject: map[string]map[string]*tempEgressRule{},
		notify:    notify,
		now:       now,
	}
}

func (t *tempEgressTable) update(
	projectID string,
	clear bool,
	remove, add []policy.Pattern,
	ttl time.Duration,
) bool {
	t.mutex.Lock()
	changed := false
	if clear {
		if t.clearLocked(projectID) {
			changed = true
		}
	}
	if len(remove) > 0 {
		if projectRules := t.byProject[projectID]; len(projectRules) > 0 {
			for _, pattern := range remove {
				key := pattern.String()
				if existing, ok := projectRules[key]; ok {
					if existing.timer != nil {
						existing.timer.Stop()
					}
					delete(projectRules, key)
					changed = true
				}
			}
			if len(projectRules) == 0 {
				delete(t.byProject, projectID)
			}
		}
	}
	if len(add) > 0 {
		projectRules := t.byProject[projectID]
		if projectRules == nil {
			projectRules = map[string]*tempEgressRule{}
			t.byProject[projectID] = projectRules
		}
		now := t.now()
		for _, pattern := range add {
			key := pattern.String()
			if existing, ok := projectRules[key]; ok && existing.timer != nil {
				existing.timer.Stop()
			}
			rule := &tempEgressRule{pattern: pattern}
			if ttl > 0 {
				expiresAt := now.Add(ttl)
				rule.expiresAt = expiresAt
				rule.timer = time.AfterFunc(ttl, func() {
					t.expire(projectID, key, expiresAt)
				})
			}
			projectRules[key] = rule
			changed = true
		}
	}
	t.mutex.Unlock()
	if changed {
		t.fireNotify(projectID)
	}
	return changed
}

func (t *tempEgressTable) clearLocked(projectID string) bool {
	projectRules := t.byProject[projectID]
	if len(projectRules) == 0 {
		return false
	}
	for _, rule := range projectRules {
		if rule.timer != nil {
			rule.timer.Stop()
		}
	}
	delete(t.byProject, projectID)
	return true
}

func (t *tempEgressTable) clearQuiet(projectID string) bool {
	t.mutex.Lock()
	changed := t.clearLocked(projectID)
	t.mutex.Unlock()
	return changed
}

func (t *tempEgressTable) closeAll() {
	t.mutex.Lock()
	for projectID, projectRules := range t.byProject {
		for _, rule := range projectRules {
			if rule.timer != nil {
				rule.timer.Stop()
			}
		}
		delete(t.byProject, projectID)
	}
	t.mutex.Unlock()
}

func (t *tempEgressTable) expire(projectID, key string, expiresAt time.Time) {
	t.mutex.Lock()
	projectRules := t.byProject[projectID]
	if projectRules == nil {
		t.mutex.Unlock()
		return
	}
	rule, ok := projectRules[key]
	if !ok || !rule.expiresAt.Equal(expiresAt) {
		t.mutex.Unlock()
		return
	}
	delete(projectRules, key)
	if len(projectRules) == 0 {
		delete(t.byProject, projectID)
	}
	t.mutex.Unlock()
	t.fireNotify(projectID)
}

func (t *tempEgressTable) liveKeysLocked(
	projectID string,
) (map[string]*tempEgressRule, []string, bool) {
	projectRules := t.byProject[projectID]
	if len(projectRules) == 0 {
		return nil, nil, false
	}
	now := t.now()
	pruned := false
	keys := make([]string, 0, len(projectRules))
	for key, rule := range projectRules {
		if !rule.expiresAt.IsZero() && !now.Before(rule.expiresAt) {
			if rule.timer != nil {
				rule.timer.Stop()
			}
			delete(projectRules, key)
			pruned = true
			continue
		}
		keys = append(keys, key)
	}
	if len(projectRules) == 0 {
		delete(t.byProject, projectID)
	}
	sort.Strings(keys)
	return projectRules, keys, pruned
}

func (t *tempEgressTable) patterns(projectID string) []policy.Pattern {
	t.mutex.Lock()
	projectRules, keys, pruned := t.liveKeysLocked(projectID)
	var out []policy.Pattern
	if len(keys) > 0 {
		out = make([]policy.Pattern, 0, len(keys))
		for _, key := range keys {
			out = append(out, projectRules[key].pattern)
		}
	}
	t.mutex.Unlock()
	if pruned {
		t.fireNotify(projectID)
	}
	return out
}

func (t *tempEgressTable) entries(projectID string) []control.TempEgressEntry {
	t.mutex.Lock()
	projectRules, keys, pruned := t.liveKeysLocked(projectID)
	out := []control.TempEgressEntry{}
	if len(keys) > 0 {
		out = make([]control.TempEgressEntry, 0, len(keys))
		for _, key := range keys {
			rule := projectRules[key]
			entry := control.TempEgressEntry{Pattern: key}
			if !rule.expiresAt.IsZero() {
				expiresAt := rule.expiresAt
				entry.ExpiresAt = &expiresAt
			}
			out = append(out, entry)
		}
	}
	t.mutex.Unlock()
	if pruned {
		t.fireNotify(projectID)
	}
	return out
}

func (t *tempEgressTable) fireNotify(projectID string) {
	if t.notify != nil {
		t.notify(projectID)
	}
}

func (broker *Broker) allowListFor(
	snapshot *projectSnapshot,
) *policy.AllowList {
	return policy.NewAllowList(
		broker.projects.floorPatterns(),
		snapshot.profileEgress,
		snapshot.egress,
		broker.projects.tempEgressPatterns(snapshot.id),
		snapshot.inmatePatterns,
		broker.vaults.routeInterceptPatterns(snapshot),
	)
}

func (broker *Broker) interceptHosts(snapshot *projectSnapshot) []string {
	routeHosts := broker.vaults.routeInterceptHosts(snapshot)
	if len(routeHosts) == 0 {
		return snapshot.inmateHosts
	}
	if len(snapshot.inmateHosts) == 0 {
		return routeHosts
	}
	seen := make(map[string]bool, len(routeHosts)+len(snapshot.inmateHosts))
	hosts := make([]string, 0, len(routeHosts)+len(snapshot.inmateHosts))
	for _, host := range routeHosts {
		if host != "" && !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
		}
	}
	for _, host := range snapshot.inmateHosts {
		if host != "" && !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
		}
	}
	sort.Strings(hosts)
	return hosts
}

func (broker *Broker) interceptPatterns(
	snapshot *projectSnapshot,
) []policy.Pattern {
	routePatterns := broker.vaults.routeInterceptPatterns(snapshot)
	if len(routePatterns) == 0 {
		return snapshot.inmatePatterns
	}
	if len(snapshot.inmatePatterns) == 0 {
		return routePatterns
	}
	total := len(routePatterns) + len(snapshot.inmatePatterns)
	combined := make([]policy.Pattern, 0, total)
	combined = append(combined, routePatterns...)
	combined = append(combined, snapshot.inmatePatterns...)
	return combined
}

func (broker *Broker) currentHosts(
	projectID string,
) (lines []string, version string, ok bool) {
	snapshot := broker.projects.snapshot(projectID)
	if snapshot == nil {
		return nil, "", false
	}
	lines = broker.allowListFor(snapshot).Strings()
	return lines, hostsListVersion(lines), true
}

func hostsListVersion(lines []string) string {
	var builder strings.Builder
	for _, line := range lines {
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:8])
}

func (broker *Broker) projectEgressSummary(
	snapshot *projectSnapshot,
) control.ProjectEgress {
	return control.ProjectEgress{
		Floor:      patternStrings(broker.projects.floorPatterns()),
		Profile:    patternStrings(snapshot.profileEgress),
		Local:      patternStrings(snapshot.egress),
		Temporary:  broker.projects.tempEgressEntries(snapshot.id),
		Intercepts: patternStrings(broker.interceptPatterns(snapshot)),
	}
}

func patternStrings(patterns []policy.Pattern) []string {
	if len(patterns) == 0 {
		return []string{}
	}
	return policy.NewAllowList(patterns).Strings()
}
