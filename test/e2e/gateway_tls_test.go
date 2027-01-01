//go:build e2e
// +build e2e

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	imp "github.com/syscode-labs/imp/api/v1alpha1"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
	"github.com/syscode-labs/imp/internal/sandboxclient"
)

const gatewayAuthority = "imp-sandbox-gateway." + namespace + ".svc"

//go:embed gateway_guest_inspect.sh
var gatewayGuestInspect string

// Collect only the fixture's VMM and socket metadata before deleting the VM.
// A missing process must not obscure the original guest startup failure.
func inspectGatewayGuest(ctx SpecContext) {
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, "docker", "exec", "-i", "imp-e2e-control-plane", "sh", "-s")
	cmd.Stdin = strings.NewReader(gatewayGuestInspect)
	out, err := cmd.Output()
	fmt.Printf("Gateway guest runtime snapshot\n%s", out)
	if err != nil {
		fmt.Printf("Runtime snapshot unavailable (%v)\n", err)
	}
}

func gatewayFixtureValue(resource, object, path string) string {
	// Never send fixture credentials through the command logger.
	args := []string{"get", resource, "-n", namespace, "-o", "jsonpath=" + path}
	if object != "" {
		args = append(args, object)
	}
	out, err := exec.Command("kubectl", args...).Output()
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(string(out))
}

func gatewayFixtureCA() []byte {
	ca, err := base64.StdEncoding.DecodeString(gatewayFixtureValue("certificaterequests.cert-manager.io", "", `{.items[?(@.metadata.ownerReferences[0].name=="imp-sandbox-gateway-ca")].status.certificate}`))
	Expect(err).NotTo(HaveOccurred())
	return ca
}

// checkInstalledGateway uses the one-node, guestless Kind fixture. Read the
// public CA from its CertificateRequest, without fetching either TLS key.
func checkInstalledGateway(name string) {
	By("verifying the installed gateway certificate and sandbox identity")

	var sb sandbox.ImpSandbox
	Eventually(func(g Gomega) {
		raw, err := exec.Command("kubectl", "get", "impsandbox", name, "-n", namespace, "-o", "json").Output()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(json.Unmarshal(raw, &sb)).To(Succeed())
		g.Expect(sb.Status.VMName).To(Equal(name))
		g.Expect(sb.Status.SessionSecretRef).NotTo(BeNil())
		g.Expect(sb.Status.SessionSecretRef.Name).To(Equal(name + "-session"))
	}, time.Minute, time.Second).Should(Succeed())
	ca := gatewayFixtureCA()
	roots := x509.NewCertPool()
	Expect(roots.AppendCertsFromPEM(ca)).To(BeTrue())
	ip := gatewayFixtureValue("nodes", "", "{.items[0].status.addresses[?(@.type==\"InternalIP\")].address}")
	Expect(net.ParseIP(ip)).NotTo(BeNil())
	conn, err := grpc.NewClient("passthrough:///"+net.JoinHostPort(ip, "9443"),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: roots, ServerName: gatewayAuthority, MinVersion: tls.VersionTLS13,
		})), grpc.WithAuthority(gatewayAuthority))
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = conn.Close() }()
	readBearer := func() string {
		token, err := base64.StdEncoding.DecodeString(gatewayFixtureValue("secret", sb.Status.SessionSecretRef.Name, "{.data.token}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(len(token)).To(BeNumerically(">", 0))

		return string(token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	auth := func(uid, bearer string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+bearer,
			"imp-sandbox-uid", uid, "imp-sandbox-namespace", namespace, "imp-sandbox-vm-name", sb.Status.VMName)
	}
	health := healthpb.NewHealthClient(conn)
	first := readBearer()
	_, err = health.Check(auth("other", first), &healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
	Expect(status.Code(err)).To(Equal(codes.Unauthenticated))
	valid := auth(string(sb.UID), first)
	resp, err := health.Check(valid, &healthpb.HealthCheckRequest{})
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.Status).To(Equal(healthpb.HealthCheckResponse_SERVING))
	gateway := gwpb.NewSandboxGatewayClient(conn)
	stat := func(vm string) codes.Code {
		_, err := gateway.Stat(valid, &gwpb.StatRequest{Vm: &gwpb.VMRef{Namespace: namespace, VmName: vm}, Path: "/"})
		return status.Code(err)
	}
	Expect(stat("other")).To(Equal(codes.PermissionDenied))
	Expect(stat(sb.Status.VMName)).To(Equal(codes.Unavailable))

	By("rejecting the expired session and accepting its controller-issued replacement")
	Eventually(func() codes.Code {
		_, err := health.Check(valid, &healthpb.HealthCheckRequest{})
		return status.Code(err)
	}, 45*time.Second, time.Second).Should(Equal(codes.Unauthenticated))
	renewed := readBearer()
	Expect(renewed != first).To(BeTrue(), "expected the session Secret to have been renewed")
	resp, err = health.Check(auth(string(sb.UID), renewed), &healthpb.HealthCheckRequest{})
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.Status).To(Equal(healthpb.HealthCheckResponse_SERVING))
}

const brokerProjectionName = "imp-e2e-guest-broker"

// Never rotate the signing Secret. This isolated test owns only a temporary
// projection for the runtime. Keep key material and API error bodies out of CI.
func createBrokerFixtureKey(ctx context.Context, k8s client.Client) *corev1.Secret {
	var source corev1.Secret
	err := k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "imp-sandbox-gateway-hmac"}, &source)
	Expect(err == nil).To(BeTrue(), "could not read the fixture signing Secret")
	Expect(len(source.Data["hmac-key"]) >= 32).To(BeTrue(), "missing or invalid fixture signing key")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: brokerProjectionName},
		Data:       map[string][]byte{"hmac-key": source.Data["hmac-key"]},
	}
	// Fail closed on a collision. Never adopt or remove an existing Secret.
	Expect(k8s.Create(ctx, secret) == nil).To(BeTrue(), "could not create disposable broker key")
	uid := secret.UID
	DeferCleanup(func(ctx SpecContext) {
		err := k8s.Delete(ctx, secret, client.Preconditions{UID: &uid})
		Expect(client.IgnoreNotFound(err) == nil).To(BeTrue(), "could not remove disposable broker key")
	})
	return secret
}

