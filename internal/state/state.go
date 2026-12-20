// Package state reads and writes the prison state root, usually
// `~/.prison`. The CLI and the broker both use it.
package state

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"prison/internal/policy"
)

const directoryMode os.FileMode = 0o700

const fileMode os.FileMode = 0o600

const projectIDLength = 12

const slugLength = 40

type Root struct {
	Path string
}

func OpenRoot(path string) (*Root, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("state root %q is not valid: %w", path, err)
	}
	root := &Root{Path: filepath.Clean(absolutePath)}
	directories := []string{
		root.Path,
		root.ProjectsDir(),
		root.InmatesDir(),
		root.TrustDir(),
	}
	for _, directory := range directories {
		if err := os.MkdirAll(directory, directoryMode); err != nil {
			return nil, fmt.Errorf("cannot create %s: %w", directory, err)
		}
	}
	return root, nil
}

func (r *Root) IsolatorDir() string {
	return filepath.Join(r.Path, "isolator")
}

func (r *Root) ConfigFile() string {
	return filepath.Join(r.Path, "config.toml")
}

func (r *Root) EgressAllowFile() string {
	return filepath.Join(r.Path, "egress-allow")
}

func (r *Root) VaultFile() string {
	return filepath.Join(r.Path, "secrets.vault")
}

func (r *Root) BrokerSocket() string {
	return filepath.Join(r.Path, "broker.sock")
}

func (r *Root) BrokerProxySocket() string {
	return filepath.Join(r.Path, "broker-proxy.sock")
}

func (r *Root) BrokerLog() string {
	return filepath.Join(r.Path, "broker.log")
}

func (r *Root) BrokerPIDFile() string {
	return filepath.Join(r.Path, "broker.pid")
}

func (r *Root) BrokerListenersFile() string {
	return filepath.Join(r.Path, "broker-listeners.json")
}

func (r *Root) BrokerListeners() ([]string, error) {
	var addresses []string
	found, err := readJSONFile(r.BrokerListenersFile(), &addresses)
	if err != nil {
		return nil, err
	}
	if !found || len(addresses) == 0 {
		return nil, nil
	}
	return normalizeListenerAddresses(addresses), nil
}

func (r *Root) SaveBrokerListeners(addresses []string) error {
	cleaned := normalizeListenerAddresses(addresses)
	if len(cleaned) == 0 {
		if err := os.Remove(r.BrokerListenersFile()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cannot remove %s: %w", r.BrokerListenersFile(), err)
		}
		return nil
	}
	return writeJSONFile(r.BrokerListenersFile(), cleaned)
}

func normalizeListenerAddresses(addresses []string) []string {
	seen := make(map[string]bool, len(addresses))
	cleaned := make([]string, 0, len(addresses))
	for _, address := range addresses {
		trimmed := strings.TrimSpace(address)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		cleaned = append(cleaned, trimmed)
	}
	return cleaned
}

func (r *Root) InmatesDir() string {
	return filepath.Join(r.Path, "inmates")
}

func (r *Root) InmateDefaultsDir() string {
	return filepath.Join(r.Path, "defaults")
}

func (r *Root) InmateDefaultDir(inmate string) string {
	return filepath.Join(r.InmateDefaultsDir(), inmate)
}

func (r *Root) EcosystemsDir() string {
	return filepath.Join(r.Path, "ecosystems")
}

func (r *Root) TrustDir() string {
	return filepath.Join(r.Path, "trust")
}

func (r *Root) ProjectsDir() string {
	return filepath.Join(r.Path, "projects")
}

func (r *Root) InmateRevisionsFile() string {
	return filepath.Join(r.Path, "inmate-revisions.json")
}

func (r *Root) InmateRevisions() (map[string]int, error) {
	var revisions map[string]int
	found, err := readJSONFile(r.InmateRevisionsFile(), &revisions)
	if err != nil {
		return nil, err
	}
	if !found || len(revisions) == 0 {
		return map[string]int{}, nil
	}
	return revisions, nil
}

