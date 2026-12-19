# Volcano VCJob 的 Pod、Partition 与 Job 级故障快恢设计

v10 基线与分区恢复设计 · [MindCluster 26.2.1 对接详设](./multi-vendor-fault-recovery-mindcluster-26.2.1.md) · [API 复核](./multi-vendor-fault-recovery-review.md#v10-公共-api-复核) · [联合验收方案](./multi-vendor-fault-recovery-acceptance.md) · [源码核查与兼容风险](./multi-vendor-fault-recovery-review.md)

[用户使用约束与来源](#13-用户使用约束与来源) · [社区提案](./vcjob-recovery-proposal-zh.md) · [用户手册](../user-guide/how_to_use_job_recovery_zh.md) · [CPU 与昇腾测试手册](../development/job-recovery-testing-zh.md)

**实现进度。** 分支已实现 Pod、Partition 和 Job，Alpha 默认关闭。两级无卡联测共用 17 个场景，覆盖单区恢复和向 Job 回退。独立控制面还验证 [A3 资源别名](../user-guide/how_to_use_job_recovery_zh.md#34-可选的-a3-资源别名)与标准故障键的匹配。多分区目标选择、成员校验和换主重放另有单元测试。详见[实现位置](#6-开发拆分与合入条件)与[分区验收要求](./multi-vendor-fault-recovery-acceptance.md#q--分区恢复)。真机续训与时延尚待 A3、A5 分别验证。

**读图时区分分支能力与验收目标。** 当前 [Job worker](../../pkg/controllers/job/job_controller_recovery.go) 对同组采用一套有效步骤。昇腾[故障源](../../pkg/controllers/job/plugins/ascend/source.go)在分片同步后复核首次 LIST 和后续变化。时间、分片、分配证据或节点身份无法核实时，Job worker 发出 `AttributionPending`，独立的 `PodFailed` 规则仍按原窗口执行。动作受阻时查 `RecoveryBlocked`。下文的 `AllocationConflict`、`IsolationUnconfirmed` 属于设计中的风险分类，当前没有对应的独立事件或外部隔离回执接口。节点不可达时不要从对象消失推断进程已退出。

**能力边界**　[与 MindCluster v26.2.1 的能力对照](./multi-vendor-fault-recovery-review.md#与-mindcluster-v2621-的能力对照)逐项说明原生行为、当前差异和验证要求。按 [C01–C16](./multi-vendor-fault-recovery-acceptance.md#c--原生能力对照) 分别验收。

[开发前探针](./experiments/fault-recovery/README.md#5-复现)验证原版局部函数。[社区无卡自验证](./multi-vendor-fault-recovery-acceptance.md#社区无卡自验证)运行当前控制器、Webhook、调度器和真实 kubelet，使用模拟设备和 CPU 进程。

## 本期交付范围

| 分类 | 范围与边界 | 怎么确认 |
| --- | --- | --- |
| 必须交付 | Job 整组重建、单个或多个故障 Pod 替换、一个或多个分区重建。Pod 或 Partition 均可按授权回退到 Job 一次 | J01、P01、P06、Q01–Q09、F01、T01、T07，A3 和 A5 分开验收 |
| 社区自验证 | 在普通 CPU 环境中验证 Job、单 Pod、多 Pod、单分区、多分区、授权升级和重复故障。合入测试不依赖 NPU、昇腾镜像或外部模拟器 | 运行 `make test-recovery`、`make test-recovery-integration` 和 `make e2e-test-recovery` |
| 有条件支持 | 已归属的在用设备故障，显式订阅的训练 Pod 失败。当前没有独立的节点故障触发器。节点隔离与扩展故障来源的设计见[第 5.2 节](#52-节点隔离由集群负责作业控制器只消费事实) | I01–I13、F03、E01–E07。证据不足不按名称猜测或强删 |
| 依赖现有环境 | 集群能显式隔离故障节点和设备，调度器有合适资源可用。原有镜像已能续训，局部模式还须能使用原版 TaskD。用户只写一个插件名即可选择昇腾接入，仍要显式声明策略 | A11–A12、P03–P05、E04、E09–E15 |
| 首接待证 | 无 Operator 的 ClusterD 持续输出、标准分配链路下的真实设备归属、原生文件同步、重组和续训 | 逐产品、组件版本和镜像组合记录。无卡通过不等同于产品支持 |
| 本期不支持 | 同一训练组混合厂商、弹性变更、进程级原地修复或迁移、无新信号的训练卡死自动恢复 | 不提前增加枚举、策略字段或进程控制协议。既有 `RestartPartition` 不变 |
| Volcano 不负责 | 选物理卡、设备复位、全局节点隔离与解隔离、训练进程防重、检查点保存与选择、训练进度回报 | 不增加节点代理，不改训练程序、启动命令或框架。`DeviceUnhealthy` 单独跟进 |

## 1. 三种恢复范围，共用两条执行路径

一个训练组可能允许单成员补位，也可能要求同一并行组内的成员共同重建。用户用 Task 已有的 `partitionPolicy` 描述后者。分区只规定 Pod 的替换集合，不意味着训练进程、通信组或检查点仅在分区内恢复。

| 比较项 | Pod | Partition | Job |
| --- | --- | --- | --- |
| 目标 | 已确认受影响的当前 Pod | 受影响分区内的全部 Pod，包括仍健康的同区成员 | 整组 Pod 和 PodGroup |
| 8 个 worker，每区 2 个，3 号故障 | 替换 3 | 替换 2、3 | 替换 0–7 |
| 控制器执行 | 共用局部路径 | 展开目标后复用局部路径 | 整组路径 |
| 保留对象 | 非目标 Pod、容器及原 PodGroup | 分区外 Pod、容器及原 PodGroup | VCJob UID 保留，组与成员换 UID |
| 版本和重试 | 版本不变，重试 +1 | 版本不变，同批多个分区共 +1 | 版本和重试各 +1 |
| 后续步骤 | 可授权回退到 Job | 可授权回退到 Job | 末步 |

![同一故障下按 Pod、Partition、Job 替换的成员](./images/job-recovery/08-recovery-scopes.svg)

`PodFaultDetected` 仍然只指向当前 Pod 实例。控制器收到 `PodFailed` 或 `PodFaultDetected` 后先匹配策略，再决定是否按分区扩展。无需增加分区事件、分区控制器或新的调度算法。[单个故障 Pod 与整组重建的节点示例](./images/job-recovery/04-pod-vs-job.svg)说明了绑定前后的身份变化。

**编排与续训分开判定。** 三种范围都要求 VCJob UID 保持不变、被替换的旧执行者安全退出或可靠隔离、成员运行及所需分配核验通过。局部动作还要确认目标外的容器保留、必要的通知已提交。实际续训必须从检查点加载和后续训练进度独立确认。转为 Job 后续训成功只计为回退成功。

### 1.1 首接部署约束

![Volcano 故障快恢整体架构。沿用 MindCluster 原图编号，标明集成组件、替代职责和 Pod 级文件通知](./images/job-recovery/06-mindcluster-recovery-architecture.svg)

沿用 [MindCluster v26.2.1 断点续训整体架构图](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/00_feature_description.md#L44)的组件编号。设备故障从 ① 经 ⑤ 到 ③，普通 `PodFailed` 通过 API Server 直接进入 ③。Job worker 按 `policies` 选择恢复范围，可以直接整组重建。虚线只表示局部补位后的通知，由 ③ 写入 reset，① 同步到节点文件，⑥ 按原生流程管理训练进程。

[按编号核对 8 项职责](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#与原图编号的对应关系) · [并排查看原生与替代方案](./images/job-recovery/01-mindcluster-comparison.svg)

[原生调用链与替代细节](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#原生职责与替代关系)说明会话回调如何改为 Job worker 的有条件写入，以及哪些原生能力没有迁入。

图中项目标识取自 CNCF 的 [Volcano](https://github.com/cncf/artwork/tree/main/projects/volcano/icon/color) 和 [Kubernetes](https://github.com/cncf/artwork/tree/main/projects/kubernetes/icon/color) 图库。Pod、ConfigMap 和 kubelet 使用 [Kubernetes 社区架构图标](https://github.com/kubernetes/community/tree/master/icons)。

**昇腾接入只复用四个 MindCluster 组件。** 管理面仅保留 ClusterD。计算节点的设备管理使用 Ascend Device Plugin。TaskD 和 MindIO 随训练环境按能力启用，不要求将它们部署成独立 DaemonSet。优先使用原版镜像和公开协议，所需启动参数、挂载、权限与版本必须可列举。

| 归属 | 组件或功能 | 职责 |
| --- | --- | --- |
| 昇腾社区，节点侧 | Ascend Device Plugin | 向 kubelet 注册设备、上报健康状态、按节点分配结果挂载设备，提供已验证的实际分配信息 |
| 昇腾社区，集群侧 | ClusterD | 汇聚可用故障信息，提供昇腾故障等级和作用范围。仅启用所选模式需要的协议 |
| 昇腾社区，训练侧 | TaskD、MindIO | 按训练框架和版本提供进程协调、检查点及恢复能力。具体组合通过兼容测试后开放 |
| Volcano 社区，管理面 | 故障监听、VCJob controller、Job 插件 | 关联故障、执行策略、管理 Pod 与 PodGroup、对接原生重置通知、控制重试和回退、记录结果 |
| Volcano 社区，调度面 | 现有 Volcano Scheduler | 根据扩展资源数量、队列、Gang、拓扑与节点约束选择节点。不引入厂商专用调度算法 |
| Kubernetes | kubelet、Device Manager | 在已选节点管理可用设备集合，分配设备 ID，调用 Device Plugin。将支持的设备健康状态反映到 Pod 和 Node |

**昇腾接入的长期边界。** 不引入 NodeD、Ascend Operator、AscendJob CRD、Ascend-for-Volcano 及其专项 rescheduler。不引入其源码补丁、调度插件、外部动态库或定制 Volcano 镜像。也不把旧算法改写成社区内部的昇腾分支。现有驱动、容器设备运行环境、训练框架和检查点存储属于工作负载前提。首期不新增节点代理。

**范围取舍**　节点硬件、网络、存储、关联故障与亚健康的诊断由集群平台负责。准入检查 API 约束，Job worker 在创建资源前检查插件与模板。实际续训能力由部署验收确认。仅在策略授权且有预算时扩大范围。

首接优先验证 **Atlas A3 和 A5**，使用 PyTorch、torchrun、原生 rendezvous 和 MindIO ACP 共享持久路径。2+1 和 8+1 是联调规模。已有作业能否直接接入，见[用户使用约束与来源](#13-用户使用约束与来源)。

### 1.2 后续厂商如何接入

![VCJob 公共编排流程与设备及运行时插件之间的接口](./images/job-recovery/07-recovery-boundaries.svg)

沿用 VCJob 插件名选择一套接入实现，每个训练组只选一家。`policies` 决定何时恢复、允许替换哪些副本及能否升级。厂商实现不能自行删除 Pod、扩大范围、修改预算或写 Job 状态。

| 需要提供的能力 | 昇腾首接 | 另一家厂商的最小接法 |
| --- | --- | --- |
| 校验工作负载和支持的范围 | 按策略核对训练容器、设备归属及 0 号角色 | 只支持 Job 就拒绝两种局部步骤。对等副本可允许替换 0 号 |
| 识别故障和验证实际分配 | ClusterD 汇总与设备插件绑定信息求交 | 复用 `PodFailed`，或提供能去重、能定位到当前分配的故障事件。允许只上报故障，不强制实现清除协议 |
| 按需处理原生通知 | 局部补齐后更新原生 reset，启用该协议时整组重启前安全归零 | 无需通知则跳过，不创建空 ConfigMap，不要求 TaskD、rank 或昇腾网络插件 |

Job worker 共用规则匹配、身份复核、预算、删除与补建、升级和完成判定。新增厂商需在控制器内注册插件实现并补充测试。使用外部故障报告时还需接入对应的事件监听和作业唤醒逻辑。首期不新增 provider CRD、独立 controller、动态加载框架或统一训练 RPC。实现位置见[跨厂商边界](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#62-跨厂商边界)。

### 1.3 用户使用约束与来源

**先看现有作业能否接入，再看哪些故障可以恢复。** 只需要整组重建时，`PodFailed → Job` 不依赖 TaskD 局部通知或 ClusterD 设备故障分片。选择 Pod 或 Partition 才增加局部协同要求。选择 `PodFaultDetected` 才增加硬件故障归属要求。两项可以独立使用。

#### 哪些现有作业会被挡住

**一个 Task 模板可以创建多个 Pod。** 例如 `tasks` 中只有一个 `trainer`，`replicas: 8` 就有 8 个训练 Pod。每个 Pod 都可以有初始化容器、训练容器和多个日志或监控容器。快恢不规定辅助容器的数量和排列顺序。

| 适用范围 | 接入边界 | 原因和来源 |
| --- | --- | --- |
| 所有恢复范围 | 当前只支持一个固定副本数的 Task 模板。独立声明 `launcher` 和 `trainer` 是两个模板，尚不支持 | **Volcano 公共快恢。** [成员识别和补建](../../pkg/controllers/job/job_controller_recovery_actions.go)按同一模板的副本序号核对成员。在线调整成员数会改变待恢复集合 |
| 昇腾 `PodFailed → Job` | 可以直接沿用作业的资源申请、网络和启动入口。无需 NPU、ClusterD 设备分片、TaskD、rank 或 reset 挂载 | **Volcano 整组重建。** 根据失败信号和当前作业的成员身份重建 PodGroup 与全部副本 |
| 昇腾局部恢复或订阅 `PodFaultDetected` | 每个 Pod 由一个普通容器申请一种受支持的 NPU 整卡资源，可申请多张。A3 支持资源别名。多个容器分摊 NPU 或无法识别申请者时，无法确定训练容器 | **昇腾适配。** [设备分配记录](../../pkg/controllers/job/plugins/ascend/allocation.go)按 Pod 汇总。局部协同要确定训练身份，硬件事件还需要核对当前 UID 和物理卡。其他厂商可按自己的方式识别训练容器 |
| 昇腾 Pod 或 Partition 步骤 | 训练容器要能读取本作业的只读 reset 目录，成员 rank 与逻辑序号一致，`MINDX_TASK_ID` 与 Job UID 一致。即使配置了 Job 回退，初建仍使用局部协议 | **TaskD 和 Ascend Device Plugin。** [局部通知](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#43-从-api-到文件再到进程)需要送达正确的训练组。镜像、挂载权限与实际通信需由部署验证 |

**按实际信号判断。** 多容器 Pod 有唯一可识别的训练容器时，按容器名读取当前状态。训练容器以非零码退出、`restartPolicy: Never` 且边车使 Pod 仍为 Running 时，显式订阅 `PodFailed` 的 `Recover` 可以处理这次失败。边车单独退出或旧的 `lastState` 不触发训练恢复。边车仍在运行也不能单独证明补位成功。没有可识别训练容器的纯 Job 作业按 Pod 阶段判断。普通生命周期事件语义不变。

**调度门槛。** Job 和 Task 的 `minAvailable` 可以小于 `replicas`。例如 4 副本最低 2 个时，部分 Pod 可以先运行，控制器仍等 4 个成员全部绑定才通知 TaskD。部署建议见[用户手册](../user-guide/how_to_use_job_recovery_zh.md#4-作业用户提交训练作业)。

#### 哪些故障不能按选定范围恢复

| 用户遇到的情况 | 实际结果 | 来源与判断 |
| --- | --- | --- |
| 0 号故障，或故障分区内包含健康的 0 号 | 整批无法局部替换。例如每区两个副本时，1 号故障也会涉及 0 号 | **TaskD 与昇腾适配，保留。** 现有局部协议依赖原 Manager 存活。其他厂商可以允许替换 0 号 |
| 要删除的 Pod 与要保留的同作业成员在同一节点 | 这批局部替换受阻。同节点成员全部在目标内时，不因共用目录而阻止 | **Ascend Device Plugin 与昇腾适配，保留。** 删除 Pod 会清理节点上的作业 reset 目录，可能让保留成员失去通知。按实际绑定判断 |
| 故障涉及所有成员，或需要先换 Pod、再换分区、最后换整组 | 覆盖全组时局部步骤不适用。当前一次故障最多执行一种局部范围，再按授权转 Job | **Volcano 公共快恢，当前能力边界。** 同组两类事件需使用一致的恢复步骤。多级串联或分事件选择不同范围尚未实现 |
| 只在初始化阶段失败，或训练卡死但没有新的失败或设备信号 | 选择新动作时，失败 Pod 仅有初始化容器状态、没有普通容器状态会被跳过。无新信号的卡死也不会自动再恢复 | **Volcano 公共快恢，覆盖缺口。** 目前依据训练容器退出和可归属的设备故障做决策。初始化错误能否重试应由策略决定，不能从支持初始化容器推断已覆盖其失败 |
| 有硬件告警，但无法证明故障发生在这个 Pod 本次使用的卡上 | 不据此删除 Pod，归属不明时报告 `AttributionPending`。独立的 Pod 失败规则仍可生效 | **ClusterD、Device Plugin 与昇腾适配，保留归属核验。** 对三份分配记录和时间窗口的具体要求属于[本分支的判断方法](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#31-两段-configmap-不是同一个协议)。无需等待故障清除 |
| 节点失联或整机故障 | 当前没有独立的节点故障触发器。旧执行者无法确认安全退出时，重建可能阻塞 | **Volcano 公共快恢与集群隔离能力。** 缺少可验证的外部隔离回执，强行补位存在双写风险 |

当目标包含 0 号、会影响同节点保留成员或覆盖全组时，局部步骤在提交前判为 `NotApplicable`。此时只有策略允许该原因、存在后继 Job 步骤且有可用次数，才会直接整组恢复。配置错误、故障归属不明和旧进程失联不能借此扩大删除范围。

[策略写法与重试次数](#3-vcjob-api-与动作选择) · [作业配置示例](../user-guide/how_to_use_job_recovery_zh.md#4-作业用户提交训练作业) · [平台依赖与权限](../user-guide/how_to_use_job_recovery_zh.md#3-平台管理员准备昇腾侧) · [约束取舍及源码依据](./multi-vendor-fault-recovery-review.md#作业约束复核)

## 2. 管理面职责与数据流

![作业提交、故障归属、恢复执行和训练通知](./images/job-recovery/02-controller-architecture.svg)

图中实线表示对象或事件流，橙色虚线表示局部恢复的原生通知。Job worker 通过 API Server 操作资源。调度器和 kubelet 通过 Kubernetes 对象协作，图中相邻模块无需新增 RPC。纯 Job 路径跳过局部通知。

- **故障监听**在 controller-manager 内使用带筛选条件的 ConfigMap informer，按节点查共享 Pod 索引，唤醒受影响的 Job。它不写 Job 状态，不直接删除 Pod。
- **Job worker**串行处理用户意图、现有策略和故障证据。同一 Job 可以同时涉及多个故障，任一时刻只执行一个恢复动作。只有该入口能承诺动作、更新预算、删除和补建副本。
- **VCJob 插件**通过 `spec.plugins.ascend-recovery` 选择昇腾接入。含 Pod 或 Partition 步骤时按需补齐 `svc` 和 `hcclrank`，分别提供常规网络和 rank 注解。局部模式下，专用插件只给新 Pod 中的训练容器注入 `MINDX_TASK_ID=VCJob UID`。不改调度约束、训练程序、挂载或 API 凭据。存量 svc 的常规 hosts 卷、环境变量和网络策略行为保留。
- **社区调度器**处理扩展资源、队列、Gang、NodeAffinity 和拓扑。训练协议的更新不依赖调度器的会话结束回调。

### 2.1 两条输入都独立于设备健康事件特性

| 输入 | 归属与有效性 | 行为 |
| --- | --- | --- |
| `PodFaultDetected` | 昇腾来源为 ClusterD 的 `mindx-dl/cluster-info-device-<i>`。按设备类型从 `huawei.com/Ascend910-Fault` 或 `huawei.com/npu-Fault` 解析 `npu_name`、故障类型、处理级别及故障发生时间。与 Device Plugin 可信实际分配求交 | 仅为已确认受影响的当前 Pod 生成候选事件。Pod 可以仍在 Running，由匹配到的规则决定是否发起恢复 |
| `PodFailed` | 仅处理显式开启触发的当前训练 Pod 失败。核对控制器属主、Job 版本、Pod UID、任务与 index，排除已标记的主动删除、已过期实例与非训练容器 | 无硬件证据时也可执行。业务失败本身不构成设备隔离依据。近同时到达的硬件信号合并到同一动作 |
| 信息不完整或过期 | 没有可信分配记录，两个同名 Pod 无法区分，或 ClusterD 分片尚未同步 | 等待可验证的新证据，不根据资源请求、同节点部署或 Pod 名称猜测受影响 Job。已确认归属的独立业务失败仍按其策略执行 |

**事件边界。** `PodFaultDetected` 是 Volcano bus 策略事件。受信故障源确认外部基础设施故障已影响当前 Pod，控制器完成 Job UID、版本、Task、逻辑副本及 Pod UID 的归属校验后才产生此事件。它不改变 Pod phase，不要求 Pod 退出。一次故障影响多个 Pod 时逐个校验归属，再按故障和 Job 归并。未分配的坏卡、已经换代的旧实例和无法定位到具体 Pod 的告警不触发。仅有训练脚本退出时沿用 `PodFailed`。

例如某节点两张卡分属两个作业，只有第 0 张卡故障。仅为实际使用第 0 张卡的 Pod 产生 `PodFaultDetected`。设备、节点或其他厂商的故障类型保留在证据和诊断信息中。用户只订阅工作负载事件，无需监听 Kubernetes Event 资源或等待设备健康标记。

**故障分级。** 首接按[ClusterD 集群资源协议](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/04_clusterd/00_cluster_resources.md)建立版本化映射。按同一节点完整视图，将 `-Unhealthy` 中的设备与训练成员实际占用的卡求交。核对同卡 `-Fault` 明细，确认 `RestartBusiness`、训练场景 `RestartRequest` 或已实际影响在用卡的 `SeparateNPU`、`ManuallySeparateNPU` 后进入候选。故障明细与清单冲突、同名绑定交叠或编号未能映射时不触发。设备健康和节点禁调由集群按 5.1–5.2 处理。`NotHandleFault` 忽略，`SubHealthFault`、仅预隔离、未知等级或含义冲突时只记录并复查。涉及设备复位的故障在未确认复位所有权及隔离前不与原厂动作并发。映射表以实测样本校正，不根据故障码大小推断严重性。

**分配与去重。** 用节点 UID、资源类型和规范化物理 ID 建反向索引，落到 Pod UID、逻辑副本和 Job UID。交叉核对受保护的 `huawei.com/AscendReal`、`huawei.com/kltDev` 与设备配置中的 `server_id == Pod UID` 和 `devices[]`，记录分配观测时间，拒绝用户预置或覆盖的身份字段。故障视图变化和分配信息补齐均能唤醒调和。新故障必须能证明影响了当时的分配。汇总刷新时间、分片重建和 Pod 换名均不能证明故障新发。

**清除只用于故障识别。** 提交前，可信清除可撤销对应的硬件候选，独立的 `PodFailed` 仍按原策略处理。提交后，不等待清除，也不因迟到的清除撤销动作。对持续同码的 ClusterD 快照，清除后再出现是识别复发的依据。其他来源可凭独立的故障标识及可信发生时间证明新发。都要核实故障与当时分配的关系。无法区分新旧时不触发第二次恢复，可能漏掉证据不足的复发。详见[昇腾快照去重](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#31-两段-configmap-不是同一个协议)。

**节点输入。** 复用 Kubernetes Node 的 Ready、污点和可选的受信 NodeCondition。平台若已部署 NPD，可按允许列表消费它上报的持久性问题。默认只用于诊断和隔离检查。只有管理员显式启用节点故障来源、平台确认故障且具备 5.2 的显式禁调条件时，才根据节点 UID 和实际绑定区间为受影响的 Pod 产生 `PodFaultDetected`。

## 3. VCJob API 与动作选择

在现有 `spec.policies[]` 和 `spec.tasks[].policies[]` 内增加 `Recover` 动作及其参数 `recovery.steps`。用户在一条规则内声明触发条件、恢复范围、执行时限和回退条件。同一目标的同因信号确定一条有效规则，后续步骤由同一 Job worker 推进。未选用新动作的作业沿用原有重启语义。下例只展示策略和规模，省略了局部恢复所需的专属挂载和训练环境。可提交的作业按[用户手册第 4 节](../user-guide/how_to_use_job_recovery_zh.md#4-作业用户提交训练作业)生成。

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: train
spec:
  schedulerName: volcano
  minAvailable: 8
  maxRetry: 3
  policies:
    - events: [PodFaultDetected, PodFailed]
      action: Recover
      recovery:
        steps:
          - scope: Pod
            timeoutSeconds: 120
            fallbackOn: [NotApplicable, Failure, Timeout]
          - scope: Job
  plugins:
    ascend-recovery: []
  tasks:
    - name: worker
      replicas: 8
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: example/trainer:taskd-checkpoint
              resources:
                limits:
                  huawei.com/Ascend910: 8
```

本例使用 A3 的 `huawei.com/Ascend910`。A5 使用 `huawei.com/npu`，例如 8 卡形态的 `limits` 可写作 `{huawei.com/npu: 8}`。每个 worker 的实际卡数和进程数按所选产品及训练布局确定。两种资源不在同一容器重复申请。详见[首接产品与设备身份](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#首接产品与设备身份)。

示例仅为策略片段，省略了 TaskD 启动与挂载等配置，不能直接用于训练。worker-3 最多有 120 秒完成局部编排。若第 35 秒已确认失败，按 `Failure` 处理。若补位到第 120 秒仍未完成，按 `Timeout` 处理。rank 0 从一开始就不适用局部恢复，示例允许直接走 Job。时间不包含等待训练步数。

**选择接入方式和恢复策略。** `ascend-recovery: []` 是 Volcano 作业插件，初版不接受额外参数。它选择昇腾故障源和原生协议。`policies` 单独声明触发事件、步骤和回退授权。只配插件而没有 `Recover` 规则时，保留 `svc`、`hcclrank` 的默认化，普通 Job controller 正常补 Pod、执行原策略，不创建 reset 或注入恢复身份。插件自身不能触发恢复、提高优先级或授权重建。第二家厂商可注册自己的作业插件，复用同一组策略及状态字段。未启用恢复的存量作业保持原行为。

**局部恢复的单插件与组合写法等价。** 用户只需在 `spec.plugins` 写 `ascend-recovery: []`，也可保留已有的 `svc: []`、`hcclrank: []` 中任意一个或两个。首次接入的四种默认写法在准入后都有同一份插件配置。以下片段展示生效结果，前例的 `policies` 不变。

```yaml
plugins:
  ascend-recovery: []
  svc: ["--publish-not-ready-addresses=true"]
  hcclrank: []
```

[默认化入口](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go)复用[公共策略匹配](../../pkg/controllers/job/recovery/policy.go)，遵循 Task 优先级。仅有 Job 步骤时，`ascend-recovery` 不添加 `svc` 或 `hcclrank`，不改变用户或其他框架提供的依赖。局部模式下，`hcclrank` 缺省或参数为空时，`worker`、`master` 沿用内置角色，其他名称自动补 `--worker=<Task 名>`。显式参数交给各插件处理。快恢不重复解析参数，不校验用户自选的主机名和子域。详见[昇腾插件分工](./multi-vendor-fault-recovery-mindcluster-26.2.1.md)。

**只允许整组恢复**时，用以下片段替换上例的规则。只订阅已归属的外部故障时无需同时接管普通业务失败。

```yaml
policies:
  - event: PodFaultDetected
    action: Recover
    recovery:
      steps:
        - scope: Job
```

### 分区策略示例

该片段与[社区提案](./vcjob-recovery-proposal-zh.md#22-按分区恢复)一致，仅展示相关字段。分区由 Task 声明，Job 级和 Task 级规则均能引用。给已有的分区作业增加 `Recover` 时无需重复填写分区大小。

```yaml
spec:
  minAvailable: 8
  maxRetry: 3
  policies:
    - events: [PodFailed, PodFaultDetected]
      action: Recover
      recovery:
        steps:
          - scope: Partition
            fallbackOn: [NotApplicable, Failure, Timeout]
            timeoutSeconds: 120
          - scope: Job
  tasks:
    - name: worker
      replicas: 8
      minAvailable: 8
      partitionPolicy:
        totalPartitions: 4
        partitionSize: 2
        minPartitions: 4
```

**字段与准入约定**

| 位置 | 契约 |
| --- | --- |
| `event` / `events` | 首期 `Recover` 选择 `event` 或非空去重的 `events` 之一，显式匹配 `PodFaultDetected`、`PodFailed` 或两者。不接受 `*`、其他事件或直接用 `exitCode` 触发新动作。新事件只搭配 Recover。原有退出码规则可继续选择普通动作 |
| `action` / `recovery` | 保留 `RestartPod`、`RestartPartition`、`RestartJob` 的现有行为。仅 `Recover` 要求并允许 `recovery`。禁用特性时拒绝新配置，其他动作不受影响 |
| `recovery.steps` | 有序、非空、整体更新。仅接受 `[Pod]`、`[Partition]`、`[Job]`、`[Pod, Job]`、`[Partition, Job]`。Pod 和 Partition 二选一作为局部步骤，Job 只能在末尾。禁止 `Pod → Partition`、三级串联、逆序及重复 |
| `steps[].scope` | 枚举 `Pod`、`Partition`、`Job`。只有显式选择 Partition 才能将同区健康成员纳入本次局部替换。配置了分区的 Task 仍可单独选择 Pod 或 Job |
| `tasks[].partitionPolicy` | 复用 [Task 分区定义](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L283)及[原有准入校验](../../pkg/webhooks/admission/jobs/validate/admit_job.go#L318)。数量和大小均为正，乘积等于副本数。`minPartitions` 控制调度最小分区数，不决定恢复目标 |
| `steps[].timeoutSeconds` | 仅当本步 `fallbackOn` 含 `Timeout` 时可设，为正整数秒，省略取 600。自该步提交起按墙钟计时，含资源排队。没有超时回退就不启动计时器，末步沿用正常调度和失败处理 |
| `steps[].fallbackOn` | 非末步可选，省略时仅允许 `[Failure]`。显式配置为非空、无重复的 `NotApplicable`、`Failure`、`Timeout` 子集。多个值取或，顺序无关。末步禁止配置。仅允许进入紧邻的下一步 |
| `policies[].timeout` | 保留既有 `metav1.Duration`，例如 `30s` 表示首次动作前等待 30 秒。仅等待一次，计入端到端时延，不占用步骤时限。到期重新核对目标和故障，原信号解除且无其他有效信号则取消。首期不提供额外的步骤间等待参数 |
| `spec.maxRetry` | `-1` 表示不限次数，正数沿用原有上限。仅已提交的尝试计数。在 Task 规则中选择 `Recover` 仍使用 Job 预算。`spec.tasks[].maxRetry` 继续服务于 [TaskFailed 判断](../../pkg/controllers/cache/cache.go#L309)，TaskD 进程重启上限和协议计数独立 |

**API 实现边界。** 在 [LifecyclePolicy](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L198) 中新增可选指针 `Recovery *RecoveryPolicy`，protobuf 字段号 6。在 [JobStatus](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L426) 中新增可选指针 `Recovery *RecoveryStatus`，字段号 14。事件常量 `PodFaultDetectedEvent` 和动作常量 `RecoverAction` 分别使用已有 bus.Event、bus.Action 类型。以下为简化后的类型，完整实现见[恢复类型定义](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/recovery.go)，省略生成标记和序列化标签。`RecoveryPolicy` 是 Go 类型名，YAML 参数名为 `recovery`，位于单条生命周期策略内部。

```go
type RecoveryPolicy struct {
    Steps []RecoveryStep
}

type RecoveryStep struct {
    Scope          RecoveryScope
    TimeoutSeconds *int32
    FallbackOn     []RecoveryFallbackReason
}

type RecoveryScope string          // Pod, Partition, Job
type RecoveryFallbackReason string // NotApplicable, Failure, Timeout
```

- `steps` 按原顺序作为整体更新，使用 `+listType=atomic`。`fallbackOn` 是集合，使用 `+listType=set` 和 `minItems: 1`。枚举、正数及数组边界在 CRD 中校验。非末步的缺省回退条件由控制器解析并在本轮固定，避免给末步自动填值。对外使用 JSON 小驼峰字段名。
- 生成 CRD、客户端与深拷贝代码。准入统一校验 Job 和 Task 规则，错误带数组下标。新事件和动作未开启时拒绝提交。仅对新规则检查 `event` 与 `events` 互斥，旧规则保持原校验行为。webhook 不匹配有效策略、不判断厂商运行条件。Job worker 在首次创建资源前统一检查有效步骤、预算、插件参数和模板。配置错误指出字段，停止创建并发出 Event，不能借 `NotApplicable` 跳过。运行时决策见 3.1。

### Recover 与 RestartJob 如何共存

`action` 选择行为，`recovery` 是 `Recover` 的专属参数。沿用现有动作的作业无须修改。`RestartJob` 负责普通整组重启，训练应用可以自行加载检查点。`Recover` 中的 `scope: Job` 还要核对旧成员隔离和新成员身份，按需核验实际分配。检查点加载及是否继续训练由验收独立确认。含昇腾局部协议时，普通整组重启同样在旧 Manager 停止或可靠隔离后、新组启动前初始化原生计数，不另扣预算。

| 配置 | 判断 | 生效方式 |
| --- | --- | --- |
| 同一列表用两条规则分别给 PodFailed 配置 RestartJob 和 Recover | 拒绝 | `event` 与 `events` 数组展开后同样检查重复事件。改变书写顺序不能构成回退链 |
| Job 对 PodFailed 配置 RestartJob，worker Task 对 PodFailed 配置 Recover | 允许 | worker 只执行匹配的 Recover，跨层匹配在公共逻辑中验证，昇腾首接支持一个训练 Task 模板及其全部副本。worker 快恢失败不重新匹配 Job 规则 |
| PodFaultDetected 配置 Recover，PodFailed 配置 RestartJob | 允许 | 仅对这种混合匹配延迟普通重启。提交前确认同因硬件故障则选择 Recover，单纯软件失败在关联窗口后走 RestartJob |
| 两个事件共用一条 Recover 规则 | 允许 | 希望两类故障都优先局部恢复时，使用本节首例，替换原来同层的 PodFailed 规则 |

保留普通失败处理时，可将首例中的 `policies` 替换为以下片段。

```yaml
policies:
  - event: PodFaultDetected
    action: Recover
    recovery:
      steps:
        - scope: Pod
          timeoutSeconds: 120
          fallbackOn: [NotApplicable, Failure, Timeout]
        - scope: Job
  - event: PodFailed
    action: RestartJob
```

**先匹配，再仲裁。** 每个事件先查对应 Task，再查 Job，同层按[声明顺序首次匹配](../../pkg/controllers/job/job_controller_util.go#L225)。[准入分别校验两层](../../pkg/webhooks/admission/jobs/validate/admit_job.go#L167)，同一列表[禁止重复事件](../../pkg/webhooks/admission/jobs/validate/util.go#L93)。同层退出码特例应置于通用 PodFailed 之前。对新事件 PodFaultDetected，跳过所有通配符，包括 Task 层的 `*`。其他事件仍沿用旧规则。禁止通过 bus Command 直接指定 Recover 绕过归属与策略校验。

**同一故障只选一个动作。** 在派发普通动作、延迟请求及快恢前，核对 Job UID、版本、逻辑副本和源 Pod UID。已提交时以当前动作和对象身份为准。主动删除的事件、旧 Pod 的失败和迟到的同因告警不再启动另一条路径。

**首次列举也要核实失败。** 当前 [addPod](../../pkg/controllers/job/job_controller_handler.go#L184) 对初始列表中的 Failed Pod 也会投递 PodPending，只有 [updatePod](../../pkg/controllers/job/job_controller_handler.go#L272) 观察到阶段变化才产生 PodFailed。启用本特性的 Job 在缓存同步后，先恢复已提交的动作，再核对当前属主、版本、UID 和训练容器状态。将仍有效且策略覆盖的 Failed 源交给同一匹配入口，排除正在删除、已被替换和已终态的作业。混合策略等待期间，普通 sync 不能提前补建或因全部副本失败而抢先置 Job 终态。未启用作业保留原行为。已消失且无可靠归属的历史失败不补造事件。

**关联窗口仅用于混合匹配。** `PodFailed → RestartJob` 是可配置的普通策略，Volcano 不会给全部作业默认注入它。设备上报不健康会减少可分配量，[Kubernetes 仍保留已有设备分配](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/#device-plugin-and-unhealthy-devices)，无法假定失败先到或必达。只有该副本按层级匹配到普通 PodFailed 事件的 RestartJob，且另有显式 PodFaultDetected 的 Recover 时，才启用关联窗口 W。当前分支固定为 10 秒，没有集群或 VCJob 调节参数。联调时记录两路观测时差的 P99，评估该窗口能否覆盖实际告警延迟。普通作业、明确的退出码特例、终止命令及共用一条 Recover 的规则不增加等待。独立的两条 Recover 同时可见时选已确认的 PodFaultDetected，单独可见时按对应规则处理，不能拼接规则。

普通重启最早在 `tF + max(W, 该规则 timeout)` 提交，tF 取当前源实例可核实的失败时间。缺时间时从首次观测起算，换主无法还原则保守重新等待。窗口和规则延迟只用工作队列延时唤醒，执行前重读。已确认同因故障按硬件规则自己的延迟执行，提交前若已清除则重新评估原未决失败。普通重启已提交后不撤回。窗口外迟报可能错过局部恢复。

![普通重启和设备事件并存时的处理时序](./images/job-recovery/03-signal-sequence.svg)

图中第 9 步为异步消费。第 10 步复核对象状态，不等待训练进程回执。故障发生时间和分片送达时间必须分开记录。即使分片及时送达，发生时间不属于当前设备分配期，也不能据此删除 Pod。

### 3.1 确定性选择与预算

首期处理一个固定规模的训练组。每个来源仍按 Task 优先、Job 其次匹配。对同一训练组可生效的 Recover 规则要求默认化后的步骤相同（含时限及回退授权，集合顺序忽略），Job worker 发现冲突时报告受影响的 Task，停止创建。不同事件可以有各自的首次延迟。活动期间禁止修改策略、插件、预算和副本布局。因而用当前 scope 就能找到唯一后继，无需持久化规则副本或计算多条策略的交集。Partition 在同一 Task 模板的副本内计算。若两类事件分别配置 Pod 与 Partition，同组生效步骤不一致，拒绝启动。

| 判断 | 动作 | 重试增量 |
| --- | --- | --- |
| 首步为 Job | 提交时版本加一，按旧版本清理整组，新版本补齐全部副本 | Job +1 |
| 首步为 Pod 且已有一个或多个可局部替换的逻辑副本 | 一次选定所有已到期且匹配的源 UID，按旧 UID 去重、按名称稳定排序 | Pod 共 +1 |
| 首步为 Partition | 将已到期的源 UID 展开为受影响分区内全部当前成员的并集，冻结旧 UID，按名称稳定排序 | Partition 共 +1 |
| `NotApplicable`，如目标含不可替换成员、覆盖全组 | 仅当前步明确授权且有预算时直达 Job，未提交局部动作 | Job +1 |
| `Failure`，如替代 Pod 失败、已提交后保留成员经直接 GET 确认被删、原 PodGroup 删除或进入删除中 | 核实仍为当前动作后，仅按 Failure 授权升级。明确失败不等到超时绕过授权 | 已提交局部动作 +1，实际升级再 +1 |
| `Timeout`，到期仍未完成且没有明确失败 | 缺副本、未绑定、未运行、运行中分配核验未通过或确认通知未写入，按授权升级一次。已写入则幂等收尾。归属冲突、写入结果未知、旧实例未安全退出时先核验 | 同上 |
| 证据不足、写入结果未知、预算不足或没有授权 | 先查明已有副作用。不可安全继续则保留现场和诊断，不扩大删除范围 | 不新增 |

**不限次数。** `spec.maxRetry: -1` 对普通 Job 重启和 `Recover` 均有效。普通重启可独立使用该值，`Recover` 仍须开启 `JobRecovery` 门控。控制器继续增加 `status.retryCount` 并以此区分动作，跳过次数上限和最后一次重试保留终态 Pod 的判断。每次故障仍按已配置的步骤执行，最多向 Job 回退一次。同一动作的重复投递不会再计数。Task 级 `maxRetry` 与 TaskD 的重启上限不变。持续性故障可能导致反复重启，启用前要能监控重试计数并终止异常作业。

**有限预算。** 按 [Restarting 判断](../../pkg/controllers/job/state/restarting.go#L31)，`retryCount >= maxRetry` 时进入失败。快恢承诺动作前计算 `remaining = max(0, maxRetry - 1 - retryCount)`，使用[默认化](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go#L161)后的上限。作业启动时不要求次数覆盖所有步骤。初始计数为 0 时，`maxRetry: 3` 可执行一次局部动作和一次 Job，`2` 允许单步，`1` 无可用重建机会。若双步骤仅余一次预算，只有显式配置 `NotApplicable` 才能将最后一次用于 Job。仅配置 `[Pod]` 或 `[Partition]` 时仍可将最后一次用于相应局部动作。预算为零时在 `RecoveryBlocked` 事件中报告 `RetryLimitReached`，不删除、不发通知。失败或超时不退还已消耗的次数。未启用快恢的作业保持原有行为。

工作队列重试、状态冲突和 TaskD 内部重启不消耗 Job 预算。禁止通过普通同步或延迟的 RestartJob 绕过本次裁决。终止和删除命令优先。

### 3.2 公共状态只保留当前动作

`status.recovery` 是可选字段。空值表示无活动恢复。编排完成时以动作键和资源版本为条件清空，不保存历史、不引入新的 JobPhase、条件集合或每个 Pod 的子状态。用户通过原有 Job 状态、Event 和日志定位原因。

以下为每区两个副本、3 号故障时的分区动作示例。同区 2 号即使仍然健康，也要固定其旧 UID。若选择 Pod 范围，`targets` 则只有 3 号。

```yaml
status:
  version: 7
  retryCount: 1
  recovery:
    scope: Partition
    startedAt: "2026-12-17T02:00:00Z"
    podGroupUID: pg-a
    targets:
      - name: train-worker-2
        uid: pod-2-old
      - name: train-worker-3
        uid: pod-3-old
```

| 当前动作按需保存的字段 | 换主时为什么需要 |
| --- | --- |
| `scope` | 区分局部补位与整组重建，决定允许操作的对象 |
| `startedAt` | 仅允许 `Timeout` 升级的局部步骤写入。换主从原提交时刻计算，缺失时报告异常，不重新起算或据此升级 |
| `podGroupUID` | 两种局部路径都验证原组仍在。Job 路径只删除原组，不能误删新组 |
| `targets` | Pod 和 Partition 都保存每个目标的 `name` 和旧 `uid`。分区展开后包含同区健康成员，不另存分区列表或故障源副本 |

复用 `metadata.uid / status.version / status.retryCount` 标识一次已提交动作，下面简称动作键。它由现有值推导，不再增加 ID。两种局部动作保留版本，目标集在提交后固定，超限不得截断执行。直接整组、跳过局部和升级后的 Job 动作都只留 `scope: Job` 和 `podGroupUID`。升级时在递增版本和扣账的同一次更新中移除 `targets` 和 `startedAt`。

### 3.3 连续故障与幂等

同一 Job 只有现有 Job worker 处理。它每次重读当前 Job、PodGroup 和 Pod，再决定下一次必要的写入。所有回调都可以重复投递。不为每条告警排一个持久化恢复任务。

| 观测顺序 | 调和结果 |
| --- | --- |
| 3 号的 PodFailed、同因硬件告警、重复 watch 同时或乱序抵达 | 最多提交一次。3、6 同批受影响时，Pod 替换两者，Partition 按分区并集替换，均扣一次 |
| 旧 3 号 A 已换为同名 B，又收到 A 的失败或旧芯片记录 | 丢弃旧 UID。持续告警不能映射成 B 的新故障 |
| 局部执行中 6 号新坏，或 B 自身明确失败 | 不开启第二个局部动作。若本步尚未完成，按 Failure 及预算判断是否转 Job。无授权就停在当前范围并报告，不能改用超时升级 |
| 上一步已清空后，B 或 6 号发生独立新故障 | 重新匹配并检查剩余预算。仅写入通知还不能认定上一步已完成 |
| Job 重建期间收到旧版本故障 | 旧事件直接过滤。新版本明确失败按末步失败报告，不循环扩大或自动重开 |
| Pod 仍 Running，训练无进展，无可信新事件 | 不触发第二次动作。ClusterD 不保证再次报告，外部监控提示排查 |

**三个实际写入点。** 在同一次带 `resourceVersion` 的 Job 状态更新中提交动作、扣一次预算并按需递增版本。冲突、超时或换主先 GET，已提交则继续，失效请求丢弃。删 Pod 和 PodGroup 都带旧 UID 前置条件，创建用确定名称，响应丢失先查属主、版本、逻辑副本和动作键。昇腾原生 reset 对象的计数与动作键同次条件更新，已写不再加一。详见[原生通知](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#42-重置-configmap-的逐字节协议)。

**复用已有身份。** 新建 Pod 的 controller owner UID、`volcano.sh/job-version` 和 `volcano.sh/job-retry-count` 已由 [createJobPod](../../pkg/controllers/job/job_controller_util.go#L107) 写入。配合 Task、index 和新 UID 核实本次补位，不给 Pod 再写一条动作注解。保留的健康 Pod 可以带更早的创建计数，不能因此判为失效。原 PodGroup 以旧 UID 保护，只有整组新建的 PodGroup 和需要防重的原生 reset 对象使用受保护的动作注解。

**普通重启与局部通知。** 已使用局部协议的作业再执行普通 `RestartJob` 时，等待旧版本成员退出，再以新版本动作键把 `RetryTime` 归零，随后放行正常补建。同版本反复调和不会抹掉已完成的局部通知。

**恢复中断时如何处理。** 临时读写失败只重试当前调和。已提交的步骤明确失败但无后续授权或预算时，保留当前动作和失败对象，用已有 Job 事件报告原因，停止自动删建，允许用户终止。再次调和先检查这些失败事实，不能把同一次失败改判为超时。若换主时原对象缺失、无法复核曾发生的操作，按结果未知处理。完成历史从 Event、日志和审计记录追溯，不从空的 `status.recovery` 推断训练成功。

**完成的分界。** 以带资源版本的状态更新成功清空 `status.recovery` 为界。清空前重读，已观察到的替代 Pod 失败或故障扩大按本步 Failure 判断。清空响应丢失先读 Job，已清空或动作键已变就丢弃旧请求。清空后重新核对当前副本，防止并发到达的新故障丢失。

**幂等边界。** 上述保护防止重放同一次控制面操作。多个 Kubernetes 对象没有跨对象事务。对象被外部强删、写结果未知或新旧身份冲突时先核实，不能凭超时宣称失败后再写一次。TaskD 内部的进程重启次数不参与 Volcano 的幂等判定。

## 4. 两条执行路径与安全回退

### 4.1 Job 级路径

1. 先核实故障归属、授权和预算。原子提交 `scope: Job`、新版号和预算。与普通重启共用删除、创建函数，跳过其重复计数和递增版本的逻辑。
2. 逐个核实 VCJob 控制属主 UID 和旧版本，按实读 Pod UID 条件删除，包括升级前刚补位的成员。确认旧执行者已经退出或被可靠隔离。再清理旧 PodGroup，保留 VCJob。若需原生初始化，在旧执行者失效后执行。昇腾含局部步骤的作业此时安全归零，纯 Job 无需局部协议。
3. 重建 PodGroup 与整组 Pod。全组按原模板参与调度。核实全组版本、逻辑成员、调度、运行状态和适用的分配证据后清空当前动作。框架沿用原先的恢复行为。

### 4.2 Pod 级路径

1. 固定故障副本集合。核实角色允许替换且原组可保留，不能把全部成员替换伪装成局部动作。保留 PodGroup、Service、健康 Pod 及容器。昇腾由原版 TaskD 自主管理进程。
2. 在通用 `syncJob` 删除和补建之前进入同一调和分支，不写失同步注解。对可达节点使用正常优雅终止，核实旧实例停止再补建。失联节点按 5.2 处理。没有自建进程退出应答。
3. 按原模板和逻辑名称补位。所有预期成员均已绑定、身份正确、未终止且无已确认的分配冲突时，按需完成原生通知，不等 ClusterD 更新。昇腾保留原 rank 并更新一次 reset。核实成员运行状态、适用的分配证据及必要通知后清空动作，不等训练步数。

### 4.3 Partition 级路径

**分区只改变局部动作提交前的目标选择。** [Pod 创建逻辑](../../pkg/controllers/job/job_controller_util.go#L176)按从 0 开始的 Task 副本序号整除 `partitionSize`，写入 [`volcano.sh/partition-id`](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/labels.go#L27)。恢复沿用此映射。逻辑序号来自预期副本名与 Task 布局，不能用设备 ID、训练进程 rank、节点、HyperNode 或可变标签替代。

1. **先校验配置。** Webhook 复用分区字段及步骤格式校验。Job worker 在创建资源前解析有效策略，确认 Partition 有有效的 `partitionPolicy`，插件接受该布局。缺失、矛盾或不支持按配置错误处理，不能靠 `NotApplicable` 回避。未开启 `Recover` 的作业沿用原逻辑。
2. **确定源成员。** 只收集已到期、归属可信、命中同一有效策略的故障实例。先核对属主 UID、版本、Task、预期逻辑名和当前 UID。事件始终来自故障 Pod。同区健康成员无需伪造故障，用户选择 Partition 已授权整区替换。
3. **展开并核实。** 取每个源成员的分区编号，对分区去重，枚举各区的全部预期序号。按当前完整成员视图核对身份及分区标签。成员缺失、正在退出、标签缺失或不符、同名 UID 冲突时重读并报告原因，不扣账、不删除、不升级。不能仅凭标签选择器决定删除对象。
4. **判定适用性。** 将当前成员与展开后的整批目标交给 `Provider.CanReplace`，由接入方检查角色和对保留成员的影响。包含不可替换成员、覆盖全组或双步预算不足时，整个局部动作按 `NotApplicable` 处理，不跳过某个成员或仅执行部分分区。`partitionSize: 1` 时目标等同单成员分区，`totalPartitions: 1` 时命中即覆盖全组。
5. **提交一次，执行一次。** 以一次带资源版本的 Job 状态更新写入 `scope: Partition`、原 PodGroup UID、按名称排序的全部旧成员身份，按需写入 `startedAt`，同时扣一次预算。提交后复用 4.2 的删除、补建、通知和完成逻辑。保留原 PodGroup、[子组配置](../../pkg/controllers/job/job_controller_actions.go#L1178)和目标外成员。按旧 UID 逐个删除，全部目标旧实例安全退出后才补建，替代 Pod 沿用原序号、分区标签和模板，通知和完成前再次核对分区身份。调度器原有的子组与资源约束继续生效。
6. **重放与并发。** 持久化的是整批目标，删除和补建不是跨 Pod 事务。部分删除后换主只按已存 `targets` 继续，旧 UID 已被替换时核实新实例，不能再按分区标签重新圈选。旧目标重复报错不追加动作。替代实例或区外保留成员发生新失败，按本次 `Failure` 判断，不追加分区。整批共用一个时限和一个通知动作键。

例中 3 号故障时目标为 `{2,3}`。2、3 同时报错仍为 `{2,3}`，3、6 同时报错为 `{2,3,6,7}`。同批多区只要一个分区含不可替换成员，整个局部动作都不能提交。证据不足与明确不可替换须分别处理。

[普通 `RestartPartition`](../../pkg/controllers/job/job_controller_actions.go#L122) 按 Task 与分区查找目标。`Recover` 复用其分区定义，沿用自己的动作提交和 UID 校验流程，不额外发出 `RestartPartition` 命令。无需增加分区级状态、计数器、CRD 或专用调度器。

### 4.4 从 Pod 或 Partition 回退到 Job

![同批双故障的资源等待、授权升级和无授权分支](./images/job-recovery/05-capacity-fallback.svg)

以上三列分别说明容量恢复、授权升级和另一份未授权策略的结果。前两列的局部步骤设有 120 秒时限。没有备用位置也会提交普通调度请求，是否抢占取决于队列、优先级和调度器配置。

仅支持一次单向扩大。重读旧动作、对象及原生通知，已清空的动作不再推进。尚在执行时先检查明确失败，再检查完成条件，最后判断是否超时。结果不明先查证，不能并发执行两步。确认允许升级后用一次 Job 状态更新替换当前动作并递增版本、预算，随后按 4.1 收掉所有旧版成员，包含已补位者。旧请求必须重新检查动作键。旧 Manager 和写入者未退出或未被可靠隔离时不得启动新组。纯资源 Pending 且没有获授权的超时升级时继续正常调度，容量恢复后接着执行，无暂停时钟。

## 5. 选节点、设备分配与训练协作

**容量属于集群保障与调度策略。** 以 8 台各 8 卡且每个 worker 需要 8 卡的集群为例，一张卡故障后原 8 台最多容纳 7 个完整 worker。要保证单节点损失后仍能补位，可以预留一个满足卡数、型号、网络和拓扑要求的等价位置，也可以让可被抢占的低优先级负载使用备用位置。后者还需计入驱逐和释放耗时。没有符合约束的位置时，重启整组也无法补足物理资源。

- **恢复控制器不预判空闲容量。** 核实身份与旧成员退出或隔离后，按正常路径提交 PodGroup 或替代 Pod。沿用原队列、优先级、Gang 和拓扑条件。无额外容量计时器，也不设置阻止调度的 scheduling gate。若先等到资源空闲才创建 Pod，[preempt](../../pkg/scheduler/actions/preempt/preempt.go#L113) 就看不到此次补位所需的 Pending task。
- **资源由现有调度器获取。** 先按正常调度争取空闲资源。按集群配置，同队列可由 `preempt` 抢占，跨队列可由 [reclaim](../../pkg/scheduler/actions/reclaim/reclaim.go#L191) 回收。二者受队列策略、作业准入、可抢占性、优先级及 Gang 保护等限制，不保证成功。控制器不主动驱逐其他作业，不改变集群调度配置。
- **只在策略允许超时升级时计时。** 到期执行 4.4 的复查，其余纯调度等待由现有队列处理。全部排队时间计入端到端时延。

### 5.1 恢复沿用标准调度

**恢复策略只决定重建哪些 Pod。** 首次创建、Pod 补位、Job 整组重建及升级共用 [原有 Pod 创建流程](../../pkg/controllers/job/job_controller_actions.go#L505)。保留模板中的亲和性、容忍、队列、优先级及 [`volcano.sh/template-uid`](../../pkg/controllers/job/job_controller_util.go#L119)。控制器和厂商插件都不按故障位置修改调度约束，不维护作业级节点名单，不改变调度缓存行为。换主或升级时也无需恢复节点清单。

| 情况 | 谁负责与调度结果 |
| --- | --- |
| 仅发生 `PodFailed` | 按有效策略处理。应用失败不标记节点故障，满足条件时允许调度回原机 |
| 单卡故障，节点仍可用 | Device Plugin 通过 [ListAndWatch 报告设备健康](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/#device-plugin-and-unhealthy-devices)，kubelet 更新可分配量并从健康设备中分配。其他健康卡可继续使用。ClusterD 负责故障归属所需的信号，单卡告警不封整机 |
| 节点故障 | 按 5.2 在 Node 上显式标记和禁调。所有经过同一调度路径且不容忍该污点的 Pod 都受约束，包含其他作业。若无合适节点，正常排队并按集群配置参与抢占或回收 |
| 节点或设备恢复 | 原管理方解除对应限制后，已有 Pending Pod 即可按正常调度流程重新竞争资源，无需控制器删建，也不主动迁回已运行的 Pod |

**隔离能力是部署前提。** 须验证实际调度器执行 [NodeUnschedulable](../../pkg/scheduler/plugins/predicates/predicates.go#L545) 和 [TaintToleration](../../pkg/scheduler/plugins/predicates/predicates.go#L578)，设备分配链路能屏蔽不健康设备。预绑 `spec.nodeName`、容忍故障污点或绕开这些过滤的组合不承诺故障禁调。仅凭 ClusterD 告警或可分配总数变化无法证明具体卡已隔离。无法可靠屏蔽故障卡的组合不开放对应设备故障自动恢复。控制器不选卡，不写厂商预选卡注解，也不增加调度器确认协议。

**同卡补位。** A 的故障导致替换。设备恢复可分配后，B 可能再次获得同一张卡。只要 B 的分配可核实且无当前有效的隔离冲突，即使 ClusterD 仍保留 A 的故障或分片停更，也按正常条件通知和完成。旧记录不触发 `AllocationConflict`、重复删除或 Pod → Job 升级。B 在本次分配期间独立发生的故障仍按第 3 节处理。

**实际分配冲突的设计目标。** 只有可信证据表明本次分配违反仍生效且适用于该 Pod 的明确隔离约束，才在 VCJob 上报告 `AllocationConflict` Warning。记录 Pod UID、节点、设备和证据时间。旧告警、汇总时间、资源总数或绑定后才施加的禁调标记均不能独立证明这一点。控制器不新增设备健康查询链路。

发生冲突时保留现场，Pod 可能仍在运行。暂缓尚未发送的通知，不重复发送、不报完成、不按同一告警循环删除。根据原隔离来源复核，冲突消除后重读当前动作继续执行。真实冲突下仍遵循[原回退规则](#44-从-pod-或-partition-回退到-job)和[现场处置](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#分配冲突长时间未解除)。超时不能替代隔离证明。

昇腾设备插件在删除 Pod 时会清理本节点上该作业的 reset 目录。局部恢复提交前检查实际节点绑定。若删除目标会影响同节点的保留成员，本次局部动作按 `NotApplicable` 处理。同节点成员全部在替换范围内时，共享目录本身不阻止替换。执行删除前再核对一次。控制器不要求或注入特定调度约束。

### 5.2 节点隔离由集群负责，作业控制器只消费事实

**当前实现与扩展边界。** 当前仅消费 `PodFailed` 和可归属的设备故障，核对节点身份与可达性。下表中由节点故障直接触发恢复、接收外部隔离证明等能力属于扩展设计，不能作为现有部署可用的恢复路径。

| 阶段 | 责任与动作 | 安全边界 |
| --- | --- | --- |
| 发现 | kubelet [心跳和 Lease](https://kubernetes.io/docs/concepts/architecture/nodes/#heartbeats) 由节点生命周期控制器判断。读取 Ready=False/Unknown 和 not-ready、unreachable 污点。可选 [NPD](https://github.com/kubernetes/node-problem-detector) 将持续问题报为 NodeCondition，临时问题报为 Event | Event 只诊断。额外 Condition 的来源和故障值须明确。持续阈值与恢复判定由节点管理方负责，Volcano 不再计时。NPD 自身所在节点失联时不依赖它发恢复消息 |
| 停止新分配 | Kubernetes 节点生命周期控制器根据 `Ready=False/Unknown` 分别管理 `node.kubernetes.io/not-ready` 和 `node.kubernetes.io/unreachable` 的 [NoSchedule 污点](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/#taint-nodes-by-condition)。自定义故障由平台已有节点管理组件或管理员施加对应的 `NoSchedule` 污点，或显式 cordon | 仅有 Condition 时[当前调度器不会据此禁调](../../pkg/scheduler/api/node_info.go#L352)。没有对该作业生效的显式禁调标记时，只报告节点异常，随 Node 更新复查，不据此提交恢复、扣预算或删除 Pod。单独的维护污点或 cordon 也不构成故障。Job worker 不写 Node |
| 旧成员处置 | [NoExecute 与 toleration](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/) 可能先引发驱逐，按原 UID 合并 PodEvicted、删除与失败证据。即使外部先删 Pod，worker 也要拦住自动补建 | 禁调、失联、驱逐或对象消失均不能证明旧进程失去写权限。须有可信的旧进程退出、已断电，或覆盖存储和训练提交的排他代际凭证。缺失则 `IsolationUnconfirmed`，禁止新旧并写。仅在确认停机后由运维按[非优雅关机流程](https://kubernetes.io/docs/concepts/cluster-administration/node-shutdown/#non-graceful-node-shutdown)处理 out-of-service |
| 解隔离 | Kubernetes 在条件恢复后管理对应的内建污点。平台核实同一 Node UID 的故障已解除，按自身策略撤销自己施加的污点或 cordon。Volcano 不设置额外解隔离计时器 | 保留人工维护和其他来源的约束。同名新节点按新 UID 重新判断。单卡健康由 Device Plugin 与 kubelet 恢复，不由 Job 控制器解封 |

### 5.3 昇腾设备分配

原版 Ascend Device Plugin 存在两条路径。首个原型试验 `-volcanoType=false`、`-presetVirtualDevice=true`、整卡独占，VCJob 仍指定 `schedulerName: volcano`。前者选择设备插件内的分配协议，后者选择 Pod 调度器。两者需要联合测试。不要因使用 Volcano 就直接配置依赖定制选卡的分支。

- [Device Plugin 的 Allocate 代码](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/server/plugin.go)在非定制路径使用 kubelet 传入的 ID。设备插件还有读取 PodResources、回填实际设备和组网信息的逻辑。需检查具体产品上设备 ID、逻辑 ID、物理 ID 的对应关系，尤其是部分整卡申请和同名 Pod 重建。
- 官方重调度示例使用 `-volcanoType=true`。普通部署清单与定制清单的恢复目录挂载不同。**关闭专用分配协议后，原版 TaskD 的文件通知、原生组网和续训尚未证实。** 基础资源分配成功只能证明第一步。

### 5.4 昇腾协议与写入权

在原生 `reset-config-<job>` 上由 Volcano 单写，Device Plugin 同步，TaskD 消费。禁用竞争写入路径，由平台权限和准入策略限制对受管对象的写操作。无需训练 Pod 持有 Kubernetes 写权限。每个局部恢复动作满足通知条件后，Volcano 只将 `RetryTime` 递增一次。TaskD 自行协调 Agent 故障上报和文件通知。Volcano 不跟踪进程重启次数，也不据此补发通知、扣减预算或升级到 Job。详见[接口与时序](./multi-vendor-fault-recovery-mindcluster-26.2.1.md)。

### 5.5 编排完成与实际续训

启用设备故障源时，当前[执行逻辑](../../pkg/controllers/job/job_controller_recovery_actions.go)在全组绑定后核验每个 Running 成员的分配，包含局部路径中保留的成员。已绑定但仍在等待 Allocate 的成员可以晚于局部通知完成校验。清空动作前需要全组 Running，重读时身份和资源版本保持一致，且无可归属的新故障。核验的是本次 Pod UID、节点和实际设备的对应关系。仅订阅 `PodFailed` 不要求物理卡证据。两条路径均不要求收到健康或清除报告。实际映射缺失或已确认违反隔离约束时不能报成功。

Volcano 只记录编排事实。独立验收通过现有训练日志、指标或产物比对加载位置、有效更新和持续进展。证据不够就标为待验证，不能由 Running、reset 写入或 TaskD 插件返回值推断已续训。没有现成续训能力的镜像只能证明对象恢复。

## 6. 开发拆分与合入条件

**Partition 实现位置。** 对应[分区验收](./multi-vendor-fault-recovery-acceptance.md#q--分区恢复)。

| 位置 | 实现要点 |
| --- | --- |
| [API 类型](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/recovery.go) | 增加 `RecoveryScopePartition`，同步规则及状态的枚举、API 注释、VCJob 与 CronJob CRD 及生成产物。保持最多两步 |
| [规则解析](../../pkg/controllers/job/recovery/policy.go) | 扩展 `ValidatePolicy` 和 `Plan.Local()`，`Resolve` 校验分区布局。局部步骤限 Pod 或 Partition，回退只到 Job |
| [Job worker](../../pkg/controllers/job/job_controller_recovery_actions.go) | `commitRecovery` 提交前展开目标，写入实际首步范围。重放、原组缺失处理、超时与通知分支识别两种局部范围，活跃范围必须匹配生效策略 |
| [昇腾插件](../../pkg/controllers/job/plugins/ascend/ascend.go)及[通知](../../pkg/controllers/job/plugins/ascend/reset.go) | 解除对有效分区配置的一律拒绝，按全组实际绑定和角色判断能否通知。局部通知允许 Partition，动作键和原生字节协议不变 |

**社区合入。** 策略、单一 Job worker、三种恢复范围及授权回退与测试一并开发。昇腾接入同时交付分配和故障样本、插件与 reset 协议断言。快恢相关 PR 必须通过[无卡编排验收](./multi-vendor-fault-recovery-acceptance.md#社区无卡自验证)。生产代码不提供测试开关、故障注入接口或跳过校验的路径。

**厂商兼容性。** 在 A3、A5 分别验证无定制调度器的实际分配、无 Operator 的设备视图、原生文件同步、进程恢复与持续训练。按[联合验收](./multi-vendor-fault-recovery-acceptance.md#1-验收结论如何判定)单列通过的产品组合。没有真机证据时只能声明编排验证结果，不能宣布产品已支持、与原生等价或有性能收益。
