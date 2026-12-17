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
	selected, err := newIsolator(root, overrides, assets, executable, version)
	if err != nil {
		return nil, err
	}
	bundled, err := fs.Sub(assets, prison.BundledInmatesDir)
	if err != nil {
		return nil, fmt.Errorf("the bundled inmates are missing from this build: %w", err)
	}
	homeDir, _ := os.UserHomeDir()
	return &Environment{
		Assets:     assets,
		Version:    version,
		Executable: executable,
		Overrides:  overrides,
		Global:     global,
		Root:       root,
		Isolator:   selected,
		Registry:   plugin.NewRegistry(bundled, root.InmatesDir(), root.TrustDir()),
		HostUID:    os.Getuid(),
		HostGID:    os.Getgid(),
		HomeDir:    homeDir,
		IO:         ui.Default(),
	}, nil
}

// Session is the project context of a command. Config is nil unless the file
// exists and is trusted.
type Session struct {
	*Environment
	Directory     string
	Project       *state.Project
	Record        *state.ProjectRecord
	ConfigPath    string
	ConfigPresent bool
	ConfigTrusted bool
	ConfigHash    string
	ConfigContent []byte
	Config        *config.Project
	InmateNames   []string
	Inmates       []*plugin.Inmate
	BoxName       string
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
	session := &Session{
		Environment: e,
		Directory:   realDirectory,
		Project:     project,
		Record:      record,
		ConfigPath:  filepath.Join(realDirectory, ProjectConfigFileName),
		BoxName:     project.BoxName(e.Overrides.Domain),
	}
	if err := session.readConfig(); err != nil {
		return nil, err
	}
	session.InmateNames = config.ResolveInmates(e.Overrides, session.Config, e.Global)
	session.Inmates, err = e.Registry.Load(session.InmateNames)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// readConfig hashes and decodes one read because the box can swap the
// file.
func (s *Session) readConfig() error {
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
	if argument == "" {
		directory, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		return e.Root.Project(directory)
	}
	candidate := ProjectIDFromBoxName(argument, e.Overrides.Domain)
	if candidate == "" {
		return nil, fmt.Errorf("%q is not a box name or project id. "+
			"Run `prison list`", argument)
	}
	project, err := e.Root.ProjectByID(candidate)
	if err != nil {
		return nil, fmt.Errorf("no state for %q. Run `prison list`", argument)
	}
	return project, nil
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
