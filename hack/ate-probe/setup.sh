#!/usr/bin/env bash
set -euo pipefail
probe=$(cd "$(dirname "$0")" && pwd)
ns=ate-demo-counter-microvm
cd substrate
test "$(git rev-parse HEAD)" = "$SUBSTRATE"
test "$RUNNER_ENVIRONMENT" = github-hosted
test "$KUBECONFIG" = "$RUNNER_TEMP/ate-kind"
# Extend the upstream single-node fixture before creating the cluster.
python3 - <<'PY'
from pathlib import Path

def edit(file, old, new):
    p = Path(file)
    text = p.read_text()
    assert text.count(old) == 1, (p, old)
    p.write_text(text.replace(old, new))

script = "hack/create-kind-cluster.sh"
workers = """- role: worker
  extraMounts:
  - hostPath: /dev/kvm
    containerPath: /dev/kvm
"""
marker = "# cmd/podcertcontroller depends"
edit(script, marker, workers * 2 + marker)
edit(script, 'docker exec "${node}" chmod 666 /dev/kvm', 'docker exec "${node}" test -c /dev/kvm')
edit("manifests/ate-install/atenet-router.yaml", '        - "--status-port=4040"',
     '        - "--status-port=4040"\n        - "--parked-request-max=1"')
pool = "demos/counter/counter-microvm.yaml.tmpl"
edit(pool, "replicas: 2", "replicas: 1")
edit(pool, "    workload: counter-microvm", "    workload: counter-microvm\n    side: a")
edit(pool, "  template:\n", "  template:\n    nodeSelector:\n      kubernetes.io/hostname: kind-worker\n")
template = "demos/counter/counter-microvm-template.yaml.tmpl"
edit(template, "  volumeMounts:\n", "  volumeMounts:\n  - name: identity\n    mountPath: /run/ate\n")
edit(template, "\nvolumes:\n", """
volumes:
- name: identity
  systemInfo:
    dataSources:
    - actorMetadata:
        items:
        - {field: ACTOR_METADATA_FIELD_NAME, path: name}
        - {field: ACTOR_METADATA_FIELD_ATESPACE, path: space}
        - {field: ACTOR_METADATA_FIELD_UID, path: uid}
""")
PY
cp "$probe/counter.go.in" demos/counter/counter.go
gofmt -w demos/counter/counter.go
hack/create-kind-cluster.sh
test "$(kubectl config current-context)" = kind-kind
kubectl wait node --all --for=condition=Ready --timeout=180s
kubectl get nodes -o wide
for node in kind-worker kind-worker2; do
  docker exec "$node" test -c /dev/kvm
done
go install ./cmd/kubectl-ate
export PATH="$(go env GOPATH)/bin:$PATH"
# Keep all installer output, including generated database settings, runner-local.
install_component() {
  echo "Deploying $* $(date -u)"
  if ! go run ./cmd/ate-setup --kind deploy "$@" >"$RUNNER_TEMP/deploy.log" 2>&1; then
    grep -iE 'error|failed|timeout|no space|denied|not found|refused' "$RUNNER_TEMP/deploy.log" |
      grep -viE 'secret|token|password|credential|auth|://|private|key=|bearer|cert|postgres' |
      tail -15 | cut -c1-220 || true
    return 1
  fi
}
install_component ate-system
install_component demo counter-microvm
kubectl -n "$ns" get workerpool counter-microvm -ojson |
  jq '{apiVersion, kind, metadata: {name:"other",labels:{workload:"counter-microvm",side:"b"}},spec}
    | .spec.template.nodeSelector["kubernetes.io/hostname"]="kind-worker2"' |
  kubectl -n "$ns" create -f -
kubectl -n "$ns" wait --for=create deploy/other --timeout=90s
kubectl -n "$ns" rollout status deploy/other --timeout=300s
kubectl -n "$ns" get pods -o wide
kubectl -n "$ns" apply -f - <<'YAML'
apiVersion: v1
kind: ServiceAccount
metadata:
  name: caller
automountServiceAccountToken: false
---
apiVersion: v1
kind: Pod
metadata:
  name: caller
spec:
  restartPolicy: Never
  serviceAccountName: caller
  automountServiceAccountToken: false
  securityContext:
    runAsUser: 1000
    runAsNonRoot: true
    fsGroup: 1000
    seccompProfile: {type: RuntimeDefault}
  containers:
  - name: caller
    image: curlimages/curl:8.16.0
    command: ["sleep", "1800"]
    securityContext:
      allowPrivilegeEscalation: false
      capabilities: {drop: ["ALL"]}
    volumeMounts:
    - {name: tls, mountPath: /tls, readOnly: true}
  volumes:
  - name: tls
    projected:
      sources:
      - podCertificate:
          signerName: podidentity.podcert.ate.dev/identity
          keyType: ECDSAP256
          credentialBundlePath: id
      - clusterTrustBundle:
          signerName: servicedns.podcert.ate.dev/identity
          labelSelector:
            matchLabels:
              podcert.ate.dev/canarying: live
          path: ca
YAML
kubectl -n "$ns" wait --for=condition=Ready pod/caller --timeout=180s
kubectl -n "$ns" get pods -o 'custom-columns=NAME:.metadata.name,IMAGES:.status.containerStatuses[*].imageID'
kubectl -n ate-system port-forward deployment/atenet-router 4040:4040 >"$RUNNER_TEMP/router.log" 2>&1 &
forward=$!
trap 'kill "$forward" 2>/dev/null || true' EXIT
for i in {1..30}; do
  if curl -qfs --max-time 2 'http://127.0.0.1:4040/statusz?format=json' >/dev/null; then break; fi
  sleep 1
done
python3 -u "$probe/probe.py"
