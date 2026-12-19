# VCJob 故障快恢测试手册

[用户手册](../user-guide/how_to_use_job_recovery_zh.md) · [详细验收矩阵](../design/multi-vendor-fault-recovery-acceptance.md) · [架构与边界](../design/multi-vendor-fault-recovery.md) · [原版函数实验](../design/experiments/fault-recovery/README.md)

**从这里选测试。** 评审策略变更先跑 1.1，评审控制器行为再跑 1.2 和 1.3。证明实际芯片归属、原生文件消费和训练推进需要第 2 节。各层分别出结论，不能用一种替代另一种。

| 层级 | 实际执行 | 模拟或不包含 |
| --- | --- | --- |
| Go 专项 | 策略解析、控制器调和、插件、准入校验 | 内存客户端、可控时间、合成故障 |
| 独立控制面 | etcd、API Server、CRD、HTTPS Webhook、Job controller、Volcano Scheduler | 无 kubelet，测试补写节点、分配证据、Pod 状态和分片 |
| Kind | 上述控制面、真实 kubelet、设备插件注册与 Allocate、CPU 容器进程退出 | 模拟 NPU，测试组装分配注解和 ClusterD 分片。无 TaskD、HCCL 和真实训练 |
| A3 / A5 联调 | 原版四组件、真实 NPU、现有训练镜像和检查点 | 每个型号和版本组合分别验证，不能由另一型号推断 |

**无卡验证记录**　2026-12-19 在 macOS arm64、Go 1.26.3 上，独立控制面通过 18/18 个场景，包含自定义 Task 名、默认命名、显式角色映射和 A3 资源别名专测。此前的分区版本在 Kubernetes 1.36.1 Kind 通过 17/17 个共用场景，使用隔离的 Colima 实例和本地构建镜像，串行运行耗时 477 秒。Kind 不覆盖资源别名，整套测试的总时限已从 8 分钟调整为 12 分钟，各场景的断言时限和恢复策略超时不变。真机列仍未验收。以下命令在仓库根目录用 Bash 运行。

**示例验证记录**　使用固定版本的外部清单渲染了 Device Plugin 和 ClusterD，在允许特权工作负载的临时 API Server 中通过服务端 dry-run。单写保护允许控制器创建和删除，拒绝两个厂商组件修改及删除受保护的 CM。A3、A5 各验证默认作业、退出演练、单独设备信号的 Job 与 Pod 策略，以及 8 副本分区策略。10 份作业通过准入和控制器模板校验，生成的 40 个 Pod 通过服务端 dry-run。两份分区示例均按每 2 个副本一组生成了 4 个分区的标签。此项检查未启动厂商镜像或训练进程。

## 1. CPU 环境

### 1.1 无集群专项测试

安装与 [go.mod](../../go.mod) 匹配的 Go 和 Make，确保可访问模块缓存或代理。`-race` 还需要支持竞态检测的平台和 C 编译器。

```bash
set -euo pipefail
export RESULTS=$(mktemp -d)
git rev-parse HEAD | tee "$RESULTS/commit"
go version
make test-recovery 2>&1 | tee "$RESULTS/unit.log"
go test -count=1 -race ./pkg/controllers/apis ./pkg/controllers/cache \
  ./pkg/controllers/job/... ./pkg/webhooks/admission/jobs/... \
  2>&1 | tee "$RESULTS/race.log"
```

期望有测试的包输出 `ok`，没有 `FAIL`、`panic` 或 `WARNING: DATA RACE`。只调试一类问题时可用下列命令。无卡联测不依赖另行获取 MindCluster 源码。

```bash
go test -count=1 -v ./pkg/controllers/job \
  -run '^TestRecovery(LostCommitResponse|ConcurrentFailure|OldDeletesAndCommands|PeerProvider|LossDuringReplacement|CompletionTimeout|OrdinaryRestartReset|AttributionPendingPreservesPolicy|ClusterDWorker|CustomResourceTemplate)$'
go test -count=1 -v ./pkg/controllers/job/plugins/ascend \
  -run '^TestRecovery(DeviceAttribution|FaultBaselineAndConflicts|ResetProtocol|UncertainFaultEvidence|RestartWithCurrentFault|ResourceAliasValidation|ResourceAlias)$'
```

另可运行 `go test -count=1 -v ./pkg/controllers/job ./pkg/controllers/job/recovery -run '^TestRecoveryPartition'`，检查 8 副本多分区、角色限制、身份冲突、重放及模拟厂商行为。

