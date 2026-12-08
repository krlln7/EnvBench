package firecracker

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func TestAdapterClass(t *testing.T) {
	a := &Adapter{}
	if got, want := a.Class(), "logical-restore/own-kernel/self-hosted"; got != want {
		t.Fatalf("Class() = %q, want %q", got, want)
	}
}

func TestAllocateNetworkUsesSeparateSlash30Links(t *testing.T) {
	a := &Adapter{
		network: netip.MustParsePrefix("172.16.0.0/16"),
		used:    make(map[netip.Addr]bool),
	}

	first, err := a.allocateNetwork("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.allocateNetwork("fedcba9876543210")
	if err != nil {
		t.Fatal(err)
	}

	if got, want := first.hostIP.String(), "172.16.0.1"; got != want {
		t.Fatalf("first host IP = %s, want %s", got, want)
	}
	if got, want := first.guestIP.String(), "172.16.0.2"; got != want {
		t.Fatalf("first guest IP = %s, want %s", got, want)
	}
	if got, want := first.mac, "06:00:ac:10:00:02"; got != want {
		t.Fatalf("first MAC = %s, want %s", got, want)
	}
	if got, want := second.hostIP.String(), "172.16.0.5"; got != want {
		t.Fatalf("second host IP = %s, want %s", got, want)
	}
	if got, want := second.guestIP.String(), "172.16.0.6"; got != want {
		t.Fatalf("second guest IP = %s, want %s", got, want)
	}
	if first.tap == second.tap {
		t.Fatalf("TAP names must be unique: %s", first.tap)
	}
}

func TestAllocateNetworkReusesReleasedLink(t *testing.T) {
	a := &Adapter{
		network: netip.MustParsePrefix("192.0.2.0/30"),
		used:    make(map[netip.Addr]bool),
	}
	first, err := a.allocateNetwork("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.allocateNetwork("fedcba9876543210"); err == nil {
		t.Fatal("expected address exhaustion")
	}
	a.releaseNetwork(first.guestIP)
	if _, err := a.allocateNetwork("fedcba9876543210"); err != nil {
		t.Fatalf("expected released /30 link to be reusable: %v", err)
	}
}

func TestWorkDirLockPreventsConcurrentOwner(t *testing.T) {
	workDir := t.TempDir()

	first, err := acquireWorkDirLock(workDir)
	if err != nil {
		t.Fatalf("acquire first lock: %v", err)
	}
	if second, err := acquireWorkDirLock(workDir); err == nil {
		_ = releaseWorkDirLock(second)
		t.Fatal("expected second lock acquisition to fail")
	}

	if err := releaseWorkDirLock(first); err != nil {
		t.Fatalf("release first lock: %v", err)
	}
	third, err := acquireWorkDirLock(workDir)
	if err != nil {
		t.Fatalf("acquire lock after release: %v", err)
	}
	if err := releaseWorkDirLock(third); err != nil {
		t.Fatalf("release third lock: %v", err)
	}
}

func TestCleanupStaleVMRemovesTapAndDirectory(t *testing.T) {
	workDir := t.TempDir()
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "tap-deleted")

	fakeIP := filepath.Join(binDir, "ip")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = link ] && [ \"$2\" = show ]; then exit 0; fi\n" +
		"if [ \"$1\" = link ] && [ \"$2\" = del ]; then touch \"$IP_DELETE_MARKER\"; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeIP, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("IP_DELETE_MARKER", marker)

	vmID := "aabbccddeeff0011"
	vmDir := filepath.Join(workDir, vmID)
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := firecrackerConfig{
		NetworkInterfaces: []networkInterface{{IfaceID: "eth0", HostDevName: "fcaabbccdd"}},
	}
	configBytes, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vmDir, "vm-config.json"), configBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := cleanupStaleVMs(workDir); err != nil {
		t.Fatalf("cleanup stale VMs: %v", err)
	}
	if _, err := os.Stat(vmDir); !os.IsNotExist(err) {
		t.Fatalf("stale VM directory still exists: err=%v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected TAP delete command to run: %v", err)
	}
}

func TestCleanupStaleVMRefusesActiveFirecrackerSocket(t *testing.T) {
	workDir := t.TempDir()
	vmID := "0123456789abcdef"
	vmDir := filepath.Join(workDir, vmID)
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("unix", filepath.Join(vmDir, "api.sock"))
	if err != nil {
		t.Fatalf("listen on fake Firecracker socket: %v", err)
	}
	defer listener.Close()

	if err := cleanupStaleVMs(workDir); err == nil {
		t.Fatal("expected cleanup to refuse an active API socket")
	}
	if _, err := os.Stat(vmDir); err != nil {
		t.Fatalf("active VM directory must be preserved: %v", err)
	}
}

func TestIsVMDirName(t *testing.T) {
	for _, name := range []string{"0123456789abcdef", "aabbccddeeff0011"} {
		if !isVMDirName(name) {
			t.Errorf("isVMDirName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"0123456789ABCDEf", "0123456789abcde", "0123456789abcdefg", "snapshots"} {
		if isVMDirName(name) {
			t.Errorf("isVMDirName(%q) = true, want false", name)
		}
	}
}
