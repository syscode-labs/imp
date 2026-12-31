//go:build e2e

package e2e

import (
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/syscode-labs/imp/test/utils"
)

// Keep the process deadline and the kubectl wait in sync. The default
// command runner stops after one minute even if kubectl is still watching.
func runRestoreKubectl(limit time.Duration, args ...string) error {
	argv := append([]string{"--context", "kind-imp-e2e"}, args...)
	_, err := utils.RunWithTimeout(limit, exec.Command("kubectl", append(argv, "--timeout="+limit.String())...))
	return err
}

// This proof uses a new caller for the cold case. Reading /proc/net/arp
// observes the cache without causing an address lookup.
func verifyNeighborWake(target, ip, warm, senderManifest string, restartAgent func()) {
	addr, err := netip.ParseAddr(ip)
	Expect(err).NotTo(HaveOccurred())
	Expect(addr.Is4()).To(BeTrue())

	const cold = "e2e-sz-cold"
	readBoot := func(vm string) string {
		var id string
		Eventually(func(g Gomega) {
			code, out, err := execInVM(vm, "/bin/cat", "/proc/sys/kernel/random/boot_id")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeZero(), out)
			id = strings.TrimSpace(out)
			g.Expect(id).To(MatchRegexp("^[0-9a-f-]{36}$"))
		}, "90s", "2s").Should(Succeed())
		return id
	}
	phase := func(want string) {
		// TAP traffic can restart the idle window. Watch the actual transition
		// with the restore fixture ceiling for suspension only.
		limit := 2 * time.Minute
		if want == "Suspended" {
			limit = 4 * time.Minute
		}
		start := time.Now()
		Expect(runRestoreKubectl(limit, "wait", "impvm/"+target, "-n", "default",
			"--for=jsonpath={.status.phase}="+want)).To(Succeed())
		got, current := vmPhaseAndIP(NewWithT(GinkgoT()), target)
		Expect(got).To(Equal(want))
		Expect(current).To(Equal(ip))
		GinkgoWriter.Printf("Observed %s at original address after %s of phase wait\n", want, time.Since(start))
		if want == "Running" {
			verifyRestoredProcess(target)
		}
	}

	By("serving the original guest boot ID from tmpfs on the target")
	boot := readBoot(target)
	warmID := readBoot(warm)
	markSender := func(name string) {
		code, out, err := execInVM(name, "/bin/sh", "-ec", "test ! -e /imp-caller && cat /proc/sys/kernel/random/boot_id > /imp-caller && sync")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
	}
	checkSender := func(name, id string) {
		code, out, err := execInVM(name, "/bin/cat", "/imp-caller")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		Expect(strings.TrimSpace(out)).To(Equal(id))
	}
	markSender(warm)
	code, out, err := execInVM(target, "/bin/sh", "-ec", `mkdir -p /run/imp-wake
for name in ready warm cold burst-a burst-b limited selector; do
  cat /proc/sys/kernel/random/boot_id > "/run/imp-wake/$name"
done
cat > /run/imp-wake/nginx.conf <<'CONF'
worker_processes 1;
pid /run/imp-wake/nginx.pid;
error_log /run/imp-wake/errors;
events { worker_connections 32; }
http {
  log_format hit '$uri';
  access_log /run/imp-wake/access hit;
  server { listen 8080; root /run/imp-wake; }
}
CONF
/usr/sbin/nginx -c /run/imp-wake/nginx.conf`)
	Expect(err).NotTo(HaveOccurred())
	Expect(code).To(BeZero(), out)
	request := func(sender, path string) (int32, string, error) {
		return execInVM(sender, "/bin/busybox", "wget", "-T", "12", "-q", "-O", "-", "http://"+ip+":8080/"+path)
	}
	By("warming only the original caller while the target is running")
	Eventually(func(g Gomega) {
		code, out, err := request(warm, "ready")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(code).To(BeZero(), out)
		g.Expect(strings.TrimSpace(out)).To(Equal(boot))
	}, "45s", "2s").Should(Succeed())
	_, err = utils.Run(exec.Command("kubectl", "patch", "impvm", target, "-n", "default", "--type=merge", "-p", `{"spec":{"desiredState":"ScaleToZero"}}`))
	Expect(err).NotTo(HaveOccurred())

	checkNeighbor := func(sender string, expectCached bool) {
		code, out, err := execInVM(sender, "/bin/cat", "/proc/net/arp")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		cached := false
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 4 && fields[0] == ip {
				Expect(fields[2]).To(Equal("0x2"), "incomplete or static neighbor entry")
				cached = true
			}
		}
		Expect(cached).To(Equal(expectCached))
		current, observed := vmPhaseAndIP(NewWithT(GinkgoT()), target)
		Expect(current).To(Equal("Suspended"))
		Expect(observed).To(Equal(ip))
	}
	attempt := func(sender, path string, expectCached bool) {
		By("checking the " + path + " sender's neighbor table before its only application request")
		checkNeighbor(sender, expectCached)
		start := time.Now()
		code, out, err := request(sender, path)
		elapsed := time.Since(start)
		GinkgoWriter.Printf("%s cached=%t first HTTP result exit=%d transportOK=%t markerOK=%t elapsed=%s\n", path, expectCached, code, err == nil, strings.TrimSpace(out) == boot, elapsed)
		// Check the outcome of the one attempt separately from eventual VM state.
		// Never retry the application request, even if the original response was lost.
		phase("Running")
		Expect(readBoot(target)).To(Equal(boot))
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		Expect(strings.TrimSpace(out)).To(Equal(boot))
		Expect(elapsed).To(BeNumerically("<", 20*time.Second))
		code, out, err = execInVM(target, "/bin/cat", "/run/imp-wake/access")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		count := 0
		for _, route := range strings.Fields(out) {
			if route == "/"+path {
				count++
			}
		}
		Expect(count).To(Equal(1), "expected exactly one application request")
		GinkgoWriter.Printf("%s matched original boot marker, application request count=%d\n", path, count)
	}

	phase("Suspended")
	attempt(warm, "warm", true)
	phase("Suspended")
	By("starting another caller with the same image and a fresh writable disk")
	manifest := strings.Replace(senderManifest, warm, cold, 1)
	Expect(manifest).To(ContainSubstring("alpine:3.21"))
	apply := exec.Command("kubectl", "create", "-f", "-")
	apply.Stdin = strings.NewReader(manifest)
	_, err = utils.Run(apply)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "impvm", cold, "-n", "default", "--ignore-not-found"))
	})
	Eventually(func(g Gomega) {
		got, current := vmPhaseAndIP(g, cold)
		g.Expect(got).To(Equal("Running"))
		g.Expect(current).NotTo(BeEmpty())
		g.Expect(current).NotTo(Equal(ip))
	}, "3m", "2s").Should(Succeed())
	coldID := readBoot(cold)
	Expect(coldID).NotTo(BeElementOf(boot, warmID))
	markSender(cold)
	checkSender(cold, coldID)
	checkSender(warm, warmID)
	GinkgoWriter.Println("Same-image callers retained distinct disk markers")
	attempt(cold, "cold", false)

	phase("Suspended")
	By("replacing only the agent while the guest sleeps and reconnecting to both callers")
	restartAgent()
	Expect(readBoot(warm)).To(Equal(warmID))
	Expect(readBoot(cold)).To(Equal(coldID))
	checkSender(warm, warmID)
	checkSender(cold, coldID)
	current, observed := vmPhaseAndIP(NewWithT(GinkgoT()), target)
	Expect(current).To(Equal("Suspended"))
	Expect(observed).To(Equal(ip))
	By("releasing two independent HTTP clients together after reconnect")
	simultaneousWake(warm, cold, boot, request)
	phase("Running")
	Expect(readBoot(target)).To(Equal(boot))
	code, out, err = execInVM(target, "/bin/cat", "/run/imp-wake/access")
	Expect(err).NotTo(HaveOccurred())
	Expect(code).To(BeZero(), out)
	for _, route := range []string{"/warm", "/cold", "/burst-a", "/burst-b"} {
		hits := 0
		for _, line := range strings.Fields(out) {
			if line == route {
				hits++
			}
		}
		Expect(hits).To(Equal(1), route)
	}
	GinkgoWriter.Println("Reconnected callers reached original boot, one application log entry per route")

	verifyQueued := func(route string, release func()) {
		queuedWake(target, warm, boot, route, request, release)
		phase("Running")
		Expect(readBoot(target)).To(Equal(boot))
		code, out, err := execInVM(target, "/bin/cat", "/run/imp-wake/access")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		hits := 0
		for _, line := range strings.Fields(out) {
			if line == "/"+route {
				hits++
			}
		}
		Expect(hits).To(Equal(1), route)
		GinkgoWriter.Printf("%s matched original boot marker, application request count=1\n", route)
	}

	phase("Suspended")
	By("holding a wake while both running callers occupy all available slots")
	setWakeLimit(2)
	verifyQueued("limited", func() { setWakeLimit(3) })

	phase("Suspended")
	By("holding a wake with a free slot until the original node regains its required label")
	setWakeLabel(false)
	verifyQueued("selector", func() { setWakeLabel(true) })

	By("distinguishing a single ICMP echo from the wake it triggers")
	count := func(vm, field string) uint64 {
		code, out, err := execInVM(vm, "/bin/cat", "/proc/net/snmp")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		n, err := icmpEchoCount(out, field)
		Expect(err).NotTo(HaveOccurred())
		return n
	}
	// Guest exec uses VSOCK. Counter reads do not send overlay traffic.
	ping := func() bool {
		sent := count(warm, "OutEchos")
		code, out, err := execInVM(warm, "/bin/ping", "-c", "1", "-W", "3", ip)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeElementOf(int32(0), int32(1)), out)
		Expect(count(warm, "OutEchos")).To(Equal(sent + 1))
		return code == 0
	}
	control := func() uint64 {
		before := count(target, "InEchos")
		Expect(ping()).To(BeTrue(), "running guest must reply to the control echo")
		after := count(target, "InEchos")
		Expect(after).To(Equal(before + 1))
		return after
	}

	baseline := control()
	phase("Suspended")
	checkNeighbor(warm, true)
	replied := ping()
	GinkgoWriter.Printf("Single echo to suspended guest: sent=1 reply=%t\n", replied)
	phase("Running")
	Expect(readBoot(target)).To(Equal(boot))
	received := count(target, "InEchos") - baseline
	Expect(received).To(BeNumerically("<=", 1))
	if replied {
		Expect(received).To(Equal(uint64(1)))
	}
	control()
	GinkgoWriter.Printf("Single echo wake: original boot and IP, received=%d reply=%t controls=2/2\n", received, replied)
}

