package firecracker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"envbench/internal/adapter"
)

const (
	defaultWorkDir  = "/tmp/envbench-firecracker"
	defaultCIDR     = "172.16.0.0/16"
	defaultBootArgs = "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw net.ifnames=0"
)

type Adapter struct {
	binary, kernel, rootfs string
	workDir, bootArgs      string
	pgUser, pgPass, pgDB   string
	pgPort                 int
	network                netip.Prefix

	mu   sync.Mutex
	next uint32
	used map[netip.Addr]bool
	vms  map[string]*vmState
}

type vmState struct {
	cmd     *exec.Cmd
	done    chan error
	logFile *os.File
	dir     string
	tap     string
	guestIP netip.Addr
}

type vmNetwork struct {
	tap, mac        string
	hostIP, guestIP netip.Addr
}

type firecrackerConfig struct {
	BootSource        bootSource         `json:"boot-source"`
	Drives            []drive            `json:"drives"`
	MachineConfig     machineConfig      `json:"machine-config"`
	NetworkInterfaces []networkInterface `json:"network-interfaces"`
}

type bootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type drive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

type machineConfig struct {
	VCPUCount uint32 `json:"vcpu_count"`
	MemoryMiB uint32 `json:"mem_size_mib"`
	HTEnabled bool   `json:"ht_enabled"`
}

type networkInterface struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
	GuestMAC    string `json:"guest_mac"`
}

func init() {
	adapter.Register("firecracker", func() (adapter.DatabaseAdapter, error) { return New() })
}

func New() (*Adapter, error) {
	get := func(key, fallback string) string {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
		return fallback
	}

	binary := get("FIRECRACKER_BIN", "firecracker")
	if _, err := exec.LookPath(binary); err != nil {
		return nil, fmt.Errorf("Firecracker binary %q not found: %w", binary, err)
	}
	kernel, rootfs := strings.TrimSpace(os.Getenv("FIRECRACKER_KERNEL")), strings.TrimSpace(os.Getenv("FIRECRACKER_ROOTFS"))
	if kernel == "" || rootfs == "" {
		return nil, fmt.Errorf("FIRECRACKER_KERNEL and FIRECRACKER_ROOTFS are required")
	}
	for name, path := range map[string]string{"FIRECRACKER_KERNEL": kernel, "FIRECRACKER_ROOTFS": rootfs} {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return nil, fmt.Errorf("%s must point to a file: %s", name, path)
		}
	}
	kernel, err := filepath.Abs(kernel)
	if err != nil {
		return nil, fmt.Errorf("resolve FIRECRACKER_KERNEL path: %w", err)
	}
	rootfs, err = filepath.Abs(rootfs)
	if err != nil {
		return nil, fmt.Errorf("resolve FIRECRACKER_ROOTFS path: %w", err)
	}

	cidr := get("FIRECRACKER_NETWORK_CIDR", defaultCIDR)
	network, err := netip.ParsePrefix(cidr)
	if err != nil || !network.Addr().Is4() || network.Bits() > 30 {
		return nil, fmt.Errorf("FIRECRACKER_NETWORK_CIDR must be an IPv4 network with prefix <= /30: %q", cidr)
	}
	for _, command := range []string{"ip", "cp"} {
		if _, err := exec.LookPath(command); err != nil {
			return nil, fmt.Errorf("required command %q not found: %w", command, err)
		}
	}

	workDir, err := filepath.Abs(get("FIRECRACKER_WORKDIR", defaultWorkDir))
	if err != nil {
		return nil, fmt.Errorf("resolve FIRECRACKER_WORKDIR path: %w", err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(get("FIRECRACKER_PGPORT", "5432"))
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("FIRECRACKER_PGPORT must be between 1 and 65535")
	}

	return &Adapter{
		binary: binary, kernel: kernel, rootfs: rootfs,
		workDir: workDir, bootArgs: get("FIRECRACKER_BOOT_ARGS", defaultBootArgs),
		pgUser: get("FIRECRACKER_PGUSER", "postgres"),
		pgPass: get("FIRECRACKER_PGPASSWORD", "bench"),
		pgDB:   get("FIRECRACKER_PGDATABASE", "bench"), pgPort: port,
		network: network.Masked(), used: make(map[netip.Addr]bool), vms: make(map[string]*vmState),
	}, nil
}

func (a *Adapter) Name() string  { return "firecracker-postgres-microvm" }
func (a *Adapter) Class() string { return "logical-restore/own-kernel/self-hosted" }

