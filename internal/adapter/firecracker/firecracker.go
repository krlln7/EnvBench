package firecracker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

	mu        sync.Mutex
	next      uint32
	used      map[netip.Addr]bool
	vms       map[string]*vmState
	lockFile  *os.File
	closing   bool
	creating  sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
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
	SMT       bool   `json:"smt"`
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

	// this lock prevents two processes from allocating the same subnet concurrently
	lockFile, err := acquireWorkDirLock(workDir)
	if err != nil {
		return nil, err
	}
	if err := cleanupStaleVMs(workDir); err != nil {
		_ = releaseWorkDirLock(lockFile)
		return nil, fmt.Errorf("clean stale Firecracker resources: %w", err)
	}

	return &Adapter{
		binary: binary, kernel: kernel, rootfs: rootfs,
		workDir: workDir, bootArgs: get("FIRECRACKER_BOOT_ARGS", defaultBootArgs),
		pgUser: get("FIRECRACKER_PGUSER", "postgres"),
		pgPass: get("FIRECRACKER_PGPASSWORD", "bench"),
		pgDB:   get("FIRECRACKER_PGDATABASE", "bench"), pgPort: port,
		network: network.Masked(), used: make(map[netip.Addr]bool), vms: make(map[string]*vmState),
		lockFile: lockFile,
	}, nil
}

func (a *Adapter) Name() string  { return "firecracker-postgres-microvm" }
func (a *Adapter) Class() string { return "logical-restore/own-kernel/self-hosted" }

