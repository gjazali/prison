package vz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
	"prison/internal/machine"
)

const (
	vmConfigFile     = "vm.json"
	processFile      = "vz.pid"
	guestBootCmdLine = "console=hvc0 root=/dev/vda reboot=k panic=1 rw init=" + machine.GuestBinary + " -- init --machine"
)

type boxRecord = vmdriver.BoxRecord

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
	ConsoleLogPath string             `json:"consoleLogPath,omitempty"`
	Disks          []vzDiskSpec       `json:"disks"`
	Shares         []vzShareSpec      `json:"shares"`
	VsockPath      string             `json:"vsockPath"`
	BrokerRelay    *vzBrokerRelaySpec `json:"brokerRelay,omitempty"`
	EnableNAT      bool               `json:"enableNAT"`
}

func (driver *Driver) boxTransport(record boxRecord) isolator.BoxTransport {
	socket, err := driver.boxSocketPath(record.Name)
	if err != nil {
		return isolator.BoxTransport{}
	}
	return isolator.BoxTransport{
		Kind:    isolator.TransportVsock,
		Address: socket,
	}
}

func (driver *Driver) validateCreate(spec isolator.CreateSpec) error {
	if err := validateNetworkName(spec.Network); err != nil {
		return err
	}
	_, err := driver.boxSocketPath(spec.Name)
	return err
}

func (driver *Driver) prepareRecord(base boxRecord) (boxRecord, error) {
	for index := range base.Mounts {
		base.Mounts[index].Tag = fmt.Sprintf("fs%d", index)
	}
	return base, nil
}

func (driver *Driver) configureMachine(_ boxRecord, cfg *machine.Config) error {
	cfg.BrokerVsockPort = driver.brokerPort
	return nil
}

func (driver *Driver) copyDisk(
	ctx context.Context, record boxRecord, source, destination string,
) error {
	if err := cloneDiskFile(ctx, driver.run, source, destination); err != nil {
		return fmt.Errorf("cannot clone the disk of box %s: %w", record.Name, err)
	}
	return nil
}

func cloneDiskFile(ctx context.Context, run vmdriver.CommandRunner, source, destination string) error {
	_ = os.Remove(destination)
	// APFS copy-on-write clone (`cp -c`) takes O(1) time and zero extra blocks.
	if _, _, status, err := vmdriver.CaptureCommand(ctx, run, "cp", "-c", source, destination); err == nil && status == 0 {
		return nil
	}
	_, stderr, status, err := vmdriver.CaptureCommand(ctx, run, "cp", source, destination)
	if err != nil {
		return err
	}
	if status != 0 {
		return errors.New(strings.TrimSpace(stderr))
	}
	return nil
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
	directory := driver.vm.BoxDirectory(record.Name)
	os.Remove(vsockPath)

	vmDoc := vzBoxConfiguration(
		record, kernel, directory, vsockPath,
		driver.brokerProxySocket, driver.brokerPort,
	)
	_, err = driver.startHelperVM(
		ctx, helper, "box "+record.Name, directory, vsockPath, vmDoc,
	)
	return err
}

func (driver *Driver) startHelperVM(
	ctx context.Context,
	helper, label, directory, vsockPath string,
	vmDoc vzConfigDocument,
) (func(), error) {
	configBytes, err := json.MarshalIndent(vmDoc, "", "  ")
	if err != nil {
		return nil, err
	}
	vmConfigPath := filepath.Join(directory, vmConfigFile)
	if err := os.WriteFile(vmConfigPath, configBytes, 0o600); err != nil {
		return nil, fmt.Errorf("cannot write %s: %w", vmConfigPath, err)
	}
	logPath := filepath.Join(directory, vmdriver.ConsoleLogFile)
	consoleFile, err := vmdriver.OpenConsoleLog(logPath)
	if err != nil {
		return nil, fmt.Errorf("cannot create the console log: %w", err)
	}
	defer consoleFile.Close()

	command := exec.Command(helper, "run", "--config", vmConfigPath)
	exited, terminate, err := vmdriver.SpawnDetached(
		command, filepath.Join(directory, processFile), consoleFile, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if err := driver.vm.WaitForAgent(ctx, label, vsockPath, logPath, exited); err != nil {
		terminate()
		_ = os.Remove(vsockPath)
		return nil, err
	}
	return terminate, nil
}

func vzBoxConfiguration(
	record boxRecord,
	kernel, directory, vsockPath, brokerProxySocket string,
	brokerPort int,
) vzConfigDocument {
	shares := make([]vzShareSpec, 0, len(record.Mounts))
	for _, mount := range record.Mounts {
		shares = append(shares, vzShareSpec{
			Tag:      mount.Tag,
			Path:     mount.Source,
			ReadOnly: mount.ReadOnly,
		})
	}
	disks := make([]vzDiskSpec, 0, 2+len(record.Disks))
	disks = append(disks,
		vzDiskSpec{Path: filepath.Join(directory, vmdriver.BoxDiskFile), ReadOnly: false},
		vzDiskSpec{Path: filepath.Join(directory, vmdriver.ConfigDiskFile), ReadOnly: true},
	)
	for _, extraDisk := range record.Disks {
		disks = append(disks, vzDiskSpec{
			Path:     extraDisk.Source,
			ReadOnly: extraDisk.ReadOnly,
		})
	}
	var relay *vzBrokerRelaySpec
	if brokerProxySocket != "" {
		relay = &vzBrokerRelaySpec{
			VsockPort:      brokerPort,
			UnixSocketPath: brokerProxySocket,
		}
	}
	return vzConfigDocument{
		CPUs:        record.CPUs,
		MemoryMiB:   record.MemoryMiB,
		KernelPath:  kernel,
		CommandLine: guestBootCmdLine,
		Disks:       disks,
		Shares:      shares,
		VsockPath:   vsockPath,
		BrokerRelay: relay,
		EnableNAT:   false,
	}
}

func (driver *Driver) processOf(name string) int {
	return driver.processForDirectory(driver.vm.BoxDirectory(name))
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

func (driver *Driver) stopBox(ctx context.Context, name string) error {
	vsockPath, _ := driver.boxSocketPath(name)
	return driver.stopDirectoryVM(ctx, "box "+name, driver.vm.BoxDirectory(name), vsockPath)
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
	err := vmdriver.StopProcess(ctx, vmdriver.StopProcessOptions{
		Label:       label,
		PID:         pid,
		VsockPath:   vsockPath,
		StopTimeout: driver.vm.StopTimeout(),
		TermGrace:   3 * time.Second,
		Alive:       func() bool { return driver.processForDirectory(directory) == pid },
	})
	if err != nil {
		return err
	}
	if vsockPath != "" {
		os.Remove(vsockPath)
	}
	return nil
}
