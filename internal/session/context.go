// Package session holds the host environment and the project context that
// commands need.
package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"prison"
	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/ecosystem"
	"prison/internal/isolator"
	"prison/internal/plugin"
	"prison/internal/state"
	"prison/internal/ui"
)

const ProjectConfigFileName = "prison.toml"

// Environment is the host context that every command shares. It does not
// change after `Load`.
type Environment struct {
	Assets       fs.FS
	Version      string
	Executable   string
	Overrides    *config.Overrides
	Global       *config.Global
	Root         *state.Root
	Isolator     isolator.Isolator
	Registry     *plugin.Registry
	HostUID      int
	HostGID      int
	HomeDir      string
	WorkDir      string
	LookupEnv    func(string) (string, bool)
	Environ      func() []string
	IO           *ui.Console
	BrokerClient control.BrokerControl
}

type LoadOptions struct {
	Assets       fs.FS
	Version      string
	WorkDir      string
	HomeDir      string
	LookupEnv    func(string) (string, bool)
	Environ      func() []string
	IO           *ui.Console
	Isolator     isolator.Isolator
	BrokerClient control.BrokerControl
}

// BrokerControl returns the configured broker control client or a new client
// targeting the root's broker socket.
func (e *Environment) BrokerControl() control.BrokerControl {
	if e != nil && e.BrokerClient != nil {
		return e.BrokerClient
	}
	if e == nil || e.Root == nil {
		return nil
	}
	return control.NewClient(e.Root.BrokerSocket())
}

// Console returns the environment's console or the process default.
func (e *Environment) Console() *ui.Console {
	if e != nil && e.IO != nil {
		return e.IO
	}
	return ui.Default()
}

func (e *Environment) CurrentDirectory() (string, error) {
	if e != nil && e.WorkDir != "" {
		return e.WorkDir, nil
	}
	return os.Getwd()
}

func (e *Environment) LookupEnvVar(name string) (string, bool) {
	if e != nil && e.LookupEnv != nil {
		return e.LookupEnv(name)
	}
	return os.LookupEnv(name)
}

func (e *Environment) GetEnv(name string) string {
	value, _ := e.LookupEnvVar(name)
	return value
}

func (e *Environment) EnvList() []string {
	if e != nil && e.Environ != nil {
		return e.Environ()
	}
	return os.Environ()
}