func (r *Root) SaveInmateRevisions(revisions map[string]int) error {
	cleaned := map[string]int{}
	for name, revision := range revisions {
		if revision > 0 {
			cleaned[name] = revision
		}
	}
	if len(cleaned) == 0 {
		if err := os.Remove(r.InmateRevisionsFile()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cannot remove %s: %w", r.InmateRevisionsFile(), err)
		}
		return nil
	}
	return writeJSONFile(r.InmateRevisionsFile(), cleaned)
}

func NextInmateRevisions(current map[string]int, names ...string) map[string]int {
	next := make(map[string]int, len(current)+len(names))
	for name, revision := range current {
		if revision > 0 {
			next[name] = revision
		}
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		next[name]++
	}
	return next
}

func (r *Root) FloorAllowList() ([]policy.Pattern, error) {
	patterns, err := readAllowFile(r.EgressAllowFile())
	if err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	return patterns, nil
}

func readAllowFile(path string) ([]policy.Pattern, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	defer file.Close()
	patterns, err := policy.ParseList(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return patterns, nil
}

func (r *Root) Project(projectDirectory string) (*Project, error) {
	realPath, err := filepath.EvalSymlinks(projectDirectory)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", projectDirectory, err)
	}
	realPath = filepath.Clean(realPath)
	if err := refuseUnjailablePath(realPath); err != nil {
		return nil, err
	}
	project := &Project{
		ID:            ProjectID(realPath),
		root:          r,
		directoryPath: realPath,
	}
	project.Dir = filepath.Join(r.ProjectsDir(), project.ID)
	subdirectories := []string{
		project.Dir,
		project.HomesDir(),
		filepath.Join(project.Dir, "shadow"),
		project.EmptyDir(),
		project.CheckpointsDir(),
	}
	for _, directory := range subdirectories {
		if err := os.MkdirAll(directory, directoryMode); err != nil {
			return nil, fmt.Errorf("cannot create %s: %w", directory, err)
		}
	}
	return project, nil
}

// NewHostlessProject allocates a state directory with a random project id for
// a box that does not map to a host directory.
func (r *Root) NewHostlessProject(slug string) (*Project, error) {
	cleanedSlug := SanitizeSlug(slug)
	const maxAttempts = 16
	for range maxAttempts {
		id, err := newRandomProjectID()
		if err != nil {
			return nil, err
		}
		directory := filepath.Join(r.ProjectsDir(), id)
		err = os.Mkdir(directory, directoryMode)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot create %s: %w", directory, err)
		}
		project := &Project{
			ID:   id,
			Dir:  directory,
			root: r,
			slug: cleanedSlug,
		}
		if err := os.MkdirAll(project.HomesDir(), directoryMode); err != nil {
			_ = os.RemoveAll(directory)
			return nil, fmt.Errorf("cannot create %s: %w", project.HomesDir(), err)
		}
		return project, nil
	}
	return nil, fmt.Errorf(
		"cannot allocate a unique project id in %s", r.ProjectsDir())
}

func refuseUnjailablePath(realPath string) error {
	if realPath == string(filepath.Separator) {
		return fmt.Errorf("cannot use /. Run prison in a project directory")
	}
	for _, home := range homeDirectoryForms() {
		if home != "" && realPath == home {
			return fmt.Errorf("cannot use the home directory %s. "+
				"Run prison in a project directory", realPath)
		}
	}
	return nil
}

func homeDirectoryForms() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	home = filepath.Clean(home)
	forms := []string{home}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		if cleaned := filepath.Clean(resolved); cleaned != home {
			forms = append(forms, cleaned)
		}
	}
	return forms
}

func (r *Root) ProjectByID(id string) (*Project, error) {
	if !IsProjectID(id) {
		return nil, fmt.Errorf(
			"%q is not a project id. An id is 12 hex characters", id)
	}
	directory := filepath.Join(r.ProjectsDir(), id)
	info, err := os.Stat(directory)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("unknown project %s. "+
			"Run `prison list --state` to see the projects", id)
	}
	return &Project{ID: id, Dir: directory, root: r}, nil
}

