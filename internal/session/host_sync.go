package session

import (
	"context"
	"slices"
	"strings"

	"prison/internal/broker/control"
	"prison/internal/plugin"
	"prison/internal/vault"
)

type InmateSyncReport struct {
	Inmate *plugin.Inmate
	Result plugin.HostSyncResult
	Error  error
}

type inmateSyncMode int

const (
	inmateSyncSeed inmateSyncMode = iota
	inmateSyncMirror
)

type inmateHostOutcome struct {
	Inmate         *plugin.Inmate
	HostResult     plugin.HostSyncResult
	DefaultCarried []string
	DefaultNotes   []string
	SkippedSeed    bool
	MarkSeeded     bool
	HostError      error
	DefaultError   error
	AuthError      error
}

func (s *Session) inmatePlaceholders(
	inmate *plugin.Inmate,
	placeholderTail string,
	authProfiles map[string]string,
	active map[string]*plugin.Credential,
) plugin.Placeholders {
	inBox := authProfiles[inmate.Name] == vault.InBoxInmateProfile
	activeVariable := ""
	if !inBox {
		if cred := active[inmate.Name]; cred != nil {
			activeVariable = cred.Variable
		}
	}
	return plugin.Placeholders{
		PlaceholderTail:  placeholderTail,
		Inmate:           inmate.Name,
		ProjectID:        s.Project.ID,
		ActiveCredential: activeVariable,
		InBoxLogin:       inBox,
	}
}

func (s *Session) syncInmate(
	inmate *plugin.Inmate,
	placeholderTail string,
	authProfiles map[string]string,
	active map[string]*plugin.Credential,
	mode inmateSyncMode,
) inmateHostOutcome {
	outcome := inmateHostOutcome{Inmate: inmate}
	if inmate == nil {
		return outcome
	}
	placeholders := s.inmatePlaceholders(
		inmate, placeholderTail, authProfiles, active)
	persistedHome := s.PersistedHome(inmate)

	if mode == inmateSyncSeed && s.Record != nil &&
		slices.Contains(s.Record.SeededInmates, inmate.Name) {
		outcome.SkippedSeed = true
		outcome.AuthError = plugin.RunAuthOperations(
			inmate, persistedHome, placeholders)
		return outcome
	}

	if len(inmate.Host.Copy) > 0 || len(inmate.Host.JSON) > 0 {
		if mode == inmateSyncMirror {
			result, err := plugin.MirrorHostOperations(
				inmate, s.HomeDir, persistedHome, placeholders)
			outcome.HostResult = result
			outcome.HostError = err
		} else {
			carried, notes, err := plugin.RunHostOperations(
				inmate, s.HomeDir, persistedHome, placeholders)
			outcome.HostResult = plugin.HostSyncResult{
				Carried: carried,
				Notes:   notes,
			}
			outcome.HostError = err
		}
		if outcome.HostError != nil {
			return outcome
		}
	}

	if s.Root != nil {
		defaultCarried, defaultNotes, err := plugin.ApplyDefaults(
			s.Root.InmateDefaultDir(inmate.Name), persistedHome)
		outcome.DefaultCarried = defaultCarried
		outcome.DefaultNotes = defaultNotes
		outcome.DefaultError = err
		if outcome.DefaultError != nil {
			return outcome
		}
	}

	if mode == inmateSyncMirror {
		// `MirrorHostOperations` runs JSON auth operations, so re-run them
		// only when defaults wrote files that can overwrite the result.
		if len(outcome.DefaultCarried) > 0 && len(inmate.Host.JSON) > 0 {
			outcome.AuthError = plugin.RunAuthOperations(
				inmate, persistedHome, placeholders)
			if outcome.AuthError != nil {
				return outcome
			}
		}
	} else {
		outcome.AuthError = plugin.RunAuthOperations(
			inmate, persistedHome, placeholders)
	}

	outcome.MarkSeeded = true
	return outcome
}

func (s *Session) syncInmates(
	ctx context.Context,
	client control.BrokerControl,
	inmates []*plugin.Inmate,
	mode inmateSyncMode,
) ([]inmateHostOutcome, error) {
	if len(inmates) == 0 {
		return nil, nil
	}
	placeholderTail := s.PlaceholderTail()
	authProfiles, authErr := s.inmateAuthProfiles()
	var active map[string]*plugin.Credential
	if authErr == nil {
		active, authErr = s.activeInmateCredentialsForProfiles(
			ctx, client, authProfiles)
	}
	outcomes := make([]inmateHostOutcome, 0, len(inmates))
	seededChanged := false

	for _, inmate := range inmates {
		if authErr != nil && inmate != nil &&
			(inmate.Auth != nil || len(inmate.Host.JSON) > 0) {
			outcomes = append(outcomes, inmateHostOutcome{
				Inmate:    inmate,
				AuthError: authErr,
			})
			continue
		}
		outcome := s.syncInmate(
			inmate, placeholderTail, authProfiles, active, mode)
		if outcome.MarkSeeded && outcome.Inmate != nil && s.Record != nil &&
			!slices.Contains(s.Record.SeededInmates, outcome.Inmate.Name) {
			s.Record.SeededInmates = append(
				s.Record.SeededInmates, outcome.Inmate.Name)
			seededChanged = true
		}
		outcomes = append(outcomes, outcome)
	}

	var saveErr error
	if seededChanged && s.Record != nil && s.Project != nil {
		saveErr = s.Project.SaveRecord(s.Record)
	}
	return outcomes, saveErr
}

