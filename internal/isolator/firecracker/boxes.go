package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
	"prison/internal/machine"
	"prison/internal/nfsexport"
)

const (
	firecrackerConfig = "firecracker.json"
	apiSocketFile     = "api.sock"
	vsockSocketFile   = "vsock.sock"
	processFile       = "firecracker.pid"
	guestCID          = 3
	unixSocketLimit   = 107
)

type boxRecord struct {
	vmdriver.BoxRecord
	TapIndex int `json:"tap_index"`
}

func (driver *Driver) boxTransport(record boxRecord) isolator.BoxTransport {
	network, err := networkFor(record.Network)
	if err != nil {
		return isolator.BoxTransport{}
	}
	return isolator.BoxTransport{
		Kind:    isolator.TransportTCP,
		Address: network.boxAddress(record.TapIndex).String(),
	}
}

func (driver *Driver) vsockPath(name string) (string, error) {
	return filepath.Join(driver.vm.BoxDirectory(name), vsockSocketFile), nil
}

func (driver *Driver) validateCreate(spec isolator.CreateSpec) error {
	if _, err := networkFor(spec.Network); err != nil {
		return err
	}
	directory := driver.vm.BoxDirectory(spec.Name)
	socket := filepath.Join(directory, vsockSocketFile)
	if len(socket) > unixSocketLimit {
		return fmt.Errorf("the box path %s is too long for a socket. "+
			"Use a shorter `PRISON_ROOT`", directory)
	}
	return nil
}

func (driver *Driver) prepareRecord(base vmdriver.BoxRecord) (boxRecord, error) {
	network, err := networkFor(base.Network)
	if err != nil {
		return boxRecord{}, err
	}
	tapIndex, err := driver.freeTapIndex(network)
	if err != nil {
		return boxRecord{}, err
	}
	return boxRecord{
		BoxRecord: base,
		TapIndex:  tapIndex,
	}, nil
}

func (driver *Driver) configureMachine(
	record boxRecord, cfg *machine.Config,
) error {
	network, err := networkFor(record.Network)
	if err != nil {
		return err
	}
	cfg.NFSServer = network.gateway.String()
	return nil
}

func (driver *Driver) copyDisk(
	ctx context.Context, record boxRecord, source, destination string,
) error {
	status, err := driver.run(ctx, vmdriver.Command{
		Name:      "cp",
		Arguments: []string{"--sparse=always", "--reflink=auto", source, destination},
		Stderr:    os.Stderr,
	})
	if err != nil || status != 0 {
		return fmt.Errorf("cannot copy the disk of box %s", record.Name)
	}
	return nil
}

func (driver *Driver) freeTapIndex(network boxNetwork) (int, error) {
	records, err := driver.vm.ListRecords()
	if err != nil {
		return 0, err
	}
	used := map[int]bool{}
	for _, record := range records {
		if record.Network == network.name {
			used[record.TapIndex] = true
		}
	}
	for index := range tapPoolSize {
		if !used[index] {
			return index, nil
		}
	}
	return 0, fmt.Errorf("the %s network has no free tap. Remove a box "+
		"with `prison rm`", network.name)
}

// boot starts Firecracker in its own session so that it keeps running after
// prison exits.
func (driver *Driver) boot(ctx context.Context, record boxRecord) error {
	kernel, err := driver.kernelPath()
	if err != nil {
		return err
	}
	network, err := networkFor(record.Network)
	if err != nil {
		return err
	}
	if err := driver.exportMounts(ctx, record, network); err != nil {
		return err
	}
	unexport := func() {
		unexportCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = driver.unexportMounts(unexportCtx, record)
	}
	directory := driver.vm.BoxDirectory(record.Name)
	for _, stale := range []string{apiSocketFile, vsockSocketFile} {
		_ = os.Remove(filepath.Join(directory, stale))
	}
	configuration := firecrackerConfiguration(record, network, kernel, directory)
	content, err := json.MarshalIndent(configuration, "", "  ")
	if err != nil {
		unexport()
		return err
	}
	configPath := filepath.Join(directory, firecrackerConfig)
	if err := os.WriteFile(configPath, content, 0o600); err != nil {
		unexport()
		return fmt.Errorf("cannot write %s: %w", configPath, err)
	}
	logPath := driver.vm.LogPath(record.Name)
	console, err := vmdriver.OpenConsoleLog(logPath)
	if err != nil {
		unexport()
		return fmt.Errorf("cannot create the console log: %w", err)
	}
	defer console.Close()

	command := exec.Command(firecrackerBinary,
		"--api-sock", filepath.Join(directory, apiSocketFile),
		"--config-file", configPath)
	exited, terminate, err := vmdriver.SpawnDetached(
		command, filepath.Join(directory, processFile), console, 0)
	if err != nil {
		unexport()
		return err
	}
	vsock := filepath.Join(directory, vsockSocketFile)
	if err := driver.vm.WaitForAgent(ctx, "box "+record.Name, vsock, logPath, exited); err != nil {
		terminate()
		unexport()
		return err
	}
	return nil
}

type firecrackerDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

type firecrackerInterface struct {
	InterfaceID string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
	GuestMAC    string `json:"guest_mac"`
}

type firecrackerDocument struct {
	BootSource struct {
		KernelImagePath string `json:"kernel_image_path"`
		BootArguments   string `json:"boot_args"`
	} `json:"boot-source"`
	Drives        []firecrackerDrive `json:"drives"`
	MachineConfig struct {
		VCPUCount  int `json:"vcpu_count"`
		MemSizeMiB int `json:"mem_size_mib"`
	} `json:"machine-config"`
	NetworkInterfaces []firecrackerInterface `json:"network-interfaces"`
	Vsock             struct {
		GuestCID int    `json:"guest_cid"`
		UDSPath  string `json:"uds_path"`
	} `json:"vsock"`
}

func firecrackerConfiguration(record boxRecord, network boxNetwork,
	kernel, directory string) firecrackerDocument {
	var document firecrackerDocument
	document.BootSource.KernelImagePath = kernel
	document.BootSource.BootArguments = bootArguments(record, network)
	document.Drives = []firecrackerDrive{
		{"rootfs", filepath.Join(directory, vmdriver.BoxDiskFile), true, false},
		{"config", filepath.Join(directory, vmdriver.ConfigDiskFile), false, true},
	}
	for index, disk := range record.Disks {
		document.Drives = append(document.Drives, firecrackerDrive{
			DriveID:      fmt.Sprintf("disk%d", index),
			PathOnHost:   disk.Source,
			IsRootDevice: false,
			IsReadOnly:   disk.ReadOnly,
		})
	}
	document.MachineConfig.VCPUCount = record.CPUs
	document.MachineConfig.MemSizeMiB = record.MemoryMiB
	document.NetworkInterfaces = []firecrackerInterface{{
		"eth0", network.tapName(record.TapIndex),
		guestMAC(network, record.TapIndex),
	}}
	document.Vsock.GuestCID = guestCID
	document.Vsock.UDSPath = filepath.Join(directory, vsockSocketFile)
	return document
}

// bootArguments configures `eth0` in the kernel and starts `prison-guest`
// as PID 1. The kernel passes the words after `--` to init.
func bootArguments(record boxRecord, network boxNetwork) string {
	address := network.boxAddress(record.TapIndex)
	mask := net.IP(net.CIDRMask(network.subnet.Bits(), 32)).String()
	arguments := []string{"console=ttyS0", "reboot=k", "panic=1", "rw",
		fmt.Sprintf("ip=%s::%s:%s:%s:eth0:off", address, network.gateway,
			mask, record.Name),
		"init=" + machine.GuestBinary}
	if runtime.GOARCH == "amd64" {
		arguments = append(arguments, "pci=off")
	}
	return strings.Join(append(arguments, "--", "init", "--machine"), " ")
}

func guestMAC(network boxNetwork, index int) string {
	octets := network.gateway.As4()
	return fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", octets[0], octets[1],
		octets[2], firstBoxHostNumber+index)
}

