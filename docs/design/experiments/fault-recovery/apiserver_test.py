"""Disposable RBAC, admission tests. No existing cluster is used."""
import hashlib
import json
import os
from pathlib import Path
import socket
import sys
import subprocess
import tempfile
import time

NS = "review"
CM = "reset-config-train"
WRITER = "system:serviceaccount:review:volcano"
MARKER = "volcano.sh/recovery-action"

def reset_data(count):
    payload = json.dumps({"RankList": [], "UpdateTime": 1796176799 + count, "RetryTime": count,
                          "FaultFlushing": False, "GracefulExit": 0, "RestartFaultProcess": False},
                         separators=(",", ":"))
    return {"reset.json": payload, "restartType": "podReschedule",
            "checkCode": hashlib.sha256(payload.encode()).hexdigest()}

def check(env):
    def k(*args, obj=None, sa=None, deny=None):
        cmd = ["kubectl", "--context", "review", "-n", NS, *args]
        if sa:
            cmd += ["--as", "system:serviceaccount:review:" + sa]
        if obj:
            cmd += ["-f", "-"]
        p = subprocess.run(cmd, text=True, capture_output=True, env=env, timeout=30,
                           input=json.dumps(obj) if obj else None)
        if deny:
            if not p.returncode or deny.lower() not in p.stderr.lower():
                raise AssertionError((args, p.stdout, p.stderr))
        elif p.returncode:
            raise AssertionError((args, p.stderr))
        return p.stdout

    k("create", "namespace", NS)
    for sa in ("volcano", "cluster", "device", "train", "broad"):
        k("create", "serviceaccount", sa)
    for role, verbs, actors in [
        ("read", "get,list,watch", ["device", "cluster"]),
        ("write", "get,create,patch,update,delete", ["volcano", "broad"]),
    ]:
        k("create", "role", role, "--resource=configmaps", "--verb=" + verbs)
        k("create", "rolebinding", role, "--role=" + role,
          *["--serviceaccount=" + NS + ":" + sa for sa in actors])
    api = "admissionregistration.k8s.io/v1"
    policy = {"apiVersion": api, "kind": "ValidatingAdmissionPolicy",
              "metadata": {"name": "review-reset"},
              "spec": {"failurePolicy": "Fail", "matchConstraints": {"resourceRules": [
                  {"apiGroups": [""], "apiVersions": ["v1"], "resources": ["configmaps"],
                   "operations": ["CREATE", "UPDATE", "DELETE"]}]},
                  "matchConditions": [
                      {"name": "review", "expression": "request.namespace == 'review'"},
                      {"name": "reserved", "expression":
                       "(object == null ? oldObject : object).metadata.name.startsWith('reset-config-')"}],
                  "validations": [{"expression": f"request.userInfo.username == '{WRITER}'",
                                   "message": "denied-by-reset-writer"}]}}
    k("create", obj=policy)
    k("create", obj={"apiVersion": api, "kind": "ValidatingAdmissionPolicyBinding",
                     "metadata": {"name": "review-reset"},
                     "spec": {"policyName": "review-reset", "validationActions": ["Deny"]}})
    # Wait for the admission cache using a non-persisted operation.
    for _ in range(50):
        try:
            k("create", "configmap", CM, "--dry-run=server", sa="broad", deny="denied-by-reset-writer")
            break
        except AssertionError:
            time.sleep(0.2)
    else:
        raise AssertionError("policy not active")
    k("create", obj={"apiVersion": "v1", "kind": "ConfigMap",
                     "metadata": {"name": CM, "labels": {"reset": "true"}},
                     "data": reset_data(0)}, sa="volcano")
    for actor in ("device", "cluster", "train", "broad"):
        error = "denied-by-reset-writer" if actor == "broad" else "forbidden"
        k("patch", "cm", CM, "--type=merge", "-p", '{"data":{"reset.json":"invalid"}}', sa=actor, deny=error)
        k("delete", "cm", CM, sa=actor, deny=error)
    k("get", "cm", CM, sa="device")
    k("get", "cm", CM, sa="train", deny="forbidden")
    k("create", "cm", "unrelated", sa="broad")
    def read():
        return json.loads(k("get", "cm", CM, "-o", "json", sa="volcano"))

    def notify(obj, key):
        if obj["metadata"].get("annotations", {}).get(MARKER) == key:
            return False
        previous = json.loads(obj["data"]["reset.json"])["RetryTime"]
        obj["data"] = reset_data(previous + 1)
        obj["metadata"].setdefault("annotations", {})[MARKER] = key
        k("replace", obj=obj, sa="volcano")
        return True

    # Ignore the successful response, then replay a stale PUT and a fresh reconcile.
    current = read()
    assert notify(current, "job-u/7/1")
    k("replace", obj=current, sa="volcano", deny="conflict")
    actual = read()
    assert actual["data"] == reset_data(1)
    assert actual["data"]["checkCode"] == "5118691f29691dced7e9caf52a1c01f96d6be33febcf2401466a5d6b173f0bb5"
    assert actual["metadata"]["annotations"][MARKER] == "job-u/7/1"
    assert not notify(actual, "job-u/7/1")
    assert read()["metadata"]["resourceVersion"] == actual["metadata"]["resourceVersion"]
    assert notify(read(), "job-u/7/2")
    assert read()["data"] == reset_data(2)
    # Exercise the API's UID precondition on disposable objects with the same name.
    def create_target():
        result = k("create", "cm", "worker-3", "-o", "json")
        return json.loads(result)["metadata"]["uid"]

    path = f"/api/v1/namespaces/{NS}/configmaps/worker-3"
    uid = create_target()
    options = {"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": {"uid": uid}}
    k("delete", "--raw", path, obj=options)
    replacement = create_target()
    assert replacement != uid
    k("delete", "--raw", path, obj=options, deny="conflict")
    assert json.loads(k("get", "cm", "worker-3", "-o", "json"))["metadata"]["uid"] == replacement
    print("PASS RBAC, admission, UID delete, stale PUT, native reset replay 0 -> 1 -> 1 -> 2", flush=True)

