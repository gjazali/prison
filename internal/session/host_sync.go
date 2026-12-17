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

// SyncInmatesFromHost mirrors each inmate's host configuration into its
// persisted home directory for this project, overlays global defaults from
// `~/.prison/defaults/<inmate>/`, and re-applies auth plumbing.
func (s *Session) SyncInmatesFromHost(ctx context.Context,
	client *control.Client, inmates []*plugin.Inmate) []InmateSyncReport {
	placeholderTail := s.PlaceholderTail()
	authProfiles := s.inmateAuthProfiles()
	active := s.ActiveInmateCredentials(ctx, client)
	reports := make([]InmateSyncReport, 0, len(inmates))
	seededChanged := false
	for _, inmate := range inmates {
		report := InmateSyncReport{Inmate: inmate}
		if inmate == nil {
			reports = append(reports, report)
			continue
		}
		placeholders := s.inmatePlaceholders(inmate, placeholderTail, authProfiles, active)
		persistedHome := s.PersistedHome(inmate)
		if len(inmate.Host.Copy) > 0 || len(inmate.Host.JSON) > 0 {
			result, err := plugin.MirrorHostOperations(inmate, s.HomeDir,
				persistedHome, placeholders)
			report.Result = result
			if err != nil {
				report.Error = err
				reports = append(reports, report)
				continue
			}
		}
		if s.Root != nil {
			defaultCarried, defaultNotes, err := plugin.ApplyDefaults(
				s.Root.InmateDefaultDir(inmate.Name), persistedHome)
			report.Result.Notes = append(report.Result.Notes, defaultNotes...)
			if err != nil {
				report.Error = err
				reports = append(reports, report)
				continue
			}
			for _, item := range defaultCarried {
				if !slices.Contains(report.Result.Carried, item) {
					report.Result.Carried = append(report.Result.Carried, item)
				}
				report.Result.Removed = slices.DeleteFunc(report.Result.Removed, func(v string) bool {
					return v == item
				})
			}
			if len(defaultCarried) > 0 && len(inmate.Host.JSON) > 0 {
				if err := plugin.RunAuthOperations(inmate, persistedHome, placeholders); err != nil {
					report.Error = err
					reports = append(reports, report)
					continue
				}
			}
		}
		if s.Record != nil && !slices.Contains(s.Record.SeededInmates, inmate.Name) {
			s.Record.SeededInmates = append(s.Record.SeededInmates, inmate.Name)
			seededChanged = true
		}
		reports = append(reports, report)
	}
	if seededChanged && s.Record != nil && s.Project != nil {
		_ = s.Project.SaveRecord(s.Record)
	}
	s.reconcileInmateJSONPlugins(inmates)
	s.reconcileMCP(inmates)
	return reports
}

// SyncInmateAuth runs only the inmate's auth-plumbing host operations (never
// overwriting user configuration such as settings.json or skills).
func (s *Session) SyncInmateAuth(ctx context.Context,
	client *control.Client, inmate *plugin.Inmate) {
	if inmate == nil || len(inmate.Host.JSON) == 0 {
		return
	}
	authProfiles := s.inmateAuthProfiles()
	var active map[string]*plugin.Credential
	if authProfiles[inmate.Name] != vault.InBoxInmateProfile {
		active = s.ActiveInmateCredentials(ctx, client)
	}
	placeholders := s.inmatePlaceholders(inmate, s.PlaceholderTail(), authProfiles, active)
	if err := plugin.RunAuthOperations(inmate, s.PersistedHome(inmate), placeholders); err != nil {
		s.Console().Warn("%s: %v", inmate.Name, err)
	}
}

// runHostOperations seeds each inmate's persisted home once from the host and
// `~/.prison/defaults/<inmate>/`, and runs auth plumbing on every `prison up`.
// It only warns on failure because the box works without the host configuration.
func (s *Session) runHostOperations(ctx context.Context, client *control.Client) {
	placeholderTail := s.PlaceholderTail()
	authProfiles := s.inmateAuthProfiles()
	active := s.ActiveInmateCredentials(ctx, client)
	seededChanged := false
	for _, inmate := range s.Inmates {
		placeholders := s.inmatePlaceholders(inmate, placeholderTail, authProfiles, active)
		persistedHome := s.PersistedHome(inmate)
		alreadySeeded := s.Record != nil &&
			slices.Contains(s.Record.SeededInmates, inmate.Name)
		if alreadySeeded {
			if err := plugin.RunAuthOperations(inmate, persistedHome, placeholders); err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
			}
			continue
		}

		seedFailed := false
		if len(inmate.Host.Copy) > 0 || len(inmate.Host.JSON) > 0 {
			carried, notes, err := plugin.RunHostOperations(inmate, s.HomeDir,
				persistedHome, placeholders)
			if err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
				seedFailed = true
			} else {
				if len(carried) > 0 {
					s.Console().Summary("inherit", "%s: %s", inmate.Name,
						strings.Join(carried, ", "))
				}
				for _, note := range notes {
					s.Console().Warn("%s: %s", inmate.Name, note)
				}
			}
		}
		if !seedFailed && s.Root != nil {
			defaultCarried, defaultNotes, err := plugin.ApplyDefaults(
				s.Root.InmateDefaultDir(inmate.Name), persistedHome)
			if err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
				seedFailed = true
			} else {
				if len(defaultCarried) > 0 {
					s.Console().Summary("defaults", "%s: %s", inmate.Name,
						strings.Join(defaultCarried, ", "))
				}
				for _, note := range defaultNotes {
					s.Console().Warn("%s: %s", inmate.Name, note)
				}
			}
		}
		if !seedFailed {
			if err := plugin.RunAuthOperations(inmate, persistedHome, placeholders); err != nil {
				s.Console().Warn("%s: %v", inmate.Name, err)
			}
			if s.Record != nil {
				s.Record.SeededInmates = append(s.Record.SeededInmates, inmate.Name)
				seededChanged = true
			}
		}
	}
	if seededChanged && s.Record != nil && s.Project != nil {
		if err := s.Project.SaveRecord(s.Record); err != nil {
			s.Console().Warn("cannot save project record: %v", err)
		}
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
