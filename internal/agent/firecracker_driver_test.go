//go:build linux

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"github.com/prometheus/client_golang/prometheus"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"google.golang.org/grpc"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
	"github.com/syscode-labs/imp/internal/agent/rootfs"
	pb "github.com/syscode-labs/imp/internal/proto/guest"
)

// newTestMetricsCollector creates a VMMetricsCollector backed by a throw-away OTel meter
// and Prometheus registry, suitable for use in unit tests.
func newTestMetricsCollector(t *testing.T) *VMMetricsCollector {
	t.Helper()
	reg := prometheus.NewRegistry()
	exp, err := otelprometheus.New(otelprometheus.WithRegisterer(reg))
	if err != nil {
		t.Fatal(err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exp))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return NewVMMetricsCollector(mp.Meter("test"), reg)
}

type fakeRootfsBuilder struct {
	buildCalled     bool
	owner           string
	lastBaseImage   string
	lastExtraLayers []string
	returnPath      string
	returnErr       error
}

func (f *fakeRootfsBuilder) RemoveVM(string) error { return nil }

func (f *fakeRootfsBuilder) BuildVM(
	_ context.Context, owner string, baseImage string, extraLayers []string, _ bool, _ ...rootfs.BuildOption,
) (string, error) {
	f.buildCalled = true
	f.owner = owner
	f.lastBaseImage = baseImage
	f.lastExtraLayers = append([]string(nil), extraLayers...)
	if f.returnErr != nil {
		return "", f.returnErr
	}
	return f.returnPath, nil
}

// hasFirecrackerBin returns true if the firecracker binary is available.
func hasFirecrackerBin() bool {
	_, err := exec.LookPath("firecracker")
	return err == nil || os.Getenv("FC_BIN") != ""
}

// hasKVM returns true if /dev/kvm is accessible.
func hasKVM() bool {
	_, err := os.Stat("/dev/kvm")
	return err == nil
}

func TestFirecrackerDriverPlaceholder(t *testing.T) {
	t.Log("FirecrackerDriver test file compiles correctly")
}

func TestResolveVMEnv(t *testing.T) {
	got := resolveVMEnv([]corev1.EnvVar{
		{Name: "PORT", Value: "8080"},
		{Name: "PORT", Value: "9090"},
		{Name: "FROM", ValueFrom: &corev1.EnvVarSource{}},
		{Name: "", Value: "skip"},
		{Name: "GREETING", Value: "hello"},
		{Name: "IMP_GITHUB_JITCONFIG", Value: "must-not-be-baked"},
	})
	if got["PORT"] != "9090" {
		t.Fatalf("PORT=%q, want %q", got["PORT"], "9090")
	}
	if got["GREETING"] != "hello" {
		t.Fatalf("GREETING=%q, want %q", got["GREETING"], "hello")
	}
	if _, ok := got["FROM"]; ok {
		t.Fatalf("expected ValueFrom env var to be ignored")
	}
	if _, ok := got[""]; ok {
		t.Fatalf("expected empty env name to be ignored")
	}
	if _, ok := got["IMP_GITHUB_JITCONFIG"]; ok {
		t.Fatal("JIT config must be delivered through guest Exec, never rootfs env")
	}
}

