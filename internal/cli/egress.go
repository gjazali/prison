package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/policy"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

func init() {
	registerGroup(addEgressCommands)
}

func addEgressCommands(root *cobra.Command) {
	var boxArgument string
	group := &cobra.Command{
		Use:   "egress",
		Short: "manage allowed egress hosts for this project",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runEgressList(command, boxArgument)
		},
	}
	group.Flags().StringVar(&boxArgument, "box", "",
		"target box name or project id instead of the current directory")
	group.AddCommand(
		newEgressListCommand(),
		newEgressAddCommand(),
		newEgressRemoveCommand(),
	)
	root.AddCommand(group)
}

func newEgressListCommand() *cobra.Command {
	var boxArgument string
	command := &cobra.Command{
		Use:   "list",
		Short: "list allowed egress hosts and their sources",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runEgressList(command, boxArgument)
		},
	}
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name or project id instead of the current directory")
	return command
}

func newEgressAddCommand() *cobra.Command {
	var temp bool
	var ttl string
	var local bool
	var boxArgument string
	command := &cobra.Command{
		Use:   "add <host...>",
		Short: "allow one or more egress hosts immediately",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runEgressAdd(command, arguments, temp, ttl, local, boxArgument)
		},
	}
	command.Flags().BoolVar(&temp, "temp", false,
		"allow only in memory on the running broker without editing prison.toml")
	command.Flags().StringVar(&ttl, "ttl", "",
		"expire a temporary rule after this duration (e.g. 30m, 1h); implies --temp")
	command.Flags().BoolVar(&local, "local", false,
		"save to this machine's project egress-allow file instead of prison.toml")
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name or project id instead of the current directory")
	return command
}

func newEgressRemoveCommand() *cobra.Command {
	var temp bool
	var local bool
	var boxArgument string
	command := &cobra.Command{
		Use:     "rm <host...>",
		Aliases: []string{"remove"},
		Short:   "remove one or more egress hosts immediately",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return runEgressRemove(command, arguments, temp, local, boxArgument)
		},
	}
	command.Flags().BoolVar(&temp, "temp", false,
		"remove only from temporary in-memory broker rules")
	command.Flags().BoolVar(&local, "local", false,
		"remove only from this machine's project egress-allow file")
	command.Flags().StringVar(&boxArgument, "box", "",
		"target box name or project id instead of the current directory")
	return command
}

type egressTarget struct {
	env     *session.Environment
	project *state.Project
	session *session.Session // nil only when --box points to a project whose directory is gone
}

func resolveEgressTarget(boxArgument string) (*egressTarget, error) {
	environment, err := loadEnvironment()
	if err != nil {
		return nil, err
	}
	if boxArgument == "" {
		current, err := environment.OpenCurrent()
		if err != nil {
			return nil, err
		}
		return &egressTarget{
			env:     environment,
			project: current.Project,
			session: current,
		}, nil
	}
	project, err := environment.ResolveBoxArgument(boxArgument)
	if err != nil {
		return nil, err
	}
	target := &egressTarget{
		env:     environment,
		project: project,
	}
	if record, err := project.Record(); err == nil && record != nil && record.Path != "" {
		if info, statErr := os.Stat(record.Path); statErr == nil && info.IsDir() {
			if opened, openErr := environment.Open(record.Path); openErr == nil {
				target.session = opened
			}
		}
	}
	return target, nil
}

