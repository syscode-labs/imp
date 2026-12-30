package runtimeapi

import (
	"context"
	"testing"

	"github.com/syscode-labs/imp/internal/agent/network"
)

type neighborBackend struct {
	BackendFuncs
	calls int
}

func (b *neighborBackend) WakeBatch(context.Context) (WakeHitsReply, error) {
	b.calls++
	if b.calls > 1 {
		return WakeHitsReply{}, nil
	}
	return WakeHitsReply{Neighbors: []network.NeighborRequest{{Bridge: "impbr-test", Target: "192.0.2.2"}}}, nil
}

func TestNeighborOnlyBatchReplaysUntilAcknowledged(t *testing.T) {
	backend := &neighborBackend{}
	s := rpcService{backend: backend}
	read := func(ack uint64) WakeHitsReply {
		var reply WakeHitsReply
		if err := s.WakeHits(WakeHitsArgs{Replay: true, Ack: ack}, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	first := read(0)
	if first.Sequence == 0 || len(first.IPs) != 0 || len(first.Neighbors) != 1 {
		t.Fatalf("lost bridge scope: %+v", first)
	}
	retry := read(0)
	if retry.Sequence != first.Sequence || len(retry.Neighbors) != 1 || retry.Neighbors[0] != first.Neighbors[0] || backend.calls != 1 {
		t.Fatalf("bad replay: %+v", retry)
	}
	if last := read(first.Sequence); len(last.Neighbors) != 0 || len(last.IPs) != 0 || backend.calls != 2 {
		t.Fatalf("bad ack: %+v", last)
	}
}