func TestFirecrackerDriver_rootfsBuildOptions_ExcludeJITMaterial(t *testing.T) {
	agentPath := filepath.Join(t.TempDir(), "guest-agent")
	if err := os.WriteFile(agentPath, []byte("guest-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &FirecrackerDriver{GuestAgentPath: agentPath}
	vm := &impdevv1alpha1.ImpVM{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{impdevv1alpha1.LabelRunnerPool: "pool"}},
		Spec: impdevv1alpha1.ImpVMSpec{
			RunnerConfigSecret: "jitconfig-secret",
			Env: []corev1.EnvVar{
				{Name: "SAFE", Value: "value"},
				{Name: "IMP_GITHUB_JITCONFIG", Value: "sensitive-jit-payload"},
			},
		},
	}
	opts := d.rootfsBuildOptions(vm, &impdevv1alpha1.ImpVMClass{Spec: impdevv1alpha1.ImpVMClassSpec{DiskGiB: 1}}, true)

	keys := make([]string, 0, len(opts))
	root := t.TempDir()
	for _, opt := range opts {
		keys = append(keys, opt.CacheKey())
		if err := opt.Apply(root); err != nil {
			t.Fatalf("apply rootfs option: %v", err)
		}
	}
	if strings.Contains(strings.Join(keys, ","), "jitconfig-secret") || strings.Contains(strings.Join(keys, ","), "sensitive-jit-payload") {
		t.Fatalf("rootfs cache keys contain JIT material: %v", keys)
	}
	env, err := os.ReadFile(filepath.Join(root, ".imp", "env"))
	if err != nil {
		t.Fatalf("read baked env: %v", err)
	}
	if strings.Contains(string(env), "IMP_GITHUB_JITCONFIG") || strings.Contains(string(env), "sensitive-jit-payload") {
		t.Fatalf("baked env contains JIT material: %q", env)
	}
	if !strings.Contains(string(env), "SAFE=\"value\"") {
		t.Fatalf("baked env lost ordinary VM env: %q", env)
	}
}

func TestFirecrackerDriver_buildRootfs_UsesOwnedBaseImage(t *testing.T) {
	b := &fakeRootfsBuilder{returnPath: "/tmp/base.ext4"}
	d := &FirecrackerDriver{Cache: b}

	vm := &impdevv1alpha1.ImpVM{}
	vm.UID = "owner"
	vm.Spec.Image = "ghcr.io/example/base:latest"

	path, err := d.buildRootfs(context.Background(), vm)
	if err != nil {
		t.Fatalf("buildRootfs: %v", err)
	}
	if !b.buildCalled || b.owner != "owner" || b.lastBaseImage != vm.Spec.Image || len(b.lastExtraLayers) != 0 {
		t.Fatal("expected the base image and VM UID without extra layers")
	}
	if path != "/tmp/base.ext4" {
		t.Fatalf("path = %q, want %q", path, "/tmp/base.ext4")
	}
}

func TestFirecrackerDriver_buildRootfs_UsesOwnedCompositeWithLayerOrder(t *testing.T) {
	b := &fakeRootfsBuilder{returnPath: "/tmp/composite.ext4"}
	d := &FirecrackerDriver{Cache: b}

	vm := &impdevv1alpha1.ImpVM{}
	vm.UID = "owner"
	vm.Spec.Image = "ghcr.io/example/base:latest"
	vm.Spec.RunnerLayer = "ghcr.io/example/runner:v1"
	vm.Spec.CiliumLayer = "ghcr.io/example/cilium:v1"

	path, err := d.buildRootfs(context.Background(), vm)
	if err != nil {
		t.Fatalf("buildRootfs: %v", err)
	}
	if !b.buildCalled || b.owner != "owner" || b.lastBaseImage != vm.Spec.Image {
		t.Fatal("expected the base image and VM UID with layers")
	}
	wantLayers := []string{"ghcr.io/example/runner:v1", "ghcr.io/example/cilium:v1"}
	if fmt.Sprint(b.lastExtraLayers) != fmt.Sprint(wantLayers) {
		t.Fatalf("extraLayers = %v, want %v", b.lastExtraLayers, wantLayers)
	}
	if path != "/tmp/composite.ext4" {
		t.Fatalf("path = %q, want %q", path, "/tmp/composite.ext4")
	}
}

func TestFirecrackerDriver_SocketPath(t *testing.T) {
	d := &FirecrackerDriver{SocketDir: "/run/imp/sockets"}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "my-vm"

	got := d.socketPath(vm)
	want := "/run/imp/sockets/default-my-vm.sock"
	if got != want {
		t.Errorf("socketPath = %q, want %q", got, want)
	}
}

func TestFirecrackerDriver_Inspect_NotTracked(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "ghost"

	state, err := d.Inspect(context.Background(), vm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for untracked VM")
	}
}

func TestFirecrackerDriver_Inspect_LiveProcess(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "live"

	// Inject the current process PID — guaranteed to be alive.
	d.procs[vmKey(vm)] = &fcProc{pid: int64(os.Getpid())}

	state, err := d.Inspect(context.Background(), vm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !state.Running {
		t.Error("expected Running=true for live process")
	}
	if state.PID != int64(os.Getpid()) {
		t.Errorf("PID = %d, want %d", state.PID, os.Getpid())
	}
}

func TestFirecrackerDriver_Inspect_DeadProcess(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "dead"

	// Use a PID that almost certainly does not exist.
	d.procs[vmKey(vm)] = &fcProc{pid: 2147483647}

	state, err := d.Inspect(context.Background(), vm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for dead process")
	}
	// After detecting the dead process, it should be cleaned up from the map.
	d.mu.Lock()
	_, stillTracked := d.procs[vmKey(vm)]
	d.mu.Unlock()
	if stillTracked {
		t.Error("expected dead process to be removed from procs map")
	}
}

func TestFirecrackerDriver_Stop_NotTracked(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "ghost"

	// Stop on an untracked VM should be a no-op.
	if err := d.Stop(context.Background(), vm); err != nil {
		t.Errorf("expected nil, got %v", err)
	}
}

func TestFirecrackerDriver_Stop_RemovesAPISocketAndVSock(t *testing.T) {
	dir := t.TempDir()
	apiSock := dir + "/vm.sock"
	vsock := dir + "/vm.vsock"
	if err := os.WriteFile(apiSock, []byte("x"), 0o600); err != nil {
		t.Fatalf("write api socket placeholder: %v", err)
	}
	if err := os.WriteFile(vsock, []byte("x"), 0o600); err != nil {
		t.Fatalf("write vsock placeholder: %v", err)
	}

	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}
	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "cleanup"
	d.procs[vmKey(vm)] = &fcProc{
		socket:    apiSock,
		vsockPath: vsock,
	}

	if err := d.Stop(context.Background(), vm); err != nil {
		t.Fatalf("Stop returned error: %v", err)
	}

	if _, err := os.Stat(apiSock); !os.IsNotExist(err) {
		t.Fatalf("api socket still present or unexpected error: %v", err)
	}
	if _, err := os.Stat(vsock); !os.IsNotExist(err) {
		t.Fatalf("vsock socket still present or unexpected error: %v", err)
	}
}

func TestFirecrackerDriver_BuildConfig(t *testing.T) {
	d := &FirecrackerDriver{
		KernelPath: "/boot/vmlinux",
		KernelArgs: "console=ttyS0 reboot=k panic=1 pci=off",
	}

	class := &impdevv1alpha1.ImpVMClass{}
	class.Spec.VCPU = 2
	class.Spec.MemoryMiB = 512

	cfg := d.buildConfig(class, "/cache/abc.ext4", "/run/imp/sockets/default-vm.sock", nil, false)

	if cfg.SocketPath != "/run/imp/sockets/default-vm.sock" {
		t.Errorf("SocketPath = %q, want %q", cfg.SocketPath, "/run/imp/sockets/default-vm.sock")
	}
	if cfg.KernelImagePath != "/boot/vmlinux" {
		t.Errorf("KernelImagePath = %q, want %q", cfg.KernelImagePath, "/boot/vmlinux")
	}
	if cfg.KernelArgs != "console=ttyS0 reboot=k panic=1 pci=off" {
		t.Errorf("KernelArgs = %q, want %q", cfg.KernelArgs, "console=ttyS0 reboot=k panic=1 pci=off")
	}

	if len(cfg.Drives) != 1 {
		t.Fatalf("len(cfg.Drives) = %d, want 1", len(cfg.Drives))
	}
	if *cfg.Drives[0].PathOnHost != "/cache/abc.ext4" {
		t.Errorf("Drives[0].PathOnHost = %q, want %q", *cfg.Drives[0].PathOnHost, "/cache/abc.ext4")
	}
	if *cfg.Drives[0].IsRootDevice != true {
		t.Errorf("Drives[0].IsRootDevice = %v, want true", *cfg.Drives[0].IsRootDevice)
	}

	if *cfg.MachineCfg.VcpuCount != 2 {
		t.Errorf("MachineCfg.VcpuCount = %d, want 2", *cfg.MachineCfg.VcpuCount)
	}
	if *cfg.MachineCfg.MemSizeMib != 512 {
		t.Errorf("MachineCfg.MemSizeMib = %d, want 512", *cfg.MachineCfg.MemSizeMib)
	}
}

func TestFirecrackerDriver_Start_NoClassRef(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "test"
	// vm.Spec.ClassRef is nil

	_, err := d.Start(context.Background(), vm)
	if err == nil {
		t.Fatal("expected error for missing ClassRef")
	}
}

func TestFirecrackerDriver_Start_ClassNotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	d := &FirecrackerDriver{
		Client: fakeClient,
		procs:  make(map[string]*fcProc),
	}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "test"
	vm.Spec.ClassRef = &impdevv1alpha1.ClusterObjectRef{Name: "nonexistent"}

	_, err := d.Start(context.Background(), vm)
	if err == nil {
		t.Fatal("expected error when class not found")
	}
}