第一组覆盖保留 Pod 和 PodGroup 丢失、超时授权、响应丢失、普通重启归零、连续故障和第二厂商。第二组覆盖 A3/A5 分配、A3 资源别名与标准故障键匹配、别名故障键拒绝、重启重列、一小时静默、畸形分片、reset 原始字节和通知重放。旧的 Python 模型可作为补充，不能单独用于验收当前控制器。

### 1.2 独立控制面联测

本机需要 Kubernetes 1.36 对应的可执行 `kube-apiserver`、`etcd` 及可绑定的回环地址。测试会为进程分配临时目录，使用隔离 API Server，自动编译当前仓库的 Scheduler。可用已安装的 `setup-envtest` 选择资产，也可将 `KUBEBUILDER_ASSETS` 指向预先下载并校验过的二进制所在目录。

```bash
# 已在离线环境设置 KUBEBUILDER_ASSETS 时跳过下载
if [ -z "${KUBEBUILDER_ASSETS:-}" ]; then
  export KUBEBUILDER_ASSETS="$(setup-envtest use -p path '1.36.x')"
fi
test -x "$KUBEBUILDER_ASSETS/kube-apiserver"
test -x "$KUBEBUILDER_ASSETS/etcd"
unset RECOVERY_SCHEDULER
make test-recovery-integration 2>&1 | tee "$RESULTS/control-plane.log"
grep -c -- '--- PASS: TestRecoveryControlPlane/' "$RESULTS/control-plane.log"
```

结果应为 18，包含独立控制面专测的 `a3-alias`，并以 `PASS` 和包级 `ok` 结束。下面单独重跑混合事件与双故障，使用相同用例代码开启竞态检测。若只想运行子集，必须保留测试名后的 `/`。

```bash
go test -race -tags=recovery_integration -timeout=5m -count=1 -v \
  -run '^TestRecoveryControlPlane$/(mixed|double)$' ./pkg/controllers/job
```

### 1.3 Kind 端到端联测

准备运行中的 Docker、Buildx、Kind、kubectl、Helm 和可访问镜像仓库的环境。需要容纳 1 个控制面节点和 4 个 Worker 的 CPU、内存及镜像空间。若 Docker 连接的是远程主机，请先切换到可创建一次性集群的本地环境。

```bash
docker context show
docker info >/dev/null
docker buildx version
kind version
kubectl version --client
helm version
make e2e-test-recovery 2>&1 | tee "$RESULTS/kind.log"
grep -c -- '--- PASS: TestRecoveryKind/' "$RESULTS/kind.log"
```

[入口脚本](../../test/e2e/recovery/run.sh)创建唯一的 `vc-recovery-*` 集群和临时 kubeconfig，安装启用门控的 Volcano 和[模拟设备插件](../../test/e2e/recovery/device/main.go)。每台 Worker 向 kubelet 注册 8 个模拟 `huawei.com/Ascend910` 和 8 个模拟 `huawei.com/npu`。每个场景独占命名空间。脚本退出时自动清理集群，日志应保留在 `$RESULTS`。不要单独把测试 DaemonSet 安装到共享集群，它需要挂载 kubelet 的设备注册目录。

默认重建三个 Volcano 镜像。已有来自相同源码的 `volcanosh/vc-scheduler`、`volcanosh/vc-controller-manager` 和 `volcanosh/vc-webhook-manager` 镜像时可以复用。下面命令仍会构建模拟设备镜像，需要 Dockerfile 指定的 Alpine 基础镜像。`KIND_NODE_IMAGE` 仅在已准备与[仓库版本](../../hack/e2e-kind-config.yaml)一致的本地节点镜像时设置。

```bash
make e2e-test-recovery FORCE_REBUILD=false TAG=vc-recovery-test
```

### 1.4 两级联测的 17 个共用场景及资源别名专测

`local` 用 `trainer` 并检查补位前后保留 `initContainers`，`group` 用 `master`，`partition-local` 用带连字符的 `train-group` 和空的 `hcclrank` 参数。`a5` 显式指定 `--worker=accelerator`，`a3-alias` 省略 Task 名并使用默认的 `default0`。核对初建和补建的 Pod 名与 Task 模板名。局部恢复检查 rank、hostname 与 subdomain，纯 Job 检查自定义子域未被改写。其余场景继续覆盖 `worker`。

`local`、`mixed` 分别调低 Job、Task 的 `minAvailable`。`double`、`partition-card` 将两者都设为 2，检查实际 PodGroup 门槛和未绑定时的 `RetryTime=0`。`mixed`、`plugin-only`、`partition-timeout` 使用 `spec.maxRetry: -1`，覆盖普通重启和授权回退。独立控制面验证模板保留，真实初始化进程由 Kind 或真机验证。

