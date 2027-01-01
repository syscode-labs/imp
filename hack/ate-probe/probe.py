"""Exercise the installed router and microVM actors from a disposable Kind runner."""
import concurrent.futures
import json
import secrets
import subprocess as sp
import time
import urllib.request

NS = "ate-demo-counter-microvm"
A, B = "kind-worker", "kind-worker2"
start = time.monotonic()
ids = {}


def log(*values):
    print(round(time.monotonic()-start, 3), *values, flush=True)


def run(*args, limit=90):
    return sp.check_output(args, text=True, timeout=limit).strip()


def ate(*args):
    return run("kubectl", "ate", *args, "-a", NS, limit=140)


def actor(name, state):
    obj = json.loads(ate("get", "actor", name, "-o", "json"))
    if isinstance(obj, list):
        obj, = obj
    if "items" in obj:
        obj, = obj["items"]
    uid = obj["metadata"]["uid"]
    assert uid and ids.setdefault(name, uid) == uid
    status = obj["status"]
    assert status["state"].split("_")[-1] == state, status["state"]
    if state == "SUSPENDED":
        assert not status.get("workerAssignment")
    return status


def create(name, side):
    ate("create", "actor", name, "--template", "counter-microvm")
    select(name, side)
    actor(name, "SUSPENDED")
    log(name, ids[name], "suspended", side)


def select(name, side):
    ate("update", "actor", name, "--worker-selector=side="+side)


def placed(name, node):
    w = actor(name, "RUNNING")["workerAssignment"]
    pod = json.loads(run("kubectl", "-n", NS, "get", "pod", w["workerPod"], "-ojson"))
    assert pod["metadata"]["uid"] == w["workerPodUid"]
    assert w["nodeName"] == pod["spec"]["nodeName"] == node
    assert w["sandboxRuntime"]["sandboxClass"] == "microvm"
    log(name, {k: w[k] for k in ("worker", "workerPod", "workerPodUid",
                                 "nodeName", "actorActivationUid", "sandboxRuntime")})
    return w


def vm_count(node):
    raw = run("docker", "top", node, "-eo", "pid,comm")
    return [l.split()[0] for l in raw.splitlines() if "cloud-hyper" in l]


def exclusive(n_a, n_b):
    for _ in range(30):
        p, q = vm_count(A), vm_count(B)
        if (len(p), len(q)) == (n_a, n_b):
            log("VMM PIDs", A, p, B, q)
            return
        time.sleep(.25)
    raise AssertionError((p, q, n_a, n_b))


def parking():
    with urllib.request.urlopen("http://127.0.0.1:4040/statusz?format=json", timeout=2) as r:
        return json.load(r)["parking"]


def request(name, nonce="", expected=200):
    args = ["--data-binary", nonce] if nonce else []
    raw = run("kubectl", "-n", NS, "exec", "caller", "--",
              "curl", "-q", "-sS", "--noproxy", "*", "--retry", "0", "--http1.1",
              "--max-time", "12", "--cacert", "/tls/ca", "--cert", "/tls/id",
              "--key", "/tls/id", "-H", "ate-target-actor: "+NS+"/"+name,
              *args, "-w", "\n%{http_code} %{time_total}",
              "https://atenet-router.ate-system.svc/", limit=18)
    body, stats = raw.rsplit("\n", 1)
    status, elapsed = stats.split()
    log("POST" if nonce else "GET", name, nonce, stats, body[:600])
    assert int(status) == expected and float(elapsed) < 12
    if expected == 503:
        return body, float(elapsed)
    v = json.loads(body)
    assert (v["uid"], v["name"], v["space"]) == (ids[name], name, NS)
    return v, float(elapsed)


def audit(value, ops):
    assert value["counter"] == len(ops) and value["disk"].splitlines() == ops, value
    assert value["boot"] and value["pid"] and value["process"] and value["heap"]


