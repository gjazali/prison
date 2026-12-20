package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"prison/internal/broker/control"
	"prison/internal/state"
)

const tempEgressRevokeTimeout = 5 * time.Second

type SourceKind string

const (
	SourceKindNone      SourceKind = ""
	SourceKindEmpty     SourceKind = "empty"
	SourceKindDownload  SourceKind = "download"
	SourceKindGit       SourceKind = "git"
	SourceKindLocalFile SourceKind = "local-file"
	SourceKindLocalDir  SourceKind = "local-dir"
)

// SourceSpec describes a one-way workspace seed for a box in hostless mode.
type SourceSpec struct {
	Kind              SourceKind
	Location          string
	Display           string
	Slug              string
	GitEgressPatterns []string
	Extract           bool
	Unwrap            bool
	RecurseSubmodules bool
	AllowLoopback     bool
	httpConfig        *ingestHTTPConfig
}

type SourcePrepareOptions struct {
	RawSource         string
	Empty             bool
	Clone             bool
	Name              string
	Extract           bool
	Unwrap            bool
	ForceDownload     bool
	RecurseSubmodules bool
	AllowLoopback     bool
	httpConfig        *ingestHTTPConfig
}

type IngestResult struct {
	Format    string `json:"format"`
	Entries   int    `json:"entries"`
	Bytes     int64  `json:"bytes"`
	Unwrapped bool   `json:"unwrapped,omitempty"`
}

type guestIngestOptions struct {
	Filename  string
	NoExtract bool
	Unwrap    bool
}

func PrepareSource(ctx context.Context,
	options SourcePrepareOptions) (*SourceSpec, error) {
	rawSource := strings.TrimSpace(options.RawSource)
	name := strings.TrimSpace(options.Name)

	if err := validateSourceFlags(rawSource, name, options); err != nil {
		return nil, err
	}

	if options.Empty {
		slug := "sandbox"
		if name != "" {
			slug = state.SanitizeSlug(name)
		}
		return &SourceSpec{
			Kind: SourceKindEmpty,
			Slug: slug,
		}, nil
	}

	if rawSource == "" {
		return nil, nil
	}

	if strings.Contains(rawSource, "://") {
		return prepareURLSource(ctx, rawSource, name, options)
	}
	return prepareLocalSource(rawSource, name, options)
}

func validateSourceFlags(rawSource, name string,
	options SourcePrepareOptions) error {
	if options.Empty && rawSource != "" {
		return errors.New("cannot combine `--empty` with a source argument")
	}
	if options.Empty && options.Clone {
		return errors.New("cannot combine `--empty` with `--clone`")
	}
	if options.Clone && rawSource != "" {
		return errors.New("cannot combine `--clone` with a source argument. " +
			"Omit `--clone` to create a box from a source")
	}
	if options.ForceDownload && options.RecurseSubmodules {
		return errors.New(
			"cannot combine `--download` with `--recurse-submodules`")
	}
	if name != "" {
		if !options.Empty && rawSource == "" {
			return errors.New(
				"`--name` requires a source argument or `--empty`")
		}
		if state.SanitizeSlug(name) == "" {
			return fmt.Errorf(
				"`--name` %q must contain at least one letter or digit", name)
		}
	}
	if rawSource == "" {
		if options.Extract {
			return errors.New(
				"`--extract` requires a URL or local archive")
		}
		if options.Unwrap {
			return errors.New(
				"`--unwrap` requires a URL or local archive")
		}
		if options.ForceDownload {
			return errors.New(
				"`--download` requires an http:// or https:// URL")
		}
		if options.RecurseSubmodules {
			return errors.New(
				"`--recurse-submodules` requires a Git URL")
		}
	}
	return nil
}