`local`、`partition-card`、`group-card` 和 `a3-alias` 的同一 Pod 依次包含日志容器、训练容器和监控容器。局部模式只给训练容器注入身份。单测 `TestRecoverySidecarSignals` 另外覆盖边车单独失败、训练容器未启动、原地重启和替代训练容器再次失败。`TestRecoveryTrainerAllocation` 覆盖 A3、A5 的设备归属、故障时间和多个容器申请 NPU 时的歧义。`TestRecoveryBudgetAtFailure` 验证动作提交时才检查次数。

`TestRecoveryTaskNames` 和 `TestRecoverySharedResetDirectory` 分别覆盖角色默认化和同节点保留成员保护。

[共享测试实现](../../pkg/controllers/job/recovery_integration_test.go)先验证 Webhook 默认化和非法策略拒绝，再从真实调度绑定开始观察。以下均以新建作业为起点。`R` 表示 `status.retryCount`，`V` 表示 `status.version`，`T` 表示 reset 中的 `RetryTime`。

| 子用例 | 输入 | 必须观察到 |
| --- | --- | --- |
| `local` | 1 号训练容器非零退出，两个边车仍在运行 | Pod 阶段仍可为 Running，仅 1 号换 UID，R=1、V=0、T=1 |
| `group` | 只配置 `PodFailed → Job`，不申请 NPU，不挂载 reset | 三个 Pod 和 PodGroup 全换，R=1、V=1。保留原子域，不添加 svc 或 hcclrank，无 reset |
| `fallback` | 0 号失败，允许 NotApplicable | 直接整组，R=1、V=1、T=0 |
| `plugin-only` | 只配 `ascend-recovery` 和普通 `PodFailed → RestartJob`，不配 `Recover` | 正常创建 3 个 Pod，容器失败后按普通规则整组重启，无 reset |
| `ordinary` | 混合策略，只有 PodFailed | 窗口后普通 RestartJob，整组更换，R=1、V=1 |
| `failure` | 1 号首次补位再次失败 | Pod 升级 Job，R=2、V=1、T=0 |
| `timeout` | 首次补位已绑定，训练容器延迟启动，时限 4 秒 | 授权超时升级，R=2、V=1、T=0 |
| `a3` | 模拟 Ascend910 分配和设备故障 | 故障节点可分配量从 8 降为 7，仅换 1 号，R=1、T=1 |
| `a5` | 模拟 npu 分配，显式配置 svc 和 hcclrank | 仅换 1 号，R=1、T=1，保留两个健康容器 |
| `mixed` | PodFailed 先送达，分片后到。局部成功后另一次只有 PodFailed | 首次保留健康容器，R=1、V=0、T=1。第二次按普通 RestartJob 整组重启，R=2、V=1、T=0 |
| `group-card` | 三个容器，`OnFailure`，设备故障直接整组重建 | 依据训练容器核实设备，保留原子域，不依赖 rank 或 reset。整组和 PodGroup 更换，R=1、V=1 |
| `double` | 一份分片同时命中 1、2 号，只有一个空位 | 先检查两个旧 UID 已替换、仍有未绑定副本、T=0。只恢复一台设备容量，保留原分片，最终 R=1、V=0、T=1 |

分区用例使用同一集群的 4 个 worker，每区 2 个，对应 `{0,1}` 和 `{2,3}`。

| 子用例 | 输入 | 必须观察到 |
| --- | --- | --- |
| `partition-local` | 3 号容器退出 | 2、3 换 UID，0、1 保留，分区编号不变，R=1、V=0、T=1 |
| `partition-card` | 3 号设备故障，暂时没有备用位置 | 目标包含健康的 2 号，补位未齐时 T=0。恢复容量并重放旧分片后 R=1、V=0、T=1 |
| `partition-fallback` | 1 号退出，同区 0 号仍健康 | 确认 Manager 不能替换，直接整组重建，R=1、V=1、T=0 |
| `partition-failure` | 局部替代容器启动失败 | 按 Failure 转 Job，R=2、V=1、T=0 |
| `partition-timeout` | 替代容器延迟启动，首步时限 4 秒 | 按 Timeout 转 Job，R=2、V=1、T=0 |

**独立控制面专测 `a3-alias`。** 节点和作业使用 `lab.example/test-npu`，分配注解和 ClusterD 仍使用 Ascend910 协议。降低故障节点上别名资源的可分配量，确认只替换 1 号成员、保留原 PodGroup、替代 Pod 仍申请别名并调度到其他节点。Kind 的模拟设备插件仅注册两种默认资源，不执行这个场景。

