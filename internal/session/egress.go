package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"prison/internal/atomicfile"
	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/policy"
	"prison/internal/state"
)

type EgressScope string

const (
	EgressScopeConfig EgressScope = "config"
	EgressScopeLocal  EgressScope = "local"
	EgressScopeTemp   EgressScope = "temp"
)

type EgressTarget struct {
	Env     *Environment
	Project *state.Project
	// Session is nil only when `--box` targets a project whose directory is
	// gone.
	Session *Session
}

type AddEgressOptions struct {
	Arguments []string
	Temp      bool
	TTL       string
	Local     bool
}

type AddEgressResult struct {
	Scope          EgressScope
	Patterns       []string
	Added          []string
	AlreadyPresent bool
	TargetPath     string
	TTL            string
	AppliedLive    bool
}

type RemoveEgressOptions struct {
	Arguments []string
	Temp      bool
	Local     bool
}

type RemoveEgressResult struct {
	Patterns         []string
	RemovedFrom      []string
	AppliedLive      bool
	UnremovableNotes []string
}

type EgressSourceRow struct {
	Pattern string
	Sources []string
}

func (e *Environment) ResolveEgressTarget(
	boxArgument string,
) (*EgressTarget, error) {
	targetBox := e.targetBox(boxArgument)
	if targetBox == "" {
		current, err := e.OpenCurrent()
		if err != nil {
			return nil, err
		}
		return &EgressTarget{
			Env:     e,
			Project: current.Project,
			Session: current,
		}, nil
	}
	project, err := e.ResolveBoxArgument(targetBox)
	if err != nil {
		return nil, err
	}
	target := &EgressTarget{
		Env:     e,
		Project: project,
	}
	if record, err := project.Record(); err == nil && record != nil {
		hasWorkspace := record.IsHostlessProject() ||
			(record.Path != "" && directoryExists(record.Path))
		if hasWorkspace {
			if opened, openErr := e.OpenProject(project); openErr == nil {
				target.Session = opened
			}
		}
	}
	return target, nil
}

// NormalizeEgressArguments accepts host patterns or full URLs and returns
// canonical, deduplicated pattern strings.
func NormalizeEgressArguments(arguments []string) ([]string, error) {
	seen := make(map[string]bool, len(arguments))
	patterns := make([]string, 0, len(arguments))
	for _, raw := range arguments {
		candidate := strings.TrimSpace(raw)
		if candidate == "" {
			return nil, errors.New("egress host cannot be empty")
		}
		var pattern policy.Pattern
		var err error
		if strings.Contains(candidate, "://") {
			parsed, parseErr := url.Parse(candidate)
			if parseErr != nil || parsed.Hostname() == "" {
				return nil, fmt.Errorf(
					"%q is not a valid host pattern or URL", raw)
			}
			pattern, err = policy.PatternForURL(parsed)
		} else {
			pattern, err = policy.ParsePattern(candidate)
		}
		if err != nil {
			return nil, err
		}
		canonical := pattern.String()
		if !seen[canonical] {
			seen[canonical] = true
			patterns = append(patterns, canonical)
		}
	}
	return patterns, nil
}

func ValidateAddEgressOptions(options AddEgressOptions) error {
	_, _, _, err := parseAddEgressOptions(options)
	return err
}

func parseAddEgressOptions(
	options AddEgressOptions,
) (patterns []string, temp bool, ttl string, err error) {
	ttl = strings.TrimSpace(options.TTL)
	temp = options.Temp
	if ttl != "" {
		parsed, parseErr := time.ParseDuration(ttl)
		if parseErr != nil || parsed <= 0 {
			return nil, false, "", fmt.Errorf(
				"`--ttl` %q must be a positive duration (e.g. 30m, 1h)",
				options.TTL)
		}
		temp = true
	}
	if temp && options.Local {
		return nil, false, "", errors.New(
			"cannot combine `--temp`/`--ttl` with `--local`")
	}
	patterns, err = NormalizeEgressArguments(options.Arguments)
	if err != nil {
		return nil, false, "", err
	}
	return patterns, temp, ttl, nil
}

func ValidateRemoveEgressOptions(options RemoveEgressOptions) error {
	_, err := parseRemoveEgressOptions(options)
	return err
}