func TestFirecrackerDriver_Start_RootfsBuildFails(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}

	class := &impdevv1alpha1.ImpVMClass{}
	class.Name = "small"
	class.Spec.VCPU = 1
	class.Spec.MemoryMiB = 256

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(class).Build()

	d := &FirecrackerDriver{
		Client: fakeClient,
		Cache:  &rootfs.Builder{CacheDir: t.TempDir(), Insecure: true},
		procs:  make(map[string]*fcProc),
	}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "test"
	vm.Spec.ClassRef = &impdevv1alpha1.ClusterObjectRef{Name: "small"}
	vm.UID = "owner"
	vm.Spec.Image = "localhost:9999/nonexistent:latest" // unreachable registry

	_, err := d.Start(context.Background(), vm)
	if err == nil {
		t.Fatal("expected error when rootfs build fails")
	}
}

func TestFirecrackerDriver_Start_Integration(t *testing.T) {
	if !hasFirecrackerBin() {
		t.Skip("firecracker binary not available")
	}
	if !hasKVM() {
		t.Skip("/dev/kvm not accessible")
	}
	t.Skip("integration test — run manually on KVM-capable node")
}

func TestFirecrackerDriver_BuildConfig_WithNetInfo(t *testing.T) {
	d := &FirecrackerDriver{
		KernelPath: "/boot/vmlinux",
		KernelArgs: "console=ttyS0 reboot=k panic=1 pci=off",
	}

	class := &impdevv1alpha1.ImpVMClass{}
	class.Spec.VCPU = 1
	class.Spec.MemoryMiB = 256

	ni := &network.NetworkInfo{
		TAPName:   "imptap-aabbccdd",
		MACAddr:   "02:aa:bb:cc:dd:ee",
		IP:        "192.168.100.2",
		PrefixLen: 24,
		Gateway:   "192.168.100.1",
		DNS:       []string{"8.8.8.8"},
	}

	cfg := d.buildConfig(class, "/cache/root.ext4", "/run/imp/s/vm.sock", ni, false)

	if len(cfg.NetworkInterfaces) != 1 {
		t.Fatalf("len(NetworkInterfaces) = %d, want 1", len(cfg.NetworkInterfaces))
	}
	iface := cfg.NetworkInterfaces[0]
	if iface.StaticConfiguration == nil {
		t.Fatal("StaticConfiguration is nil")
	}
	if iface.StaticConfiguration.HostDevName != "imptap-aabbccdd" {
		t.Errorf("HostDevName = %q, want %q", iface.StaticConfiguration.HostDevName, "imptap-aabbccdd")
	}
	if iface.StaticConfiguration.MacAddress != "02:aa:bb:cc:dd:ee" {
		t.Errorf("MacAddress = %q, want %q", iface.StaticConfiguration.MacAddress, "02:aa:bb:cc:dd:ee")
	}
	if iface.StaticConfiguration.IPConfiguration != nil {
		t.Fatal("IPConfiguration must be nil when static networking is encoded in KernelArgs")
	}
	wantArgs := "console=ttyS0 reboot=k panic=1 pci=off ip=192.168.100.2::192.168.100.1:255.255.255.0:::off:8.8.8.8::"
	if cfg.KernelArgs != wantArgs {
		t.Errorf("KernelArgs = %q, want %q", cfg.KernelArgs, wantArgs)
	}
}