局部成功必须保留目标外的 Pod UID、容器 ID、重启次数和原 PodGroup UID。硬件场景完成后重放同一分片，确认未立即开启新动作。短时重放通过不代表长时间故障风暴已验证。

![双故障容量不足时的三种处理结果](../design/images/job-recovery/05-capacity-fallback.svg)

**常见问题**

- `operation not permitted` 或 `bind` 失败时检查回环监听权限。`fork/exec` 报错时检查 envtest 文件是否可执行且架构正确。
- Kind 卡在镜像导入时核对 Docker context、架构和本地标签。部分 Kind 客户端不能识别 containerd 配置版本 4，脚本自动切换到 `ctr images import`。以最终导入和 17 项测试结果判断。
- 队列未 Open、设备未注册或 JobRecovery 未生效时先解决环境问题。脚本运行期间可在另一终端用 `kind get clusters` 确认本次唯一集群名，再用 `kind get kubeconfig --name "$CLUSTER_NAME" > "$RESULTS/debug.config"` 临时取证。先设置 `umask 077`，明确传 `--kubeconfig`，结束后清除凭据，不归档证书。
- 设备降为 7 而旧 Pod 仍占 8 时，调度器可能短暂记录负空闲量。切换 PodGroup 时曾观察到 subJob 克隆日志。核对最终绑定、成员身份、剩余资源和重试，持续错误须保留日志并判为待排查。

## 2. 真实昇腾集群

**当前没有真机通过结论。** 下面是实验室执行流程。使用专用集群和经平台批准的测试作业。A3 和 A5 各执行一轮，按具体 SKU、驱动、固件、CANN、运行时和镜像摘要分开归档。先用 3 个训练节点加 1 个备用节点，正式对照再按[验收矩阵](../design/multi-vendor-fault-recovery-acceptance.md)扩到标准规模。训练节点为同一型号，示例每节点 8 张整卡。

### 2.1 建立实验基线

1. 按[用户手册第 2 至 4.2 节](../user-guide/how_to_use_job_recovery_zh.md)准备集群、四项依赖、写入保护和 `$WORK/demo.yaml`，暂不提交作业。若只验证进程退出的编排，下面的专用测试镜像不加载检查点，可跳过 PVC 查询。按实际产品设置 `NPU_RESOURCE`。
2. 核对 Volcano 两处门控、CRD、队列和镜像版本。确认只运行社区调度器、一个设备注册者和一个 reset 写入者。核查业务租户无法写分片、设备分配注解和 Node 状态。先按用户手册 3.3 做正反向授权测试。
3. 记录时钟同步、可分配资源、网络和存储基线。查看原版 ClusterD 日志、重启次数及设备汇总。无 Operator 的完整部署没有原厂保证。若其无法运行或无法更新分片，`PodFaultDetected` 标为阻塞，单独运行 `PodFailed` 用例。若原生 TaskD 本身也依赖不可用服务，局部续训同样阻塞。
4. 每次只创建一个 `train/demo`。各用例从全新 Job、空闲同名资源和独立检查点目录开始。先执行 2.6 的清场步骤，再复用名字。用原生 MindCluster 做对照时使用另一套隔离环境和相同训练负载，不能在此集群启动第二套恢复逻辑。

```bash
set -euo pipefail
umask 077
kubectl config current-context
: "${WORK:?请沿用用户手册的工作目录}" "${NPU_RESOURCE:?请设置设备资源名}"
test -s "$WORK/demo.yaml"
export RESULTS=$(mktemp -d)
git rev-parse HEAD > "$RESULTS/commit"
kubectl version -o yaml > "$RESULTS/versions.yaml"
kubectl get nodes -o json | jq -r --arg r "$NPU_RESOURCE" \
  '.items[] | [.metadata.name,.status.capacity[$r],.status.allocatable[$r]] | @tsv'
kubectl -n mindx-dl get cm -l mx-consumer-volcano=true -o json |
  jq -r '.items[] | .metadata.name as $key | select($key|test("^cluster-info-device-[0-9]+$"))
    | .data[$key] | fromjson | to_entries[]
    | [.key,.value.CmName,.value.UpdateTime] | @tsv'
kubectl create --dry-run=client -f "$WORK/demo.yaml" -o json > "$WORK/base.json"
```

