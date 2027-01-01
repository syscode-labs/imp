// Package sandboxclient resolves one sandbox and dials its node-local gateway.
// It is an internal preview client, with no public SDK compatibility promise.
package sandboxclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	imp "github.com/syscode-labs/imp/api/v1alpha1"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

// Options comes from trusted installation configuration, never VM annotations.
// CA contains PEM trust anchors. Authority is the gateway certificate DNS name.
type Options struct {
	Authority string
	CA        []byte
	Port      int // Zero selects the chart default, 9443.
}

// New resolves the current placement and returns a lazy TLS connection and
// matching RPC target. Close the connection and resolve again after a move.
func New(ctx context.Context, reader client.Reader, key client.ObjectKey, opts Options) (*grpc.ClientConn, *gwpb.VMRef, error) {
	target, err := resolve(ctx, reader, key)
	if err != nil {
		return nil, nil, err
	}
	conn, err := connect(target.ip, target.identity, opts)
	if err != nil {
		return nil, nil, err
	}
	return conn, &gwpb.VMRef{Namespace: key.Namespace, VmName: target.identity.vm}, nil
}

type destination struct {
	ip       string
	identity session
}

func resolve(ctx context.Context, reader client.Reader, key client.ObjectKey) (destination, error) {
	var sb sandbox.ImpSandbox
	if err := reader.Get(ctx, key, &sb); err != nil {
		return destination{}, fmt.Errorf("read sandbox: %w", err)
	}
	ref := sb.Status.SessionSecretRef
	if sb.UID == "" || sb.DeletionTimestamp != nil || !meta.IsStatusConditionTrue(sb.Status.Conditions, "Ready") ||
		sb.Status.VMName == "" || ref == nil || ref.Name == "" {
		return destination{}, fmt.Errorf("sandbox has no ready VM and session")
	}
	owned := func(obj metav1.Object) bool {
		o := metav1.GetControllerOf(obj)
		return obj.GetDeletionTimestamp() == nil && o != nil && o.UID == sb.UID && o.Name == sb.Name &&
			o.Kind == "ImpSandbox" && o.APIVersion == sandbox.GroupVersion.String()
	}
	var vm imp.ImpVM
	if err := reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: sb.Status.VMName}, &vm); err != nil {
		return destination{}, fmt.Errorf("read backing VM: %w", err)
	}
	if !owned(&vm) || vm.Status.Phase != imp.VMPhaseRunning || vm.Spec.NodeName == "" || vm.Spec.NodeName != vm.Status.NodeName {
		return destination{}, fmt.Errorf("backing VM ownership or placement is not current")
	}
	if !meta.IsStatusConditionTrue(vm.Status.Conditions, imp.ConditionReady) ||
		!meta.IsStatusConditionTrue(vm.Status.Conditions, imp.ConditionNodeHealthy) {
		return destination{}, fmt.Errorf("backing VM readiness or node health is unconfirmed")
	}
	var node corev1.Node
	if err := reader.Get(ctx, client.ObjectKey{Name: vm.Spec.NodeName}, &node); err != nil {
		return destination{}, fmt.Errorf("read assigned node: %w", err)
	}
	// The Node can become unreachable before the VM controller observes it.
	ready := false
	for _, condition := range node.Status.Conditions {
		switch condition.Type {
		case corev1.NodeReady:
			ready = condition.Status == corev1.ConditionTrue
		case corev1.NodeNetworkUnavailable:
			if condition.Status == corev1.ConditionTrue {
				return destination{}, fmt.Errorf("assigned node network is unavailable")
			}
		}
	}
	if !ready || node.DeletionTimestamp != nil {
		return destination{}, fmt.Errorf("assigned node is not ready")
	}
	var ip string
	for _, addr := range node.Status.Addresses {
		if addr.Type != corev1.NodeInternalIP {
			continue
		}
		parsed, err := netip.ParseAddr(addr.Address)
		if err == nil && parsed.IsGlobalUnicast() && parsed.Zone() == "" {
			ip = parsed.String()
			break
		}
	}
	if ip == "" {
		return destination{}, fmt.Errorf("no usable internal address for assigned node")
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: ref.Name}, &secret); err != nil {
		return destination{}, fmt.Errorf("read session Secret: %w", err)
	}
	if !owned(&secret) || len(secret.Data["token"]) == 0 {
		return destination{}, fmt.Errorf("session is missing or does not belong to the sandbox")
	}
	return destination{ip: ip, identity: session{uid: string(sb.UID), namespace: sb.Namespace, vm: vm.Name, token: string(secret.Data["token"])}}, nil
}

type session struct{ uid, namespace, vm, token string }

func (s session) RequireTransportSecurity() bool { return true }

func (s session) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{
		"authorization":         "Bearer " + s.token,
		"imp-sandbox-uid":       s.uid,
		"imp-sandbox-namespace": s.namespace,
		"imp-sandbox-vm-name":   s.vm,
	}, nil
}

func connect(ip string, id session, opts Options) (*grpc.ClientConn, error) {
	if opts.Port == 0 {
		opts.Port = 9443
	}
	if opts.Port < 1 || opts.Port > 65535 || len(validation.IsDNS1123Subdomain(opts.Authority)) > 0 || net.ParseIP(opts.Authority) != nil {
		return nil, fmt.Errorf("a gateway DNS authority and valid port are required")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(opts.CA) {
		return nil, fmt.Errorf("gateway CA bundle contains no certificates")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: opts.Authority}
	return grpc.NewClient("passthrough:///"+net.JoinHostPort(ip, strconv.Itoa(opts.Port)),
		grpc.WithAuthority(opts.Authority), grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
		grpc.WithPerRPCCredentials(id))
}