func TestFirecrackerDriver_BuildConfig_StaticNetworkBootParam_SecondaryDNS(t *testing.T) {
	got := staticNetworkBootParam(&network.NetworkInfo{
		IP: "192.168.100.2", PrefixLen: 24, Gateway: "192.168.100.1",
		DNS: []string{"8.8.8.8", "1.1.1.1"},
	})
	want := "192.168.100.2::192.168.100.1:255.255.255.0:::off:8.8.8.8:1.1.1.1:"
	if got != want {
		t.Errorf("staticNetworkBootParam = %q, want %q", got, want)
	}
}

func TestFirecrackerDriver_BuildConfig_StaticNetworkBootParam_NoSecondaryDNS(t *testing.T) {
	got := staticNetworkBootParam(&network.NetworkInfo{
		IP: "192.168.100.2", PrefixLen: 24, Gateway: "192.168.100.1",
		DNS: []string{"8.8.8.8"},
	})
	want := "192.168.100.2::192.168.100.1:255.255.255.0:::off:8.8.8.8::"
	if got != want {
		t.Errorf("staticNetworkBootParam = %q, want %q", got, want)
	}
}

func TestFirecrackerDriver_BuildConfig_DHCPDoesNotAddStaticBootParam(t *testing.T) {
	d := &FirecrackerDriver{KernelArgs: "console=ttyS0"}
	class := &impdevv1alpha1.ImpVMClass{}
	class.Spec.VCPU = 1
	class.Spec.MemoryMiB = 256
	cfg := d.buildConfig(class, "/cache/root.ext4", "/run/imp/s/vm.sock", &network.NetworkInfo{DHCP: true}, false)
	if cfg.KernelArgs != "console=ttyS0" {
		t.Errorf("KernelArgs = %q, want no static ip= parameter", cfg.KernelArgs)
	}
}

