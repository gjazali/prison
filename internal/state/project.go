package state

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"prison/internal/atomicfile"
)

const workspaceDiskFile = "workspace.ext4"

// changingFiles lists the per-project files that the broker watches.
var changingFiles = []string{"token", "grants", "egress-allow", "profile.json", "inmate-auth.json"}

type Project struct {
	ID            string
	Dir           string
	root          *Root
	directoryPath string
	slug          string
}

func (p *Project) Slug() string {
	if record, err := p.Record(); err == nil && record != nil {
		if record.Slug != "" {
			return SanitizeSlug(record.Slug)
		}
		if record.Path != "" {
			return Slug(record.Path)
		}
	}
	if p.slug != "" {
		return SanitizeSlug(p.slug)
	}
	if p.directoryPath != "" {
		return Slug(p.directoryPath)
	}
	return ""
}

func (p *Project) BoxName(domain string) string {
	slug := p.Slug()
	if slug == "" {
		slug = "project"
	}
	return fmt.Sprintf("%s-%s.%s", slug, p.ID, domain)
}

func (p *Project) RecordFile() string {
	return filepath.Join(p.Dir, "project.json")
}

func (p *Project) Record() (*ProjectRecord, error) {
	var record ProjectRecord
	found, err := readJSONFile(p.RecordFile(), &record)
	if err != nil || !found {
		return nil, err
	}
	return &record, nil
}

func (p *Project) SaveRecord(record *ProjectRecord) error {
	return writeJSONFile(p.RecordFile(), record)
}

func (p *Project) Token() (string, error) {
	token, found, err := p.TokenIfPresent()
	if err != nil {
		return "", err
	}
	if found {
		return token, nil
	}
	token, err = NewToken()
	if err != nil {
		return "", err
	}
	created, err := createTokenFileExclusive(p.tokenFile(), token)
	if err != nil {
		return "", err
	}
	if created {
		return token, nil
	}
	existing, found, err := p.TokenIfPresent()
	if err != nil {
		return "", err
	}
	if found {
		return existing, nil
	}
	return "", fmt.Errorf("%s is empty. Remove it and try again", p.tokenFile())
}

// createTokenFileExclusive writes `token` to a temporary file and links it
// into `path` so concurrent callers never overwrite or read a partial token.
func createTokenFileExclusive(path, token string) (bool, error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".token.*")
	if err != nil {
		return false, fmt.Errorf("cannot write %s: %w", path, err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(fileMode); err != nil {
		temporary.Close()
		return false, fmt.Errorf("cannot set the mode of %s: %w", path, err)
	}
	_, err = temporary.WriteString(token + "\n")
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, fmt.Errorf("cannot write %s: %w", path, err)
	}
	err = os.Link(temporaryPath, path)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot write %s: %w", path, err)
	}
	return true, nil
}

func (p *Project) TokenIfPresent() (string, bool, error) {
	data, err := os.ReadFile(p.tokenFile())
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("cannot read %s: %w", p.tokenFile(), err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", false, nil
	}
	return token, true, nil
}

func (p *Project) tokenFile() string {
	return filepath.Join(p.Dir, "token")
}

func (p *Project) grantsFile() string {
	return filepath.Join(p.Dir, "grants")
}

func (p *Project) Grants() ([]string, error) {
	file, err := os.Open(p.grantsFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read %s: %w", p.grantsFile(), err)
	}
	defer file.Close()
	var names []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names = append(names, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", p.grantsFile(), err)
	}
	return names, nil
}

func (p *Project) SetGrants(names []string) error {
	var builder strings.Builder
	for _, name := range names {
		builder.WriteString(name)
		builder.WriteByte('\n')
	}
	return atomicfile.Write(p.grantsFile(), []byte(builder.String()), fileMode)
}

func (p *Project) EgressAllowFile() string {
	return filepath.Join(p.Dir, "egress-allow")
}

func (p *Project) SetEgressAllow(entries []string) error {
	if len(entries) == 0 {
		if err := os.Remove(p.EgressAllowFile()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cannot remove %s: %w", p.EgressAllowFile(), err)
		}
		return nil
	}
	var builder strings.Builder
	for _, entry := range entries {
		builder.WriteString(entry)
		builder.WriteByte('\n')
	}
	return atomicfile.Write(p.EgressAllowFile(), []byte(builder.String()), fileMode)
}

func (p *Project) ProfileFile() string {
	return filepath.Join(p.Dir, "profile.json")
}

func (p *Project) Profile() (*Profile, error) {
	var profile Profile
	found, err := readJSONFile(p.ProfileFile(), &profile)
	if err != nil || !found {
		return nil, err
	}
	return &profile, nil
}

func (p *Project) SaveProfile(profile *Profile) error {
	return writeJSONFile(p.ProfileFile(), profile)
}

func (p *Project) InmateAuthFile() string {
	return filepath.Join(p.Dir, "inmate-auth.json")
}

func (p *Project) InmateAuthProfiles() (map[string]string, error) {
	var profiles map[string]string
	found, err := readJSONFile(p.InmateAuthFile(), &profiles)
	if err != nil || !found || len(profiles) == 0 {
		return nil, err
	}
	return profiles, nil
}

const DefaultInmateProfile = "default"