def suspend(name):
    ate("suspend", "actor", name, "--mode=sync")
    return actor(name, "SUSPENDED")


def main():
    nodes = [json.loads(run("kubectl", "get", "node", x, "-ojson")) for x in (A, B)]
    assert nodes[0]["metadata"]["uid"] != nodes[1]["metadata"]["uid"]
    for n in nodes:
        log(n["metadata"]["name"], n["metadata"]["uid"], n["status"]["nodeInfo"]["kernelVersion"])
    for name in ("load", "subject", "overflow"):
        create(name, "a")
    assert len(set(ids.values())) == 3
    ate("resume", "actor", "load")
    placed("load", A)
    exclusive(1, 0)
    before = parking()
    log("router", before)
    assert before["enabled"] and before["active"] == 0 and before["max_parked"] == 1
    op = secrets.token_hex(8)
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        pending = pool.submit(request, "subject", op)
        deadline = time.monotonic()+3
        while parking()["active"] != 1:
            assert not pending.done() and time.monotonic() < deadline, "not parked"
            time.sleep(.05)
        log("held", op, parking())
        msg, _ = request("overflow", secrets.token_hex(8), 503)
        assert "router at capacity" in msg and not pending.done()
        log("free slot on A")
        ate("suspend", "actor", "load")
        first, latency = pending.result()
    assert latency > .1 and parking()["active"] == 0
    audit(first, [op])
    source = placed("subject", A)
    msg, seconds = request("overflow", secrets.token_hex(8), 503)
    assert "no worker has room" in msg and 4 <= seconds < 10
    assert parking()["active"] == 0
    actor("overflow", "SUSPENDED")
    assert request("subject")[0] == first
    exclusive(1, 0)
    log("PASS held POST, single execution, shed and exhausted")
    t = time.monotonic()
    suspended = suspend("subject")
    snap = max(suspended["snapshots"], key=lambda s: int(s["generation"]))
    log("suspend seconds", round(time.monotonic()-t, 3), "snapshot", snap["uuid"],
        snap["generation"], snap["fidelity"], snap["durableSnapshot"]["state"])
    assert snap["fidelity"].endswith("MEMORY") and snap["durableSnapshot"]["state"].endswith("COMPLETED")
    assert snap["sandboxRuntime"] == source["sandboxRuntime"]
    exclusive(0, 0)
    # Recover the rejected actor on B. It must not have executed either failed POST.
    select("overflow", "b")
    ate("resume", "actor", "overflow")
    placed("overflow", B)
    rejected = request("overflow")[0]
    assert rejected["counter"] == 0 and rejected["disk"] == ""
    select("subject", "b")
    msg, seconds = request("subject", secrets.token_hex(8), 503)
    assert "no worker has room" in msg and 4 <= seconds < 10
    assert snap in actor("subject", "SUSPENDED")["snapshots"]
    exclusive(0, 1)
    suspend("overflow")
    exclusive(0, 0)
    log("PASS no compatible free slot, preserved generation")
    t = time.monotonic()
    ate("resume", "actor", "subject")
    restored = request("subject")[0]
    log("restore through useful read seconds", round(time.monotonic()-t, 3))
    assert first == restored, "state changed"
    target = placed("subject", B)
    for key in ("worker", "workerPodUid", "nodeName", "actorActivationUid"):
        assert source[key] != target[key]
    assert target["sandboxRuntime"] == source["sandboxRuntime"]
    exclusive(0, 1)
    ops = [op]
    for _ in range(2):
        ops.append(secrets.token_hex(8))
        result = request("subject", ops[-1])[0]
        audit(result, ops)
        for key in ("boot", "pid", "process", "heap"):
            assert result[key] == first[key]
    assert request("subject")[0] == result
    assert placed("subject", B)["workerPodUid"] == target["workerPodUid"]
    exclusive(0, 1)
    log("PASS cross-node process, memory, disk and exclusive serving")


if __name__ == "__main__":
    main()