func prepareURLSource(ctx context.Context, rawURL, name string,
	options SourcePrepareOptions) (*SourceSpec, error) {
	cfg := ingestHTTPConfig{AllowLoopback: options.AllowLoopback}
	if options.httpConfig != nil {
		cfg = *options.httpConfig
	}
	classified, err := classifyURL(ctx, rawURL, options.ForceDownload, cfg)
	if err != nil {
		return nil, err
	}
	slug := deriveSlugFromURL(classified.URL)
	if name != "" {
		slug = state.SanitizeSlug(name)
	}
	switch classified.Kind {
	case SourceKindGit:
		if options.Extract {
			return nil, errors.New(
				"cannot use `--extract` with a Git repository URL")
		}
		if options.Unwrap {
			return nil, errors.New(
				"cannot use `--unwrap` with a Git repository URL")
		}
		return &SourceSpec{
			Kind:              SourceKindGit,
			Location:          classified.URL,
			Display:           classified.URL,
			Slug:              slug,
			GitEgressPatterns: classified.GitEgressPatterns,
			RecurseSubmodules: options.RecurseSubmodules,
			AllowLoopback:     cfg.AllowLoopback,
		}, nil
	default:
		if options.RecurseSubmodules {
			return nil, errors.New(
				"cannot use `--recurse-submodules` with a download URL")
		}
		return &SourceSpec{
			Kind:          SourceKindDownload,
			Location:      classified.URL,
			Display:       classified.URL,
			Slug:          slug,
			Extract:       options.Extract || options.Unwrap,
			Unwrap:        options.Unwrap,
			AllowLoopback: cfg.AllowLoopback,
		}, nil
	}
}

func prepareLocalSource(rawPath, name string,
	options SourcePrepareOptions) (*SourceSpec, error) {
	if options.ForceDownload {
		return nil, errors.New(
			"`--download` requires an http:// or https:// URL")
	}
	if options.RecurseSubmodules {
		return nil, errors.New(
			"`--recurse-submodules` requires a Git URL")
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, fmt.Errorf("source path %q is not valid: %w", rawPath, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && looksLikeSCPGitURL(rawPath) {
			return nil, errors.New(
				"prison does not support SSH Git URLs. Use an https:// URL")
		}
		return nil, fmt.Errorf("cannot access source %q: %w", rawPath, err)
	}
	switch {
	case info.IsDir():
		if options.Extract {
			return nil, errors.New(
				"cannot use `--extract` with a local directory")
		}
		if options.Unwrap {
			return nil, errors.New(
				"cannot use `--unwrap` with a local directory")
		}
		realDir, err := validateLocalDirectorySource(absPath)
		if err != nil {
			return nil, err
		}
		slug := deriveSlugFromPath(realDir, true)
		if name != "" {
			slug = state.SanitizeSlug(name)
		}
		return &SourceSpec{
			Kind:     SourceKindLocalDir,
			Location: realDir,
			Display:  realDir,
			Slug:     slug,
		}, nil
	case info.Mode().IsRegular():
		slug := deriveSlugFromPath(absPath, false)
		if name != "" {
			slug = state.SanitizeSlug(name)
		}
		return &SourceSpec{
			Kind:     SourceKindLocalFile,
			Location: absPath,
			Display:  absPath,
			Slug:     slug,
			Extract:  options.Extract || options.Unwrap,
			Unwrap:   options.Unwrap,
		}, nil
	default:
		return nil, fmt.Errorf(
			"source %q must be a regular file or directory", rawPath)
	}
}

func looksLikeSCPGitURL(raw string) bool {
	at := strings.IndexByte(raw, '@')
	colon := strings.IndexByte(raw, ':')
	if at <= 0 || colon <= at+1 {
		return false
	}
	if strings.Contains(raw[:colon], "/") || strings.Contains(raw[:colon], "\\") {
		return false
	}
	return colon+1 < len(raw)
}

func deriveSlugFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "sandbox"
	}
	trimmed := strings.TrimRight(parsed.Path, "/")
	if trimmed != "" && trimmed != "/" {
		base := cleanBasename(path.Base(trimmed))
		if slug := state.SanitizeSlug(stripSlugSuffixes(base)); slug != "" {
			return slug
		}
	}
	if slug := state.SanitizeSlug(parsed.Hostname()); slug != "" {
		return slug
	}
	return "sandbox"
}

func deriveSlugFromPath(localPath string, isDir bool) string {
	base := filepath.Base(localPath)
	if !isDir {
		base = stripSlugSuffixes(base)
	}
	if slug := state.SanitizeSlug(base); slug != "" {
		return slug
	}
	return "sandbox"
}

var slugStripSuffixes = append(
	append([]string(nil), archiveAndPackageSuffixes...), ".git",
)

func stripSlugSuffixes(name string) string {
	lower := strings.ToLower(name)
	for _, suffix := range slugStripSuffixes {
		if strings.HasSuffix(lower, suffix) {
			stem := name[:len(name)-len(suffix)]
			if state.SanitizeSlug(stem) != "" {
				return stem
			}
			return name
		}
	}
	return name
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
