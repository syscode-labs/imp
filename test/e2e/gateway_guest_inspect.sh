#!/bin/sh
# Read-only snapshot of this spec's VMM on the disposable Kind node.
# Never print arbitrary process arguments, environment or mount sources.
set -eu
cd "${1:-/}"
base=/run/imp/sockets/default-gateway-guest
for path in run/imp/sandbox-broker/guest.sock run/imp/sockets ".$base.vsock"; do
    if [ -e "$path" ]; then
        stat -c '%n uid=%u gid=%g mode=%a' "$path"
    fi
done
for vm in proc/[0-9]*; do
    [ "$(cat "$vm/comm" 2>/dev/null)" = firecracker ] || continue
    tr '\000' '\n' < "$vm/cmdline" | grep -Fxq "$base.sock" || continue
    parent=proc/$(awk '/^PPid:/ {print $2}' "$vm/status")
    awk '/^(Uid|Gid|Threads|Seccomp|Seccomp_filters|NoNewPrivs|CapEff):/ {print}' "$vm/status"
    # The leader is covered above. Worker names are hints, never log them.
    for task in "$vm"/task/[0-9]*; do
        [ "${task##*/}" != "${vm##*/}" ] || continue
        awk '
            BEGIN { role="other"; mode=filters=nnp="unknown" }
            $1=="Name:" && NF==2 && $2=="fc_api" { role="api" }
            $1=="Name:" && NF==3 && $2=="fc_vcpu" && $3~/^[0-9]+$/ { role="vcpu" }
            NF==2 && $1=="Seccomp:" && $2~/^[0-2]$/ { mode=$2 }
            NF==2 && $1=="Seccomp_filters:" && $2~/^[0-9]+$/ { filters=$2 }
            NF==2 && $1=="NoNewPrivs:" && $2~/^[01]$/ { nnp=$2 }
            END { print "VMM worker", role, "Seccomp=" mode, "Seccomp_filters=" filters, "NoNewPrivs=" nnp }
        ' 2>/dev/null < "$task/status" || echo "VMM worker unavailable"
    done
    echo "Namespaces relative to the VMM parent"
    for ns in mnt pid user net ipc uts cgroup; do
        child_ns=$(readlink "$vm/ns/$ns") || { echo "$ns=unknown"; continue; }
        parent_ns=$(readlink "$parent/ns/$ns") || { echo "$ns=unknown"; continue; }
        if [ "$child_ns" = "$parent_ns" ]; then
            echo "$ns=shared"
        else
            echo "$ns=distinct"
        fi
    done
    awk '$5 ~ /^\/(dev\/kvm|run\/imp|var\/lib\/imp\/(images|suspend|vmlinux|runtime)|usr\/local\/bin\/firecracker)?$/ {print $5, $6}' "$vm/mountinfo"
    awk '/^Max (open files|address space|processes|locked memory|cpu time|file size) /' "$vm/limits"
    exit 0
done
echo "No live gateway guest VMM found"
exit 1
