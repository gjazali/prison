package vmdriver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"prison/internal/isolator"
	"prison/internal/isolator/machineclient"
	"prison/internal/isolator/vmstore"
	"prison/internal/machine"
	"prison/internal/ocilayout"
)

func (core *Core[R]) isRunning(name string) bool {
	return core.hooks.IsRunning != nil && core.hooks.IsRunning(name)
}

func (core *Core[R]) boxInfo(record R) isolator.BoxInfo {
	base := record.Base()
	running := core.isRunning(base.Name)
	info := isolator.BoxInfo{
		Name:    base.Name,
		Exists:  true,
		Running: running,
		Network: base.Network,
		Image:   base.Image,
	}
	if running && core.hooks.Transport != nil {
		info.Transport = core.hooks.Transport(record)
	}
	return info
}

func (core *Core[R]) Box(
	ctx context.Context, name string,
) (isolator.BoxInfo, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return isolator.BoxInfo{}, err
	}
	record, found, err := core.ReadRecord(name)
	if err != nil || !found {
		return isolator.BoxInfo{Name: name}, err
	}
	return core.boxInfo(record), nil
}

func (core *Core[R]) ListBoxes(
	ctx context.Context,
) ([]isolator.BoxInfo, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return nil, err
	}
	records, err := core.ListRecords()
	if err != nil {
		return nil, err
	}
	boxes := make([]isolator.BoxInfo, 0, len(records))
	for _, record := range records {
		boxes = append(boxes, core.boxInfo(record))
	}
	sort.Slice(boxes, func(first, second int) bool {
		return boxes[first].Name < boxes[second].Name
	})
	return boxes, nil
}

func (core *Core[R]) Create(
	ctx context.Context, spec isolator.CreateSpec,
) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	if core.hooks.ValidateCreate != nil {
		if err := core.hooks.ValidateCreate(spec); err != nil {
			return err
		}
	}
	disks, err := vmstore.BuildBoxDisks(spec.Disks)
	if err != nil {
		return err
	}
	disk, err := core.hooks.EnsureDisk(ctx, spec.Image, os.Stderr)
	if err != nil {
		return err
	}
	memory, err := vmstore.ParseMemoryMiB(spec.Memory, DefaultMemoryMiB)
	if err != nil {
		return err
	}
	base := BoxRecord{
		Name:      spec.Name,
		Image:     spec.Image,
		Network:   spec.Network,
		CPUs:      spec.CPUs,
		MemoryMiB: memory,
		Disks:     disks,
	}
	if base.CPUs <= 0 {
		base.CPUs = DefaultCPUs
	}
	for _, mount := range spec.Mounts {
		base.Mounts = append(base.Mounts, machine.Mount{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		})
	}

	unlockBox, err := core.lockBox(ctx, spec.Name)
	if err != nil {
		return err
	}
	defer unlockBox()

	unlockBoxes, err := core.lockBoxes()
	if err != nil {
		return err
	}
	if _, found, err := core.ReadRecord(spec.Name); err != nil {
		unlockBoxes()
		return err
	} else if found {
		unlockBoxes()
		return fmt.Errorf("box %s already exists", spec.Name)
	}
	record, err := core.hooks.PrepareRecord(base)
	if err != nil {
		unlockBoxes()
		return err
	}
	if err := core.writeBox(ctx, record, spec, disk); err != nil {
		_ = os.RemoveAll(core.BoxDirectory(spec.Name))
		unlockBoxes()
		return err
	}
	unlockBoxes()
	return core.hooks.Boot(ctx, record)
}

func (core *Core[R]) writeBox(
	ctx context.Context, record R, spec isolator.CreateSpec, disk string,
) error {
	base := record.Base()
	directory := core.BoxDirectory(base.Name)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", directory, err)
	}
	content, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode the record of box %s: %w", base.Name, err)
	}
	if err := os.WriteFile(filepath.Join(directory, BoxRecordFile), content, 0o600); err != nil {
		return fmt.Errorf("cannot write the record of box %s: %w", base.Name, err)
	}
	imageCfg, err := ocilayout.ReadImageConfig(core.LayoutPath(spec.Image))
	if err != nil {
		return err
	}
	cfg := machine.Config{
		Hostname:    spec.Name,
		Environment: append(imageCfg.Environment, spec.Environment...),
		Command:     spec.Command,
		Mounts:      base.Mounts,
		Disks:       vmstore.MachineDisks(base.Disks),
		Tmpfs:       spec.Tmpfs,
	}
	if core.hooks.ConfigureMachine != nil {
		if err := core.hooks.ConfigureMachine(record, &cfg); err != nil {
			return err
		}
	}
	configDisk, err := machine.EncodeConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(directory, ConfigDiskFile), configDisk, 0o600); err != nil {
		return fmt.Errorf("cannot write the configuration of box %s: %w", base.Name, err)
	}
	return core.hooks.CopyDisk(ctx, record, disk, filepath.Join(directory, BoxDiskFile))
}

func (core *Core[R]) Start(ctx context.Context, name string) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	unlockBox, err := core.lockBox(ctx, name)
	if err != nil {
		return err
	}
	defer unlockBox()
	record, found, err := core.ReadRecord(name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("box %s does not exist", name)
	}
	if core.isRunning(name) {
		return nil
	}
	return core.hooks.Boot(ctx, record)
}

func (core *Core[R]) Stop(ctx context.Context, name string) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	unlockBox, err := core.lockBox(ctx, name)
	if err != nil {
		return err
	}
	defer unlockBox()
	return core.hooks.Stop(ctx, name)
}

func (core *Core[R]) Delete(ctx context.Context, name string) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	unlockBox, err := core.lockBox(ctx, name)
	if err != nil {
		return err
	}
	defer unlockBox()
	if err := core.hooks.Stop(ctx, name); err != nil {
		return err
	}
	unlockBoxes, err := core.lockBoxes()
	if err != nil {
		return err
	}
	defer unlockBoxes()
	if err := os.RemoveAll(core.BoxDirectory(name)); err != nil {
		return fmt.Errorf("cannot delete box %s: %w", name, err)
	}
	return nil
}

func (core *Core[R]) Logs(
	ctx context.Context, name string, w io.Writer,
) error {
	if err := core.RequireStateDirectory(); err != nil {
		return err
	}
	return vmstore.CopyLogs(core.LogPath(name), name, w)
}

func (core *Core[R]) Exec(
	ctx context.Context, spec isolator.ExecSpec,
) (int, error) {
	if err := core.RequireStateDirectory(); err != nil {
		return 0, err
	}
	if !core.isRunning(spec.Box) {
		return 0, fmt.Errorf("box %s is not running", spec.Box)
	}
	socket, err := core.hooks.VsockPath(spec.Box)
	if err != nil {
		return 0, err
	}
	return machineclient.Exec(ctx, socket, spec)
}