func (a *Adapter) CreateEnv(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, error) {
	createCtx := ctx
	cancel := func() {}
	if spec.Config.Timeout > 0 {
		createCtx, cancel = context.WithTimeout(ctx, spec.Config.Timeout)
	}
	defer cancel()

	if spec.State.ID == "" {
		return adapter.EnvHandle{}, fmt.Errorf("StateRef.ID (logical state identity) is required")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("Firecracker requires /dev/kvm: %w", err)
	}
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("no read/write access to /dev/kvm: %w", err)
	} else {
		_ = f.Close()
	}

	id, err := randomID()
	if err != nil {
		return adapter.EnvHandle{}, err
	}
	network, err := a.allocateNetwork(id)
	if err != nil {
		return adapter.EnvHandle{}, err
	}
	keepNetwork := false
	defer func() {
		if !keepNetwork {
			a.releaseNetwork(network.guestIP)
		}
	}()

	vmDir := filepath.Join(a.workDir, id)
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		return adapter.EnvHandle{}, err
	}
	keepDir := false
	defer func() {
		if !keepDir {
			_ = os.RemoveAll(vmDir)
		}
	}()

	rootfsCopy := filepath.Join(vmDir, "rootfs.ext4")
	if out, err := exec.CommandContext(createCtx, "cp", "--reflink=auto", "--sparse=always", a.rootfs, rootfsCopy).CombinedOutput(); err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("clone rootfs: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := setupTap(createCtx, network); err != nil {
		return adapter.EnvHandle{}, err
	}
	keepTap := false
	defer func() {
		if !keepTap {
			_ = deleteTap(context.Background(), network.tap)
		}
	}()

	cpuCount := spec.Config.Resources.CPU
	if cpuCount <= 0 {
		cpuCount = 2
	}
	memoryMiB := spec.Config.Resources.RAM * 1024
	if memoryMiB <= 0 {
		memoryMiB = 2048
	}
	config := firecrackerConfig{
		BootSource: bootSource{KernelImagePath: a.kernel, BootArgs: a.bootArgs},
		Drives:     []drive{{DriveID: "rootfs", PathOnHost: rootfsCopy, IsRootDevice: true}},
		MachineConfig: machineConfig{
			VCPUCount: uint32(cpuCount),
			MemoryMiB: uint32(memoryMiB),
			HTEnabled: false,
		},
		NetworkInterfaces: []networkInterface{{IfaceID: "eth0", HostDevName: network.tap, GuestMAC: network.mac}},
	}
	configPath := filepath.Join(vmDir, "vm-config.json")
	configData, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return adapter.EnvHandle{}, err
	}
	if err := os.WriteFile(configPath, configData, 0o600); err != nil {
		return adapter.EnvHandle{}, err
	}

	logFile, err := os.Create(filepath.Join(vmDir, "firecracker.log"))
	if err != nil {
		return adapter.EnvHandle{}, err
	}
	apiSocket := filepath.Join(vmDir, "api.sock")
	if len(apiSocket) >= 100 {
		_ = logFile.Close()
		return adapter.EnvHandle{}, fmt.Errorf("Firecracker API socket path too long; shorten FIRECRACKER_WORKDIR")
	}
	cmd := exec.Command(a.binary, "--api-sock", apiSocket, "--config-file", configPath)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return adapter.EnvHandle{}, fmt.Errorf("start Firecracker: %w", err)
	}
	state := &vmState{cmd: cmd, done: make(chan error, 1), logFile: logFile, dir: vmDir, tap: network.tap, guestIP: network.guestIP}
	go func() { state.done <- cmd.Wait(); close(state.done) }()

	// Catch a process that failed immediately. PostgreSQL readiness is checked
	// by the common engine; no artificial boot delay is added to time-to-ready.
	select {
	case err := <-state.done:
		_ = logFile.Close()
		return adapter.EnvHandle{}, fmt.Errorf("Firecracker exited during startup: %v; log: %s", err, readLog(vmDir))
	default:
	}

	a.mu.Lock()
	a.vms[id] = state
	a.mu.Unlock()
	keepNetwork, keepDir, keepTap = true, true, true

	dsn := url.URL{
		Scheme: "postgres", User: url.UserPassword(a.pgUser, a.pgPass),
		Host: net.JoinHostPort(network.guestIP.String(), strconv.Itoa(a.pgPort)),
		Path: "/" + a.pgDB, RawQuery: "sslmode=disable",
	}
	return adapter.EnvHandle{
		ID: id, ConnectionString: dsn.String(), Class: a.Class(), CreatedAt: time.Now(), StateRef: spec.State,
		AdapterState: map[string]string{"tap": network.tap, "guest_ip": network.guestIP.String(), "rootfs_copy": rootfsCopy},
	}, nil
}

