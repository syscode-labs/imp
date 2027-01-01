//go:build linux

package network

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Capture only the commands emitted by the manager. Never touch the host firewall.
func recordFirewall(t *testing.T, backend string) func() string {
	t.Helper()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "commands")
	tool := "iptables"
	if backend == "nftables" {
		tool = "nft"
	}
	const script = `#!/bin/sh
echo "$*" >> "$TRACE"
case "$*" in
 *"$BLOCK_ADD"*) if [ -n "$BLOCK_ADD" ]; then echo 1 > "$TRACE.ready"; read -r _ < "$TRACE.fifo"; fi ;;
esac
case "$*" in
 *"$FAIL_HOOK"*) if [ -n "$FAIL_HOOK" ]; then exit 2; fi ;;
esac
case "$*" in
 "-a list chain ip imp_sandbox_fw sb_"*)
   if [ "$PRESENT" = yes ]; then
     echo "ip daddr 192.0.2.1 counter packets 3 bytes 144 drop # handle 12"
     echo "ip daddr 198.51.100.0/24 drop # handle 13"
   fi ;;
 "-a list chain ip imp_sandbox_fw "*)
   echo "ip saddr 192.0.2.0/24 jump other # handle 1"
   echo "ip saddr 192.0.2.0/24 jump sb_192_0_2_0_240 # handle 2"
   if [ "$PRESENT" = yes ]; then
     echo "ip saddr 192.0.2.0/24 jump sb_192_0_2_0_24 # handle 3"
   fi ;;
 *"-C "*|*"-L "*) [ "$PRESENT" = yes ] || exit 1 ;;
 *"-S "*)
   if [ "$PRESENT" = yes ]; then
     echo "-A IMP_SB_192_0_2_0_24 -d 192.0.2.1/32 -j DROP"
     echo "-A IMP_SB_192_0_2_0_24 -d 198.51.100.0/24 -j DROP"
   fi ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TRACE", logFile)
	t.Setenv("FAIL_HOOK", "")
	t.Setenv("BLOCK_ADD", "")
	t.Setenv("PRESENT", "")
	return func() string {
		b, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func TestCancelRunningDenyThenRetry(t *testing.T) {
	for _, backend := range []string{"nftables", "iptables"} {
		t.Run(backend, func(t *testing.T) {
			trace := recordFirewall(t, backend)
			t.Setenv("PRESENT", "yes")
			const subnet, target = "192.0.2.0/24", "203.0.113.0/24"
			t.Setenv("BLOCK_ADD", target)
			// Keep the gate open through cancellation so EOF cannot release
			// the shell builtin. No other process inherits the output pipe.
			pipe := func(suffix string) *os.File {
				path := os.Getenv("TRACE") + suffix
				require.NoError(t, syscall.Mkfifo(path, 0600))
				f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
				require.NoError(t, err)
				t.Cleanup(func() { _ = f.Close() })
				return f
			}
			ready := pipe(".ready")
			pipe(".fifo")
			m := NewLinuxNetManager()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- m.AddEgressDeny(ctx, subnet, []string{target}) }()
			require.NoError(t, ready.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, err := ready.Read(make([]byte, 1))
			require.NoError(t, err)
			cancel()
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("add ignored cancellation")
			}
			before := trace()
			require.Equal(t, 1, strings.Count(before, target))
			t.Setenv("BLOCK_ADD", "")
			require.NoError(t, m.AddEgressDeny(t.Context(), subnet, []string{target}))
			retry := trace()[len(before):]
			require.Contains(t, retry, target)
			require.NotContains(t, trace(), " -D ")
			require.NotContains(t, trace(), "delete rule")
		})
	}
}

func TestEgressDenyBeforeAndAfterDNAT(t *testing.T) {
	for _, backend := range []string{"nftables", "iptables"} {
		t.Run(backend, func(t *testing.T) {
			trace := recordFirewall(t, backend)
			m := NewLinuxNetManager()
			const subnet = "192.0.2.0/24"
			deny := []string{"192.0.2.1/32", "192.0.2.1/32"}
			if err := m.EnsureEgressDeny(t.Context(), subnet, deny); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PRESENT", "yes")
			if err := m.EnsureEgressDeny(t.Context(), subnet, deny); err != nil {
				t.Fatal(err)
			}
			if err := m.EnsureEgressDeny(t.Context(), subnet, nil); err != nil {
				t.Fatal(err)
			}
			got := trace()
			once := func(cmd string) {
				t.Helper()
				if n := strings.Count("\n"+got, "\n"+cmd+"\n"); n != 1 {
					t.Errorf("got %d instances of %q, want one", n, cmd)
				}
			}
			if backend == "nftables" {
				const table = "ip imp_sandbox_fw "
				if !strings.Contains(got, "add chain "+table+"prerouting { type filter hook prerouting priority -150; }") {
					t.Error("no hook before destination NAT")
				}
				for _, hook := range []string{"prerouting", "forward"} {
					once("add rule " + table + hook + " ip saddr 192.0.2.0/24 jump sb_192_0_2_0_24")
					once("delete rule " + table + hook + " handle 3")
				}
				once("add rule " + table + "sb_192_0_2_0_24 ip daddr 192.0.2.1/32 counter drop")
				if strings.Contains(got, "handle 12") {
					t.Error("reconciliation removed the desired host drop")
				}
				once("delete rule " + table + "sb_192_0_2_0_24 handle 13")
				once("flush chain " + table + "sb_192_0_2_0_24 ; delete chain " + table + "sb_192_0_2_0_24")
				return
			}
			const chain = "IMP_SB_192_0_2_0_24"
			for table, hook := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD"} {
				prefix := "-t " + table + " "
				once(prefix + "-N " + chain)
				once(prefix + "-I " + hook + " 1 -s " + subnet + " -j " + chain)
				once(prefix + "-A " + chain + " -d 192.0.2.1/32 -j DROP")
				once(prefix + "-D " + chain + " -d 198.51.100.0/24 -j DROP")
				once(prefix + "-D " + hook + " -s " + subnet + " -j " + chain)
				once(prefix + "-F " + chain)
				once(prefix + "-X " + chain)
			}
		})
	}
}

func TestRetainDropsUntilBothHooksReady(t *testing.T) {
	for _, tc := range []struct{ backend, add, fail string }{
		{"iptables", "-t mangle -A IMP_SB_192_0_2_0_24 -d 203.0.113.0/24", "-t filter -A"},
		{"nftables", "ip daddr 203.0.113.0/24", "-a list chain ip imp_sandbox_fw forward"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			trace := recordFirewall(t, tc.backend)
			t.Setenv("PRESENT", "yes")
			t.Setenv("FAIL_HOOK", tc.fail)
			err := NewLinuxNetManager().EnsureEgressDeny(t.Context(), "192.0.2.0/24", []string{"192.0.2.1/32", "203.0.113.0/24"})
			got := trace()
			if i := strings.Index(got, tc.add); err == nil || i < 0 || strings.Index(got, tc.fail) <= i {
				t.Fatalf("did not reach the second hook after adding the drop: %v\n%s", err, got)
			}
			if strings.Contains(got, " -D ") || strings.Contains(got, "delete rule") {
				t.Fatalf("removed a drop before both hooks were ready:\n%s", got)
			}
		})
	}
}

func TestEgressFailsClosedWithoutPrerouting(t *testing.T) {
	for backend, hook := range map[string]string{"nftables": "prerouting", "iptables": "PREROUTING"} {
		t.Run(backend, func(t *testing.T) {
			recordFirewall(t, backend)
			t.Setenv("FAIL_HOOK", hook)
			if err := NewLinuxNetManager().EnsureEgressDeny(t.Context(), "192.0.2.0/24", []string{"192.0.2.1/32"}); err == nil {
				t.Fatal("accepted an incomplete firewall")
			}
		})
	}
}

func TestAddEgressDenyAdditiveOnly(t *testing.T) {
	for _, backend := range []string{"nftables", "iptables"} {
		t.Run(backend, func(t *testing.T) {
			trace := recordFirewall(t, backend)
			m := NewLinuxNetManager()
			const subnet = "192.0.2.0/24"
			t.Setenv("PRESENT", "yes") // includes a newer drop missing from the request
			const missing = "203.0.113.0/24"
			if err := m.AddEgressDeny(t.Context(), subnet, []string{"192.0.2.1/32", missing, missing}); err != nil {
				t.Fatal(err)
			}
			warm := trace()
			want := 1 // one shared nft chain, two independent iptables chains
			if backend == "iptables" {
				want = 2
			}
			if strings.Count(warm, missing) != want || strings.Contains(warm, "192.0.2.1/32") {
				t.Fatalf("expected only the missing drop in each chain: %s", warm)
			}
			if err := m.AddEgressDeny(t.Context(), subnet, nil); err != nil || trace() != warm {
				t.Fatalf("empty input changed the firewall: %v", err)
			}
			t.Setenv("FAIL_HOOK", missing)
			if err := m.AddEgressDeny(t.Context(), subnet, []string{missing}); err == nil {
				t.Fatal("missing add failure")
			}
			if got := trace(); strings.Contains(got, " -D ") || strings.Contains(got, "delete ") {
				t.Fatalf("additive update pruned a drop: %s", got)
			}
		})
	}
}