// This spec runs only in the dedicated one-node Kind datapath fixture. The
// gateway gets the VM and session from the controller, with no test identity.
var _ = Describe("Sandbox gateway on Firecracker", Label("gateway-guest"), func() {
	It("executes, streams files and rechecks the session across renewal and VM replacement", func(ctx SpecContext) {
		if os.Getenv("IMP_E2E_REAL_AGENT") != "true" || os.Getenv("IMP_E2E_INSPECT_KIND_GUEST") != "true" {
			Skip("requires the isolated gateway guest Kind fixture")
		}
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(imp.AddToScheme(scheme)).To(Succeed())
		Expect(sandbox.AddToScheme(scheme)).To(Succeed())
		// Never select a runtime pod through the ambient Kubernetes context.
		kindConfig, err := exec.CommandContext(ctx, "kind", "get", "kubeconfig", "--name", "imp-e2e").Output()
		Expect(err).NotTo(HaveOccurred())
		cfg, err := clientcmd.RESTConfigFromKubeConfig(kindConfig)
		Expect(err).NotTo(HaveOccurred())
		k8s, err := client.New(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())
		brokerKey := createBrokerFixtureKey(ctx, k8s)
		const name = "gateway-guest"
		class := &imp.ImpVMClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
		class.Spec.VCPU = 1
		class.Spec.MemoryMiB = 256
		class.Spec.DiskGiB = 1
		Eventually(func() error { return k8s.Create(ctx, class) }, time.Minute, 2*time.Second).Should(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8s.Delete(ctx, class))).To(Succeed()) })
		sb := &sandbox.ImpSandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
			Spec: sandbox.ImpSandboxSpec{
				ClassRef: &imp.ClusterObjectRef{Name: class.Name},
				Image:    "docker.io/library/nginx:alpine",
				Tenancy:  sandbox.TenancyStandard,
			},
		}
		Eventually(func() error { return k8s.Create(ctx, sb) }, time.Minute, 2*time.Second).Should(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8s.Delete(ctx, sb))).To(Succeed()) })
		DeferCleanup(inspectGatewayGuest)
		opts := sandboxclient.Options{Authority: gatewayAuthority, CA: gatewayFixtureCA()}
		key := client.ObjectKeyFromObject(sb)
		waitForGuestEcho(ctx, k8s, sb, opts)
		By("checking the gateway mount boundary against live node sockets")
		verifyGatewayMounts(ctx, k8s)

		By("round-tripping a file through the runtime and rejecting a foreign target")
		conn, vm, err := sandboxclient.New(ctx, k8s, key, opts)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = conn.Close() }()
		gateway := gwpb.NewSandboxGatewayClient(conn)
		marker := []byte("broker-" + string(sb.UID))
		path := "/tmp/imp-broker-check"
		written, err := gateway.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: vm, Path: path, Content: marker})
		Expect(err).NotTo(HaveOccurred())
		Expect(written.GetBytesWritten()).To(Equal(int64(len(marker))))
		read, err := gateway.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: path})
		Expect(err).NotTo(HaveOccurred())
		Expect(read.GetContent()).To(Equal(marker))
		other := &gwpb.VMRef{Namespace: vm.GetNamespace(), VmName: "different"}
		_, err = gateway.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: other, Path: path})
		Expect(status.Code(err)).To(Equal(codes.PermissionDenied))
		fmt.Println("Verified sandbox placement, TLS, guest echo, file round trip and foreign target denial through the runtime broker")

		By("streaming a file above the unary limit and verifying removal")
		verifyBrokerFileStream(ctx, gateway, vm)
		fmt.Println("Verified 1048577-byte streaming upload, download, removal and NotFound")

		By("receiving stdout and stderr before the guest can exit")
		verifyBrokerExec(ctx, gateway, vm)
		fmt.Println("Verified stdout and stderr before guest exit, release, exit 9 and EOF")

		By("checking terminal resize, input and background process ownership")
		verifyBrokerTerminal(ctx, gateway, vm)
		verifyBrokerProcess(ctx, gateway, vm, nil)
		fmt.Println("Verified PTY resize and input, early guest exit, process cancellation and handle retirement")

		By("checking the packed TypeScript client against the installed guest")
		verifyPackedClient(ctx, key, opts)
		fmt.Println("Verified all 11 packaged TypeScript operations through the installed guest broker")

		By("observing expiry on the original connection and renewal through fresh discovery")
		stat := func(c gwpb.SandboxGatewayClient) codes.Code {
			probe, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			_, err := c.Stat(probe, &gwpb.StatRequest{Vm: vm, Path: "/tmp"})
			return status.Code(err)
		}
		Eventually(func() codes.Code { return stat(gateway) }, 135*time.Second, 2*time.Second).Should(Equal(codes.Unauthenticated))
		// Revocation checks below rely on health requiring the same authentication.
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		Expect(status.Code(err)).To(Equal(codes.Unauthenticated))
		renewed, _, err := sandboxclient.New(ctx, k8s, key, opts)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = renewed.Close() }()
		beforeReplacement := gwpb.NewSandboxGatewayClient(renewed)
		Expect(stat(beforeReplacement)).To(Equal(codes.OK))
		fmt.Println("Verified expired connection rejection and controller renewal on the installed guest")

		By("replacing only the owned backing VM and rejecting the still-valid previous session")
		var original imp.ImpVM
		Expect(k8s.Get(ctx, key, &original)).To(Succeed())
		Expect(metav1.IsControlledBy(&original, sb)).To(BeTrue())
		// A two-minute token renews after 80s. Observing expiry of its predecessor
		// leaves about 80s to distinguish a stale VM binding from token expiry.
		replaceCtx, stop := context.WithTimeout(ctx, time.Minute)
		defer stop()
		inflight := blockedGuestExec(replaceCtx, beforeReplacement, vm)
		Expect(k8s.Delete(replaceCtx, &original, client.Preconditions{UID: &original.UID})).To(Succeed())
		_, err = inflight.Recv()
		Expect(status.Code(err)).To(Equal(codes.Unavailable))
		Expect(replaceCtx.Err()).NotTo(HaveOccurred())
		fmt.Println("Verified an active guest command lost its stream on VM deletion")
		Eventually(func(g Gomega) {
			attempt, cancel := context.WithTimeout(replaceCtx, 8*time.Second)
			defer cancel()
			var replacement imp.ImpVM
			g.Expect(k8s.Get(attempt, key, &replacement)).To(Succeed())
			g.Expect(replacement.UID).NotTo(Equal(original.UID))
			g.Expect(metav1.IsControlledBy(&replacement, sb)).To(BeTrue())
			fresh, target, err := sandboxclient.New(attempt, k8s, key, opts)
			g.Expect(err).NotTo(HaveOccurred())
			defer func() { _ = fresh.Close() }()
			current := gwpb.NewSandboxGatewayClient(fresh)
			info, err := current.Stat(attempt, &gwpb.StatRequest{Vm: target, Path: "/tmp"})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(info.GetIsDir()).To(BeTrue())
		}, time.Minute, 2*time.Second).Should(Succeed())
		Expect(stat(beforeReplacement)).To(Equal(codes.Unavailable))
		fmt.Println("Verified same-name VM replacement, previous session denial and fresh guest access")

		By("checking broker key revocation and recovery without changing the controller key")
		originalKey := brokerKey.Data["hmac-key"]
		replacementKey := make([]byte, 32)
		_, err = rand.Read(replacementKey)
		Expect(err).NotTo(HaveOccurred())
		for _, step := range []struct {
			key  []byte
			want codes.Code
		}{{replacementKey, codes.Unauthenticated}, {originalKey, codes.OK}} {
			brokerKey.Data["hmac-key"] = step.key
			Expect(k8s.Update(ctx, brokerKey) == nil).To(BeTrue(), "could not update disposable broker key")
			// Kubelet projects Secrets asynchronously. Rediscover for every read so
			// an expired client cannot masquerade as successful key revocation.
			Eventually(func(g Gomega) {
				probe, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				fresh, target, err := sandboxclient.New(probe, k8s, key, opts)
				g.Expect(err).NotTo(HaveOccurred())
				defer func() { _ = fresh.Close() }()
				_, err = gwpb.NewSandboxGatewayClient(fresh).Stat(probe, &gwpb.StatRequest{Vm: target, Path: "/tmp"})
				g.Expect(status.Code(err)).To(Equal(step.want))
				// Authenticated health uses the same session but stops at the gateway.
				health, err := healthpb.NewHealthClient(fresh).Check(probe, &healthpb.HealthCheckRequest{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(health.GetStatus()).To(Equal(healthpb.HealthCheckResponse_SERVING))
			}, 3*time.Minute, 2*time.Second).Should(Succeed())
		}
		fmt.Println("Verified independent broker key rejection and recovery with gateway authentication intact")

		By("checking every operation between same-name guests in different namespaces")
		peer, path := verifyGuestIsolation(ctx, k8s, sb, opts)
		fmt.Println("Verified both live guests, 22 cross-namespace denials and unchanged files")

		By("suspending the original guest across replacement of the isolated runtime")
		verifyGuestSuspend(ctx, k8s, sb, peer, path, opts)
	}, SpecTimeout(23*time.Minute))
})

