//go:build linux

package noderuntime

import (
	"context"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/syscode-labs/imp/internal/agent/network"
	"github.com/syscode-labs/imp/internal/runtimeapi"
)

// wakeHits records destination IPs of inbound IPv4 frames observed in the
// runtime's network namespace (the host netns, where the impbr-* bridges and
// VM TAPs live). Notify one waiting agent when the batch becomes nonempty.
type wakeHits struct {
	mu        sync.Mutex
	hits      map[string]bool
	neighbors map[network.NeighborRequest]bool
	ready     chan struct{}
}

func (w *wakeHits) addNeighbor(n network.NeighborRequest) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.neighbors == nil {
		w.neighbors = make(map[network.NeighborRequest]bool)
	}
	w.neighbors[n] = true
	w.notifyLocked()
}

func (w *wakeHits) add(ip string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.hits[ip] = true
	w.notifyLocked()
}

func (w *wakeHits) notifyLocked() {
	if w.ready != nil {
		close(w.ready)
		w.ready = nil
	}
}

// Wait at most one second so a disconnected client cannot strand an RPC.
func (w *wakeHits) take(ctx context.Context) (runtimeapi.WakeHitsReply, error) {
	w.mu.Lock()
	if len(w.hits) == 0 && len(w.neighbors) == 0 {
		if w.ready == nil {
			w.ready = make(chan struct{})
		}
		ready := w.ready
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return runtimeapi.WakeHitsReply{}, ctx.Err()
		case <-time.After(time.Second):
			return runtimeapi.WakeHitsReply{}, nil
		case <-ready:
		}
		w.mu.Lock()
	}
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return runtimeapi.WakeHitsReply{}, err
	}
	ips := make([]string, 0, len(w.hits))
	for ip := range w.hits {
		ips = append(ips, ip)
	}
	clear(w.hits)
	batch := runtimeapi.WakeHitsReply{IPs: ips}
	for req := range w.neighbors {
		batch.Neighbors = append(batch.Neighbors, req)
	}
	clear(w.neighbors)
	return batch, nil
}

func htons16(v uint16) uint16 { return v<<8 | v>>8 }

// startHostWakeCapture opens one AF_PACKET socket bound to ETH_P_ALL in the
// runtime's network namespace and records each inbound IPv4 frame's
// destination IP into hits until ctx is cancelled.
//
// The socket MUST use ETH_P_ALL rather than ETH_P_IP: a specific EtherType
// registers in the kernel's ptype_base hash, which a bridged device's
// rx_handler (br_handle_frame, RX_HANDLER_CONSUMED) never reaches. Only
// ptype_all (protocol 0) is consulted before the rx_handler, so it is the only
// way to see frames switched onto an impbr-* bridge. IPv4 filtering therefore
// happens in userspace. Do not "simplify" this back to ETH_P_IP — it silently
// stops seeing all bridged VM traffic (see the longer analysis in
// internal/agent/scaletozero_linux.go and imp#35).
func startHostWakeCapture(ctx context.Context, hits *wakeHits) error {
	log := logf.Log.WithName("wake-capture")
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(htons16(unix.ETH_P_ALL)))
	if err != nil {
		log.Error(err, "wake-capture: failed to open AF_PACKET socket in host netns; wake-on-traffic is unavailable on this node")
		return err
	}
	log.Info("wake-capture: AF_PACKET socket open in host netns, capturing inbound IPv4 frames")
	go func() {
		<-ctx.Done()
		_ = unix.Close(fd)
	}()
	buf := make([]byte, 65536)
	go func() {
		for {
			n, from, err := unix.Recvfrom(fd, buf, 0)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			// Frames include the 14-byte Ethernet header; filter to IPv4 via
			// the EtherType at bytes 12..14 and read the destination IPv4
			// address at bytes 30..34 (eth[14] + ipv4[16..20]).
			if n < 34 {
				continue
			}
			if ethType := uint16(buf[12])<<8 | uint16(buf[13]); ethType != unix.ETH_P_IP {
				if req, ok := network.GuestNeighborRequest(buf[:n], from); ok {
					hits.addNeighbor(req)
				}
				continue
			}
			hits.add(net.IP(buf[30:34]).String())
		}
	}()
	return nil
}

// backendWakeState holds the lazy capture state that only exists on Linux.
type backendWakeState struct {
	hits   *wakeHits
	cancel context.CancelFunc
}

// Retry capture setup on the next call if the host socket was unavailable.
func wakeStateOf(b *Backend) (*backendWakeState, error) {
	b.wakeMu.Lock()
	defer b.wakeMu.Unlock()
	if state, ok := b.wakeHitsState.(*backendWakeState); ok {
		return state, nil
	}
	state := &backendWakeState{hits: &wakeHits{hits: map[string]bool{}}}
	ctx, cancel := context.WithCancel(context.Background())
	if err := startHostWakeCapture(ctx, state.hits); err != nil {
		cancel()
		return nil, err
	}
	state.cancel = cancel
	b.wakeHitsState = state
	return state, nil
}

// WakeHits waits for the next host traffic batch or returns queued hits immediately.
func (b *Backend) WakeHits(ctx context.Context) ([]string, error) {
	batch, err := b.WakeBatch(ctx)
	return batch.IPs, err
}

// WakeBatch keeps bridge-scoped requests separate from legacy IPv4 hits.
func (b *Backend) WakeBatch(ctx context.Context) (runtimeapi.WakeHitsReply, error) {
	if b.WakeHitsFunc != nil {
		ips, err := b.WakeHitsFunc(ctx)
		return runtimeapi.WakeHitsReply{IPs: ips}, err
	}
	state, err := wakeStateOf(b)
	if err != nil {
		return runtimeapi.WakeHitsReply{}, err
	}
	return state.hits.take(ctx)
}
