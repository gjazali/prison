package broker

import (
	"crypto/subtle"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"prison/internal/broker/control"
	"prison/internal/policy"
	"prison/internal/state"
	"prison/internal/vault"
)

type inmateInterceptTarget struct {
	inmate   string
	host     string
	port     int
	wildcard bool
}

func (target inmateInterceptTarget) matches(host string, port int) bool {
	if target.port != port {
		return false
	}
	if target.wildcard {
		return host == target.host || strings.HasSuffix(host, "."+target.host)
	}
	return host == target.host
}

func (target inmateInterceptTarget) patternText() string {
	if target.wildcard {
		return "*." + target.host + ":" + strconv.Itoa(target.port)
	}
	return net.JoinHostPort(target.host, strconv.Itoa(target.port))
}

func parseInmateInterceptEntry(
	inmate, entry string,
) (inmateInterceptTarget, bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return inmateInterceptTarget{}, false
	}
	wildcard := false
	if strings.HasPrefix(trimmed, "*.") {
		wildcard = true
		trimmed = trimmed[2:]
	}
	host, port, ok := policy.SplitHostPort(trimmed, 443)
	if !ok {
		return inmateInterceptTarget{}, false
	}
	if strings.ContainsAny(host, "/*") {
		return inmateInterceptTarget{}, false
	}
	if _, isIP := policy.ParseHostAddr(host); isIP {
		return inmateInterceptTarget{}, false
	}
	return inmateInterceptTarget{
		inmate:   inmate,
		host:     host,
		port:     port,
		wildcard: wildcard,
	}, true
}

type placeholderTokenTarget struct {
	inmate string
	host   string
	port   int
	path   string
}

// projectSnapshot is read-only. A reload builds a new snapshot.
type projectSnapshot struct {
	id                string
	token             string
	granted           map[string]bool
	inmateProfiles    map[string]string
	inmateRoutes      map[string]*state.InmateRoute
	profileEgress     []policy.Pattern
	egress            []policy.Pattern
	inmateIntercepts  []inmateInterceptTarget
	placeholderTokens []placeholderTokenTarget
	inmatePatterns    []policy.Pattern
	inmateHosts       []string
	modTimes          map[string]time.Time
}

func (snapshot *projectSnapshot) inmateRoute(name string) *state.InmateRoute {
	if snapshot == nil {
		return nil
	}
	return snapshot.inmateRoutes[name]
}

func (snapshot *projectSnapshot) interceptInmateFor(
	host string, port int,
) (inmate, authorityHost string, ok bool) {
	if snapshot == nil {
		return "", "", false
	}
	for _, target := range snapshot.inmateIntercepts {
		if target.matches(host, port) {
			return target.inmate, target.host, true
		}
	}
	return "", "", false
}

