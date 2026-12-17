package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/isolator"
	"prison/internal/isolator/machineclient"
	"prison/internal/isolator/ocilayout"
	"prison/internal/machine"
)

const (
	boxRecordFile    = "box.json"
	boxDiskFile      = "rootfs.ext4"
	configDiskFile   = "config.disk"
	vmConfigFile     = "vm.json"
	consoleLogFile   = "console.log"
	processFile      = "vz.pid"
	readyMarkerFile  = "vz.ready"
	defaultCPUs      = 2
	defaultMemoryMiB = 2048
	logTailLines     = 20
	guestInitPath    = "/usr/local/bin/prison-guest"
	guestBootCmdLine = "console=hvc0 root=/dev/vda reboot=k panic=1 rw init=" + guestInitPath + " -- init --machine"
)

type boxRecord struct {
	Name      string          `json:"name"`
	Image     string          `json:"image"`
	Network   string          `json:"network"`
	CPUs      int             `json:"cpus"`
	MemoryMiB int             `json:"memory_mib"`
	Mounts    []machine.Mount `json:"mounts,omitempty"`
}

type vzDiskSpec struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
}

type vzShareSpec struct {
	Tag      string `json:"tag"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly"`
}

type vzBrokerRelaySpec struct {
	VsockPort      int    `json:"vsockPort"`
	UnixSocketPath string `json:"unixSocketPath"`
}

type vzConfigDocument struct {
	CPUs           int                `json:"cpus"`
	MemoryMiB      int                `json:"memoryMiB"`
	KernelPath     string             `json:"kernelPath"`
	InitrdPath     string             `json:"initrdPath,omitempty"`
	CommandLine    string             `json:"commandLine"`
	ConsoleLogPath string             `json:"consoleLogPath"`
	Disks          []vzDiskSpec       `json:"disks"`
	Shares         []vzShareSpec      `json:"shares"`
	VsockPath      string             `json:"vsockPath"`
	BrokerRelay    *vzBrokerRelaySpec `json:"brokerRelay,omitempty"`
	EnableNAT      bool               `json:"enableNAT"`
	ReadyFile      string             `json:"readyFile"`
}

func (driver *Driver) boxesDirectory() string {
	return filepath.Join(driver.stateDirectory, "boxes")
}

func (driver *Driver) boxDirectory(name string) string {
	return filepath.Join(driver.boxesDirectory(), name)
}

func (driver *Driver) lockBoxes() (func(), error) {
	if err := os.MkdirAll(driver.boxesDirectory(), 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", driver.boxesDirectory(), err)
	}
	path := filepath.Join(driver.boxesDirectory(), ".lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot lock %s: %w", path, err)
	}
	return func() { file.Close() }, nil
}

func (driver *Driver) readBoxRecord(name string) (boxRecord, bool, error) {
	var record boxRecord
	content, err := os.ReadFile(filepath.Join(driver.boxDirectory(name), boxRecordFile))
	if errors.Is(err, os.ErrNotExist) {
		return record, false, nil
	}
	if err != nil {
		return record, false, fmt.Errorf("cannot read box %s: %w", name, err)
	}
	if err := json.Unmarshal(content, &record); err != nil {
		return record, false, fmt.Errorf("the record of box %s is not valid: %w", name, err)
	}
	return record, true, nil
}

func (driver *Driver) boxInfo(record boxRecord) isolator.BoxInfo {
	running := driver.processOf(record.Name) != 0
	info := isolator.BoxInfo{
		Name:    record.Name,
		Exists:  true,
		Running: running,
		Network: record.Network,
		Image:   record.Image,
	}
	if running {
		if socket, err := driver.boxSocketPath(record.Name); err == nil {
			info.VsockSocket = socket
		}
	}
	return info
}

func (driver *Driver) Box(ctx context.Context, name string) (isolator.BoxInfo, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return isolator.BoxInfo{}, err
	}
	record, found, err := driver.readBoxRecord(name)
	if err != nil || !found {
		return isolator.BoxInfo{Name: name}, err
	}
	return driver.boxInfo(record), nil
}