// normalizeEgressArguments accepts host patterns or full URLs and returns
// canonical, deduplicated pattern strings.
func normalizeEgressArguments(arguments []string) ([]string, error) {
	seen := make(map[string]bool, len(arguments))
	patterns := make([]string, 0, len(arguments))
	for _, raw := range arguments {
		candidate := strings.TrimSpace(raw)
		if candidate == "" {
			return nil, errors.New("egress host cannot be empty")
		}
		if strings.Contains(candidate, "://") {
			parsed, err := url.Parse(candidate)
			if err != nil || parsed.Hostname() == "" {
				return nil, fmt.Errorf("%q is not a valid host pattern or URL", raw)
			}
			host := parsed.Hostname()
			port := parsed.Port()
			if port != "" && port != "80" && port != "443" {
				candidate = host + ":" + port
			} else {
				candidate = host
			}
		}
		pattern, err := policy.ParsePattern(candidate)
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

func runEgressAdd(
	command *cobra.Command,
	arguments []string,
	temp bool,
	ttl string,
	local bool,
	boxArgument string,
) error {
	if strings.TrimSpace(ttl) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(ttl))
		if err != nil || parsed <= 0 {
			return fmt.Errorf("`--ttl` %q must be a positive duration (e.g. 30m, 1h)", ttl)
		}
		temp = true
	}
	if temp && local {
		return errors.New("cannot combine `--temp`/`--ttl` with `--local`")
	}
	patterns, err := normalizeEgressArguments(arguments)
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	target, err := resolveEgressTarget(boxArgument)
	if err != nil {
		return err
	}
	out := command.OutOrStdout()
	client := control.NewClient(target.env.Root.BrokerSocket())

	switch {
	case temp:
		if !client.Alive(ctx) {
			return errors.New("the broker is not running. Run `prison up`, " +
				"or omit `--temp` to save to prison.toml")
		}
		if _, err := client.UpdateProjectEgress(ctx, target.project.ID, control.TempEgressUpdate{
			Add: patterns,
			TTL: strings.TrimSpace(ttl),
		}); err != nil {
			return err
		}
		if strings.TrimSpace(ttl) != "" {
			fmt.Fprintf(out, "allowed %s temporarily for %s (applied live)\n",
				strings.Join(patterns, ", "), strings.TrimSpace(ttl))
		} else {
			fmt.Fprintf(out, "allowed %s temporarily (applied live)\n",
				strings.Join(patterns, ", "))
		}
		return nil

	case local:
		existing, err := target.project.EgressAllow()
		if err != nil {
			return err
		}
		merged, added := mergeEgressPatterns(existing, patterns)
		if len(added) > 0 {
			if err := target.project.SetEgressAllow(merged); err != nil {
				return err
			}
		}
		live := false
		if client.Alive(ctx) {
			if err := client.UpdateProject(ctx, target.project.ID, control.ProjectUpdate{}); err != nil {
				return err
			}
			live = true
		}
		if len(added) == 0 {
			fmt.Fprintf(out, "already in %s: %s\n",
				target.project.EgressAllowFile(), strings.Join(patterns, ", "))
			return nil
		}
		fmt.Fprintf(out, "added %s to %s (%s)\n",
			strings.Join(added, ", "), target.project.EgressAllowFile(),
			describeBrokerApplyState(live))
		return nil

	default:
		if target.session == nil {
			return errors.New("cannot edit prison.toml because this project directory is unavailable. " +
				"Use `--temp` or `--local`")
		}
		return addEgressToProjectConfig(ctx, out, target.session, client, patterns)
	}
}

func addEgressToProjectConfig(
	ctx context.Context,
	out interface{ Write([]byte) (int, error) },
	current *session.Session,
	client *control.Client,
	patterns []string,
) error {
	existingBytes, existed, err := readConfigForSafeEdit(current)
	if err != nil {
		return err
	}
	proposed, changed, err := config.ApplyProjectPatch(existingBytes, config.ProjectPatch{
		AddEgressHosts: patterns,
	})
	if err != nil {
		return err
	}
	if !changed {
		live := false
		if client.Alive(ctx) {
			if err := pushTrustedConfigToBroker(ctx, current, client, existingBytes); err != nil {
				return err
			}
			live = true
		}
		if live {
			fmt.Fprintf(out, "already in %s: %s (synced with running broker)\n",
				session.ProjectConfigFileName, strings.Join(patterns, ", "))
		} else {
			fmt.Fprintf(out, "already in %s: %s\n",
				session.ProjectConfigFileName, strings.Join(patterns, ", "))
		}
		return nil
	}

	if err := state.WriteFileAtomic(current.ConfigPath, proposed, 0o644); err != nil {
		return err
	}
	live, err := saveTrustedConfigAndPush(ctx, current, proposed)
	if err != nil {
		return err
	}

	added := patterns
	if existed {
		if parsedBefore, parseErr := config.LoadProject(current.ConfigPath, existingBytes); parseErr == nil {
			added = missingCanonicalPatterns(patterns, parsedBefore.Egress.Hosts)
		}
	}
	if len(added) == 0 {
		added = patterns
	}
	fmt.Fprintf(out, "added %s to %s (%s)\n",
		strings.Join(added, ", "), session.ProjectConfigFileName,
		describeBrokerApplyState(live))
	return nil
}

