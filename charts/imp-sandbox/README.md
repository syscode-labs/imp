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
- A non-root TLS gateway with a read-only mount of the dedicated runtime broker directory when enabled

## Requirements

- An installed `imp` release (the add-on reconciles base resources)
- cert-manager (webhook TLS), matching the base chart's requirement
- Cilium is required only to create `tenancy: hard` sandboxes; admission fails
  closed without it

## Install

For guest operations use the same namespace as the base release (here
`imp-system`). Include `--set runtime.sandboxBrokerSecret=imp-sandbox-gateway-hmac`
when installing or upgrading the base chart with your existing settings.
This grants each enabled node runtime access to the shared signing key.
The runtime defaults to `OnDelete`. Replace runtime pods through the usual
node maintenance procedure when enabling or disabling the broker.
Adjust the Secret name for a different add-on release name. The broker
defaults to off and rejects requests until the key is projected.
See [data path and upgrade requirements](../../docs/sandbox/gateway-api.md#data-path).
Remove any previous `gateway.socketDir` setting. For a controller-only
installation set `gateway.enabled=false` and leave the broker disabled.

```sh
helm upgrade --install imp-sandbox ./charts/imp-sandbox -n imp-system
```

## Uninstall

```sh
helm uninstall imp-sandbox -n imp-system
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

Set a cluster-wide minimum via `ClusterImpConfig.spec.sandbox.floorTenancy`.

## Gateway TLS

An enabled gateway requires TLS 1.3. The default port is now 9443.
When upgrading, remove any saved `gateway.tls.enabled=false` setting,
review any `gateway.hostPort` override and update client trust before
switching traffic. Set `gateway.enabled=false` to omit the gateway.
The chart rejects plaintext configuration.

By default cert-manager creates a dedicated gateway CA and signs a serving
certificate for `{{ fullname }}-gateway.<namespace>.svc`. Supply an
existing issuer via `gateway.tls.certManager.issuerRef` or set
`gateway.tls.certManager.enabled=false` and point `gateway.tls.secretName`
at a TLS Secret containing `tls.crt` and `tls.key`. The gateway reads the
serving key as a non-root process. Never grant clients access to the CA
or serving key Secrets. Distribute public trust anchors separately.

See [gateway trust and rotation](../../docs/sandbox/gateway-api.md#gateway-trust-and-rotation)
before changing issuers or updating a running installation.

## Session lifetime

The default `gateway.sessionTTL` is `15m`. The controller refreshes each
Secret after two thirds of its lifetime. A copied credential still works
until its deadline. A connection using an expired credential must be
recreated with the current Secret. The allowed lifetime is 30 seconds to
15 minutes.

Upgrade the controller and gateway together. The new gateway rejects
old non-expiring credentials. Clients need to reload the Secret and may
lose access temporarily during a mixed-version rollout.

## Values

See `values.yaml` for controller, webhook, gateway and RBAC settings.