func (driver *Driver) ListBoxes(ctx context.Context) ([]isolator.BoxInfo, error) {
	if err := driver.requireStateDirectory(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(driver.boxesDirectory())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list boxes: %w", err)
	}
	var boxes []isolator.BoxInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		record, found, err := driver.readBoxRecord(entry.Name())
		if err != nil {
			return nil, err
		}
		if found {
			boxes = append(boxes, driver.boxInfo(record))
		}
	}
	sort.Slice(boxes, func(first, second int) bool {
		return boxes[first].Name < boxes[second].Name
	})
	return boxes, nil
}

func (driver *Driver) Create(ctx context.Context, spec isolator.CreateSpec) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	if err := validateNetworkName(spec.Network); err != nil {
		return err
	}
	if _, err := driver.boxSocketPath(spec.Name); err != nil {
		return err
	}
	disk, err := driver.ensureDisk(ctx, spec.Image, os.Stderr)
	if err != nil {
		return err
	}
	memory, err := memoryInMiB(spec.Memory)
	if err != nil {
		return err
	}
	record := boxRecord{
		Name:      spec.Name,
		Image:     spec.Image,
		Network:   spec.Network,
		CPUs:      spec.CPUs,
		MemoryMiB: memory,
	}
	if record.CPUs <= 0 {
		record.CPUs = defaultCPUs
	}
	for index, mount := range spec.Mounts {
		record.Mounts = append(record.Mounts, machine.Mount{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
			Tag:      fmt.Sprintf("fs%d", index),
		})
	}

	unlock, err := driver.lockBoxes()
	if err != nil {
		return err
	}
	if _, found, _ := driver.readBoxRecord(spec.Name); found {
		unlock()
		return fmt.Errorf("box %s already exists", spec.Name)
	}
	err = driver.writeBox(ctx, record, spec, disk)
	unlock()
	directory := driver.boxDirectory(spec.Name)
	if err != nil {
		os.RemoveAll(directory)
		return err
	}
	return driver.boot(ctx, record)
}

func (driver *Driver) writeBox(
	ctx context.Context, record boxRecord, spec isolator.CreateSpec, disk string,
) error {
	directory := driver.boxDirectory(record.Name)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", directory, err)
	}
	content, _ := json.MarshalIndent(record, "", "  ")
	if err := os.WriteFile(filepath.Join(directory, boxRecordFile), content, 0o600); err != nil {
		return fmt.Errorf("cannot write the record of box %s: %w", record.Name, err)
	}
	imageCfg, err := ocilayout.ReadImageConfig(driver.layoutPath(spec.Image))
	if err != nil {
		return err
	}
	configDisk, err := machine.EncodeConfig(machine.Config{
		Hostname:        spec.Name,
		Environment:     append(imageCfg.Environment, spec.Environment...),
		Command:         spec.Command,
		BrokerVsockPort: driver.brokerPort,
		Mounts:          record.Mounts,
		Tmpfs:           spec.Tmpfs,
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(directory, configDiskFile), configDisk, 0o600); err != nil {
		return fmt.Errorf("cannot write the configuration of box %s: %w", record.Name, err)
	}
	if err := cloneDiskFile(ctx, driver.run, disk, filepath.Join(directory, boxDiskFile)); err != nil {
		return fmt.Errorf("cannot clone the disk of box %s: %w", record.Name, err)
	}
	return nil
}

func cloneDiskFile(ctx context.Context, run commandRunner, source, destination string) error {
	_ = os.Remove(destination)
	// APFS copy-on-write clone (`cp -c`) takes O(1) time and zero extra blocks.
	if _, _, status, err := run(ctx, hostCommand{
		name:      "cp",
		arguments: []string{"-c", source, destination},
	}); err == nil && status == 0 {
		return nil
	}
	_, stderr, status, err := run(ctx, hostCommand{
		name:      "cp",
		arguments: []string{source, destination},
	})
	if err != nil {
		return err
	}
	if status != 0 {
		return errors.New(strings.TrimSpace(stderr))
	}
	return nil
}

func (driver *Driver) Start(ctx context.Context, name string) error {
	record, found, err := driver.readBoxRecord(name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("box %s does not exist", name)
	}
	if driver.processOf(name) != 0 {
		return nil
	}
	return driver.boot(ctx, record)
}

