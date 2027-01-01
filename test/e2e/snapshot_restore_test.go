//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/syscode-labs/imp/test/utils"
)

// The disposable Kind runtime uses the node PID namespace and stores one
// inventory record per VM UID. Check the executable as well as its number.
func verifyRestoredProcess(name string) {
	const node = "imp-e2e-control-plane"
	status, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "get", "impvm", name,
		"-n", "default", "-o", "jsonpath={.metadata.uid} {.status.runtimePID} {.spec.nodeName} {.status.phase}"))
	Expect(err).NotTo(HaveOccurred())
	fields := strings.Fields(status)
	Expect(fields).To(HaveLen(4))
	Expect(fields[2:]).To(Equal([]string{node, "Running"}))
	uid := fields[0]
	file := "/var/lib/imp/runtime/" + base64.RawURLEncoding.EncodeToString([]byte(uid)) + ".json"
	raw, err := utils.Run(exec.Command("docker", "exec", node, "cat", file))
	Expect(err).NotTo(HaveOccurred())
	var record struct {
		UID, Namespace, Name, NodeName, Snapshot string
		PID                                      int64
	}
	Expect(json.Unmarshal([]byte(raw), &record)).To(Succeed())
	Expect(record.UID).To(Equal(uid))
	Expect(record.Namespace).To(Equal("default"))
	Expect(record.Name).To(Equal(name))
	Expect(record.NodeName).To(Equal(node))
	Expect(record.Snapshot).To(Equal(fmt.Sprintf("/var/lib/imp/suspend/uid-%x", uid)))
	Expect(record.PID).To(BeNumerically(">", 0))
	Expect(fields[1]).To(Equal(fmt.Sprint(record.PID)))
	exe := fmt.Sprintf("/proc/%d/exe", record.PID)
	_, err = utils.Run(exec.Command("docker", "exec", node, "test", exe, "-ef", "/usr/local/bin/firecracker"))
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("Verified restored Firecracker process for %s against status and UID inventory\n", name)
}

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
		request := func(state string) {
			By("requesting " + state)
			patch := fmt.Sprintf(`{"spec":{"desiredState":%q}}`, state)
			_, err := utils.Run(exec.Command("kubectl", "patch", "impvm", name, "-n", "default", "--type=merge", "-p", patch))
			Expect(err).NotTo(HaveOccurred())
		}
		checkAdmission := os.Getenv("IMP_E2E_WAKE_REVIEW") == "true"
		verify := func(marker string) {
			waitPhase("Running")
			Expect(vmNodeName(name)).To(Equal(node))
			if checkAdmission {
				verifyRestoredProcess(name)
			}
			By("reading the boot ID, memory and disk through a fresh guest connection")
			Eventually(func(g Gomega) {
				code, out, err := execInVM(name, "/bin/cat", "/proc/sys/kernel/random/boot_id", "/run/imp-restore", "/imp-restore")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(code).To(BeZero(), out)
				g.Expect(strings.Fields(out)).To(Equal([]string{boot, marker, marker}))
			}, "90s", "2s").Should(Succeed())
		}
		request("Suspended")
		waitPhase("Suspended")
		Expect(vmNodeName(name)).To(Equal(node))
		request("Running")
		verify(boot)
		GinkgoWriter.Println("Same node, boot ID, tmpfs and synced ext4 markers verified")

		// Fault injection is restricted to the dedicated disposable Kind job.
		if os.Getenv("IMP_E2E_RESTORE_RECOVERY") != "true" {
			return
		}
		contextName, err := utils.Run(exec.Command("kubectl", "config", "current-context"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(contextName)).To(Equal("kind-imp-e2e"))
		Expect(node).To(Equal("imp-e2e-control-plane"))
		if checkAdmission {
			createWakeProfile()
			_, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "patch",
				"clusterimpnodeprofile", node, "--type=merge", "-p", `{"spec":{"maxImpVMs":1}}`))
			Expect(err).NotTo(HaveOccurred())
		}
		By("updating both markers to distinguish the second suspend image")
		code, out, err = execInVM(name, "/bin/sh", "-ec", `echo "$(cat /proc/sys/kernel/random/boot_id)-second" > /run/imp-restore
cp /run/imp-restore /imp-restore
sync`)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeZero(), out)
		request("Suspended")
		waitPhase("Suspended")
		Expect(vmNodeName(name)).To(Equal(node))
		// Derive paths from the API-issued UID. Never move a path supplied by status.
		raw, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "get", "impvm", name,
			"-n", "default", "-o", "jsonpath={.metadata.uid} {.status.suspendSnapshotPath}"))
		Expect(err).NotTo(HaveOccurred())
		fields := strings.Fields(raw)
		Expect(fields).To(HaveLen(2))
		uid := fields[0]
		dir := fmt.Sprintf("/var/lib/imp/suspend/uid-%x", uid)
		if !checkAdmission && fields[1] != dir {
			// Standalone restore can still run against the original disk layout.
			dir = "/var/lib/imp/suspend/default_" + name
		}
		memory := dir + "/vm.mem"
		held := memory + ".held"
		expectSaved := func(phase string) {
			current, err := utils.Run(exec.Command("kubectl", "get", "impvm", name, "-n", "default", "-o", "jsonpath={.status.phase} {.status.suspendSnapshotPath}"))
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Fields(current)).To(Equal([]string{phase, dir}))
		}
		expectSaved("Suspended")
		By("holding the second memory file outside its expected path")
		move := func(src, dst string) {
			_, err := utils.Run(exec.Command("docker", "exec", node, "mv", "-n", src, dst))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("docker", "exec", node, "test", "-s", dst))
			Expect(err).NotTo(HaveOccurred())
			_, err = utils.Run(exec.Command("docker", "exec", node, "test", "!", "-e", src))
			Expect(err).NotTo(HaveOccurred())
		}
		move(memory, held)
		pending := true
		DeferCleanup(func() {
			if pending {
				move(held, memory)
			}
		})
		request("Running")
		By("requiring an actual rejected restore before returning the artifact")
		Eventually(func() bool {
			lines, err := exec.Command("kubectl", "logs", pod, "-n", namespace, "--since=2m").Output()
			if err != nil {
				return false
			}
			for _, line := range strings.Split(string(lines), "\n") {
				if strings.Contains(line, "check snapshot vm.mem") && strings.Contains(line, memory) {
					return true
				}
			}
			return false
		}, "45s", "1s").Should(BeTrue(), "missing memory image did not trigger a restore failure")
		if checkAdmission {
			By("checking a rejected restore frees the only slot and retains a retry")
			Eventually(func(g Gomega) {
				out, err := utils.Run(exec.Command("kubectl", "--context", "kind-imp-e2e", "get", "impvm", name,
					"-n", "default", "-o", "jsonpath={.status.phase} {.status.suspendSnapshotPath} {.status.resumeRequest.retryAfter}"))
				g.Expect(err).NotTo(HaveOccurred())
				fields := strings.Fields(out)
				g.Expect(fields).To(HaveLen(3))
				g.Expect(fields[:2]).To(Equal([]string{"Suspended", dir}))
				g.Expect(fields[2]).To(MatchRegexp("^[0-9]{4}-"))
			}, "15s", "250ms").Should(Succeed())
			occupyReleasedSlot(name, func() {
				move(held, memory)
				pending = false
			})
		} else {
			expectSaved("Resuming")
			move(held, memory)
			pending = false
		}
		By("waiting for the agent to retry without another desired state change")
		verify(boot + "-second")
		GinkgoWriter.Println("Recovered the original guest and second-generation markers after a rejected restore")
		if checkAdmission {
			By("verifying the restored VM releases its private disk and suspend directory before the finalizer timeout")
			diskDir := fmt.Sprintf("/var/lib/imp/images/vms/%x", sha256.Sum256([]byte(uid)))
			for _, path := range []string{diskDir, dir} {
				_, err := utils.Run(exec.Command("docker", "exec", node, "test", "-d", path))
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(runRestoreKubectl(90*time.Second, "delete", "impvm", name, "-n", "default")).To(Succeed())
			for _, path := range []string{diskDir, dir} {
				_, err := utils.Run(exec.Command("docker", "exec", node, "test", "!", "-e", path))
				Expect(err).NotTo(HaveOccurred())
			}
			GinkgoWriter.Println("Confirmed deletion removed both private disk and suspend directories")
		}
	})
})

