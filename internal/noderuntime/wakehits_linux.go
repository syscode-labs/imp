//go:build linux

package noderuntime

import (
	"context"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// wakeHits records destination IPs of inbound IPv4 frames observed in the
// runtime's network namespace (the host netns, where the impbr-* bridges and
// VM TAPs live). Notify one waiting agent when the batch becomes nonempty.
type wakeHits struct {
	mu    sync.Mutex
	hits  map[string]bool
	ready chan struct{}
}

func (w *wakeHits) add(ip string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.hits[ip] = true
	if w.ready != nil {
		close(w.ready)
		w.ready = nil
	}
}

// Wait at most one second so a disconnected client cannot strand an RPC.
// Existing WakeHits callers and the wire format remain unchanged.
func (w *wakeHits) take(ctx context.Context) ([]string, error) {
	w.mu.Lock()
	if len(w.hits) == 0 {
		if w.ready == nil {
			w.ready = make(chan struct{})
		}
		ready := w.ready
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
			return nil, nil
		case <-ready:
		}
		w.mu.Lock()
	}
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ips := make([]string, 0, len(w.hits))
	for ip := range w.hits {
		ips = append(ips, ip)
	}
	clear(w.hits)
	return ips, nil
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
			n, _, err := unix.Recvfrom(fd, buf, 0)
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
			if ethType := uint16(buf[12])<<8 | uint16(buf[13]); ethType != 0x0800 {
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
	if b.WakeHitsFunc != nil {
		return b.WakeHitsFunc(ctx)
	}
	state, err := wakeStateOf(b)
	if err != nil {
		return nil, err
	}
	return state.hits.take(ctx)
}