func runEgressRemove(
	command *cobra.Command,
	arguments []string,
	temp bool,
	local bool,
	boxArgument string,
) error {
	if temp && local {
		return errors.New("cannot combine `--temp` with `--local`")
	}
	patterns, err := normalizeEgressArguments(arguments)
	if err != nil {
		return err
	}
	ctx, cancel := commandContext()
	defer cancel()
	target, err := resolveEgressTarget(boxArgument)
	if err != nil {
		return err
	}
	out := command.OutOrStdout()
	client := control.NewClient(target.env.Root.BrokerSocket())
	brokerAlive := client.Alive(ctx)

	if temp && !brokerAlive {
		return errors.New("the broker is not running; there are no temporary egress rules")
	}

	var removedFrom []string
	live := false

	// 1. Temporary rules on the running broker.
	if (temp || !local) && brokerAlive {
		if currentEgress, err := client.ProjectEgress(ctx, target.project.ID); err == nil {
			var matched []string
			for _, entry := range currentEgress.Temporary {
				if slices.Contains(patterns, entry.Pattern) {
					matched = append(matched, entry.Pattern)
				}
			}
			if len(matched) > 0 {
				if _, err := client.UpdateProjectEgress(ctx, target.project.ID, control.TempEgressUpdate{
					Remove: matched,
				}); err != nil {
					return err
				}
				removedFrom = append(removedFrom, "temporary rules")
				live = true
			}
		} else if temp {
			return err
		}
	}

	// 2. Per-project local allowlist file.
	if local || !temp {
		existing, err := target.project.EgressAllow()
		if err != nil {
			return err
		}
		kept, removedLocal := filterOutEgressPatterns(existing, patterns)
		if len(removedLocal) > 0 {
			if err := target.project.SetEgressAllow(kept); err != nil {
				return err
			}
			if brokerAlive {
				if err := client.UpdateProject(ctx, target.project.ID, control.ProjectUpdate{}); err != nil {
					return err
				}
				live = true
			}
			removedFrom = append(removedFrom, target.project.EgressAllowFile())
		}
	}

	// 3. Project prison.toml (default scope only).
	if !temp && !local && target.session != nil {
		configPath := target.session.ConfigPath
		existingBytes, readErr := os.ReadFile(configPath)
		if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
			return fmt.Errorf("cannot read %s: %w", configPath, readErr)
		}
		if readErr == nil {
			parsed, parseErr := config.LoadProject(configPath, existingBytes)
			if parseErr != nil {
				return parseErr
			}
			if hasAnyCanonicalPattern(parsed.Egress.Hosts, patterns) {
				if !isTrustedContent(target.session.Record, existingBytes) {
					return errors.New("prison.toml has untrusted changes. " +
						"Run `prison trust` first, or use `--temp` or `--local`")
				}
				proposed, changed, patchErr := config.ApplyProjectPatch(existingBytes, config.ProjectPatch{
					RemoveEgressHosts: patterns,
				})
				if patchErr != nil {
					return patchErr
				}
				if changed {
					if err := state.WriteFileAtomic(configPath, proposed, 0o644); err != nil {
						return err
					}
					pushed, err := saveTrustedConfigAndPush(ctx, target.session, proposed)
					if err != nil {
						return err
					}
					if pushed {
						live = true
					}
					removedFrom = append(removedFrom, session.ProjectConfigFileName)
				}
			}
		}
	}

	if len(removedFrom) == 0 {
		notes := explainUnremovableEgress(target, patterns)
		if len(notes) > 0 {
			for _, note := range notes {
				fmt.Fprintln(out, note)
			}
			return nil
		}
		fmt.Fprintf(out, "not present in project egress: %s\n", strings.Join(patterns, ", "))
		return nil
	}

	fmt.Fprintf(out, "removed %s from %s (%s)\n",
		strings.Join(patterns, ", "),
		strings.Join(removedFrom, " and "),
		describeBrokerApplyState(live))
	return nil
}

