//go:build e2e

package e2e

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/syscode-labs/imp/test/utils"
)

// A small part of Kind's static Service band leaves a dynamic Service as a control.
const egressServiceRange = "10.96.0.40/29"

var _ = Describe("Guest Service egress", Label("service-egress"), func() {
	It("checks Service, translated Pod and local metadata destinations against guest policy", func() {
		if os.Getenv("IMP_E2E_REAL_AGENT") != "true" || os.Getenv("IMP_E2E_SERVICE_EGRESS") != "true" {
			Skip("requires the disposable service egress job")
		}
		kubectl := func(args ...string) string {
			out, err := utils.Run(exec.Command("kubectl", args...))
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		Expect(kubectl("config", "current-context")).To(Equal("kind-imp-e2e"))
		Expect(kubectl("get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")).To(Equal("imp-e2e-control-plane"))
		create := func(manifest string) {
			cmd := exec.Command("kubectl", "create", "-f", "-")
			cmd.Stdin = strings.NewReader(manifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
		}
		By("creating three disposable Service addresses for the same local CoreDNS health endpoint")
		service := func(name, clusterIP string) string {
			create(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: kube-system
spec:
  clusterIP: %q
  selector:
    k8s-app: kube-dns
  ports:
  - port: 8080
    targetPort: 8080
`, name, clusterIP))
			DeferCleanup(func() { kubectl("delete", "svc", name, "-n", "kube-system", "--ignore-not-found") })
			ip, err := netip.ParseAddr(kubectl("get", "svc", name, "-n", "kube-system", "-o", "jsonpath={.spec.clusterIP}"))
			Expect(err).NotTo(HaveOccurred())
			Expect(ip.Is4()).To(BeTrue())
			return ip.String()
		}
		prefix := netip.MustParsePrefix(egressServiceRange)
		ranged := service("imp-e2e-range", prefix.Addr().Next().String())
		allowed := service("imp-e2e-allow", "")
		denied := service("imp-e2e-deny", "")
		Expect(prefix.Contains(netip.MustParseAddr(ranged))).To(BeTrue())
		Expect(prefix.Contains(netip.MustParseAddr(allowed))).To(BeFalse())
		Expect(allowed).NotTo(Equal(denied))
		const name = "imp-e2e-egress"
		By("checking the runtime network tools before either guest image is built")
		runtimePod := kubectl("get", "pods", "-n", namespace, "-l", "app.kubernetes.io/component=runtime", "-o", "jsonpath={.items[0].metadata.name}")
		Expect(runtimePod).NotTo(BeEmpty())
		runtimeExec := func(args ...string) string {
			return kubectl(append([]string{"exec", "-n", namespace, runtimePod, "--"}, args...)...)
		}
		checkRuntimeTools := func() string {
			for _, cmd := range [][]string{{"ip"}, {"/bin/busybox", "ip"}} {
				out := runtimeExec(append(cmd, "-4", "addr", "show", "dev", "lo")...)
				_, err := localHealthURL(out, metadataIP)
				Expect(err).NotTo(HaveOccurred())
			}
			id := kubectl("get", "pod", runtimePod, "-n", namespace, "-o", "jsonpath={.status.containerStatuses[0].containerID}")
			Expect(id).NotTo(BeEmpty())
			return id
		}
		runtimeID := checkRuntimeTools()

		By("starting one guest with a deny rule for only the second Service")
		DeferCleanup(func() {
			kubectl("delete", "impvm", name, "-n", "default", "--ignore-not-found")
			kubectl("delete", "impnetwork", name, "-n", "default", "--ignore-not-found")
			kubectl("delete", "impvmclass", name, "--ignore-not-found")
		})
		create(fmt.Sprintf(`apiVersion: imp.dev/v1alpha1
kind: ImpVMClass
metadata:
  name: imp-e2e-egress
spec:
  vcpu: 1
  memoryMiB: 256
  diskGiB: 1
---
apiVersion: imp.dev/v1alpha1
kind: ImpNetwork
metadata:
  name: imp-e2e-egress
  namespace: default
spec:
  subnet: 10.45.0.0/24
  firewall:
    denyCidrs:
    - %s/32
---
apiVersion: imp.dev/v1alpha1
kind: ImpVM
metadata:
  name: imp-e2e-egress
  namespace: default
spec:
  classRef:
    name: imp-e2e-egress
  networkRef:
    name: imp-e2e-egress
  image: docker.io/library/nginx:alpine
`, denied))
		Eventually(func(g Gomega) {
			phase, ip := vmPhaseAndIP(g, name)
			g.Expect(phase).To(Equal("Running"))
			g.Expect(ip).To(HavePrefix("10.45.0."))
		}, "4m", "3s").Should(Succeed())

		pod := agentPodOnNode(vmNodeName(name))
		Expect(pod).NotTo(BeEmpty())
		pf := exec.Command("kubectl", "port-forward", "pod/"+pod, "19091:9091", "-n", namespace)
		Expect(pf.Start()).To(Succeed())
		DeferCleanup(func() { _ = pf.Process.Kill(); _ = pf.Wait() })
		firewall := getenvOrDefault("IMP_E2E_EGRESS_BACKEND", "iptables")
		Expect(firewall).To(BeElementOf("iptables", "nftables"))
		denyChain := func(table, chain string) (string, string) {
			if firewall == "nftables" {
				// Both nft hooks share one chain. Count the exact destination.
				return "imp_sandbox_fw", "sb_" + strings.TrimPrefix(chain, "IMP_SB_")
			}
			return table, chain
		}
		readDrops := func(table, chain, target string) (uint64, error) {
			var lines string
			if firewall == "nftables" {
				lines = runtimeExec("nft", "-n", "list", "chain", "ip", table, chain)
			} else {
				lines = runtimeExec("iptables", "-t", table, "-n", "-v", "-x", "-L", chain)
			}
			return destinationDrops(lines, target)
		}
		drops := func(table, chain, target string) uint64 {
			count, err := readDrops(table, chain, target)
			Expect(err).NotTo(HaveOccurred(), "%s/%s", table, chain)
			return count
		}
		request := func(vm, ip string) (int32, string, error) {
			url := "http://" + ip + ":8080/health"
			if ip == metadataIP || ip == controlIP {
				loopback, err := utils.Run(exec.Command("docker", "exec", "imp-e2e-control-plane", "ip", "-4", "addr", "show", "dev", "lo"))
				if err != nil {
					return 0, "", err
				}
				url, err = localHealthURL(loopback, ip)
				if err != nil {
					return 0, "", err
				}
			}
			ns, obj, qualified := strings.Cut(vm, "/")
			if !qualified {
				ns, obj = "default", vm
			}
			return execInNamespace(ns, obj, "/bin/busybox", "wget", "-Y", "off", "-T", "3", "-q", "-O", "-", url)
		}
		checkAllowed := func(g Gomega, vm, ip string) {
			code, out, err := request(vm, ip)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeZero(), out)
			if ip == metadataIP || ip == controlIP {
				g.Expect(strings.TrimSpace(out)).To(BeEmpty())
			} else {
				g.Expect(strings.TrimSpace(out)).To(Equal("OK"))
			}
		}
		checkDenied := func(vm, ip, table, chain, target string) {
			// A failed HTTP request alone does not establish enforcement.
			table, chain = denyChain(table, chain)
			before := drops(table, chain, target)
			code, out, err := request(vm, ip)
			Expect(err).NotTo(HaveOccurred())
			Expect(code).NotTo(BeZero(), out)
			after := drops(table, chain, target)
			Expect(after).To(BeNumerically(">", before))
			GinkgoWriter.Printf("Guest %s HTTP denied, %s %s/%s destination %s drop count %d to %d\n", vm, firewall, table, chain, target, before, after)
		}
		By("verifying guest HTTP access around a pre-DNAT denial of the second ClusterIP")
		Eventually(func(g Gomega) { checkAllowed(g, name, allowed) }, "90s", "2s").Should(Succeed())
		checkDenied(name, denied, "mangle", "IMP_SB_10_45_0_0_24", denied+"/32")
		checkAllowed(NewWithT(GinkgoT()), name, allowed)

		By("starting a sandbox with a controller-generated network and Pod CIDR deny policy")
		const sandbox = "imp-e2e-pod-deny"
		create(`apiVersion: sandbox.imp.dev/v1alpha1
kind: ImpSandbox
metadata:
  name: imp-e2e-pod-deny
  namespace: default
spec:
  classRef:
    name: imp-e2e-egress
  image: docker.io/library/alpine:3.21
  tenancy: standard
`)
		removeBaseline := func() { kubectl("delete", "impsandbox", sandbox, "-n", "default", "--ignore-not-found") }
		DeferCleanup(removeBaseline)
		var baselineIP string
		Eventually(func(g Gomega) {
			phase, ip := vmPhaseAndIP(g, sandbox)
			g.Expect(phase).To(Equal("Running"))
			g.Expect(ip).NotTo(BeEmpty())
			baselineIP = ip
			code, _, err := execInVM(sandbox, "/bin/busybox", "true")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeZero())
		}, "4m", "3s").Should(Succeed())

		subnet, err := netip.ParsePrefix(kubectl("get", "impnetwork", sandbox+"-net", "-n", "default", "-o", "jsonpath={.spec.subnet}"))
		Expect(err).NotTo(HaveOccurred())
		chainFor := func(cidr string) string {
			return "IMP_SB_" + strings.NewReplacer(".", "_", "/", "_").Replace(cidr)
		}
		chain := chainFor(subnet.String())
		rules := kubectl("get", "impnetwork", sandbox+"-net", "-n", "default", "-o", "jsonpath={.spec.firewall.denyCidrs[*]}")
		Expect(strings.Fields(rules)).To(ContainElement(egressServiceRange))
		pods, err := netip.ParsePrefix(kubectl("get", "node", vmNodeName(name), "-o", "jsonpath={.spec.podCIDR}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Addr().Is4()).To(BeTrue())
		Expect(pods.Contains(netip.MustParseAddr(allowed))).To(BeFalse())
		endpoints := strings.Fields(kubectl("get", "endpointslices", "-n", "kube-system", "-l", "kubernetes.io/service-name=imp-e2e-allow",
			"-o", "jsonpath={.items[*].endpoints[?(@.conditions.ready==true)].addresses[*]}"))
		Expect(endpoints).NotTo(BeEmpty())
		for _, ip := range endpoints {
			Expect(pods.Contains(netip.MustParseAddr(ip))).To(BeTrue())
		}
		backend := endpoints[0]
		g := NewWithT(GinkgoT())
		checkNIC := func(ns, vm, ip string, network netip.Prefix) {
			addr, err := netip.ParseAddr(ip)
			Expect(err).NotTo(HaveOccurred())
			Expect(network.Contains(addr)).To(BeTrue())
			code, raw, err := execInNamespace(ns, vm, "/bin/busybox", "ip", "addr", "show")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(BeZero(), "ip addr show failed in %s/%s", ns, vm)
			Expect(singleGuestNIC(raw, netip.PrefixFrom(addr, network.Bits()).String())).To(Succeed(), "%s/%s", ns, vm)
			GinkgoWriter.Printf("Verified single guest interface and assigned IPv4 prefix for %s/%s\n", ns, vm)
		}
		checkNIC("default", sandbox, baselineIP, subnet)
		By("confirming the sandbox itself can reach the local control address")
		checkAllowed(g, sandbox, controlIP)
		checkAllowed(g, name, allowed)
		checkAllowed(g, name, backend)
		By("requiring a pre-DNAT drop for a Service inside the configured range")
		checkAllowed(g, name, ranged)
		checkDenied(sandbox, ranged, "mangle", chain, egressServiceRange)
		checkAllowed(g, name, ranged)
		GinkgoWriter.Printf("Guest HTTP OK before and after configured Service range denial\n")
		By("requiring a post-DNAT Pod drop when the sandbox requests the working Service")
		checkDenied(sandbox, allowed, "filter", chain, pods.String())
		By("requiring a pre-DNAT Pod drop when the sandbox requests a ready backend directly")
		checkDenied(sandbox, backend, "mangle", chain, pods.String())
		checkAllowed(g, name, backend)
		checkAllowed(g, name, allowed)
		GinkgoWriter.Printf("Guest HTTP OK via Service and direct Pod before and after sandbox denials\n")

		By("requiring a pre-DNAT drop for the node-local metadata fixture")
		Expect(strings.Fields(rules)).To(ContainElement(metadataIP + "/32"))
		checkAllowed(g, name, metadataIP)
		checkDenied(sandbox, metadataIP, "mangle", chain, metadataIP+"/32")
		checkAllowed(g, name, metadataIP)
		GinkgoWriter.Printf("Local metadata health control passed before and after sandbox denial\n")

		checkAllowed(g, sandbox, controlIP)
		GinkgoWriter.Printf("Sandbox local health control passed before and after denials on %s\n", firewall)

		By("tightening a running sandbox without replacing the guest or dropping earlier rules")
		identity := func() string {
			return kubectl("get", "impvm", sandbox, "-n", "default", "-o",
				"jsonpath={.metadata.uid} {.status.runtimePID} {.status.ip} {.status.phase}")
		}
		before := identity()
		Expect(strings.Fields(before)).To(HaveLen(4))
		Expect(before).To(HaveSuffix(" " + baselineIP + " Running"))
		Expect(strings.Fields(before)[1]).NotTo(Equal("0"))
		checkAllowed(g, name, controlIP)
		original := strings.Fields(rules)
		const target = controlIP + "/32"
		Expect(original).NotTo(ContainElement(target))
		Expect(original).NotTo(ContainElement(allowed + "/32"))
		// Change only our extra slot. The test op refuses a concurrent policy change.
		changeDrop := func(previous []string, op, slot, cidr string) {
			old, err := json.Marshal(previous)
			Expect(err).NotTo(HaveOccurred())
			patch := fmt.Sprintf(`[{"op":"test","path":"/spec/firewall/denyCidrs","value":%s},
				{"op":%q,"path":"/spec/firewall/denyCidrs/%s","value":%q}]`, old, op, slot, cidr)
			kubectl("patch", "impnetwork", sandbox+"-net", "-n", "default", "--type=json", "-p", patch)
			table, rulesChain := denyChain("mangle", chain)
			Eventually(func() error {
				_, err := readDrops(table, rulesChain, cidr)
				return err
			}, "60s", "2s").Should(Succeed())
		}
		changeDrop(original, "add", "-", target)
		checkDenied(sandbox, controlIP, "mangle", chain, target)
		checkAllowed(g, name, controlIP)
		// Seeing the second rule proves the runtime processed a policy omitting
		// the first. Test the original counter again only after that barrier.
		changeDrop(append(original, target), "replace", strconv.Itoa(len(original)), allowed+"/32")
		checkDenied(sandbox, allowed, "mangle", chain, allowed+"/32")
		checkDenied(sandbox, controlIP, "mangle", chain, target)
		checkAllowed(g, name, controlIP)
		checkAllowed(g, name, allowed)
		Expect(identity()).To(Equal(before))
		GinkgoWriter.Printf("Running sandbox kept UID, PID, IP and earlier drop after second policy on %s\n", firewall)

		checkNIC("default", sandbox, baselineIP, subnet)

		// Its rules are captured. Free its VM slot before adding the two
		// peers so the fixture never needs four concurrent guests.
		removeBaseline()

		By("checking the peer destination rule on two dedicated networks in different namespaces")
		// Exercise the packet path independently of Cilium admission. Mirror the
		// generated baseline plus the reserved sandbox block on explicit networks.
		const peers = "10.214.0.0/16"
		Expect(strings.Fields(rules)).NotTo(ContainElement(peers))
		deny, err := json.Marshal(append(strings.Fields(rules), peers))
		Expect(err).NotTo(HaveOccurred())
		startHTTP := func(ns, vm string) {
			code, out, err := execInNamespace(ns, vm, "/bin/sh", "-ec", peerHTTP, "sh", ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(BeZero(), out)
		}
		startHTTP("default", name)
		_, outside := vmPhaseAndIP(g, name)
		Expect(outside).To(HavePrefix("10.45.0."))
		type peer struct{ ns, cidr, ip string }
		pair := []peer{{ns: "imp-peer-a", cidr: "10.214.1.0/30"}, {ns: "imp-peer-b", cidr: "10.214.1.4/30"}}
		for i := range pair {
			p := &pair[i]
			kubectl("create", "namespace", p.ns)
			DeferCleanup(func() { kubectl("delete", "namespace", p.ns, "--wait=false") })
			create(fmt.Sprintf(`apiVersion: imp.dev/v1alpha1
kind: ImpNetwork
metadata:
  namespace: %[1]s
  name: peer
spec:
  subnet: %[2]s
  nat:
    enabled: true
  firewall:
    denyCidrs: %[3]s
---
apiVersion: sandbox.imp.dev/v1alpha1
kind: ImpSandbox
metadata:
  namespace: %[1]s
  name: peer
spec:
  classRef:
    name: imp-e2e-egress
  image: docker.io/library/nginx:alpine
  networkRef:
    name: peer
`, p.ns, p.cidr, deny))
			Eventually(func(g Gomega) {
				phase, ip := vmPhaseAndIPInNamespace(g, p.ns, "peer")
				g.Expect(phase).To(Equal("Running"))
				addr, err := netip.ParseAddr(ip)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(netip.MustParsePrefix(p.cidr).Contains(addr)).To(BeTrue())
				checkAllowed(g, p.ns+"/peer", controlIP)
				p.ip = ip
			}, "4m", "3s").Should(Succeed())
			checkNIC(p.ns, "peer", p.ip, netip.MustParsePrefix(p.cidr))
			startHTTP(p.ns, "peer")
		}
		controls := func(g Gomega) {
			for _, p := range pair {
				vm := p.ns + "/peer"
				// Verify the actual listener and guest address independently
				// of whether an incoming connection can get a reply.
				for _, endpoint := range []struct{ ip, marker string }{{p.ip, p.ns}, {outside, "default"}} {
					code, body, err := request(vm, endpoint.ip)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(code).To(BeZero(), "%s to %s: %s", p.ns, endpoint.marker, body)
					g.Expect(strings.TrimSpace(body)).To(Equal(endpoint.marker))
				}
				checkAllowed(g, vm, controlIP)
			}
		}
		Eventually(controls, "45s", "1s").Should(Succeed())
		for i, p := range pair {
			checkDenied(p.ns+"/peer", pair[1-i].ip, "mangle", chainFor(p.cidr), peers)
		}
		controls(g)

		// A client outside the block may still have a translated source.
		// Account for these requests separately, after the egress checks.
		// Query only the fixture listener in this guest. A prior half-open
		// connection would make a later observation ambiguous.
		pending := func(p peer) string {
			endpoint := procHTTP(netip.MustParseAddr(p.ip))
			code, out, err := execInNamespace(p.ns, "peer", "/bin/busybox", "awk", "-v", "endpoint="+endpoint,
				`$2 == endpoint && $4 == "03" { print $3 }`, "/proc/net/tcp")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(BeZero(), out)
			return strings.TrimSpace(out)
		}
		for _, p := range pair {
			Expect(pending(p)).To(BeEmpty(), "stale SYN_RECV on %s", p.ns)
			table, chain := denyChain("mangle", chainFor(p.cidr))
			before := drops(table, chain, peers)
			code, body, err := request(name, p.ip)
			Expect(err).NotTo(HaveOccurred())
			after := drops(table, chain, peers)
			GinkgoWriter.Printf("Outside guest to %s exit %d, peer range drops %d to %d\n", p.ns, code, before, after)
			if code == 0 {
				Expect(strings.TrimSpace(body)).To(Equal(p.ns))
			} else {
				Expect(after).To(BeNumerically(">", before), "outside guest to %s failed without a peer drop", p.ns)
				seen, err := pendingSource(pending(p))
				Expect(err).NotTo(HaveOccurred(), "missing or ambiguous SYN_RECV on %s", p.ns)
				gateway := netip.MustParsePrefix(p.cidr).Addr().Next()
				GinkgoWriter.Printf("Reverse request to %s, client %s, SYN_RECV source %s, subnet gateway %s\n", p.ns, outside, seen, gateway)
				Expect(seen).To(Equal(gateway), "unexplained return path on %s", p.ns)
			}
		}
		for _, p := range pair {
			checkNIC(p.ns, "peer", p.ip, netip.MustParsePrefix(p.cidr))
		}
		GinkgoWriter.Printf("Verified both peer denials with live guest endpoints and off-block controls on %s\n", firewall)

		By("rechecking both network commands in the original runtime after guest image builds")
		Expect(checkRuntimeTools()).To(Equal(runtimeID), "a restarted runtime could hide a broken tool")
		GinkgoWriter.Printf("Runtime ip and BusyBox ip passed before and after all guest builds in the same container\n")
	})
})

// Read all links, including down interfaces with no addresses. A filtered
// address query could hide a second path out of the guest.
func singleGuestNIC(raw, expected string) error {
	links, addresses := 0, 0
	guest := false
	for line := range strings.SplitSeq(raw, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if strings.HasSuffix(f[0], ":") {
			if len(f) < 2 || !strings.HasSuffix(f[1], ":") {
				return fmt.Errorf("malformed guest link header")
			}
			guest = f[1] != "lo:"
			if guest {
				links++
			}
		} else if guest && f[0] == "inet" {
			if len(f) < 2 || f[1] != expected {
				return fmt.Errorf("expected guest IPv4 prefix %s", expected)
			}
			addresses++
		}
	}
	if links != 1 || addresses != 1 {
		return fmt.Errorf("expected one non-loopback link with one IPv4 address, got %d links and %d addresses", links, addresses)
	}
	return nil
}

func TestSingleGuestNIC(t *testing.T) {
	const want = "192.0.2.2/30"
	const lo = "1: lo: <LOOPBACK,UP> mtu 65536\n    inet 127.0.0.1/8 scope host lo\n"
	const link = "2: ens3: <UP> mtu 1500\n"
	const addr = "    inet " + want + " brd 192.0.2.3 scope global ens3\n"
	good := lo + link + addr
	if err := singleGuestNIC(good+"    inet6 fe80::1/64 scope link\n", want); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		lo, lo + link, lo + addr + link, lo + "2:\n" + addr,
		good + "3: eth1: <DOWN> mtu 1500\n", good + addr, good + "    inet\n",
		strings.Replace(good, "/30", "/24", 1), strings.Replace(good, ".2/30", ".3/30", 1),
	} {
		if singleGuestNIC(bad, want) == nil {
			t.Errorf("unexpectedly accepted %q", bad)
		}
	}
}

// The disposable x86 guest prints IPv4 in host order and the port as hex.
func procHTTP(ip netip.Addr) string {
	return fmt.Sprintf("%08X:1F90", binary.LittleEndian.Uint32(ip.AsSlice()))
}

func pendingSource(raw string) (netip.Addr, error) {
	host, port, _ := strings.Cut(raw, ":")
	ip, err := strconv.ParseUint(host, 16, 32)
	p, portErr := strconv.ParseUint(port, 16, 16)
	if len(host) != 8 || err != nil || len(port) != 4 || portErr != nil || p == 0 {
		return netip.Addr{}, fmt.Errorf("expected one IPv4 source for pending HTTP connection, got %q", raw)
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(ip))
	return netip.AddrFrom4(b), nil
}

func TestPendingSource(t *testing.T) {
	if got := procHTTP(netip.MustParseAddr("10.214.1.2")); got != "0201D60A:1F90" {
		t.Fatal(got)
	}
	for row, want := range map[string]string{"0101D60A:C001": "10.214.1.1", "0501D60A:9C40": "10.214.1.5", "02002D0A:C002": "10.45.0.2"} {
		got, err := pendingSource(row)
		if err != nil || got.String() != want {
			t.Fatalf("%s: got %v, %v", row, got, err)
		}
	}
	for _, bad := range []string{"", "0101D60A", "0101D60A:", "0101D60A:FFFF\n0501D60A:C002", "0101D60A:ZZZZ", "0101D60A:0000", "0101D60G:C001", "101D60A:C001"} {
		if _, err := pendingSource(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// Use a separate PID file and keep the marker out of the nginx configuration.
const peerHTTP = `printf %s "$1" >/tmp/imp-peer-health
cat >/tmp/imp-peer.conf <<'CONF'
pid /tmp/imp-peer.pid;
error_log /tmp/imp-peer-error.log;
events {}
http {
  access_log off;
  server {
    listen 8080;
    location = /health { alias /tmp/imp-peer-health; }
    location / { return 404; }
  }
}
CONF
nginx -t -q -c /tmp/imp-peer.conf
exec nginx -c /tmp/imp-peer.conf`

// Match only drops for this destination. Either backend can omit /32 on a host.
func destinationDrops(lines, target string) (uint64, error) {
	for _, line := range strings.Split(lines, "\n") {
		f := strings.Fields(line)
		if len(f) == 9 && f[0] == "ip" && f[1] == "daddr" && strings.TrimSuffix(f[2], "/32") == strings.TrimSuffix(target, "/32") &&
			f[3] == "counter" && f[4] == "packets" && f[6] == "bytes" && f[8] == "drop" {
			return strconv.ParseUint(f[5], 10, 64)
		}
		if len(f) >= 9 && f[2] == "DROP" && strings.TrimSuffix(f[8], "/32") == strings.TrimSuffix(target, "/32") {
			return strconv.ParseUint(f[0], 10, 64)
		}
	}
	return 0, fmt.Errorf("missing destination drop for %s", target)
}

func TestDestinationDrops(t *testing.T) {
	const sample = ` pkts bytes target prot opt in out source destination
   19  1120 ACCEPT all -- * * 0.0.0.0/0 192.0.2.0/24
   13   800 DROP all -- * * 192.0.2.0/24 198.51.100.1
    0     0 DROP all -- * * 0.0.0.0/0 192.0.2.0/24
    7   400 DROP all -- * * 0.0.0.0/0 203.0.113.5/32`
	for target, want := range map[string]uint64{"192.0.2.0/24": 0, "198.51.100.1/32": 13, "203.0.113.5/32": 7} {
		if got, err := destinationDrops(sample, target); err != nil || got != want {
			t.Errorf("%s got %d, %v, want %d", target, got, err, want)
		}
	}
	for _, input := range []string{sample, "bad 0 DROP all -- * * 0.0.0.0/0 192.0.2.0/25"} {
		if _, err := destinationDrops(input, "192.0.2.0/25"); err == nil {
			t.Error("missing or invalid counter must fail")
		}
	}
}

const (
	metadataIP = "169.254.169.254"
	controlIP  = "192.0.2.42"
)

func localHealthURL(loopback, ip string) (string, error) {
	// Only the disposable Kind node may answer. The runtime shares its network
	// namespace and already serves an empty health response on port 8082.
	if (ip != metadataIP && ip != controlIP) || !strings.Contains(loopback, "inet "+ip+"/32 ") {
		return "", fmt.Errorf("missing Kind loopback health fixture")
	}
	return "http://" + ip + ":8082/healthz", nil
}

func TestLocalHealthFixture(t *testing.T) {
	for _, ip := range []string{metadataIP, controlIP} {
		for _, loopback := range []string{"", "inet 127.0.0.1/8 scope host lo", "inet " + ip + "/16 scope link lo", "inet 192.0.2.43/32 scope global lo"} {
			if url, err := localHealthURL(loopback, ip); err == nil || url != "" {
				t.Fatalf("accepted missing or wrong loopback alias %q", loopback)
			}
		}
		url, err := localHealthURL("1: lo: <LOOPBACK,UP>\n    inet "+ip+"/32 scope global lo\n", ip)
		if err != nil || url != "http://"+ip+":8082/healthz" {
			t.Fatalf("local health fixture: %q, %v", url, err)
		}
	}
}

func TestNftDestinationDrops(t *testing.T) {
	const sample = `ip daddr 192.0.2.1 counter packets 12 bytes 720 drop
    ip daddr 192.0.2.0/24 counter packets 0 bytes 0 drop
    ip daddr 192.0.2.10 counter packets 2 bytes 120 accept
    ip saddr 192.0.2.10 counter packets 3 bytes 180 drop
    ip daddr 192.0.2.10 drop`
	for target, want := range map[string]uint64{"192.0.2.1/32": 12, "192.0.2.0/24": 0} {
		if got, err := destinationDrops(sample, target); err != nil || got != want {
			t.Errorf("%s got %d, %v, want %d", target, got, err, want)
		}
	}
	for _, input := range []string{sample, "ip daddr 192.0.2.10 counter packets bad bytes 7 drop"} {
		if _, err := destinationDrops(input, "192.0.2.10/32"); err == nil {
			t.Error("accepted a missing or invalid nftables drop counter")
		}
	}
}
