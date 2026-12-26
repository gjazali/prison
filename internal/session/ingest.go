package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"prison/internal/broker/control"
	"prison/internal/machine"
	"prison/internal/state"
)

const tempEgressRevokeTimeout = 5 * time.Second

type IngestResult = machine.IngestResult

type guestIngestOptions struct {
	Filename  string
	NoExtract bool
	Unwrap    bool
}

func (e *Environment) NewHostlessSession(spec *SourceSpec) (*Session, error) {
	if spec == nil {
		return nil, errors.New("source specification is missing")
	}
	slug := spec.Slug
	if slug == "" {
		slug = "sandbox"
	}
	project, err := e.Root.NewHostlessProject(slug)
	if err != nil {
		return nil, err
	}
	record := &state.ProjectRecord{
		Slug:          project.Slug(),
		Source:        spec.Display,
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := project.SaveRecord(record); err != nil {
		_ = project.Remove()
		return nil, err
	}
	opened, err := e.OpenProject(project)
	if err != nil {
		_ = project.Remove()
		return nil, err
	}
	return opened, nil
}

// CleanupFailedBox deletes a newly created box and its state directory when
// initial creation or ingestion fails.
func (s *Session) CleanupFailedBox(ctx context.Context) {
	if s == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	s.UnpublishPorts(cleanupCtx, s.BoxName)
	s.ClearTempEgress(cleanupCtx, s.BoxName)
	if s.Isolator != nil {
		_ = s.Isolator.Stop(cleanupCtx, s.BoxName)
		_ = s.Isolator.Delete(cleanupCtx, s.BoxName)
	}
	if s.Project != nil {
		_ = s.Project.Remove()
	}
}

func (s *Session) pendingIngestSource(record *state.ProjectRecord,
	explicit *SourceSpec) *SourceSpec {
	if record != nil && record.Seeded {
		return nil
	}
	if explicit != nil {
		return explicit
	}
	if s.IsHostlessMode() && !s.IsHostlessProject() && s.Directory != "" {
		return &SourceSpec{
			Kind:     SourceKindLocalDir,
			Location: s.Directory,
		}
	}
	return nil
}

func (s *Session) grantTempEgress(ctx context.Context,
	client control.BrokerControl, patterns []string) (func(), error) {
	if client == nil || len(patterns) == 0 {
		return func() {}, nil
	}
	if _, err := client.UpdateProjectEgress(ctx, s.Project.ID,
		control.TempEgressUpdate{Add: patterns}); err != nil {
		return nil, fmt.Errorf("cannot allow temporary Git egress: %w", err)
	}
	var once sync.Once
	revoke := func() {
		once.Do(func() {
			revokeCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), tempEgressRevokeTimeout)
			defer cancel()
			if _, err := client.UpdateProjectEgress(revokeCtx, s.Project.ID,
				control.TempEgressUpdate{Remove: patterns}); err != nil {
				s.Console().Warn(
					"cannot revoke temporary Git egress: %v", err)
			}
		})
	}
	return revoke, nil
}

func (s *Session) ingestWorkspace(ctx context.Context,
	spec *SourceSpec) (*IngestResult, error) {
	if spec == nil {
		return nil, nil
	}
	switch spec.Kind {
	case SourceKindNone, SourceKindEmpty:
		return nil, nil
	case SourceKindDownload:
		return s.ingestDownload(ctx, spec)
	case SourceKindGit:
		return s.ingestGit(ctx, spec)
	case SourceKindLocalFile:
		return s.ingestLocalFile(ctx, spec)
	case SourceKindLocalDir:
		return s.ingestLocalDirectory(ctx, spec)
	default:
		return nil, fmt.Errorf("unsupported source kind %q", spec.Kind)
	}
}

func (s *Session) ingestDownload(ctx context.Context,
	spec *SourceSpec) (*IngestResult, error) {
	parsed, err := validateSourceURL(spec.Location)
	if err != nil {
		return nil, err
	}
	cfg := ingestHTTPConfig{AllowLoopback: spec.AllowLoopback}
	if spec.httpConfig != nil {
		cfg = *spec.httpConfig
	}
	client, err := newSafeHTTPClient(cfg, nil)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()

	s.Console().Progress("downloading %s", spec.Location)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("cannot build download request: %w", err)
	}
	req.Header.Set("User-Agent", "prison")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot download %s: %w", spec.Location, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("download %s returned %s",
			spec.Location, resp.Status)
	}

	filename := filenameFromHTTPResponse(resp, parsed)
	return s.execGuestIngest(ctx, resp.Body, guestIngestOptions{
		Filename:  filename,
		NoExtract: !spec.Extract && !spec.Unwrap,
		Unwrap:    spec.Unwrap,
	})
}

func (s *Session) ingestGit(ctx context.Context,
	spec *SourceSpec) (*IngestResult, error) {
	s.Console().Progress("cloning %s", spec.Location)
	args := []string{
		"git",
		"-c", "protocol.file.allow=never",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"clone",
	}
	if spec.RecurseSubmodules {
		args = append(args, "--recurse-submodules")
	} else {
		args = append(args, "--no-recurse-submodules")
	}
	args = append(args, "--", spec.Location, WorkspaceDir)

	output := &cappedBuffer{}
	status, err := s.Exec(ctx, ExecRequest{
		Command: args,
		WorkDir: GuestHome,
		Environment: []string{
			"LANG=C.UTF-8",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_SSL_CAINFO=" + TrustStorePath,
			"SSL_CERT_FILE=" + TrustStorePath,
		},
		Stdout: output,
		Stderr: output,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot run git clone in the box: %w", err)
	}
	if status != 0 {
		detail := strings.TrimSpace(output.String())
		if detail != "" {
			return nil, fmt.Errorf("git clone failed: %s", detail)
		}
		return nil, fmt.Errorf("git clone exited with status %d", status)
	}
	return &IngestResult{Format: "git"}, nil
}

func (s *Session) execGuestIngest(ctx context.Context, stdin io.Reader,
	options guestIngestOptions) (*IngestResult, error) {
	args := []string{GuestBinary, "ingest", "--dir", WorkspaceDir}
	if options.Filename != "" {
		args = append(args, "--filename", options.Filename)
	}
	if options.NoExtract {
		args = append(args, "--no-extract")
	}
	if options.Unwrap {
		args = append(args, "--unwrap")
	}
	stdout := &cappedBuffer{}
	stderr := &cappedBuffer{}
	status, err := s.Exec(ctx, ExecRequest{
		Command:     args,
		Interactive: stdin != nil,
		WorkDir:     WorkspaceDir,
		Stdin:       stdin,
		Stdout:      stdout,
		Stderr:      stderr,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot ingest into the box: %w", err)
	}
	if status != 0 {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("workspace ingestion failed: %s", detail)
		}
		return nil, fmt.Errorf("workspace ingestion exited with status %d",
			status)
	}
	var report IngestResult
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		return nil, fmt.Errorf(
			"workspace ingestion returned invalid output: %w", err)
	}
	return &report, nil
}
