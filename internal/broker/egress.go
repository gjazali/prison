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
	notify    func()
	now       func() time.Time
}

func newTempEgressTable(now func() time.Time, notify func()) *tempEgressTable {
	return &tempEgressTable{
		byProject: map[string]map[string]*tempEgressRule{},
		notify:    notify,
		now:       now,
	}
}

func (t *tempEgressTable) add(projectID string, patterns []policy.Pattern, ttl time.Duration) {
	if len(patterns) == 0 {
		return
	}
	t.mutex.Lock()
	projectRules := t.byProject[projectID]
	if projectRules == nil {
		projectRules = map[string]*tempEgressRule{}
		t.byProject[projectID] = projectRules
	}
	now := t.now()
	for _, pattern := range patterns {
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
	}
	t.mutex.Unlock()
	t.fireNotify()
}

func (t *tempEgressTable) remove(projectID string, patterns []policy.Pattern) bool {
	if len(patterns) == 0 {
		return false
	}
	t.mutex.Lock()
	projectRules := t.byProject[projectID]
	if len(projectRules) == 0 {
		t.mutex.Unlock()
		return false
	}
	changed := false
	for _, pattern := range patterns {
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
	t.mutex.Unlock()
	if changed {
		t.fireNotify()
	}
	return changed
}

func (t *tempEgressTable) clear(projectID string) bool {
	t.mutex.Lock()
	projectRules := t.byProject[projectID]
	if len(projectRules) == 0 {
		t.mutex.Unlock()
		return false
	}
	for _, rule := range projectRules {
		if rule.timer != nil {
			rule.timer.Stop()
		}
	}
	delete(t.byProject, projectID)
	t.mutex.Unlock()
	t.fireNotify()
	return true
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
	t.fireNotify()
}

func (t *tempEgressTable) patterns(projectID string) []policy.Pattern {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	projectRules := t.byProject[projectID]
	if len(projectRules) == 0 {
		return nil
	}
	now := t.now()
	keys := make([]string, 0, len(projectRules))
	for key, rule := range projectRules {
		if !rule.expiresAt.IsZero() && !now.Before(rule.expiresAt) {
			if rule.timer != nil {
				rule.timer.Stop()
			}
			delete(projectRules, key)
			continue
		}
		keys = append(keys, key)
	}
	if len(projectRules) == 0 {
		delete(t.byProject, projectID)
	}
	sort.Strings(keys)
	out := make([]policy.Pattern, 0, len(keys))
	for _, key := range keys {
		out = append(out, projectRules[key].pattern)
	}
	return out
}

func (t *tempEgressTable) entries(projectID string) []control.TempEgressEntry {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	projectRules := t.byProject[projectID]
	if len(projectRules) == 0 {
		return []control.TempEgressEntry{}
	}
	now := t.now()
	keys := make([]string, 0, len(projectRules))
	for key, rule := range projectRules {
		if !rule.expiresAt.IsZero() && !now.Before(rule.expiresAt) {
			if rule.timer != nil {
				rule.timer.Stop()
			}
			delete(projectRules, key)
			continue
		}
		keys = append(keys, key)
	}
	if len(projectRules) == 0 {
		delete(t.byProject, projectID)
	}
	sort.Strings(keys)
	out := make([]control.TempEgressEntry, 0, len(keys))
	for _, key := range keys {
		rule := projectRules[key]
		entry := control.TempEgressEntry{Pattern: key}
		if !rule.expiresAt.IsZero() {
			expiresAt := rule.expiresAt
			entry.ExpiresAt = &expiresAt
		}
		out = append(out, entry)
	}
	return out
}

func (t *tempEgressTable) fireNotify() {
	if t.notify != nil {
		t.notify()
	}
}

func (broker *Broker) hostsNotifyChannel() <-chan struct{} {
	broker.hostsNotifyMutex.Lock()
	defer broker.hostsNotifyMutex.Unlock()
	return broker.hostsChanged
}

func (broker *Broker) notifyHostsChanged() {
	broker.hostsNotifyMutex.Lock()
	old := broker.hostsChanged
	broker.hostsChanged = make(chan struct{})
	broker.hostsNotifyMutex.Unlock()
	close(old)
}

func (broker *Broker) currentHosts(projectID string) (lines []string, version string, ok bool) {
	snapshot := broker.snapshot(projectID)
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

func (broker *Broker) projectEgressSummary(snapshot *projectSnapshot) control.ProjectEgress {
	floor := patternStrings(broker.floor.Load().patterns)
	profile := patternStrings(snapshot.profileEgress)
	local := patternStrings(snapshot.egress)
	temporary := broker.tempEgress.entries(snapshot.id)
	intercepts := patternStrings(broker.interceptPatterns(snapshot))
	return control.ProjectEgress{
		Floor:      floor,
		Profile:    profile,
		Local:      local,
		Temporary:  temporary,
		Intercepts: intercepts,
	}
}

func patternStrings(patterns []policy.Pattern) []string {
	if len(patterns) == 0 {
		return []string{}
	}
	return policy.NewAllowList(patterns).Strings()
}
