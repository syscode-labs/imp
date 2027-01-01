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
    log("placement", name, w["worker"]["name"], w["workerPod"], w["workerPodUid"],
        w["nodeName"], w["actorActivationUid"], w["sandboxRuntime"]["sandboxClass"])
    runtime = w["sandboxRuntime"]["version"]
    log("compatibility", str(runtime.get("schemaVersion")), [x["key"] for x in runtime.get("attributes", [])])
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
    assert float(elapsed) < 12
    if int(status) == 503 and expected in (503, None):
        return body, float(elapsed)
    assert int(status) == 200 and expected in (200, None)
    v = json.loads(body)
    assert (v["uid"], v["name"], v["space"]) == (ids[name], name, NS)
    return v, float(elapsed)


def audit(value, ops):
    assert value["counter"] == len(ops) and value["disk"].splitlines() == ops, value
    assert value["boot"] and value["pid"] and value["process"] and value["heap"]


def suspend(name):
    ate("suspend", "actor", name, "--mode=sync")
    return actor(name, "SUSPENDED")


def held(pool, name, op):
    pending = pool.submit(request, name, op, None)
    deadline = time.monotonic()+3
    while parking()["active"] != 1:
        assert not pending.done() and time.monotonic() < deadline, "not parked"
        time.sleep(.05)
    log("held", name, op, parking())
    return pending


def workers():
    for w in json.loads(run("kubectl", "ate", "get", "workers", "-o", "json"))["workers"]:
        s = w["status"]
        log("worker", w["workerPod"], s["state"], s.get("allocated", {}))


def mixed_release():
    # Each operation is new. Never resend a POST, even on a 503. Read API state
    # before any audit GET so an audit cannot wake the just-rejected actor.
    blocker = "shed"
    results = []
    for n in range(4):
        wanted, excess = "waiting-"+str(n), "excess-"+str(n)
        create(wanted, "a")
        create(excess, "a")
        placed(blocker, A)
        op = secrets.token_hex(8)
        with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
            pending = held(pool, wanted, op)
            msg, latency = request(excess, secrets.token_hex(8), 503)
            assert "router at capacity" in msg and not pending.done()
            deadline = time.monotonic()+5.4
            log("mixed release start", n, blocker)
            ate("suspend", "actor", blocker)
            log("mixed release returned", n, parking())
            actor(blocker, "SUSPENDED")
            first, wait = pending.result()
        time.sleep(max(0, deadline-time.monotonic()))
        workers()
        live = []
        for who in (wanted, excess):
            obj = json.loads(ate("get", "actor", who, "-o", "json"))
            assert obj["metadata"]["uid"] == ids[who]
            state = obj["status"]["state"].split("_")[-1]
            log("before audit", who, state)
            if state == "RUNNING":
                live.append(who)
            else:
                assert state == "SUSPENDED"
        assert len(live) == 1
        blocker, = live
        placed(blocker, A)
        value = request(blocker)[0]
        if blocker == excess:
            assert isinstance(first, str) and "no worker has room" in first
            assert value["counter"] == 0 and value["disk"] == ""
            results.append("rejected actor occupied slot")
        else:
            assert first == value
            audit(value, [op])
            results.append("parked request served")
        log("mixed result", n, results[-1], wait, latency)
    log("mixed summary", results)
    return results


def main():
    nodes = [json.loads(run("kubectl", "get", "node", x, "-ojson")) for x in (A, B)]
    assert nodes[0]["metadata"]["uid"] != nodes[1]["metadata"]["uid"]
    for n in nodes:
        log(n["metadata"]["name"], n["metadata"]["uid"], n["status"]["nodeInfo"]["kernelVersion"])
    for name in ("load", "subject", "overflow", "shed"):
        create(name, "a")
    assert len(set(ids.values())) == 4
    ate("resume", "actor", "load")
    placed("load", A)
    exclusive(1, 0)
    before = parking()
    log("router", before)
    assert before == dict(enabled=True, active=0, max_parked=1, max_wait="5s")
    workers()
    op = secrets.token_hex(8)
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        pending = held(pool, "subject", op)
        time.sleep(.25)
        assert not pending.done() and parking()["active"] == 1
        log("suspend load start")
        ate("suspend", "actor", "load")
        log("suspend load returned", parking())
        actor("load", "SUSPENDED")
        workers()
        first, latency = pending.result()
    assert latency >= .25 and parking()["active"] == 0
    failed = isinstance(first, str)
    if failed:
        log("FAIL parked POST", first, "move will use independent operation")
        workers()
        actor("subject", "SUSPENDED")
        ate("resume", "actor", "subject")
        empty = request("subject")[0]
        assert empty["disk"] == "" and empty["counter"] == 0
        op = secrets.token_hex(8)
        first, _ = request("subject", op)
    audit(first, [op])
    source = placed("subject", A)
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        pending = held(pool, "overflow", secrets.token_hex(8))
        shed, delay = request("shed", secrets.token_hex(8), 503)
        assert "router at capacity" in shed and delay < 2 and not pending.done()
        msg, seconds = pending.result()
    assert isinstance(msg, str)
    assert "no worker has room" in msg and 4 <= seconds < 10
    assert parking()["active"] == 0
    actor("overflow", "SUSPENDED")
    assert request("subject")[0] == first
    exclusive(1, 0)
    if not failed:
        log("PASS held POST, single execution")
    log("PASS shed and exhausted")
    t = time.monotonic()
    suspended = suspend("subject")
    snap = max(suspended["snapshots"], key=lambda s: int(s["generation"]))
    log("suspend seconds", round(time.monotonic()-t, 3), "snapshot", snap["uuid"],
        snap["generation"], snap["fidelity"], snap["durableSnapshot"]["state"], snap.get("locality"))
    workers()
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
    assert any(item["uuid"] == snap["uuid"] and item["generation"] == snap["generation"]
               and item["durableSnapshot"]["state"].endswith("COMPLETED")
               for item in actor("subject", "SUSPENDED")["snapshots"])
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
    workers()
    log("PASS cross-node process, memory, disk and exclusive serving")
    select("shed", "a")
    ate("resume", "actor", "shed")
    untouched = request("shed")[0]
    assert untouched["counter"] == 0 and untouched["disk"] == ""
    log("PASS rejected requests absent from recovered ledgers")
    trials = mixed_release()
    assert request("subject")[0] == result
    assert not failed, "held request failed"
    assert all(t == "parked request served" for t in trials), "shed request consumed capacity"


if __name__ == "__main__":
    main()
