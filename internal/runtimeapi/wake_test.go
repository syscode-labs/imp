package runtimeapi_test

import (
	"bytes"
	"context"
	"encoding/gob"
	"net/rpc"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syscode-labs/imp/internal/runtimeapi"
)

func TestWakeHitsRollingUpgrade(t *testing.T) {
	type legacyReply struct{ IPs []string }
	transfer := func(from, to any) {
		t.Helper()
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(from); err != nil {
			t.Fatal(err)
		}
		if err := gob.NewDecoder(&buf).Decode(to); err != nil {
			t.Fatal(err)
		}
	}

	var args runtimeapi.WakeHitsArgs
	transfer(runtimeapi.Empty{}, &args)
	if args.Replay || args.Ack != 0 {
		t.Fatal("legacy agent opted into replay")
	}
	transfer(runtimeapi.WakeHitsArgs{Replay: true, Ack: 1}, &runtimeapi.Empty{})
	var old legacyReply
	transfer(runtimeapi.WakeHitsReply{IPs: []string{"target"}, Sequence: 1}, &old)
	var current runtimeapi.WakeHitsReply
	transfer(old, &current)
	if current.Sequence != 0 || len(current.IPs) != 1 || current.IPs[0] != "target" {
		t.Fatalf("legacy reply lost: %+v", current)
	}
}

func TestWakeHitsDisconnectedReader(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	hit := make(chan struct{})
	deliver := sync.OnceFunc(func() { close(hit) })
	defer deliver()
	var reads atomic.Int32
	server := runtimeapi.NewServer(runtimeapi.BackendFuncs{
		WakeHitsFunc: func(context.Context) ([]string, error) {
			if reads.Add(1) == 1 {
				close(started)
				<-hit
				return []string{"one-hit"}, nil
			}
			return nil, nil
		},
	})
	dir, err := os.MkdirTemp("/tmp", "imp-wake-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "runtime.sock")
	if err := server.Start(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	first, err := rpc.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	first.Go("Runtime.WakeHits", runtimeapi.WakeHitsArgs{Replay: true}, &runtimeapi.WakeHitsReply{}, nil)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("runtime did not start waiting for traffic")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	deliver()
	next := runtimeapi.NewClient(socket)
	read := func(ack uint64) runtimeapi.WakeHitsReply {
		result, err := next.NextWakeHits(t.Context(), ack)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	batch := read(0)
	if len(batch.IPs) != 1 || batch.IPs[0] != "one-hit" || batch.Sequence == 0 {
		t.Fatalf("lost single hit from disconnected reader: %+v", batch)
	}
	if retry := read(0); retry.Sequence != batch.Sequence || len(retry.IPs) != 1 || reads.Load() != 1 {
		t.Fatalf("unexpected retry: %+v", retry)
	}
	if got := read(batch.Sequence); len(got.IPs) != 0 || reads.Load() != 2 {
		t.Fatalf("acknowledged batch replayed: %+v", got)
	}
}