func TestFirecrackerDriver_BuildConfig_WithoutNetInfo(t *testing.T) {
	d := &FirecrackerDriver{KernelPath: "/boot/vmlinux", KernelArgs: "console=ttyS0"}
	class := &impdevv1alpha1.ImpVMClass{}
	class.Spec.VCPU = 1
	class.Spec.MemoryMiB = 256

	cfg := d.buildConfig(class, "/cache/root.ext4", "/run/imp/s/vm.sock", nil, false)

	if len(cfg.NetworkInterfaces) != 0 {
		t.Errorf("expected no NetworkInterfaces when netInfo is nil, got %d", len(cfg.NetworkInterfaces))
	}
}

func TestFirecrackerDriver_Inspect_ReturnsNetworkIP(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "net-vm"

	d.procs[vmKey(vm)] = &fcProc{
		pid:     int64(os.Getpid()),
		netInfo: &network.NetworkInfo{IP: "192.168.1.5"},
	}

	state, err := d.Inspect(context.Background(), vm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !state.Running {
		t.Error("expected Running=true")
	}
	if state.IP != "192.168.1.5" {
		t.Errorf("IP = %q, want %q", state.IP, "192.168.1.5")
	}
}

func TestFirecrackerDriver_Stop_TeardownVMCalled(t *testing.T) {
	stub := &network.StubNetManager{}
	d := &FirecrackerDriver{
		Net:   stub,
		Alloc: network.NewAllocator(),
		procs: make(map[string]*fcProc),
	}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "net-vm-stop"

	d.procs[vmKey(vm)] = &fcProc{
		pid: 99999, // not running, but we are only testing teardown logic
		netInfo: &network.NetworkInfo{
			TAPName:    "imptap-deadbeef",
			NetworkKey: "default/mynet",
			IP:         "10.0.0.2",
		},
	}

	if err := d.Stop(context.Background(), vm); err != nil {
		t.Fatalf("unexpected Stop error: %v", err)
	}
	if len(stub.TeardownVMCalls) != 1 || stub.TeardownVMCalls[0] != "imptap-deadbeef" {
		t.Errorf("TeardownVMCalls = %v, want [imptap-deadbeef]", stub.TeardownVMCalls)
	}
}

func TestFirecrackerDriver_setupNetworkClaimsIPWithLease(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add imp scheme: %v", err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add coordination scheme: %v", err)
	}
	impNet := &impdevv1alpha1.ImpNetwork{}
	impNet.Namespace, impNet.Name = "default", "network"
	impNet.Spec.Subnet = "10.0.0.0/30"
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(impNet).Build()

	d := &FirecrackerDriver{
		Client: client,
		Net:    &network.StubNetManager{},
		Alloc:  network.NewAllocator(),
		Claims: network.NewLeaseAllocator(client),
	}
	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace, vm.Name = "default", "vm"
	vm.Spec.NetworkRef = &impdevv1alpha1.LocalObjectRef{Name: "network"}

	info, err := d.setupNetwork(context.Background(), vm)
	if err != nil {
		t.Fatalf("setup network: %v", err)
	}
	if info.IP != "10.0.0.2" {
		t.Errorf("allocated IP = %q, want 10.0.0.2", info.IP)
	}

	leases := &coordinationv1.LeaseList{}
	if err := client.List(context.Background(), leases); err != nil {
		t.Fatalf("list IP claims: %v", err)
	}
	if len(leases.Items) != 1 {
		t.Errorf("lease count = %d, want 1", len(leases.Items))
	}
}

func TestFirecrackerDriver_StopReleasesIPLease(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add coordination scheme: %v", err)
	}
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	claims := network.NewLeaseAllocator(client)
	ip, err := claims.Allocate(context.Background(), "default/network", "10.0.0.0/30", "10.0.0.1", "default/vm")
	if err != nil {
		t.Fatalf("claim IP: %v", err)
	}

	d := &FirecrackerDriver{
		Alloc:  network.NewAllocator(),
		Claims: claims,
		procs: map[string]*fcProc{
			"default/vm": {
				netInfo: &network.NetworkInfo{
					NetworkKey:  "default/network",
					IP:          ip,
					ClaimHolder: "default/vm",
				},
			},
		},
	}
	d.Alloc.Reserve("default/network", ip)
	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace, vm.Name = "default", "vm"

	if err := d.Stop(context.Background(), vm); err != nil {
		t.Fatalf("stop: %v", err)
	}
	leases := &coordinationv1.LeaseList{}
	if err := client.List(context.Background(), leases); err != nil {
		t.Fatalf("list IP claims: %v", err)
	}
	if len(leases.Items) != 0 {
		t.Errorf("lease count = %d, want 0", len(leases.Items))
	}
}