func (a *Adapter) CreateEnv(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, error) {
	a.mu.Lock()
	if a.closing {
		a.mu.Unlock()
		return adapter.EnvHandle{}, fmt.Errorf("Firecracker adapter is closing")
	}
	a.creating.Add(1)
	a.mu.Unlock()
	defer a.creating.Done()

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
			_ = deleteTapIfPresent(context.Background(), network.tap)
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
			SMT:       false,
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

	state, err := a.startVMProcess(vmDir, network.tap, network.guestIP)
	if err != nil {
		if state != nil {
			a.retainVMForCleanup(id, state)
			keepNetwork, keepDir, keepTap = true, true, true
		}
		return adapter.EnvHandle{}, err
	}

	if err := createCtx.Err(); err != nil {
		if stopErr := stopVM(state); stopErr != nil {
			a.retainVMForCleanup(id, state)
			keepNetwork, keepDir, keepTap = true, true, true
			return adapter.EnvHandle{}, errors.Join(
				fmt.Errorf("Firecracker startup canceled: %w", err),
				fmt.Errorf("retain VM for cleanup: %w", stopErr),
			)
		}
		return adapter.EnvHandle{}, fmt.Errorf("Firecracker startup canceled: %w", err)
	}

	a.mu.Lock()
	if a.closing {
		a.mu.Unlock()
		if stopErr := stopVM(state); stopErr != nil {
			a.retainVMForCleanup(id, state)
			keepNetwork, keepDir, keepTap = true, true, true
			return adapter.EnvHandle{}, fmt.Errorf("Firecracker adapter is closing; VM retained for cleanup: %w", stopErr)
		}
		return adapter.EnvHandle{}, fmt.Errorf("Firecracker adapter is closing")
	}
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

func (a *Adapter) startVMProcess(vmDir, tap string, guestIP netip.Addr) (*vmState, error) {
	apiSocket := filepath.Join(vmDir, "api.sock")
	if active, err := unixSocketActive(apiSocket); err != nil {
		return nil, fmt.Errorf("inspect Firecracker API socket before start: %w", err)
	} else if active {
		return nil, fmt.Errorf("Firecracker API socket is already active: %s", apiSocket)
	}
	if err := os.Remove(apiSocket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale Firecracker API socket: %w", err)
	}

	logFile, err := os.OpenFile(filepath.Join(vmDir, "firecracker.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Firecracker log: %w", err)
	}
	configPath := filepath.Join(vmDir, "vm-config.json")
	cmd := exec.Command(a.binary, "--api-sock", apiSocket, "--config-file", configPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start Firecracker: %w", err)
	}

	state := &vmState{cmd: cmd, done: make(chan error, 1), logFile: logFile, dir: vmDir, tap: tap, guestIP: guestIP}
	go func() {
		state.done <- cmd.Wait()
		close(state.done)
	}()

	pidPath := filepath.Join(vmDir, "firecracker.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
		if stopErr := stopVM(state); stopErr != nil {
			return state, errors.Join(fmt.Errorf("write Firecracker PID file: %w", err), stopErr)
		}
		return nil, fmt.Errorf("write Firecracker PID file: %w", err)
	}
	select {
	case waitErr := <-state.done:
		_ = stopVM(state)
		return nil, fmt.Errorf("Firecracker exited during startup: %v; log: %s", waitErr, readLog(vmDir))
	default:
	}
	return state, nil
}

func (a *Adapter) retainVMForCleanup(id string, state *vmState) {
	a.mu.Lock()
	a.vms[id] = state
	a.mu.Unlock()
}

// RestartEnv asks the guest to perform an orderly reboot, then starts a new
// Firecracker process against the same writable rootfs clone and network.
// The disk is never recopied or reset, so PostgreSQL data survives the reboot.
func (a *Adapter) RestartEnv(ctx context.Context, h adapter.EnvHandle) error {
	a.mu.Lock()
	state := a.vms[h.ID]
	closing := a.closing
	a.mu.Unlock()
	if closing {
		return fmt.Errorf("Firecracker adapter is closing")
	}
	if state == nil {
		return fmt.Errorf("Firecracker VM %q is not registered", h.ID)
	}

	apiSocket := filepath.Join(state.dir, "api.sock")
	if err := sendCtrlAltDel(ctx, apiSocket); err != nil {
		return fmt.Errorf("request orderly guest reboot: %w", err)
	}

	select {
	case processErr, ok := <-state.done:
		if ok && processErr != nil {
			return fmt.Errorf("Firecracker exited during guest reboot: %w", processErr)
		}
	case <-time.After(30 * time.Second):
		return fmt.Errorf("guest did not shut down after SendCtrlAltDel within 30 seconds")
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := stopVM(state); err != nil {
		return fmt.Errorf("finish previous Firecracker process: %w", err)
	}

	restarted, err := a.startVMProcess(state.dir, state.tap, state.guestIP)
	if err != nil {
		if restarted != nil {
			a.mu.Lock()
			a.vms[h.ID] = restarted
			a.mu.Unlock()
		}
		return fmt.Errorf("start Firecracker with retained rootfs: %w", err)
	}
	a.mu.Lock()
	a.vms[h.ID] = restarted
	a.mu.Unlock()
	return nil
}

func sendCtrlAltDel(ctx context.Context, socket string) error {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://firecracker/actions", strings.NewReader(`{"action_type":"SendCtrlAltDel"}`))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("Firecracker actions API returned HTTP %d", response.StatusCode)
	}
	return nil
}

func (a *Adapter) DeleteEnv(_ context.Context, h adapter.EnvHandle) error {
	a.mu.Lock()
	state := a.vms[h.ID]
	a.mu.Unlock()
	if state == nil {
		return nil
	}

	stopErr := stopVM(state)
	var tapErr error
	if stopErr == nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		tapErr = deleteTapIfPresent(cleanupCtx, state.tap)
		cancel()
	}

	var removeErr error
	if stopErr == nil && tapErr == nil {
		removeErr = os.RemoveAll(state.dir)
	}
	if stopErr == nil && tapErr == nil {
		a.releaseNetwork(state.guestIP)
	}

	if stopErr == nil && tapErr == nil && removeErr == nil {
		a.mu.Lock()
		if a.vms[h.ID] == state {
			delete(a.vms, h.ID)
		}
		a.mu.Unlock()
	}

	return errors.Join(
		wrapCleanupError("stop Firecracker", stopErr),
		wrapCleanupError("delete TAP "+state.tap, tapErr),
		wrapCleanupError("remove VM directory", removeErr),
	)
}