func (a *Adapter) DeleteEnv(_ context.Context, h adapter.EnvHandle) error {
	a.mu.Lock()
	state := a.vms[h.ID]
	delete(a.vms, h.ID)
	a.mu.Unlock()
	if state == nil {
		return nil
	}
	stopErr := stopVM(state)
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tapErr := deleteTap(cleanupCtx, state.tap)
	removeErr := os.RemoveAll(state.dir)
	a.releaseNetwork(state.guestIP)
	if stopErr != nil {
		return stopErr
	}
	if tapErr != nil {
		return tapErr
	}
	return removeErr
}

// Snapshot exports a database dump for the next step of scenario S5.
func (a *Adapter) Snapshot(ctx context.Context, h adapter.EnvHandle, id string) (adapter.StateRef, error) {
	if h.ConnectionString == "" || id == "" {
		return adapter.StateRef{}, fmt.Errorf("snapshot requires a connection string and state ID")
	}
	dir := filepath.Join(a.workDir, "snapshots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return adapter.StateRef{}, err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s_%d.sql", safeName(id), time.Now().UnixNano()))
	cmd := exec.CommandContext(ctx, "pg_dump", "--no-owner", "--no-privileges", "--format=plain", "--file", path, h.ConnectionString)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(path)
		return adapter.StateRef{}, fmt.Errorf("pg_dump: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return adapter.StateRef{ID: id, Kind: "dump", Locator: path}, nil
}

func (a *Adapter) Close() error {
	a.mu.Lock()
	ids := make([]string, 0, len(a.vms))
	for id := range a.vms {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for _, id := range ids {
		if err := a.DeleteEnv(context.Background(), adapter.EnvHandle{ID: id}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) allocateNetwork(id string) (vmNetwork, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	base := ipv4ToUint32(a.network.Addr().As4())
	blocks := uint32(1) << uint(30-a.network.Bits())
	for checked := uint32(0); checked < blocks; checked++ {
		index := (a.next + checked) % blocks
		guestIP := uint32ToIPv4(base + index*4 + 2)
		if a.used[guestIP] {
			continue
		}
		a.used[guestIP] = true
		a.next = (index + 1) % blocks
		octets := guestIP.As4()
		return vmNetwork{
			tap: "fc" + id[:8], mac: fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", octets[0], octets[1], octets[2], octets[3]),
			hostIP: uint32ToIPv4(base + index*4 + 1), guestIP: guestIP,
		}, nil
	}
	return vmNetwork{}, fmt.Errorf("no free /30 links in %s", a.network)
}

func (a *Adapter) releaseNetwork(ip netip.Addr) {
	a.mu.Lock()
	delete(a.used, ip)
	a.mu.Unlock()
}

func setupTap(ctx context.Context, n vmNetwork) error {
	args := []string{"tuntap", "add", "dev", n.tap, "mode", "tap", "user", strconv.Itoa(os.Getuid()), "group", strconv.Itoa(os.Getgid())}
	if err := runIP(ctx, args...); err != nil {
		return fmt.Errorf("create TAP %s (CAP_NET_ADMIN/root required): %w", n.tap, err)
	}
	if err := runIP(ctx, "addr", "add", n.hostIP.String()+"/30", "dev", n.tap); err != nil {
		_ = deleteTap(context.Background(), n.tap)
		return err
	}
	if err := runIP(ctx, "link", "set", "dev", n.tap, "up"); err != nil {
		_ = deleteTap(context.Background(), n.tap)
		return err
	}
	return nil
}

func deleteTap(ctx context.Context, tap string) error {
	return runIP(ctx, "link", "del", "dev", tap)
}

func runIP(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ip", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func stopVM(state *vmState) error {
	if state.cmd != nil && state.cmd.Process != nil {
		select {
		case <-state.done:
		default:
			_ = state.cmd.Process.Signal(os.Interrupt)
			select {
			case <-state.done:
			case <-time.After(500 * time.Millisecond):
				_ = state.cmd.Process.Kill()
				select {
				case <-state.done:
				case <-time.After(2 * time.Second):
					return fmt.Errorf("timed out waiting for Firecracker to exit")
				}
			}
		}
	}
	return state.logFile.Close()
}

func readLog(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "firecracker.log"))
	if err != nil {
		return "<log unavailable>"
	}
	if len(b) > 8192 {
		b = b[len(b)-8192:]
	}
	return strings.TrimSpace(string(b))
}

func randomID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func safeName(s string) string {
	var out strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			out.WriteRune(r)
		} else {
			out.WriteByte('_')
		}
	}
	if out.Len() == 0 {
		return "snapshot"
	}
	return out.String()
}

func ipv4ToUint32(ip [4]byte) uint32 {
	return uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
}

func uint32ToIPv4(value uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
}
