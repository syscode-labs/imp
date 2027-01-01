# imp-sandbox

Optional AI-agent sandbox add-on for [Imp](../../README.md). Installing this
chart is what activates the sandbox feature; base Imp deployments are
completely unaffected when it is absent.

## What it installs

- `ImpSandbox` CRD (`sandbox.imp.dev/v1alpha1`) in `crds/`
- The `imp-sandbox` controller Deployment (own manager, own ServiceAccount,
  scoped RBAC) — reconciles sandboxes into base `ImpVM`/`ImpNetwork` resources
- A validating webhook enforcing tenancy rules (cluster floor, fail-closed
  `hard` tenancy without Cilium)
- Nothing else: no privileged pods, no host mounts, no changes to the base chart

## Requirements

- An installed `imp` release (the add-on reconciles base resources)
- cert-manager (webhook TLS), matching the base chart's requirement
- Cilium is required only to create `tenancy: hard` sandboxes; admission fails
  closed without it

## Install

```sh
kubectl create namespace imp-sandbox-system --dry-run=client -o yaml | kubectl apply -f -
helm upgrade --install imp-sandbox ./charts/imp-sandbox -n imp-sandbox-system
```

## Uninstall

```sh
helm uninstall imp-sandbox -n imp-sandbox-system
kubectl delete crd impsandboxes.sandbox.imp.dev   # optional; GC removes owned VMs first
```

Uninstalling returns the cluster to plain Imp. Sandbox-owned `ImpVM`s are
deleted via owner references before the CRD is removed.

## Creating a sandbox

```yaml
apiVersion: sandbox.imp.dev/v1alpha1
kind: ImpSandbox
metadata:
  name: agent-1
  namespace: default          # tenant boundary: objects land here
spec:
  templateRef:
    name: my-agent-template    # an existing ImpVMTemplate, or use classRef+image
  tenancy: standard            # or "hard" (requires Cilium)
  expireAfter: 4h              # optional TTL, mirrors ImpVM semantics
```

The generated `ImpVM` (`agent-1`) and `ImpNetwork` (`agent-1-net`, unless
`spec.networkRef` is set) appear in the same namespace, labeled
`sandbox.imp.dev/owner: agent-1`.

## Service destinations on generated networks

Set `sandbox.serviceCIDRs` to the actual IPv4 Service allocation ranges of
your cluster. For example, a cluster with one range could use this values file.

```yaml
sandbox:
  serviceCIDRs:
    - 10.96.0.0/12
```

The controller rejects invalid prefixes, host bits, IPv6 and a default route.
It adds these ranges to the generated `ImpNetwork` deny list alongside cloud
metadata, discovered Pod CIDRs and the Kubernetes API Service IP. An empty
list adds no other Service ranges. The controller does not read ServiceCIDR
objects. A referenced network retains its own firewall policy.

If listing Nodes fails or the controller cannot read a valid IPv4 ClusterIP
for the `default/kubernetes` Service, reconciliation retries. Existing rules
stay in place and new generated networks wait for discovery to succeed.

Inspect `spec.firewall.denyCidrs` after changing the setting. Check traffic
from a guest on each supported interface before relying on isolation. A
forwarding rule may see a translated backend address. Updating the network
object alone does not prove that running guests have picked up the change.

## Tenancy model

| Tier | Baseline deny (always on) | Inter-sandbox isolation | Egress policy |
|------|---------------------------|-------------------------|---------------|
| `standard` (default) | generated network policy above | no | baseline only |
| `hard` | generated network policy above | requires separate verification | requires Cilium |

For a generated `hard` network, the controller also denies IPv4 destinations
in the entire sandbox allocation block, `10.214.0.0/16`. This covers future
peers and any other address in that block, including the network gateway.
Reserve that range for sandbox networks. Check for overlapping routes before
upgrading. The rule applies to destination addresses, so an off-block
destination routed via the gateway retains its original destination IP.

Check the generated network and verify guest traffic after rollout. The
runtime installs the rules during network setup. An existing VM can still
have older rules. This change leaves `standard` policy and operator-supplied
`networkRef` networks alone. It does not establish ingress isolation,
hostname filtering or enforcement on other interfaces.

Set a cluster-wide minimum via `ClusterImpConfig.spec.sandbox.floorTenancy`.

## Gateway TLS (Opt-In, Minimal Slice)

`gateway.tls.enabled=true` makes the DaemonSet serve gRPC over TLS 1.3 using a
Secret mounted at `/etc/imp-sandbox-gateway/tls` (`tls.crt`/`tls.key`). With
`gateway.tls.certManager.enabled=true` (default) the chart creates a
`Certificate` `{{ fullname }}-gateway-tls` issued by
`gateway.tls.certManager.issuerRef` (defaults to the chart's self-signed
`Issuer`, mirroring `webhook.certManager`). Set
`gateway.tls.certManager.enabled=false` to provide your own Secret. When
`gateway.tls.enabled=false` (default) plaintext is preserved for
compatibility/internal preview.

This slice does not claim node-IP endpoint discovery. The issued cert covers
`{{ fullname }}-gateway.<namespace>.svc` DNS by default; node-IP SANs and
client-side placement-aware dialing remain open. See
[`docs/sandbox/gateway-api.md`](../../docs/sandbox/gateway-api.md#tls-opt-in-preview).

## Values

See `values.yaml`. Everything is namespaced under `sandbox.` (deployment),
`webhook.` and `rbac.`, with `gateway.tls.*` for the opt-in TLS material.