func parseRemoveEgressOptions(
	options RemoveEgressOptions,
) ([]string, error) {
	if options.Temp && options.Local {
		return nil, errors.New("cannot combine `--temp` with `--local`")
	}
	return NormalizeEgressArguments(options.Arguments)
}

func (t *EgressTarget) AddEgress(
	ctx context.Context, options AddEgressOptions,
) (*AddEgressResult, error) {
	patterns, temp, ttl, err := parseAddEgressOptions(options)
	if err != nil {
		return nil, err
	}
	client := t.Env.BrokerControl()

	switch {
	case temp:
		if client == nil || !client.Alive(ctx) {
			return nil, errors.New("the broker is not running. Run `prison up`, " +
				"or omit `--temp` to save to prison.toml")
		}
		if _, err := client.UpdateProjectEgress(
			ctx, t.Project.ID, control.TempEgressUpdate{
				Add: patterns,
				TTL: ttl,
			}); err != nil {
			return nil, err
		}
		return &AddEgressResult{
			Scope:       EgressScopeTemp,
			Patterns:    patterns,
			Added:       patterns,
			TTL:         ttl,
			AppliedLive: true,
		}, nil

	case options.Local:
		return t.addLocalEgress(ctx, client, patterns)

	default:
		if t.Session == nil || t.Session.ConfigPath == "" {
			return nil, errors.New(
				"cannot edit prison.toml because this project directory is " +
					"unavailable. Use `--temp` or `--local`")
		}
		return t.addConfigEgress(ctx, patterns)
	}
}

func (t *EgressTarget) addLocalEgress(
	ctx context.Context, client control.BrokerControl, patterns []string,
) (*AddEgressResult, error) {
	existing, err := policy.ParseFile(t.Project.EgressAllowFile())
	if err != nil {
		return nil, err
	}
	merged, added := mergeEgressPatterns(existing, patterns)
	if len(added) > 0 {
		if err := t.Project.SetEgressAllow(merged); err != nil {
			return nil, err
		}
	}
	live := false
	if client != nil && client.Alive(ctx) {
		if err := client.UpdateProject(
			ctx, t.Project.ID, control.ProjectUpdate{}); err != nil {
			return nil, err
		}
		live = true
	}
	return &AddEgressResult{
		Scope:          EgressScopeLocal,
		Patterns:       patterns,
		Added:          added,
		AlreadyPresent: len(added) == 0,
		TargetPath:     t.Project.EgressAllowFile(),
		AppliedLive:    live,
	}, nil
}

func (t *EgressTarget) addConfigEgress(
	ctx context.Context, patterns []string,
) (*AddEgressResult, error) {
	existingBytes, mode, existed, err := readConfigForSafeEdit(t.Session)
	if err != nil {
		return nil, err
	}
	proposed, changed, err := config.ApplyProjectPatch(
		existingBytes, config.ProjectPatch{AddEgressHosts: patterns})
	if err != nil {
		return nil, err
	}
	if !changed {
		live, err := t.Session.syncConfigurationAndPush(ctx, existingBytes)
		if err != nil {
			return nil, err
		}
		return &AddEgressResult{
			Scope:          EgressScopeConfig,
			Patterns:       patterns,
			AlreadyPresent: true,
			TargetPath:     ProjectConfigFileName,
			AppliedLive:    live,
		}, nil
	}
	if err := atomicfile.Write(t.Session.ConfigPath, proposed, mode); err != nil {
		return nil, err
	}
	live, err := t.Session.TrustConfiguration(ctx, proposed)
	if err != nil {
		return nil, err
	}
	added := patterns
	if existed {
		if parsedBefore, parseErr := config.LoadProject(
			t.Session.ConfigPath, existingBytes); parseErr == nil {
			added = missingCanonicalPatterns(patterns, parsedBefore.Egress.Hosts)
		}
	}
	if len(added) == 0 {
		added = patterns
	}
	return &AddEgressResult{
		Scope:       EgressScopeConfig,
		Patterns:    patterns,
		Added:       added,
		TargetPath:  ProjectConfigFileName,
		AppliedLive: live,
	}, nil
}

