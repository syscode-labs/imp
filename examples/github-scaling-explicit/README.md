# github-scaling-explicit

## What This Demonstrates

GitHub-first explicit scaling on `ImpVMRunnerPool` using `spec.scaling` mode controls.

## Why It Matters

- no implicit capacity defaults for GitHub scaling pools
- explicit hard ceilings and pace controls
- clear mode selection (`webhook`, `polling`, `hybrid`) in `spec.scaling.mode`

## Manifests

- `impnetwork.yaml`: isolated network for runner VMs
- `impvmclass.yaml`: compute profile
- `impvmtemplate.yaml`: runner VM template
- `impvmrunnerpool.yaml`: explicit scaling configuration

## Important

Set these scaling fields explicitly:

- `mode`
- `minIdle`
- `maxConcurrent`
- `scaleUpStep`
- `cooldownSeconds`

GitHub (`platform.type=github-actions`) is supported for this explicit scaling mode in this first version.

## Prerequisites

- Secret `default/github-imp-runners` exists with the GitHub App fields
  `github-app-id`, `github-app-installation-id`, and `github-app-private-key`
- Secret `default/gh-webhook-secret` exists
- set `platform.scope.org` to your organization; a named GitHub runner group
  requires organization scope

Do not put a JIT registration value in the manifest or the base image. Imp mints
one registration configuration per runner VM and passes it to the guest only at
launch time.

## Runner images and registration

The template pins the `linux/amd64` base and runner layer from [one publication](https://github.com/syscode-labs/imp-runner-images/actions/runs/34383598223). Check that the node runtime can pull both images. When updating the runner, select a supported version and update both digests together. The VM class is cluster-scoped. The template, network, pool and credentials belong in the same namespace.

The operator authenticates with the GitHub App and requests a just-in-time (JIT) configuration for one runner. It stores that configuration in a VM-owned Secret. After boot the node agent invokes `/usr/local/bin/runner` over VSOCK, passing the JIT configuration in the process environment. The guest needs DNS, HTTPS access to GitHub and trusted CA certificates. The agent records the outcome and removes the temporary Secret after the runner exits.

The sample requests five runners through the `imp.dev/runner-demand` annotation. Adjust demand and the concurrency limit to fit available capacity before applying it.

## Apply

```sh
kubectl apply -f examples/github-scaling-explicit/
```

## Verify

```sh
kubectl get impvmrunnerpool ci-runner-explicit -n default -o yaml
kubectl get impvms -n default -l imp.dev/runner-pool=ci-runner-explicit
```

Confirm the runner is online in the configured GitHub organization group. A Running VM alone is insufficient. Use a job in a repository allowed by the group. Match the pool labels with `runs-on: [self-hosted, imp]` and check which runner actually picked up the job.

After the job, check that its ephemeral registration, VM and temporary Secret disappear. The pool may provision a replacement while demand remains.

## Cleanup

```sh
kubectl delete -f examples/github-scaling-explicit/
```
