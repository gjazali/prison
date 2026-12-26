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
	IO           *ui.Console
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

func Load(assets fs.FS, version string) (*Environment, error) {
	overrides, err := config.ReadOverrides(os.LookupEnv)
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
	bundled, err := fs.Sub(assets, prison.BundledInmatesDir)
	if err != nil {
		return nil, fmt.Errorf("the bundled inmates are missing from this build: %w", err)
	}
	homeDir, _ := os.UserHomeDir()
	environment := &Environment{
		Assets:     assets,
		Version:    version,
		Executable: executable,
		Overrides:  overrides,
		Global:     global,
		Root:       root,
		Registry:   plugin.NewRegistry(bundled, root.InmatesDir(), root.TrustDir()),
		HostUID:    os.Getuid(),
		HostGID:    os.Getgid(),
		HomeDir:    homeDir,
		IO:         ui.Default(),
	}
	progress := func(format string, arguments ...any) {
		environment.Console().Progress(format, arguments...)
	}
	selected, err := newIsolator(
		root, overrides, assets, executable, version, progress)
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
}

func (e *Environment) OpenCurrent() (*Session, error) {
	directory, err := os.Getwd()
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
		if realDirectory, evalErr := filepath.EvalSymlinks(record.Path); evalErr == nil {
			directory = realDirectory
		} else {
			directory = record.Path
		}
	}
	return e.openProjectSession(project, directory, record)
}

func (e *Environment) OpenTarget(boxArgument string) (*Session, error) {
	target := strings.TrimSpace(boxArgument)
	if target == "" && e.Overrides != nil {
		target = strings.TrimSpace(e.Overrides.Box)
	}
	if target == "" {
		return e.OpenCurrent()
	}
	project, err := e.ResolveBoxArgument(target)
	if err != nil {
		return nil, err
	}
	return e.OpenProject(project)
}

func (e *Environment) openProjectSession(
	project *state.Project, directory string, record *state.ProjectRecord,
) (*Session, error) {
	configPath := ""
	if directory != "" {
		configPath = filepath.Join(directory, ProjectConfigFileName)
	}
	domain := ""
	if e.Overrides != nil {
		domain = e.Overrides.Domain
	}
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
	target := strings.TrimSpace(argument)
	if target == "" && e.Overrides != nil {
		target = strings.TrimSpace(e.Overrides.Box)
	}
	if target == "" {
		directory, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		return e.Root.Project(directory)
	}
	domain := ""
	if e.Overrides != nil {
		domain = e.Overrides.Domain
	}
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
