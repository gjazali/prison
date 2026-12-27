package session

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/plugin"
	"prison/internal/state"
)

const GuestHome = "/home/dev"

const MiseGuestDir = GuestHome + "/.local/share/mise"

const WorkspaceDir = "/workspace"

func (s *Session) IsHostlessProject() bool {
	return s != nil && s.Record != nil && s.Record.IsHostlessProject()
}

func (s *Session) WorkspaceMode() string {
	if s == nil {
		return state.WorkspaceModeMount
	}
	if s.IsHostlessProject() {
		return state.WorkspaceModeHostless
	}
	if s.ExplicitWorkspace != "" {
		return s.ExplicitWorkspace
	}
	if mode, explicit := config.ResolveWorkspaceMode(
		s.Overrides, s.Config); explicit {
		return mode
	}
	if s.Record != nil && s.Record.WorkspaceMode != "" {
		return s.Record.WorkspaceMode
	}
	return state.WorkspaceModeMount
}

func (s *Session) IsHostlessMode() bool {
	return s.WorkspaceMode() == state.WorkspaceModeHostless
}

func (s *Session) WorkspaceDiskSize() string {
	if s == nil {
		return config.DefaultWorkspaceDisk
	}
	if s.ExplicitDisk != "" {
		return s.ExplicitDisk
	}
	if size, explicit := config.ResolveWorkspaceDisk(
		s.Overrides, s.Config); explicit {
		return size
	}
	if s.Record != nil && s.Record.Box != nil && s.Record.Box.Disk != "" {
		return s.Record.Box.Disk
	}
	return config.DefaultWorkspaceDisk
}

func (s *Session) ConfiguredShadowPaths() []string {
	if s.Config == nil || len(s.Config.Box.Shadow) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var paths []string
	for _, candidate := range s.Config.Box.Shadow {
		candidate = strings.Trim(candidate, "/")
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		paths = append(paths, candidate)
	}
	sort.Strings(paths)
	return paths
}

func (s *Session) ShadowPaths() []string {
	if s.IsHostlessMode() {
		return nil
	}
	return s.ConfiguredShadowPaths()
}

func (s *Session) PersistPaths() []string {
	seen := map[string]bool{MiseGuestDir: true}
	paths := []string{MiseGuestDir}
	for _, inmate := range s.Inmates {
		for _, guestPath := range inmate.Persist.Paths {
			if !seen[guestPath] {
				seen[guestPath] = true
				paths = append(paths, guestPath)
			}
		}
	}
	return paths
}

// PersistedHome returns the host directory behind the inmate home in the
// box. The first persist path is that home.
func (s *Session) PersistedHome(inmate *plugin.Inmate) string {
	if len(inmate.Persist.Paths) == 0 {
		return s.Project.HomeDir(inmate.Name)
	}
	return s.hostPathForGuestPath(inmate, inmate.Persist.Paths[0])
}

func (s *Session) hostPathForGuestPath(inmate *plugin.Inmate,
	guestPath string) string {
	relative := strings.TrimPrefix(guestPath, GuestHome+"/")
	relative = strings.TrimPrefix(relative, "/")
	return filepath.Join(s.Project.HomeDir(inmate.Name),
		filepath.FromSlash(relative))
}

func (s *Session) Disks() []isolator.DiskMount {
	if !s.IsHostlessMode() || s.Project == nil {
		return nil
	}
	return []isolator.DiskMount{{
		Source: s.Project.WorkspaceDisk(),
		Target: WorkspaceDir,
	}}
}

func (s *Session) Mounts(shadowPaths []string) []isolator.Mount {
	var mounts []isolator.Mount
	if !s.IsHostlessMode() {
		mounts = append(mounts, isolator.Mount{
			Source: s.Directory,
			Target: WorkspaceDir,
		})
		for _, relative := range shadowPaths {
			mounts = append(mounts, isolator.Mount{
				Source: s.Project.ShadowDir(relative),
				Target: path.Join(WorkspaceDir, filepath.ToSlash(relative)),
			})
		}
		if s.Directory != "" &&
			directoryExists(filepath.Join(s.Directory, ".git")) {
			mounts = append(mounts, isolator.Mount{
				Source:   s.Project.EmptyDir(),
				Target:   WorkspaceDir + "/.git/hooks",
				ReadOnly: true,
			})
		}
	}
	mounts = append(mounts, isolator.Mount{
		Source: s.Project.MiseDir(),
		Target: MiseGuestDir,
	})
	for _, inmate := range s.Inmates {
		for _, guestPath := range inmate.Persist.Paths {
			mounts = append(mounts, isolator.Mount{
				Source: s.hostPathForGuestPath(inmate, guestPath),
				Target: guestPath,
			})
		}
	}
	return mounts
}

func (s *Session) prepareDirectories(shadowPaths []string) error {
	if s.IsHostlessMode() {
		diskBytes, err := config.ParseSizeBytes(s.WorkspaceDiskSize())
		if err != nil {
			return fmt.Errorf("invalid workspace disk size: %w", err)
		}
		if _, err := s.Project.EnsureWorkspaceDisk(diskBytes); err != nil {
			return err
		}
	} else {
		for _, relative := range shadowPaths {
			if err := os.MkdirAll(
				s.Project.ShadowDir(relative), 0o755); err != nil {
				return err
			}
		}
		// `Mounts` binds `EmptyDir` read-only over `.git/hooks`.
		if err := os.MkdirAll(s.Project.EmptyDir(), 0o700); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.Project.MiseDir(), 0o700); err != nil {
		return err
	}
	for _, inmate := range s.Inmates {
		for _, guestPath := range inmate.Persist.Paths {
			host := s.hostPathForGuestPath(inmate, guestPath)
			if err := os.MkdirAll(host, 0o700); err != nil {
				return err
			}
		}
	}
	return nil
}

func directoryExists(targetPath string) bool {
	info, err := os.Stat(targetPath)
	return err == nil && info.IsDir()
}
