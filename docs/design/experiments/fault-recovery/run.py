"""Reproduce tests against an unmodified, local MindCluster checkout."""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
REV = "9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb"


def probe(root, tmp, name, module, package):
    base = root / "component" / module
    pkg = base / package
    # Keep relative module replacements rooted at the original module.
    for ext in ("mod", "sum"):
        shutil.copyfile(base / ("go." + ext), tmp / f"{name}.{ext}")
    overlay = {str(f): "" for f in pkg.glob("*_test.go")}
    overlay[str(pkg / "review_test.go")] = str(HERE / f"{name}_test.go.txt")
    if name == "product" and os.sys.platform == "darwin":
        # Darwin cgo represents the DCMI enum differently. No hardware calls
        # are allowed in this test, including either multi-die policy method.
        src = root / "component/ascend-common/devmanager/dcmi/dcmi.go"
        code, count = re.subn(
            r"(?ms)(^func \(d \*DcManager\) Dc(?:Get|Set)MultiDiePolicy\([^\n]*\{).*?^}",
            r'\1 panic("unexpected DCMI call in mapping test") }', src.read_text())
        if count != 2:
            raise ValueError("unexpected DCMI multi-die policy definitions")
        dst = tmp / "dcmi.go"
        dst.write_text(code)
        overlay[str(src)] = str(dst)
    if name == "taskd":
        src = base / "common/constant/const.go"
        path = '"/user/restore/reset/config/reset.json"'
        assert src.read_text().count(path) == 1
        dst = tmp / "const.go"
        dst.write_text(src.read_text().replace(path, json.dumps(str(tmp / "reset.json"))))
        overlay[str(src)] = str(dst)
    if name == "cluster":
        overlay[str(base / "pkg/interface/kube/review_clients.go")] = str(HERE / "clients.go.txt")
    config = tmp / f"{name}.json"
    config.write_text(json.dumps({"Replace": overlay}))
    subprocess.run(["go", "test", "-count=1", "-gcflags=all=-l", "-mod=mod",
                    f"-modfile={tmp / name}.mod", f"-overlay={config}", "-v",
                    "-run", "^TestReview", "./" + package], cwd=base, check=True,
                   env={**os.environ, "GOWORK": "off"})


def rescheduling_probe(root, tmp):
    """Compile verbatim v26.2.1 scope decisions on ordinary, already attributed tasks."""
    base = root / "component/ascend-for-volcano"
    src = base / "internal/rescheduling"
    mod = tmp / "selection"
    mod.mkdir()
    (mod / "go.mod").write_text("module review\n\ngo 1.21\n")
    constants = "\n".join((base / "common/util" / f).read_text()
                          for f in ("type.go", "constants.go"))
    keys = ("EnableFunc", "SinglePodTag", "ProcessRecoverEnable", "LogDebugLev",
            "LogInfoLev", "PendingTimes", "SpPendingTimes", "Rank0",
            "ReplicaTypeKey", "ReplicaTypeValueWorker", "ReschedulingUpperLimitPod")
    declarations = [re.search(r"(?m)^\s*(" + k + r"\s*=\s*.+)$", constants)[1] for k in keys]
    for package, body in {
        "util": "const (\n" + "\n".join(declarations) + "\n)",
        "plugin": """type ScheduleEnv struct{}
type SchedulerJob struct{ Label map[string]string }
func (SchedulerJob) IsSuperPodJob() bool { return false }
func (SchedulerJob) IsMultiLevelJob() bool { return false }""",
        "klog": """type logger struct{}
func V(int) logger { return logger{} }
func (logger) Infof(string, ...any) {}""",
    }.items():
        (mod / package).mkdir()
        (mod / package / "minimal.go").write_text(f"package {package}\n{body}\n")

    code = (HERE / "selection_test.go.txt").read_text()
    for filename, names in {
        "job.go": ("isMasterRank", "isMasterFault", "isNormalTaskCanBeDelete",
                   "allowUpgradePodRescheduling", "IsJobSingleRescheduling", "IsProcessReschedulingJob"),
        "reschedule.go": ("singlePodReschedulingUpgrade",),
    }.items():
        source = (src / filename).read_text()
        for name in names:
            functions = re.findall(r"(?ms)^func (?:\([^\n]*?\) )?" + name + r"\(.*?^}", source)
            if len(functions) != 1:
                raise ValueError(f"expected one definition of {name}")
            code += "\n" + functions[0] + "\n"
    (mod / "selection_test.go").write_text(code)
    subprocess.run(["go", "test", "-v", "-count=1", "."], cwd=mod, check=True,
                   env={**os.environ, "GOWORK": "off", "GOPROXY": "off"})


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("mindcluster", type=Path)
    args = parser.parse_args()
    root = args.mindcluster.resolve()
    revision = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()
    if revision != REV:
        parser.error(f"expected {REV}, got {revision}")
    subprocess.run(["git", "diff", "--quiet", "HEAD", "--", "component"], cwd=root, check=True)
    with tempfile.TemporaryDirectory() as folder:
        rescheduling_probe(root, Path(folder).resolve())
        volcano = HERE.parents[3]
        svc = volcano / "pkg/controllers/job/plugins/svc/review_test.go"
        job = volcano / "pkg/controllers/job/review_test.go"
        predicates = volcano / "pkg/scheduler/plugins/predicates/review_test.go"
        cfg = Path(folder) / "volcano.json"
        cfg.write_text(json.dumps({"Replace": {
            str(svc): str(HERE / "svc_test.go.txt"), str(job): str(HERE / "job_test.go.txt"),
            str(predicates): str(HERE / "predicates_test.go.txt"),
        }}))
        subprocess.run(["go", "test", "-mod=readonly", "-count=1", f"-overlay={cfg}",
                        "-v", "-run", "^TestReview", "./pkg/controllers/job/plugins/svc",
                        "./pkg/controllers/job", "./pkg/scheduler/plugins/predicates"],
                       cwd=volcano, env={**os.environ, "GOWORK": "off"}, check=True)
        for case in [("taskd", "taskd/taskd/go", "framework_backend/manager/plugins/pod"),
                     ("device", "ascend-device-plugin", "pkg/kubeclient"),
                     ("product", "ascend-device-plugin", "pkg/device"),
                     ("cluster", "clusterd", "pkg/application/resource")]:
            probe(root, Path(folder).resolve(), *case)
        subprocess.run([os.sys.executable, str(HERE / "model_test.py"), str(root),
                        str(Path(folder) / "command.json")], check=True)
        subprocess.run([os.sys.executable, str(HERE / "recovery_test.py")], check=True)
