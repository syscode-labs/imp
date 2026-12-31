package agent

// Scale-to-zero wake-on-traffic support (Phase 3).
//
// This file holds the platform-neutral, fully unit-tested core: the wake
// registry (which suspended VMs are awaiting a packet), the traffic-idle
// detector, and the reconcile-triggering plumbing. The two pieces that need a
// real host — reading NIC byte counters and capturing packets — are injected as
// a linkStatsFunc and a PacketSource, faked in tests and implemented for real in
// scaletozero_linux.go.
//
// A captured IPv4 destination is a wake hint. The packet itself is not buffered.

import (
	"context"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
)

// defaultIdleTimeout is used when a ScaleToZero VM leaves spec.idleTimeout unset.
const defaultIdleTimeout = 5 * time.Minute

// PacketSource delivers IPv4 destinations and bridge-scoped neighbor requests.
type PacketSource interface {
	Run(ctx context.Context, onDstIP func(ip string), onNeighbor func(network.NeighborRequest)) error
}

// linkStatsFunc returns cumulative rx+tx bytes for a host interface (a VM TAP).
type linkStatsFunc func(iface string) (bytes uint64, err error)

// wakeRegistry tracks suspended ScaleToZero VMs by IP and fires a reconcile when
// a packet arrives for one. Safe for concurrent use: the activator goroutine
// calls onDstIP while the reconcile loop calls register/clear/pending.
type wakeRegistry struct {
	mu        sync.Mutex
	keysByIP  map[string][]types.NamespacedName
	ipByKey   map[types.NamespacedName]string
	objByKey  map[types.NamespacedName]*impdevv1alpha1.ImpVM
	signalled map[types.NamespacedName]bool
	events    chan event.GenericEvent
}

func newWakeRegistry(bufSize int) *wakeRegistry {
	if bufSize <= 0 {
		bufSize = 1024
	}
	return &wakeRegistry{
		keysByIP:  map[string][]types.NamespacedName{},
		ipByKey:   map[types.NamespacedName]string{},
		objByKey:  map[types.NamespacedName]*impdevv1alpha1.ImpVM{},
		signalled: map[types.NamespacedName]bool{},
		events:    make(chan event.GenericEvent, bufSize),
	}
}

func wakeTarget(vm *impdevv1alpha1.ImpVM, node string) bool {
	return vm.Spec.NodeName == node && vm.DeletionTimestamp.IsZero() &&
		vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateScaleToZero && vm.Status.IP != ""
}

// syncVM derives wake eligibility from observed state, including after a restart.
func (w *wakeRegistry) syncVM(vm *impdevv1alpha1.ImpVM, node string) {
	if !wakeTarget(vm, node) || vm.Status.Phase != impdevv1alpha1.VMPhaseSuspended {
		w.clear(client.ObjectKeyFromObject(vm))
		return
	}
	w.register(vm.Status.IP, vm)
}

func (w *wakeRegistry) matchesLocked(key types.NamespacedName, ip string, vm *impdevv1alpha1.ImpVM) bool {
	old := w.objByKey[key]
	return old != nil && old.UID == vm.UID && w.ipByKey[key] == ip && wakeBridge(old) == wakeBridge(vm)
}

// Repeated reconciliation of the same suspension must preserve an observed hit.
func (w *wakeRegistry) register(ip string, vm *impdevv1alpha1.ImpVM) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.registerLocked(ip, vm)
}

func (w *wakeRegistry) registerLocked(ip string, vm *impdevv1alpha1.ImpVM) {
	key := client.ObjectKeyFromObject(vm)
	if old := w.objByKey[key]; w.matchesLocked(key, ip, vm) &&
		old.Status.SuspendedAt.Equal(vm.Status.SuspendedAt) && old.Status.SuspendSnapshotPath == vm.Status.SuspendSnapshotPath {
		return
	}
	w.clearLocked(key)
	w.keysByIP[ip] = append(w.keysByIP[ip], key)
	w.ipByKey[key] = ip
	// The reconciler may update its VM in place after registration.
	w.objByKey[key] = vm.DeepCopy()
}

func wakeBridge(vm *impdevv1alpha1.ImpVM) string {
	if vm.Spec.NetworkRef == nil || vm.Spec.NetworkRef.Name == "" {
		return ""
	}
	return network.BridgeName(vm.Namespace + "/" + vm.Spec.NetworkRef.Name)
}

func (w *wakeRegistry) onNeighbor(ctx context.Context, req network.NeighborRequest) {
	if req.Bridge != "" {
		w.signal(ctx, req.Target, req.Bridge)
	}
}

func (w *wakeRegistry) onDstIP(ctx context.Context, ip string) {
	w.signal(ctx, ip, "")
}