func TestFirecrackerDriver_resolveGuestAgent(t *testing.T) {
	d := &FirecrackerDriver{GuestAgentPath: "/opt/imp/guest-agent"}
	vm := &impdevv1alpha1.ImpVM{}
	class := &impdevv1alpha1.ImpVMClass{}
	if !d.guestAgentEnabled(vm, class) {
		t.Error("expected guest agent enabled by default")
	}
	b := false
	class.Spec.GuestAgent = &impdevv1alpha1.GuestAgentConfig{Enabled: &b}
	if d.guestAgentEnabled(vm, class) {
		t.Error("expected guest agent disabled when class sets enabled=false")
	}
}

func TestFirecrackerDriver_BuildConfig_GuestAgentEnabled(t *testing.T) {
	d := &FirecrackerDriver{
		KernelPath: "/boot/vmlinux",
		KernelArgs: "console=ttyS0 reboot=k panic=1 pci=off",
	}
	class := &impdevv1alpha1.ImpVMClass{}
	class.Spec.VCPU = 1
	class.Spec.MemoryMiB = 256

	cfg := d.buildConfig(class, "/cache/root.ext4", "/run/imp/s/vm.sock", nil, true)

	wantArgs := "console=ttyS0 reboot=k panic=1 pci=off init=/.imp/init"
	if cfg.KernelArgs != wantArgs {
		t.Errorf("KernelArgs = %q, want %q", cfg.KernelArgs, wantArgs)
	}
	if len(cfg.VsockDevices) != 1 {
		t.Fatalf("len(VsockDevices) = %d, want 1", len(cfg.VsockDevices))
	}
	if cfg.VsockDevices[0].Path != "/run/imp/s/vm.vsock" {
		t.Errorf("VsockDevices[0].Path = %q, want %q", cfg.VsockDevices[0].Path, "/run/imp/s/vm.vsock")
	}
	if cfg.VsockDevices[0].CID != 3 {
		t.Errorf("VsockDevices[0].CID = %d, want 3", cfg.VsockDevices[0].CID)
	}
}

func TestFirecrackerDriver_BuildConfig_GuestAgentDisabled(t *testing.T) {
	d := &FirecrackerDriver{
		KernelPath: "/boot/vmlinux",
		KernelArgs: "console=ttyS0 reboot=k panic=1 pci=off",
	}
	class := &impdevv1alpha1.ImpVMClass{}
	class.Spec.VCPU = 1
	class.Spec.MemoryMiB = 256

	cfg := d.buildConfig(class, "/cache/root.ext4", "/run/imp/s/vm.sock", nil, false)

	if cfg.KernelArgs != "console=ttyS0 reboot=k panic=1 pci=off" {
		t.Errorf("KernelArgs should be unchanged when gaEnabled=false, got %q", cfg.KernelArgs)
	}
	if len(cfg.VsockDevices) != 0 {
		t.Errorf("expected no VsockDevices when gaEnabled=false, got %d", len(cfg.VsockDevices))
	}
}

func TestFirecrackerDriver_guestAgentPath_default(t *testing.T) {
	d := &FirecrackerDriver{}
	if d.guestAgentPath() != rootfs.GuestAgentContainerPath {
		t.Errorf("guestAgentPath() = %q, want %q", d.guestAgentPath(), rootfs.GuestAgentContainerPath)
	}
}

func TestFirecrackerDriver_guestAgentPath_override(t *testing.T) {
	d := &FirecrackerDriver{GuestAgentPath: "/custom/path/guest-agent"}
	if d.guestAgentPath() != "/custom/path/guest-agent" {
		t.Errorf("guestAgentPath() = %q, want %q", d.guestAgentPath(), "/custom/path/guest-agent")
	}
}

func TestFirecrackerDriver_Stop_callsRemoveNATOnLastVM(t *testing.T) {
	stub := &network.StubNetManager{}
	alloc := network.NewAllocator()
	d := &FirecrackerDriver{
		Net:   stub,
		Alloc: alloc,
		procs: make(map[string]*fcProc),
	}

	// Pre-populate: allocate one IP (vmCount=1) then pre-insert the proc.
	_, _ = alloc.Allocate("ns/net", "10.0.0.0/24", "10.0.0.1")
	d.procs["ns/vm"] = &fcProc{
		netInfo: &network.NetworkInfo{
			TAPName:         "imptap-00000001",
			IP:              "10.0.0.2",
			NetworkKey:      "ns/net",
			Subnet:          "10.0.0.0/24",
			NATEnabled:      true,
			EgressInterface: "eth0",
		},
	}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "ns"
	vm.Name = "vm"

	ctx := context.Background()
	if err := d.Stop(ctx, vm); err != nil {
		t.Fatalf("Stop returned error: %v", err)
	}

	if len(stub.RemoveNATCalls) != 1 || stub.RemoveNATCalls[0] != "10.0.0.0/24" {
		t.Errorf("expected RemoveNAT called with %q, got %v", "10.0.0.0/24", stub.RemoveNATCalls)
	}
}