func guestBootID(ctx context.Context, c gwpb.SandboxGatewayClient, vm *gwpb.VMRef) string {
	es, err := c.Exec(ctx, &gwpb.ExecRequest{
		Vm: vm, Command: []string{"/bin/cat", "/proc/sys/kernel/random/boot_id"}, TimeoutSeconds: 5,
	})
	Expect(err).NotTo(HaveOccurred())
	var out strings.Builder
	for {
		frame, err := es.Recv()
		Expect(err).NotTo(HaveOccurred())
		Expect(frame.GetStderr()).To(BeEmpty())
		out.WriteString(frame.GetStdout())
		if frame.GetFinal() {
			Expect(frame.GetExitCode()).To(BeZero())
			break
		}
	}
	_, err = es.Recv()
	Expect(err).To(MatchError(io.EOF))
	id := strings.TrimSuffix(out.String(), "\n")
	Expect(id).To(MatchRegexp("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"))
	return id
}

// No input is sent. Only the guest shell can produce this marker.
func blockedTerminal(ctx context.Context, c gwpb.SandboxGatewayClient, vm *gwpb.VMRef) gwpb.SandboxGateway_TerminalClient {
	ts, err := c.Terminal(ctx)
	Expect(err).NotTo(HaveOccurred())
	marker := rand.Text()
	Expect(ts.Send(&gwpb.TerminalRequest{
		Vm: vm, Rows: 24, Cols: 80,
		Command: []string{"/bin/sh", "-ec", `printf %s "$1"; read -r value`, "sh", marker},
	})).To(Succeed())
	var seen strings.Builder
	for seen.Len() < len(marker) {
		frame, err := ts.Recv()
		Expect(err).NotTo(HaveOccurred())
		Expect(frame.GetFinal()).To(BeFalse())
		seen.Write(frame.GetOutput())
	}
	Expect(seen.String()).To(Equal(marker))
	return ts
}