func (t *EgressTarget) RemoveEgress(
	ctx context.Context, options RemoveEgressOptions,
) (*RemoveEgressResult, error) {
	patterns, err := parseRemoveEgressOptions(options)
	if err != nil {
		return nil, err
	}
	client := t.Env.BrokerControl()
	brokerAlive := client != nil && client.Alive(ctx)
	if options.Temp && !brokerAlive {
		return nil, errors.New(
			"the broker is not running; there are no temporary egress rules")
	}

	editConfig := !options.Temp && !options.Local &&
		t.Session != nil && t.Session.ConfigPath != ""
	var (
		configBytes   []byte
		configMode    os.FileMode
		configExisted bool
	)
	if editConfig {
		configBytes, configMode, configExisted, err = readConfigForSafeEdit(
			t.Session)
		if err != nil {
			return nil, err
		}
	}

	var removedFrom []string
	live := false

	if (options.Temp || !options.Local) && brokerAlive {
		removed, err := removeTempEgress(
			ctx, client, t.Project.ID, patterns, options.Temp)
		if err != nil {
			return nil, err
		}
		if removed {
			removedFrom = append(removedFrom, "temporary rules")
			live = true
		}
	}
	if options.Local || !options.Temp {
		removed, appliedLive, err := removeLocalEgress(
			ctx, client, t.Project, patterns, brokerAlive)
		if err != nil {
			return nil, err
		}
		if removed {
			removedFrom = append(removedFrom, t.Project.EgressAllowFile())
			live = live || appliedLive
		}
	}
	if editConfig && configExisted {
		removed, appliedLive, err := removeConfigEgress(
			ctx, t.Session, configBytes, configMode, patterns)
		if err != nil {
			return nil, err
		}
		if removed {
			removedFrom = append(removedFrom, ProjectConfigFileName)
			live = live || appliedLive
		}
	}

	result := &RemoveEgressResult{
		Patterns:    patterns,
		RemovedFrom: removedFrom,
		AppliedLive: live,
	}
	if len(removedFrom) == 0 {
		result.UnremovableNotes = explainUnremovableEgress(t, patterns)
	}
	return result, nil
}

func (t *EgressTarget) ListEgress(
	ctx context.Context,
) ([]EgressSourceRow, error) {
	if t.Session != nil {
		t.Session.WarnAboutUntrustedConfiguration()
	}
	floorPatterns, floorLabel, err := resolveFloorEgress(t.Env.Root)
	if err != nil {
		return nil, err
	}
	var sessionEntries []EgressEntry
	if t.Session != nil {
		sessionEntries, err = t.Session.EgressEntries()
		if err != nil {
			return nil, err
		}
	}

	client := t.Env.BrokerControl()
	var brokerEgress *control.ProjectEgress
	if client != nil && client.Alive(ctx) {
		if fetched, fetchErr := client.ProjectEgress(
			ctx, t.Project.ID); fetchErr == nil {
			brokerEgress = fetched
		}
	}

	table := newEgressSourceTable()
	if brokerEgress != nil {
		populateBrokerEgressTable(table, brokerEgress, floorLabel, sessionEntries)
	} else {
		err := populateOfflineEgressTable(
			table, t.Project, floorPatterns, floorLabel, sessionEntries)
		if err != nil {
			return nil, err
		}
	}
	return table.entries(), nil
}

func (e *Environment) ClearTempEgress(ctx context.Context, boxName string) {
	projectID := ProjectIDFromBoxName(boxName, e.domain())
	if projectID == "" {
		return
	}
	client := e.BrokerControl()
	if client == nil {
		return
	}
	rpcCtx, cancel := context.WithTimeout(ctx, brokerReloadTimeout)
	defer cancel()
	if !client.Alive(rpcCtx) {
		return
	}
	_, _ = client.UpdateProjectEgress(
		rpcCtx, projectID, control.TempEgressUpdate{Clear: true})
}

func removeTempEgress(
	ctx context.Context,
	client control.BrokerControl,
	projectID string,
	patterns []string,
	strict bool,
) (bool, error) {
	currentEgress, err := client.ProjectEgress(ctx, projectID)
	if err != nil {
		if strict {
			return false, err
		}
		return false, nil
	}
	var matched []string
	for _, entry := range currentEgress.Temporary {
		if slices.Contains(patterns, entry.Pattern) {
			matched = append(matched, entry.Pattern)
		}
	}
	if len(matched) == 0 {
		return false, nil
	}
	if _, err := client.UpdateProjectEgress(
		ctx, projectID, control.TempEgressUpdate{Remove: matched}); err != nil {
		return false, err
	}
	return true, nil
}

