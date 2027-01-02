//go:build linux

// internal/agent/firecracker_driver.go
package agent

import (
	"context"
	"errors"
	"fmt"
	gonet "net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"github.com/firecracker-microvm/firecracker-go-sdk/client/models"
	fcclientops "github.com/firecracker-microvm/firecracker-go-sdk/client/operations"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1alpha1 "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
	"github.com/syscode-labs/imp/internal/agent/probe"
	"github.com/syscode-labs/imp/internal/agent/rootfs"
	agentvsock "github.com/syscode-labs/imp/internal/agent/vsock"
	pb "github.com/syscode-labs/imp/internal/proto/guest"
	"github.com/syscode-labs/imp/internal/tracing"
)

// shuttingDownTimeout is how long Stop waits for a graceful ACPI shutdown
// before force-killing the VMM. Declared as var (not const) so tests can override it.
var shuttingDownTimeout = 5 * time.Second

// metricsInterval controls how often guest metrics are polled via VSOCK.
// Declared as var (not const) so tests can override it.
var metricsInterval = 30 * time.Second

// fcProc holds the runtime state of a running Firecracker microVM process.
type fcProc struct {
	uid         types.UID
	machine     *firecracker.Machine
	rootfsPath  string
	pid         int64
	socket      string
	vsockPath   string               // path to the VSOCK Unix socket proxy; empty when guest agent is disabled
	netInfo     *network.NetworkInfo // nil when NetworkRef is absent
	probeCancel context.CancelFunc   // non-nil when probe goroutine is running
}

type rootfsBuilder interface {
	BuildVM(ctx context.Context, uid, image string, layers []string, restore bool, opts ...rootfs.BuildOption) (string, error)
	RemoveVM(uid string) error
}

// FirecrackerDriver is a VMDriver that launches real Firecracker microVMs.
// It is safe for concurrent use.
type FirecrackerDriver struct {
	// BinPath is the path to the firecracker binary.
	BinPath string
	// SocketDir is the directory where per-VM Unix sockets are created.
	SocketDir string
	// KernelPath is the path to the uncompressed ELF kernel image.
	KernelPath string
	// KernelArgs is the kernel command-line string.
	KernelArgs string
	// Cache builds and caches ext4 rootfs images from OCI images.
	Cache rootfsBuilder
	// Client is the controller-runtime Kubernetes client.
	Client ctrlclient.Client
	// Net manages host-level networking (bridge, TAP, NAT).
	// May be nil for VMs that do not reference an ImpNetwork.
	Net network.HostNetManager
	// Alloc tracks node-local IP use for NAT rule cleanup.
	Alloc *network.Allocator
	// Claims coordinates IP allocation across nodes with Kubernetes Lease objects.
	Claims *network.LeaseAllocator
	// GuestAgentPath is the host path to the guest-agent binary for injection.
	// Defaults to rootfs.GuestAgentContainerPath when empty.
	GuestAgentPath string
	// Metrics collects Prometheus gauges for guest CPU/mem/disk.
	// When nil, guest metrics polling is skipped.
	Metrics *VMMetricsCollector
	// NodeName is the Kubernetes node name, used as a Prometheus label in guest metrics.
	NodeName string

	// mu guards procs. Must be held for any read or write of the procs map.
	mu    sync.Mutex
	procs map[string]*fcProc // keyed by vmKey(vm)
}

// compile-time interface check.
var _ VMDriver = (*FirecrackerDriver)(nil)

// NewFirecrackerDriver constructs a FirecrackerDriver from environment variables:
//   - FC_BIN         — path to firecracker binary (falls back to exec.LookPath)
//   - FC_SOCK_DIR    — socket directory (default: /run/imp/sockets)
//   - FC_KERNEL      — required: path to the kernel image
//   - FC_KERNEL_ARGS — kernel args (default: console=ttyS0 reboot=k panic=1 pci=off)
//   - IMP_IMAGE_CACHE — rootfs cache dir (default: /var/lib/imp/images)
func NewFirecrackerDriver(client ctrlclient.Client) (*FirecrackerDriver, error) {
	binPath := os.Getenv("FC_BIN")
	if binPath == "" {
		found, err := exec.LookPath("firecracker")
		if err != nil {
			return nil, fmt.Errorf("firecracker binary not found (set FC_BIN or install firecracker): %w", err)
		}
		binPath = found
	}

	socketDir := os.Getenv("FC_SOCK_DIR")
	if socketDir == "" {
		socketDir = "/run/imp/sockets"
	}

	kernelPath := os.Getenv("FC_KERNEL")
	if kernelPath == "" {
		return nil, fmt.Errorf("FC_KERNEL env var is required")
	}

	kernelArgs := os.Getenv("FC_KERNEL_ARGS")
	if kernelArgs == "" {
		kernelArgs = "console=ttyS0 reboot=k panic=1 pci=off"
	}

	cacheDir := os.Getenv("IMP_IMAGE_CACHE")
	if cacheDir == "" {
		cacheDir = "/var/lib/imp/images"
	}

	return &FirecrackerDriver{
		BinPath:    binPath,
		SocketDir:  socketDir,
		KernelPath: kernelPath,
		KernelArgs: kernelArgs,
		Cache:      &rootfs.Builder{CacheDir: cacheDir},
		Client:     client,
		Alloc:      network.NewAllocator(),
		Claims:     network.NewLeaseAllocator(client),
		procs:      make(map[string]*fcProc),
	}, nil
}