func (e *Environment) AllowLoopbackEgress() bool {
	value := strings.ToLower(strings.TrimSpace(
		e.GetEnv("PRISON_ALLOW_LOOPBACK_EGRESS")))
	switch value {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func (e *Environment) LoadEcosystemCatalog(
	explicit string,
) (*ecosystem.Catalog, error) {
	directory := explicit
	if directory == "" && e.Overrides != nil && e.Overrides.Ecosystems != "" {
		directory = e.Overrides.Ecosystems
	}
	if directory == "" {
		directory = e.Root.EcosystemsDir()
	}
	catalog, err := ecosystem.LoadCatalog(directory)
	if err != nil {
		usingDefault := explicit == "" &&
			(e.Overrides == nil || e.Overrides.Ecosystems == "")
		if usingDefault {
			if _, statErr := os.Stat(directory); errors.Is(
				statErr, fs.ErrNotExist) {
				return nil, fmt.Errorf(
					"no ecosystem catalog installed. Run `prison ecosystem " +
						"update` (or set PRISON_ECOSYSTEMS)")
			}
		}
		return nil, err
	}
	return catalog, nil
}

func Load(assets fs.FS, version string) (*Environment, error) {
	return LoadWithOptions(LoadOptions{
		Assets:  assets,
		Version: version,
	})
}

func LoadWithOptions(options LoadOptions) (*Environment, error) {
	lookupEnv := options.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	overrides, err := config.ReadOverrides(lookupEnv)
	if err != nil {
		return nil, err
	}
	root, err := state.OpenRoot(overrides.Root)
	if err != nil {
		return nil, err
	}
	global, err := config.LoadGlobal(root.ConfigFile())
	if err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		executable = os.Args[0]
	}
	assets := options.Assets
	if assets == nil {
		assets = prison.Assets
	}
	bundled, err := fs.Sub(assets, prison.BundledInmatesDir)
	if err != nil {
		return nil, fmt.Errorf(
			"the bundled inmates are missing from this build: %w", err)
	}
	homeDir := options.HomeDir
	if homeDir == "" {
		if options.LookupEnv != nil {
			homeDir, _ = options.LookupEnv("HOME")
		} else {
			homeDir, _ = os.UserHomeDir()
		}
	}
	ioConsole := options.IO
	if ioConsole == nil {
		ioConsole = ui.Default()
	}
	environment := &Environment{
		Assets:       assets,
		Version:      options.Version,
		Executable:   executable,
		Overrides:    overrides,
		Global:       global,
		Root:         root,
		Registry:     plugin.NewRegistry(bundled, root),
		HostUID:      os.Getuid(),
		HostGID:      os.Getgid(),
		HomeDir:      homeDir,
		WorkDir:      options.WorkDir,
		LookupEnv:    options.LookupEnv,
		Environ:      options.Environ,
		IO:           ioConsole,
		BrokerClient: options.BrokerClient,
	}
	if options.Isolator != nil {
		environment.Isolator = options.Isolator
		return environment, nil
	}
	progress := func(format string, arguments ...any) {
		environment.Console().Progress(format, arguments...)
	}
	selected, err := newIsolator(
		root, overrides, assets, executable, options.Version, progress)
	if err != nil {
		return nil, err
	}
	environment.Isolator = selected
	return environment, nil
}

// Session is the project context of a command. Config is nil unless the file
// exists and is trusted.
type Session struct {
	*Environment
	Directory         string
	Project           *state.Project
	Record            *state.ProjectRecord
	ConfigPath        string
	ConfigPresent     bool
	ConfigTrusted     bool
	ConfigHash        string
	ConfigContent     []byte
	Config            *config.Project
	InmateNames       []string
	Inmates           []*plugin.Inmate
	BoxName           string
	AllowGlobalMCP    bool
	ExplicitPorts     *[]int
	ExplicitWorkspace string
	ExplicitDisk      string
	portBlockFree     func(base, size int) bool
}

func (e *Environment) OpenCurrent() (*Session, error) {
	directory, err := e.CurrentDirectory()
	if err != nil {
		return nil, err
	}
	return e.Open(directory)
}

func (e *Environment) Open(directory string) (*Session, error) {
	project, err := e.Root.Project(directory)
	if err != nil {
		return nil, err
	}
	record, err := project.Record()
	if err != nil {
		return nil, err
	}
	realDirectory, err := filepath.EvalSymlinks(directory)
	if err != nil {
		realDirectory = directory
	}
	return e.openProjectSession(project, realDirectory, record)
}

func (e *Environment) OpenProject(project *state.Project) (*Session, error) {
	if project == nil {
		return nil, fmt.Errorf("project is nil")
	}
	record, err := project.Record()
	if err != nil {
		return nil, err
	}
	directory := ""
	if record != nil && record.Path != "" {
		realDirectory, evalErr := filepath.EvalSymlinks(record.Path)
		if evalErr == nil {
			directory = realDirectory
		} else {
			directory = record.Path
		}
	}
	return e.openProjectSession(project, directory, record)
}

func (e *Environment) OpenTarget(boxArgument string) (*Session, error) {
	target := e.targetBox(boxArgument)
	if target == "" {
		return e.OpenCurrent()
	}
	project, err := e.ResolveBoxArgument(target)
	if err != nil {
		return nil, err
	}
	return e.OpenProject(project)
}

func (e *Environment) domain() string {
	if e == nil || e.Overrides == nil {
		return ""
	}
	return e.Overrides.Domain
}

func (e *Environment) targetBox(argument string) string {
	target := strings.TrimSpace(argument)
	if target == "" && e != nil && e.Overrides != nil {
		target = strings.TrimSpace(e.Overrides.Box)
	}
	return target
}

func (e *Environment) imageOverride() string {
	if e == nil || e.Overrides == nil {
		return ""
	}
	return e.Overrides.Image
}

func (e *Environment) openProjectSession(
	project *state.Project, directory string, record *state.ProjectRecord,
) (*Session, error) {
	configPath := ""
	if directory != "" {
		configPath = filepath.Join(directory, ProjectConfigFileName)
	}
	domain := e.domain()
	opened := &Session{
		Environment:    e,
		Directory:      directory,
		Project:        project,
		Record:         record,
		ConfigPath:     configPath,
		BoxName:        project.BoxName(domain),
		AllowGlobalMCP: record != nil && record.AllowGlobalMCP,
	}
	if err := opened.readConfig(); err != nil {
		return nil, err
	}
	opened.InmateNames = config.ResolveInmates(e.Overrides, opened.Config, e.Global)
	var err error
	opened.Inmates, err = e.Registry.Load(opened.InmateNames)
	if err != nil {
		return nil, err
	}
	return opened, nil
}

// readConfig hashes and decodes one read because the box can swap the
// file.
func (s *Session) readConfig() error {
	if s.ConfigPath == "" {
		return nil
	}
	content, err := os.ReadFile(s.ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	digest := sha256.Sum256(content)
	s.ConfigPresent = true
	s.ConfigContent = content
	s.ConfigHash = hex.EncodeToString(digest[:])
	if s.Record == nil || s.Record.TrustedConfigSHA256 != s.ConfigHash {
		return nil
	}
	s.ConfigTrusted = true
	s.Config, err = config.LoadProject(s.ConfigPath, content)
	return err
}

func (e *Environment) ResolveBoxArgument(argument string) (*state.Project, error) {
	target := e.targetBox(argument)
	if target == "" {
		directory, err := e.CurrentDirectory()
		if err != nil {
			return nil, err
		}
		return e.Root.Project(directory)
	}
	domain := e.domain()
	candidate := ProjectIDFromBoxName(target, domain)
	if candidate != "" {
		if project, err := e.Root.ProjectByID(candidate); err == nil {
			return project, nil
		}
	}
	projects, err := e.Root.ListProjects()
	if err != nil {
		return nil, err
	}
	var matches []*state.Project
	for _, project := range projects {
		if project.Slug() == target || project.BoxName(domain) == target {
			matches = append(matches, project)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		names := make([]string, len(matches))
		for index, project := range matches {
			names[index] = project.BoxName(domain)
		}
		sort.Strings(names)
		return nil, fmt.Errorf(
			"more than one box matches %q: %s. Pass the full box name or project id",
			target, strings.Join(names, ", "))
	}
	if candidate != "" {
		return nil, fmt.Errorf("no state for %q. Run `prison list`", target)
	}
	return nil, fmt.Errorf("no box matches %q. Run `prison list`", target)
}

func ProjectIDFromBoxName(boxName, domain string) string {
	candidate := strings.TrimSuffix(boxName, "."+domain)
	if index := strings.LastIndex(candidate, "-"); index >= 0 {
		candidate = candidate[index+1:]
	}
	if !state.IsProjectID(candidate) {
		return ""
	}
	return candidate
}

func (s *Session) WarnAboutUntrustedConfiguration() {
	if !s.ConfigPresent || s.ConfigTrusted {
		return
	}
	if s.wasTrustedBefore() {
		s.Console().Warn(
			"prison.toml changed after approval. Run `prison trust`")
		return
	}
	s.Console().Warn("prison.toml is not trusted. Run `prison trust`")
}

func (s *Session) wasTrustedBefore() bool {
	if s.Record != nil && s.Record.TrustedConfigSHA256 != "" {
		return true
	}
	if s.Project == nil {
		return false
	}
	_, err := os.Stat(s.Project.TrustedConfigCopy())
	return err == nil
}

func (s *Session) InmateByName(name string) (*plugin.Inmate, bool) {
	for _, inmate := range s.Inmates {
		if inmate != nil && inmate.Name == name {
			return inmate, true
		}
	}
	for _, inmate := range s.Inmates {
		if inmate != nil && inmate.HasAlias(name) {
			return inmate, true
		}
	}
	return nil, false
}