func verifyGuestSuspend(ctx context.Context, k8s client.Client, sb, peer *sandbox.ImpSandbox, path string, opts sandboxclient.Options) {
	key := client.ObjectKeyFromObject(sb)
	var original imp.ImpVM
	Expect(k8s.Get(ctx, key, &original)).To(Succeed())
	Expect(metav1.IsControlledBy(&original, sb)).To(BeTrue())
	Expect(original.Status.Phase).To(Equal(imp.VMPhaseRunning))
	Expect(original.Spec.NodeName).To(Equal("imp-e2e-control-plane"))

	var suspended imp.ImpVM
	// Retry only the conditional state patch and observation. Never replay an active command.
	request := func(budget context.Context, state imp.VMDesiredState, phase imp.VMPhase) {
		patched := false
		Eventually(budget, func(g Gomega) {
			var current imp.ImpVM
			g.Expect(k8s.Get(budget, key, &current)).To(Succeed())
			g.Expect(current.UID).To(Equal(original.UID))
			g.Expect(metav1.IsControlledBy(&current, sb)).To(BeTrue())
			g.Expect(current.Spec.NodeName).To(Equal(original.Spec.NodeName))
			g.Expect(current.DeletionTimestamp).To(BeNil())
			if !patched {
				if state == imp.VMDesiredStateRunning {
					// Bind the optimistic resume patch to the same snapshot on every retry.
					verifySuspendedAcrossRestart(&suspended, &current)
				}
				base := current.DeepCopy()
				current.Spec.DesiredState = state
				g.Expect(k8s.Patch(budget, &current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
				patched = true
			}
			g.Expect(current.Spec.DesiredState).To(Equal(state))
			g.Expect(current.Status.Phase).To(Equal(phase))
			if phase == imp.VMPhaseSuspended {
				g.Expect(current.Status.RuntimePID).To(BeZero())
				g.Expect(current.Status.SuspendSnapshotPath).NotTo(BeEmpty())
				g.Expect(current.Status.SuspendedAt).NotTo(BeNil())
				suspended = current
			} else {
				g.Expect(current.Status.RuntimePID).To(BeNumerically(">", 0))
				g.Expect(current.Status.SuspendSnapshotPath).To(BeEmpty())
				g.Expect(current.Status.SuspendedAt).To(BeNil())
			}
		}, time.Minute, time.Second).Should(Succeed())
	}
	active, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	conn, target, err := sandboxclient.New(active, k8s, key, opts)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = conn.Close() }()
	before := gwpb.NewSandboxGatewayClient(conn)
	boot := guestBootID(active, before, target)
	command := blockedGuestExec(active, before, target)
	terminal := blockedTerminal(active, before, target)
	request(active, imp.VMDesiredStateSuspended, imp.VMPhaseSuspended)
	_, err = command.Recv()
	Expect(status.Code(err)).To(Equal(codes.Unavailable))
	_, err = terminal.Recv()
	Expect(status.Code(err)).To(Equal(codes.Unavailable))
	_, err = before.Stat(active, &gwpb.StatRequest{Vm: target, Path: "/tmp"})
	Expect(status.Code(err)).To(Equal(codes.Unavailable))
	Expect(active.Err()).NotTo(HaveOccurred())
	cancel()

	By("interrupting active and pending peer calls and checking a new guest on the replacement runtime")
	verifyRuntimeLoss(ctx, k8s, peer, path, opts)

	By("resuming the original suspended VM from the same snapshot")
	request(ctx, imp.VMDesiredStateRunning, imp.VMPhaseRunning)
	waitForGuestEcho(ctx, k8s, sb, opts)
	after, restored, err := sandboxclient.New(ctx, k8s, key, opts)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = after.Close() }()
	clientAfter := gwpb.NewSandboxGatewayClient(after)
	Expect(guestBootID(ctx, clientAfter, restored)).To(Equal(boot))
	read, err := clientAfter.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: restored, Path: path})
	Expect(err).NotTo(HaveOccurred())
	Expect(read.GetContent()).To(Equal([]byte(sb.UID)))
	fmt.Println("Verified the suspended guest kept its boot ID and owner file across runtime replacement")
	fmt.Println("Verified active command and terminal interruption, suspended denial and same-boot gateway recovery")
}

// A reused snapshot path alone cannot identify a suspend cycle.
func verifySuspendedAcrossRestart(before, after *imp.ImpVM) {
	Expect(after.Generation).To(Equal(before.Generation))
	Expect(after.Spec.DesiredState).To(Equal(imp.VMDesiredStateSuspended))
	Expect(after.Status.Phase).To(Equal(imp.VMPhaseSuspended))
	Expect(after.Status.RuntimePID).To(BeZero())
	Expect(after.Status.SuspendSnapshotPath).To(Equal(before.Status.SuspendSnapshotPath))
	Expect(after.Status.SuspendedAt).NotTo(BeNil())
	Expect(after.Status.SuspendedAt).To(Equal(before.Status.SuspendedAt))
}

// The one-byte marker confirms dispatch. No writer ever releases the FIFO.
func blockedGuestExec(ctx context.Context, c gwpb.SandboxGatewayClient, vm *gwpb.VMRef) gwpb.SandboxGateway_ExecClient {
	stream, err := c.Exec(ctx, &gwpb.ExecRequest{
		Vm: vm, TimeoutSeconds: 60,
		Command: []string{"/bin/sh", "-ec", `mkfifo -m 600 "$1"
printf M
exec cat "$1"`, "sh", "/tmp/imp-block-" + rand.Text()},
	})
	Expect(err).NotTo(HaveOccurred())
	frame, err := stream.Recv()
	Expect(err).NotTo(HaveOccurred())
	Expect(frame.GetFinal()).To(BeFalse())
	Expect(frame.GetStdout()).To(Equal("M"))
	Expect(frame.GetStderr()).To(BeEmpty())
	return stream
}

// Only the broker reserves a setup slot before the first Terminal frame.
// One overflow response proves all slots are held, without racing a Stat
// against the last Terminal for the final slot.
func waitingTerminals(ctx context.Context, c gwpb.SandboxGatewayClient, vm *gwpb.VMRef) <-chan codes.Code {
	const slots = 32
	responses := make(chan codes.Code, slots+1)
	for range slots + 1 {
		stream, err := c.Terminal(ctx)
		Expect(err).NotTo(HaveOccurred())
		go func() {
			_, err := stream.Recv()
			responses <- status.Code(err)
		}()
	}
	Expect(<-responses).To(Equal(codes.ResourceExhausted))
	_, err := c.Stat(ctx, &gwpb.StatRequest{Vm: vm, Path: "/tmp"})
	Expect(status.Code(err)).To(Equal(codes.ResourceExhausted))
	return responses
}