// Only called after verifying the disposable Kind context and node.
// Create fails if a profile already exists. Never adopt an existing profile.
func createWakeProfile() {
	cmd := exec.Command("kubectl", "--context", "kind-imp-e2e", "create", "-f", "-")
	cmd.Stdin = strings.NewReader(`
apiVersion: imp.dev/v1alpha1
kind: ClusterImpNodeProfile
metadata:
  name: imp-e2e-control-plane
spec:
  maxImpVMs: 3
  vcpuCapacity: 3
  memoryMiB: 2048
`)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		_, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "delete",
			"clusterimpnodeprofile", "imp-e2e-control-plane", "--timeout=30s"))
		Expect(err).NotTo(HaveOccurred())
	})
}

// Only the manual wake review uses this label on its disposable Kind node.
const wakeLabel = "e2e.imp.dev/wake"

func setWakeLabel(present bool) {
	assignment := wakeLabel + "-"
	if present {
		assignment = wakeLabel + "="
	}
	_, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "label",
		"node", "imp-e2e-control-plane", assignment))
	Expect(err).NotTo(HaveOccurred())
}

func setWakeLimit(slots int) {
	_, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "patch",
		"clusterimpnodeprofile", "imp-e2e-control-plane", "--type=merge", "-p",
		fmt.Sprintf(`{"spec":{"maxImpVMs":%d}}`, slots)))
	Expect(err).NotTo(HaveOccurred())
}