func (p *Project) SetInmateAuthProfile(inmate, profile string) error {
	profiles, err := p.InmateAuthProfiles()
	if err != nil {
		return err
	}
	if profiles == nil {
		profiles = map[string]string{}
	}
	if profile == "" || profile == DefaultInmateProfile {
		delete(profiles, inmate)
	} else {
		profiles[inmate] = profile
	}
	if len(profiles) == 0 {
		if err := os.Remove(p.InmateAuthFile()); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cannot remove %s: %w", p.InmateAuthFile(), err)
		}
		return nil
	}
	return writeJSONFile(p.InmateAuthFile(), profiles)
}

// TrustedConfigCopy returns the path to the approved copy of `prison.toml`.
func (p *Project) TrustedConfigCopy() string {
	return filepath.Join(p.Dir, "config-trusted.toml")
}

func (p *Project) HomesDir() string {
	return filepath.Join(p.Dir, "homes")
}

func (p *Project) HomeDir(inmate string) string {
	return filepath.Join(p.HomesDir(), inmate)
}

func (p *Project) ShadowDir(relativePath string) string {
	flattened := strings.ReplaceAll(relativePath, "/", "_")
	return filepath.Join(p.Dir, "shadow", flattened)
}

// EmptyDir returns an empty directory that hides paths from the box.
func (p *Project) EmptyDir() string {
	return filepath.Join(p.Dir, "empty")
}

func (p *Project) CheckpointsDir() string {
	return filepath.Join(p.Dir, "checkpoints")
}

func (p *Project) MiseDir() string {
	return filepath.Join(p.Dir, "mise")
}

func (p *Project) WorkspaceDisk() string {
	return filepath.Join(p.Dir, workspaceDiskFile)
}

// EnsureWorkspaceDisk creates `workspace.ext4` as a sparse file or grows it to
// at least `sizeBytes`. Existing disk images never shrink.
func (p *Project) EnsureWorkspaceDisk(sizeBytes int64) (string, error) {
	if sizeBytes <= 0 {
		return "", fmt.Errorf("workspace disk size must be positive")
	}
	path := p.WorkspaceDisk()
	root, err := os.OpenRoot(p.Dir)
	if err != nil {
		return "", fmt.Errorf("cannot open %s: %w", p.Dir, err)
	}
	defer root.Close()

	file, err := root.OpenFile(
		workspaceDiskFile, os.O_RDWR|os.O_CREATE|os.O_EXCL, fileMode,
	)
	if err == nil {
		if err := initializeSparseFile(file, path, sizeBytes); err != nil {
			_ = root.Remove(workspaceDiskFile)
			return "", err
		}
		return path, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("cannot create %s: %w", path, err)
	}

	info, err := root.Lstat(workspaceDiskFile)
	if err != nil {
		return "", fmt.Errorf("cannot inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() >= sizeBytes {
		return path, nil
	}

	file, err = root.OpenFile(workspaceDiskFile, os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("cannot open %s: %w", path, err)
	}
	openInfo, err := file.Stat()
	if err != nil {
		file.Close()
		return "", fmt.Errorf("cannot inspect %s: %w", path, err)
	}
	if !openInfo.Mode().IsRegular() {
		file.Close()
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if openInfo.Size() >= sizeBytes {
		if err := file.Close(); err != nil {
			return "", fmt.Errorf("cannot close %s: %w", path, err)
		}
		return path, nil
	}
	if err := truncateAndClose(file, path, sizeBytes); err != nil {
		return "", err
	}
	return path, nil
}

func initializeSparseFile(file *os.File, path string, sizeBytes int64) error {
	if err := file.Chmod(fileMode); err != nil {
		file.Close()
		return fmt.Errorf("cannot set the mode of %s: %w", path, err)
	}
	return truncateAndClose(file, path, sizeBytes)
}

func truncateAndClose(file *os.File, path string, sizeBytes int64) error {
	truncateErr := file.Truncate(sizeBytes)
	closeErr := file.Close()
	if truncateErr != nil {
		return fmt.Errorf("cannot size %s: %w", path, truncateErr)
	}
	if closeErr != nil {
		return fmt.Errorf("cannot close %s: %w", path, closeErr)
	}
	return nil
}

func (p *Project) Remove() error {
	if !IsProjectID(p.ID) || p.root == nil {
		return fmt.Errorf(
			"cannot remove %s. It is not a project state directory", p.Dir)
	}
	if filepath.Dir(p.Dir) != p.root.ProjectsDir() || filepath.Base(p.Dir) != p.ID {
		return fmt.Errorf("cannot remove %s. It is not in %s",
			p.Dir, p.root.ProjectsDir())
	}
	if err := os.RemoveAll(p.Dir); err != nil {
		return fmt.Errorf("cannot remove %s: %w", p.Dir, err)
	}
	return nil
}

func (p *Project) ModTimes() (map[string]time.Time, error) {
	times := map[string]time.Time{}
	for _, name := range changingFiles {
		path := filepath.Join(p.Dir, name)
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("cannot stat %s: %w", path, err)
		}
		times[name] = info.ModTime()
	}
	return times, nil
}

func readJSONFile(path string, value any) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return false, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return true, nil
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode %s: %w", path, err)
	}
	return atomicfile.Write(path, append(data, '\n'), fileMode)
}
