//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/syscode-labs/imp/test/utils"
)

var _ = Describe("Firecracker same-node restore", Label("same-node-restore"), func() {
	It("keeps guest memory and a synced disk marker through suspend", func() {
		if os.Getenv("IMP_E2E_REAL_AGENT") != "true" {
			Skip("requires an isolated KVM node and real agent")
		}
		const name = "imp-e2e-restore"
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("kubectl", "delete", "impvm", name, "-n", "default", "--ignore-not-found"))
			_, _ = utils.Run(exec.Command("kubectl", "delete", "impvmclass", name, "--ignore-not-found"))
		})
		By("starting a single guest with its own test disk")
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(`apiVersion: imp.dev/v1alpha1
kind: ImpVMClass
metadata:
  name: imp-e2e-restore
spec:
  vcpu: 1
  memoryMiB: 256
  diskGiB: 1
---
apiVersion: imp.dev/v1alpha1
kind: ImpVM
metadata:
  name: imp-e2e-restore
  namespace: default
spec:
  classRef:
    name: imp-e2e-restore
  image: docker.io/library/nginx:alpine
`)
		_, err := utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())
		waitPhase := func(want string) {
			Eventually(func(g Gomega) {
				phase, _ := vmPhaseAndIP(g, name)
				g.Expect(phase).To(Equal(want))
			}, "4m", "3s").Should(Succeed())
		}
		waitPhase("Running")
		node := vmNodeName(name)
		Expect(node).NotTo(BeEmpty())
		pod := agentPodOnNode(node)
		Expect(pod).NotTo(BeEmpty())
		pf := exec.Command("kubectl", "port-forward", "pod/"+pod, "19091:9091", "-n", namespace)
		Expect(pf.Start()).To(Succeed())
		DeferCleanup(func() { _ = pf.Process.Kill(); _ = pf.Wait() })

		By("recording this boot in tmpfs and on the writable root filesystem")
		var boot string
		Eventually(func(g Gomega) {
			code, out, err := execInVM(name, "/bin/cat", "/proc/sys/kernel/random/boot_id")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeZero())
			boot = strings.TrimSpace(out)
			g.Expect(boot).To(MatchRegexp("^[0-9a-f-]{36}$"))
		}, "90s", "2s").Should(Succeed())
		code, out, err := execInVM(name, "/bin/sh", "-ec", `grep -q ' /run tmpfs ' /proc/mounts
grep -q ' / ext4 ' /proc/mounts
cat /proc/sys/kernel/random/boot_id > /run/imp-restore
cp /run/imp-restore /imp-restore
sync`)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		for _, state := range []string{"Suspended", "Running"} {
			By("requesting " + state)
			patch := fmt.Sprintf(`{"spec":{"desiredState":%q}}`, state)
			_, err = utils.Run(exec.Command("kubectl", "patch", "impvm", name, "-n", "default", "--type=merge", "-p", patch))
			Expect(err).NotTo(HaveOccurred())
			waitPhase(state)
			Expect(vmNodeName(name)).To(Equal(node))
		}
		By("reading the boot ID, memory and disk through a fresh guest connection")
		Eventually(func(g Gomega) {
			code, out, err := execInVM(name, "/bin/cat", "/proc/sys/kernel/random/boot_id", "/run/imp-restore", "/imp-restore")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(BeZero(), out)
			g.Expect(strings.Fields(out)).To(Equal([]string{boot, boot, boot}))
		}, "90s", "2s").Should(Succeed())
		GinkgoWriter.Println("Same node, boot ID, tmpfs and synced ext4 markers verified")
	})
})