// This client comes from the disposable Kind node itself. Only replace the
// runtime DaemonSet pod for this fixture, with a precondition on its exact UID.
func verifyRuntimeLoss(ctx context.Context, k8s client.Client, sb *sandbox.ImpSandbox, path string, opts sandboxclient.Options) {
	runtimePod := func(g Gomega) *corev1.Pod {
		var pods corev1.PodList
		g.Expect(k8s.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{"app.kubernetes.io/component": "runtime"})).To(Succeed())
		g.Expect(len(pods.Items)).To(Equal(1))
		pod := &pods.Items[0]
		owner := metav1.GetControllerOf(pod)
		g.Expect(owner).NotTo(BeNil())
		g.Expect(owner.Kind).To(Equal("DaemonSet"))
		g.Expect(owner.Name).To(Equal("imp-runtime"))
		g.Expect(pod.Spec.NodeName).To(Equal("imp-e2e-control-plane"))
		g.Expect(pod.DeletionTimestamp).To(BeNil())
		g.Expect(len(pod.Spec.Containers)).To(Equal(1))
		g.Expect(pod.Spec.Containers[0].Name).To(Equal("runtime"))
		g.Expect(pod.Spec.Containers[0].Image).To(Equal("local/imp-agent:e2e"))
		g.Expect(len(pod.Status.ContainerStatuses)).To(Equal(1))
		g.Expect(pod.Status.ContainerStatuses[0].Ready).To(BeTrue())
		return pod
	}
	var old *corev1.Pod
	Eventually(func(g Gomega) { old = runtimePod(g) }, time.Minute, time.Second).Should(Succeed())
	loss, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	key := client.ObjectKeyFromObject(sb)
	var original imp.ImpVM
	Expect(k8s.Get(loss, key, &original)).To(Succeed())
	Expect(original.UID).NotTo(BeEmpty())
	Expect(metav1.IsControlledBy(&original, sb)).To(BeTrue())
	Expect(original.DeletionTimestamp).To(BeNil())
	Expect(original.Spec.Lifecycle).To(Equal(imp.VMLifecyclePersistent))
	Expect(original.Spec.RestartPolicy).To(BeNil())
	Expect(original.Spec.NodeName).To(Equal(old.Spec.NodeName))
	Expect(original.Status.Phase).To(Equal(imp.VMPhaseRunning))
	conn, vm, err := sandboxclient.New(loss, k8s, key, opts)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = conn.Close() }()
	c := gwpb.NewSandboxGatewayClient(conn)
	marker, err := c.ReadFile(loss, &gwpb.ReadFileRequest{Vm: vm, Path: path})
	Expect(err).NotTo(HaveOccurred())
	Expect(marker.GetContent()).To(Equal([]byte(sb.UID)))

	// Both calls have returned a guest frame and released their setup slots.
	command := blockedGuestExec(loss, c, vm)
	terminal := blockedTerminal(loss, c, vm)
	pending := waitingTerminals(loss, c, vm)
	Expect(k8s.Delete(loss, old, client.Preconditions{UID: &old.UID})).To(Succeed())
	_, err = command.Recv()
	Expect(status.Code(err)).To(Equal(codes.Unavailable))
	_, err = terminal.Recv()
	Expect(status.Code(err)).To(Equal(codes.Unavailable))
	for range cap(pending) - 1 {
		Expect(<-pending).To(Equal(codes.Unavailable))
	}
	Expect(loss.Err()).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		next := runtimePod(g)
		g.Expect(next.UID).NotTo(Equal(old.UID))
		g.Expect(metav1.GetControllerOf(next).UID).To(Equal(metav1.GetControllerOf(old).UID))
	}, 2*time.Minute, 2*time.Second).Should(Succeed())

	// A new sandbox guarantees a newly issued identity, even if a previous
	// session has not yet expired. This does not assume old VM state survives.
	fresh := &sandbox.ImpSandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: sb.Namespace, GenerateName: "guest-recovery-"},
		Spec:       sb.Spec,
	}
	Expect(k8s.Create(ctx, fresh)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Expect(client.IgnoreNotFound(k8s.Delete(ctx, fresh, client.Preconditions{UID: &fresh.UID}))).To(Succeed())
	})
	Expect(fresh.UID).NotTo(Equal(sb.UID))
	waitForGuestEcho(ctx, k8s, fresh, opts)
	probe, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	after, target, err := sandboxclient.New(probe, k8s, client.ObjectKeyFromObject(fresh), opts)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = after.Close() }()
	Expect(target.GetNamespace()).To(Equal(fresh.Namespace))
	Expect(target.GetVmName()).To(Equal(fresh.Name))
	recovered := gwpb.NewSandboxGatewayClient(after)
	_, err = recovered.ReadFile(probe, &gwpb.ReadFileRequest{Vm: target, Path: path})
	Expect(status.Code(err)).To(Equal(codes.NotFound))
	fmt.Println("Verified active command and terminal loss on runtime replacement and absent peer marker in the new guest")
	fmt.Println("Verified runtime loss during 32 pending terminal setups and fresh guest access after restart")

	// Discovery reads Kubernetes status. Check the actual guest separately
	// before the test sends any event that could refresh that status.
	previous, ref, err := sandboxclient.New(probe, k8s, key, opts)
	discovered := err == nil
	if discovered {
		defer func() { _ = previous.Close() }()
		Expect(ref.GetNamespace()).To(Equal(vm.GetNamespace()))
		Expect(ref.GetVmName()).To(Equal(vm.GetVmName()))
		_, err = gwpb.NewSandboxGatewayClient(previous).ReadFile(probe, &gwpb.ReadFileRequest{Vm: ref, Path: path})
		Expect(status.Code(err)).To(Equal(codes.Unavailable))
	} else {
		// Independent reconciliation may already have withdrawn the target.
		Expect(err.Error()).To(BeElementOf("sandbox has no ready VM and session", "backing VM ownership or placement is not current"))
		var failed imp.ImpVM
		Expect(k8s.Get(probe, key, &failed)).To(Succeed())
		Expect(failed.UID).To(Equal(original.UID))
		Expect(failed.Status.Phase).To(Equal(imp.VMPhaseFailed))
	}
	info, err := recovered.Stat(probe, &gwpb.StatRequest{Vm: target, Path: "/tmp"})
	Expect(err).NotTo(HaveOccurred())
	Expect(info.GetIsDir()).To(BeTrue())
	Expect(probe.Err()).NotTo(HaveOccurred())
	fmt.Printf("Verified original guest unavailable before watch probe and fresh guest directory, discovered=%t\n", discovered)

	By("checking failure reporting for the same previously running peer")
	var marked bool
	Eventually(ctx, func(g Gomega) {
		marked = checkLostPeer(g, ctx, k8s, sb, &original)
	}, time.Minute, time.Second).Should(Succeed())
	denied, _, err := sandboxclient.New(ctx, k8s, key, opts)
	if denied != nil {
		_ = denied.Close()
	}
	Expect(err).To(MatchError("sandbox has no ready VM and session"))
	fmt.Printf("Verified original running peer Failed, sandbox VMFailed and discovery refusal, watch probe applied=%t\n", marked)
}

