package sandboxclient

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/sandboxgateway"
)

type fixture struct {
	sb     sandbox.ImpSandbox
	vm     imp.ImpVM
	node   corev1.Node
	secret corev1.Secret
}

func readySandbox() *fixture {
	f := &fixture{}
	f.sb.ObjectMeta = metav1.ObjectMeta{Namespace: "tenant", Name: "demo", UID: "current"}
	f.sb.Status.VMName = "backing"
	f.sb.Status.SessionSecretRef = &imp.LocalObjectRef{Name: "demo-session"}
	f.sb.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	owner := metav1.NewControllerRef(&f.sb, sandbox.GroupVersion.WithKind("ImpSandbox"))
	f.vm.ObjectMeta = metav1.ObjectMeta{Namespace: f.sb.Namespace, Name: "backing", OwnerReferences: []metav1.OwnerReference{*owner}}
	f.vm.Spec.NodeName = "node-a"
	f.vm.Status.NodeName = "node-a"
	f.vm.Status.Phase = imp.VMPhaseRunning
	f.vm.Status.Conditions = []metav1.Condition{
		{Type: imp.ConditionNodeHealthy, Status: metav1.ConditionTrue},
		{Type: imp.ConditionReady, Status: metav1.ConditionTrue},
	}
	f.secret.ObjectMeta = metav1.ObjectMeta{Namespace: f.sb.Namespace, Name: "demo-session", OwnerReferences: []metav1.OwnerReference{*owner}}
	f.secret.Data = map[string][]byte{"token": []byte("fixture")}
	f.node.Name = "node-a"
	f.node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	f.node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: "192.0.2.1"}, {Type: corev1.NodeInternalIP, Address: "2001:db8::3"}}
	return f
}

func (f *fixture) reader(t *testing.T) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, sandbox.AddToScheme(scheme))
	require.NoError(t, imp.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(&f.sb, &f.vm, &f.node, &f.secret).Build()
}

func TestResolve(t *testing.T) {
	f := readySandbox()
	key := client.ObjectKeyFromObject(&f.sb)
	target, err := resolve(t.Context(), f.reader(t), key)
	require.NoError(t, err)
	require.Equal(t, "2001:db8::3", target.ip)
	require.Equal(t, "backing", target.identity.vm)
	require.Equal(t, "tenant", target.identity.namespace)
	require.Equal(t, "current", target.identity.uid)
	for name, mutate := range map[string]func(*fixture){
		"not ready":             func(f *fixture) { f.sb.Status.Conditions = nil },
		"no session":            func(f *fixture) { f.sb.Status.SessionSecretRef = nil },
		"other namespace":       func(f *fixture) { f.vm.Namespace = "other" },
		"stale VM":              func(f *fixture) { f.vm.OwnerReferences[0].UID = "previous" },
		"wrong kind":            func(f *fixture) { f.vm.OwnerReferences[0].Kind = "Other" },
		"unowned Secret":        func(f *fixture) { f.secret.OwnerReferences = nil },
		"empty token":           func(f *fixture) { f.secret.Data = nil },
		"stopped":               func(f *fixture) { f.vm.Status.Phase = imp.VMPhaseFailed },
		"rescheduling":          func(f *fixture) { f.vm.Spec.NodeName = "node-b" },
		"missing node":          func(f *fixture) { f.node.Name = "node-b" },
		"node readiness absent": func(f *fixture) { f.node.Status.Conditions = nil },
		"node unhealthy":        func(f *fixture) { f.node.Status.Conditions[0].Status = corev1.ConditionFalse },
		"node disconnected":     func(f *fixture) { f.node.Status.Conditions[0].Status = corev1.ConditionUnknown },
		"network unavailable": func(f *fixture) {
			f.node.Status.Conditions = append(f.node.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeNetworkUnavailable, Status: corev1.ConditionTrue})
		},
		"node loss observed by operator": func(f *fixture) { f.vm.Status.Conditions[0].Status = metav1.ConditionFalse },
		"guest check failing":            func(f *fixture) { f.vm.Status.Conditions[1].Status = metav1.ConditionFalse },
		"guest check pending":            func(f *fixture) { f.vm.Status.Conditions[1].Status = metav1.ConditionUnknown },
		"missing VM readiness":           func(f *fixture) { f.vm.Status.Conditions = f.vm.Status.Conditions[:1] },
		"missing VM node health":         func(f *fixture) { f.vm.Status.Conditions = f.vm.Status.Conditions[1:] },
		"external only":                  func(f *fixture) { f.node.Status.Addresses = f.node.Status.Addresses[:1] },
		"not an IP":                      func(f *fixture) { f.node.Status.Addresses[1].Address = "other.example" },
		"loopback":                       func(f *fixture) { f.node.Status.Addresses[1].Address = "127.0.0.1" },
	} {
		t.Run(name, func(t *testing.T) {
			f := readySandbox()
			mutate(f)
			_, err := resolve(t.Context(), f.reader(t), key)
			require.Error(t, err)
		})
	}
}

func TestGatewayTransport(t *testing.T) {
	// Use the standard library test certificate for a real TLS handshake.
	ts := httptest.NewTLSServer(nil)
	ts.Close()
	key := []byte("fixture")
	gw, err := sandboxgateway.NewServer(sandboxgateway.Options{SocketDir: t.TempDir(), HMACKey: key})
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: ts.TLS.Certificates, MinVersion: tls.VersionTLS13,
	})), grpc.UnaryInterceptor(gw.AuthUnary))
	healthpb.RegisterHealthServer(server, health.NewServer())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	port := lis.Addr().(*net.TCPAddr).Port
	bearer, err := sandboxgateway.IssueSession(key, "current", "tenant", "backing", time.Now().Add(time.Minute))
	require.NoError(t, err)
	identity := session{uid: "current", namespace: "tenant", vm: "backing", token: bearer}
	opts := Options{Authority: ts.Certificate().DNSNames[0], Port: port, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})}
	// Construct the actual client from API objects without contacting the fixture IP.
	f := readySandbox()
	conn, vm, err := New(t.Context(), f.reader(t), client.ObjectKeyFromObject(&f.sb), Options{Authority: opts.Authority, CA: opts.CA})
	require.NoError(t, err)
	require.Equal(t, "passthrough:///[2001:db8::3]:9443", conn.Target())
	require.Equal(t, f.sb.Status.VMName, vm.GetVmName())
	require.Equal(t, f.sb.Namespace, vm.GetNamespace())
	require.NoError(t, conn.Close())
	check := func(ctx context.Context, opts Options, id session) error {
		conn, err := connect("127.0.0.1", id, opts)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, check(ctx, opts, identity))
	other := identity
	other.uid = "wrong"
	require.Equal(t, codes.Unauthenticated, status.Code(check(ctx, opts, other)))
	untrusted := opts
	untrusted.CA = nil
	require.Error(t, check(ctx, untrusted, identity))
	wrong := opts
	wrong.Authority = "other.example"
	require.Equal(t, codes.Unavailable, status.Code(check(ctx, wrong, identity)))
}
