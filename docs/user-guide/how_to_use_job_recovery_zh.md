# VCJob 故障快恢用户手册

[社区提案](../design/vcjob-recovery-proposal-zh.md) · [技术架构](../design/multi-vendor-fault-recovery.md) · [使用约束与来源](../design/multi-vendor-fault-recovery.md#13-用户使用约束与来源) · [测试手册](../development/job-recovery-testing-zh.md) · [完整示例目录](../../example/job-recovery/)

**适用范围**　当前 Volcano 分支的 Alpha 功能，默认关闭。命令从该分支仓库根目录执行。本例在独立测试集群中运行 `train/demo`，3 个 worker，每个独占 8 卡，另备 1 台同型号机器。没有昇腾卡时直接使用[CPU 测试入口](../development/job-recovery-testing-zh.md#1-cpu-环境)。

> **真机联调前必读**　MindCluster v26.2.1 [原厂安装手册](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/05_developer_guide/00_installation_deployment/00_manual_installation/06_clusterd.md)要求先启动 Ascend Operator。本方案刻意不安装 Operator 和 AscendJob CRD，仅取设备汇总。无卡实验验证过部分函数和独立 informer，尚未证明完整镜像在该组合下可长期工作。设备视图、实际分配、原生 reset 文件或训练重组任一环节不成立，均不得宣称该产品组合已跑通。下文给出逐项验证办法。

## 1. 选择恢复方式

**先从已有作业出发。** 一个 Task 模板可以创建多个 Pod，例如 `tasks` 中写一个 `trainer`，`replicas: 8` 就会创建 8 个 Pod。当前快恢按同一个模板的固定副本集合管理成员，暂不覆盖分别定义 launcher 和 trainer 两个模板的作业。

已有训练入口能从检查点重新启动，只需在 Pod 失败时重建整组，可以直接把下面两项合入已有 VCJob 的 `spec`。保留原有任务、资源和网络设置，已有插件和其他事件的策略也一起保留。平台开启 `JobRecovery` 即可验证编排，无需为这条规则安装第 3 节的昇腾组件。实际训练使用的设备、驱动和检查点仍按原作业准备。

```yaml
plugins:
  ascend-recovery: []
policies:
  - event: PodFailed
    action: Recover
    recovery:
      steps:
        - scope: Job
```

纯 Job 不自动增加 `svc`、`hcclrank`、`MINDX_TASK_ID` 或 reset。已有作业依赖 `svc` 或 `hcclrank` 时保留显式配置。若已有同层 `PodFailed → RestartJob`，将它替换为上面的规则，避免重复订阅同一事件。

| 需求 | 规则 | 额外条件 |
| --- | --- | --- |
| 训练进程退出导致 Pod Failed，整组重建 | `PodFailed` + `[Job]` | 原有入口能独立整组启动并从共享检查点续训。无需局部通知 |
| 尽量只换非 0 号 Pod，绝不扩大 | `[Pod]` | TaskD 已启用，0 号承载 Manager。0 号故障需人工处理 |
| 同一分区内的成员必须一起替换 | `[Partition]` 或 `[Partition, Job]` | [配置固定分区](#按分区恢复)，包含 0 号的分区不能局部替换。确认运行时支持分区内全部成员共同补位 |
| 先局部恢复，明确授权后整组恢复 | `[Pod, Job]` | 本文默认。首步明确列出回退原因。建议 `maxRetry` 设为 3 或更大，或按需选择 `-1` |
| Pod 仍在运行，设备已故障 | 显式增加 `PodFaultDetected` | ClusterD 分片有效且分配信息可唯一映射到当前 Pod UID。只用 `PodFailed` 时不依赖分片触发 |

方括号表示 `recovery.steps` 的执行顺序。所有昇腾示例仍须声明 `plugins.ascend-recovery`。只写插件、没有任何 `Recover` 规则时，Webhook 仍补齐 `svc` 和 `hcclrank`，Job controller 正常创建 Pod 并执行原生命周期策略。此时不注入 `MINDX_TASK_ID`、不创建 reset，也不触发快恢。平台已准备好第 2、3 节时，作业用户可从第 4 节开始。

![作业、控制器和运行时的交互](../design/images/job-recovery/02-controller-architecture.svg)

## 2. 平台管理员准备 Volcano

### 2.1 确认环境与镜像

使用独立 kubeconfig，确认当前上下文。准备 Helm、kubectl（含 Kustomize）、jq、envsubst、Git。构建镜像还需 Docker Buildx 和可写的镜像仓库。下文用 Bash，在同一个终端按顺序执行。所有 `example.org` 值须替换为内部已验证的地址。不要在已有调度栈上安装第二套同名控制器。

```bash
set -euo pipefail
kubectl config current-context
kubectl get nodes -o wide
git rev-parse --short HEAD
export WORK=$(mktemp -d)
export REGISTRY=registry.example.org
export TAG=$(git rev-parse --short=12 HEAD)
export IMAGE_PREFIX="$REGISTRY/volcanosh"
```

如平台已有从本分支构建的镜像，直接指定对应标签。自行构建时确认目标架构与集群匹配，以下用 arm64 举例。镜像发布到指定的私有仓库，需有推送权限。

```bash
make vc-controller-manager-image vc-webhook-manager-image vc-scheduler-image \
  IMAGE_PREFIX="$IMAGE_PREFIX" TAG="$TAG" DOCKER_PLATFORMS=linux/arm64 \
  BUILDX_OUTPUT_TYPE=registry FORCE_REBUILD=true
```

### 2.2 更新 API 并开启门控

新集群由本地 Helm chart 安装 CRD。已有集群先备份和审核版本差异，Helm 升级不会自动更新已存在的 CRD。仅升级时执行下列命令，字段管理冲突应先核实来源。

```bash
kubectl get crd jobs.batch.volcano.sh cronjobs.batch.volcano.sh -o yaml > "$WORK/crds-before.yaml"
kubectl apply --server-side \
  -f config/crd/volcano/bases/batch.volcano.sh_jobs.yaml \
  -f config/crd/volcano/bases/batch.volcano.sh_cronjobs.yaml
```

下列安装命令使用 release `volcano`、命名空间 `volcano-system` 和 chart 默认组件名。升级已有 release 时合并原 values、已有 feature gates 和私有仓库凭据，保留原有队列及调度配置。示例使用 Job 的变更和校验 Webhook，不启用替代它的 MAP/VAP 路径。

```bash
helm upgrade --install volcano installer/helm/chart/volcano \
  -n volcano-system --create-namespace --wait --timeout 5m \
  --set-string basic.image_registry="$REGISTRY" \
  --set-string basic.image_tag_version="$TAG" \
  --set-string custom.controller_feature_gates=JobRecovery=true \
  --set-string custom.admission_feature_gates=JobRecovery=true
kubectl explain jobs.spec.policies.recovery.steps --api-version=batch.volcano.sh/v1alpha1
kubectl -n volcano-system get deploy volcano-controllers volcano-admission -o json |
  jq -r '.items[] | [.metadata.name, .spec.template.spec.serviceAccountName,
    (.spec.template.spec.containers[].args[] | select(contains("JobRecovery")))] | @tsv'
kubectl get queues.scheduling.volcano.sh default
```

两处都应显示 `JobRecovery=true`，队列为 `Open`。调度器无需此门控。更新 CRD、准入与控制器时先暂停提交新恢复作业。旧版客户端整对象更新可能丢失新字段。

## 3. 平台管理员准备昇腾侧

### 3.1 获取依赖

| 依赖 | 位置 | 本方案用途 |
| --- | --- | --- |
| 驱动、固件、容器运行环境及 CANN | 节点或基础镜像 | 按设备型号和厂商兼容矩阵准备，确认节点和容器能访问 NPU |
| [Ascend Device Plugin](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/05_developer_guide/00_installation_deployment/00_manual_installation/04_ascend_device_plugin.md) | `kube-system` DaemonSet | 注册整卡、上报设备、提供分配注解、同步 reset 文件 |
| [ClusterD](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/05_developer_guide/00_installation_deployment/00_manual_installation/06_clusterd.md) | `mindx-dl` Deployment | 发布已处理的故障分片。不能用节点原始 CM 代替 |
| [TaskD](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/README.md) | 训练镜像中的原版 wheel 与运行库 | 局部路径需要 Manager、Agent 和既有启动器集成 |
| [MindIO ACP](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/acp/README.md) | 已有训练环境和共享持久存储 | 首选验证的检查点路径。仅安装 wheel 不会给训练代码增加断点加载能力 |

从[原厂软件包获取说明](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/05_developer_guide/00_installation_deployment/00_manual_installation/00_obtaining_software_packages.md)按目标机器架构取得发布包，核验签名和摘要。按组件安装文档解包，将 Device Plugin、ClusterD 镜像导入内部仓库，分别记录仓库、标签和不可变 digest。下列命令只获取固定版本的清单。源码中的示例镜像标签不代表实际发布版本。

```bash
git clone --depth 1 --branch v26.2.1 \
  https://gitcode.com/Ascend/mind-cluster.git "$WORK/mind-cluster"
export MC_SRC="$WORK/mind-cluster"
test "$(git -C "$MC_SRC" rev-parse HEAD)" = 9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb
export DP_REPO=registry.example.org/ascend/device-plugin DP_TAG=verified-26.2.1
export CD_REPO=registry.example.org/ascend/clusterd CD_TAG=verified-26.2.1
```

已安装相同组件时只对照配置，勿重复注册同一设备资源。本方案不引入 NodeD、Ascend Operator、AscendJob CRD、Ascend-for-Volcano 及其专用重调度器。不要导入整套厂商 Helm chart。

### 3.2 从原版清单生成两组件部署文件

[配置补丁](../../example/job-recovery/mindcluster/kustomization.yaml.in)使用普通 `ascendplugin.yaml`，保留 kubelet 注册目录、PodResources 和驱动挂载，给 Device Plugin 增加宿主目录 `/user/restore/reset`。`-volcanoType=false` 关闭专用选卡协议，`schedulerName: volcano` 仍使用社区调度器。静态整卡模式不申请虚拟卡，`-hotReset=-1` 关闭热复位。

```bash
mkdir -p "$WORK/mc"
cp "$MC_SRC/component/ascend-device-plugin/build/ascendplugin.yaml" "$WORK/mc/"
cp "$MC_SRC/component/clusterd/build/clusterd.yaml" "$WORK/mc/"
envsubst '${DP_REPO} ${DP_TAG} ${CD_REPO} ${CD_TAG}' \
  < example/job-recovery/mindcluster/kustomization.yaml.in > "$WORK/mc/kustomization.yaml"
kubectl kustomize "$WORK/mc" > "$WORK/components.yaml"
kubectl get nodes -L masterselector,workerselector,servertype
kubectl get ds,deploy -A | grep -Ei 'ascend-device-plugin|clusterd' || true
```

部署前必须检查下列环境差异。

- 模板要求 `workerselector=dls-worker-node` 和 `masterselector=dls-master-node`。调整补丁匹配实际节点、污点、架构和拉取凭据。不要给所有节点统一添加标签。ClusterD 的 ServiceAccount 和 Deployment 在 `mindx-dl`，原版配置 CM 在 `cluster-system`。
- 原版 Device Plugin 需要特权、hostPID、驱动和 kubelet 目录。按平台规范审查，若禁止这些权限则停止安装。上游模板含旧版 seccomp 注解，按目标 Kubernetes 版本核对有效安全配置。
- 上游 ClusterRole 的写权限较宽。审核 Job、Pod、节点和 ConfigMap 权限，保护 `mindx-dl/cluster-info-device-*`、设备分配注解、Node 状态、受管 Pod 和恢复配置。禁止普通租户伪造这些输入。测试用例假设专用命名空间和可信管理员。

以下只用于已完成权限审核的空白实验环境。先创建缺失的命名空间，在提交前检查渲染文件及服务端校验结果。

```bash
for ns in mindx-dl cluster-system train; do
  kubectl get namespace "$ns" >/dev/null 2>&1 || kubectl create namespace "$ns"
done
kubectl apply --dry-run=server -f "$WORK/components.yaml"
kubectl apply -f "$WORK/components.yaml"
kubectl -n kube-system rollout status ds/ascend-device-plugin-daemonset --timeout=5m
kubectl -n mindx-dl rollout status deploy/clusterd --timeout=5m
kubectl -n mindx-dl get svc clusterd-grpc-svc
kubectl -n kube-system get cm -l mx-consumer-cim=true
kubectl -n mindx-dl get cm -l mx-consumer-volcano=true
```

一个可用的设备来源至少要能产出 `cluster-info-device-<序号>`，包含目标节点记录，并在已批准的故障试验中观察到内容变化。检查 ClusterD 日志中 AscendJob LIST 失败是否影响设备聚合、选主或重启。仅 Deployment Ready 不足以证明故障源可用。没有有效分片时只测试显式的 `PodFailed` 规则。

### 3.3 限制 reset 写入

对含局部步骤的作业，控制器独占 `<namespace>/reset-config-<job>` 的写入。Device Plugin 读 CM、写节点文件，TaskD 读容器文件。不要同时启用原生 rescheduler、进程恢复、优雅容错或其他 reset 写入者。

[示例准入策略](../../example/job-recovery/reset-writer.yaml)使用 Kubernetes 的 `admissionregistration.k8s.io/v1`，只保护 `train/reset-config-demo`。请先确认第 2 节输出的 controller ServiceAccount 是 `volcano-system:volcano-controllers`，并核对垃圾回收身份。策略允许该控制器写入，同时允许指定的垃圾回收身份删除。不同 release 或身份须先调整。它不保护其他作业、分片或分配注解，正式环境必须扩展保护范围或使用等效的准入策略。

```bash
kubectl apply --dry-run=server -f example/job-recovery/reset-writer.yaml
kubectl apply -f example/job-recovery/reset-writer.yaml
kubectl auth can-i get nodes --as=system:serviceaccount:volcano-system:volcano-controllers
kubectl auth can-i watch configmaps -n mindx-dl \
  --as=system:serviceaccount:volcano-system:volcano-controllers
```

`auth can-i` 只检查授权。作业创建前，管理员可以用 `kubectl -n train create cm reset-config-demo --dry-run=server --as=system:serviceaccount:mindx-dl:clusterd` 验证写入被拒绝，再用控制器身份验证同一请求可通过。不得提前创建真实 reset 对象。

### 3.4 可选的 A3 资源别名

默认的 `huawei.com/Ascend910` 和 `huawei.com/npu` 无需配置。如果 A3 节点以 `lab.example/test-npu` 提供整卡，平台管理员只需在控制器上指定这一个 Kubernetes 扩展资源名。

```bash
kubectl -n volcano-system set env deployment/volcano-controllers ASCEND_910_RESOURCE_NAME=lab.example/test-npu
kubectl -n volcano-system rollout status deployment/volcano-controllers
```

作业用户在第 4.2 节将 `NPU_RESOURCE` 设为 `lab.example/test-npu`，继续使用 `ascend-recovery: []`。调度和补建沿用这个名称。默认资源仍可用于其他作业，同一容器只能申请一种受支持的资源。别名必须是完整的扩展资源名，不能占用 A5 的 `huawei.com/npu`。配置非法会导致启用快恢的控制器初始化失败。

**硬件故障接入条件。** 别名只改变 Kubernetes 中申请的资源。启用 `PodFaultDetected` 前，按[测试手册](../development/job-recovery-testing-zh.md)核对两处输出。

- Device Plugin 仍在 `huawei.com/kltDev` 和 `huawei.com/AscendReal` 中报告 `Ascend910-<物理 ID>`，在 `ascend.kubectl.kubernetes.io/ascend-910-configuration` 中报告 Pod 名称、UID、HostIP 和物理 ID 集合。
- 节点故障记录与 ClusterD 汇总仍使用 `huawei.com/Ascend910-Fault` 和 `huawei.com/Ascend910-Unhealthy`。核实一次真实故障在两处均能找到同一张卡。

v26.2.1 [Device Plugin 的改名功能](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/next/devicefactory/customname/public_name_config.go#L204)会同时改写节点故障键，而 [ClusterD 按内置名称读取](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/fault_utils.go#L377)。若上游未保留标准输出，需在设备插件侧对齐。仅设置别名无法找回遗漏的故障。此时可先把 `events` 改成 `[PodFailed]`，只在 Pod 实际失败时触发恢复。

**从旧配置迁移。** 先核对上述输出，再移除旧的 `ASCEND_DEVICE_NAME_CUSTOMIZATION`。仅将原先的资源名填入 `ASCEND_910_RESOURCE_NAME`，无需迁移设备前缀或注解键。若仍使用默认资源名，两个变量都可移除。恢复默认配置前先确认没有依赖别名的作业。

## 4. 作业用户提交训练作业

### 4.1 先确认镜像和存储

本例复用已有 PyTorch 训练镜像的 ENTRYPOINT。它必须能读取以下启动参数，已具备 TaskD 的原生 torchrun 适配，能在各 rank 使用同一共享目录并自动从最新完整检查点加载。通过原镜像的发布记录、已有启动日志和一次冷重启对照验证。镜像内可用 `python3 -m pip show taskd mindio-acp` 核对包版本。镜像维护方可以在构建阶段按厂商要求安装已核验的本地 wheel，例如 `python3 -m pip install --no-index --find-links=/wheels /wheels/taskd-*.whl /wheels/mindio_acp-*.whl`，目录需包含匹配架构的单一版本和离线依赖。安装包无法代替启动器集成或检查点逻辑。

| 项目 | 本例来源与校验 |
| --- | --- |
| 作业和角色 | `ascend-recovery` 在含 Pod 或 Partition 步骤时写入 `MINDX_TASK_ID=VCJob UID`。`hcclrank` 写 `hccl/rankIndex`，示例用 Downward API 提供父进程 `RANK` 和 `NODE_RANK`。不能把所有副本设成同一个值 |
| 组网 | `svc` 建无头 Service 并发布未就绪地址。0 号为 Manager，`MASTER_ADDR=demo-worker-0.demo.train.svc`。示例 rendezvous 端口 29500，Manager 9601，本 Pod Proxy 9602，ClusterD 8899。核实 DNS、网络策略、训练通信和存储访问 |
| 运行时 | `TASKD_PROCESS_ENABLE=off`，不配置进程恢复、热切或外部本地代理。普通文件通知仍依赖镜像中已经启动的 TaskD。`MINDX_SERVER_IP` 填主机名，不含端口。启动器应有正数重启余量 |
| 检查点 | `train` 中已有多节点共享读写 PVC。`CHECKPOINT_DIR` 必须与入口实际保存和加载的位置一致。每次独立测试使用隔离目录，不覆盖其他作业数据 |
| 设备 | A3 用 `huawei.com/Ascend910` 或[已配置的别名](#34-可选的-a3-资源别名)，A5 用 `huawei.com/npu`。使用同型号节点池，示例每副本请求 8 张整卡、每节点 8 个训练进程。按实际硬件同步调整两处数量 |

镜像缺少 TaskD 时先试纯 Job。不要给业务脚本注入 Kubernetes 回调，也不要通过修改客户启动器来掩盖不兼容。

### 4.2 生成作业

[基础 VCJob](../../example/job-recovery/ascend.yaml)含占位镜像，配合[运行环境补丁](../../example/job-recovery/training/kustomization.yaml.in)生成实际输入。平台和用户分开操作时，在用户终端先执行 `export WORK=$(mktemp -d)`。示例使用同一名称和命名空间，不能同时提交 A3 与 A5 两份。

```bash
export TRAIN_IMAGE=registry.example.org/lab/trainer:taskd
export CHECKPOINT_PVC=checkpoints CHECKPOINT_DIR=/checkpoints
export NPU_RESOURCE=huawei.com/Ascend910
# 若平台按第 3.4 节配置 A3 别名，改用 export NPU_RESOURCE=lab.example/test-npu
# A5 改用 export NPU_RESOURCE=huawei.com/npu
kubectl -n train get pvc "$CHECKPOINT_PVC"
kubectl get nodes -o json | jq -r --arg r "$NPU_RESOURCE" \
  '.items[] | [.metadata.name, .status.allocatable[$r] // "0"] | @tsv'

mkdir -p "$WORK/job"
cp example/job-recovery/ascend.yaml "$WORK/job/"
envsubst '${TRAIN_IMAGE} ${NPU_RESOURCE} ${CHECKPOINT_PVC} ${CHECKPOINT_DIR}' \
  < example/job-recovery/training/kustomization.yaml.in > "$WORK/job/kustomization.yaml"
kubectl kustomize "$WORK/job" > "$WORK/demo.yaml"
kubectl create --dry-run=server -f "$WORK/demo.yaml" -o json > "$WORK/admitted.json"
jq '.spec | {plugins, policies, tasks: [.tasks[].name]}' "$WORK/admitted.json"
```

本节示例含局部步骤。检查返回的策略是否完整，`plugins` 中应有 `ascend-recovery`、`svc` 和 `hcclrank`。若字段被裁剪或依赖未补齐，先检查 CRD、Webhook 和门控。服务端 dry-run 不会执行 Job worker 的全部检查。

#### 复用现有训练 Pod

**只让一个容器申请 NPU。** 选择 Pod 或 Partition，或者启用 `PodFaultDetected` 时，Volcano 用 NPU 申请确定训练容器。一个训练容器可以申请多张卡。日志、监控等辅助容器可以放在训练容器前后，快恢不限制它们的数量。也可以声明 `initContainers`。这些辅助容器和初始化容器都不申请 NPU。

下面展示一个 Pod 模板片段。`log-agent` 排在最前面，`trainer` 仍是唯一接收 `MINDX_TASK_ID` 的容器。实际部署时保留原有的镜像、启动参数、环境变量、存储和局部恢复所需的 reset 卷。

```yaml
template:
  spec:
    restartPolicy: Never
    initContainers:
      - name: prepare
        image: busybox:1.36
        command: ["sh", "-c", "echo preparing"]
    containers:
      - name: log-agent
        image: registry.example.org/lab/log-agent:stable
      - name: trainer
        image: registry.example.org/lab/trainer:taskd
        resources:
          limits:
            huawei.com/Ascend910: 8
        volumeMounts:
          - name: reset
            mountPath: /user/restore/reset/config
            readOnly: true
      - name: metrics
        image: registry.example.org/lab/metrics:stable
    volumes:
      - name: reset
        hostPath:
          path: /user/restore/reset/train.reset-config-demo
          type: DirectoryOrCreate
```

**如何判断失败。** 训练容器非零退出时，如果边车仍使 Pod 保持 Running，`restartPolicy: Never` 下显式订阅 `PodFailed` 的 `Recover` 仍能识别训练失败。边车单独退出、训练容器上一次重启留下的失败记录不会触发训练恢复。只有边车在运行时也不会宣告补位完成。纯 Job 作业没有可识别的训练容器时，按 Pod 的实际 Failed 阶段触发。请让常驻边车在训练结束后正常退出，以免影响作业正常结束。

补建会重新执行初始化，准备工作应可重复执行。若失败时只有初始化容器状态，还没有普通容器状态，当前快恢跳过该信号。可用 `kubectl -n train logs demo-worker-1 -c prepare` 排查。

#### 局部恢复的配置建议

| 项目 | 推荐做法与原因 |
| --- | --- |
| 失败可见性 | 依赖 `PodFailed` 时建议 `restartPolicy: Never`。选择 `OnFailure` 时 kubelet 可能先重启容器，控制器不会把一次原地重启当成新故障 |
| 补位调度 | 尽量不设 `nodeName`，让调度器能选择其他可用节点。显式预绑会随模板保留 |
| 服务和 rank | 使用默认 `svc`、`hcclrank` 时让插件生成主机名、子域和 rank。避免在辅助容器中写固定 `RANK`，`hcclrank` 会读取普通容器中的这个变量。自定义地址时验证 0 号 Manager 在训练就绪前可达 |
| 设备身份 | 用 `limits` 申请卡。启用硬件故障时，将 `huawei.com/kltDev`、`huawei.com/AscendReal` 和设备配置注解交给设备插件，避免从旧 Pod 复制分配信息 |
| TaskD 通知 | 由快恢插件注入 `MINDX_TASK_ID`。将宿主 `/user/restore/reset/<namespace>.reset-config-<job>` 直接只读挂到训练容器 `/user/restore/reset/config`，不使用 `subPath`。改作业名或命名空间时同步更新路径、DNS 和准入保护 |

**希望保留健康成员时，建议至少两个副本。** 单副本故障涉及整组，直接选 Job 更合适。 Job 和 Task 的 `minAvailable` 可以小于副本数。调低后，部分副本可能先启动并等待其他成员，固定规模训练需考虑组网超时。即使调度门槛已满足，Volcano 也会等所有预期成员绑定后再通知 TaskD。

无需配置特定调度规则。设备插件删除 Pod 时会清理节点上该作业的 reset 目录。如果同一节点还有本次要保留的成员，局部替换会影响其通知。此时只有策略允许 `NotApplicable` 回退才会转为 Job 恢复，否则不删除、不扣重试次数。

#### 自定义训练 Task 名称

`worker` 只是示例。保留 `ascend-recovery: []` 即可。局部恢复的训练 Task 模板使用 `worker`、`master` 时沿用 `hcclrank` 内置角色，其他名称自动映射到 `--worker=<Task 名>`。省略名称时 VCJob 默认生成 `default0`。显式配置的 `hcclrank` 参数会保留，其中至少一个角色须匹配实际 Task 名。

示例镜像通过 `MASTER_ADDR` 连接 0 号 Pod。改名时同步调整这个由用户提供的地址，Volcano 不改写训练入口的环境变量。以下命令将第 4.2 节的示例改成 `train-group`，保持 Job 名和命名空间不变。

```bash
kubectl create --dry-run=client -f "$WORK/demo.yaml" -o json |
  jq --arg task train-group '
    .spec.tasks[0].name = $task |
    (.spec.tasks[0].template.spec.containers[] | select(.name == "trainer").env[] |
      select(.name == "MASTER_ADDR").value) = ("demo-" + $task + "-0.demo.train.svc")
  ' > "$WORK/named.json"
kubectl create --dry-run=server -f "$WORK/named.json" -o json | jq '.spec.plugins.hcclrank'
```

预期得到 `["--worker=train-group"]`。提交这个变体时使用 `named.json`，下文命令中的 `demo-worker-0` 等 Pod 名也相应改为 `demo-train-group-0` 等。

### 4.3 按需更换策略

默认 `events: [PodFailed, PodFaultDetected]` 使用同一条 `Recover`。非主故障先尝试 Pod。首步显式授权 `NotApplicable`、`Failure` 和 `Timeout`，超时为 120 秒。0 号不可局部替换时可直接整组。首步省略 `fallbackOn` 只允许明确失败升级。只有授权 `Timeout` 才计时，未填 `timeoutSeconds` 时使用 600 秒。`maxRetry: 3` 在初始运行后提供两次尝试，局部后升级恰好用完。

#### 不限重试次数

在 Job 的 `spec` 下配置 `maxRetry: -1`，普通重启和快恢均不限制次数。省略或设为 0 仍默认 3。要留足重建机会，单步建议至少设 2，双步建议至少设 3。设置较小也能启动。设 1 时没有重建机会。双步只剩一次时，明确授权 `NotApplicable` 才能直接整组重建，否则保留现场。小于 -1 的值会被拒绝。下例只展示字段位置。

```yaml
spec:
  maxRetry: -1
```

`status.retryCount` 继续累计。每次故障仍受 `steps`、`fallbackOn` 和超时配置约束，Task 的 `maxRetry` 和 TaskD 内部上限也不变。持续故障会反复消耗资源，启用前应监控重试次数并能及时终止作业。先升级 CRD、控制器和启用中的准入策略，再提交使用 `-1` 的新作业。

#### 选择回退条件与恢复范围

局部动作提交后，确认保留成员或原 PodGroup 丢失，按 `Failure` 处理。补位一直未调度、未运行、分配信息持续不齐或确认通知没有写入，只有授权 `Timeout` 才到期升级。未授权超时时可能一直等待。如需限定等待时间，请事先配置 `fallbackOn: [Failure, Timeout]` 和 `timeoutSeconds`，0 号还需要 `NotApplicable`。写入结果未知、属主或 UID 冲突时先核验，禁止用超时绕过。局部成功后再发生普通 `RestartJob`，旧组退出后先把 `RetryTime` 归零再补建。

只希望整组恢复时，参考[第 1 节](#1-选择恢复方式)。如果从第 4.2 节的示例修改，示例使用 `hccl/rankIndex` 和 0 号 Pod 的 DNS，需显式保留下方的 `svc` 和 `hcclrank` 配置，或者改用已有的服务发现方式。可移除局部 reset 的 hostPath 和 volumeMount，选用能够自行整组启动、加载检查点的镜像。

若要保留普通失败的 `RestartJob`，可用下列两条规则替换原列表。两条规则不能在同一层重复订阅 `PodFailed`。

```yaml
policies:
  - event: PodFailed
    action: RestartJob
  - event: PodFaultDetected
    action: Recover
    recovery:
      steps:
        - scope: Pod
          fallbackOn: [NotApplicable, Failure, Timeout]
          timeoutSeconds: 120
        - scope: Job
```

混合策略下，普通重启从失败时刻起至少等待 10 秒，与普通规则延迟取较大值。窗口内若同一 Pod 获得有效设备故障证据，按硬件规则处理。迟报可能错过窗口。上文默认双事件 `Recover` 不需要等硬件事件才处理失败。

也可显式配置下面三个插件。含局部步骤时只声明 `ascend-recovery: []` 即可补齐另外两个。显式参数会保留。若关闭未就绪地址发布，请确认 Agent 能及时找到 Manager。`svc` 默认创建 NetworkPolicy，请按集群 CNI 验证实际连通性。

```yaml
plugins:
  ascend-recovery: []
  svc: ["--publish-not-ready-addresses=true"]
  hcclrank: ["--worker=worker"]
```

#### 按分区恢复

如需分区恢复，基于第 4.2 节中未经其他策略修改的 `demo.yaml` 生成以下清单。示例使用 8 个 worker、4 个分区，每区 2 个 Pod。请先确认现有训练入口和集群容量支持 8 个 worker。命令同步修改示例中的 `NNODES`，保留原有的回退条件、120 秒时限和训练入口。

```bash
kubectl create --dry-run=client -f "$WORK/demo.yaml" -o json |
  jq '.spec.minAvailable = 8
    | .spec.tasks[0].replicas = 8
    | .spec.tasks[0].minAvailable = 8
    | .spec.tasks[0].partitionPolicy = {totalPartitions: 4, partitionSize: 2, minPartitions: 4}
    | (.spec.tasks[0].template.spec.containers[] | select(.name == "trainer").env[] | select(.name == "NNODES").value) = "8"
    | .spec.policies[0].recovery.steps[0].scope = "Partition"' > "$WORK/partition.json"
kubectl create --dry-run=server -f "$WORK/partition.json" -o name
```

按第 4.4 节操作时，用 `$WORK/partition.json` 替换 `$WORK/demo.yaml`。两份清单同名，选择一份提交即可。检查分区和副本身份可运行以下命令。

```bash
kubectl -n train get pods -l volcano.sh/job-name=demo -o json |
  jq -r '.items | sort_by(.metadata.name)[] | [.metadata.name,.metadata.labels["volcano.sh/partition-id"],.metadata.uid] | @tsv'
```

3 号故障会连同健康的 2 号一起替换。若 3、6 同批故障，替换 2、3、6、7，整批只消耗一次重试并按需通知一次。1 号故障命中含 Manager 的分区，只有授权 `NotApplicable` 且有预算时才能直接重建整组。若只允许分区恢复，将 `steps` 改为 `[{"scope":"Partition"}]`，不配置回退或超时。仅声明 `partitionPolicy` 不会改变原有 Pod 级恢复范围。

### 4.4 提交并建立基线

修改过清单后重新执行服务端 dry-run，再提交。请确认 `train/demo`、同名 Service 和 reset 对象未被旧任务占用。

```bash
kubectl create --dry-run=server -f "$WORK/demo.yaml" -o name
kubectl create -f "$WORK/demo.yaml"
kubectl -n train get jobs.batch.volcano.sh demo -o json |
  jq '{uid:.metadata.uid,status,plugins:.spec.plugins}'
kubectl -n train get pods -l volcano.sh/job-name=demo -o wide
kubectl -n train get podgroups.scheduling.volcano.sh
```

使用示例的 `svc` 插件时，再检查无头 Service 和后端。纯 Job 如使用其他通信方式，按原有方式检查服务即可。

```bash
kubectl -n train get svc demo -o json | jq '.spec | {clusterIP,publishNotReadyAddresses,selector}'
kubectl -n train get endpointslice -l kubernetes.io/service-name=demo -o json |
  jq '.items[].endpoints[] | [.targetRef.name,.targetRef.uid,.addresses]'
```

以下步骤针对含局部恢复的示例。每个副本申请整机 8 卡，预期副本分布在不同的 8 卡主机上，Service 的 `clusterIP` 为 `None` 且发布未就绪地址。确认 0 号 Manager 与全组 Agent 已注册，日志出现有效训练步和首个已完成的检查点。检查应用实际读取的文件，下面命令需要容器已有 `cat` 及相应的只读检查权限。

```bash
kubectl -n train get cm reset-config-demo -o json |
  jq '{owner:.metadata.ownerReferences,action:.metadata.annotations["volcano.sh/recovery-action"],data}'
kubectl -n train exec demo-worker-0 -c trainer -- cat /user/restore/reset/config/reset.json
kubectl -n train exec demo-worker-0 -c trainer -- cat /user/restore/reset/config/restartType
```

首次值应为 `RetryTime=0`、`restartType=podReschedule`。原版 Device Plugin 的 Pod 事件队列还检查选卡注解，关闭定制选卡时可能漏掉首次文件同步。若初始文件缺失，暂停 Pod 模式联调，按[文件同步核查](../design/multi-vendor-fault-recovery-mindcluster-26.2.1.md#43-从-api-到文件再到进程)检查。禁止伪造注解、手写文件或手动递增计数。

## 5. 故障期间怎么看结果

按[真机测试步骤](../development/job-recovery-testing-zh.md#2-真实昇腾集群)在隔离环境做受控演练。日常运行只需观察，控制器自动处理已配置的事件。

```bash
kubectl -n train get jobs.batch.volcano.sh demo -w \
  -o custom-columns='PHASE:.status.state.phase,SCOPE:.status.recovery.scope,VERSION:.status.version,RETRIES:.status.retryCount'
```

另开终端查看 `kubectl -n train describe jobs.batch.volcano.sh demo` 及 `kubectl -n train get events --sort-by=.metadata.creationTimestamp`。快速动作可能在两次查询之间清空，保留 watch 和故障前基线。

| 观察 | 如何判断或处置 |
| --- | --- |
| `RecoveryStarted` 后出现 `RecoveryCompleted` | 检查目标 Pod UID、目标外容器 ID、Job 版本及 PodGroup UID。完成时 `status.recovery` 清空。仍须另查检查点和训练进度 |
| `AttributionPending` | 按消息检查分片同步与冲突、设备名、分配注解、发生时间、Node Ready、节点创建时间和 InternalIP 与 Pod HostIP。该告警不会取消独立的 `PodFailed` 规则 |
| `RecoveryBlocked` | 按 Event 消息查模板、UID、节点可达性、重试余量、reset 属主和校验值。明确失败未授权时不会自动扩大到整组 |
| 有告警但没有动作 | 核对当前设备身份、时间、分片权限和事件订阅。控制器重启后首次 LIST 也核对本次分配区间。静默超过 360 秒仍可归属，发生在本次分配前的记录不触发。不要手动刷新或清空汇总 |
| 新副本 Pending | 查 Pod 事件、资源、队列、污点、亲和性、卷和镜像。补资源或按平台现有策略调度。未全绑定不会发局部通知 |
| 新 Pod 已分配，ClusterD 仍显示旧记录 | 对照新 UID 和真实分配。无需等待旧分片清除。若仍被分到真实坏卡，平台按设备或节点隔离流程处置。不要循环删 Pod |
| 全部 Running 但训练无进展 | 检查 TaskD 文件和进程、DNS、HCCL、共享存储和加载日志。没有新信号时 Volcano 不会按进度超时再次恢复 |

**停止与回滚**　先停止提交新作业，通过正常的 VCJob 终止流程结束实验，确认 Pod 已退出、应用停止写入、PodGroup 和专用目录已清理，再清理测试对象。可用 `kubectl -n train delete jobs.batch.volcano.sh demo --cascade=foreground --wait=true` 删除已确认可结束的测试作业。勿删除共享 PVC。仅在专用实验结束后移除本例单写策略。回滚前排空依赖恢复的作业，再恢复两处门控和原 Helm 版本。不要直接删除 CRD 或在仍有训练作业时卸载设备插件。
