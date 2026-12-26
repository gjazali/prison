package session

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"prison/internal/state"
)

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

type urlClassification struct {
	Kind              SourceKind
	URL               string
	GitEgressPatterns []string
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

func classifyURL(ctx context.Context, rawURL string, forceDownload bool,
	cfg ingestHTTPConfig) (urlClassification, error) {
	parsed, err := validateSourceURL(rawURL)
	if err != nil {
		return urlClassification{}, err
	}
	if err := checkURLHostAddresses(ctx, parsed, cfg); err != nil {
		return urlClassification{}, err
	}
	if forceDownload || parsed.RawQuery != "" ||
		hasArchiveOrPackageExtension(parsed.Path) {
		return urlClassification{
			Kind: SourceKindDownload,
			URL:  parsed.String(),
		}, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, ingestProbeTimeout)
	defer cancel()

	smartHosts, isSmartGit, err := runGitProbe(probeCtx, cfg, parsed,
		probeSmartGitHTTP)
	if err != nil {
		return urlClassification{}, err
	}
	if isSmartGit {
		return urlClassification{
			Kind:              SourceKindGit,
			URL:               parsed.String(),
			GitEgressPatterns: smartHosts,
		}, nil
	}

	if strings.HasSuffix(strings.ToLower(strings.TrimRight(parsed.Path, "/")),
		".git") {
		dumbHosts, isDumbGit, err := runGitProbe(probeCtx, cfg, parsed,
			probeDumbGitHead)
		if err != nil {
			return urlClassification{}, err
		}
		if isDumbGit {
			return urlClassification{
				Kind:              SourceKindGit,
				URL:               parsed.String(),
				GitEgressPatterns: dumbHosts,
			}, nil
		}
	}

	return urlClassification{
		Kind: SourceKindDownload,
		URL:  parsed.String(),
	}, nil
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

var archiveAndPackageSuffixes = []string{
	".tar.gz", ".tgz",
	".tar.xz", ".txz",
	".tar.bz2", ".tbz2", ".tbz",
	".tar.zst", ".tar.zstd", ".tzst",
	".tar", ".zip",
	".gz", ".xz", ".bz2", ".zst", ".zstd",
	".whl", ".crate", ".deb", ".rpm",
}

func hasArchiveOrPackageExtension(urlPath string) bool {
	lower := strings.ToLower(strings.TrimRight(urlPath, "/"))
	for _, suffix := range archiveAndPackageSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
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

func filenameFromHTTPResponse(resp *http.Response,
	fallbackURL *url.URL) string {
	if resp != nil {
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				if name := cleanBasename(params["filename"]); name != "" {
					return name
				}
			}
		}
		if resp.Request != nil && resp.Request.URL != nil {
			if name := filenameFromURL(resp.Request.URL); name != "" {
				return name
			}
		}
	}
	if fallbackURL != nil {
		if name := filenameFromURL(fallbackURL); name != "" {
			return name
		}
	}
	return "download"
}

func filenameFromURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if trimmed == "" || trimmed == "/" {
		return ""
	}
	return cleanBasename(path.Base(trimmed))
}

func cleanBasename(raw string) string {
	segments := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	if len(segments) == 0 {
		return ""
	}
	name := strings.TrimSpace(segments[len(segments)-1])
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}