func TestFirecrackerDriver_applySnapshotBoot_noPath(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}

	snap := &impdevv1alpha1.ImpVMSnapshot{}
	snap.Namespace = "default"
	snap.Name = "snap-nopath"
	// snap.Status.SnapshotPath is empty — snapshot not yet written to disk.
	// WithStatusSubresource is intentionally omitted: the zero-value status
	// needs no separate status write and the empty path is what we are testing.

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(snap).Build()

	d := &FirecrackerDriver{Client: fakeClient}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "vm-nopath"
	vm.Spec.SnapshotRef = "snap-nopath"

	cfg := firecracker.Config{}
	if err := d.applySnapshotBoot(context.Background(), vm, &cfg); err == nil {
		t.Fatal("accepted a named snapshot without local state")
	}
}

func TestFirecrackerDriver_applySnapshotBoot_withPath(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}

	snap := &impdevv1alpha1.ImpVMSnapshot{}
	snap.Namespace = "default"
	snap.Name = "snap-ready"
	snap.Labels = map[string]string{impdevv1alpha1.LabelSnapshotParent: "parent"}
	snap.Spec.Storage.Type = "node-local"
	snap.Spec.SourceVMName = "vm-withpath"
	snap.Spec.SourceVMNamespace = "default"

	// Register snap with WithStatusSubresource so that the fake client enforces
	// the status subresource boundary (mirrors real API server semantics).
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(snap).
		WithStatusSubresource(snap).
		Build()

	// Write status through the status subresource, as a real controller would.
	snap.Status.SnapshotPath = snapshotFiles(t)
	snap.Status.Phase = "Succeeded"
	if err := fakeClient.Status().Update(context.Background(), snap); err != nil {
		t.Fatalf("status update: %v", err)
	}

	d := &FirecrackerDriver{Client: fakeClient}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "default"
	vm.Name = "vm-withpath"
	vm.Spec.SnapshotRef = "snap-ready"

	cfg := firecracker.Config{}
	if err := d.applySnapshotBoot(context.Background(), vm, &cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantState := filepath.Join(snap.Status.SnapshotPath, "vm.state")
	if cfg.Snapshot.SnapshotPath != wantState {
		t.Errorf("SnapshotPath = %q, want %q", cfg.Snapshot.SnapshotPath, wantState)
	}
	wantMem := filepath.Join(snap.Status.SnapshotPath, "vm.mem")
	if cfg.Snapshot.MemFilePath != wantMem {
		t.Errorf("MemFilePath = %q, want %q", cfg.Snapshot.MemFilePath, wantMem)
	}
	if !cfg.Snapshot.ResumeVM {
		t.Error("ResumeVM = false, want true")
	}
}

func TestFirecrackerDriver_Snapshot_noVM_returnsError(t *testing.T) {
	d := &FirecrackerDriver{procs: make(map[string]*fcProc)}
	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace, vm.Name = "ns", "missing"

	_, err := d.Snapshot(context.Background(), vm, t.TempDir())
	if err == nil {
		t.Error("expected error for non-running VM")
	}
}

func TestFirecrackerDriver_HasMetricsAndNodeNameFields(t *testing.T) {
	d := &FirecrackerDriver{
		Metrics:  newTestMetricsCollector(t),
		NodeName: "node-1",
		procs:    make(map[string]*fcProc),
	}
	if d.Metrics == nil {
		t.Error("Metrics field must be settable on FirecrackerDriver")
	}
	if d.NodeName != "node-1" {
		t.Errorf("NodeName = %q, want %q", d.NodeName, "node-1")
	}
}