// snapshot exports a database dump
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
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closing = true
		a.mu.Unlock()

		a.creating.Wait()

		a.mu.Lock()
		ids := make([]string, 0, len(a.vms))
		for id := range a.vms {
			ids = append(ids, id)
		}
		a.mu.Unlock()

		var cleanupErrors []error
		for _, id := range ids {
			if err := a.DeleteEnv(context.Background(), adapter.EnvHandle{ID: id}); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("cleanup VM %s: %w", id, err))
			}
		}
		if err := cleanupStaleVMs(a.workDir); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("final stale-resource cleanup: %w", err))
		}

		a.mu.Lock()
		lockFile := a.lockFile
		a.lockFile = nil
		a.mu.Unlock()
		if err := releaseWorkDirLock(lockFile); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("release work directory lock: %w", err))
		}
		a.closeErr = errors.Join(cleanupErrors...)
	})
	return a.closeErr
}

func (a *Adapter) allocateNetwork(id string) (vmNetwork, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	base := ipv4ToUint32(a.network.Addr().As4())
	blocks := uint32(1) << uint(30-a.network.Bits())
	for checked := uint32(0); checked < blocks; checked++ {
		index := (a.next + checked) % blocks
		hostIP := uint32ToIPv4(base + index*4 + 1)
		guestIP := uint32ToIPv4(base + index*4 + 2)
		if a.used[guestIP] || tapSubnetInUse(hostIP, guestIP) {
			continue
		}
		a.used[guestIP] = true
		a.next = (index + 1) % blocks
		octets := guestIP.As4()
		return vmNetwork{
			tap: "fc" + id[:8], mac: fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", octets[0], octets[1], octets[2], octets[3]),
			hostIP: hostIP, guestIP: guestIP,
		}, nil
	}
	return vmNetwork{}, fmt.Errorf("no free /30 links in %s", a.network)
}

func tapSubnetInUse(hostIP, guestIP netip.Addr) bool {
	interfaces, err := net.Interfaces()
	if err != nil {
		return true // fail closed: do not risk creating a duplicate route
	}
	for _, iface := range interfaces {
		if !strings.HasPrefix(iface.Name, "fc") || len(iface.Name) != 10 || !isHex(iface.Name[2:]) {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err == nil && (prefix.Contains(hostIP) || prefix.Contains(guestIP)) {
				return true
			}
		}
	}
	return false
}

func isHex(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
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

func deleteTapIfPresent(ctx context.Context, tap string) error {
	if strings.TrimSpace(tap) == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "ip", "link", "show", "dev", tap)
	if out, err := cmd.CombinedOutput(); err != nil {
		message := strings.ToLower(string(out))
		if strings.Contains(message, "does not exist") ||
			strings.Contains(message, "cannot find device") ||
			strings.Contains(message, "no such device") {
			return nil
		}
		return fmt.Errorf("inspect TAP %s: %w: %s", tap, err, strings.TrimSpace(string(out)))
	}
	if err := deleteTap(ctx, tap); err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "does not exist") ||
			strings.Contains(message, "cannot find device") ||
			strings.Contains(message, "no such device") {
			return nil
		}
		return err
	}
	return nil
}

func runIP(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ip", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func stopVM(state *vmState) error {
	if state == nil {
		return nil
	}

	if state.cmd != nil && state.cmd.Process != nil && !processDone(state.done) {
		_ = state.cmd.Process.Signal(os.Interrupt)
		if !waitProcess(state.done, 2*time.Second) {
			killErr := state.cmd.Process.Kill()
			if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				return fmt.Errorf("send SIGKILL to Firecracker: %w", killErr)
			}
			if !waitProcess(state.done, 5*time.Second) {
				return fmt.Errorf("timed out waiting for Firecracker to exit after SIGINT and SIGKILL")
			}
		}
	}

	if state.logFile != nil {
		if err := state.logFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			return fmt.Errorf("close Firecracker log: %w", err)
		}
	}
	return nil
}

