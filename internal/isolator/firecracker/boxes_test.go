package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"prison/internal/isolator/vmdriver"
	"prison/internal/isolator/vmstore"
	"prison/internal/machine"
	"prison/internal/nfsexport"
)

func TestNetworkFor(t *testing.T) {
	network, err := networkFor("prison")
	if err != nil {
		t.Fatalf("networkFor = %v, want nil", err)
	}
	octets := network.gateway.As4()
	if octets[0] != 192 || octets[1] != 168 || octets[2] < 100 ||
		octets[2] > 199 || octets[3] != 1 {
		t.Errorf("gateway = %s, want 192.168.1xx.1", network.gateway)
	}
	again, _ := networkFor("prison")
	if again.subnet != network.subnet {
		t.Errorf("subnet = %s then %s, want the same", network.subnet,
			again.subnet)
	}
	if got := network.boxAddress(3).As4()[3]; got != 13 {
		t.Errorf("boxAddress(3) ends in %d, want 13", got)
	}
	for _, name := range []string{"Prison", "a-very-long-name", "", "9x"} {
		if _, err := networkFor(name); err == nil {
			t.Errorf("networkFor(%q) = nil error, want error", name)
		}
	}
}

func TestNetworkScript(t *testing.T) {
	network, _ := networkFor("prison")
	script := network.script(501, 1000)
	for _, want := range []string{
		"ip link add name \"$bridge\" type bridge",
		"ip address replace " + network.gateway.String() + "/24",
		"for index in $(seq 0 15)",
		"mode tap user 501 group 1000",
		"bridge link set dev \"$tap\" isolated on",
		"table bridge prison_prison {",
		`iifname "prison-3" ip saddr != ` + network.boxAddress(3).String() +
			" drop",
		`iifname { "prison-0", "prison-1", "prison-2", "prison-3", "prison-4", "prison-5", "prison-6", "prison-7", "prison-8", "prison-9", "prison-10", "prison-11", "prison-12", "prison-13", "prison-14", "prison-15" } ether type != { ip, arp } drop`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script = %q, want %q", script, want)
		}
	}
	if strings.Contains(script, `"prison-*"`) {
		t.Errorf("script must not use wildcard tap rule:\n%s", script)
	}
	if !strings.Contains(network.unit(), "ExecStart="+network.scriptPath()) {
		t.Errorf("unit = %q, want the script path", network.unit())
	}
}

func TestNetworkIsReady(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir()})
	driver.sysfsNet = t.TempDir()
	driver.uid = 501
	network, _ := networkFor("prison")
	if driver.networkIsReady(network) {
		t.Fatal("networkIsReady = true with no bridge, want false")
	}
	writeFile(t, filepath.Join(driver.sysfsNet, "prison", "bridge",
		"stp_state"), "0")
	for index := range tapPoolSize {
		tap := filepath.Join(driver.sysfsNet, network.tapName(index))
		writeFile(t, filepath.Join(tap, "owner"), "501\n")
		master := filepath.Join(tap, "master")
		if err := os.Symlink("../prison", master); err != nil {
			t.Fatal(err)
		}
	}
	if !driver.networkIsReady(network) {
		t.Error("networkIsReady = false, want true")
	}
	writeFile(t, filepath.Join(driver.sysfsNet, network.tapName(4), "owner"),
		"0\n")
	if driver.networkIsReady(network) {
		t.Error("networkIsReady = true with a root tap, want false")
	}
}

func TestBootArguments(t *testing.T) {
	network, _ := networkFor("prison")
	record := boxRecord{
		BoxRecord: vmdriver.BoxRecord{Name: "prison-demo"},
		TapIndex:  2,
	}
	arguments := bootArguments(record, network)
	address := network.boxAddress(2).String()
	for _, want := range []string{
		"ip=" + address + "::" + network.gateway.String() +
			":255.255.255.0:prison-demo:eth0:off",
		"init=/usr/local/bin/prison-guest",
	} {
		if !strings.Contains(arguments, want) {
			t.Errorf("bootArguments = %q, want %q", arguments, want)
		}
	}
	if !strings.HasSuffix(arguments, " -- init --machine") {
		t.Errorf("bootArguments = %q, want init arguments last", arguments)
	}
}

func TestMemoryInMiB(t *testing.T) {
	cases := map[string]int{"": 2048, "512M": 512, "8G": 8192}
	for size, want := range cases {
		got, err := vmstore.ParseMemoryMiB(size, vmdriver.DefaultMemoryMiB)
		if err != nil || got != want {
			t.Errorf("ParseMemoryMiB(%q) = %d, %v, want %d", size, got, err, want)
		}
	}
	for _, size := range []string{"G", "12", "-1G", "1.5G", "512GM", "2gb"} {
		if _, err := vmstore.ParseMemoryMiB(size, vmdriver.DefaultMemoryMiB); err == nil {
			t.Errorf("ParseMemoryMiB(%q) = nil error, want error", size)
		}
	}
}

