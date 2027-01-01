package sandboxgateway

import (
	"context"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

const (
	metaAuthorization = "authorization"
	metaSandboxUID    = "imp-sandbox-uid"
	metaSandboxNS     = "imp-sandbox-namespace"
	metaSandboxVMName = "imp-sandbox-vm-name"
	bearerPrefix      = "bearer "
)

type principal struct {
	vmUID     string
	socket    string
	control   string
	uid       string
	namespace string
	vmName    string
	expires   time.Time
}

type principalContextKey struct{}

type serverStreamWithContext struct {
	grpc.ServerStream
	ctx context.Context
}

func (s serverStreamWithContext) Context() context.Context { return s.ctx }

// AuthUnary and AuthStream enforce a bearer token cryptographically bound to
// a sandbox UID and its backing VM. Every data-plane handler verifies its
// request VMRef against this principal before opening a guest socket.
func (s *Server) AuthUnary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	ctx, err := s.authorize(ctx)
	if err != nil {
		return nil, err
	}
	// Check the public target even when the node broker is unavailable.
	if target, ok := req.(interface{ GetVm() *gwpb.VMRef }); ok && s.resolve == nil {
		if _, err := s.requireVM(ctx, target.GetVm()); err != nil {
			return nil, err
		}
	}
	return handler(ctx, req)
}

func (s *Server) AuthStream(srv interface{}, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	ctx, err := s.authorize(ss.Context())
	if err != nil {
		return err
	}
	return handler(srv, serverStreamWithContext{ServerStream: ss, ctx: ctx})
}

func (s *Server) authorize(ctx context.Context) (context.Context, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing metadata")
	}
	p, err := metadataPrincipal(md)
	if err != nil {
		return nil, err
	}
	auth := ""
	for _, v := range md.Get(metaAuthorization) {
		if strings.HasPrefix(strings.ToLower(v), bearerPrefix) {
			auth = v[len(bearerPrefix):]
			break
		}
	}
	if auth == "" {
		return nil, status.Error(codes.Unauthenticated, "missing bearer token")
	}
	key := s.hmacKey
	if s.keyFile != "" {
		// The optional projection may arrive after the runtime starts. Re-read on
		// reauthorization so a removed or rotated key fails closed.
		var readErr error
		key, readErr = os.ReadFile(s.keyFile)
		if readErr != nil || len(key) < 32 {
			return nil, status.Error(codes.Unavailable, "broker verification unavailable")
		}
	}
	p.vmUID, p.expires, ok = SessionBinding(key, p.uid, p.namespace, p.vmName, auth)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "invalid token")
	}
	if s.resolve != nil {
		p.socket, ok = s.resolve(p.uid, p.namespace, p.vmName, p.vmUID)
		if !ok || p.socket == "" {
			return nil, status.Error(codes.Unavailable, "sandbox guest unavailable")
		}

		p.control = GuestToken(key, p.uid, p.namespace, p.vmName)
	}
	return context.WithValue(ctx, principalContextKey{}, p), nil
}

func metadataPrincipal(md metadata.MD) (principal, error) {
	values := func(key string) (string, bool) {
		v := md.Get(key)
		if len(v) != 1 || v[0] == "" {
			return "", false
		}
		return v[0], true
	}
	uid, ok := values(metaSandboxUID)
	if !ok {
		return principal{}, status.Error(codes.Unauthenticated, "missing imp-sandbox-uid")
	}
	namespace, ok := values(metaSandboxNS)
	if !ok {
		return principal{}, status.Error(codes.Unauthenticated, "missing imp-sandbox-namespace")
	}
	vmName, ok := values(metaSandboxVMName)
	if !ok {
		return principal{}, status.Error(codes.Unauthenticated, "missing imp-sandbox-vm-name")
	}
	return principal{uid: uid, namespace: namespace, vmName: vmName}, nil
}

func principalFromContext(ctx context.Context) (principal, bool) {
	p, ok := ctx.Value(principalContextKey{}).(principal)
	return p, ok
}