func removeLocalEgress(
	ctx context.Context,
	client control.BrokerControl,
	project *state.Project,
	patterns []string,
	brokerAlive bool,
) (removed, live bool, err error) {
	existing, err := policy.ParseFile(project.EgressAllowFile())
	if err != nil {
		return false, false, err
	}
	kept, removedLocal := filterOutEgressPatterns(existing, patterns)
	if len(removedLocal) == 0 {
		return false, false, nil
	}
	if err := project.SetEgressAllow(kept); err != nil {
		return false, false, err
	}
	if brokerAlive && client != nil {
		if err := client.UpdateProject(
			ctx, project.ID, control.ProjectUpdate{}); err != nil {
			return false, false, err
		}
		live = true
	}
	return true, live, nil
}

const defaultProjectConfigMode os.FileMode = 0o644

func removeConfigEgress(
	ctx context.Context,
	current *Session,
	existingBytes []byte,
	mode os.FileMode,
	patterns []string,
) (removed, live bool, err error) {
	parsed, err := config.LoadProject(current.ConfigPath, existingBytes)
	if err != nil {
		return false, false, err
	}
	if !hasAnyCanonicalPattern(parsed.Egress.Hosts, patterns) {
		return false, false, nil
	}
	proposed, changed, err := config.ApplyProjectPatch(
		existingBytes, config.ProjectPatch{RemoveEgressHosts: patterns})
	if err != nil || !changed {
		return false, false, err
	}
	if err := atomicfile.Write(current.ConfigPath, proposed, mode); err != nil {
		return false, false, err
	}
	live, err = current.TrustConfiguration(ctx, proposed)
	if err != nil {
		return false, false, err
	}
	return true, live, nil
}