// Use a different VM UID and the same image. A successful retry must wait
// until this guest has finished suspending and released the sole slot.
func occupyReleasedSlot(original string, returnMemory func()) {
	const other = "imp-e2e-restore-occupant"
	const kindContext = "kind-imp-e2e"
	create := exec.Command("kubectl", "--context", kindContext, "create", "-f", "-")
	create.Stdin = strings.NewReader(fmt.Sprintf(`apiVersion: imp.dev/v1alpha1
kind: ImpVM
metadata:
  name: %s
  namespace: default
spec:
  classRef:
    name: %s
  image: docker.io/library/nginx:alpine
`, other, original))
	_, err := utils.Run(create)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		Expect(runRestoreKubectl(90*time.Second, "delete", "impvm", other, "-n", "default")).To(Succeed())
	})
	Eventually(func(g Gomega) {
		phase, _ := vmPhaseAndIP(g, other)
		g.Expect(phase).To(Equal("Running"))
	}, "3m", "2s").Should(Succeed())
	GinkgoWriter.Println("Confirmed failed restore freed the only slot for a different VM")
	returnMemory()
	Consistently(func(g Gomega) {
		phase, _ := vmPhaseAndIP(g, original)
		g.Expect(phase).To(Equal("Suspended"))
		phase, _ = vmPhaseAndIP(g, other)
		g.Expect(phase).To(Equal("Running"))
	}, "8s", "500ms").Should(Succeed())
	By("suspending the occupant to release the only slot")
	_, err = utils.Run(exec.Command("kubectl", "--context", kindContext, "patch", "impvm", other, "-n", "default",
		"--type=merge", "-p", `{"spec":{"desiredState":"Suspended"}}`))
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		phase, _ := vmPhaseAndIP(g, other)
		g.Expect(phase).To(Equal("Suspended"))
	}, "2m", "2s").Should(Succeed())
}