// Start implements VMDriver. Fetches the ImpVMClass for compute specs, builds
// an ext4 rootfs from the OCI image, sets up networking if NetworkRef is set,
// then boots a Firecracker microVM. Returns the VMM process PID.
func (d *FirecrackerDriver) Start(ctx context.Context, vm *impdevv1alpha1.ImpVM) (int64, error) {
	if vm.Spec.ClassRef == nil {
		return 0, fmt.Errorf("vm %s/%s has no classRef", vm.Namespace, vm.Name)
	}

	// Check restore inputs before allocating networking, rebuilding a drive or
	// removing a previous socket. A stateful request cannot become a cold boot.
	var boot firecracker.Config
	if err := d.applySnapshotBoot(ctx, vm, &boot); err != nil {
		return 0, fmt.Errorf("prepare snapshot boot: %w", err)
	}

	// 1. Fetch compute class.
	var class impdevv1alpha1.ImpVMClass
	if err := d.Client.Get(ctx, ctrlclient.ObjectKey{Name: vm.Spec.ClassRef.Name}, &class); err != nil {
		return 0, fmt.Errorf("get class %q: %w", vm.Spec.ClassRef.Name, err)
	}

	gaEnabled := d.guestAgentEnabled(vm, &class)

	// 2. Select the private writable root disk for this VM UID.
	buildOpts := d.rootfsBuildOptions(vm, &class, gaEnabled)
	var rootfsPath string
	{
		rCtx, rSpan := otel.Tracer("imp.agent").Start(ctx, "agent.impvm.rootfs_build",
			trace.WithAttributes(
				attribute.String("vm.name", vm.Name),
				attribute.String("vm.image", vm.Spec.Image),
			),
		)
		var buildErr error
		rootfsPath, buildErr = d.buildRootfs(rCtx, vm, buildOpts...)
		tracing.RecordError(rSpan, buildErr)
		rSpan.End()
		if buildErr != nil {
			return 0, fmt.Errorf("build rootfs for %s: %w", vm.Spec.Image, buildErr)
		}
	}

	// 3. Set up networking: an ImpNetwork (isolated) takes precedence, otherwise
	// an Authorized LAN/VLAN attachment is provisioned when one exists.
	var netInfo *network.NetworkInfo
	networkStarted := false
	if vm.Spec.NetworkRef != nil && d.Net != nil {
		ni, err := d.setupNetwork(ctx, vm)
		if err != nil {
			return 0, fmt.Errorf("setup network: %w", err)
		}
		netInfo = ni
		defer func() {
			if !networkStarted {
				d.releaseNetworkIP(ctx, vm, netInfo)
				if err := d.Net.TeardownVM(ctx, netInfo.TAPName); err != nil {
					logf.FromContext(ctx).Error(err, "TeardownVM failed", "tap", netInfo.TAPName)
				}
			}
		}()
	} else if vm.Spec.NetworkRef == nil && d.Net != nil {
		ni, err := d.setupLANAttachment(ctx, vm)
		if err != nil {
			return 0, fmt.Errorf("setup lan attachment: %w", err)
		}
		netInfo = ni
		defer func() {
			if !networkStarted && netInfo != nil {
				if err := d.Net.TeardownVM(ctx, netInfo.TAPName); err != nil {
					logf.FromContext(ctx).Error(err, "TeardownVM failed", "tap", netInfo.TAPName)
				}
			}
		}()
	}

	// 4. Ensure socket directory exists.
	if err := os.MkdirAll(d.SocketDir, 0o750); err != nil {
		return 0, fmt.Errorf("socket dir: %w", err)
	}
	sockPath := d.socketPath(vm)
	vsockPath := vsockPathFromSocket(sockPath)
	// Best-effort cleanup in case a previous VM instance left stale sockets.
	cleanupSocketFiles(sockPath, vsockPath)

	// 5. Build Firecracker config.
	cfg := d.buildConfig(&class, rootfsPath, sockPath, netInfo, gaEnabled)

	cfg.Snapshot = boot.Snapshot

	if vm.Status.SuspendSnapshotPath != "" || vm.Spec.SnapshotRef != "" {
		if err := checkSnapshotDisk(cfg.Snapshot.SnapshotPath, rootfsPath); err != nil {
			return 0, err
		}
	}

	// 6. Build the VMM command. The reconcile context ends when Start returns,
	// but the VMM must live until Stop explicitly terminates it.
	vmmCtx := context.WithoutCancel(ctx)
	cmd := exec.CommandContext(vmmCtx, d.BinPath, "--api-sock", sockPath) //nolint:gosec // G204: BinPath validated in NewFirecrackerDriver

	// Redirect the Firecracker process stdout to a serial log file so that
	// the guest ttyS0 console (console=ttyS0 kernel arg) is persisted on disk.
	serialLogPath := filepath.Join(d.SocketDir, vm.Namespace+"-"+vm.Name+".serial.log")
	serialLogFile, err := os.OpenFile(serialLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640) //nolint:gosec // G304: path is derived from Kubernetes metadata names
	if err != nil {
		return 0, fmt.Errorf("open serial log %s: %w", serialLogPath, err)
	}
	cmd.Stdout = serialLogFile
	defer serialLogFile.Close() //nolint:errcheck // child inherits fd; parent closing its copy is safe

	// 7. Create and start the machine.
	m, err := newFirecrackerMachine(vmmCtx, cfg, cmd)
	if err != nil {
		return 0, fmt.Errorf("create machine: %w", err)
	}
	{
		lCtx, lSpan := otel.Tracer("imp.agent").Start(vmmCtx, "agent.impvm.firecracker_launch",
			trace.WithAttributes(
				attribute.String("vm.name", vm.Name),
				attribute.String("vm.namespace", vm.Namespace),
			),
		)
		startErr := m.Start(lCtx)
		tracing.RecordError(lSpan, startErr)
		lSpan.End()
		if startErr != nil {
			_ = m.StopVMM() //nolint:errcheck
			cleanupSocketFiles(sockPath, vsockPath)
			return 0, fmt.Errorf("start machine: %w", startErr)
		}
	}

	pid, err := m.PID()
	if err != nil {
		_ = m.StopVMM() //nolint:errcheck
		cleanupSocketFiles(sockPath, vsockPath)
		return 0, fmt.Errorf("get pid: %w", err)
	}

	proc := &fcProc{uid: vm.UID, machine: m, rootfsPath: rootfsPath, pid: int64(pid), socket: sockPath, netInfo: netInfo}

	// Capture goroutine args before launch to avoid data race on vm.
	var probeCtx context.Context
	var probes *impdevv1alpha1.ProbeSpec
	var vmNamespace, vmName, className string
	if gaEnabled {
		proc.vsockPath = vsockPath
		probes = vm.Spec.Probes // may be nil — runProbes handles nil probes
		vmNamespace = vm.Namespace
		vmName = vm.Name
		className = vm.Spec.ClassRef.Name // safe: checked non-nil at top of Start
		var probeCancel context.CancelFunc
		probeCtx, probeCancel = context.WithCancel(context.Background())
		proc.probeCancel = probeCancel
	}

	// Insert into map before launching the goroutine so Stop() can always find
	// and cancel the probe context, even if called concurrently with Start().
	d.mu.Lock()
	d.procs[vmKey(vm)] = proc
	d.mu.Unlock()
	networkStarted = true

	if probeCtx != nil {
		go d.runProbes(probeCtx, probes, vsockPath, vmNamespace, vmName, className)
	}

	return int64(pid), nil
}