// processOf returns the Firecracker PID of a box, or 0. The command line
// must name the API socket of the box, so a reused PID does not count.
func (driver *Driver) processOf(name string) int {
	directory := driver.vm.BoxDirectory(name)
	content, err := os.ReadFile(filepath.Join(directory, processFile))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil || pid <= 0 {
		return 0
	}
	commandLine, err := os.ReadFile(
		filepath.Join(driver.procfs, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return 0
	}
	socket := filepath.Join(directory, apiSocketFile)
	if !bytes.Contains(commandLine, []byte(socket)) {
		return 0
	}
	return pid
}

func (driver *Driver) stopBox(ctx context.Context, name string) error {
	if err := driver.stopProcess(ctx, name); err != nil {
		return err
	}
	record, found, err := driver.vm.ReadRecord(name)
	if err != nil {
		return err
	}
	if found {
		return driver.unexportMounts(ctx, record)
	}
	return nil
}

func (driver *Driver) stopProcess(ctx context.Context, name string) error {
	pid := driver.processOf(name)
	if pid == 0 {
		return nil
	}
	_, started, found := driver.processStat(pid)
	if !found {
		return nil
	}
	socket := filepath.Join(driver.vm.BoxDirectory(name), vsockSocketFile)
	return vmdriver.StopProcess(ctx, vmdriver.StopProcessOptions{
		Label:       "box " + name,
		PID:         pid,
		VsockPath:   socket,
		StopTimeout: driver.vm.StopTimeout(),
		Alive:       func() bool { return driver.processAlive(pid, started) },
	})
}

// processAlive ignores the command line because it is empty before the tap
// closes.
func (driver *Driver) processAlive(pid int, started string) bool {
	state, current, found := driver.processStat(pid)
	if !found || current != started {
		return false
	}
	if state != "Z" {
		return true
	}
	threads, err := os.ReadDir(
		filepath.Join(driver.procfs, strconv.Itoa(pid), "task"))
	return err == nil && len(threads) > 1
}

func (driver *Driver) processStat(pid int) (string, string, bool) {
	content, err := os.ReadFile(
		filepath.Join(driver.procfs, strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", "", false
	}
	end := bytes.LastIndexByte(content, ')')
	if end < 0 {
		return "", "", false
	}
	fields := strings.Fields(string(content[end+1:]))
	// The start time is field 22.
	if len(fields) < 20 {
		return "", "", false
	}
	return fields[0], fields[19], true
}

func (driver *Driver) exportMounts(ctx context.Context, record boxRecord,
	network boxNetwork) error {
	client := network.boxAddress(record.TapIndex).String()
	socketPath := nfsexport.SocketPath(driver.uid)
	for index, mount := range record.Mounts {
		err := driver.nfsAsk(ctx, socketPath,
			nfsexport.Request{
				Operation: nfsexport.OperationExport,
				Path:      mount.Source,
				Client:    client,
				ReadOnly:  mount.ReadOnly,
			})
		if err != nil {
			exportErr := fmt.Errorf("cannot share %s with box %s: %w",
				mount.Source, record.Name, err)
			if index == 0 {
				return exportErr
			}
			rollbackCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), 5*time.Second)
			rollbackErr := driver.unexportMountList(
				rollbackCtx, record.Name, client, record.Mounts[:index], true)
			cancel()
			if rollbackErr != nil {
				return errors.Join(exportErr, rollbackErr)
			}
			return exportErr
		}
	}
	return nil
}

// unexportMounts must succeed before a delete because a new box will reuse
// the address.
func (driver *Driver) unexportMounts(ctx context.Context,
	record boxRecord) error {
	if len(record.Mounts) == 0 {
		return nil
	}
	network, err := networkFor(record.Network)
	if err != nil {
		return err
	}
	client := network.boxAddress(record.TapIndex).String()
	return driver.unexportMountList(
		ctx, record.Name, client, record.Mounts, false)
}

func (driver *Driver) unexportMountList(
	ctx context.Context,
	boxName, client string,
	mounts []machine.Mount,
	reverse bool,
) error {
	socketPath := nfsexport.SocketPath(driver.uid)
	var errs []error
	for index := range mounts {
		mountIndex := index
		if reverse {
			mountIndex = len(mounts) - 1 - index
		}
		mount := mounts[mountIndex]
		err := driver.nfsAsk(ctx, socketPath,
			nfsexport.Request{
				Operation: nfsexport.OperationUnexport,
				Path:      mount.Source,
				Client:    client,
			})
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot stop sharing %s with box %s: %w",
				mount.Source, boxName, err))
		}
	}
	return errors.Join(errs...)
}