// Check the original VM only after the replacement runtime served a new guest.
// A metadata event can trigger reconciliation. This does not time automatic detection.
func checkLostPeer(g Gomega, ctx context.Context, k8s client.Client, sb *sandbox.ImpSandbox, original *imp.ImpVM) bool {
	key := client.ObjectKeyFromObject(sb)
	var vm imp.ImpVM
	g.Expect(k8s.Get(ctx, key, &vm)).To(Succeed())
	g.Expect(vm.UID).To(Equal(original.UID))
	g.Expect(vm.Generation).To(Equal(original.Generation))
	g.Expect(metav1.IsControlledBy(&vm, sb)).To(BeTrue())
	g.Expect(vm.DeletionTimestamp).To(BeNil())
	g.Expect(vm.Spec.NodeName).To(Equal(original.Spec.NodeName))
	g.Expect(vm.Spec.Lifecycle).To(Equal(imp.VMLifecyclePersistent))
	g.Expect(vm.Spec.RestartPolicy).To(BeNil())

	const probe = "e2e.imp.dev/runtime-loss-probe"
	g.Expect(original.Annotations).NotTo(HaveKey(probe))
	marked := vm.Annotations[probe] == string(original.UID)
	if vm.Status.Phase == imp.VMPhaseRunning && !marked {
		g.Expect(vm.Annotations).NotTo(HaveKey(probe))
		base := vm.DeepCopy()
		metav1.SetMetaDataAnnotation(&vm.ObjectMeta, probe, string(original.UID))
		g.Expect(k8s.Patch(ctx, &vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
	}
	g.Expect(vm.Status.Phase).To(Equal(imp.VMPhaseFailed))
	var current sandbox.ImpSandbox
	g.Expect(k8s.Get(ctx, key, &current)).To(Succeed())
	g.Expect(current.UID).To(Equal(sb.UID))
	g.Expect(current.DeletionTimestamp).To(BeNil())
	g.Expect(current.Status.VMName).To(Equal(vm.Name))
	ready := apimeta.FindStatusCondition(current.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Reason).To(Equal("VMFailed"))
	return marked
}

// Check the admitted pod and its live filesystem after the guest echo succeeds.
// Never dial the management endpoints. Their presence on the same node is the control.
func verifyGatewayMounts(ctx context.Context, k8s client.Client) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	const node = "imp-e2e-control-plane"
	const broker = "/run/imp/sandbox-broker"
	var pods corev1.PodList
	Expect(k8s.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{"app.kubernetes.io/component": "gateway"})).To(Succeed())
	Expect(len(pods.Items)).To(Equal(1))
	pod := &pods.Items[0]
	owner := metav1.GetControllerOf(pod)
	Expect(owner).NotTo(BeNil())
	Expect(owner.Kind).To(Equal("DaemonSet"))
	Expect(owner.Name).To(Equal("imp-sandbox-gateway"))
	Expect(pod.Spec.NodeName).To(Equal(node))
	Expect(pod.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
	Expect(len(pod.Spec.Containers)).To(Equal(1))
	gateway := pod.Spec.Containers[0]
	Expect(gateway.Name).To(Equal("gateway"))
	var hostPaths, mounts []string
	for _, v := range pod.Spec.Volumes {
		if v.HostPath == nil {
			continue
		}
		hostPaths = append(hostPaths, v.HostPath.Path)
		for _, m := range gateway.VolumeMounts {
			if m.Name == v.Name {
				Expect(m.ReadOnly).To(BeTrue())
				mounts = append(mounts, m.MountPath)
			}
		}
	}
	Expect(hostPaths).To(ConsistOf(broker))
	Expect(mounts).To(ConsistOf(broker))

	const vm = "/run/imp/sockets/default-gateway-guest"
	for _, path := range []string{broker + "/guest.sock", "/run/imp/runtime.sock", vm + ".sock", vm + ".vsock"} {
		Expect(exec.CommandContext(ctx, "docker", "exec", node, "test", "-S", path).Run()).To(Succeed(), "missing socket on Kind node: %s", path)
	}
	out, err := exec.CommandContext(ctx, "kubectl", "--context", "kind-imp-e2e", "-n", namespace, "exec", pod.Name, "-c", "gateway", "--", "/gateway-mounts").Output()
	Expect(err).NotTo(HaveOccurred())
	Expect(string(out)).To(Equal("gateway mounts verified\n"))
	fmt.Println("Verified read-only broker mount and absence of runtime, Firecracker and VSOCK paths inside the gateway")
}

func verifyBrokerFileStream(ctx context.Context, gateway gwpb.SandboxGatewayClient, vm *gwpb.VMRef) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	const payloadSize = 1<<20 + 1
	const chunkSize = 64 << 10
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	path := fmt.Sprintf("/tmp/imp-e2e-stream-%d.bin", time.Now().UnixNano())

	up, err := gateway.UploadFile(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(up.Send(&gwpb.UploadFileRequest{Vm: vm, Path: path, Size: payloadSize})).To(Succeed())
	for chunk := range slices.Chunk(payload, chunkSize) {
		Expect(up.Send(&gwpb.UploadFileRequest{Content: chunk})).To(Succeed())
	}
	receipt, err := up.CloseAndRecv() // half-close commits per the wire contract
	Expect(err).NotTo(HaveOccurred())
	Expect(receipt.GetBytesWritten()).To(Equal(int64(payloadSize)))

	down, err := gateway.DownloadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: path})
	Expect(err).NotTo(HaveOccurred())
	for chunk := range slices.Chunk(payload, chunkSize) {
		frame, err := down.Recv()
		Expect(err).NotTo(HaveOccurred())
		Expect(frame.GetSize()).To(Equal(int64(payloadSize)))
		Expect(frame.GetTruncated()).To(BeFalse())
		Expect(bytes.Equal(frame.GetContent(), chunk)).To(BeTrue(), "download chunk differs")
	}
	_, err = down.Recv()
	Expect(err).To(MatchError(io.EOF))

	_, err = gateway.Remove(ctx, &gwpb.RemoveRequest{Vm: vm, Path: path})
	Expect(err).NotTo(HaveOccurred())
	_, err = gateway.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: path})
	Expect(status.Code(err)).To(Equal(codes.NotFound))
}