func queuedWake(target, warm, boot, route string, request func(string, string) (int32, string, error), release func()) {
	type result struct {
		code    int32
		out     string
		err     error
		elapsed time.Duration
	}
	start := time.Now()
	response := make(chan result, 1)
	go func() {
		code, out, err := request(warm, route)
		response <- result{code, out, err, time.Since(start)}
	}()
	queued := func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "get", "impvm", target,
			"-n", "default", "-o", `jsonpath={.status.phase}/{.status.resumeRequest.nodeName}/{.status.runtimePID}`))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal("Suspended/imp-e2e-control-plane/"))
		g.Expect(response).To(BeEmpty())
	}
	Eventually(queued, "5s", "200ms").Should(Succeed())
	firstObserved := time.Since(start)
	// Observe a full two-second admission retry before lifting either constraint.
	Consistently(queued, "2300ms", "250ms").Should(Succeed())
	GinkgoWriter.Printf("%s stayed suspended with a pending request and no reported PID\n", route)
	updateStart := time.Since(start)
	release()
	reopened := time.Since(start)
	var reply result
	select {
	case reply = <-response:
	case <-time.After(20 * time.Second):
		Fail("timed out waiting for queued wake response")
	}
	// The client can finish while kubectl is still waiting for acknowledgement.
	elapsed := reply.elapsed
	GinkgoWriter.Printf("%s observations since request launch: queue=%s updateAck=%s response=%s updateStart=%s\n", route, firstObserved, reopened, elapsed, updateStart)
	GinkgoWriter.Printf("%s wake HTTP exit=%d transportOK=%t markerOK=%t elapsed=%s\n", route, reply.code, reply.err == nil, strings.TrimSpace(reply.out) == boot, elapsed)
	Expect(elapsed).To(BeNumerically(">=", updateStart), "queued client returned before release started")
	Expect(reply.err).NotTo(HaveOccurred())
	Expect(reply.code).To(BeZero(), reply.out)
	Expect(strings.TrimSpace(reply.out)).To(Equal(boot))
	Expect(elapsed).To(BeNumerically("<", 20*time.Second))
}