func TestFirecrackerDriver_Stop_doesNotCallRemoveNATWhenNotLast(t *testing.T) {
	stub := &network.StubNetManager{}
	alloc := network.NewAllocator()
	d := &FirecrackerDriver{
		Net:   stub,
		Alloc: alloc,
		procs: make(map[string]*fcProc),
	}

	// Allocate two IPs — simulating two VMs on the same network.
	_, _ = alloc.Allocate("ns/net", "10.0.0.0/24", "10.0.0.1") // vmCount=1
	_, _ = alloc.Allocate("ns/net", "10.0.0.0/24", "10.0.0.1") // vmCount=2

	// Insert one proc — stopping it leaves one VM still allocated (wasLast=false).
	d.procs["ns/vm1"] = &fcProc{
		netInfo: &network.NetworkInfo{
			TAPName:         "imptap-00000001",
			IP:              "10.0.0.2",
			NetworkKey:      "ns/net",
			Subnet:          "10.0.0.0/24",
			NATEnabled:      true,
			EgressInterface: "eth0",
		},
	}

	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace = "ns"
	vm.Name = "vm1"

	ctx := context.Background()
	if err := d.Stop(ctx, vm); err != nil {
		t.Fatalf("Stop returned error: %v", err)
	}

	if len(stub.RemoveNATCalls) != 0 {
		t.Errorf("expected RemoveNAT NOT called, but got calls: %v", stub.RemoveNATCalls)
	}
}

func TestFirecrackerDriver_PollMetrics(t *testing.T) {
	// Override interval so test completes in milliseconds.
	old := metricsInterval
	metricsInterval = 1 * time.Millisecond
	defer func() { metricsInterval = old }()

	mc := newTestMetricsCollector(t)
	d := &FirecrackerDriver{
		Metrics:  mc,
		NodeName: "node-1",
		procs:    make(map[string]*fcProc),
	}

	called := make(chan struct{}, 1)
	fakeClient := &fakeGuestAgentClient{
		metricsResp: &pb.MetricsResponse{
			CpuUsageRatio:   0.5,
			MemoryUsedBytes: 1024,
			DiskUsedBytes:   2048,
		},
		onMetrics: func() {
			select {
			case called <- struct{}{}:
			default:
			}
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	go d.pollMetrics(ctx, fakeClient, "default/vm1", "small")

	select {
	case <-called:
		// success — Metrics RPC was called
	case <-ctx.Done():
		t.Fatal("pollMetrics never called Metrics RPC within timeout")
	}
	// SetGuestMetrics is called with the values from metricsResp after the RPC returns.
	// Deeper assertion would require a mock collector; coverage of SetGuestMetrics
	// itself is in TestVMMetricsCollector (metrics_test.go).
}

// fakeGuestAgentClient implements pb.GuestAgentClient for testing.
// Embed pb.GuestAgentClient (interface) so unimplemented methods panic rather than silently no-op.
type fakeGuestAgentClient struct {
	pb.GuestAgentClient
	metricsResp *pb.MetricsResponse
	onMetrics   func()
}

func (f *fakeGuestAgentClient) Metrics(_ context.Context, _ *pb.MetricsRequest, _ ...grpc.CallOption) (*pb.MetricsResponse, error) {
	if f.onMetrics != nil {
		f.onMetrics()
	}
	return f.metricsResp, nil
}

func TestAuthorizedAttachmentForVM_IgnoresStaleSandboxGrant(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vm := &impdevv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"}}
	att := &impdevv1alpha1.ImpNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "lan", Namespace: vm.Namespace},
		Spec:       impdevv1alpha1.ImpNetworkAttachmentSpec{VMRef: impdevv1alpha1.LocalObjectRef{Name: vm.Name}},
	}
	att.Status.Conditions = []metav1.Condition{{Type: impdevv1alpha1.ConditionAttachmentAuthorized, Status: metav1.ConditionTrue}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(att).Build()
	if got := authorizedAttachmentForVM(context.Background(), c, vm); got == nil || got.Name != att.Name {
		t.Fatal("expected ordinary VM to receive its authorized attachment")
	}
	vm.Labels = map[string]string{"sandbox.imp.dev/owner": ""}
	if got := authorizedAttachmentForVM(context.Background(), c, vm); got != nil {
		t.Fatal("stale authorization selected for a sandbox VM")
	}
}

func TestFirecrackerDriver_Start_NoLANOnSetupFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	class := &impdevv1alpha1.ImpVMClass{ObjectMeta: metav1.ObjectMeta{Name: "small"}}
	vm := &impdevv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", UID: "demo-uid"}}
	vm.Spec.ClassRef = &impdevv1alpha1.ClusterObjectRef{Name: class.Name}
	net := &network.StubNetManager{}
	// A regular file forces the socket directory setup to fail before starting a VMM.
	socketDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(socketDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d := &FirecrackerDriver{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(class).Build(),
		Net:    net, Cache: &fakeRootfsBuilder{returnPath: "rootfs"}, SocketDir: socketDir,
	}
	if _, err := d.Start(context.Background(), vm); err == nil || !strings.Contains(err.Error(), "socket dir") {
		t.Fatalf("expected socket setup failure, got %v", err)
	}
	if len(net.TeardownVMCalls) != 0 {
		t.Fatal("unexpected teardown without a LAN attachment")
	}
}