func verifyBrokerTerminal(ctx context.Context, gateway gwpb.SandboxGatewayClient, vm *gwpb.VMRef) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	ts, err := gateway.Terminal(ctx)
	Expect(err).NotTo(HaveOccurred())
	script := "read -r v && printf 'REPLY:%s\\n' \"$v\" && stty size"
	Expect(ts.Send(&gwpb.TerminalRequest{Vm: vm, Command: []string{"/bin/sh", "-c", script}, Rows: 40, Cols: 100})).To(Succeed())
	Expect(ts.Send(&gwpb.TerminalRequest{Rows: 24, Cols: 80})).To(Succeed())
	Expect(ts.Send(&gwpb.TerminalRequest{Input: []byte("VQ7\n")})).To(Succeed())

	var out strings.Builder
	for {
		frame, err := ts.Recv()
		Expect(err).NotTo(HaveOccurred())
		out.Write(frame.GetOutput())
		if frame.GetFinal() {
			Expect(frame.GetExitCode()).To(BeZero())
			break
		}
	}
	// Leave input open. An early guest exit must still complete the RPC.
	_, err = ts.Recv()
	Expect(err).To(MatchError(io.EOF))
	Expect(strings.Contains(out.String(), "REPLY:VQ7")).To(BeTrue(), "missing reply from the guest shell")
	Expect(strings.Contains(out.String(), "24 80")).To(BeTrue(), "guest did not observe the PTY resize")
}

func verifyBrokerProcess(ctx context.Context, gateway gwpb.SandboxGatewayClient, vm *gwpb.VMRef, beforeCancel func(string)) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	stream, err := gateway.RunProcess(ctx, &gwpb.ExecRequest{
		Vm:             vm,
		Command:        []string{"/bin/sleep", "60"},
		TimeoutSeconds: 15,
	})
	Expect(err).NotTo(HaveOccurred())

	first, err := stream.Recv()
	Expect(err).NotTo(HaveOccurred())
	handle := first.GetHandle()
	Expect(handle != "" && !first.GetFinal()).To(BeTrue(), "launch must report a live handle")

	if beforeCancel != nil {
		beforeCancel(handle)
	}

	request := &gwpb.CancelProcessRequest{Vm: vm, Handle: handle}
	_, err = gateway.CancelProcess(ctx, request)
	Expect(err).NotTo(HaveOccurred())

	final, err := stream.Recv()
	Expect(err).NotTo(HaveOccurred())
	Expect(final.GetHandle() == handle && final.GetFinal() && final.GetCanceled()).
		To(BeTrue(), "cancellation must retire the same handle with a canceled final event")

	_, err = stream.Recv()
	Expect(err).To(MatchError(io.EOF))

	_, err = gateway.CancelProcess(ctx, request)
	Expect(status.Code(err)).To(Equal(codes.NotFound))
}

func verifyBrokerExec(ctx context.Context, gateway gwpb.SandboxGatewayClient, vm *gwpb.VMRef) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// The guest cannot finish until the client has received both channels.
	fifo := "/tmp/imp-exec-" + rand.Text()
	run := func(script string) gwpb.SandboxGateway_ExecClient {
		stream, err := gateway.Exec(ctx, &gwpb.ExecRequest{
			Vm: vm, TimeoutSeconds: 15,
			Command: []string{"/bin/sh", "-ec", script, "sh", fifo},
		})
		Expect(err).NotTo(HaveOccurred())
		return stream
	}
	stream := run(`mkfifo -m 600 "$1"
trap 'rm -f "$1"' EXIT
printf before
printf diagnostic >&2
read -r answer < "$1"
printf %s "$answer"
exit 9`)
	var stdout, stderr string
	released := false
	for {
		frame, err := stream.Recv()
		Expect(err).NotTo(HaveOccurred())
		stdout += frame.GetStdout()
		stderr += frame.GetStderr()
		if frame.GetFinal() {
			Expect(released).To(BeTrue(), "guest exited before both output channels arrived")
			Expect(frame.GetExitCode()).To(Equal(int32(9)))
			break
		}
		if released || stdout != "before" || stderr != "diagnostic" {
			continue
		}
		released = true
		release := run(`printf 'after\n' > "$1"`)
		final, err := release.Recv()
		Expect(err).NotTo(HaveOccurred())
		Expect(final.GetFinal()).To(BeTrue())
		Expect(final.GetExitCode()).To(BeZero())
		_, err = release.Recv()
		Expect(err).To(MatchError(io.EOF))
	}
	Expect(stdout).To(Equal("beforeafter"))
	Expect(stderr).To(Equal("diagnostic"))
	_, err := stream.Recv()
	Expect(err).To(MatchError(io.EOF))
}

// The child reads only fixture objects. Never print a kubectl response or a process error body.
func verifyPackedClient(ctx context.Context, key client.ObjectKey, opts sandboxclient.Options) {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	script := os.Getenv("IMP_E2E_PACKED_CLIENT")
	Expect(script).NotTo(BeEmpty())
	cmd := exec.CommandContext(ctx, "node", script, opts.Authority, key.Namespace, key.Name)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "KUBECONFIG=" + os.Getenv("KUBECONFIG")}
	cmd.Stdin = bytes.NewReader(opts.CA)
	var result bytes.Buffer
	cmd.Stdout = &result
	err := cmd.Run()
	Expect(err).NotTo(HaveOccurred())
	Expect(result.String() == "ok").To(BeTrue(), "packed gateway client did not finish")
}