// Limit fault injection to the disposable workflow's single node. The
// runtime and its VMs stay running. Only the agent pod is replaced.
func replaceTestAgent(node, old string) {
	Expect(node).To(Equal("imp-e2e-control-plane"))
	Expect(old).NotTo(BeEmpty())
	const contextName = "kind-imp-e2e"
	selected, err := utils.Run(exec.Command("kubectl", "config", "current-context"))
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(selected)).To(Equal(contextName))
	Expect(agentPodOnNode(node)).To(Equal(old))
	Expect(runRestoreKubectl(90*time.Second, "delete", "pod", old, "-n", namespace)).To(Succeed())
	var next string
	Eventually(func(g Gomega) {
		next = agentPodOnNode(node)
		g.Expect(next).NotTo(BeEmpty())
		g.Expect(next).NotTo(Equal(old))
	}, "90s", "2s").Should(Succeed())
	Expect(runRestoreKubectl(90*time.Second, "wait", "--for=condition=Ready", "pod/"+next, "-n", namespace)).To(Succeed())
	forwardGuestAPI(next)
}

func simultaneousWake(warm, cold, boot string, request func(string, string) (int32, string, error)) {
	Expect(warm).NotTo(Equal(cold))
	type result struct {
		path    string
		code    int32
		body    string
		err     error
		elapsed time.Duration
	}
	start := make(chan struct{})
	responses := make(chan result, 2)
	for sender, path := range map[string]string{warm: "burst-a", cold: "burst-b"} {
		go func() {
			<-start
			before := time.Now()
			code, body, err := request(sender, path)
			responses <- result{path, code, body, err, time.Since(before)}
		}()
	}
	close(start)
	pair := []result{<-responses, <-responses}
	for _, r := range pair {
		GinkgoWriter.Printf("%s first HTTP result exit=%d transportOK=%t markerOK=%t elapsed=%s\n", r.path, r.code, r.err == nil, strings.TrimSpace(r.body) == boot, r.elapsed)
	}
	for _, r := range pair {
		Expect(r.err).NotTo(HaveOccurred())
		Expect(r.code).To(BeZero(), r.body)
		Expect(strings.TrimSpace(r.body)).To(Equal(boot))
		Expect(r.elapsed).To(BeNumerically("<", 20*time.Second))
	}
}

// Linux adds fields between kernel versions. A missing counter is not zero.
func icmpEchoCount(snmp, field string) (uint64, error) {
	lines := strings.Split(snmp, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "Icmp:") || i+1 == len(lines) {
			continue
		}
		names, values := strings.Fields(line), strings.Fields(lines[i+1])
		index := slices.Index(names, field)
		if index > 0 && len(values) == len(names) && values[0] == "Icmp:" {
			return strconv.ParseUint(values[index], 10, 64)
		}
		break
	}
	return 0, fmt.Errorf("missing ICMP counter %s", field)
}

func TestICMPEchoCount(t *testing.T) {
	const sample = "Ip: InReceives OutRequests\nIp: 142 190\nIcmp: InEchos InEchoReps OutEchos OutEchoReps\nIcmp: 0 20 21 22\nIcmpMsg: InType8\nIcmpMsg: 99\n"
	for field, want := range map[string]uint64{"InEchos": 0, "OutEchos": 21} {
		got, err := icmpEchoCount(sample, field)
		if err != nil || got != want {
			t.Fatalf("%s: got %d, %v, want %d", field, got, err, want)
		}
	}
	for _, bad := range []string{"", "Icmp: InEchos\nIcmp: 2", "Icmp: OutEchos\nIcmpMsg: 4", "Icmp: OutEchos InMsgs\nIcmp: 0", "Icmp: OutEchos\nIcmp: invalid"} {
		if _, err := icmpEchoCount(bad, "OutEchos"); err == nil {
			t.Errorf("accepted missing or invalid counter in %q", bad)
		}
	}
}