func (driver *Driver) boot(ctx context.Context, record boxRecord) error {
	helper, err := driver.helperPath()
	if err != nil {
		return err
	}
	kernel, err := driver.ensureKernelPath(ctx)
	if err != nil {
		return err
	}
	vsockPath, err := driver.boxSocketPath(record.Name)
	if err != nil {
		return err
	}
	directory := driver.boxDirectory(record.Name)
	readyPath := filepath.Join(directory, readyMarkerFile)
	logPath := filepath.Join(directory, consoleLogFile)
	os.Remove(vsockPath)
	os.Remove(readyPath)

	shares := make([]vzShareSpec, 0, len(record.Mounts))
	for _, mount := range record.Mounts {
		shares = append(shares, vzShareSpec{
			Tag:      mount.Tag,
			Path:     mount.Source,
			ReadOnly: mount.ReadOnly,
		})
	}
	var relay *vzBrokerRelaySpec
	if driver.brokerProxySocket != "" {
		relay = &vzBrokerRelaySpec{
			VsockPort:      driver.brokerPort,
			UnixSocketPath: driver.brokerProxySocket,
		}
	}
	vmDoc := vzConfigDocument{
		CPUs:           record.CPUs,
		MemoryMiB:      record.MemoryMiB,
		KernelPath:     kernel,
		CommandLine:    guestBootCmdLine,
		ConsoleLogPath: logPath,
		Disks: []vzDiskSpec{
			{Path: filepath.Join(directory, boxDiskFile), ReadOnly: false},
			{Path: filepath.Join(directory, configDiskFile), ReadOnly: true},
		},
		Shares:      shares,
		VsockPath:   vsockPath,
		BrokerRelay: relay,
		EnableNAT:   false,
		ReadyFile:   readyPath,
	}
	configBytes, _ := json.MarshalIndent(vmDoc, "", "  ")
	vmConfigPath := filepath.Join(directory, vmConfigFile)
	if err := os.WriteFile(vmConfigPath, configBytes, 0o600); err != nil {
		return fmt.Errorf("cannot write %s: %w", vmConfigPath, err)
	}

	consoleFile, err := os.Create(logPath)
	if err != nil {
		return fmt.Errorf("cannot create console log: %w", err)
	}
	defer consoleFile.Close()

	exited, terminate, err := spawnDetachedVM(helper, vmConfigPath, filepath.Join(directory, processFile), consoleFile)
	if err != nil {
		return err
	}
	if err := driver.waitForAgent(ctx, record.Name, vsockPath, exited, driver.logTail(record.Name)); err != nil {
		terminate()
		_ = os.Remove(vsockPath)
		_ = os.Remove(readyPath)
		return err
	}
	return nil
}

func spawnDetachedVM(helper, vmConfigPath, pidPath string, console *os.File) (<-chan struct{}, func(), error) {
	process := exec.Command(helper, "run", "--config", vmConfigPath)
	process.Stdout = console
	process.Stderr = console
	process.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := process.Start(); err != nil {
		return nil, nil, fmt.Errorf("cannot start %s: %w", helper, err)
	}
	pid := process.Process.Pid
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		_ = process.Process.Kill()
		_ = process.Wait()
		return nil, nil, fmt.Errorf("cannot record the VMM process: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(exited)
	}()
	terminate := func() {
		select {
		case <-exited:
		default:
			_ = process.Process.Signal(syscall.SIGTERM)
			select {
			case <-exited:
			case <-time.After(3 * time.Second):
				_ = process.Process.Kill()
				<-exited
			}
		}
		_ = os.Remove(pidPath)
	}
	return exited, terminate, nil
}

func (driver *Driver) waitForAgent(
	ctx context.Context,
	label string,
	vsockPath string,
	exited <-chan struct{},
	tailFn func() string,
) error {
	deadline := time.Now().Add(driver.readinessTimeout)
	for {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		err := machineclient.Ask(attempt, vsockPath, machine.OperationPing)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-exited:
			return fmt.Errorf("box %s stopped during startup%s", label, tailFn())
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(driver.readinessInterval):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("box %s did not start within %s%s", label,
				driver.readinessTimeout, tailFn())
		}
	}
}

func (driver *Driver) processOf(name string) int {
	return driver.processForDirectory(driver.boxDirectory(name))
}