func (r *Root) ListProjects() ([]*Project, error) {
	entries, err := os.ReadDir(r.ProjectsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read %s: %w", r.ProjectsDir(), err)
	}
	var projects []*Project
	for _, entry := range entries {
		if !entry.IsDir() || !IsProjectID(entry.Name()) {
			continue
		}
		projects = append(projects, &Project{
			ID:   entry.Name(),
			Dir:  filepath.Join(r.ProjectsDir(), entry.Name()),
			root: r,
		})
	}
	return projects, nil
}

// LegacyLayoutDetected reports whether the root holds the old layout. That
// layout kept the project directories directly under the root.
func (r *Root) LegacyLayoutDetected() bool {
	if _, err := os.Stat(filepath.Join(r.Path, "auth-routes.json")); err == nil {
		return true
	}
	entries, err := os.ReadDir(r.Path)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() && IsProjectID(entry.Name()) {
			return true
		}
	}
	return false
}

func (r *Root) ClaimedPortBlocks() (map[string]int, error) {
	projects, err := r.ListProjects()
	if err != nil {
		return nil, err
	}
	blocks := map[string]int{}
	for _, project := range projects {
		record, err := project.Record()
		if err != nil {
			return nil, err
		}
		if record == nil || record.PortBlock == 0 {
			continue
		}
		blocks[project.ID] = record.PortBlock
	}
	return blocks, nil
}

func (r *Root) BrokerPID() (int, bool) {
	data, err := os.ReadFile(r.BrokerPIDFile())
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// SaveBrokerPID is called only by the broker.
func (r *Root) SaveBrokerPID(pid int) error {
	line := strconv.Itoa(pid) + "\n"
	return WriteFileAtomic(r.BrokerPIDFile(), []byte(line), fileMode)
}

func ProjectID(realPath string) string {
	sum := sha256.Sum256([]byte(realPath))
	return hex.EncodeToString(sum[:])[:projectIDLength]
}

func newRandomProjectID() (string, error) {
	buffer := make([]byte, projectIDLength/2)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("cannot make a project id: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

func IsProjectID(text string) bool {
	if len(text) != projectIDLength {
		return false
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func SanitizeSlug(name string) string {
	lowered := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z':
			lowered = append(lowered, c+('a'-'A'))
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			lowered = append(lowered, c)
		default:
			lowered = append(lowered, '-')
		}
	}
	if len(lowered) > slugLength {
		lowered = lowered[:slugLength]
	}
	return strings.Trim(string(lowered), "-")
}

func Slug(realPath string) string {
	return SanitizeSlug(filepath.Base(realPath))
}

func NewToken() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("cannot make a token: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

// WriteFileAtomic writes data to a temporary file next to path, syncs it, and
// atomically renames it into place.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	return WriteFileAtomicFunc(path, mode, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

// WriteFileAtomicFunc runs write on a temporary file next to path with mode,
// syncs and closes it, and atomically renames it into place.
func WriteFileAtomicFunc(
	path string, mode os.FileMode, write func(*os.File) error,
) error {
	_, err := writeFileAtomic(path, mode, false, write)
	return err
}

// WriteFileAtomicInfo behaves like WriteFileAtomic and returns the file info
// captured immediately before closing and renaming the temporary file.
func WriteFileAtomicInfo(
	path string, data []byte, mode os.FileMode,
) (os.FileInfo, error) {
	return writeFileAtomic(path, mode, true, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

func writeFileAtomic(
	path string, mode os.FileMode, wantInfo bool, write func(*os.File) error,
) (os.FileInfo, error) {
	temporary, err := os.CreateTemp(
		filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return nil, fmt.Errorf("cannot write %s: %w", path, err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return nil, fmt.Errorf("cannot set the mode of %s: %w", path, err)
	}
	err = write(temporary)
	if err == nil {
		err = temporary.Sync()
	}
	var info os.FileInfo
	if err == nil && wantInfo {
		info, err = temporary.Stat()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return nil, fmt.Errorf("cannot replace %s: %w", path, err)
	}
	return info, nil
}
