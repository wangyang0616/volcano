# VCJob 与 MindCluster 26.2.1 故障快恢对接详设

[公共策略与幂等处理](./multi-vendor-fault-recovery.md) · [用户使用约束与来源](./multi-vendor-fault-recovery.md#13-用户使用约束与来源) · [联合验收](./multi-vendor-fault-recovery-acceptance.md) · [与 MindCluster v26.2.1 的能力对照](./multi-vendor-fault-recovery-review.md#与-mindcluster-v2621-的能力对照)

[社区提案](./vcjob-recovery-proposal-zh.md) · [用户手册](../user-guide/how_to_use_job_recovery_zh.md) · [CPU 与昇腾测试手册](../development/job-recovery-testing-zh.md)

**首接方案**　Volcano 从 ClusterD 读设备故障，从 Device Plugin 回写的 Pod 上读实际分配，在已有 Job worker 内决定重建范围。Volcano 复用原生 reset 通知。进程由原版 TaskD 自行管理，训练工作负载按其现有方式使用检查点。Volcano 不替换或扩展容器内逻辑。

**与原厂安装条件的差异**　[ClusterD 安装文档](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/05_developer_guide/00_installation_deployment/00_manual_installation/06_clusterd.md#L6)要求先启动 Ascend Operator。本设计只消费设备汇总，省去 Operator 是本分支的集成选择。需要分别实测组件启动、选主、汇总变化与长期运行。若分片不可用，独立的 `PodFailed` 路径仍可单独验证，不能据此认定设备告警路径通过。

**无卡验证结论**　[实验记录与复现方式](./experiments/fault-recovery/README.md)覆盖了原版 Manager 插件、PyTorch Agent 方法、设备事件队列、无 AscendJob CRD 的两个 informer、真实 Kubernetes 权限冲突及两进程 CPU 计算。已复现通知被吸收、重复触发和 Manager 重建后重放。控制面单写只能消除重复的 API 更新。原生组合能否可靠续训必须由 A3、A5 分别证明。

**边界**　不增加训练侧协议、辅助进程、回调、镜像补丁、进度回报或检查点选择逻辑。已有环境缺少 TaskD 启动、组网、文件挂载或原生续训能力时，明确标记不支持的路径。只启用 Job 的作业无需 Pod 级 TaskD 协议。

**先做最小联调**　用两台训练节点和一台备用节点。对接最容易卡在三个地方。第 3.2 节检验同名 Pod 的设备归属，第 4.3 节检验无选卡注解时首次文件同步，第 4.4 节说明 TaskD 的进程管理边界。第 6 节给出 Volcano 改动位置，第 7 节给出两条执行链和交接条件。

**分区恢复的实现进度。** [Job worker](../../pkg/controllers/job/job_controller_recovery_actions.go)依据 VCJob 的逻辑分区展开目标，[插件校验](../../pkg/controllers/job/plugins/ascend/ascend.go)允许分区布局，[通知入口](../../pkg/controllers/job/plugins/ascend/reset.go#L103)处理两种局部动作。原厂对照仍按原生 Pod、Job 记录。A3、A5 真机续训待验收。

## 1. 版本、责任和替代关系

| 核查对象 | 固定版本 | 用途 |
| --- | --- | --- |
| MindCluster | 官方 [v26.2.1](https://gitcode.com/Ascend/mind-cluster/tree/v26.2.1) 注解标签 `da1a05c885a721134397516790d27ae20cd8aba9`，解引用到 [9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb](https://gitcode.com/Ascend/mind-cluster/commit/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb) | 官方远端没有同名 `release-26.2.1` 分支。本篇所有昇腾源码链接均定位到该发布提交 |
| Volcano | 实现分支快照 `87ecaeaf9`，早期设计 `72f73da86`，代码基线 `01dd1ff0b`。另核对 [上游快照 ad94316f0](https://github.com/volcano-sh/volcano/commit/ad94316f0c420614c3e0108453148d271d79407e) | 第 6 节保留开发前对照。当前实现已加入 Pod 和命令的 UID 检查。仓库 [third_party/mindcluster](../../third_party/mindcluster/README.md) 是早期 vNPU 依赖，本特性不引用 |
| 证据范围 | 已完成静态调用链、消息格式和样例校验 | 没有据此认定原版镜像已通过无 Operator、无 NodeD 的联调，也没有恢复时间实测值 |

下文“原版”指上述提交可见的行为。“约定”指 Volcano 管理面的设计要求。分支当前可运行范围见[使用步骤](../user-guide/how_to_use_job_recovery_zh.md)。`train/demo` 表示命名空间和 VCJob 名。首接优先验证 Atlas A3 和 A5，两组各自使用独占整卡、固定副本数（标准用例 8 个 worker）、每个 Pod 由一个训练容器申请 NPU，可另带辅助容器、每 Pod 同样的 P 个进程。使用 PyTorch、静态 torchrun rendezvous 和共享持久存储。不同作业允许共用节点的不同整卡。产品与训练版本须逐组合验收。

### 首接产品与设备身份

A3 和 A5 并列验收，下表采用 v26.2.1 的默认公开资源名。代码将 [Ascend950 前缀归入 Ascend910A5](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/api/default_name_v2.go#L9)。A5 对应发布文档的 Ascend 950PR/950DT 系列，具体 SKU 须分别核对 [Job](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L88) 和 [Pod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L129) 支持表。两组均先验证固定规模 PyTorch。记录硬件形态、每机可用 NPU 数、驱动、固件、CANN、TaskD 和 MindIO 版本，不能跨产品共用结论。

| 平台 | 训练资源 | ClusterD 设备字段 | Pod 设备配置注解 |
| --- | --- | --- | --- |
| Atlas A3 | `huawei.com/Ascend910` | `huawei.com/Ascend910-Fault`、`huawei.com/Ascend910-Unhealthy` | `ascend.kubectl.kubernetes.io/ascend-910-configuration` |
| A5 | `huawei.com/npu` | `huawei.com/npu-Fault`、`huawei.com/npu-Unhealthy` | `ascend.kubectl.kubernetes.io/ascend-npu-configuration` |

资源名取自[跨代配置](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/03_basic_scheduling/07_Intergenerational_upgrade.md#L69)，设备字段见[ClusterD 协议](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/04_clusterd/00_cluster_resources.md#L35)，配置键见[常量](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/api/default_name.go#L9)和[写入分支](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L1026)。按节点型号和实际注册资源匹配。不同代际各自用同型号的备用节点。切换平台时不将原生选卡或拓扑策略注解复制到目标 VCJob。

**A5 的设备归属必须单独核实。** 原版[物理设备命名](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L532)使用物理 ID。[普通分配映射](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L563)可直接返回 kubelet ID。在不使用选卡注解时，[容器可见设备](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L1304)可转为逻辑 ID。[生成配置](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L938)时又会按逻辑 ID 查物理 ID，且 [GetDeviceIP](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L873) 对 A5 可返回空字符串。不能用设备 IP 或数字后缀相同证明归属。逐次对照 PodResources、`kltDev`、`AscendReal`、配置中的 `server_id` 与 `devices[]`、容器实际可见设备及 ClusterD 的 `npu_name`。用受信设备清单证明本轮映射，无法唯一归属则 `AttributionPending`，拒绝据此删除。禁止按数字碰巧相同猜测，或要求训练脚本补报映射。

**拓扑差异单列。** A3 普通路径和 A5 普通路径先对照 Job 与 Pod 的直接效果。原生超节点可能扩大到同一故障域。[A5 专用判断](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job_v2.go#L33)还要求调度策略为 `chip8-node8-ra64-sp`，不能按代际一概套用。满足对应注解和升级条件时，原生[计数分支](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule_v2.go#L51)配合[成员选择](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job_v2.go#L258)可分阶段扩大到 TP 块、逻辑超节点和整组。Volcano 不引入这些专用调度算法。普通路径验收通过也无法证明具备相同的拓扑恢复能力。

### 与原图编号的对应关系

下图沿用 [MindCluster v26.2.1《断点续训》图 1](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/00_feature_description.md#L44)的布局和编号，展示 Volcano 首接昇腾时的部署关系。蓝色圆点标识组件，编号不表示执行顺序。ConfigMap 一栏按数据用途区分三类对象，箭头表示读写方向，实际访问均经 Kubernetes API。

![按 MindCluster 原图编号展示 Volcano 对故障快恢各组件的集成和替换](./images/job-recovery/06-mindcluster-recovery-architecture.svg)

| 原图编号 | Volcano 方案如何处理 |
| --- | --- |
| ① Ascend Device Plugin | 集成原版节点插件，向 kubelet 注册设备，上报设备状态，提供分配信息并同步 reset 文件。关闭定制选卡 |
| ② NodeD | 不引入。节点隔离与解除、节点硬件、网络和存储诊断由集群平台负责 |
| ③ Volcano | 原图包含控制器和调度器。现由 VCJob 的 Job worker 接管专项 rescheduler 的范围选择、重建和通知，社区 Scheduler 沿用标准调度，kubelet 在绑定节点分配设备 |
| ④ Ascend Operator | 不部署。含局部步骤时 `ascend-recovery` 提供作业身份，`svc` 与 `hcclrank` 提供网络和 rank 注解。未接管完整 RankTable 生成 |
| ⑤ ClusterD | 只读取其设备故障分片。原版在无 Operator 时能否稳定运行仍待验证 |
| ⑥ TaskD | 沿用训练镜像里的原版进程管理。局部通知经 ③ → reset ConfigMap → ① → 节点文件 → ⑥ 传递。纯 Job 策略不走这条链路 |
| ⑦ MindIO | 原图使用 TTP 临终保存。本方案首接验证 ACP 与现有共享检查点的读写，不包含 TTP 临终保存能力 |
| ⑧ 训练代码 | 保留既有启动、保存与加载逻辑。是否实际续训用已有训练日志和检查点验证 |

### 原生职责与替代关系

![MindCluster 训练重调度的原生调用链](./images/job-recovery/00-mindcluster-native.svg)

**原生怎么恢复。** 以普通固定规模训练为例，Device Plugin 发布节点设备信息，ClusterD 处理故障等级并输出分片。Ascend-for-Volcano 的重调度逻辑结合故障、作业角色、策略上限及拓扑选择成员。Job 级重调度销毁整组训练容器并重新调度。Pod 级只替换选中成员，保留健康容器，TaskD 可以协调所有训练进程重启。训练环境按原流程加载检查点。Ascend Operator 承担哪些身份和组网工作取决于作业类型，不能把所有 VCJob 都视为 AscendJob。

**通知的发起者发生了变化。** 原生调度会话关闭前会检查待调度成员数、模式和去重标志，满足条件后处理 reset。Volcano 由同一 Job worker 先记录恢复范围，再核实旧实例退出及新组全部绑定，按动作键更新一次配置。两者的触发时间和升级规则不同，详见 [reset 协议](#42-重置-configmap-的逐字节协议)和 [C01–C07](./multi-vendor-fault-recovery-review.md#恢复范围和自动回退)。

![原版保留、职责接管和标准调度替代](./images/job-recovery/01-mindcluster-comparison.svg)

本分支的[事件仲裁](../../pkg/controllers/job/job_controller_recovery.go)、[恢复执行](../../pkg/controllers/job/job_controller_recovery_actions.go)和[昇腾实现](../../pkg/controllers/job/plugins/ascend/)是核对实际行为的入口。下表源码链接用于追溯原生侧。

| 原系统承担的工作 | 原版查证位置 | 本方案的接手者与边界 |
| --- | --- | --- |
| 设备分配、故障上报、重置文件同步 | [Device Plugin 更新循环](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/manager.go#L503) | 保留节点 DaemonSet，关闭定制分配，Volcano 不访问 kubelet socket、不选卡 |
| 故障处理和分片发布 | [ClusterD 注册与启动](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/main.go#L83)、[报告循环](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/resource/report.go#L51) | 保留 ClusterD。Volcano 只读已处理的设备视图，独立处理 PodFailed |
| 构造训练环境、组网 | [Operator 注入变量](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-operator/pkg/controllers/v1/env.go#L173)、[VCJob 生成 RankTable 的判断](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-operator/pkg/ranktable/plugins.go#L216) | `ascend-recovery` 按需补齐原生作业身份，svc 维护组网，hcclrank 提供 rank 注解。首接不生成完整 RankTable |
| 选择删除对象、升级范围、调度后更新重置计数 | [原重调度器](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L157)、[调度会话关闭](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/factory.go#L557)、[更新重置对象](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/job.go#L453) | 只参考外部行为。生命周期策略决定范围，Job worker 独占操作。标准队列、Gang、NodeAffinity 决定节点，不复制拓扑树、选卡、强删或会话钩子 |
| 退出、拉起和加载 | [TaskD Agent](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/agent/pt_agent/pt_agent.py#L60)、[MindIO ACP](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/acp/python_whl/mindio_acp/mindio_acp/acc_io/acc_io.py#L36) | 原版 TaskD 和既有训练环境处理。Volcano 不操作容器中的进程和检查点 |

**长期架构边界。** 不引入 NodeD、Ascend Operator、AscendJob CRD、Ascend-for-Volcano 及其专用重调度器。

`DeviceUnhealthy`、进程级在线恢复、热切、弹性、虚拟卡均不作为本次前提或验收结果。

![替代后的模块和对象交互](./images/job-recovery/02-controller-architecture.svg)

## 2. 启动前提与部署改动

### 2.1 先证明 ClusterD 能独立提供设备视图

1. 原版 [initK8sServer](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/main.go#L238) 创建 Kubernetes、Volcano 和 Operator 客户端。[CheckVolcanoExist](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/kube_client.go#L185) 对 scheduling.v1beta1 PodGroup 做探测，按特定错误判断。需要先装社区 VCJob 和 PodGroup CRD，检查真实读权限。仅看到探测返回 true 不足以证明权限齐备。
2. [newOperatorClient](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/operator_client.go#L35) 构造版本化客户端，未在此验证 AscendJob 资源存在。[主流程](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/main.go#L83) 在 CM、Pod/Node、PodGroup 之后分别异步启动 [ACJob](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/informer.go#L846) 和 [VCJob](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/informer.go#L899) informer。前者可能持续 list 失败并停在自己的缓存同步。必须独立观察该错误、Pod/Node 同步、设备报告及重启后重列。部署验收失败时不开放相应设备故障源。运行中来源不可用时暂停该来源的触发，不影响独立的 `PodFailed` 规则。Job webhook 不探测 ClusterD，不用节点原始 CM 冒充其结果。

   在模拟 API 对 AscendJob LIST 返回 404 时，VCJob informer 仍完成同步并收到 Add。原版 CM informer、校验、设备故障中心处理、还原、分片和写入函数也可工作。实验同步驱动处理函数，跳过周期调度、选主及真实部署。上线应分别检查健康→故障→恢复的内容变化、VCJob/PodGroup 缓存及 404 重试开销，不能以容器存活或聚合时间是否周期推进为唯一就绪判据。若实际启动强依赖该 CRD，登记此版本不兼容，不追加 Operator。
3. [addJobFunc](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/main.go#L139) 将 VCJob 接给统计逻辑，作业信息主要经 [PodGroup 与 Pod 收集](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/jobv2/collector.go#L25) 进入。[PodGroup](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/podgroup/pg_util.go#L33) 和 [Pod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/pod/pod_util.go#L30) 都读取控制属主 UID。两者的 controller owner 必须是同一个 VCJob。重建 PodGroup 时 Job UID 不变，旧组和新组由 Volcano 自己定界。
4. ClusterD 的故障归属只使用设备报告。节点缺报、网络异常和公共故障均不可推断为全节点设备故障。首接不订阅 ClusterD 的进程控制服务，不要求它回调 Volcano。

### 2.2 节点配置

以 [普通清单](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/build/ascendplugin.yaml#L122) 为基础，保留驱动、设备插件注册目录和 `/var/lib/kubelet/pod-resources`。参考 [另一份清单的卷](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/build/ascendplugin-volcano.yaml#L154) 和 [宿主目录](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/build/ascendplugin-volcano.yaml#L200)，只增加所需共享目录。以下为**待联调配置差异**，不是可单独部署的清单。

```yaml
# Device Plugin DaemonSet，摘录
args:
  - "device-plugin -volcanoType=false -presetVirtualDevice=true -hotReset=-1 -logLevel=0 --enable-healthz=true --healthz-address=11251"
volumeMounts:
  - name: reset-config-dir
    mountPath: /user/restore/reset
volumes:
  - name: reset-config-dir
    hostPath:
      path: /user/restore/reset
      type: DirectoryOrCreate
```

- [参数与校验](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/main.go#L56) 中 `volcanoType` 选择设备插件的分配协议，`schedulerName: volcano` 选择 Pod 调度器，两者独立。禁用动态切分、共享和训练离线热复位，使用非 Edge 的 Kubernetes 部署。不能把整机分配成功当作部分卡成功。
- [handleDeviceInfoUpdate](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/manager.go#L503) 调用 `syncCM`、`updatePodAnnotation`、`notifyToK8s` 和 `useVolcanoNotify`。[useVolcanoNotify](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/manager.go#L1041) 的入口检查 Edge 和 K8s 客户端。[910 SyncCM](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascend910.go#L145) 通过 once 初始化后启动同步，紧随其后的 `GraceTolerance` 才检查 `GraceToleranceOn`。这是关闭定制分配和热复位仍可测试文件链路的依据。
- 在启用策略的集群限制 reset 对象与保留注解的写入人。用目标镜像的 UID、GID、umask、SELinux 和实际卷验证目录可遍历、文件只读。禁止放开整个宿主目录给训练容器。若安全策略禁止本作业专用 hostPath，当前文件链路不兼容，不能以挂载整个根目录绕过。

## 3. 从设备故障到当前 Pod UID

### 3.1 两段 ConfigMap 不是同一个协议

| 跳转 | 原版对象、筛选与编解码 | Volcano 的处理 |
| --- | --- | --- |
| Device Plugin → ClusterD | [写入节点 CM](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/client_server.go#L190) `kube-system/mindx-dl-deviceinfo-<nodeName>`，标签 `mx-consumer-cim=true`，`data.DeviceInfoCfg` 为 JSON 字符串，内含 `DeviceInfo` 和 `CheckCode`。[ClusterD 筛选](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/informer.go#L453) 并[校验 DeviceInfo](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/device/device_util.go#L24) | 仅供诊断追踪。普通 Volcano worker 无需读取 kube-system 的 CM。该哈希不提供写入者身份 |
| ClusterD → Volcano | [处理后的设备信息](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/faultmanager/fault_process_center.go#L125) 经[还原与故障码合并](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/fault_utils.go#L262)、[约 800 KB 分片](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/device/device_util.go#L68)、[写入](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/resource/report.go#L176) | 在 `mindx-dl` 用 `mx-consumer-volcano=true` 列举并监听，严格匹配 `^cluster-info-device-[0-9]+$`。读 `cm.data[cm.metadata.name]`，不要读 `DeviceInfoCfg` |
| 分片 → 节点 → 物理卡 | 第一层 JSON 是以**原始 CM 全名**为键的 map。值是嵌入了 `DeviceInfoNoName` 的 [DeviceInfo](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/common/constant/type.go#L61)。[DeviceList 是 map[string]string](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/common/constant/type.go#L108) | 校验外层键与 `CmName` 一致，再去掉固定前缀得到完整节点名。按产品选取 `DeviceList[resourceName + "-Fault"]` **再次解 JSON** 为 [DeviceFault 数组](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/common/constant/type.go#L22) |

**A3 的 Kubernetes 资源别名。** 平台可以[为控制器指定一个额外资源名](../user-guide/how_to_use_job_recovery_zh.md#34-可选的-a3-资源别名)。[昇腾插件](../../pkg/controllers/job/plugins/ascend/ascend.go)只在识别容器 limits 时把别名映射到 `huawei.com/Ascend910`。保留 Pod 模板和实际调度资源名，按上表的标准协议校验分配并匹配 ClusterD。默认 A3 和 A5 继续有效，同一容器同时申请默认名和别名时拒绝恢复。公共策略、Webhook 和调度器无需感知别名。

**上游约束。** v26.2.1 的 [Device Plugin](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/next/devicefactory/customname/public_name_config.go#L204) 会改写节点设备表中的键和值。[ClusterD](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/fault_utils.go#L377) 按内置名称查找设备记录。用两者的原版转换函数串联模拟同一张故障卡，默认 A3 输出包含 1 张故障卡，仅将资源名改为 `lab.example/accelerator` 时输出为 0 张。定制设备插件须保留标准故障键、物理卡前缀和分配注解。Volcano 不扫描其他注解或直接消费节点 CM。上游已丢失的故障无法靠资源别名恢复，独立的 `PodFailed` 规则仍按实际 Pod 状态执行。

以下缩减样本使用 A3 资源名。A5 另按第 1 节键名回放，检查 `npu` 前缀及该节点的实际映射。名称、UID、时间和故障码为合成数据，`DEAD` 只用于演示字段关联。外层 YAML 的块标量保留内层 JSON 转义。

```yaml
metadata:
  namespace: mindx-dl
  name: cluster-info-device-0
  labels:
    mx-consumer-volcano: "true"
data:
  cluster-info-device-0: |-
    {
      "mindx-dl-deviceinfo-npu-03": {
        "CmName": "mindx-dl-deviceinfo-npu-03",
        "UpdateTime": 1796176799,
        "DeviceList": {
          "huawei.com/Ascend910-Unhealthy": "Ascend910-2",
          "huawei.com/Ascend910-Fault": "[{\"fault_type\":\"CardUnhealthy\",\"npu_name\":\"Ascend910-2\",\"fault_handling\":\"RestartBusiness\",\"fault_level\":\"RestartBusiness\",\"large_model_fault_level\":\"RestartBusiness\",\"fault_code\":\"DEAD\",\"fault_time_and_level_map\":{\"DEAD\":{\"fault_time\":1796176798123,\"fault_level\":\"RestartBusiness\"}}}]"
        }
      }
    }
```

**新鲜度和重放约定**

- [节点上报](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L396) 允许内容不变时跳过约五分钟内的写入，`UpdateTime` 为 [Unix 秒](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L437)。[故障时间](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/common/fault_code.go#L1543) 取告警时间，为零时该路径使用 Unix 毫秒，另有 [未知时间](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/common/constant/constants.go#L104)。[ClusterD 循环](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/resource/report.go#L113) 会再次请求全量上报。不能用 5 秒分片刷新或 resourceVersion 作为硬件故障发生时间。
- **时间单位按报告路径核实。** [Device Plugin 卡死事件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/hangdetection/hang_detector.go#L355)在产生时用 `Unix()` 秒。不得将任意非零告警原值统一解释为毫秒。回放时保留原值、源路径及转换证据，无法确认单位时按下述无可靠时间规则处理。
- **汇总的 UpdateTime 不是心跳。** [收集队列去重](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/collector/cm_collector.go#L63) 调用 [IsSame](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/common/constant/methods.go#L130)，比较业务字段，忽略 UpdateTime。[已处理数据相等时](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/cmmanager/configmap_manager.go#L67)也不替换旧副本。[还原函数](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/fault_utils.go#L285)保留缓存时间并[重建故障数组](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/faultdomain/fault_utils.go#L328)。无卡实验输入时间 401、701、1001，内容均健康，汇总三次均为 401。等两次递增的健康时间可能永远不能清除。
- 首次 LIST 和后续更新使用相同的归属判据。所有分片的初始事件处理完再唤醒作业。首次发生时间须晚于当前 Pod 的 `max(StartTime, PodScheduled)` 加 5 秒，已退出容器的上界为退出时间加 5 秒。校验未来时间和样本顺序，不设 360 秒的年龄上限。分片冲突、时间不可信或分配证据不足时报告 `AttributionPending`，不得据此删除。
- 监听 add/update/delete，按分片 UID 替换本地贡献，按节点合并。键相同且内容相同去重。冲突、缩容遗留空串、短时缺片或解码失败只使相应视图待核实。完整 list 后仍须核对来源时间。分片没有全局事务号，跨片冲突不触发删除或清除。
- 将逗号分隔的 `fault_code` 规范化为有序集合，逐码关联 `fault_time_and_level_map`。物理故障和分配区间只作 informer 索引，不设持久化故障清单。换主后重建内存视图，保留源报告中可核实的发生时间。若上游跨重启将同一故障的原始时间改写到新分配期内，仅凭当前快照无法还原历史。

**故障清除只影响候选和去重。** 以下区间仅供判断未提交的硬件候选是否仍有效、相同故障是否复发。Job worker 执行已提交动作时不读取区间作为通知、完成或回退条件。旧报告持续存在时不要求用户刷新分片。

| 输入 | 区间与写入规则 |
| --- | --- |
| 初次确认 | 物理键取来源、Node UID、资源、物理卡、故障类型与码。在内存索引记录区间开始、可信发生时间、最高源时间和受影响绑定。相同物理键持续为故障时，即使告警时间被重写也不重开。不同码仍须独立证明在本次分配期内发生 |
| 反复收到旧值 | 相同源时间和内容不推进，时间倒退不覆盖，新时间仍带同码只延长区间。重列或换主后，可核实的本次分配期内故障仍可触发。原始时间早于新 Pod 分配期的记录不重放 |
| 确认故障区间结束 | 同一 Node UID 的完整可信更新，源时间晚于最后故障样本。`-Fault` 是有效数组且已移除原码，目标不在对应的 `-Unhealthy`、`-NetworkUnhealthy`、`-Recovering` 及隔离集合中，设备身份可核实。例 `-Fault="[]"` 且健康字段一致。重读最新分片与节点身份排除并发冲突后即可关闭，记录清除水位。无需等待第二个递增时间。仅缺键、空串、数组解码失败、时间相同内容冲突或计时器到期均不算 |
| 同卡重新分配 | Device Plugin 与 kubelet 决定设备是否可分配。A 的旧记录不能归到 B。B 复用该卡时，按第 3.2 节核实本次分配，无需观察到清除。区间仍打开时仅抑制旧故障重放。缺少清除且不能独立证明同码复发时，可能漏报本次复发 |
| 旧值持续或字段冲突 | `-Unhealthy` 为空但 `-Fault` 仍保留旧码、来源不一致时，保留区间和高水位，仅将该故障候选标为待核实，不据此启动新动作或阻塞当前编排。静默不证明健康，也不证明存在隔离冲突。已清的稳定视图不因时间不变重新变成故障 |

**现场定位顺序**　按节点对照 `kube-system/mindx-dl-deviceinfo-<node>` 的 `DeviceInfoCfg.DeviceInfo`、所有聚合分片中同一 `CmName` 的 `UpdateTime/DeviceList`、Pod 分配与 kubelet 可分配量。[设备侧](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascend910.go#L666)分别写入可用、恢复中、不健康及故障数组。原始内容仍旧先查设备状态、故障缓存和写入错误。原始已清而汇总仍保留旧码，查 ClusterD 收集、各故障处理器、选主和写失败。内容都正确但时间不动，先考虑正常去重。两边都已清还反复重建，再查消费端水位、Pod 绑定和两路事件。原始 CM 由运维按需只读核对，不给常驻 Job worker 增加 kube-system 权限。

**故障前绑定。** 从受保护的分配信息建立 `JobUID/version/task/index/PodUID → NodeUID/physicalIDs/observedAt` 索引。失败后留到仲裁结束。迟报须有可信发生时间落在旧分配区间内，考虑时钟误差后仍不能跨到 B。不能只靠同名、时间接近或当前 PodResources 认领。换主丢失归属证据时，不从已消失的 A 推断 B 也要重建。已提交动作仍从 Job 状态继续。

按[官方分级定义](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/04_clusterd/00_cluster_resources.md#L37)制定首接映射。优先 `fault_handling`，空时读 `fault_level` 和 `large_model_fault_level`。三者是同一对象的兼容字段，非空且互相冲突时重查。多码合并后的对象级别和单码详情允许不同。

**和原生判定的差异**　原生普通卡故障分支使用[任务用卡与不健康卡求交](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/task.go#L115)。v10 用同一节点、同一资源、同一完整报告里的不健康卡清单与当前可信分配求交，再用同卡明细决定处理方式。禁止跨时刻拼装。必须用 C08 逐类比对 `-Fault`、`-Unhealthy` 和当前分配。需要重启的旧明细与健康清单冲突时冻结该设备触发并复查，不能只凭陈旧明细删除新 Pod。`NotHandleFault` 只出现在明细、卡未列为不健康时可正常忽略。另有独立、已确认的 `PodFailed` 时仍按其策略处理。

| 设备事实 | 首期处置 |
| --- | --- |
| `CardUnhealthy` 且 `RestartBusiness` 或训练场景 `RestartRequest` | 同一物理 ID 同时命中不健康清单与当前成员的有效分配，生成 `PodFaultDetected`。设备健康由 Device Plugin 上报，Job worker 不对节点追加限制 |
| `SeparateNPU`、`ManuallySeparateNPU` | 同卡明细与不健康清单一致，且故障发生时确实被当前训练成员占用，才产生候选。仅禁止新分配、只有隔离清单或卡已空闲时不删 Pod |
| `RestartNPU`、`FreeRestartNPU` | 记录复位责任与结果。首接不发设备复位命令，未证明与复位互斥时不主动触发此链 |
| `NotHandleFault`、`SubHealthFault`、`PreSeparateNPU`、未知级别 | 忽略无需处理项，其余只观测。不得将未知值升级到 Job |
| `CardNetworkUnhealthy`、`NodeUnhealthy`、`PublicFault` 或缺少卡号 | 首个硬件映射只开放经过验证的卡故障。其他类型保留证据，单独验证影响域后才能开放。独立的 `PodFailed` 仍可匹配 |

无明细的清单命中、字段矛盾或 A5 编号无法唯一还原时，重列并复核故障归属，不把沉默解释为清除。单独的 `NotHandleFault` 不触发。同一卡同一时刻多码合并按原厂有效处理级别和复位互斥约束判定。一次 Job 调和合并全部受影响 UID，先对每个目标验证再按主设计 3.1 提交。正在处理的未清故障与新的独立故障分别登记。C08 对任何原生可处理而该映射未覆盖的样本保留差异记录。

### 3.2 分配证据与同名替换

原版 [ListAndWatch 构造](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L207) 与 [Allocate](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L1312) 有多条分支。`UseVolcanoType=false` 时不进入 `useVolcano`，从 kubelet 请求的设备 ID 建立容器响应。即使打开定制模式，某些整机请求也会跳过该分支，故在硬件与训练布局允许时还要测部分卡。后续关联按以下链路完成。

1. [GetKltAndRealAllocateDev](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L656) 从 [PodResources List](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/pod_resource.go#L130) 按命名空间和名称匹配活动 Pod，再核对资源名。[普通模式映射](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L563) 返回 kubelet ID。仍可能由 [Downward API 路径](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go#L585) 覆盖，因而禁止模板将 `ASCEND_VISIBLE_DEVICES` 指向预选卡注解。
2. [updateSpecTypePodAnnotation](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/manager.go#L1205) 已见 `AscendReal` 就跳过写入。[AddPodAnnotation](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L1001) 排序并写 `huawei.com/kltDev`、`huawei.com/AscendReal`，成功生成配置时同时写设备详情。配置生成可以失败，不能保证后续自动补齐。
3. [getConfigAnno](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L969) 将 `pod.UID` 放入 `ServerID`，[GetPodConfiguration](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/common/common.go#L503) 生成 [Instance](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/common/proto.go#L142)。此处 `server_id` 是 Pod UID。不能按 HCCL 表中的同名字段解释为主机 IP。[ClusterD 自身也从配置读 devices](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/pod/pod_util.go#L86)。
4. [写注解请求](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/client_server.go#L49) 的 [StrategicMergePatch](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/kubeclient.go#L187) 按名称提交，未带 UID test。模板不得预置受保护的分配信息。由部署侧 RBAC 和 Kubernetes 准入策略限制写入身份，拒绝配置内 UID 或节点信息不符的更新。无法保证来源可信时不启用该设备故障源。只缺配置时允许设备插件保留原有写入行为，但禁止将不完整数据作为破坏性操作证据。

与上例关联的 A3 Pod 摘录如下。`pod-a` 等均为测试别名。真实集群使用 API 返回的 UID。

```yaml
metadata:
  namespace: train
  name: demo-worker-3
  uid: pod-a
  ownerReferences:
    - {apiVersion: batch.volcano.sh/v1alpha1, kind: Job, name: demo, uid: job-u, controller: true}
  labels:
    volcano.sh/job-name: demo
  annotations:
    volcano.sh/job-version: "7"
    huawei.com/kltDev: Ascend910-2,Ascend910-3
    huawei.com/AscendReal: Ascend910-2,Ascend910-3
    ascend.kubectl.kubernetes.io/ascend-910-configuration: |-
      {"pod_name":"demo-worker-3","server_id":"pod-a","host_ip":"10.0.0.3","devices":[{"device_id":"2","device_ip":"192.0.2.2"},{"device_id":"3","device_ip":"192.0.2.3"}]}
spec:
  nodeName: npu-03
  containers:
    - name: trainer
      resources:
        limits: {huawei.com/Ascend910: 2}
```

**约定的反向索引**　`(Node UID, resourceName, physicalID) → (namespace, Job UID, version, task, index, Pod UID, observedAt)`。从 Pod informer 维护增删，按 Pod UID 清理旧贡献，按同名新 UID 重新校验。故障和分配两端都能唤醒 worker。读最新 Pod/Job/Node 后检查以下条件。

- controller owner、版本、task/index、节点名、Node UID、配置中的 Pod 名和 UID 必须对应到同一轮。A3 样本按 [整卡命名](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L532) 和 [故障 npu_name](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L817) 解析 `Ascend910-2` 为 2。三个设备集合经验证归一到物理 ID 后必须一致、无重复，数量等于申请值。 [A5 转换](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L927) 依赖逻辑与物理 ID 对应关系，按第 1 节验证。
- 样本期望命中 `job-u/7/worker/3/pod-a` 一次。同节点仅占用 4、5 的另一个 Job 不命中。若实例已换成 `pod-b`，旧配置即使被写到新 Pod 也应拒绝。PodResources 的关联键本身没有 UID，仍须验证同名快速复用下旧资源记录消失与新分配一致。按[标准调度与设备分配](./multi-vendor-fault-recovery.md#51-恢复沿用标准调度)验证坏卡不再分配，同一主机的健康卡可用。核对配置主机地址和实际调度节点，证据矛盾则 `AttributionPending`，不由控制器清空注解诱导重写。
- 业务容器失败走独立路径。无设备证据时不推断坏卡。两种输入相撞按公共设计第 3 节裁决，不能因为设备信息迟到丢失一个有效的 `PodFailed`。

## 4. VCJob 启动与 TaskD 对接

### 4.1 插件依赖与原生运行前提

**插件选择和恢复授权分开。** Volcano 新增 `ascend-recovery` 作业插件。用户写一个插件名即可接入昇腾，在 Job 或 Task 的 `policies` 中声明触发和回退权限。请求昇腾资源、单独使用 `svc` 或 `hcclrank` 均不自动开启快恢。无需专用调度器、独立控制器或新 CRD。

**Webhook 按需补齐依赖和默认角色。** [patchDefaultPlugins](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go) 复用 [JobOnly](../../pkg/controllers/job/recovery/policy.go) 判断生效的 `Recover` 规则是否只重建整组。纯 Job 跳过下表，保留用户和其他框架的插件配置。局部恢复以及仅启用插件但未声明 `Recover` 的兼容路径沿用下表。Webhook 不查设备、镜像或集群状态。

| 用户提交的插件 | 默认化的增量 |
| --- | --- |
| `ascend-recovery` | 补 `svc: ["--publish-not-ready-addresses=true"]` 和按 Task 名匹配角色的 `hcclrank` |
| `ascend-recovery + svc` | 补缺失的发布参数和 `hcclrank` |
| `ascend-recovery + hcclrank` | 补带发布参数的 `svc`，按下述规则处理空的 `hcclrank` |
| `ascend-recovery + svc + hcclrank` | 补缺失的发布参数，按下述规则处理空的 `hcclrank` |

使用一个训练 Task 模板且 `hcclrank` 缺省或参数为空时，`worker` 和 `master` 使用原有默认值，其他名称（包括省略名称后生成的 `default0`）自动补 `--worker=<Task 名>`。用户显式配置的角色中只要有一个匹配该 Task 即可。

按完整选项名识别显式参数，保留用户设置，包括显式 false 和 `--disable-network-policy=true`。重复默认化结果相同。各插件自行处理其参数，快恢不再重复解析。`svc` 的未就绪地址发布有助于 TaskD 在训练进程就绪前连接 Manager。使用自定义网络配置时，应在部署环境验证这一点。

**Job controller 在创建资源前核实有效配置。** [公共逻辑](../../pkg/controllers/job/job_controller_recovery.go)选择实现，按 Task 和 Job 的有效规则检查步骤、训练组和预算，再由[昇腾适配代码](../../pkg/controllers/job/plugins/ascend/ascend.go)检查模板及本方案选用的协议条件。配置冲突报告 `RecoveryBlocked`，停止创建，不扣预算，不能用 `NotApplicable` 跳过。每次调和可重复核验，无需持久化结果。

- 仅启用插件时沿用普通作业生命周期。启用 `Recover` 后，使用一个固定规模的 Task 模板创建全部训练 Pod。`PodFailed → Job` 无需设备分配记录。订阅 `PodFaultDetected` 时，拒绝模板中预置的设备分配证据，并按实际 Pod 的 UID 和分配核实故障归属。
- 局部恢复或设备归属要求存在唯一申请受支持 NPU 的普通容器。设备插件的 [getDeviceFromPod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/pod_resource.go#L88) 将各容器的设备合并为 Pod 级列表。未申请 NPU 的辅助容器和初始化容器不参与定位。注入训练身份、查退出时间、核对分配和判断运行状态均使用同一个训练容器。
- 纯 Job 无需 TaskD、未就绪地址发布或局部 reset。局部恢复依赖原组的 0 号 Manager 和本作业专属的只读 reset 目录。仅有一个副本时，局部动作覆盖全组，按 `NotApplicable` 决定能否转 Job。回退到 Job 后保留原作业的插件配置。
- 部署和端到端验收确认原有镜像、TaskD 进程、挂载权限、DNS、连通性和续训能力。Volcano 不探测这些运行条件，也不为缺失条件改写训练程序。

**回调边界**

| 现有入口 | `ascend-recovery` 的工作 | 不在回调中做的事 |
| --- | --- | --- |
| [OnJobAdd](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L317) / [OnJobUpdate](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L342) | 配置已在分发前检查，两个回调直接返回，不依赖 map 顺序 | 不假定 svc 已执行，不等待 Service、实际分配或训练回报，不创建独立 watch |
| [OnPodCreate](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L522) | 含 Pod 或 Partition 步骤时给每个 worker 的训练容器补齐 `MINDX_TASK_ID`，只从已持久化的 VCJob 取 UID | 不查故障或选择节点，不改亲和性、容忍、command、args、卷、镜像或进程，不更新 reset、Job status 或 PodGroup |
| [OnJobDelete](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L263) | 插件本身不持有外部对象，回调幂等返回。终态由 worker 核对 UID 后清理受管协议对象，svc 清理自己的网络资源 | 不把一次回调等同于作业终止，不删 Pod，不触发重启。两种 Recover 均避开会拆除共享网络资源的通用删除钩子 |

**执行顺序。** [pluginOnPodCreate](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_plugins.go#L30) 遍历 map，回调时重新构造插件。`ascend-recovery` 不在内部调用另外两个插件。`svc` 会[追加环境变量](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/svc/svc.go#L120)和[追加挂载卷](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/svc/svc.go#L204)，因此不能对同一个已装配的 Pod 重跑整个插件链。重试时从原始模板重新构造 Pod，再调用一次各插件。所有回调结束后，局部恢复核对最终 Pod 中的训练容器、rank 和作业身份，网络连通性由部署验证。普通创建与恢复使用相同的模板标识和调度约束。冲突返回插件和字段路径。原模板与保留成员均不修改。

**网络资源归属。** 局部恢复默认使用 `svc: ["--publish-not-ready-addresses=true"]`。由其 [OnJobAdd](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_plugins.go#L48) 对应的 [svc 实现](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/svc/svc.go#L133) 维护 hosts ConfigMap、唯一无头 Service 与默认同 Job 入站 NetworkPolicy，[OnJobDelete](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/svc/svc.go#L159) 负责最终清理。平台已有等价策略才可加 `--disable-network-policy=true`，需验证 CNI 实效，放通 DNS、同组 9601、rendezvous、训练通信、存储及必要 API 出站。9602 为容器内连接。现有 svc 会根据 ControlledResources 跳过重复创建，也不会自动纠正已有同名 Service 的错误配置。部署时排除外部同名资源，验收核对 owner UID、selector、clusterIP=None 和实际发布开关。快恢插件不接管或修复 Service。Service 发布未就绪地址不代表 Manager 已监听。在联调中核对 EndpointSlice 的 targetRef UID、当前 IP、DNS 和原生连接重试行为。

**rank 归属。** 局部恢复补齐 `hcclrank`，让简写和显式配置生成相同的 `hccl/rankIndex`。[ClusterD 按 rank 查找 Pod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/pod/pod_util.go#L508) 时可以读取该注解。它不提供完整 RankTable，也不能替代 Pod UID 和物理设备归属校验。首接使用一个训练 Task 模板，匹配任一角色时逻辑序号均从 0 开始，没有其他 Task 的副本偏移。同名替换前后逻辑序号相同，UID 必须变化。已有模板的 `NODE_RANK`、父进程 `RANK` 和实际注册值必须与角色一致。`hcclrank` 不代为导出训练变量。

| 配置或资源 | 生成方与联调条件 | 原版消费点与限制 |
| --- | --- | --- |
| `volcano.sh/job-name`、`volcano.sh/job-version`、Pod name/UID | [createJobPod](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_util.go#L47) 生成元数据，UID 由 API Server 分配 | 前者由 [Device Plugin 按标签读取](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/common/common.go#L670)。Job 版本为整组代际，局部重建不变 |
| `MINDX_TASK_ID` | 含 Pod 或 Partition 步骤时由 `ascend-recovery` 自动设置为 `string(job.UID)`。只设 Job 时不要求也不新增此变量 | 核对实际传给 `init_taskd_manager` 的 `job_id` 与 ClusterD 使用的控制属主 UID 一致。不能拿 PodGroup UID、Pod UID 或名字代替 |
| `NODE_RANK`、`NNODES`、`NPROC_PER_NODE` | 既有环境中的逻辑序号 0…7、成员数 8、每节点进程数 P | 逐个核对原生 Agent 的注册身份，重建后相同 rank 对应新 UID |
| `POD_IP`、`MASTER_ADDR`、`MASTER_PORT` | Downward API 取当前 Pod IP。首接 [svc](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/svc/svc.go#L76) 设置 hostname/subdomain，启用 [publish-not-ready-addresses](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/svc/svc.go#L65)。按 `<Job>-<Task>-0.<Job>.<namespace>.svc`（示例为 `demo-worker-0.demo.train.svc`）解析并核对当前 rank 0 IP，核对现有环境使用的地址和 rendezvous 端口 | [Manager 监听](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/application/msghandler.go#L102) 用 `POD_IP:9601`。TaskD Proxy 从 `MASTER_ADDR` 找上游。旧 DNS 或地址不符时等待。端口不能与 rendezvous 冲突 |
| `MINDX_SERVER_IP`、`LOCAL_PROXY_ENABLE` | 配置可解析的 ClusterD 服务主机，不含端口。实际目标为 `<MINDX_SERVER_IP>:8899`。不启用本地代理 | [GetClusterdAddr](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/common/utils/utils.go#L261) 追加 [8899](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/common/constant/const.go#L271)。限制网络访问，原版拨号使用 insecure credentials |
| `TASKD_PROCESS_ENABLE=off`，不启用 `PROCESS_RECOVER` | 不写 `recover-strategy`、`ProcessRecoverStrategy`，不启用亚健康热切和进程恢复 | [Python 开关](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/manager/manager.py#L37) 控制进程恢复相关路径。[Go registerClusterD](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/manager.go#L166) 在 off 时仍尝试 profiling、网卡和压测订阅。不能因此断开全部 ClusterD 通信 |
| `--max_restarts` | 既有环境具备一致的正数余量，试验用 8，剩余值与进程重启次数仅供诊断 | [patch_launch_agent](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/adaptor/patch/torch_patch.py#L271) 会将 0 改为上限。Manager 内部余量、文件 RetryTime、Volcano retryCount 互相独立 |

**启动器的 RANK 和进程的 RANK 分开。** 核对既有 torchrun 父进程是否已有 `RANK=NODE_RANK` 的十进制值。[TaskD Proxy](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/api/taskd_proxy_api.py#L32) 和 [PyTorch Agent](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/api/taskd_agent_api.py#L33) 均从父进程环境读取 `RANK` 作为 ServerRank，缺失会落到 [默认 0](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/common/type.py#L83)。只传 `--node_rank` 会使多个 Agent 可能以相同身份注册。每个 Agent 默认连本 Pod 的 `127.0.0.1:9602`，内置 Proxy 再连 rank 0 的 `MASTER_ADDR:9601`。`LOCAL_PROXY_ENABLE` 是另一条可选链路，不关闭这个内置 Proxy。首接用独立 Pod 网络，避免 hostNetwork 下本地监听冲突。torchrun 拉起 worker 时 [另行设置全局 RANK](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/adaptor/patch/torch_patch.py#L176)。例如 P=2 时 rank 3 的 launcher 用 3，两个训练进程用 6 和 7。

除上表明确的插件职责外，其余运行参数沿用经验证的原生部署。模板检查无法通过 PodSpec 证明镜像内进程已经启动。不得要求客户为 Volcano 增加上述参数、脚本、管理接口或读写 Kubernetes 的身份。

**无 Operator 时传递训练身份。** [原厂训练示例](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/03_examples_and_verification/01_pytorch_examples_and_verification.md#L483)从环境读取作业 ID，[Operator 的通用注入路径](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-operator/pkg/controllers/v1/env.go#L173)使用其作业 UID。[ClusterD](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/pod/pod_util.go#L31)按 Pod 的控制属主 UID 归组。[当前 Volcano](../../pkg/controllers/job/job_controller_util.go#L54)设置 ownerReference，[hcclrank](../../pkg/controllers/job/plugins/distributed-framework/hcclrank/hcclrank.go#L83)只写 rank 注解。现有两条路径都没有将该 UID 传给训练进程。创建 VCJob 的准入阶段无需猜 UID。含局部步骤时，待 Job 落库后，专用插件在 `OnPodCreate(pod, job)` 中校验非空 Job UID 和 Pod 控制属主一致，将其作为训练容器的显式环境变量。初建、补位及整组重建使用相同值。同名重新提交使用新 UID。

缺少该变量时补一项，已有唯一同值的字面量则保留。重复、值不符或无法核实的 `valueFrom` 拒绝创建并指出字段，不覆盖用户声明。无需让训练进程读取 Kubernetes API。联调核对 Manager 实际的 `job_id`、父进程 rank、ClusterD 地址与目录。自动注入只填补这一项身份依赖，不能代替原版 Manager 启动或为未知部署猜测地址。

原厂 [Pod 重调度示例](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/01_configuring_fault_handling_policies.md#L104) 带 `pod-rescheduling=on` 和 `fault-scheduling=grace`。[ClusterD 会读取 PodGroup 标签及注解](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/common/utils.go#L100)，平台模式还判断键是否存在。首接只用设备视图和 TaskD 普通模式，默认不下发这组策略键，禁用竞争写入者。通过 E05–E14 验证该组合，不用空字符串模拟缺失。

**原版调用链核查。** 以下只用于识别原有环境，不是新增启动步骤。

- 训练镜像安装 TaskD wheel，按官方示例在 torchrun 启动路径导入 [taskd.python.adaptor.patch](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/adaptor/patch/__init__.py#L17)，加载配套 `libtaskd.so` 并设置 `LD_PRELOAD`。
- 仅 `NODE_RANK=0` 的容器在 torchrun 之外启动并监管独立 Manager 子进程。调用 [taskd.api](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/api/taskd_manager_api.py#L24) 的 `init_taskd_manager({"job_id": UID, "node_nums": 8, "proc_per_node": P})`，返回 false 立即报错。成功再调 `start_taskd_manager()`。[Go 入口](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/backend_api.go#L115) 进入 [长期运行循环](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/manager.go#L128)，不能同步等待其返回才启动 torchrun。Manager 退出视为局部能力丢失。
- [patch_invoke_run](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/adaptor/patch/torch_patch.py#L278) 拉起 Proxy、注册 Agent 与进程回调。[Agent](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/agent/pt_agent/pt_agent.py#L174) 上报剩余次数并等 StartAgentCode，[Manager](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/application/msghandler.go#L187) 返回剩余次数。当 Manager 记录为 0 时会采用 Agent 上报值，必须实测临界次数，不能把 0 作为可靠的全局熔断。

含 Pod 或 Partition 步骤时，Job worker 在初建 Pod 之前创建原生 reset 对象，初值为 0。随后按标准队列与 PodGroup 流程执行。原生启动和文件同步顺序需真机验证。

### 4.2 重置 ConfigMap 的逐字节协议

原版 [BeforeCloseHandler](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/factory.go#L557) 在 `SchedulingTaskNum == 0` 时调用 [updateResetConfigMap](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/job.go#L453)。它检查单 Pod 开关、会话内去重和进程模式，先 GET 已有对象再更新。

- 原生 [setSchedulingTaskNum](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/job.go#L660) 在 `MinAvailable` 与任务数不相等时设为[哨兵值 -1](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/const.go#L91)，相等时再[统计没有 NodeName 的任务](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/common/util/job.go#L186)。[会话标记](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/factory.go#L124)区分局部与整组，并保留已完成的通知。不能从“缓存中看不到 Pending”直接推断可通知。
- Volcano 不依赖上述专用调度会话，也不要求 `minAvailable = replicas`。例如 4 副本、最低 2 个时，达到调度门槛后，若第 4 个副本未绑定，`RetryTime` 仍不增加。核对所有预期副本存在、未终止、身份正确且 `spec.nodeName` 非空，且无已确认的实际分配冲突，才处理局部通知。旧故障是否清除不参与判断。缺副本、旧 UID 尚在或只满足较小的 Gang 下限时不通知。先绑定后通知，不等 Pod Ready 或训练进度。对照原生会话时刻测量差异，不宣称两者严格同步。

以下是从初始 0 变到 1 的测试向量。另由 worker 写入真实 VCJob ownerReference 和本次动作注解，更新时带原对象 UID 校验和 resourceVersion。

```yaml
metadata:
  name: reset-config-demo
  namespace: train
  labels:
    reset: "true"
data:
  reset.json: '{"RankList":[],"UpdateTime":1796176800,"RetryTime":1,"FaultFlushing":false,"GracefulExit":0,"RestartFaultProcess":false}'
  restartType: podReschedule
  checkCode: 5118691f29691dced7e9caf52a1c01f96d6be33febcf2401466a5d6b173f0bb5
```

- [TaskResetInfo](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/type.go#L291) 与 [ResetCmInfo](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/api/type.go#L7) 的顶层字段同序。按 [updateResetCm](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/job.go#L493) 语义使用空数组 `[]`，`UpdateTime` 取更新时的 Unix 秒。普通局部通知在旧值上加一，整组新初始值为 0。首接只接管自己创建且其他三个控制字段均为零值的对象。非空 RankList、非零控制字段或其他写入者出现则暂停。
- [MakeDataHash](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/common/util/util.go#L250) 对原始 Go struct 的紧凑 JSON 字节计算 SHA-256 小写十六进制。样例直接对解析 YAML 后的 `data["reset.json"]` UTF-8 字节计算，无末尾换行。`restartType` 和 `checkCode` 是同级键。不得按通用 map 排序重编码、用 null 替换空数组或把动作号塞入 JSON。
- 在原有 CM 的 metadata 增加一条受保护的 `volcano.sh/recovery-action` 注解，值为 `JobUID/version/retryCount`。不改原生 data 结构。先读 CM，再复核当前 Job 动作、属主和本次写入前提，用读取的 `resourceVersion` 一次更新注解与数据。相同键且内容合法直接返回。旧请求或更高动作键拒绝覆盖。初建、整组归零和局部递增分别按对应的 Job 版本与预算值识别。
- 响应丢失、冲突或换主先 GET。若上次已生效则复用，确认仍为旧值再按相同动作提交。无法核验、对象中途消失、UID 意外更换或发现竞争写入时停止推进，禁止补建后盲加。部署侧准入策略禁止活动期间删换该对象。动作与通知跨对象写入没有事务保证，升级前须复查，整组清理须覆盖旧 Manager。
- 混合策略下可能执行普通 `RestartJob`。若此前局部恢复已递增过计数，普通整组重启同样要在旧 Manager 退出或可靠隔离后、新 Pod 创建前按新版本归零，避免新 Manager 重读旧值。复用同一初始化函数，保留普通路径自己的版本和预算逻辑，不追加 `Recover`。纯 Job 模式和未启用的作业不创建该对象。
- [Device Plugin 写入路径](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/client_server.go#L239) 与 [ClusterD 进程恢复写入路径](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/common/utils.go#L192) 都可能更新同名对象。禁用对应模式并对受管对象限制写权限，发现其他写入停止写入。新一代仅在旧 Manager 和 Agent 全部失效后归零。局部重启期间绝不归零，Manager 判断的是“不相等”。

### 4.3 从 API 到文件再到进程

| 边界 | 原版动作 | 需要记录的独立证据 |
| --- | --- | --- |
| CM → 节点目录 | [SyncResetCM](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L122) 监听 `reset=true`，共享 Pod 事件队列。[Pod Add](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L235) 建目录并读缓存，[CM 更新](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L413) 只写已存在的目录 | 同时测先 CM 后 Pod、先 Pod 后 CM、设备插件重启。对象只存在于 API 不代表文件已到 |
| 节点目录 → 容器 | [目录拼接](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/common/file_manager.go#L156) 为 `/user/restore/reset/train.reset-config-demo`，训练容器只读挂到 `/user/restore/reset/config`。使用作业专属 DirectoryOrCreate，校验实际宿主权限 | [删除 Pod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L273) 会清理该节点的作业目录，若该节点有本作业需要保留的成员，则本批局部替换为 `NotApplicable`。以实际节点绑定为准。旧任务清理未完成时拒绝同名复用 |
| 文件完整性 | [写入函数](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L346) 先写 `reset.json` 再写 `restartType`，不落 `checkCode`。[文件操作](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/common/file_manager.go#L29) 含 O_TRUNC。两个文件没有原子切换保证 | 联调从集群外核对落盘内容和读取顺序。外部读回不能保证 TaskD 的并发读取，必须注入截断窗口测试。不得将整个 CM 直接投影当作等价实现，[Go LoadFile](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/common-utils/utils/file.go#L93) 经 [ReadLimitBytes](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/common-utils/utils/file.go#L38) 调用 [CheckPath](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/common-utils/utils/path.go#L119) 检查符号链接，[Python 安全读取](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/toolkit/validator/file_process.py#L11) 会拒绝符号链接 |
| Manager → Agent | [Pod 插件读文件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L339) 读取并解码 `RetryTime`，拒绝负数，未验证动作标记和 SHA。由 [Go 常量](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/common/constant/const.go#L439) 确定 `/user/restore/reset/config/reset.json`。[Python 常量](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/toolkit/constants/constants.py#L25) 还定义 `/user/restore/reset/config/restartType`。独立的 [Python 故障检查](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/toolkit/fault_checker/fault_check.py#L176) 有条件检查 restartType 和表版本 | 需要排查时从原有日志查看 Manager、各进程启动标识和重启计数。普通 Go 路径不能据此宣称 Python 版本门槛始终生效。首接不设静态表，训练环境不得遗留旧版本文件 |

**必须处理的过滤条件**　[节点 Pod informer](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/cur_node_informer.go#L36) 有两套 handler。普通缓存接收本节点 Pod，送给 reset 队列的 [checkPod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/cur_node_informer.go#L67) 另要求 Pod **注解**中存在 [huawei.com/Ascend910 或 huawei.com/npu](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-common/api/default_name.go#L31)。[kubelet 模式](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/pod_manager.go#L181) 同样注册这个过滤器。[入队逻辑](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/kubeclient.go#L399) 还会跳过普通 Pod Update。资源 limits、Job 标签、AscendReal 及设备配置都不等于这两个键。不能据此假定普通分配后必有 Pod Add 负责建目录或补写文件。

**首接只验证原生文件链路。** 使用现有模板提供的作业专属目录。测试先建 CM、先建目录、跨节点补位、插件重启与同名作业重建。检查初值是否可读、通知是否同步到正确目录、旧文件是否清理。禁止伪造选卡注解、循环写 CM 碰运气或通过训练进程汇报挂载情况。若原生模式无法保证交付，则该产品和镜像组合的 Pod 能力未通过。

若没走 Pod Add，Pod Delete 也可能不清目录。[CM 删除事件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L429) 删除两个文件而非目录。

### 4.4 谁触发进程重启

[Manager 注册插件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/service/plugin_handler.go#L50) 并在[同一恢复流](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/service/stream_handler.go#L60) 排序。[Pod Predicate](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L187) 和 [Handle](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L79) 有多条入口。

| Manager 所见 | 原版行为 | Volcano 约定 |
| --- | --- | --- |
| FaultRecover 已设置 | 转向 ClusterD 的 ProcessExit 指令分支 | 首接排除该模式，不能同时按普通文件协议推进 |
| Agent 0 报故障 rank | Pod 插件不选中，[Job 插件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/job/job_rescheduling.go#L104) 可令 Agent 0 退出 | Volcano 不订阅 Agent 的内部指令。提交前，若局部目标包含 0 号（含同区扩展），按 NotApplicable 处理。提交后若保留的 0 号发生已确认故障，按 Failure 评估 |
| 非零 Agent 上报故障 rank | 可在文件变化前发 ExitAgentCode 给故障 Agent、RestartAgentCode 给其余 Agent。[PyTorch Agent](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/agent/pt_agent/pt_agent.py#L137) 可杀掉原进程再拉起全部本地 worker | 原有行为保持不变。随后同一源 UID 的失败不再启动新的控制面动作 |
| 无故障 rank 且 RetryTime 变化 | 可按计数变化触发重启并扣运行时余量 | 按 4.2 的原生通知点处理。无 Agent 报告时，仍验证原版 TaskD 能否完成全组重组 |

**已验证的反例。** 同一 Manager 看到 `0 → 1 → 1` 仅第一次变化触发。换成新 Manager 后初值再次为 0，读到 1 又触发。非零 Agent 已报告故障时先发一次退出和保留成员重启。若在该流程收尾前写 1，收尾会采纳它；收尾后再写 1，则两个 Agent 又收到重启。故障 rank 消失或等待若干秒均不能保证唯一性。

**责任边界。** Volcano 只按第 4.2 节的调度条件提交一次原生通知。写入结果未知时重读同一对象，已生效就结束通知处理。Agent 上报、文件消费、进程重启与内部去重均由原版 TaskD 负责。管理面不判断两种触发的先后，不查询进程次数，不因重复重启或静默而补发、拦截通知或触发回退。

联调中若一次计数更新对应多次进程重启，可用现有 TaskD 日志定位原因。进程次数不作为验收门槛。若实际未能续训，端到端结果记为失败。只有策略已定义的故障或编排超时才能推动 Volcano 采取下一步动作。

## 5. MindIO 和续训证据的边界

### 5.1 普通重调度与进程级恢复的区别

**普通 Pod / Job 重调度。** [原厂原理](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L71)区分整组重建与仅替换故障 Pod。后者仍会重新拉起全组训练进程。[TaskD Pod 插件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L89)根据故障和重试状态发送退出、重启指令。`HandleStageFinal` 表示该插件本轮处理结束。官方[重调度验证](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/03_examples_and_verification/01_pytorch_examples_and_verification.md#L828)先查 Pod，再查训练日志中的加载点和后续迭代。[Job 验证](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/03_examples_and_verification/01_pytorch_examples_and_verification.md#L1042)与[Pod 验证](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/03_examples_and_verification/01_pytorch_examples_and_verification.md#L1179)还检查 UID 变化范围。未发现这两条路径必须等待训练步数上报的约定。

**首接的开关。** [普通模式配置](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/01_configuring_fault_handling_policies.md#L180)要求未配置进程策略且未开启亚健康热切时设置 `TASKD_PROCESS_ENABLE=off`。[Manager 初始化与启动](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/manager/manager.py#L37)仍启动 TaskD 后端，跳过此入口的 MindIO Controller 启动。不能只安装 MindIO ACP 就假设有进程级恢复回执。

**进程级修复路径，仅作对照。** 下表是 v26.2.1 的白盒依据，不是普通重调度或 Volcano 的必选协议。

| 责任方 | 原版行为 | 对接限制 |
| --- | --- | --- |
| 已适配的训练框架与 MindIO TFT Processor | 在[优化器更新前后](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/tft/src/python/framework_ttp/ttp_decorator.py#L1192)调用 `tft_start_updating_os`、`tft_end_updating_os(step)`。[Processor](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/tft/src/csrc/framework/processor/processor.cpp#L305)记录更新后的步数。用周期检查点修复时可以报告加载步数 | [框架适配说明](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/07_references/00_fault_recovery_acceleration/01_product_description.md#L37)列出 MindSpeed-LLM 的现成适配。其他框架需核对集成，通用启动脚本无法推断优化器是否更新 |
| MindIO TFT Controller | [RepairCallback](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/tft/src/csrc/framework/controller/controller.cpp#L1217)完成修复、回滚和恢复通知，在已注册时设置待报告标记。[CheckTrainStatus 与 ReportMindXRepairResult](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/tft/src/csrc/framework/controller/controller.cpp#L2482)从正常 rank 取 `maxStep`，在待报告且 `maxStep > repairStep_` 时发出 `REPAIR_SUCCESS` | 仅适用于设置该标记的修复流程。此条件没有校验所有 rank 都完成同一步，也不会在普通重启时自动生效 |
| TaskD 与 ClusterD | [Python 回调](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/manager/controller.py#L256)经 [Go Manager](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/manager.go#L640)调用 [ReportRecoverStatus](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/recover/fault_recover_service.go#L724)。请求携带 Job ID、策略、状态及隔离 rank。[ClusterD](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/application/recover/controller.go#L1367)按策略更新 PodGroup 的 `ProcessRecoverStatus` | 请求无逐 rank 步数和 Volcano 尝试号。`retry-success`、`recover-success` 需结合策略解释。`dump-success` 只说明保存结果，`exit-completed` 来自退出分支，均不足以证明新组已推进 |

首期不订阅进程级回报作为动作条件，不写 `ProcessRecoverStrategy`，不新增训练侧 API。

### 5.2 检查点由训练框架管理

优先验证 **MindIO ACP 的共享持久路径**。[ACP 导出 API](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/acp/python_whl/mindio_acp/mindio_acp/__init__.py#L24) 面向训练进程，[读写实现](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/acp/python_whl/mindio_acp/mindio_acp/acc_io/acc_io.py#L36) 未提供 VCJob 级提交事务。TaskD 的进程恢复和 [MindIO TFT 保存回调](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/tft/src/python/framework_ttp/ttp_decorator.py#L1309)、[加载步数上报](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/mindio/tft/src/python/framework_ttp/ttp_decorator.py#L1213) 属于另一种组合。此处不要求受损进程在退出前完成临终保存，不开启 TFT Controller，也不把内部上报用作 Volcano 回执。

Volcano 不选择检查点、不指定路径、不要求新增提交清单。沿用原有保存周期与恢复行为。首个检查点前是否能冷启动、从哪个版本继续、丢失多少步，均由现有工作负载决定。验收侧只读原有日志、指标或产物，对比全组实际加载位置、有效优化器更新和持续进展。无法观察则记录证据缺口。任何编排动作均不以客户代码回报为前提。
## 6. Volcano 代码落点与跨厂商边界

### 6.1 沿用现有控制器

| 代码位置 | 现有行为 | 需要开发的变更 |
| --- | --- | --- |
| [LifecyclePolicy](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L199)、[JobStatus](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L360)、[events](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/events.go#L25)、[actions](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/actions.go#L28) | Job 和 Task 复用同一策略类型 | 按[公共 API](./multi-vendor-fault-recovery.md) 增加 `PodFaultDetected`、`Recover`、同条规则的 `recovery.steps` 与 `status.recovery`，同步生成 API、CRD、客户端。不暴露设备码、厂商名、数据通道或 TaskD 字段 |
| [validatePolicies](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/webhooks/admission/jobs/validate/util.go#L62)、[创建与更新](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/webhooks/admission/jobs/validate/admit_job.go#L120)、[默认预算](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/webhooks/admission/jobs/mutate/mutate_job.go#L161) | 校验列表、重复事件和通配符，exitCode 有独立分支 | 两层只做 API 静态校验及现有不可变校验。Command 执行入口另行拦截。Job worker 核对有效步骤和固定副本集合，提交动作时检查次数。重启方式与调度配置由用户决定 |
| [插件注册](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/plugins/factory.go#L34)、[插件调用](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_plugins.go#L30) | 对 `job.Spec.Plugins` 遍历，每次构建插件实例 | 在工厂注册 `ascend-recovery`。webhook 按需补依赖。专用插件检查模板，按需补齐原生训练身份，不持有恢复进度 |
| [Pod handler](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_handler.go#L218)、[Request](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/apis/request.go#L29)、[Job worker](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L366) | 首次 Add 即使 Pod 已 Failed 也可能投递 PodPending。Update 在进入 Failed 时才产生 PodFailed | 额外监听分配注解变化、设备分片及原生 reset 对象。初始缓存同步后复查当前 Failed 实例，按同一 Job key 入队。处理前重读事实，不能把一次队列消息视为操作授权 |
| [applyPolicies](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_util.go#L190)、[延迟动作](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L502) | req.Action 可以短路，Task 先于 Job，普通事件可匹配星号 | 沿用匹配顺序，禁止新事件被星号捕获。按源 UID 关联延迟请求，计时器只入队，执行前重读 |
| [running](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/state/running.go#L35)、[restarting](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/state/restarting.go#L31)、[finished](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/state/finished.go#L27) | 普通 Restart 在回调中加计数，Restarting 可能再次 Kill，终态清理整组 | 在通用 Execute 前接管已提交恢复及补建限制，优先处理显式终止。步骤失败不直接置 VCJob Failed。等待成员时允许业务 phase 回到 Running，仍由活动记录防重 |
| [killTarget / killPods](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L78)、[删除钩子](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L263)、[PodGroup 删除](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L284) | 全量时递增版本并按最后预算保留终态 Pod。target 分支保留 PodGroup，但也会调用 pluginOnJobDelete | 不直接调用两种 Kill。拆出 [UID 标记](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L1220) 和 [条件删除](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L974) 复用。局部不拆共享 svc、ssh 或网络策略，整组也不因预先扣账保留旧 Failed Pod |
| [syncJob](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L394)、[创建 PodGroup](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L850)、[状态重建](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L652)、[重同步](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_resync.go#L73) | 通用同步可补齐任何缺副本、重新构造 JobStatus | 为每轮计算允许创建的目标集合。所有补建路径检查同一限制，保留 recovery 字段。旧组尚在删除时禁止创建目标代。单独处理恢复对象的 enqueue，不依赖 [只比较 spec 和 phase 的更新过滤](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_handler.go#L108) |
| [handleJobError](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L577) | 普通重试耗尽可能触发 TerminateJob | 快恢的暂时错误单独退避，不进入普通自动终止 |

开发分支若仍基于 `01dd1ff0b`，对照上游先确认 `requestMatchesJob`、`Request.PodUID`、目标 UID 核对、标记时 UID test、Pod 与 PodGroup 删除前置条件及同名重建测试。即使使用上游快照，也须在副作用前检查 owner、代际和持久化意图。PodGroup 正常名是 [Job 名加 Job UID](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L54)，整组重建仍复用名称，必须用 PodGroup **UID** 确认已更替。

### 6.2 跨厂商边界

[现有 Job 插件接口](../../pkg/controllers/job/plugins/interface/interface.go#L29)提供生命周期回调，实例按调用构造。保留这些回调。准入按需补齐依赖，controller-manager 按同一名称选择厂商实现。只需下列调用点，无需给所有存量插件增加方法。

| 调用点 | 输入和输出 | 谁决定下一步 |
| --- | --- | --- |
| Job worker 创建资源前 | 插件名、有效规则、模板 → 支持的范围与具体字段错误 | 发现不兼容就报告并停止创建。不能因未知厂商默认走 Job |
| 故障关联与当前分配校验 | 触发时核对故障与当时分配。补位时核对新成员的分配身份，无需故障源回报清除。多容器 Pod 可由接入实现返回训练容器名。没有指定容器时使用 Pod 阶段 | 公共逻辑重新核实属主、版本和当前 UID，按有效策略选择重建范围。厂商不指定动作，不返回 Pod 调度补丁 |
| 选择局部范围 | 当前成员和目标 → 可替换、明确不适用或证据不足 | 只有明确不适用可评估 NotApplicable。0 号限制在昇腾实现内 |
| 执行所需通知 | 当前动作键、已核实的成员和原生对象 → 已满足、待重查或已确认失败 | 无通知要求直接跳过。写结果不明先重读。只有公共 worker 根据策略升级 |

这些是进程内调用约定，不新增公开接口、能力发现服务、独立循环或训练侧协议。公共代码不导入厂商故障码或 reset 结构。只支持 Job 和 PodFailed 的厂商只需检查支持范围与模板，无需提供设备分配接口。若另有可信故障源或补位通知，才实现对应逻辑。扩展性用 R05 验证。

### 6.3 提交与重放

具体字段和连续故障裁决见[公共设计 3.2–3.3](./multi-vendor-fault-recovery.md#32-公共状态只保留当前动作)。`status.recovery` 共用 `scope`、`podGroupUID`。Pod 和 Partition 动作都固定展开后的 `targets`，且仅授权超时升级才记录 `startedAt`。动作键复用 Job UID、版本和已有重试计数。更新冲突先读当前状态。不能再次调用会增加版本或扣预算的普通重启回调。

**删除门控要早于通用同步。** [syncJob 发现失同步 Pod](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L535) 后会将其列入待删集合并[执行删除](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L615)。不得用该注解表达“正在等进程退出”。新增恢复调和分支在通用 Execute、Restarting、延迟命令、补建和所有删除副作用前查询同一持久化意图。按 Job 串行后仍须在实际写入前复查 UID、版本和当前动作键，防止已排队的旧 sync 继续运行。

**重放时复用对象身份。** [创建 Pod](../../pkg/controllers/job/job_controller_util.go#L112) 已设置 Task、index、Job 版本及创建时的重试计数。结合 controller owner UID、目标旧 UID 和确定的 Pod 名称确认补位。不能用创建计数过滤全部健康 Pod。用户模板及非受信更新不得伪造这些字段。旧 UID 未消失则继续核实，新的同名对象与本次身份不符则报告冲突，不接管也不按名字重删。

[创建 PodGroup](../../pkg/controllers/job/job_controller_actions.go#L840) 复用 Job 名和 UID 生成名称，原版直接使用 Job 的 annotations。整组恢复时复制 map 后只在新组写入受保护的 `volcano.sh/recovery-action`，禁止修改 Job 自身注解。重放检查属主、原组 UID 和新组动作键，旧组删除请求必须带旧 UID。两种局部路径保持原组不变。失联节点即使对象消失也仍需独立隔离证据。

## 7. 三种恢复范围的执行时序

### 分区如何复用原生通知

- **布局。** 复用 [VCJob 分区规则](./multi-vendor-fault-recovery.md#43-partition-级路径)。固定训练组仍按 `replicas` 计算分区。显式正数 `minPartitions` 只需满足 `minPartitions × partitionSize = Task.minAvailable`，可以小于 `totalPartitions`。仅声明分区不启用 TaskD 局部协议。
- **目标。** ClusterD 和设备插件只提供故障与分配证据。Volcano 展开分区后，将当前成员和整批目标交给 `CanReplace` 检查。8 个 worker 每区 2 个时，3 号故障替换 2、3。1 号故障会包含健康的 0 号 Manager，必须在删除前按 `NotApplicable` 判定。不得排除 0 号后只删除 1 号。
- **协同。** 保持作业 UID、全局 rank、原 PodGroup 和原有网络。所有目标旧实例退出并完成补位，全组满足绑定与分配核验条件后，用同一动作键将原有 `RetryTime` 递增一次。即使跨多个分区，也不按区创建 reset、Manager 或分配新的 rank。原版 TaskD 仍可能重启全组训练进程。
- **边界。** 逻辑分区不推断 TP 分组、超节点或设备故障域。用户负责让 `partitionPolicy` 与训练运行时可以共同替换的成员集合一致。无新增训练协议或专用调度逻辑。真机验收应证明区外容器保留且训练继续，不能据此宣称原厂专用拓扑重调度已对齐。

### 共用执行流程

| 步骤 | Job 级 | Pod 与 Partition 级 |
| --- | --- | --- |
| 提交 | 只保留 Job 范围、旧 PodGroup UID，同步更新版本和预算 | 固定所有目标旧 UID 并扣一次预算，版本不变 |
| 旧成员 | 按控制属主 UID 和旧版本找齐全组，逐个按实读 UID 优雅删除。确认退出或可靠隔离，按旧 UID 清理 PodGroup | 仅对目标原 UID 优雅终止，保留共享网络、目标外容器和 PodGroup |
| 重建 | 有局部协议时在旧 Manager 退出后归零。建新组并按新版补齐全部 Pod | 以原名、原逻辑 rank 补位，调度按既有队列与优先级执行 |
| 调度 | 新组和升级后的新组均遵守 Node 上的显式禁调标记、模板与队列策略 | 补位与首次创建共用调度约束，保留目标外 Pod，实际分配冲突时不报成功 |
| 原生通知 | 整组新启，不再加一 | 所有应调度成员已绑定时按 4.2 更新一次，Device Plugin 和 TaskD 按原版处理 |
| 编排完成 | 新组、版本与运行状态正确，启用设备来源时核验新组分配 | 目标 UID 已更换、目标外成员保留、运行状态正常、原生通知已提交。启用设备来源时核验替代 Pod 分配 |
| 验收 | 从原有证据验证加载及持续训练 | 额外核对目标外容器保留、原生通知次数、全组重组和训练进度 |

**升级。** 已清空的动作直接丢弃。活动动作先判明确失败，再检查能否完成，最后判断已授权的超时。授权与预算都满足才用一次状态更新转入 Job 步骤，同时清除局部目标和起始时间。旧实例失联且无法证明已隔离时，升级也不得绕过隔离检查。旧动作不能继续补位或重发通知。实际清理所有旧版本成员，包括刚补位的 Pod。无法确认写入结果时重读，无法确认旧执行者退出时等待隔离。没有并行的第二条恢复链。
## 8. 权限、运行约束和排查顺序

| 身份 | 需要的访问 | 必须阻止 |
| --- | --- | --- |
| Volcano 故障监听逻辑 | `mindx-dl` 的 ConfigMap get/list/watch，复用 Pod 与 Node informer。按标签过滤并再次验证名称 | 不从任意租户同名 CM 读取。RBAC 不按前缀授权，命名空间 Role 与 label selector 的边界要分清。同一 controller-manager 内传只读接口并不形成独立进程级权限隔离 |
| Job worker | 现有 Job/status、Pod、PodGroup 权限，作业命名空间的协议 CM get/create/update/delete 及所需观察权限 | 不接管无 owner 或 owner 不同的对象。初始创建原子检查 AlreadyExists。删除带 UID 前置条件。限制队列外部输入，禁止任意名称或跨命名空间写入 |
| 原版设备插件和 ClusterD | 保留原版必要读取、设备上报和训练通信。设备插件需能更新 Pod 注解、观察本节点 Pod 与带 reset 标签的 CM | 不增加它们修改 VCJob/status 的权限。禁止对本组合的 reset 对象竞争写入，由平台按专用身份和受管对象限制写入 |
| 现有训练环境 | 原有作业目录、共享存储及 TaskD 原生通信 | 不新增训练 Pod 的 API 权限。不允许训练身份写 reset、策略或状态，禁止无关 Pod 挂载其他作业的宿主目录 |

**重置对象的权限边界。** 部署侧通过 RBAC 和 Kubernetes 准入策略保障写入边界。VCJob webhook 不拦截 Pod 或 ConfigMap 请求，Job worker 不调和平台权限。Volcano 专用控制面身份独占受管命名空间下保留前缀的创建、更新、补丁和正常删除。ClusterD 的 [RetryWriteResetCM](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/domain/common/utils.go#L177) 与设备插件的 [WriteResetInfoDataIntoCM](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/client_server.go#L239) 表明单靠约定无法实现互斥。停用竞争模式，受管对象仅允许设备插件监听及同步本地文件，TaskD 仅读文件。ClusterD 维护自身汇总。按命名空间限制 RBAC，不能靠 resourceNames 防 CREATE、按键授权或约束已有的宽权限。平台策略按保留名称校验 CREATE/UPDATE/DELETE 与新旧对象，覆盖 PATCH、去标签、伪造 owner 和同名复用。禁用集合删除权限，若启用属主 GC，单独验证可信 GC 在属主删除时的受限清理。准入异常拒绝写入并告警。即便同一 SA 也要检查 Job/CM UID、动作注解和 resourceVersion。校验和不能鉴权。原版组件若必须竞争此对象写权则该模式不开放。

**排查顺序**　按 Job UID、版本、retryCount 和原 Pod UID 串联节点设备 CM、集群分片、当前分配、策略、PodGroup、绑定、reset 的 resourceVersion 与 RetryTime，最后对照节点文件、TaskD 日志和原有训练记录。API 写成功、文件落地、进程重启和恢复训练逐项记录。

### 分配冲突长时间未解除

**作业用户。** 仅有 ClusterD 旧告警时，无需等待清除、删 Pod 或重提作业。若平台提供了实际分配冲突证据，应核对当前仍生效的隔离约束。`AllocationConflict` 是设计中的诊断名，当前分支没有该专用事件。运行中的 Pod 不会因 Warning 被暂停或迁移。用下列只读命令查看当前动作、事件和补位实例。把 Job UID、替代 Pod UID、节点、卡号及冲突时间交给平台。若可能损坏训练结果或不愿继续占用资源，通过平台正常终止整个 VCJob，并请平台确认旧执行者已退出或可靠隔离。勿反复删除单个 Pod、改写恢复状态或手动增加 reset。当前设计没有强制确认健康的用户开关。

```sh
ns=train
job=demo
pod=demo-worker-3
kubectl -n "$ns" describe jobs.batch.volcano.sh "$job"
kubectl -n "$ns" get pod "$pod" -o json | jq '{
  uid:.metadata.uid, node:.spec.nodeName, phase:.status.phase,
  devices:(.metadata.annotations // {} | with_entries(select(
    .key=="huawei.com/kltDev" or .key=="huawei.com/AscendReal" or
    (.key | startswith("ascend.kubectl.kubernetes.io/ascend-")))))}'
```

**平台运维。** 先对照事件中的 UID，避免排查到同名新实例。再按第 3 节核对物理设备，读取节点原始报告和全部汇总分片。命令仅用于诊断，不向 Job worker 增加读取节点原始 CM 的权限。

```sh
node=npu-03
key="mindx-dl-deviceinfo-$node"
kubectl -n kube-system get cm "$key" -o json |
  jq -e '.data.DeviceInfoCfg | fromjson | .DeviceInfo | {UpdateTime,DeviceList}'
kubectl -n mindx-dl get cm -l mx-consumer-volcano=true -o json |
  jq -e --arg key "$key" '.items[] | .metadata.name as $cm |
    select($cm | test("^cluster-info-device-[0-9]+$")) |
    .data[$cm] as $raw | select($raw != "") |
    ($raw | fromjson | .[$key]) as $row | select($row != null) |
    {shard:$cm, CmName:$row.CmName, UpdateTime:$row.UpdateTime, DeviceList:$row.DeviceList}'
```

| 现场证据 | 处置及对当前作业的影响 |
| --- | --- |
| 仍有硬件风险，或确实分到了隔离卡 | 先由平台阻止该卡继续分配，检查设备插件、kubelet 与实际卡号。整机故障才按节点流程禁调。禁调不会停止已运行的容器。存在写入风险时先停止作业并核实隔离 |
| 节点已恢复可分配，汇总仍有旧故障 | 核实新分配。旧报告不妨碍通知和完成，平台可独立排查采集、处理、选主和写出。不要修改汇总或刷新时间戳。若作业仍未完成，检查成员、分配映射、有效隔离和通知结果 |
| 清除后汇总时间不再变化 | 内容相同时可能正常去重。清除可以结束旧故障区间，不能代替原隔离来源的解除证据，不能重启已完成动作 |
| 已确认的实际隔离冲突短期无法解除，业务需要换资源 | 平台先确认故障设备不会再被分配。若已有授权且能安全交接，可走原有整组回退。否则用户可终止原作业，确认旧进程停止或可靠隔离、旧协议对象清理完成后，从可用检查点重新提交。重提属于新作业，不能计为本次快恢成功 |

## 9. 开发顺序和开工验证

**社区开发与无卡验证。** 公共 worker 的策略、动作重放和删除保护与[无卡用例](./multi-vendor-fault-recovery-acceptance.md#社区无卡自验证)同步开发。测试侧只替代厂商输入，公共用例按对象身份和操作次数判断结果，厂商字段留在昇腾测试数据和断言中。

| 测试边界 | 如何生成输入或观察输出 |
| --- | --- |
| 设备分配 | 测试 DaemonSet 参考 [Kubernetes 设备健康测试](https://github.com/kubernetes/kubernetes/blob/v1.36.1/test/e2e_node/device_plugin_failures_test.go#L128)，通过标准设备插件接口注册模拟 ID，按 kubelet 的 Allocate 请求返回，无需驱动或设备挂载。Allocate 不带 Pod UID。测试侧通过本节点 PodResources 和当前 Pod 核对名称、容器、节点、资源和分配 ID，确认属于当前实例后按第 3.2 节填写注解，写入带 UID 前置校验。同名旧记录未排除时不生成有效证据 |
| 产品差异 | 分别加载[首接产品表](#首接产品与设备身份)的 A3 和 A5 资源名、注解键与故障字段。A5 至少覆盖一组逻辑 ID 与物理 ID 不同的映射和一组缺映射的反例。不用同一份 A3 样本简单改名，也不依赖定制选卡注解 |
| 故障注入 | 独立控制 ListAndWatch 设备健康变更、第 3.1 节聚合分片更新和容器退出的顺序。有效记录取自本轮实际分配和可信时间。负例保留过期时间、错误 UID 或不完整配置。测试身份仅在独立测试集群获准写对应输入，生产权限和归属检查不变 |
| 通知与续训 | 测试只读观察 Volcano 写出的 reset 内容、校验值和动作键，区分初始化、局部递增和整组归零。社区不代写通知或模拟成功回执。文件同步、TaskD 实际消费和训练恢复由原版环境验证 |

**厂商联调。** A3、A5 分别用两个 worker 加一个备用位置试跑，关闭专用分配，验证无 Operator 的设备视图、同名分配、reset 单写和首次落盘。再以 8 个 worker 对照组独立验收 Job、单 Pod、多 Pod、单分区、多分区和两类局部回退，按场景准备备用位置。分别记录训练进度及失败组合。