func (driver *Driver) processForDirectory(directory string) int {
	content, err := os.ReadFile(filepath.Join(directory, processFile))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil || pid <= 0 {
		return 0
	}
	cmdline := driver.commandLineOf(pid)
	if cmdline == "" {
		return 0
	}
	if !strings.Contains(cmdline, filepath.Join(directory, vmConfigFile)) {
		return 0
	}
	return pid
}

func (driver *Driver) Stop(ctx context.Context, name string) error {
	vsockPath, _ := driver.boxSocketPath(name)
	return driver.stopDirectoryVM(ctx, name, driver.boxDirectory(name), vsockPath)
}

func (driver *Driver) stopDirectoryVM(
	ctx context.Context, label, directory, vsockPath string,
) error {
	pid := driver.processForDirectory(directory)
	if pid == 0 {
		if vsockPath != "" {
			os.Remove(vsockPath)
		}
		return nil
	}
	if vsockPath != "" {
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		askErr := machineclient.Ask(reqCtx, vsockPath, machine.OperationShutdown)
		cancel()
		if askErr == nil && driver.waitForExit(ctx, directory, driver.stopTimeout) {
			os.Remove(vsockPath)
			return nil
		}
	}
	if driver.processForDirectory(directory) == pid {
		_ = unix.Kill(pid, unix.SIGTERM)
		if driver.waitForExit(ctx, directory, 3*time.Second) {
			if vsockPath != "" {
				os.Remove(vsockPath)
			}
			return nil
		}
	}
	if driver.processForDirectory(directory) == pid {
		if err := unix.Kill(pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("cannot stop %s: %w", label, err)
		}
	}
	if !driver.waitForExit(ctx, directory, 5*time.Second) {
		return fmt.Errorf("%s did not stop", label)
	}
	if vsockPath != "" {
		os.Remove(vsockPath)
	}
	return nil
}

func (driver *Driver) waitForExit(ctx context.Context, directory string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for driver.processForDirectory(directory) != 0 {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true
}

func (driver *Driver) Delete(ctx context.Context, name string) error {
	if err := driver.requireStateDirectory(); err != nil {
		return err
	}
	if err := driver.Stop(ctx, name); err != nil {
		return err
	}
	unlock, err := driver.lockBoxes()
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.RemoveAll(driver.boxDirectory(name)); err != nil {
		return fmt.Errorf("cannot delete box %s: %w", name, err)
	}
	return nil
}

func (driver *Driver) Logs(ctx context.Context, name string, w io.Writer) error {
	file, err := os.Open(filepath.Join(driver.boxDirectory(name), consoleLogFile))
	if err != nil {
		return fmt.Errorf("cannot read the logs of box %s: %w", name, err)
	}
	defer file.Close()
	_, err = io.Copy(w, file)
	return err
}

func (driver *Driver) logTail(name string) func() string {
	return func() string {
		return readLogTail(filepath.Join(driver.boxDirectory(name), consoleLogFile))
	}
}

func readLogTail(logPath string) string {
	content, err := os.ReadFile(logPath)
	if err != nil || len(content) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	if len(lines) > logTailLines {
		lines = lines[len(lines)-logTailLines:]
	}
	if len(lines) == 1 && lines[0] == "" {
		return ""
	}
	return ":\n  " + strings.Join(lines, "\n  ")
}

func (driver *Driver) Exec(ctx context.Context, spec isolator.ExecSpec) (int, error) {
	if driver.processOf(spec.Box) == 0 {
		return 0, fmt.Errorf("box %s is not running", spec.Box)
	}
	socket, err := driver.boxSocketPath(spec.Box)
	if err != nil {
		return 0, err
	}
	return machineclient.Exec(ctx, socket, spec)
}

func memoryInMiB(size string) (int, error) {
	if size == "" {
		return defaultMemoryMiB, nil
	}
	units := map[byte]int{'M': 1, 'G': 1024, 'T': 1024 * 1024}
	trimmed := strings.TrimSuffix(strings.ToUpper(size), "B")
	if trimmed == "" {
		return 0, fmt.Errorf("memory size %q is not valid", size)
	}
	multiplier, found := units[trimmed[len(trimmed)-1]]
	number, err := strconv.Atoi(strings.TrimRight(trimmed, "MGT"))
	if !found || err != nil || number <= 0 {
		return 0, fmt.Errorf("memory size %q is not valid", size)
	}
	return number * multiplier, nil
}