保存每个用例的起止时间、作业状态和对象身份。下面的函数在当前 Bash 会话中定义一次，参数取不同的用例名和时间点。专用命名空间只有此测试作业。空的 reset 列表在纯 Job 策略下符合预期。使用 [A3 资源别名](../user-guide/how_to_use_job_recovery_zh.md#34-可选的-a3-资源别名)时，节点容量与 Pod 申请按 `NPU_RESOURCE` 检查，分配注解、卡名和故障键仍按 Ascend910 检查。

```bash
capture_recovery_snapshot() {
  local out="$RESULTS/$1"
  mkdir -p "$out"
  date -u '+%Y-%m-%dT%H:%M:%SZ' > "$out/time"
  kubectl -n train get jobs.batch.volcano.sh demo -o json |
    jq '{uid:.metadata.uid,rv:.metadata.resourceVersion,status}' > "$out/job.json"
  kubectl -n train get pods -l volcano.sh/job-name=demo -o json |
    jq '[.items[] | {name:.metadata.name,uid:.metadata.uid,node:.spec.nodeName,
      phase:.status.phase,host:.status.hostIP,start:.status.startTime,
      containers:[.status.containerStatuses[]? | {name,containerID,restartCount}],
      allocation:(.metadata.annotations | with_entries(select(.key |
        test("^(huawei[.]com/|ascend[.]kubectl[.]kubernetes[.]io/|hccl/)"))))}] | sort_by(.name)' \
    > "$out/pods.json"
  kubectl -n train get podgroups.scheduling.volcano.sh -o json |
    jq '[.items[] | {name:.metadata.name,uid:.metadata.uid,owner:.metadata.ownerReferences}]' \
    > "$out/groups.json"
  kubectl -n train get cm --field-selector metadata.name=reset-config-demo -o json |
    jq '[.items[] | {uid:.metadata.uid,owner:.metadata.ownerReferences,
      action:.metadata.annotations["volcano.sh/recovery-action"],data}]' > "$out/reset.json"
  kubectl -n train get events --sort-by=.metadata.creationTimestamp > "$out/events.txt"
}
```

提交后按用户手册 4.4 检查节点布局。使用 `svc` 插件时一并检查 Service 和 EndpointSlice。另开终端并确认相同上下文，在注入前启动观察，保留时间线至测试结束。不要只用一次 `get` 判断动作是否发生。

```bash
kubectl -n train get jobs.batch.volcano.sh demo -w --output-watch-events -o json |
  jq --unbuffered -c '{time:(now|todate),type,uid:.object.metadata.uid,
    status:(.object.status | {state,version,retryCount,recovery})}'
```

### 2.2 在真实节点单测编排

先排除训练框架影响。准备一份平台批准、支持 NPU 分配并包含 `/bin/sh`、`sleep`、`touch` 的测试镜像。下列命令只替换一次性测试作业的入口，移除检查点挂载。训练镜像和用户脚本保持原样。该实验需要真实卡，但没有训练、HCCL 和 TaskD 进程。

```bash
export SMOKE_IMAGE=registry.example.org/lab/ascend-smoke:verified
jq --arg image "$SMOKE_IMAGE" '
  .spec.policies[0] |= (del(.events) | .event="PodFailed") |
  .spec.tasks[0].template.spec |= (
    .volumes |= map(select(.name != "checkpoints")) |
    (.containers[] | select(.name == "trainer")) |= (
      .image=$image | .volumeMounts |= map(select(.name != "checkpoints")) |
      .command=["/bin/sh","-ec","while [ ! -e /tmp/exit-once ]; do sleep 1; done; exit 42"] |
      del(.args))) | del(.status,.metadata.creationTimestamp)' \
  "$WORK/base.json" > "$WORK/smoke.json"
kubectl create --dry-run=server -f "$WORK/smoke.json" -o name
kubectl create -f "$WORK/smoke.json"
kubectl -n train get pods -l volcano.sh/job-name=demo -o wide
```

确认三个副本均 Running、基线 R=0、V=0、T=0，且已开始观察。下面的文件只在目标测试容器的可写层内生效，新容器不会继承。不要把命令用在实际训练作业上。直接删除 Pod 不能证明 `PodFailed` 路径。

```bash
capture_recovery_snapshot smoke-before
kubectl -n train exec demo-worker-1 -c trainer -- touch /tmp/exit-once
```

等待 `RecoveryCompleted` 且替代 Pod 已运行后执行下列检查。等待原有 Pod 名称 Ready 可能命中旧实例，必须对比 UID。

```bash
capture_recovery_snapshot smoke-after
for phase in smoke-before smoke-after; do
  jq -r '.[] | (.containers[] | select(.name == "trainer")) as $trainer | [.name,.uid,.node,$trainer.containerID,$trainer.restartCount] | @tsv' \
    "$RESULTS/$phase/pods.json"
  jq '.status | {state,version,retryCount,recovery}' "$RESULTS/$phase/job.json"
  jq '.[].uid' "$RESULTS/$phase/groups.json"
  jq '.[].data["reset.json"] | fromjson | .RetryTime' "$RESULTS/$phase/reset.json"
done
```

应与 `local` 一致。清场重提，在触发命令中只将目标改为 `demo-worker-0`，应与 `fallback` 一致。可再将步骤替换为单步 `[{"scope":"Job"}]`，测试 `group`。出现整组重建不能记为局部成功。

### 2.3 验证设备故障这条独立信号链

使用原始训练入口。为了排除容器同时失败造成的误判，先单独订阅设备事件。以下生成两份互斥的输入。先运行整组，清场后再将 `CASE` 改为 `card-pod` 运行局部。两次均使用与实际作业匹配的镜像、PVC 和检查点目录。

```bash
jq '.spec.policies[0] |= (del(.events) | .event="PodFaultDetected")' \
  "$WORK/base.json" > "$WORK/card-pod.json"
jq '.spec.policies[0].recovery.steps=[{"scope":"Job"}] |
  .spec.tasks[0].template.spec |= (
    .volumes |= map(select(.name != "reset")) |
    .containers[0].volumeMounts |= map(select(.name != "reset")))' \
  "$WORK/card-pod.json" > "$WORK/card-job.json"
export CASE=card-job
kubectl create --dry-run=server -f "$WORK/$CASE.json" -o name
kubectl create -f "$WORK/$CASE.json"
```

等待训练稳定、首次完整检查点落盘，记录检查点 ID、各 rank 完成步数和设备分配。含 Pod 步骤时还须确认 0 号 Manager、全部 Agent 和所有节点的初始 reset 文件正常。首轮分片 LIST 也参与归属。先排除本次分配期间已有的真实故障。等待本次分配确定且时间边界已过，再触发一条新的可处置故障。

```bash
capture_recovery_snapshot "$CASE-before"
export TARGET_NODE=$(kubectl -n train get pod demo-worker-1 -o jsonpath='{.spec.nodeName}')
test -n "$TARGET_NODE"
jq '.[] | select(.name=="demo-worker-1")' "$RESULTS/$CASE-before/pods.json"
inspect_recovery_report() {
  local nodekey="mindx-dl-deviceinfo-$TARGET_NODE"
  local report_resource=huawei.com/Ascend910
  if [[ "$NPU_RESOURCE" == huawei.com/npu ]]; then
    report_resource=huawei.com/npu
  fi
  kubectl -n kube-system get cm "$nodekey" -o json |
    jq '.data.DeviceInfoCfg | fromjson | .DeviceInfo'
  kubectl -n mindx-dl get cm -l mx-consumer-volcano=true -o json |
    jq --arg key "$nodekey" --arg r "$report_resource" '
      .items[] | .metadata.name as $s | select($s|test("^cluster-info-device-[0-9]+$"))
      | .data[$s] | fromjson | .[$key] | select(.!=null)
      | {shard:$s,CmName,UpdateTime,unhealthy:.DeviceList[$r+"-Unhealthy"],
         faults:(.DeviceList[$r+"-Fault"] | fromjson)}'
}
inspect_recovery_report | tee "$RESULTS/$CASE-healthy.jsonstream"
```

若节点 CM 只发布 `lab.example/test-npu-Fault` 等别名键，或 ClusterD 中缺少标准键，先核对 Device Plugin 与 ClusterD 的接口。即使标准键存在，也要确认真实故障能从节点记录传到汇总。不能用 `PodFailed` 成功代替硬件故障验收。

**由实验室管理员执行已批准的单卡故障演练。** 把目标节点、物理卡号、Pod UID 和窗口交给拥有对应 SKU 诊断工具的管理员。选择能经过原版 Device Plugin、ClusterD 且可逆的厂商演练方式，记录工具版本、事件编号、故障码、原始时间和恢复动作。无受支持的注入工具时，在隔离测试负载中捕获真实故障，或将该项标为未执行。禁止伪造分片、修改选卡注解、直接写 reset、复位共享节点或用杀进程代替硬件验收。

```bash
inspect_recovery_report | tee "$RESULTS/$CASE-fault.jsonstream"
kubectl get node "$TARGET_NODE" -o json | jq --arg r "$NPU_RESOURCE" '.status.allocatable[$r]'
kubectl -n train describe jobs.batch.volcano.sh demo
```

| 证据 | 通过条件 |
| --- | --- |
| 真实分配 | 以故障前快照为准。[配置注解](../../pkg/controllers/job/plugins/ascend/allocation.go)中的 `pod_name`、`server_id`、`host_ip` 分别匹配 Pod 名、UID 和 HostIP。Node Ready 为 True，InternalIP 包含这个 HostIP。`devices[].device_id` 加型号前缀后的集合、`huawei.com/kltDev`、`huawei.com/AscendReal`、PodResources 与物理卡一一对应。A5 逻辑 ID 无法证明物理映射时停止 |
| 两跳上报 | 原始 CM 经 ClusterD 汇总。分片内键与 `CmName` 都是原始 CM 全名。同一卡出现在 `-Unhealthy` 和 `-Fault`，类型为 `CardUnhealthy`，有故障码及对应首次时间。处置级别一致且为 `RestartBusiness`、`RestartRequest`、`SeparateNPU`、`ManuallySeparateNPU` 之一 |
| 当前实例 | [代码判据](../../pkg/controllers/job/plugins/ascend/source.go)要求首次时间晚于 Pod 开始和调度时间较晚值加 5 秒。已失败时不得晚于容器结束加 5 秒。未来时间容差 5 秒，不按汇总静默时间推定过期。不同分片冲突、旧记录或缺失字段不能凭名称归因 |
| 资源与替换 | 观察 kubelet 可分配量和真实绑定。8 卡节点少一张后无法再容纳新的 8 卡请求。`card-job` 符合 `group-card`，`card-pod` 符合 `a3` 或 `a5`。替代成员的分配也须可核实，原故障分片无需先清除 |

遇到缺少字段时保存原始输出，不补写数据。若只观察到普通重启，回查实际准入规则、Job 版本、故障发生时间与控制器首次观察时间。

### 2.4 证明原生通知和实际续训

观察到编排完成后执行 `capture_recovery_snapshot "$CASE-after"`，按 2.2 的方式对比身份和计数。对 `card-pod` 还要核对 API 内容与三个容器实际可见的文件。下面需要测试镜像已有 `cat`，本地有 `shasum` 或 `sha256sum`。如容器不可执行检查命令，请由节点管理员从对应只读挂载取证。

```bash
kubectl -n train get cm reset-config-demo -o json > "$RESULTS/$CASE-cm.json"
jq -j '.data["reset.json"]' "$RESULTS/$CASE-cm.json" > "$RESULTS/$CASE-api.bytes"
jq -e '.data.restartType=="podReschedule" and
  ((.data["reset.json"] | fromjson | .RetryTime)==1)' "$RESULTS/$CASE-cm.json"
if command -v sha256sum >/dev/null; then
  digest=$(sha256sum "$RESULTS/$CASE-api.bytes" | awk '{print $1}')
else
  digest=$(shasum -a 256 "$RESULTS/$CASE-api.bytes" | awk '{print $1}')
fi
test "$digest" = "$(jq -r '.data.checkCode' "$RESULTS/$CASE-cm.json")"
for i in 0 1 2; do
  kubectl -n train exec "demo-worker-$i" -c trainer -- \
    cat /user/restore/reset/config/reset.json > "$RESULTS/$CASE-$i.bytes"
  cmp "$RESULTS/$CASE-api.bytes" "$RESULTS/$CASE-$i.bytes"
  test "$(kubectl -n train exec "demo-worker-$i" -c trainer -- \
    cat /user/restore/reset/config/restartType)" = podReschedule
done
```

文件同步是异步的，记录各节点首次一致时间。比较前不要格式化 JSON、改变编码或追加换行。持续不一致时核查设备插件挂载、Pod 事件过滤、CM 读取权限、同名旧目录和跨节点补位，按[原生文件链路](../design/multi-vendor-fault-recovery-mindcluster-26.2.1.md#43-从-api-到文件再到进程)定位。禁止通过手工写文件或反复加计数推进。

| 判定层 | 最低证据 | 不通过示例 |
| --- | --- | --- |
| Volcano 编排 | 相同 Job UID、目标替换集合正确、R/V/T 与所选策略相符、期望成员 Running、动作清空 | 实际走了 Job 却声称局部成功，健康容器被重建，重复计数 |
| 原生协同 | 局部路径有一次控制器通知、文件到达、Manager 与全部 Agent 完成重组。记录自主恢复与文件通知先后。纯 Job 核对新组正常启动，无局部通知 | API 写成功但文件未到、旧通知重放、二次重组导致训练失败 |
| 实际训练 | 用已有日志或指标核对所有 rank、通信组大小、加载的同一完整检查点、首个有效优化器更新。训练越过故障前进度并成功产出下一份完整检查点 | 仅有 Pod Running、重复打印旧步数、从零开始、HCCL 卡住或多组并发写 |

通过原有日志平台保留故障前的旧 Pod 日志，删除后可能无法再用 `kubectl logs` 找到。恢复后用 `kubectl -n train logs demo-worker-0 -c trainer --timestamps` 及各 rank 原有日志交叉核对。无现成进度证据时记作“续训未证实”，不要求用户修改训练脚本。TaskD 内部重复触发独立记录，Volcano 不补发通知或管理训练进程。

### 2.5 扩展场景

主链路通过后回到用户手册的默认双事件作业和混合策略，逐项替换策略、清场重跑。下列每一项都要记录实际信号顺序，无法稳定控制的时序先由 CPU 用例提供确定性覆盖。

| 场景 | 实验操作 | 必须检查 |
| --- | --- | --- |
| 默认双事件与混合策略 | 同一次厂商演练，分别使用默认规则和手册 4.3 两条规则 | 默认允许任一输入触发。混合策略中，目标匹配普通 RestartJob 且 10 秒关联窗口内已有同实例硬件证据时优先恢复。只有普通失败时按原策略重启，较长的普通延迟仍生效 |
| 0 号故障 | 对已核验的 0 号分配做受控演练，允许 `NotApplicable` | 直接整组，避免先进行无效局部操作。只有 Pod 步骤时不能擅自扩大范围 |
| 容量不足 | 在专用池限制可用备用节点，触发非 0 号故障，观察 Pending。一个用例在时限内恢复备用容量，另一用例保持到授权超时 | 未全绑定前 T=0。补齐后只通知一次。授权升级时 R=2、V=1，整组仍受队列和容量约束。未授权超时的对照组保持等待 |
| 同批多故障 | 两个非 0 号同时受影响，记录分片是否同批及实际提交的目标集合。仅一台备用，随后补足容量 | 同批两个目标时对照 `double`。分批到达时按实际动作和回退授权单独判定 |
| 旧记录和新故障 | 恢复后继续观察同一份长存分片，再经平台确认健康和新故障发生。保留新旧分配、首次故障时间与故障码 | 旧记录不阻止已证实的新分配完成，不反复替换。相同卡、相同码的连续记录不能直接证明新一轮发生。新的可归属故障才按剩余预算处理 |
| 节点和框架边界 | 核查原有节点禁调、恢复解隔离与不可达场景，以及训练无新信号的停滞 | 不可达且无法证明旧执行者退出时不能强删。平台负责隔离。训练停滞交由原有监控告警，不以重复编排兜底 |

### 2.6 清场与报告

先停止实验激励，按厂商流程恢复设备，由平台核验真实健康与节点隔离状态。确认可以终止本次测试后，核对 Job UID 与基线一致，再正常删除。没有退出证据时保留现场并联系平台，不使用强制删除。

```bash
kubectl -n train get jobs.batch.volcano.sh demo -o custom-columns='NAME:.metadata.name,UID:.metadata.uid'
kubectl -n train delete jobs.batch.volcano.sh demo --cascade=foreground --wait=true --timeout=5m
kubectl -n train get pods -l volcano.sh/job-name=demo
kubectl -n train get podgroups.scheduling.volcano.sh
kubectl -n train get cm reset-config-demo --ignore-not-found
kubectl -n train get svc demo --ignore-not-found
```

确认旧 Pod、PodGroup、Service 和 reset 已清理，节点端无旧写入者及残留通知，设备恢复可用。保留共享 PVC 与诊断材料。若重复使用作业名，先完成一次无旧文件重放检查。所有用例结束后再按用户手册回滚实验专用配置。

每个硬件及软件组合各填写一张表。记录 UTC 时间戳，分别计算故障到动作提交、到全组绑定、到编排完成、到首次有效训练更新的时间。若与原生方案比较，分别报告相同负载和资源余量下的重复次数、中位数、尾部耗时与失败次数，不用单次成功推断性能。

| 记录项 | 填写内容 |
| --- | --- |
| 环境与输入 | 产品、SKU、节点数、卡数、驱动、固件、CANN、四组件版本、Volcano 提交、镜像摘要、Kubernetes、实际策略和用例 ID |
| 事件与输出 | 作业和 PodGroup UID、目标与健康容器身份、分片、故障码、时间线、R/V/T、文件摘要、TaskD 重组次数和训练步数 |
| 结果 | 编排、设备归因、文件交付、训练续跑分别填通过、失败、阻塞、未执行或不适用。记录限制、复现入口和下一责任组件 |

归档前脱敏节点地址、租户、设备标识和训练日志。不要归档 kubeconfig、令牌、权重或数据集。