func readConfigForSafeEdit(
	current *Session,
) ([]byte, os.FileMode, bool, error) {
	file, err := os.Open(current.ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, defaultProjectConfigMode, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf(
			"cannot read %s: %w", current.ConfigPath, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, 0, false, fmt.Errorf(
			"cannot inspect %s: %w", current.ConfigPath, err)
	}
	existingBytes, err := io.ReadAll(file)
	if err != nil {
		return nil, 0, false, fmt.Errorf(
			"cannot read %s: %w", current.ConfigPath, err)
	}
	if !IsTrustedContent(current.Record, existingBytes) {
		return nil, 0, true, errors.New("prison.toml has untrusted changes. " +
			"Run `prison trust` first, or use `--temp` or `--local`")
	}
	return existingBytes, info.Mode().Perm(), true, nil
}

type egressSourceTable struct {
	order     []string
	byPattern map[string]*EgressSourceRow
}

func newEgressSourceTable() *egressSourceTable {
	return &egressSourceTable{byPattern: map[string]*EgressSourceRow{}}
}

func (table *egressSourceTable) add(pattern, source string) {
	if pattern == "" {
		return
	}
	record, ok := table.byPattern[pattern]
	if !ok {
		record = &EgressSourceRow{Pattern: pattern}
		table.byPattern[pattern] = record
		table.order = append(table.order, pattern)
	}
	if !slices.Contains(record.Sources, source) {
		record.Sources = append(record.Sources, source)
	}
}

func (table *egressSourceTable) has(pattern string) bool {
	_, ok := table.byPattern[pattern]
	return ok
}

func (table *egressSourceTable) entries() []EgressSourceRow {
	rows := make([]EgressSourceRow, 0, len(table.order))
	for _, pattern := range table.order {
		rows = append(rows, *table.byPattern[pattern])
	}
	return rows
}

func resolveFloorEgress(root *state.Root) ([]policy.Pattern, string, error) {
	floorPatterns, err := policy.ParseFile(root.EgressAllowFile())
	if err != nil {
		return nil, "", err
	}
	if len(floorPatterns) > 0 {
		return floorPatterns, "floor (" + root.EgressAllowFile() + ")", nil
	}
	return policy.DefaultFloor(), "floor (built-in)", nil
}

func populateBrokerEgressTable(
	table *egressSourceTable,
	brokerEgress *control.ProjectEgress,
	floorLabel string,
	sessionEntries []EgressEntry,
) {
	for _, p := range brokerEgress.Floor {
		table.add(p, floorLabel)
	}
	for _, entry := range sessionEntries {
		table.add(entry.Pattern, entry.Source)
	}
	for _, p := range brokerEgress.Profile {
		if !table.has(p) {
			table.add(p, "profile")
		}
	}
	for _, p := range brokerEgress.Local {
		table.add(p, "local")
	}
	now := time.Now()
	for _, entry := range brokerEgress.Temporary {
		label := "temp"
		if entry.ExpiresAt != nil {
			remaining := max(entry.ExpiresAt.Sub(now).Round(time.Second), 0)
			label = fmt.Sprintf("temp (%s left)", remaining)
		}
		table.add(entry.Pattern, label)
	}
	for _, p := range brokerEgress.Intercepts {
		table.add(p, "intercept")
	}
}

func populateOfflineEgressTable(
	table *egressSourceTable,
	project *state.Project,
	floorPatterns []policy.Pattern,
	floorLabel string,
	sessionEntries []EgressEntry,
) error {
	for _, p := range floorPatterns {
		table.add(p.String(), floorLabel)
	}
	for _, entry := range sessionEntries {
		table.add(entry.Pattern, entry.Source)
	}
	localPatterns, err := policy.ParseFile(project.EgressAllowFile())
	if err != nil {
		return err
	}
	for _, p := range localPatterns {
		table.add(p.String(), "local")
	}
	return nil
}

func mergeEgressPatterns(
	existing []policy.Pattern, proposed []string,
) (merged, added []string) {
	seen := make(map[string]bool, len(existing)+len(proposed))
	for _, pattern := range existing {
		key := pattern.String()
		if !seen[key] {
			seen[key] = true
			merged = append(merged, key)
		}
	}
	for _, entry := range proposed {
		if !seen[entry] {
			seen[entry] = true
			merged = append(merged, entry)
			added = append(added, entry)
		}
	}
	return merged, added
}

func filterOutEgressPatterns(
	existing []policy.Pattern, targets []string,
) (kept, removed []string) {
	removeSet := make(map[string]bool, len(targets))
	for _, target := range targets {
		removeSet[target] = true
	}
	for _, pattern := range existing {
		key := pattern.String()
		if removeSet[key] {
			removed = append(removed, key)
			continue
		}
		kept = append(kept, key)
	}
	return kept, removed
}

func missingCanonicalPatterns(proposed, existing []string) []string {
	seen := make(map[string]bool, len(existing))
	for _, entry := range existing {
		if parsed, err := policy.ParsePattern(entry); err == nil {
			seen[parsed.String()] = true
		} else {
			seen[entry] = true
		}
	}
	var missing []string
	for _, entry := range proposed {
		if !seen[entry] {
			missing = append(missing, entry)
		}
	}
	return missing
}

func hasAnyCanonicalPattern(existing, targets []string) bool {
	targetSet := make(map[string]bool, len(targets))
	for _, target := range targets {
		targetSet[target] = true
	}
	for _, entry := range existing {
		key := entry
		if parsed, err := policy.ParsePattern(entry); err == nil {
			key = parsed.String()
		}
		if targetSet[key] {
			return true
		}
	}
	return false
}

func explainUnremovableEgress(
	target *EgressTarget, patterns []string,
) []string {
	floor, _ := policy.ParseFile(target.Env.Root.EgressAllowFile())
	if len(floor) == 0 {
		floor = policy.DefaultFloor()
	}
	floorSet := map[string]bool{}
	for _, p := range floor {
		floorSet[p.String()] = true
	}
	inmateSet := map[string]bool{}
	mcpSet := map[string]bool{}
	if target.Session != nil {
		entries, err := target.Session.EgressEntries()
		if err != nil {
			target.Env.Console().Warn(
				"cannot read inmate auth profiles: %v", err)
		}
		for _, entry := range entries {
			switch entry.Source {
			case "inmate":
				inmateSet[entry.Pattern] = true
			case "mcp":
				mcpSet[entry.Pattern] = true
			}
		}
	}
	var notes []string
	for _, p := range patterns {
		switch {
		case floorSet[p]:
			notes = append(notes, fmt.Sprintf(
				"%s is in the floor allowlist (edit %s to override)",
				p, target.Env.Root.EgressAllowFile()))
		case inmateSet[p]:
			notes = append(notes, fmt.Sprintf(
				"%s is required by an enabled inmate and cannot be removed here",
				p))
		case mcpSet[p]:
			notes = append(notes, fmt.Sprintf(
				"%s is required by a configured MCP server and "+
					"cannot be removed here", p))
		}
	}
	return notes
}
