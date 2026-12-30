//go:build e2e

package e2e

import (
	"net/netip"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/syscode-labs/imp/test/utils"
)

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
		Eventually(func(g Gomega) {
			got, current := vmPhaseAndIP(g, target)
			g.Expect(got).To(Equal(want))
			g.Expect(current).To(Equal(ip))
		}, "2m", "2s").Should(Succeed())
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
for name in ready warm cold burst-a burst-b; do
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

	attempt := func(sender, path string, expectCached bool) {
		By("checking the " + path + " sender's neighbor table before its only application request")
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
		start := time.Now()
		code, out, err = request(sender, path)
		elapsed := time.Since(start)
		GinkgoWriter.Printf("%s cached=%t first HTTP result exit=%d transportOK=%t markerOK=%t elapsed=%s\n", path, cached, code, err == nil, strings.TrimSpace(out) == boot, elapsed)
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
	_, err = utils.Run(exec.Command("kubectl", "--context", contextName, "delete", "pod", old, "-n", namespace, "--timeout=90s"))
	Expect(err).NotTo(HaveOccurred())
	var next string
	Eventually(func(g Gomega) {
		next = agentPodOnNode(node)
		g.Expect(next).NotTo(BeEmpty())
		g.Expect(next).NotTo(Equal(old))
	}, "90s", "2s").Should(Succeed())
	_, err = utils.Run(exec.Command("kubectl", "--context", contextName, "wait", "--for=condition=Ready", "pod/"+next, "-n", namespace, "--timeout=90s"))
	Expect(err).NotTo(HaveOccurred())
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