func waitForGuestEcho(ctx context.Context, k8s client.Client, sb *sandbox.ImpSandbox, opts sandboxclient.Options) {
	key := client.ObjectKeyFromObject(sb)
	By("waiting for a ready VM and a guest-confirmed response")
	// Only this idempotent echo probe is retried during guest-agent startup.
	Eventually(func(g Gomega) {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		conn, vm, err := sandboxclient.New(attempt, k8s, key, opts)
		g.Expect(err).NotTo(HaveOccurred())
		defer func() { _ = conn.Close() }()
		g.Expect(vm.GetNamespace()).To(Equal(key.Namespace))
		g.Expect(vm.GetVmName()).To(Equal(key.Name))
		probe := "imp-gateway-" + string(sb.UID)
		stream, err := gwpb.NewSandboxGatewayClient(conn).Exec(attempt, &gwpb.ExecRequest{
			Vm: vm, Command: []string{"/bin/echo", probe}, TimeoutSeconds: 5,
		})
		g.Expect(err).NotTo(HaveOccurred())
		var output strings.Builder
		var terminal bool
		for {
			frame, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if status.Code(err) == codes.FailedPrecondition {
				StopTrying("gateway configuration prevents the guest command").Wrap(err).Now()
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(terminal).To(BeFalse())
			output.WriteString(frame.GetStdout())
			g.Expect(frame.GetStderr()).To(BeEmpty())
			terminal = frame.GetFinal()
			if terminal {
				g.Expect(frame.GetExitCode()).To(BeZero())
			}
		}
		g.Expect(terminal).To(BeTrue())
		g.Expect(output.String()).To(Equal(probe + "\n"))
	}, 4*time.Minute, 3*time.Second).Should(Succeed())
}

func verifyGuestIsolation(ctx context.Context, k8s client.Client, first *sandbox.ImpSandbox, opts sandboxclient.Options) (*sandbox.ImpSandbox, string) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "imp-peer-"}}
	Expect(k8s.Create(ctx, ns)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Expect(client.IgnoreNotFound(k8s.Delete(ctx, ns, client.Preconditions{UID: &ns.UID}))).To(Succeed())
	})
	second := &sandbox.ImpSandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: first.Name},
		Spec:       first.Spec,
	}
	Expect(k8s.Create(ctx, second)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Expect(client.IgnoreNotFound(k8s.Delete(ctx, second, client.Preconditions{UID: &second.UID}))).To(Succeed())
	})
	Expect(second.UID).NotTo(Equal(first.UID))
	waitForGuestEcho(ctx, k8s, second, opts)

	// Resolve both sessions after boot so the second launch cannot age out the first.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	type target struct {
		client gwpb.SandboxGatewayClient
		vm     *gwpb.VMRef
		marker []byte
	}
	path := "/tmp/imp-tenant-" + rand.Text()
	var guests []target
	for _, sb := range []*sandbox.ImpSandbox{first, second} {
		conn, vm, err := sandboxclient.New(ctx, k8s, client.ObjectKeyFromObject(sb), opts)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = conn.Close() }()
		Expect(vm.GetNamespace()).To(Equal(sb.Namespace))
		Expect(vm.GetVmName()).To(Equal(first.Name))
		gateway := gwpb.NewSandboxGatewayClient(conn)
		marker := []byte(sb.UID)
		_, err = gateway.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: vm, Path: path, Content: marker})
		Expect(err).NotTo(HaveOccurred())
		guests = append(guests, target{gateway, vm, marker})
	}
	checkFiles := func() {
		for _, guest := range guests {
			read, err := guest.client.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: guest.vm, Path: path})
			Expect(err).NotTo(HaveOccurred())
			Expect(read.GetContent()).To(Equal(guest.marker))
			_, err = guest.client.Stat(ctx, &gwpb.StatRequest{Vm: guest.vm, Path: path + "-upload"})
			Expect(status.Code(err)).To(Equal(codes.NotFound))
		}
	}
	checkFiles()
	// Reject the peer's cancellation while the handle is live. The owner
	// must still be able to cancel it and drain the final event.
	for i, owner := range guests {
		peer := guests[1-i]
		verifyBrokerProcess(ctx, owner.client, owner.vm, func(handle string) {
			verifyForeignCalls(ctx, peer.client, owner.vm, path, handle)
		})
	}
	checkFiles()
	return second, path
}

func verifyForeignCalls(ctx context.Context, c gwpb.SandboxGatewayClient, vm *gwpb.VMRef, path, handle string) {
	var want, observed []string
	for _, method := range gwpb.SandboxGateway_ServiceDesc.Methods {
		want = append(want, method.MethodName)
	}
	for _, stream := range gwpb.SandboxGateway_ServiceDesc.Streams {
		want = append(want, stream.StreamName)
	}
	check := func(method string, err error) {
		Expect(status.Code(err)).To(Equal(codes.PermissionDenied), method)
		observed = append(observed, method)
	}

	_, err := c.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: path})
	check("ReadFile", err)

	_, err = c.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: vm, Path: path, Content: []byte("test")})
	check("WriteFile", err)

	_, err = c.Stat(ctx, &gwpb.StatRequest{Vm: vm, Path: path})
	check("Stat", err)

	_, err = c.ListDir(ctx, &gwpb.ListDirRequest{Vm: vm, Path: "/tmp"})
	check("ListDir", err)

	_, err = c.Remove(ctx, &gwpb.RemoveRequest{Vm: vm, Path: path})
	check("Remove", err)

	_, err = c.CancelProcess(ctx, &gwpb.CancelProcessRequest{Vm: vm, Handle: handle})
	check("CancelProcess", err)

	es, err := c.Exec(ctx, &gwpb.ExecRequest{Vm: vm, Command: []string{"/bin/true"}})
	if err == nil {
		_, err = es.Recv()
	}
	check("Exec", err)

	rs, err := c.RunProcess(ctx, &gwpb.ExecRequest{Vm: vm, Command: []string{"/bin/true"}})
	if err == nil {
		_, err = rs.Recv()
	}
	check("RunProcess", err)

	ds, err := c.DownloadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: path})
	if err == nil {
		_, err = ds.Recv()
	}
	check("DownloadFile", err)

	us, err := c.UploadFile(ctx)
	if err == nil {
		err = us.Send(&gwpb.UploadFileRequest{Vm: vm, Path: path + "-upload", Size: 0})
		if err == nil || errors.Is(err, io.EOF) {
			_, err = us.CloseAndRecv()
		}
	}
	check("UploadFile", err)

	ts, err := c.Terminal(ctx)
	if err == nil {
		err = ts.Send(&gwpb.TerminalRequest{Vm: vm, Rows: 24, Cols: 80, Command: []string{"/bin/true"}})
		if err == nil || errors.Is(err, io.EOF) {
			_, err = ts.Recv()
		}
	}
	check("Terminal", err)
	Expect(observed).To(ConsistOf(want))
}