func TestProcessOfIgnoresReusedProcessIDs(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir()})
	driver.procfs = t.TempDir()
	directory := driver.vm.BoxDirectory("prison-demo")
	writeFile(t, filepath.Join(directory, processFile), "4242\n")
	commandLine := filepath.Join(driver.procfs, "4242", "cmdline")
	writeFile(t, commandLine, "sleep\x00infinity\x00")
	if pid := driver.processOf("prison-demo"); pid != 0 {
		t.Errorf("processOf = %d for another program, want 0", pid)
	}
	socket := filepath.Join(directory, apiSocketFile)
	writeFile(t, commandLine, "firecracker\x00--api-sock\x00"+socket+"\x00")
	if pid := driver.processOf("prison-demo"); pid != 4242 {
		t.Errorf("processOf = %d, want 4242", pid)
	}
}

func TestProcessAliveUntilTheProcessIsGone(t *testing.T) {
	stat := func(state, started string) string {
		fields := []string{"4242", "(fire (cracker))", state}
		for field := 4; field <= 21; field++ {
			fields = append(fields, "0")
		}
		return strings.Join(append(fields, started, "0"), " ") + "\n"
	}
	cases := []struct {
		name    string
		stat    string
		threads int
		want    bool
	}{
		{"running", stat("S", "900"), 3, true},
		{"exiting with threads", stat("Z", "900"), 3, true},
		{"zombie", stat("Z", "900"), 1, false},
		{"reused process ID", stat("S", "901"), 1, false},
		{"gone", "", 0, false},
	}
	for _, c := range cases {
		driver := New(Options{StateDirectory: t.TempDir()})
		driver.procfs = t.TempDir()
		process := filepath.Join(driver.procfs, "4242")
		if c.stat != "" {
			writeFile(t, filepath.Join(process, "stat"), c.stat)
			writeFile(t, filepath.Join(process, "cmdline"), "")
		}
		for thread := range c.threads {
			writeFile(t, filepath.Join(process, "task",
				strconv.Itoa(4242+thread), "stat"), c.stat)
		}
		if got := driver.processAlive(4242, "900"); got != c.want {
			t.Errorf("processAlive(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestFreeTapIndexSkipsUsedTaps(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir()})
	driver.procfs = t.TempDir()
	network, _ := networkFor("prison")
	for index, name := range []string{"one", "two"} {
		record := `{"name":"` + name + `","network":"prison","tap_index":` +
			strconv.Itoa(index) + `}`
		writeFile(t, filepath.Join(driver.vm.BoxDirectory(name), vmdriver.BoxRecordFile),
			record)
	}
	index, err := driver.freeTapIndex(network)
	if err != nil || index != 2 {
		t.Errorf("freeTapIndex = %d, %v, want 2", index, err)
	}
}

func TestDeleteKeepsBoxWhenUnexportFails(t *testing.T) {
	var seen nfsexport.Request
	driver := New(Options{
		StateDirectory: t.TempDir(),
		NFSAsk: func(_ context.Context, _ string, request nfsexport.Request) error {
			seen = request
			return errors.New("unexport failed")
		},
	})
	driver.procfs = t.TempDir()
	directory := driver.vm.BoxDirectory("prison-demo")
	writeFile(t, filepath.Join(directory, vmdriver.BoxRecordFile),
		`{"name":"prison-demo","network":"prison","tap_index":2,`+
			`"mounts":[{"source":"/work","target":"/workspace"}]}`)
	if err := driver.Delete(t.Context(), "prison-demo"); err == nil {
		t.Fatal("Delete = nil error, want error")
	}
	if seen.Operation != nfsexport.OperationUnexport || seen.Path != "/work" {
		t.Errorf("NFSAsk request = %+v, want unexport /work", seen)
	}
	if _, err := os.Stat(directory); err != nil {
		t.Errorf("Stat(box directory) = %v, want nil", err)
	}
}

func TestProgressCallback(t *testing.T) {
	var messages []string
	driver := New(Options{
		StateDirectory: t.TempDir(),
		Progress: func(format string, arguments ...any) {
			messages = append(messages, fmt.Sprintf(format, arguments...))
		},
	})
	driver.vm.Progressf("step %d", 1)
	if len(messages) != 1 || messages[0] != "step 1" {
		t.Fatalf("messages = %v, want [step 1]", messages)
	}
	New(Options{}).vm.Progressf("ignored %d", 2)
}

func TestDeleteKeepsBoxWhenRecordIsCorrupt(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir()})
	driver.procfs = t.TempDir()
	directory := driver.vm.BoxDirectory("prison-corrupt")
	writeFile(t, filepath.Join(directory, vmdriver.BoxRecordFile), "{not valid json")
	if err := driver.Delete(t.Context(), "prison-corrupt"); err == nil {
		t.Fatal("Delete(corrupt record) = nil error, want error")
	}
	if _, err := os.Stat(directory); err != nil {
		t.Errorf("Stat(box directory) = %v, want nil", err)
	}
}

func TestFirecrackerConfigurationAttachesExtraDisks(t *testing.T) {
	network, err := networkFor("prison")
	if err != nil {
		t.Fatal(err)
	}
	record := boxRecord{
		BoxRecord: vmdriver.BoxRecord{
			Name:      "prison-demo",
			Network:   "prison",
			CPUs:      4,
			MemoryMiB: 4096,
			Disks: []vmstore.BoxDisk{
				{Source: "/state/workspace.ext4", Device: "/dev/vdc", Target: "/workspace"},
				{Source: "/state/extra.ext4", Device: "/dev/vdd", Target: "/data", ReadOnly: true},
			},
		},
		TapIndex: 1,
	}
	doc := firecrackerConfiguration(record, network, "/kernel/vmlinux", "/boxes/demo")
	if len(doc.Drives) != 4 {
		t.Fatalf("len(Drives) = %d, want 4", len(doc.Drives))
	}
	want := []firecrackerDrive{
		{DriveID: "rootfs", PathOnHost: "/boxes/demo/rootfs.ext4", IsRootDevice: true, IsReadOnly: false},
		{DriveID: "config", PathOnHost: "/boxes/demo/config.disk", IsRootDevice: false, IsReadOnly: true},
		{DriveID: "disk0", PathOnHost: "/state/workspace.ext4", IsRootDevice: false, IsReadOnly: false},
		{DriveID: "disk1", PathOnHost: "/state/extra.ext4", IsRootDevice: false, IsReadOnly: true},
	}
	for index, wantDrive := range want {
		if doc.Drives[index] != wantDrive {
			t.Errorf("Drives[%d] = %+v, want %+v", index, doc.Drives[index], wantDrive)
		}
	}
}

func TestExportMountsRollsBackOnFailure(t *testing.T) {
	exportFail := errors.New("export failed")
	rollbackFail := errors.New("rollback failed")
	network, err := networkFor("prison")
	if err != nil {
		t.Fatal(err)
	}
	record := boxRecord{
		BoxRecord: vmdriver.BoxRecord{
			Name:    "prison-demo",
			Network: "prison",
			Mounts: []machine.Mount{
				{Source: "/m1", Target: "/t1"},
				{Source: "/m2", Target: "/t2"},
				{Source: "/m3", Target: "/t3"},
			},
		},
		TapIndex: 1,
	}

	var requests []nfsexport.Request
	var rollbackCtxCanceled bool
	ctx, cancel := context.WithCancel(context.Background())
	driver := New(Options{
		StateDirectory: t.TempDir(),
		NFSAsk: func(reqCtx context.Context, _ string, request nfsexport.Request) error {
			requests = append(requests, request)
			if request.Operation == nfsexport.OperationExport && request.Path == "/m3" {
				cancel()
				return exportFail
			}
			if request.Operation == nfsexport.OperationUnexport {
				if reqCtx.Err() != nil {
					rollbackCtxCanceled = true
				}
				if request.Path == "/m2" {
					return rollbackFail
				}
			}
			return nil
		},
	})

	err = driver.exportMounts(ctx, record, network)
	if !errors.Is(err, exportFail) {
		t.Fatalf("exportMounts error = %v, want exportFail", err)
	}
	if !errors.Is(err, rollbackFail) {
		t.Fatalf("exportMounts error = %v, want joined rollbackFail", err)
	}
	if rollbackCtxCanceled {
		t.Error("rollback unexport received canceled context")
	}
	wantOps := []struct {
		op   string
		path string
	}{
		{nfsexport.OperationExport, "/m1"},
		{nfsexport.OperationExport, "/m2"},
		{nfsexport.OperationExport, "/m3"},
		{nfsexport.OperationUnexport, "/m2"},
		{nfsexport.OperationUnexport, "/m1"},
	}
	if len(requests) != len(wantOps) {
		t.Fatalf("requests = %+v, want %d calls", requests, len(wantOps))
	}
	for index, want := range wantOps {
		if requests[index].Operation != want.op || requests[index].Path != want.path {
			t.Errorf("request[%d] = %+v, want %+v", index, requests[index], want)
		}
	}
}

func TestUnexportMountsAttemptsAllAndJoinsErrors(t *testing.T) {
	errFirst := errors.New("first unexport failed")
	errThird := errors.New("third unexport failed")
	record := boxRecord{
		BoxRecord: vmdriver.BoxRecord{
			Name:    "prison-demo",
			Network: "prison",
			Mounts: []machine.Mount{
				{Source: "/m1", Target: "/t1"},
				{Source: "/m2", Target: "/t2"},
				{Source: "/m3", Target: "/t3"},
			},
		},
		TapIndex: 2,
	}

	var paths []string
	driver := New(Options{
		StateDirectory: t.TempDir(),
		NFSAsk: func(_ context.Context, _ string, request nfsexport.Request) error {
			paths = append(paths, request.Path)
			switch request.Path {
			case "/m1":
				return errFirst
			case "/m3":
				return errThird
			default:
				return nil
			}
		},
	})

	err := driver.unexportMounts(context.Background(), record)
	if !errors.Is(err, errFirst) || !errors.Is(err, errThird) {
		t.Fatalf("unexportMounts error = %v, want both errFirst and errThird", err)
	}
	wantPaths := []string{"/m1", "/m2", "/m3"}
	if strings.Join(paths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("unexported paths = %v, want %v", paths, wantPaths)
	}
}
