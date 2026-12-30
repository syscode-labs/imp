package network

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"strings"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrClaimOwner means the address is held by another VM.
var ErrClaimOwner = errors.New("IP claim belongs to another VM")

// LeaseAllocator coordinates IPv4 claims through Kubernetes Lease objects.
// A claim is named deterministically from the ImpNetwork and IP address, so
// Lease creation atomically prevents separate nodes from choosing the same IP.
type LeaseAllocator struct {
	client ctrlclient.Client
	owner  *metav1.OwnerReference
}

// NewLeaseAllocator returns an allocator backed by the supplied Kubernetes client.
func NewLeaseAllocator(client ctrlclient.Client) *LeaseAllocator {
	return &LeaseAllocator{client: client}
}

// WithOwner scopes this copy to the current VM incarnation. An ordinary
// owner reference also lets Kubernetes collect a claim after VM deletion.
func (a LeaseAllocator) WithOwner(owner metav1.OwnerReference) *LeaseAllocator {
	a.owner = &owner
	return &a
}

func (a *LeaseAllocator) heldBy(lease *coordinationv1.Lease, holder string) bool {
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != holder {
		return false
	}
	// Leases created before VM owner references only recorded the VM key.
	if len(lease.OwnerReferences) == 0 {
		return true
	}
	return a.owner != nil && len(lease.OwnerReferences) == 1 && lease.OwnerReferences[0].UID == a.owner.UID
}

// Allocate claims the next free IP in subnet for holder. gateway is reserved;
// when empty, the first host address is used as the gateway.
func (a *LeaseAllocator) Allocate(ctx context.Context, networkKey, subnet, gateway, holder string) (string, error) {
	return a.allocate(ctx, networkKey, subnet, gateway, holder, "")
}

// Claim reserves only the requested host address. A restored guest still
// has the IP from its memory image, even when a lower address is now free.
func (a *LeaseAllocator) Claim(ctx context.Context, networkKey, subnet, gateway, holder, ip string) error {
	if ip == "" {
		return errors.New("missing snapshot IP")
	}
	_, err := a.allocate(ctx, networkKey, subnet, gateway, holder, ip)
	return err
}

func (a *LeaseAllocator) allocate(ctx context.Context, networkKey, subnet, gateway, holder, requested string) (string, error) {
	namespace, err := networkNamespace(networkKey)
	if err != nil {
		return "", err
	}
	if holder == "" {
		return "", fmt.Errorf("lease holder is required")
	}

	_, cidr, err := net.ParseCIDR(subnet)
	if err != nil {
		return "", fmt.Errorf("parse subnet %q: %w", subnet, err)
	}

	if len(cidr.IP) != net.IPv4len {
		return "", errors.New("IP claims require an IPv4 subnet")
	}
	gwIP := nextIP(cidr.IP.To4())
	if gateway != "" {
		gwIP = net.ParseIP(gateway).To4()
		if gwIP == nil {
			return "", fmt.Errorf("parse gateway %q", gateway)
		}
	}

	bcast := broadcastIP(cidr)
	ip := nextIP(cidr.IP.To4())
	if requested != "" {
		ip = net.ParseIP(requested).To4()
		if ip == nil || ip.String() != requested || !cidr.Contains(ip) || ip.Equal(cidr.IP) || ip.Equal(gwIP) || ip.Equal(bcast) {
			return "", fmt.Errorf("snapshot IP %q is not a usable host in %s", requested, subnet)
		}
	}
	for ; cidr.Contains(ip) && !ip.Equal(bcast); ip = nextIP(ip) {
		if ip.Equal(gwIP) {
			continue
		}
		ipString := ip.String()
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:      leaseName(networkKey, ipString),
				Namespace: namespace,
			},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder},
		}
		if a.owner != nil {
			lease.OwnerReferences = []metav1.OwnerReference{*a.owner}
		}
		if err := a.client.Create(ctx, lease); err == nil {
			return ipString, nil
		} else if !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create IP claim for %s: %w", ipString, err)
		} else {
			existing := &coordinationv1.Lease{}
			if err := a.client.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: lease.Name}, existing); err != nil {
				return "", fmt.Errorf("get existing IP claim for %s: %w", ipString, err)
			}
			if a.heldBy(existing, holder) {
				return ipString, nil
			}
			if requested != "" {
				return "", fmt.Errorf("%w: %s", ErrClaimOwner, requested)
			}
		}
	}

	return "", fmt.Errorf("no free IPs in subnet %s", subnet)
}

// Release deletes holder's claim for ip. It refuses to delete a claim owned by
// another VM, preventing a stale runtime from releasing a live VM's address.
func (a *LeaseAllocator) Release(ctx context.Context, networkKey, ip, holder string) error {
	namespace, err := networkNamespace(networkKey)
	if err != nil {
		return err
	}

	lease := &coordinationv1.Lease{}
	key := ctrlclient.ObjectKey{Namespace: namespace, Name: leaseName(networkKey, ip)}
	if err := a.client.Get(ctx, key, lease); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get IP claim for %s: %w", ip, err)
	}
	if !a.heldBy(lease, holder) {
		return fmt.Errorf("%w: %s", ErrClaimOwner, ip)
	}

	if err := a.client.Delete(ctx, lease, &ctrlclient.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: ptr(lease.UID), ResourceVersion: ptr(lease.ResourceVersion)},
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete IP claim for %s: %w", ip, err)
	}
	return nil
}

func networkNamespace(networkKey string) (string, error) {
	namespace, name, ok := strings.Cut(networkKey, "/")
	if !ok || namespace == "" || name == "" {
		return "", fmt.Errorf("network key %q must be namespace/name", networkKey)
	}
	return namespace, nil
}

func leaseName(networkKey, ip string) string {
	sum := sha256.Sum256([]byte(networkKey + "\x00" + ip))
	return fmt.Sprintf("imp-ip-%x", sum[:28])
}

func ptr[T any](value T) *T {
	return &value
}