func runEgressList(command *cobra.Command, boxArgument string) error {
	ctx, cancel := commandContext()
	defer cancel()
	target, err := resolveEgressTarget(boxArgument)
	if err != nil {
		return err
	}
	if target.session != nil {
		target.session.WarnAboutUntrustedConfiguration()
	}

	type sourceRecord struct {
		pattern string
		sources []string
	}
	order := []string{}
	byPattern := map[string]*sourceRecord{}
	addSource := func(pattern, source string) {
		if pattern == "" {
			return
		}
		record, ok := byPattern[pattern]
		if !ok {
			record = &sourceRecord{pattern: pattern}
			byPattern[pattern] = record
			order = append(order, pattern)
		}
		if !slices.Contains(record.sources, source) {
			record.sources = append(record.sources, source)
		}
	}

	// Collect floor patterns.
	floorPatterns, err := target.env.Root.FloorAllowList()
	if err != nil {
		return err
	}
	floorLabel := "floor (built-in)"
	if len(floorPatterns) > 0 {
		floorLabel = "floor (" + target.env.Root.EgressAllowFile() + ")"
	} else {
		floorPatterns = policy.DefaultFloor()
	}

	// Collect inmate & prison.toml patterns from session when available.
	var inmateHosts []string
	var configHosts []string
	if target.session != nil {
		authProfiles, _ := target.project.InmateAuthProfiles()
		for _, inmate := range target.session.Inmates {
			for _, host := range inmate.Egress.Hosts {
				if parsed, parseErr := policy.ParsePattern(host); parseErr == nil {
					inmateHosts = append(inmateHosts, parsed.String())
				}
			}
			if inmate.Auth != nil && inmate.Auth.InBox != nil &&
				authProfiles[inmate.Name] == vault.InBoxInmateProfile {
				for _, host := range inmate.Auth.InBox.Hosts {
					if parsed, parseErr := policy.ParsePattern(host); parseErr == nil {
						inmateHosts = append(inmateHosts, parsed.String())
					}
				}
			}
		}
		if target.session.Config != nil {
			for _, host := range target.session.Config.Egress.Hosts {
				if parsed, parseErr := policy.ParsePattern(host); parseErr == nil {
					configHosts = append(configHosts, parsed.String())
				}
			}
		}
	}

	// Query running broker when available for live state (including temp + intercepts).
	client := control.NewClient(target.env.Root.BrokerSocket())
	var brokerEgress *control.ProjectEgress
	if client.Alive(ctx) {
		if fetched, fetchErr := client.ProjectEgress(ctx, target.project.ID); fetchErr == nil {
			brokerEgress = fetched
		}
	}

	if brokerEgress != nil {
		for _, p := range brokerEgress.Floor {
			addSource(p, floorLabel)
		}
		for _, p := range inmateHosts {
			addSource(p, "inmate")
		}
		for _, p := range configHosts {
			addSource(p, session.ProjectConfigFileName)
		}
		for _, p := range brokerEgress.Profile {
			if _, ok := byPattern[p]; !ok {
				addSource(p, "profile")
			}
		}
		for _, p := range brokerEgress.Local {
			addSource(p, "local")
		}
		now := time.Now()
		for _, entry := range brokerEgress.Temporary {
			label := "temp"
			if entry.ExpiresAt != nil {
				remaining := entry.ExpiresAt.Sub(now).Round(time.Second)
				if remaining < 0 {
					remaining = 0
				}
				label = fmt.Sprintf("temp (%s left)", remaining)
			}
			addSource(entry.Pattern, label)
		}
		for _, p := range brokerEgress.Intercepts {
			addSource(p, "intercept")
		}
	} else {
		for _, p := range floorPatterns {
			addSource(p.String(), floorLabel)
		}
		for _, p := range inmateHosts {
			addSource(p, "inmate")
		}
		for _, p := range configHosts {
			addSource(p, session.ProjectConfigFileName)
		}
		localPatterns, err := target.project.EgressAllow()
		if err != nil {
			return err
		}
		for _, p := range localPatterns {
			addSource(p.String(), "local")
		}
	}

	rows := [][]string{{"PATTERN", "SOURCE"}}
	for _, pattern := range order {
		record := byPattern[pattern]
		rows = append(rows, []string{record.pattern, strings.Join(record.sources, ", ")})
	}
	return ui.Table(command.OutOrStdout(), rows)
}

