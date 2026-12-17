"""CPU process probe plus an executable specification, not a Volcano implementation."""
import ast
import hashlib
import json
import logging
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace as Obj
import unittest

def worker(checkpoint, output):
    # Ordinary training code: reads a checkpoint, takes one SGD step and saves it.
    # This fixture has no dependency on the controller.
    state = json.loads(checkpoint.read_text())
    state["weight"] -= 0.1 * 2 * (state["weight"] - 3)
    state["step"] += 1
    temp = output.with_suffix(".tmp")
    temp.write_text(json.dumps(state))
    temp.replace(output)

def progress(rows, run_dir, parent, members):
    # Offline acceptance evidence only. The controller never consumes this data.
    return (len(rows) == len(members) and {r["member"] for r in rows} == members
            and all(r["run_dir"] == run_dir and r["parent"] == parent for r in rows)
            and len({r["step"] for r in rows}) == 1 and rows[0]["step"] > 1150)

def launch(root, msg, folder):
    # Execute the release method, supplying the two torch callbacks and worker state.
    src = root / "component/taskd/taskd/python/framework/agent/pt_agent/pt_agent.py"
    cls = next(n for n in ast.parse(src.read_text()).body if isinstance(n, ast.ClassDef) and n.name == "PtAgent")
    method = next(n for n in cls.body if isinstance(n, ast.FunctionDef) and n.name == "restart_workers")
    scope = {"run_log": logging.getLogger("test"), "WorkerState": Obj(STOPPED="stopped")}
    exec(compile(ast.Module(body=[method], type_ignores=[]), str(src), "exec"), scope)
    assert sorted(msg["Receiver"]) == ["Agent0", "Agent1"] and msg["Body"]["message"] == "7"
    ckpt = folder / "C"
    ckpt.write_text('{"step":1150,"weight":1.0}')
    parent = hashlib.sha256(ckpt.read_bytes()).hexdigest()
    rows = []
    processes = []
    try:
        for rank in sorted(msg["Receiver"]):
            out = folder / rank

            def start(group):
                assert group.state == "stopped" and group.proc.poll() is not None
                group.proc = subprocess.Popen([sys.executable, __file__, "--worker", str(ckpt), str(out)])
                processes.append(group.proc)

            def stop(group):
                group.proc.terminate()
                group.proc.wait(timeout=5)

            proc = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"])
            processes.append(proc)
            agent = Obj(pt_instance=Obj(), worker_group=Obj(proc=proc),
                        _func_map={"KILL_WORKER": stop, "START_ALL_WORKER": start})
            scope["restart_workers"](agent, Obj(**msg["Body"]))
            assert agent.pt_instance._remaining_restarts == 7
        for p in processes[1::2]:
            assert p.wait(timeout=10) == 0
        for rank in sorted(msg["Receiver"]):
            state = json.loads((folder / rank).read_text())
            assert state == {"step": 1151, "weight": 1.4}
            # The test harness owns the per-run directory and the input path.
            rows.append(dict(member=rank, run_dir=folder.name, parent=parent, step=state["step"]))
        members = set(msg["Receiver"])
        ok = lambda sample: progress(sample, folder.name, parent, members)
        assert ok(rows) and not ok([]) and not ok(rows[:1])
        for change in [dict(member="Agent0"), dict(parent="wrong"), dict(run_dir="old"), dict(step=1152)]:
            assert not ok([rows[0], {**rows[1], **change}])
        assert not ok([{**r, "step": 1150} for r in rows])
        print("PASS PtAgent callbacks, two CPU processes 1150 -> 1151, invalid evidence rejected")
    finally:
        for p in processes:
            if p.poll() is None:
                p.kill()
                p.wait()

class Decision:
    def __init__(self, mixed=True, delay=0):
        self.mixed, self.delay = mixed, delay
        self.failed = self.fault = self.committed = None

    def observe(self, now, *facts):
        if self.committed:
            return self.committed
        if "failed" in facts and self.failed is None:
            self.failed = now
        if "matched" in facts and self.fault is None:
            self.fault = now
        if "clear" in facts:
            self.fault = None
        if "terminate" in facts:
            self.committed = "terminate"
        elif self.mixed and self.fault is not None:
            if now >= self.fault + self.delay:
                self.committed = "recover"
        elif self.failed is not None and now >= self.failed + (10 if self.mixed else 0):
            self.committed = "restart"
        return self.committed

class Model(unittest.TestCase):

    def test_order(self):
        for a, b in [("failed", "matched"), ("matched", "failed")]:
            d = Decision()
            d.observe(0, a)
            self.assertEqual(d.observe(9, b), "recover")
        self.assertEqual(Decision().observe(0, "failed", "matched"), "recover")
        self.assertEqual(Decision(False).observe(0, "failed"), "restart")
        d = Decision()
        self.assertIsNone(d.observe(0, "failed"))
        self.assertIsNone(d.observe(9, "wrong-uid", "failed"))
        self.assertEqual(d.observe(10), "restart")
        self.assertEqual(d.observe(11, "matched"), "restart")
        self.assertEqual(Decision().observe(0, "matched", "terminate"), "terminate")

    def test_clear_before_commit(self):
        d = Decision(delay=30)
        self.assertIsNone(d.observe(0, "matched"))
        self.assertIsNone(d.observe(10, "failed"))
        self.assertEqual(d.observe(20, "clear"), "restart")
        d = Decision(delay=30)
        self.assertIsNone(d.observe(0, "matched"))
        self.assertIsNone(d.observe(20, "clear"))
        self.assertIsNone(d.observe(30))
        self.assertIsNone(d.observe(40, "matched"))
        self.assertEqual(d.observe(70), "recover")
        self.assertEqual(d.observe(71, "clear"), "recover")

    def test_fault_interval(self):
        active, last = False, 0
        actions = []
        # The release may suppress every time-only update after a clean edge.
        for ts, state, uid in [(100, "fault", "A"), (100, "fault", "B"), (101, "fault", "B"),
                               (102, "stale", "B"), (103, "missing", "B"), (104, "conflict", "B"),
                               (105, "fault", "B"), (106, "clean", "B"), (106, "clean", "B"),
                               (100, "fault", "B"), (108, "fault", "B")]:
            if state in ("stale", "missing", "conflict") or ts <= last:
                continue
            last = ts
            if state == "fault":
                if not active:
                    actions.append((ts, uid))
                active = True
            elif state == "clean":
                active = False
        self.assertEqual(actions, [(100, "A"), (108, "B")])

    def test_delete_gate(self):
        def sync(committed, safe_to_delete, actual):
            return ["delete-A"] if committed and safe_to_delete and actual == "A" else []
        for inputs in [(False, True, "A"), (True, False, "A"), (True, True, "B")]:
            self.assertEqual(sync(*inputs), [])
        self.assertEqual(sync(True, True, "A"), ["delete-A"])

if __name__ == "__main__":
    if sys.argv[1:2] == ["--worker"]:
        worker(Path(sys.argv[2]), Path(sys.argv[3]))
    else:
        if len(sys.argv) == 3:
            with tempfile.TemporaryDirectory() as directory:
                launch(Path(sys.argv[1]), json.loads(Path(sys.argv[2]).read_text()), Path(directory))
        unittest.main(argv=[sys.argv[0]], verbosity=2)