func (snapshot *projectSnapshot) placeholderTokenInmateFor(
	host string, port int,
) (inmate, tokenPath string, ok bool) {
	if snapshot == nil {
		return "", "", false
	}
	for _, target := range snapshot.placeholderTokens {
		if target.host == host && target.port == port {
			return target.inmate, target.path, true
		}
	}
	return "", "", false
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

func (table *projectTable) withProject(
	id string, snapshot *projectSnapshot,
) *projectTable {
	updated := &projectTable{
		byID: make(map[string]*projectSnapshot, len(table.byID)+1),
	}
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

type projectStore struct {
	root   *state.Root
	logger *log.Logger

	projects       atomic.Pointer[projectTable]
	floor          atomic.Pointer[floorState]
	reloadMutex    sync.Mutex
	lastLoadErrors map[string]string

	hostsNotifyMutex sync.Mutex
	hostsChanged     map[string]chan struct{}
	tempEgress       *tempEgressTable
}

func newProjectStore(
	root *state.Root, logger *log.Logger, now func() time.Time,
) *projectStore {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	store := &projectStore{
		root:           root,
		logger:         logger,
		lastLoadErrors: map[string]string{},
		hostsChanged:   map[string]chan struct{}{},
	}
	store.tempEgress = newTempEgressTable(now, store.notifyProject)
	store.projects.Store(&projectTable{byID: map[string]*projectSnapshot{}})
	store.floor.Store(&floorState{})
	return store
}

func (store *projectStore) snapshot(id string) *projectSnapshot {
	return store.projects.Load().byID[id]
}

func (store *projectStore) lookupToken(token string) *projectSnapshot {
	return store.projects.Load().lookupToken(token)
}

func (store *projectStore) ids() []string {
	return append([]string{}, store.projects.Load().ids...)
}

func (store *projectStore) floorPatterns() []policy.Pattern {
	return store.floor.Load().patterns
}

func (store *projectStore) updateTempEgress(
	projectID string,
	clear bool,
	remove, add []policy.Pattern,
	ttl time.Duration,
) bool {
	return store.tempEgress.update(projectID, clear, remove, add, ttl)
}

func (store *projectStore) tempEgressPatterns(
	projectID string,
) []policy.Pattern {
	return store.tempEgress.patterns(projectID)
}

func (store *projectStore) tempEgressEntries(
	projectID string,
) []control.TempEgressEntry {
	return store.tempEgress.entries(projectID)
}

func (store *projectStore) hostsNotifyChannel(
	projectID string,
) <-chan struct{} {
	store.hostsNotifyMutex.Lock()
	defer store.hostsNotifyMutex.Unlock()
	changed, ok := store.hostsChanged[projectID]
	if !ok {
		changed = make(chan struct{})
		store.hostsChanged[projectID] = changed
	}
	return changed
}

func (store *projectStore) notifyProject(projectID string) {
	store.hostsNotifyMutex.Lock()
	old, ok := store.hostsChanged[projectID]
	if ok {
		delete(store.hostsChanged, projectID)
	}
	store.hostsNotifyMutex.Unlock()
	if ok {
		close(old)
	}
}

func (store *projectStore) notifyAll() {
	store.hostsNotifyMutex.Lock()
	old := store.hostsChanged
	store.hostsChanged = map[string]chan struct{}{}
	store.hostsNotifyMutex.Unlock()
	for _, ch := range old {
		close(ch)
	}
}

func (store *projectStore) close() {
	store.tempEgress.closeAll()
}

func (store *projectStore) loadProject(
	project *state.Project,
) (*projectSnapshot, error) {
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
		granted:        make(map[string]bool, len(grants)),
		inmateProfiles: inmateProfiles,
		egress:         egress,
		modTimes:       modTimes,
	}
	for _, name := range grants {
		snapshot.granted[name] = true
	}
	if profile != nil {
		store.compileProfile(snapshot, profile)
	}
	return snapshot, nil
}

func (store *projectStore) compileProfile(
	snapshot *projectSnapshot, profile *state.Profile,
) {
	for _, entry := range profile.Egress {
		pattern, err := policy.ParsePattern(entry)
		if err != nil {
			store.logger.Printf("project %s: skipped profile egress %q: %v",
				snapshot.id, entry, err)
			continue
		}
		snapshot.profileEgress = append(snapshot.profileEgress, pattern)
	}
	if len(profile.Inmates) == 0 {
		return
	}
	snapshot.inmateRoutes = make(
		map[string]*state.InmateRoute, len(profile.Inmates))
	seenHosts := map[string]bool{}
	addHost := func(host string) {
		if host != "" && !seenHosts[host] {
			seenHosts[host] = true
			snapshot.inmateHosts = append(snapshot.inmateHosts, host)
		}
	}
	addIntercept := func(inmate, entry string) {
		target, ok := parseInmateInterceptEntry(inmate, entry)
		if !ok {
			store.logger.Printf("project %s: skipped inmate intercept %q",
				snapshot.id, entry)
			return
		}
		pattern, err := policy.ParsePattern(target.patternText())
		if err != nil || pattern.IsIP() || pattern.AllPorts ||
			pattern.EffectiveProtocol() != policy.ProtocolTCP ||
			pattern.Host == "" || pattern.Host != target.host ||
			pattern.Wildcard != target.wildcard {
			store.logger.Printf("project %s: skipped inmate intercept %q",
				snapshot.id, entry)
			return
		}
		snapshot.inmateIntercepts = append(snapshot.inmateIntercepts, target)
		snapshot.inmatePatterns = append(snapshot.inmatePatterns, pattern)
		addHost(target.host)
	}
	for index := range profile.Inmates {
		route := &profile.Inmates[index]
		if _, exists := snapshot.inmateRoutes[route.Name]; !exists {
			snapshot.inmateRoutes[route.Name] = route
		}
		if snapshot.inmateProfiles[route.Name] == vault.InBoxInmateProfile {
			continue
		}
		if route.Intercept && route.Upstream != "" {
			addIntercept(route.Name, route.Upstream)
		}
		for _, entry := range route.InterceptHosts {
			addIntercept(route.Name, entry)
		}
		if route.PlaceholderTokenURL == "" {
			continue
		}
		target, ok := parsePlaceholderTokenTarget(
			route.Name, route.PlaceholderTokenURL)
		if !ok {
			store.logger.Printf("project %s: skipped placeholder token URL %q",
				snapshot.id, route.PlaceholderTokenURL)
			continue
		}
		text := net.JoinHostPort(target.host, strconv.Itoa(target.port))
		pattern, err := policy.ParsePattern(text)
		if err != nil || pattern.IsIP() || pattern.Wildcard ||
			pattern.AllPorts || pattern.EffectiveProtocol() != policy.ProtocolTCP ||
			pattern.Host == "" || pattern.Host != target.host {
			store.logger.Printf("project %s: skipped placeholder token URL %q",
				snapshot.id, route.PlaceholderTokenURL)
			continue
		}
		snapshot.placeholderTokens = append(snapshot.placeholderTokens, target)
		snapshot.inmatePatterns = append(snapshot.inmatePatterns, pattern)
		addHost(target.host)
	}
	sort.Strings(snapshot.inmateHosts)
}

func parsePlaceholderTokenTarget(
	inmate, rawURL string,
) (placeholderTokenTarget, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") ||
		parsed.User != nil || parsed.Host == "" || parsed.Path == "" {
		return placeholderTokenTarget{}, false
	}
	host, port, ok := policy.SplitHostPort(parsed.Host, 443)
	if !ok {
		return placeholderTokenTarget{}, false
	}
	if strings.ContainsAny(host, "/*") {
		return placeholderTokenTarget{}, false
	}
	if _, isIP := policy.ParseHostAddr(host); isIP {
		return placeholderTokenTarget{}, false
	}
	return placeholderTokenTarget{
		inmate: inmate,
		host:   host,
		port:   port,
		path:   parsed.Path,
	}, true
}

func (store *projectStore) reloadProject(id string) error {
	store.reloadMutex.Lock()
	defer store.reloadMutex.Unlock()
	project, err := store.root.ProjectByID(id)
	if err != nil {
		delete(store.lastLoadErrors, id)
		store.projects.Store(store.projects.Load().withProject(id, nil))
		store.tempEgress.clearQuiet(id)
		store.notifyProject(id)
		return nil
	}
	snapshot, err := store.loadProject(project)
	if err != nil {
		store.noteLoadError(id, err)
		return err
	}
	delete(store.lastLoadErrors, id)
	store.projects.Store(store.projects.Load().withProject(id, snapshot))
	store.notifyProject(id)
	return nil
}

func (store *projectStore) reloadAll() error {
	store.reloadMutex.Lock()
	defer store.reloadMutex.Unlock()
	projects, err := store.root.ListProjects()
	if err != nil {
		return err
	}
	previous := store.projects.Load()
	table := &projectTable{byID: map[string]*projectSnapshot{}}
	var firstError error
	for _, project := range projects {
		snapshot, err := store.loadProject(project)
		if err != nil {
			store.noteLoadError(project.ID, err)
			if firstError == nil {
				firstError = err
			}
			if kept := previous.byID[project.ID]; kept != nil {
				table.byID[project.ID] = kept
			}
			continue
		}
		delete(store.lastLoadErrors, project.ID)
		table.byID[project.ID] = snapshot
	}
	for _, id := range previous.ids {
		if table.byID[id] == nil {
			delete(store.lastLoadErrors, id)
			store.tempEgress.clearQuiet(id)
		}
	}
	table.ids = sortedIDs(table.byID)
	store.projects.Store(table)
	store.notifyAll()
	return firstError
}

// noteLoadError logs each distinct error once. The caller must hold
// `reloadMutex`.
func (store *projectStore) noteLoadError(id string, err error) {
	message := err.Error()
	if store.lastLoadErrors[id] == message {
		return
	}
	store.lastLoadErrors[id] = message
	store.logger.Printf("project %s: %s", id, message)
}

func (store *projectStore) poll() {
	store.reloadFloor()
	projects, err := store.root.ListProjects()
	if err != nil {
		store.logger.Print(err)
		return
	}
	table := store.projects.Load()
	seen := make(map[string]bool, len(projects))
	for _, project := range projects {
		seen[project.ID] = true
		modTimes, err := project.ModTimes()
		if err != nil {
			store.logger.Print(err)
			continue
		}
		existing := table.byID[project.ID]
		if existing != nil && sameModTimes(existing.modTimes, modTimes) {
			continue
		}
		store.reloadProject(project.ID)
	}
	for _, id := range table.ids {
		if !seen[id] {
			store.reloadProject(id)
		}
	}
}

func sameModTimes(before, after map[string]time.Time) bool {
	if len(before) != len(after) {
		return false
	}
	for name, beforeTime := range before {
		other, ok := after[name]
		if !ok || !other.Equal(beforeTime) {
			return false
		}
	}
	return true
}

func (store *projectStore) reloadFloor() {
	store.reloadMutex.Lock()
	defer store.reloadMutex.Unlock()
	stamp := fileStamp(store.root.EgressAllowFile())
	current := store.floor.Load()
	if current.patterns != nil && current.stamp == stamp {
		return
	}
	patterns, err := policy.ParseFile(store.root.EgressAllowFile())
	if err != nil {
		store.logger.Print(err)
		if current.patterns != nil {
			return
		}
		patterns = nil
	}
	if len(patterns) == 0 {
		patterns = policy.DefaultFloor()
	}
	store.floor.Store(&floorState{patterns: patterns, stamp: stamp})
	store.notifyAll()
}

func fileStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "absent"
	}
	return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
}