// Leases are scoped to a network. An IPv4 address alone can identify
// multiple suspended VMs. Only a unique match may trigger a wake.
func (w *wakeRegistry) targetLocked(ip, bridge string) (types.NamespacedName, bool) {
	var match types.NamespacedName
	found := false
	for _, key := range w.keysByIP[ip] {
		if bridge != "" && wakeBridge(w.objByKey[key]) != bridge {
			continue
		}
		if found {
			return types.NamespacedName{}, false
		}
		match, found = key, true
	}
	return match, found
}

// The packet source is a single producer. Backpressure it without holding the
// registry lock, so a one-off hit survives a full channel and shutdown can exit.
func (w *wakeRegistry) signal(ctx context.Context, ip, bridge string) {
	w.mu.Lock()
	key, ok := w.targetLocked(ip, bridge)
	if !ok || w.signalled[key] {
		w.mu.Unlock()
		return
	}
	obj := w.objByKey[key]
	w.signalled[key] = true
	w.mu.Unlock()

	select {
	case w.events <- event.GenericEvent{Object: obj}:
		logf.FromContext(ctx).V(1).Info("Queued wake for suspended VM", "vm", key)
	case <-ctx.Done():
		w.mu.Lock()
		if w.objByKey[key] == obj {
			delete(w.signalled, key)
		}
		w.mu.Unlock()
	}
}

// pending reports whether a wake packet has been observed for key.
func (w *wakeRegistry) pending(key types.NamespacedName) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.signalled[key]
}

// clear drops all state for key (called once the VM has resumed).
func (w *wakeRegistry) clear(key types.NamespacedName) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clearLocked(key)
}

func (w *wakeRegistry) clearLocked(key types.NamespacedName) {
	if ip, ok := w.ipByKey[key]; ok {
		keys := slices.DeleteFunc(w.keysByIP[ip], func(candidate types.NamespacedName) bool { return candidate == key })
		if len(keys) == 0 {
			delete(w.keysByIP, ip)
		} else {
			w.keysByIP[ip] = keys
		}
	}
	delete(w.ipByKey, key)
	delete(w.objByKey, key)
	delete(w.signalled, key)
}

// ScaleToZero bundles the wake registry, the idle detector, and the packet
// source into the optional feature attached to the reconciler as SZ.
type ScaleToZero struct {
	reg      *wakeRegistry
	stats    linkStatsFunc
	src      PacketSource
	interval time.Duration

	mu      sync.Mutex
	samples map[types.NamespacedName]idleSample
}

type idleSample struct {
	uid        types.UID
	pid        int64
	generation int64
	bytes      uint64
	since      time.Time
}

func newScaleToZero(stats linkStatsFunc, src PacketSource, interval time.Duration, bufSize int) *ScaleToZero {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &ScaleToZero{
		reg:      newWakeRegistry(bufSize),
		stats:    stats,
		src:      src,
		interval: interval,
		samples:  map[types.NamespacedName]idleSample{},
	}
}

// observe samples iface's byte counter and reports whether the VM has seen no
// traffic for at least idleTimeout. Any change resets the idle clock, so a
// freshly-resumed VM (no prior sample) always gets a full idleTimeout of grace —
// this is the anti-thrash hysteresis.
//
// ASSUMPTION (validate on cluster): byte-idle suspends a VM holding an idle-but-
// open connection (long-poll, pooled DB conn), which the resume must transparently
// re-establish or the connection breaks. Combining with the guest CPU-idle signal
// is an open design question; not built here.
func (s *ScaleToZero) observe(vm *impdevv1alpha1.ImpVM, iface string, idleTimeout time.Duration, now time.Time) (idle bool, lastActivity time.Time, err error) {
	key := client.ObjectKeyFromObject(vm)
	b, err := s.stats(iface)
	if err != nil {
		return false, time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.samples[key]
	// A name and even a TAP counter can be reused by another process.
	if !ok || prev.uid != vm.UID || prev.pid != vm.Status.RuntimePID || prev.generation != vm.Generation || b != prev.bytes {
		s.samples[key] = idleSample{uid: vm.UID, pid: vm.Status.RuntimePID, generation: vm.Generation, bytes: b, since: now}
		return false, now, nil
	}
	return now.Sub(prev.since) >= idleTimeout, prev.since, nil
}

// idleTimeoutOrDefault resolves the effective idle window for a VM.
func idleTimeoutOrDefault(vm *impdevv1alpha1.ImpVM) time.Duration {
	if vm.Spec.IdleTimeout != nil && vm.Spec.IdleTimeout.Duration > 0 {
		return vm.Spec.IdleTimeout.Duration
	}
	return defaultIdleTimeout
}
