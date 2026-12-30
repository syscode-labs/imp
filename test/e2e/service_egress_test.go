//go:build e2e

package e2e

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/syscode-labs/imp/test/utils"
)

var _ = Describe("Guest Service egress", Label("service-egress"), func() {
	It("drops the original ClusterIP and preserves an allowed path to the same backend", func() {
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
		By("creating two disposable Service addresses for the same local CoreDNS health endpoint")
		service := func(name string) string {
			create(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: kube-system
spec:
  selector:
    k8s-app: kube-dns
  ports:
  - port: 8080
    targetPort: 8080
`, name))
			DeferCleanup(func() { kubectl("delete", "svc", name, "-n", "kube-system", "--ignore-not-found") })
			ip, err := netip.ParseAddr(kubectl("get", "svc", name, "-n", "kube-system", "-o", "jsonpath={.spec.clusterIP}"))
			Expect(err).NotTo(HaveOccurred())
			Expect(ip.Is4()).To(BeTrue())
			return ip.String()
		}
		allowed := service("imp-e2e-allow")
		denied := service("imp-e2e-deny")
		Expect(allowed).NotTo(Equal(denied))
		const name = "imp-e2e-egress"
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
		runtimePod := kubectl("get", "pods", "-n", namespace, "-l", "app.kubernetes.io/component=runtime", "-o", "jsonpath={.items[0].metadata.name}")
		Expect(runtimePod).NotTo(BeEmpty())
		drops := func() uint64 {
			// The packaged runtime uses iptables. A timeout alone is not a policy result.
			lines := kubectl("exec", "-n", namespace, runtimePod, "--", "iptables", "-t", "mangle", "-n", "-v", "-x", "-L", "IMP_SB_10_45_0_0_24")
			for _, line := range strings.Split(lines, "\n") {
				f := strings.Fields(line)
				if len(f) >= 9 && f[2] == "DROP" && strings.TrimSuffix(f[8], "/32") == denied {
					count, err := strconv.ParseUint(f[0], 10, 64)
					Expect(err).NotTo(HaveOccurred())
					return count
				}
			}
			Fail("missing pre-DNAT destination drop for the denied Service")
			return 0
		}
		request := func(ip string) (int32, string, error) {
			return execInVM(name, "/bin/busybox", "wget", "-T", "3", "-q", "-O", "-", "http://"+ip+":8080/health")
		}
		checkAllowed := func(g Gomega) {
			code, out, err := request(allowed)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeZero(), out)
			g.Expect(strings.TrimSpace(out)).To(Equal("OK"))
		}
		By("verifying guest HTTP access to the allowed ClusterIP")
		Eventually(checkAllowed, "90s", "2s").Should(Succeed())
		before := drops()
		By("requiring both a failed guest request and a new drop for the denied ClusterIP")
		code, out, err := request(denied)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).NotTo(BeZero(), out)
		after := drops()
		Expect(after).To(BeNumerically(">", before))
		checkAllowed(NewWithT(GinkgoT()))
		GinkgoWriter.Printf("Guest HTTP OK before and after denial, pre-DNAT drop count %d to %d\n", before, after)
	})
})
