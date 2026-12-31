//go:build linux

package noderuntime

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/syscode-labs/imp/internal/agent/network"
)

func TestNeighborOnlyWakesWaitingRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hits := &wakeHits{hits: map[string]bool{}}
		b := &Backend{wakeHitsState: &backendWakeState{hits: hits}}
		n := network.NeighborRequest{Bridge: "impbr-test", Target: "192.0.2.2"}
		start := time.Now()
		go func() { time.Sleep(time.Millisecond); hits.addNeighbor(n) }()
		r, err := b.WakeBatch(t.Context())
		if err != nil || len(r.IPs) != 0 || len(r.Neighbors) != 1 || r.Neighbors[0] != n || time.Since(start) > 10*time.Millisecond {
			t.Fatalf("missed wake: %+v %v", r, err)
		}
		hits.addNeighbor(n)
		hits.addNeighbor(n)
		hits.add("192.0.2.3")
		r, err = b.WakeBatch(t.Context())
		if err != nil || len(r.IPs) != 1 || len(r.Neighbors) != 1 {
			t.Fatalf("bad mixed batch: %+v %v", r, err)
		}
		hits.addNeighbor(n)
		ips, err := b.WakeHits(t.Context())
		if err != nil || len(ips) != 0 {
			t.Fatalf("legacy reader received unscoped address: %v %v", ips, err)
		}
	})
}
