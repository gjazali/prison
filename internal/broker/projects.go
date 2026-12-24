package broker

import (
	"crypto/subtle"
	"fmt"
	"os"
	"sort"
	"time"

	"prison/internal/policy"
	"prison/internal/state"
)

// projectSnapshot is read-only. A reload builds a new snapshot.
type projectSnapshot struct {
	id             string
	token          string
	grants         []string
	granted        map[string]bool
	inmateProfiles map[string]string
	profile        *state.Profile
	profileEgress  []policy.Pattern
	egress         []policy.Pattern
	modTimes       map[string]time.Time
}

// projectTable is immutable. Updates swap in a new table.
type projectTable struct {
	byID map[string]*projectSnapshot
	ids  []string
}

// lookupToken compares every token in constant time so that timing
// does not leak a match.
func (table *projectTable) lookupToken(token string) *projectSnapshot {
	candidate := []byte(token)
	var found *projectSnapshot
	for _, id := range table.ids {
		snapshot := table.byID[id]
		if snapshot.token == "" {
			continue
		}
		if subtle.ConstantTimeCompare(candidate, []byte(snapshot.token)) == 1 {
			found = snapshot
		}
	}
	return found
}

func (table *projectTable) withProject(id string, snapshot *projectSnapshot) *projectTable {
	updated := &projectTable{byID: make(map[string]*projectSnapshot, len(table.byID)+1)}
	for existingID, existing := range table.byID {
		if existingID != id {
			updated.byID[existingID] = existing
		}
	}
	if snapshot != nil {
		updated.byID[id] = snapshot
	}
	updated.ids = sortedIDs(updated.byID)
	return updated
}

func sortedIDs(byID map[string]*projectSnapshot) []string {
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

type floorState struct {
	patterns []policy.Pattern
	stamp    string
}

func (broker *Broker) snapshot(id string) *projectSnapshot {
	return broker.projects.Load().byID[id]
}

func (broker *Broker) loadProject(project *state.Project) (*projectSnapshot, error) {
	modTimes, err := project.ModTimes()
	if err != nil {
		return nil, err
	}
	token, _, err := project.TokenIfPresent()
	if err != nil {
		return nil, err
	}
	grants, err := project.Grants()
	if err != nil {
		return nil, err
	}
	egress, err := policy.ParseFile(project.EgressAllowFile())
	if err != nil {
		return nil, err
	}
	profile, err := project.Profile()
	if err != nil {
		return nil, err
	}
	inmateProfiles, err := project.InmateAuthProfiles()
	if err != nil {
		return nil, err
	}
	snapshot := &projectSnapshot{
		id:             project.ID,
		token:          token,
		grants:         grants,
		granted:        make(map[string]bool, len(grants)),
		inmateProfiles: inmateProfiles,
		profile:        profile,
		egress:         egress,
		modTimes:       modTimes,
	}
	for _, name := range grants {
		snapshot.granted[name] = true
	}
	if profile != nil {
		for _, entry := range profile.Egress {
			pattern, err := policy.ParsePattern(entry)
			if err != nil {
				broker.logger.Printf("project %s: skipped profile egress %q: %v",
					project.ID, entry, err)
				continue
			}
			snapshot.profileEgress = append(snapshot.profileEgress, pattern)
		}
	}
	return snapshot, nil
}

func (broker *Broker) reloadProject(id string) error {
	broker.reloadMutex.Lock()
	defer broker.reloadMutex.Unlock()
	project, err := broker.root.ProjectByID(id)
	if err != nil {
		broker.projects.Store(broker.projects.Load().withProject(id, nil))
		broker.tempEgress.clear(id)
		broker.notifyHostsChanged()
		return nil
	}
	snapshot, err := broker.loadProject(project)
	if err != nil {
		broker.noteLoadError(id, err)
		return err
	}
	delete(broker.lastLoadErrors, id)
	broker.projects.Store(broker.projects.Load().withProject(id, snapshot))
	broker.notifyHostsChanged()
	return nil
}

func (broker *Broker) reloadAll() error {
	broker.reloadMutex.Lock()
	defer broker.reloadMutex.Unlock()
	projects, err := broker.root.ListProjects()
	if err != nil {
		return err
	}
	previous := broker.projects.Load()
	table := &projectTable{byID: map[string]*projectSnapshot{}}
	var firstError error
	for _, project := range projects {
		snapshot, err := broker.loadProject(project)
		if err != nil {
			broker.noteLoadError(project.ID, err)
			if firstError == nil {
				firstError = err
			}
			if kept := previous.byID[project.ID]; kept != nil {
				table.byID[project.ID] = kept
			}
			continue
		}
		delete(broker.lastLoadErrors, project.ID)
		table.byID[project.ID] = snapshot
	}
	table.ids = sortedIDs(table.byID)
	broker.projects.Store(table)
	broker.notifyHostsChanged()
	return firstError
}

// noteLoadError logs each distinct error once. The caller must hold
// `reloadMutex`.
func (broker *Broker) noteLoadError(id string, err error) {
	message := err.Error()
	if broker.lastLoadErrors[id] == message {
		return
	}
	broker.lastLoadErrors[id] = message
	broker.logger.Printf("project %s: %s", id, message)
}

func (broker *Broker) pollOnce() {
	broker.reloadFloor()
	projects, err := broker.root.ListProjects()
	if err != nil {
		broker.logger.Print(err)
		return
	}
	table := broker.projects.Load()
	seen := make(map[string]bool, len(projects))
	for _, project := range projects {
		seen[project.ID] = true
		modTimes, err := project.ModTimes()
		if err != nil {
			broker.logger.Print(err)
			continue
		}
		existing := table.byID[project.ID]
		if existing != nil && sameModTimes(existing.modTimes, modTimes) {
			continue
		}
		broker.reloadProject(project.ID)
	}
	for _, id := range table.ids {
		if !seen[id] {
			broker.reloadProject(id)
		}
	}
}

func sameModTimes(before, after map[string]time.Time) bool {
	if len(before) != len(after) {
		return false
	}
	for name, time := range before {
		other, ok := after[name]
		if !ok || !other.Equal(time) {
			return false
		}
	}
	return true
}

func (broker *Broker) reloadFloor() {
	stamp := fileStamp(broker.root.EgressAllowFile())
	current := broker.floor.Load()
	if current.patterns != nil && current.stamp == stamp {
		return
	}
	patterns, err := policy.ParseFile(broker.root.EgressAllowFile())
	if err != nil {
		broker.logger.Print(err)
		if current.patterns != nil {
			return
		}
		patterns = nil
	}
	if len(patterns) == 0 {
		patterns = policy.DefaultFloor()
	}
	broker.floor.Store(&floorState{patterns: patterns, stamp: stamp})
	broker.notifyHostsChanged()
}

func fileStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "absent"
	}
	return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
}
