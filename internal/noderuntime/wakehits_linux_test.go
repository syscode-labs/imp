//go:build linux

package noderuntime

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestWakeHitsWaitForTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hits := &wakeHits{hits: map[string]bool{}}
		b := &Backend{wakeHitsState: &backendWakeState{hits: hits}}
		result := make(chan []string, 1)
		go func() {
			ips, err := b.WakeHits(t.Context())
			if err != nil {
				t.Errorf("waiting for hit: %v", err)
			}
			result <- ips
		}()
		synctest.Wait()
		select {
		case <-result:
			t.Fatal("wake call returned before traffic")
		default:
		}
		hits.add("target")
		select {
		case got := <-result:
			if len(got) != 1 || got[0] != "target" {
				t.Fatalf("unexpected wake %v", got)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatal("hit did not wake the waiting agent")
		}
		hits.add("next")
		hits.add("next")
		got, err := b.WakeHits(t.Context())
		if err != nil || len(got) != 1 || got[0] != "next" {
			t.Fatalf("queued batch: %v, %v", got, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := b.WakeHits(ctx); err != context.Canceled {
			t.Fatalf("canceled wait returned %v", err)
		}
		hits.add("pending")
		if _, err := b.WakeHits(ctx); err != context.Canceled {
			t.Fatalf("canceled reader drained a pending batch: %v", err)
		}
		got, err = b.WakeHits(t.Context())
		if err != nil || len(got) != 1 || got[0] != "pending" {
			t.Fatalf("lost queued hit after cancellation: %v, %v", got, err)
		}
		start := time.Now()
		got, err = b.WakeHits(t.Context())
		if err != nil || len(got) != 0 || time.Since(start) <= 0 || time.Since(start) > 5*time.Second {
			t.Fatalf("idle wait: %v, %v, %v", got, err, time.Since(start))
		}
	})
}