func readConfigForSafeEdit(current *session.Session) ([]byte, bool, error) {
	existingBytes, err := os.ReadFile(current.ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot read %s: %w", current.ConfigPath, err)
	}
	if !isTrustedContent(current.Record, existingBytes) {
		return nil, true, errors.New("prison.toml has untrusted changes. " +
			"Run `prison trust` first, or use `--temp` or `--local`")
	}
	return existingBytes, true, nil
}

func isTrustedContent(record *state.ProjectRecord, content []byte) bool {
	if record == nil || record.TrustedConfigSHA256 == "" {
		return false
	}
	sum := sha256.Sum256(content)
	return record.TrustedConfigSHA256 == hex.EncodeToString(sum[:])
}

func mergeEgressPatterns(existing []policy.Pattern, proposed []string) (merged, added []string) {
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

func filterOutEgressPatterns(existing []policy.Pattern, targets []string) (kept, removed []string) {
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

func explainUnremovableEgress(target *egressTarget, patterns []string) []string {
	floor, _ := target.env.Root.FloorAllowList()
	if len(floor) == 0 {
		floor = policy.DefaultFloor()
	}
	floorSet := map[string]bool{}
	for _, p := range floor {
		floorSet[p.String()] = true
	}
	inmateSet := map[string]bool{}
	if target.session != nil {
		for _, inmate := range target.session.Inmates {
			for _, host := range inmate.Egress.Hosts {
				if p, err := policy.ParsePattern(host); err == nil {
					inmateSet[p.String()] = true
				}
			}
		}
	}
	var notes []string
	for _, p := range patterns {
		switch {
		case floorSet[p]:
			notes = append(notes, fmt.Sprintf("%s is in the floor allowlist (edit %s to override)",
				p, target.env.Root.EgressAllowFile()))
		case inmateSet[p]:
			notes = append(notes, fmt.Sprintf("%s is required by an enabled inmate and cannot be removed here", p))
		}
	}
	return notes
}

func describeBrokerApplyState(live bool) string {
	if live {
		return "applied live"
	}
	return "broker not running; will apply on next `prison up`"
}

func clearProjectTempEgress(ctx context.Context, environment *session.Environment, boxName string) {
	projectID := session.ProjectIDFromBoxName(boxName, environment.Overrides.Domain)
	if projectID == "" {
		return
	}
	client := control.NewClient(environment.Root.BrokerSocket())
	if !client.Alive(ctx) {
		return
	}
	_, _ = client.UpdateProjectEgress(ctx, projectID, control.TempEgressUpdate{Clear: true})
}