def ports():
    with socket.socket() as a, socket.socket() as b, socket.socket() as c:
        for s in (a, b, c):
            s.bind(("127.0.0.1", 0))
        return [f"https://127.0.0.1:{a.getsockname()[1]}",
                f"http://127.0.0.1:{b.getsockname()[1]}",
                f"http://127.0.0.1:{c.getsockname()[1]}"]

def run(td, binaries):
    api, client, peer = ports()
    key, crt = str(td / "test.key"), str(td / "test.crt")
    subprocess.run(["openssl", "req", "-newkey", "rsa:2048", "-nodes", "-x509", "-days", "1",
                    "-keyout", key, "-out", crt, "-subj", "/CN=review/O=system:masters"],
                   stderr=subprocess.DEVNULL, check=True)
    config = td / "config"
    config.write_text(json.dumps({
        "apiVersion": "v1", "kind": "Config", "current-context": "review",
        "clusters": [{"name": "local", "cluster": {"server": api, "insecure-skip-tls-verify": True}}],
        "contexts": [{"name": "review", "context": {"cluster": "local", "user": "local"}}],
        "users": [{"name": "local", "user": {"client-certificate": crt, "client-key": key}}]}))
    env = {**os.environ, "KUBECONFIG": str(config)}
    processes = []
    with (td / "server.log").open("w") as log:
        try:
            for cmd in [
                [binaries / "etcd", "--data-dir", td / "data", "--listen-client-urls", client,
                 "--advertise-client-urls", client, "--listen-peer-urls", peer,
                 "--initial-advertise-peer-urls", peer, "--initial-cluster", "default=" + peer],
                [binaries / "kube-apiserver", "--bind-address=127.0.0.1", "--advertise-address=127.0.0.1",
                 "--secure-port=" + api.split(":")[-1], "--etcd-servers=" + client, "--authorization-mode=RBAC",
                 "--service-cluster-ip-range=10.0.0.0/24", "--service-account-issuer=https://review.invalid",
                 "--service-account-key-file=" + key, "--service-account-signing-key-file=" + key,
                 "--client-ca-file=" + crt, "--cert-dir=" + str(td), "--anonymous-auth=false"]]:
                processes.append(subprocess.Popen(cmd, cwd=td, env=env, stdout=log, stderr=log))
            for _ in range(90):
                if any(p.poll() is not None for p in processes):
                    break
                ready = subprocess.run(["kubectl", "--request-timeout=2s", "get", "--raw=/readyz"],
                                       env=env, capture_output=True)
                if ready.returncode == 0:
                    check(env)
                    return
                time.sleep(0.4)
            raise RuntimeError((td / "server.log").read_text()[-1800:])
        finally:
            for proc in reversed(processes):
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()

if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as temp:
        run(Path(temp).resolve(), Path(sys.argv[1]).resolve())