func processDone(done <-chan error) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func waitProcess(done <-chan error, timeout time.Duration) bool {
	if done == nil {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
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

// flock is released automatically by the kernel if EnvBench is terminated.
func acquireWorkDirLock(workDir string) (*os.File, error) {
	path := filepath.Join(workDir, ".envbench.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Firecracker workdir lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("Firecracker workdir %s is already used by another EnvBench process", workDir)
		}
		return nil, fmt.Errorf("lock Firecracker workdir %s: %w", workDir, err)
	}
	return file, nil
}

func releaseWorkDirLock(file *os.File) error {
	if file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	return errors.Join(unlockErr, closeErr)
}

// cleanupStaleVMs removes only directories created by this adapter (16-hex
// VM IDs). The workdir lock guarantees that another current EnvBench process
// cannot own these resources. An active Firecracker API socket is treated as
// a hard error rather than deleting resources underneath a live VM.
func cleanupStaleVMs(workDir string) error {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return fmt.Errorf("read workdir: %w", err)
	}

	var cleanupErrors []error
	for _, entry := range entries {
		if !entry.IsDir() || !isVMDirName(entry.Name()) {
			continue
		}
		vmDir := filepath.Join(workDir, entry.Name())
		apiSocket := filepath.Join(vmDir, "api.sock")
		pidActive, pidErr := firecrackerPIDActive(filepath.Join(vmDir, "firecracker.pid"), apiSocket)
		if pidErr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("inspect Firecracker PID for %s: %w", entry.Name(), pidErr))
			continue
		}
		if pidActive {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("Firecracker process for %s is still alive; refusing to remove its resources", entry.Name()))
			continue
		}
		active, socketErr := unixSocketActive(apiSocket)
		if socketErr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("inspect %s: %w", entry.Name(), socketErr))
			continue
		}
		if active {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("Firecracker instance %s still has an active API socket; refusing to remove its resources", entry.Name()))
			continue
		}

		tap := "fc" + entry.Name()[:8]
		configData, readErr := os.ReadFile(filepath.Join(vmDir, "vm-config.json"))
		if readErr == nil {
			var config firecrackerConfig
			if jsonErr := json.Unmarshal(configData, &config); jsonErr == nil && len(config.NetworkInterfaces) > 0 {
				if configuredTap := strings.TrimSpace(config.NetworkInterfaces[0].HostDevName); configuredTap != "" {
					tap = configuredTap
				}
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("read VM config %s: %w", entry.Name(), readErr))
			continue
		}

		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		tapErr := deleteTapIfPresent(cleanupCtx, tap)
		cancel()
		if tapErr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("delete stale TAP %s: %w", tap, tapErr))
			continue
		}
		if err := os.RemoveAll(vmDir); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove stale VM directory %s: %w", entry.Name(), err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func firecrackerPIDActive(pidPath, apiSocket string) (bool, error) {
	data, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // directories from older EnvBench versions have no PID file
	}
	if err != nil {
		return false, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false, fmt.Errorf("invalid PID file %s", pidPath)
	}

	cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // process has exited; its PID may later be reused
	}
	if err != nil {
		return false, err
	}
	// Match the exact per-VM API socket argument so a reused PID cannot be
	// mistaken for this Firecracker process.
	return strings.Contains(string(cmdline), apiSocket), nil
}

func unixSocketActive(path string) (bool, error) {
	conn, err := net.DialTimeout("unix", path, 150*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return false, nil
	}
	return false, err
}

func isVMDirName(name string) bool {
	return len(name) == 16 && isHex(name)
}

func wrapCleanupError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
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

func (a *Adapter) ReuseDescription(spec adapter.EnvSpec) adapter.ReuseDescription {
	return adapter.ReuseDescription{
		Retained: []string{
			"configured Firecracker binary and kernel file",
			"base PostgreSQL rootfs image",
		},
		PerCycle: []string{
			"clone the base rootfs with cp --reflink=auto --sparse=always",
			"create a TAP interface and per-VM network/configuration",
			"start a new microVM and PostgreSQL guest",
			"restore the logical dump when state.kind=dump",
		},
		Caveats: []string{
			"rootfs cloning uses reflinks only when supported by the host filesystem; otherwise cp performs a regular copy",
			"the guest VM and writable rootfs clone are new in every cycle",
			"the cold/warm mode label is not enforced by this adapter",
		},
	}
}