// SyncInmatesFromHost mirrors each inmate's host configuration into its
// persisted home directory for this project, overlays global defaults from
// `~/.prison/defaults/<inmate>/`, and re-applies auth plumbing.
func (s *Session) SyncInmatesFromHost(ctx context.Context,
	client control.BrokerControl, inmates []*plugin.Inmate) []InmateSyncReport {
	outcomes, saveErr := s.syncInmates(ctx, client, inmates, inmateSyncMirror)
	if saveErr != nil {
		s.Console().Warn("cannot save project record: %v", saveErr)
	}
	reports := make([]InmateSyncReport, 0, len(outcomes))
	for _, outcome := range outcomes {
		report := InmateSyncReport{
			Inmate: outcome.Inmate,
			Result: outcome.HostResult,
		}
		report.Result.Notes = append(
			report.Result.Notes, outcome.DefaultNotes...)
		if outcome.HostError == nil && outcome.DefaultError == nil {
			for _, item := range outcome.DefaultCarried {
				if !slices.Contains(report.Result.Carried, item) {
					report.Result.Carried = append(report.Result.Carried, item)
				}
				report.Result.Removed = slices.DeleteFunc(
					report.Result.Removed, func(v string) bool {
						return v == item
					})
			}
		}
		switch {
		case outcome.HostError != nil:
			report.Error = outcome.HostError
		case outcome.DefaultError != nil:
			report.Error = outcome.DefaultError
		case outcome.AuthError != nil:
			report.Error = outcome.AuthError
		}
		reports = append(reports, report)
	}
	s.reconcileInmateJSONPlugins(inmates)
	s.reconcileMCP(inmates)
	return reports
}

// SyncInmateAuth runs only the inmate's auth-plumbing host operations (never
// overwriting user configuration such as `settings.json` or skills).
func (s *Session) SyncInmateAuth(ctx context.Context,
	client control.BrokerControl, inmate *plugin.Inmate) {
	if inmate == nil || len(inmate.Host.JSON) == 0 {
		return
	}
	authProfiles, err := s.inmateAuthProfiles()
	if err != nil {
		s.Console().Warn("%s: %v", inmate.Name, err)
		return
	}
	var active map[string]*plugin.Credential
	if authProfiles[inmate.Name] != vault.InBoxInmateProfile {
		active, err = s.activeInmateCredentialsForProfiles(
			ctx, client, authProfiles)
		if err != nil {
			s.Console().Warn("%s: %v", inmate.Name, err)
			return
		}
	}
	placeholders := s.inmatePlaceholders(
		inmate, s.PlaceholderTail(), authProfiles, active)
	if err := plugin.RunAuthOperations(
		inmate, s.PersistedHome(inmate), placeholders); err != nil {
		s.Console().Warn("%s: %v", inmate.Name, err)
	}
}

// runHostOperations seeds each inmate's persisted home once from the host and
// `~/.prison/defaults/<inmate>/`, and runs auth plumbing on every `prison up`.
// It only warns on failure because the box works without host configuration.
func (s *Session) runHostOperations(
	ctx context.Context, client control.BrokerControl,
) {
	outcomes, saveErr := s.syncInmates(ctx, client, s.Inmates, inmateSyncSeed)
	for _, outcome := range outcomes {
		if outcome.Inmate == nil {
			continue
		}
		name := outcome.Inmate.Name
		if outcome.SkippedSeed {
			if outcome.AuthError != nil {
				s.Console().Warn("%s: %v", name, outcome.AuthError)
			}
			continue
		}
		if outcome.HostError != nil {
			s.Console().Warn("%s: %v", name, outcome.HostError)
			continue
		}
		if len(outcome.HostResult.Carried) > 0 {
			s.Console().Summary("inherit", "%s: %s", name,
				strings.Join(outcome.HostResult.Carried, ", "))
		}
		for _, note := range outcome.HostResult.Notes {
			s.Console().Warn("%s: %s", name, note)
		}
		if outcome.DefaultError != nil {
			s.Console().Warn("%s: %v", name, outcome.DefaultError)
			continue
		}
		if len(outcome.DefaultCarried) > 0 {
			s.Console().Summary("defaults", "%s: %s", name,
				strings.Join(outcome.DefaultCarried, ", "))
		}
		for _, note := range outcome.DefaultNotes {
			s.Console().Warn("%s: %s", name, note)
		}
		if outcome.AuthError != nil {
			s.Console().Warn("%s: %v", name, outcome.AuthError)
		}
	}
	if saveErr != nil {
		s.Console().Warn("cannot save project record: %v", saveErr)
	}
}

// runBoxCommands ignores failures because no later step uses a hook result.
func (s *Session) runBoxCommands(ctx context.Context) {
	for _, inmate := range s.Inmates {
		line := strings.TrimSpace(inmate.Hooks.BoxCommand)
		if line == "" {
			continue
		}
		_, _, _ = s.RunQuiet(ctx, "bash", "-lc", line)
	}
}