func (d *FirecrackerDriver) rootfsBuildOptions(
	vm *impdevv1alpha1.ImpVM,
	class *impdevv1alpha1.ImpVMClass,
	gaEnabled bool,
) []rootfs.BuildOption {
	buildOpts := []rootfs.BuildOption{rootfs.WithDiskSizeGiB(class.Spec.DiskGiB)}
	if gaEnabled {
		_, runnerPoolVM := vm.Labels[impdevv1alpha1.LabelRunnerPool]
		if runnerPoolVM || vm.Spec.RunnerConfigSecret != "" {
			buildOpts = append(buildOpts, rootfs.WithRunnerGuestAgent(d.guestAgentPath()))
		} else {
			buildOpts = append(buildOpts, rootfs.WithGuestAgent(d.guestAgentPath()))
		}
	}
	if env := resolveVMEnv(vm.Spec.Env); len(env) > 0 {
		buildOpts = append(buildOpts, rootfs.WithEnv(env))
	}
	return buildOpts
}

func resolveVMEnv(vars []corev1.EnvVar) map[string]string {
	if len(vars) == 0 {
		return nil
	}
	env := make(map[string]string, len(vars))
	for _, v := range vars {
		// JIT payloads are one-time guest Exec data. Never bake them into rootfs.
		if v.Name == "" || v.ValueFrom != nil || v.Name == "IMP_GITHUB_JITCONFIG" {
			continue
		}
		env[v.Name] = v.Value
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

func (d *FirecrackerDriver) buildRootfs(
	ctx context.Context, vm *impdevv1alpha1.ImpVM, opts ...rootfs.BuildOption,
) (string, error) {
	extraLayers := make([]string, 0, 2)
	if vm.Spec.RunnerLayer != "" {
		extraLayers = append(extraLayers, vm.Spec.RunnerLayer)
	}
	if vm.Spec.CiliumLayer != "" {
		extraLayers = append(extraLayers, vm.Spec.CiliumLayer)
	}
	if vm.UID == "" {
		return "", fmt.Errorf("writable disk requires a VM UID")
	}
	restore := vm.Status.SuspendSnapshotPath != "" || vm.Spec.SnapshotRef != ""
	return d.Cache.BuildVM(ctx, string(vm.UID), vm.Spec.Image, extraLayers, restore, opts...)
}

// Stop implements VMDriver. Sends a graceful ACPI shutdown signal, waits up to
// shuttingDownTimeout, then force-terminates the Firecracker process and cleans up
// the Unix socket. Safe to call on a VM that was never started or already stopped.
func (d *FirecrackerDriver) Stop(ctx context.Context, vm *impdevv1alpha1.ImpVM) error {
	if err := d.stopProcess(ctx, vm); err != nil {
		return err
	}
	if vm.Status.Phase != impdevv1alpha1.VMPhaseTerminating || d.Cache == nil {
		return nil
	}
	if pid := vm.Status.RuntimePID; pid > 0 && d.IsAlive(pid) {
		return fmt.Errorf("waiting for VM process %d to exit before disk cleanup", pid)
	}
	return d.Cache.RemoveVM(string(vm.UID))
}

func (d *FirecrackerDriver) stopProcess(ctx context.Context, vm *impdevv1alpha1.ImpVM) error {
	key := vmKey(vm)

	d.mu.Lock()
	proc, ok := d.procs[key]
	d.mu.Unlock()

	// A suspended VM has no live process. Its lease outlives the TAP and
	// must still be released on deletion, including after a runtime restart.
	if !ok && vm.Status.Phase == impdevv1alpha1.VMPhaseTerminating &&
		vm.Spec.NetworkRef != nil && vm.Status.IP != "" && d.Claims != nil {
		netKey := vm.Namespace + "/" + vm.Spec.NetworkRef.Name
		err := d.claimsFor(vm).Release(ctx, netKey, vm.Status.IP, key)
		if err != nil && !errors.Is(err, network.ErrClaimOwner) {
			return err
		}
	}
	if !ok {
		return nil // already stopped or never started
	}

	if proc.uid != "" && proc.uid != vm.UID {
		return fmt.Errorf("refusing to stop another VM generation")
	}
	if proc.probeCancel != nil {
		proc.probeCancel()
	}

	if proc.machine != nil {
		// Attempt graceful ACPI shutdown with a timeout.
		shutdownCtx, cancel := context.WithTimeout(ctx, shuttingDownTimeout)
		defer cancel()
		_ = proc.machine.Shutdown(shutdownCtx) //nolint:errcheck // best-effort graceful stop

		// Force-kill the VMM process regardless of shutdown result.
		_ = proc.machine.StopVMM() //nolint:errcheck // best-effort force stop
	}

	cleanupSocketFiles(proc.socket, proc.vsockPath)

	// Tear down networking if this VM had a network attached.
	// NOTE: NAT rules are not torn down in Phase 1 (they are shared across VMs).
	if proc.netInfo != nil {
		if d.Net != nil {
			if err := d.Net.TeardownVM(ctx, proc.netInfo.TAPName); err != nil {
				logf.FromContext(ctx).Error(err, "TeardownVM failed", "tap", proc.netInfo.TAPName)
			}
		}
		if proc.netInfo.IsLAN {
			d.teardownLANAttachment(ctx, proc.netInfo)
		} else {
			wasLast := d.releaseNetworkIP(ctx, vm, proc.netInfo)
			if wasLast && proc.netInfo.NATEnabled && d.Net != nil {
				if err := d.Net.RemoveNAT(ctx, proc.netInfo.Subnet, proc.netInfo.EgressInterface); err != nil {
					logf.FromContext(ctx).Error(err, "RemoveNAT failed", "subnet", proc.netInfo.Subnet)
				}
			}
			if wasLast && len(proc.netInfo.DenyCIDRs) > 0 && d.Net != nil {
				if err := d.Net.RemoveEgressDeny(ctx, proc.netInfo.Subnet); err != nil {
					logf.FromContext(ctx).Error(err, "RemoveEgressDeny failed", "subnet", proc.netInfo.Subnet)
				}
			}
		}
	}

	d.mu.Lock()
	delete(d.procs, key)
	d.mu.Unlock()

	return nil
}

// Inspect implements VMDriver. Uses kill(pid,0) to check if the Firecracker
// process is still alive. Returns Running=false for VMs not launched by this driver.
// IP is populated from NetworkInfo when the VM was started with a NetworkRef.
func (d *FirecrackerDriver) Inspect(_ context.Context, vm *impdevv1alpha1.ImpVM) (VMState, error) {
	key := vmKey(vm)

	d.mu.Lock()
	proc, ok := d.procs[key]
	d.mu.Unlock()

	if !ok {
		return VMState{Running: false}, nil
	}

	// kill(pid, 0) — succeeds if process exists; returns ESRCH if not found.
	p, err := os.FindProcess(int(proc.pid))
	if err != nil {
		// Process not found (Unix: never happens; Windows: possible).
		d.mu.Lock()
		delete(d.procs, key)
		d.mu.Unlock()
		return VMState{Running: false}, nil
	}
	if err := p.Signal(syscall.Signal(0)); err != nil {
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
			// Process no longer exists — clean up.
			d.mu.Lock()
			delete(d.procs, key)
			d.mu.Unlock()
			return VMState{Running: false}, nil
		}
		return VMState{}, fmt.Errorf("inspect %s: %w", key, err)
	}

	ip := ""
	if proc.netInfo != nil {
		ip = proc.netInfo.IP
	}
	return VMState{Running: true, PID: proc.pid, IP: ip}, nil
}

// socketPath returns the Unix socket path for the given VM.
func (d *FirecrackerDriver) socketPath(vm *impdevv1alpha1.ImpVM) string {
	return filepath.Join(d.SocketDir, vm.Namespace+"-"+vm.Name+".sock")
}

// VSOCKPath returns the path of the VM's VSOCK unix socket proxy. It is the
// dial target for the guest agent (used by probes and the runner launcher).
func (d *FirecrackerDriver) VSOCKPath(vm *impdevv1alpha1.ImpVM) string {
	return vsockPathFromSocket(d.socketPath(vm))
}

// buildConfig constructs a firecracker.Config for the given VM class and rootfs.
func (d *FirecrackerDriver) buildConfig(
	class *impdevv1alpha1.ImpVMClass,
	rootfsPath, socketPath string,
	netInfo *network.NetworkInfo,
	gaEnabled bool,
) firecracker.Config {
	kernelArgs := d.KernelArgs
	if netInfo != nil && !netInfo.DHCP {
		kernelArgs += " ip=" + staticNetworkBootParam(netInfo)
	}
	if gaEnabled {
		kernelArgs += " init=/.imp/init"
	}
	cfg := firecracker.Config{
		SocketPath:      socketPath,
		KernelImagePath: d.KernelPath,
		KernelArgs:      kernelArgs,
		Drives: []models.Drive{
			{
				DriveID:      firecracker.String("rootfs"),
				PathOnHost:   firecracker.String(rootfsPath),
				IsRootDevice: firecracker.Bool(true),
				IsReadOnly:   firecracker.Bool(false),
			},
		},
		MachineCfg: models.MachineConfiguration{
			VcpuCount:  firecracker.Int64(int64(class.Spec.VCPU)),
			MemSizeMib: firecracker.Int64(int64(class.Spec.MemoryMiB)),
		},
	}
	if netInfo != nil {
		nic := firecracker.NetworkInterfaces{{
			StaticConfiguration: &firecracker.StaticNetworkConfiguration{
				MacAddress:  netInfo.MACAddr,
				HostDevName: netInfo.TAPName,
			},
		}}
		// LAN attachments with DHCP get no static IP configuration; the guest
		// configures itself from the physical network.
		cfg.NetworkInterfaces = nic
	}
	if gaEnabled {
		vsockPath := vsockPathFromSocket(socketPath)
		cfg.VsockDevices = []firecracker.VsockDevice{{
			ID:   "vsock0",
			Path: vsockPath,
			CID:  3, // guest CID; host always uses CID 2
		}}
	}
	return cfg
}

// staticNetworkBootParam returns Linux's ten-field ip= value. Nameservers are
// fields 8 and 9; retain the empty optional secondary field when only a
// primary resolver is configured.
func staticNetworkBootParam(info *network.NetworkInfo) string {
	mask := gonet.CIDRMask(info.PrefixLen, 32)
	netmask := fmt.Sprintf("%d.%d.%d.%d", mask[0], mask[1], mask[2], mask[3])
	var dns [2]string
	copy(dns[:], info.DNS)
	return strings.Join([]string{
		info.IP, "", info.Gateway, netmask, "", "", "off", dns[0], dns[1], "",
	}, ":")
}

func vsockPathFromSocket(socketPath string) string {
	return strings.TrimSuffix(socketPath, ".sock") + ".vsock"
}

func cleanupSocketFiles(paths ...string) {
	for _, p := range paths {
		if p == "" {
			continue
		}
		_ = os.Remove(p) //nolint:errcheck // best-effort cleanup
	}
}

// RefreshSandboxEgress reads current policy directly from the API. The RPC
// supplies VM identity, never a source subnet or a replacement firewall.
func (d *FirecrackerDriver) RefreshSandboxEgress(ctx context.Context, vm *impdevv1alpha1.ImpVM) error {
	d.mu.Lock()
	proc := d.procs[vmKey(vm)]
	d.mu.Unlock()
	if proc == nil || proc.uid != vm.UID || vm.UID == "" || proc.pid <= 0 || proc.pid != vm.Status.RuntimePID ||
		vm.Status.Phase != impdevv1alpha1.VMPhaseRunning || vm.Spec.NodeName != d.NodeName {
		return errors.New("sandbox egress: no matching running VM")
	}
	info := proc.netInfo
	if info == nil || info.SandboxUID == "" || info.NetworkUID == "" || info.IP != vm.Status.IP ||
		len(info.DenyCIDRs) == 0 || info.NetworkKey != vm.Namespace+"/"+vm.Name+"-net" {
		return errors.New("sandbox egress: missing launch network identity or baseline")
	}
	var n impdevv1alpha1.ImpNetwork
	key := ctrlclient.ObjectKey{Namespace: vm.Namespace, Name: vm.Name + "-net"}
	if err := d.Client.Get(ctx, key, &n); err != nil {
		return fmt.Errorf("get running sandbox network: %w", err)
	}
	if string(n.UID) != info.NetworkUID || n.Spec.Subnet != info.Subnet || string(sandboxNetworkOwner(vm, &n)) != info.SandboxUID {
		return errors.New("sandbox egress: launch network changed")
	}
	// Even the launch list needs a live check. A rule can disappear
	// without a policy change. The additive path keeps earlier drops.
	if n.Spec.Firewall == nil || len(n.Spec.Firewall.DenyCIDRs) == 0 {
		return nil
	}
	for _, target := range n.Spec.Firewall.DenyCIDRs {
		p, err := netip.ParsePrefix(target)
		if err != nil || !p.Addr().Is4() || p.Masked().String() != target {
			return fmt.Errorf("invalid sandbox destination %q", target)
		}
	}
	return d.Net.AddEgressDeny(ctx, info.Subnet, n.Spec.Firewall.DenyCIDRs)
}

// setupNetwork fetches the ImpNetwork, allocates an IP, creates the bridge+TAP,
// and optionally installs NAT rules. Returns the NetworkInfo for this VM.
func (d *FirecrackerDriver) setupNetwork(ctx context.Context, vm *impdevv1alpha1.ImpVM) (*network.NetworkInfo, error) {
	var impNet impdevv1alpha1.ImpNetwork
	if err := d.Client.Get(ctx, ctrlclient.ObjectKey{
		Namespace: vm.Namespace,
		Name:      vm.Spec.NetworkRef.Name,
	}, &impNet); err != nil {
		return nil, fmt.Errorf("get network %q: %w", vm.Spec.NetworkRef.Name, err)
	}

	netKey := impNet.Namespace + "/" + impNet.Name
	vKey := vmKey(vm)
	bridgeName := network.BridgeName(netKey)
	tapName := network.TAPName(vKey)
	macAddr := network.MACAddr(vKey)

	allocSubnet, err := resolveAllocationSubnet(ctx, d.Client, &impNet, vm.Spec.NetworkGroup)
	if err != nil {
		return nil, fmt.Errorf("resolve allocation subnet: %w", err)
	}

	_, cidr, err := gonet.ParseCIDR(allocSubnet)
	if err != nil {
		return nil, fmt.Errorf("parse subnet %q: %w", allocSubnet, err)
	}
	prefixLen, _ := cidr.Mask.Size()

	gateway := impNet.Spec.Gateway
	if gateway == "" {
		gw := make(gonet.IP, 4)
		copy(gw, cidr.IP.To4())
		gw[3]++
		gateway = gw.String()
	}

	if d.Claims == nil {
		return nil, fmt.Errorf("lease allocator is not configured")
	}

	// Claim the VM IP before creating host networking so separate nodes cannot
	// configure the same address concurrently.
	claims := d.claimsFor(vm)
	var ip string
	if vm.Status.Phase == impdevv1alpha1.VMPhaseResuming || vm.Status.SuspendSnapshotPath != "" {
		ip = vm.Status.IP
		err = claims.Claim(ctx, netKey, allocSubnet, gateway, vKey, ip)
	} else {
		ip, err = claims.Allocate(ctx, netKey, allocSubnet, gateway, vKey)
	}
	if err != nil {
		return nil, fmt.Errorf("claim IP: %w", err)
	}
	if d.Alloc != nil {
		d.Alloc.Reserve(netKey, ip)
	}

	// Ensure bridge exists with gateway IP.
	if err := d.Net.EnsureNetwork(ctx, bridgeName, gateway, prefixLen); err != nil {
		d.releaseNetworkIP(ctx, vm, &network.NetworkInfo{NetworkKey: netKey, IP: ip, ClaimHolder: vKey})
		return nil, fmt.Errorf("ensure bridge: %w", err)
	}

	// Create TAP and attach to bridge.
	if err := d.Net.SetupVM(ctx, tapName, bridgeName, macAddr); err != nil {
		d.releaseNetworkIP(ctx, vm, &network.NetworkInfo{NetworkKey: netKey, IP: ip, ClaimHolder: vKey})
		return nil, fmt.Errorf("setup tap: %w", err)
	}

	// Install NAT if requested (best-effort — don't block VM start on NAT failure).
	if impNet.Spec.NAT.Enabled {
		if natErr := d.Net.EnsureNAT(ctx, allocSubnet, impNet.Spec.NAT.EgressInterface); natErr != nil {
			logf.FromContext(ctx).Error(natErr, "EnsureNAT failed — VM will start without NAT")
		}
	}

	// Install host-enforced egress denies when the network declares a firewall.
	// Unlike NAT this is fail-closed: a sandbox network that cannot enforce its
	// deny list must not boot with unrestricted egress.
	denyCIDRs := []string{}
	if impNet.Spec.Firewall != nil {
		denyCIDRs = impNet.Spec.Firewall.DenyCIDRs
	}
	if len(denyCIDRs) > 0 {
		if err := d.Net.EnsureEgressDeny(ctx, allocSubnet, denyCIDRs); err != nil {
			d.releaseNetworkIP(ctx, vm, &network.NetworkInfo{NetworkKey: netKey, IP: ip, ClaimHolder: vKey})
			_ = d.Net.TeardownVM(ctx, tapName)
			return nil, fmt.Errorf("ensure egress deny policy: %w", err)
		}
	}

	return &network.NetworkInfo{
		TAPName:         tapName,
		BridgeName:      bridgeName,
		MACAddr:         macAddr,
		IP:              ip,
		PrefixLen:       prefixLen,
		Gateway:         gateway,
		DNS:             impNet.Spec.DNS,
		Subnet:          allocSubnet,
		NetworkKey:      netKey,
		NetworkUID:      string(impNet.UID),
		SandboxUID:      string(sandboxNetworkOwner(vm, &impNet)),
		ClaimHolder:     vKey,
		NATEnabled:      impNet.Spec.NAT.Enabled,
		EgressInterface: impNet.Spec.NAT.EgressInterface,
		DenyCIDRs:       denyCIDRs,
	}, nil
}

func (d *FirecrackerDriver) claimsFor(vm *impdevv1alpha1.ImpVM) *network.LeaseAllocator {
	if vm.UID == "" {
		return d.Claims
	}
	return d.Claims.WithOwner(metav1.OwnerReference{
		APIVersion: impdevv1alpha1.GroupVersion.String(), Kind: "ImpVM", Name: vm.Name, UID: vm.UID,
	})
}

// Keep the cluster claim while the VM sleeps or retries a failed restore.
// The node-local counter tracks active TAPs only and is always released.
func (d *FirecrackerDriver) releaseNetworkIP(ctx context.Context, vm *impdevv1alpha1.ImpVM, info *network.NetworkInfo) bool {
	keep := vm.Status.Phase == impdevv1alpha1.VMPhaseSuspending ||
		vm.Status.Phase == impdevv1alpha1.VMPhaseResuming ||
		(vm.Status.SuspendSnapshotPath != "" && vm.Status.Phase != impdevv1alpha1.VMPhaseTerminating)
	if !keep && d.Claims != nil && info.ClaimHolder != "" {
		if err := d.claimsFor(vm).Release(ctx, info.NetworkKey, info.IP, info.ClaimHolder); err != nil {
			logf.FromContext(ctx).Error(err, "Release IP claim failed", "ip", info.IP)
		}
	}
	if d.Alloc != nil {
		return d.Alloc.Release(info.NetworkKey, info.IP)
	}
	return false
}

// guestAgentEnabled returns true when the guest agent should be injected for this VM.
func (d *FirecrackerDriver) guestAgentEnabled(vm *impdevv1alpha1.ImpVM, class *impdevv1alpha1.ImpVMClass) bool {
	return ResolveGuestAgentEnabled(vm, class)
}

// setupLANAttachment provisions host networking for an Authorized LAN/VLAN
// attachment referencing vm. Returns (nil, nil) when no authorized attachment
// exists so the VM boots networkless as before. Attached VMs get a TAP on the
// definition's bridge but no Imp IPAM, gateway, DNS injection, NAT, or VTEP.
func (d *FirecrackerDriver) setupLANAttachment(ctx context.Context, vm *impdevv1alpha1.ImpVM) (*network.NetworkInfo, error) {
	att := authorizedAttachmentForVM(ctx, d.Client, vm)
	if att == nil {
		return nil, nil
	}
	attKey := att.Namespace + "/" + att.Name

	def := resolveLANDefinition(ctx, d.Client, att.Spec.AttachmentRef)
	if def == nil {
		return nil, fmt.Errorf("attachment %s references missing definition %q in ClusterImpConfig", attKey, att.Spec.AttachmentRef)
	}
	binding, ok := resolveNodeLANBinding(ctx, d.Client, d.NodeName, def.Name)
	if !ok {
		return nil, fmt.Errorf("node profile for %s has no LAN binding for definition %q", d.NodeName, def.Name)
	}
	if _, isLan := d.Net.(network.LANAttacher); !isLan {
		return nil, fmt.Errorf("network manager does not support LAN attachments")
	}

	vKey := vmKey(vm)
	tapName := network.TAPName(vKey)
	macAddr := network.MACAddr(vKey)

	requestDHCP := att.Spec.DHCP != nil && att.Spec.DHCP.Enabled
	var bridgeName string
	switch {
	case def.VLANID > 0:
		bridgeName = network.BridgeName("lan/" + def.Name)
	default:
		bridgeName = binding.ParentInterface // must be an existing admin-managed bridge
	}
	if err := d.Net.(network.LANAttacher).EnsureLANBridge(ctx, bridgeName, binding.ParentInterface, def.VLANID); err != nil {
		return nil, fmt.Errorf("ensure lan bridge for attachment %s: %w", attKey, err)
	}
	if err := d.Net.SetupVM(ctx, tapName, bridgeName, macAddr); err != nil {
		return nil, fmt.Errorf("setup tap for attachment %s: %w", attKey, err)
	}

	logf.FromContext(ctx).Info("Provisioned LAN attachment",
		"attachment", attKey, "vlanID", def.VLANID, "parent", binding.ParentInterface,
		"bridge", bridgeName, "dhcp", requestDHCP)

	return &network.NetworkInfo{
		TAPName:         tapName,
		BridgeName:      bridgeName,
		MACAddr:         macAddr,
		Subnet:          def.SubnetCIDR,
		NetworkKey:      "lan/" + def.Name,
		IsLAN:           true,
		VLANID:          def.VLANID,
		ParentInterface: binding.ParentInterface,
		DHCP:            requestDHCP,
	}, nil
}

// teardownLANAttachment removes Imp-created LAN resources after the VM's TAP
// is gone. Best-effort: failures are logged and never block VM stop.
func (d *FirecrackerDriver) teardownLANAttachment(ctx context.Context, info *network.NetworkInfo) {
	la, ok := d.Net.(network.LANAttacher)
	if !ok {
		return
	}
	if err := la.TeardownLANBridgeIfUnused(ctx, info.BridgeName, info.ParentInterface, info.VLANID); err != nil {
		logf.FromContext(ctx).Error(err, "TeardownLANBridgeIfUnused failed",
			"bridge", info.BridgeName, "parent", info.ParentInterface, "vlanID", info.VLANID)
	}
}

// authorizedAttachmentForVM returns an Authorized ImpNetworkAttachment
// referencing vm (deterministically the first by name), or nil.
func authorizedAttachmentForVM(ctx context.Context, c ctrlclient.Client, vm *impdevv1alpha1.ImpVM) *impdevv1alpha1.ImpNetworkAttachment {
	// The controller may not yet have revoked a previously valid grant.
	if sandboxv1alpha1.IsSandboxOwned(vm) {
		return nil
	}
	list := &impdevv1alpha1.ImpNetworkAttachmentList{}
	if err := c.List(ctx, list, ctrlclient.InNamespace(vm.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list ImpNetworkAttachments")
		return nil
	}
	var found []*impdevv1alpha1.ImpNetworkAttachment
	for i := range list.Items {
		att := &list.Items[i]
		if att.Spec.VMRef.Name != vm.Name {
			continue
		}
		if cond := apimeta.FindStatusCondition(att.Status.Conditions, impdevv1alpha1.ConditionAttachmentAuthorized); cond == nil || cond.Status != metav1.ConditionTrue {
			continue
		}
		found = append(found, att)
	}
	if len(found) == 0 {
		return nil
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	return found[0]
}

// resolveLANDefinition looks up an allowlisted attachment definition.
func resolveLANDefinition(ctx context.Context, c ctrlclient.Client, name string) *impdevv1alpha1.LANAttachmentSpec {
	cfg := &impdevv1alpha1.ClusterImpConfig{}
	if err := c.Get(ctx, ctrlclient.ObjectKey{Name: "cluster"}, cfg); err != nil {
		return nil
	}
	for i := range cfg.Spec.Networking.LANAttachments {
		if cfg.Spec.Networking.LANAttachments[i].Name == name {
			return &cfg.Spec.Networking.LANAttachments[i]
		}
	}
	return nil
}

// resolveNodeLANBinding looks up the parent-interface binding for a
// definition on the given node.
func resolveNodeLANBinding(ctx context.Context, c ctrlclient.Client, nodeName, defName string) (*impdevv1alpha1.NodeLANBinding, bool) {
	profile := &impdevv1alpha1.ClusterImpNodeProfile{}
	if err := c.Get(ctx, ctrlclient.ObjectKey{Name: nodeName}, profile); err != nil {
		return nil, false
	}
	for i := range profile.Spec.LANBindings {
		if profile.Spec.LANBindings[i].AttachmentName == defName {
			return &profile.Spec.LANBindings[i], true
		}
	}
	return nil, false
}

// guestAgentPath returns the host path to the guest-agent binary.
func (d *FirecrackerDriver) guestAgentPath() string {
	if d.GuestAgentPath != "" {
		return d.GuestAgentPath
	}
	return rootfs.GuestAgentContainerPath
}

// runProbes dials the guest VSOCK and runs probe polling until ctx is cancelled.
// Called in a goroutine after the VM reaches Running. probes may be nil — when
// nil, runProbes keeps the VSOCK connection open for metrics until ctx is done.
// vmNamespace and vmName identify the ImpVM to patch conditions onto.
func (d *FirecrackerDriver) runProbes(ctx context.Context, probes *impdevv1alpha1.ProbeSpec, vsockPath, vmNamespace, vmName, className string) {
	conn, err := agentvsock.Dial(ctx, vsockPath, 10000)
	if err != nil {
		logf.Log.Error(err, "runProbes: VSOCK dial failed", "vsock", vsockPath)
		return
	}
	defer conn.Close() //nolint:errcheck
	client := pb.NewGuestAgentClient(conn)

	// Always poll metrics when collector is set.
	if d.Metrics != nil {
		go d.pollMetrics(ctx, client, vmNamespace+"/"+vmName, className)
	}

	if probes == nil {
		<-ctx.Done() // keep connection open for metrics until VM stops
		return
	}

	runner := probe.NewRunner(client, probes, func(conds []metav1.Condition) {
		if d.Client == nil {
			logf.Log.Error(nil, "probe patcher: client is nil, skipping condition patch", "vm", vmNamespace+"/"+vmName)
			return
		}
		nn := types.NamespacedName{Namespace: vmNamespace, Name: vmName}
		vm := &impdevv1alpha1.ImpVM{}
		if err := d.Client.Get(ctx, nn, vm); err != nil {
			logf.Log.Error(err, "probe patcher: Get failed", "vm", nn)
			return
		}
		base := vm.DeepCopy()
		for _, c := range conds {
			apimeta.SetStatusCondition(&vm.Status.Conditions, c)
		}
		if err := d.Client.Status().Patch(ctx, vm, ctrlclient.MergeFrom(base)); err != nil {
			logf.Log.Error(err, "probe patcher: Patch failed", "vm", nn)
		}
	})
	runner.Run(ctx)
}

// pollMetrics calls the guest Metrics RPC on every metricsInterval tick and
// forwards results to the Metrics collector. Errors are logged at V(1) and
// skipped — the guest may be unavailable during startup or shutdown.
// Runs until ctx is cancelled.
func (d *FirecrackerDriver) pollMetrics(ctx context.Context, client pb.GuestAgentClient, vmKey, className string) {
	ticker := time.NewTicker(metricsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			resp, err := client.Metrics(ctx, &pb.MetricsRequest{})
			if err != nil {
				logf.Log.V(1).Info("pollMetrics: guest agent unavailable", "vm", vmKey, "err", err)
				continue
			}
			d.Metrics.SetGuestMetrics(vmKey, d.NodeName, className,
				resp.CpuUsageRatio, resp.CpuIowaitRatio,
				resp.MemoryUsedBytes, resp.DiskUsedBytes)
		}
	}
}

// Snapshot pauses the VM, writes state+memory files to destDir, then resumes it.
// The VM is always resumed before returning, even on error (enforced via defer).
// destDir must exist. The capture includes vm.state, vm.mem and vm.state.rootfs.
func (d *FirecrackerDriver) Snapshot(ctx context.Context, vm *impdevv1alpha1.ImpVM, destDir string) (SnapshotResult, error) {
	key := vmKey(vm)
	d.mu.Lock()
	proc, ok := d.procs[key]
	d.mu.Unlock()
	if !ok {
		return SnapshotResult{}, fmt.Errorf("VM %s is not running on this node", key)
	}

	if vm.UID == "" || proc.uid != vm.UID {
		return SnapshotResult{}, fmt.Errorf("cannot snapshot VM %s: missing or mismatched VM UID", key)
	}
	if proc.machine == nil {
		return SnapshotResult{}, fmt.Errorf("cannot snapshot VM %s: no machine handle (started by a previous agent process)", key)
	}

	log := logf.FromContext(ctx).WithValues("vm", key)

	// Pause the VM. Always resume via defer — VM must never be left paused.
	if err := proc.machine.PauseVM(ctx); err != nil {
		return SnapshotResult{}, fmt.Errorf("pause VM: %w", err)
	}
	defer func() {
		if err := proc.machine.ResumeVM(ctx); err != nil {
			log.Error(err, "ResumeVM failed after snapshot — VM may be paused")
		}
	}()

	statePath := filepath.Join(destDir, "vm.state")
	memPath := filepath.Join(destDir, "vm.mem")

	fullSnapshotOpt := firecracker.CreateSnapshotOpt(func(p *fcclientops.CreateSnapshotParams) {
		if p.Body != nil {
			p.Body.SnapshotType = models.SnapshotCreateParamsSnapshotTypeFull
		}
	})
	if err := proc.machine.CreateSnapshot(ctx, memPath, statePath, fullSnapshotOpt); err != nil {
		return SnapshotResult{}, fmt.Errorf("CreateSnapshot: %w", err)
	}

	if err := saveSnapshotDisk(statePath, proc.rootfsPath); err != nil {
		return SnapshotResult{}, err
	}
	log.Info("snapshot captured", "statePath", statePath, "memPath", memPath)
	return SnapshotResult{StatePath: statePath, MemPath: memPath}, nil
}

// The pinned SDK skips InstanceStart for snapshot paths, but only WithSnapshot
// installs the load handler. Devices are restored from state. Adding a second
// VSOCK device after resume would issue a configuration call on a running VM.
func newFirecrackerMachine(ctx context.Context, cfg firecracker.Config, cmd *exec.Cmd) (*firecracker.Machine, error) {
	opts := []firecracker.Opt{firecracker.WithProcessRunner(cmd)}
	if cfg.Snapshot.SnapshotPath != "" {
		cfg.VsockDevices = nil
		opts = append(opts, firecracker.WithSnapshot(cfg.Snapshot.MemFilePath, cfg.Snapshot.SnapshotPath))
	}
	return firecracker.NewMachine(ctx, cfg, opts...)
}

// applySnapshotBoot prefers a VM's current suspend image over its original
// base image. An explicit resume must never fall back to that older image.
func (d *FirecrackerDriver) applySnapshotBoot(ctx context.Context, vm *impdevv1alpha1.ImpVM, cfg *firecracker.Config) error {
	dir := vm.Status.SuspendSnapshotPath
	if dir == "" {
		if vm.Status.Phase == impdevv1alpha1.VMPhaseResuming {
			return errors.New("resume requires a suspend snapshot")
		}
		if vm.Spec.SnapshotRef == "" {
			return nil
		}
		snap := &impdevv1alpha1.ImpVMSnapshot{}
		key := ctrlclient.ObjectKey{Namespace: vm.Namespace, Name: vm.Spec.SnapshotRef}
		if err := d.Client.Get(ctx, key, snap); err != nil {
			return fmt.Errorf("get snapshot %q: %w", vm.Spec.SnapshotRef, err)
		}
		if snap.Labels[impdevv1alpha1.LabelSnapshotParent] == "" || snap.Status.Phase != "Succeeded" ||
			snap.Spec.Storage.Type != "node-local" || snap.Status.SnapshotPath == "" {
			return fmt.Errorf("snapshot %q requires a successful execution with local state", snap.Name)
		}
		// This SDK cannot remap the source VM's TAP, VSOCK and backing drives.
		// Never open a different VM's live devices to fulfill a clone request.
		if snap.Spec.SourceVMNamespace != vm.Namespace || snap.Spec.SourceVMName != vm.Name {
			return fmt.Errorf("snapshot %q belongs to a different VM, device remapping is unsupported", snap.Name)
		}
		dir = snap.Status.SnapshotPath
	}
	if !filepath.IsAbs(dir) {
		return errors.New("snapshot directory must be absolute")
	}
	for _, name := range []string{"vm.state", "vm.mem"} {
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("check snapshot %s: %w", name, err)
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			return fmt.Errorf("snapshot %s must be a nonempty regular file", name)
		}
	}
	configureSnapshotBoot(cfg, dir)
	return nil
}

// configureSnapshotBoot points cfg at the node-local snapshot files (vm.state +
// vm.mem) in dir and enables resume-on-load. dir must be a directory previously
// written by Driver.Snapshot (which uses the same filenames).
func configureSnapshotBoot(cfg *firecracker.Config, dir string) {
	cfg.Snapshot = firecracker.SnapshotConfig{
		SnapshotPath: filepath.Join(dir, "vm.state"),
		MemFilePath:  filepath.Join(dir, "vm.mem"),
		ResumeVM:     true,
	}
}

// IsAlive reports whether the process with the given PID is still running.
// Uses kill(pid, 0) — succeeds if the process exists (even if zombie).
func (d *FirecrackerDriver) IsAlive(pid int64) bool {
	p, err := os.FindProcess(int(pid))
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// Reattach re-registers an already-running Firecracker VM into the driver's
// procs map without launching a new process. Called after an agent restart when
// the Firecracker process survived but the in-memory procs map was lost.
// Returns an error if the VM's API socket is not present on disk (which would
// mean the PID has been reused by a different process).
func (d *FirecrackerDriver) Reattach(_ context.Context, vm *impdevv1alpha1.ImpVM) error {
	sock := d.socketPath(vm)
	if _, err := os.Stat(sock); err != nil {
		return fmt.Errorf("reattach %s: socket %s not found — PID may be reused: %w",
			vmKey(vm), sock, err)
	}
	d.mu.Lock()
	// Note: the reattached fcProc has nil netInfo and machine.
	// If the process later dies and Inspect cleans it up, the allocator
	// entry will not be released via Stop (which checks netInfo). The
	// reconciler's handleRunning will detect the dead PID via IsAlive=false
	// on the next reconcile and call finishFailed, which does not release
	// the allocator either. This is an accepted limitation: the IP remains
	// reserved until the agent restarts again and the VM is definitively
	// dead (PID gone and socket absent).
	d.procs[vmKey(vm)] = &fcProc{
		uid:    vm.UID,
		pid:    vm.Status.RuntimePID,
		socket: sock,
	}
	d.mu.Unlock()
	return nil
}

// GetVSockPath returns the VSOCK Unix socket proxy path for the given VM key
// ("namespace/name"). The second return value is false when the VM is not
// running on this node or was started without the guest agent.
func (d *FirecrackerDriver) GetVSockPath(key string) (string, bool) {
	d.mu.Lock()
	proc, ok := d.procs[key]
	d.mu.Unlock()
	if !ok || proc.vsockPath == "" {
		return "", false
	}
	return proc.vsockPath, true
}
