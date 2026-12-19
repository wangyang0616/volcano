# VCJob 作业级与 Pod 级快恢源码核查

**版本说明**　下方能力对照以 MindCluster v26.2.1 发布提交为准，接口细节见 [26.2.1 对接详设](./multi-vendor-fault-recovery-mindcluster-26.2.1.md)。后文保留早期快照的评审依据，master 链接不作为发布版协议依据。

评审对象为[开发设计 v10](./multi-vendor-fault-recovery.md)。本次评审只允许引入 Ascend Device Plugin、ClusterD、TaskD 和 MindIO。早期核对版本为 Volcano `01dd1ff0b` 和 MindCluster `86cd376e6`，历史评审的相对源码链接对应这两个快照。另对照了上游提交 `ad94316f0` 的 UID 保护，差异见第 5 节。尚未在昇腾集群上验证部署组合、续训效果或恢复耗时。测试步骤与通过条件统一见[联合验收方案](./multi-vendor-fault-recovery-acceptance.md)。

## 本轮检视结论

**分支已有 Alpha 实现，昇腾完整续训仍待验证。** 首接仅复用 ClusterD、Ascend Device Plugin、TaskD 和 MindIO。能力范围以[总体设计](./multi-vendor-fault-recovery.md#本期交付范围)为准，本轮按“谁掌握事实，谁负责处理”复核。Volcano 负责策略和资源编排。厂商提供故障证据、必要的原生通知与训练协作，平台负责隔离和权限。

| 发现 | 设计决定 | 验证依据 |
| --- | --- | --- |
| ClusterD 会保留旧时间和旧故障。等待清除可能阻塞已重新分配的同卡副本 | 只在提交前取消候选、同码去重时利用清除。新成员按实际分配和有效隔离约束核验，通知与完成不查旧故障区间 | I04、I07、I08、P06、P11、R05 |
| 社区开发者没有 NPU，规则模型也无法发现真实管控组件与 kubelet 的集成问题 | 用 Kind 跑实际 Volcano 和 CPU 容器，仅在测试侧模拟设备、分配及故障报告。社区编排合入与产品续训分开判定 | [无卡自验证](./multi-vendor-fault-recovery-acceptance.md#社区无卡自验证)、J01、P01、P06、F01、T01、T07 |
| 在 webhook 重复实现策略匹配会造成两套优先级 | 调用公共 `JobOnly` 识别仅整组重建的有效规则。纯 Job 保留用户网络和 rank 配置，局部恢复自动补齐依赖。参数交给各插件处理 | [默认化实现](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go)、A11–A18 |
| 静态模板不能证明镜像、训练进程和网络可用。通用框架也不一定有物理卡分配接口 | 运行条件交部署和端到端验证。仅订阅 PodFailed 不要求设备接口。使用硬件来源时由厂商核实归属 | E01–E11、R05 |
| 整组按旧版本清理。局部目标表既多余又会漏掉已补位的成员 | Job 只保留范围和旧 PodGroup UID。Pod 另存目标，授权超时才存起点。升级时原子替换当前动作 | P10、R08、T04 |
| 首次 LIST 中的 Failed Pod 可能只入队 PodPending。普通同步可能提前将全失败作业置为终态 | 仅对已启用作业，先续接已提交动作，再检查当前失败实例，最后才走普通同步 | [现有函数回放](./experiments/fault-recovery/README.md#4-volcano-网络插件和控制器模型)、I13 |
| Pod 已有版本、创建计数和属主。每次替换再写动作注解会重复维护同一身份 | 复用现有元数据。较早创建的健康 Pod 仍有效。只在整组新建的 PodGroup 和昇腾原生 reset 上标记动作 | P08、R09 |
| 把昇腾的 reset 和 0 号约束放入框架会限制对等副本训练 | 是否允许替换由接入实现判断。没有通知要求就不创建通知对象，公共模型只核实完成条件 | [第二家厂商模型](./experiments/fault-recovery/README.md#v10-当前动作与重复投递)、R05 |
| 无 Operator 时，原厂示例依赖的 `MINDX_TASK_ID` 缺少来源 | 昇腾插件从 VCJob UID 补齐训练身份。已有文件挂载、启动方式、组网和真实注册仍须核实 | A13、E04、E07、E09 |
| 单独的故障 Condition 不能保证禁调。worker 分散也无法隔离故障节点 | 平台显式标记故障和禁调，所有 Pod 共用 Kubernetes 调度约束。保留原模板标识与缓存行为，恢复控制器不改节点和调度条件 | [标准调度](./multi-vendor-fault-recovery.md#51-恢复沿用标准调度)、[调度探针](./experiments/fault-recovery/README.md#节点禁调与解除)、P09–P11 |
| 局部动作完成后，另一次失败可能走普通整组重启 | 含局部协议时复用整组初始化，防止新 Manager 使用旧值。Volcano 只对写入防重，TaskD 内部行为交给 TaskD | E08、E16、R10 |

**资源获取与插件边界**　原先在删旧 Pod 前检查空闲容量，是为了避免无处补位。但当前空闲量无法预测可抢占资源，等待空闲还会让调度器看不到替代 Pod。取消独立容量检查和计时，保留退出及隔离要求。恢复按普通请求参与调度，现有 [preempt](../../pkg/scheduler/actions/preempt/preempt.go#L113) 和 [reclaim](../../pkg/scheduler/actions/reclaim/reclaim.go#L73) 依策略生效。[开发清单](../../installer/volcano-development.yaml#L9123) 的 actions 不含两者，须验明实际配置。插件使用[已有依赖默认化入口](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go#L235)按需补齐 svc 与 hcclrank，不参与调度或 Pod 删除。

### 作业约束复核

[用户使用约束与来源](./multi-vendor-fault-recovery.md#13-用户使用约束与来源)只列会阻止已有作业接入或改变实际恢复结果的条件。判断一项检查是否合理，先去掉它，再看用户选择的那条恢复路径会在哪一步出现错误。若只有另一条路径需要这项检查，校验范围就应收窄。

#### 从现有作业接入的角度复核

| 用户场景 | 处理方式 | 验证要点 |
| --- | --- | --- |
| 只想整组重建，已有自己的通信配置 | [昇腾适配](../../pkg/controllers/job/plugins/ascend/ascend.go)在纯 `PodFailed → Job` 路径不要求 NPU、TaskD、专用 DNS 或 rank。订阅硬件故障时单独核验设备 | `group` 不申请 NPU。`group-card` 保留自选子域和 `OnFailure`，两者都不自动添加网络和 rank 插件 |
| 平台注入日志与监控容器 | [控制器](../../pkg/controllers/job/job_controller_recovery.go)按厂商识别出的训练容器名核对退出与运行状态 | 调换容器与状态顺序，覆盖训练失败但边车存活、边车单独退出、训练容器仍在等待以及设备申请不唯一 |
| 独立声明 launcher 与 worker 两个 Task 模板 | 当前[成员遍历](../../pkg/controllers/job/job_controller_recovery_actions.go)只覆盖一个模板的全部副本 | 不能将不同模板的同一序号当成同一成员。一个模板可以创建多个 Pod |
| 希望初始化失败也按 `PodFailed` 重试 | 有初始化状态且无普通容器状态时，当前故障选择跳过。已提交动作中的替代 Pod 失败另按该动作判断 | 覆盖初始化成功后的训练失败，单独保留只有初始化状态的用例 |
| 声明两步策略但只剩一次重试机会 | 不因预算小于步骤数阻止首次运行，在动作提交时检查剩余次数 | 没有次数时不删除。双步骤仅剩一次且明确授权 `NotApplicable` 才直接选择 Job |

#### 已取消或仍需保留的检查

- **已取消固定名称、指定布局和满员调度门槛。** [hcclrank](../../pkg/controllers/job/plugins/distributed-framework/hcclrank/hcclrank.go)可按实际 Task 名映射角色。按实际节点绑定检查[设备插件清理目录的影响](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#43-从-api-到文件再到进程)。[原生专用调度器的计数条件](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#42-重置-configmap-的逐字节协议)不适用于社区控制器。Job 和 Task 的最低成员数可分别降低，仍按预期副本数核实所有绑定后才通知。
- **保留有明确风险的保护。** 无法归属设备时可能误删无关实例。替换 0 号会失去当前 TaskD Manager。同机删除可能破坏保留成员的 reset 目录。节点失联时可能出现两个训练进程同时写入检查点。各项只应约束涉及该风险的操作。
- **使用说明单独维护。** 默认值、事件写法、插件自动补齐和示例配置见[用户手册](../user-guide/how_to_use_job_recovery_zh.md)。组件安装、权限与通信见[昇腾对接详设](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#8-权限运行约束和排查顺序)。普通 VCJob 的字段不可变与分区一致性仍由[既有准入](../../pkg/webhooks/admission/jobs/validate/admit_job.go)检查。

## 与 MindCluster v26.2.1 的能力对照

**目标为固定规模下整组、单个及多个 Pod 替换和授权升级。** 同时保留四组件部署边界。端到端续训尚需 A3、A5 独立实测。

以 MindCluster [v26.2.1](https://gitcode.com/Ascend/mind-cluster/tree/v26.2.1) 发布提交 `9f1e8da40` 的训练 VCJob 为参照。先比普通拓扑、固定规模、关闭进程级恢复的 [Job 级](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L71) 与 [Pod 级](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L110) 重调度。原生可选配置和其他硬件单列。进程级原地修复、弹性训练、热切和独立 `DeviceUnhealthy` 事件不在本次比较范围。以下编号直接对应[同场景对照验收](./multi-vendor-fault-recovery-acceptance.md#c--原生能力对照)。

**判定看实际结果。** 对同一次故障比较是否触发、实际替换的 Pod 集合、健康容器是否保留、训练进程是否正确换代、旧设备与写入者是否隔离、是否自动升级和还能重试几次，最后核实全组从正确状态继续训练。换用 Job worker、`spec.policies`、`ascend-recovery`、社区调度器都允许。若因此漏恢复、扩大重建、需要人工介入、丢失可用资源或更早耗尽预算，就构成功能差异。

### 按恢复粒度看剩余差异

| 范围 | 已设计的行为 | 仍有的差异与风险 |
| --- | --- | --- |
| Job | 全组更换，保留 VCJob，重走正常调度 | 失联无隔离时等待。冷启动、加载与进度取决于原有训练环境 |
| Pod | 一次替换已知非主故障成员，原版 TaskD 管进程 | 原生文件同步和 Agent 未上报时能否续训待证 |
| Pod 到 Job | 明确授权和预算内只升级一次 | 补位超时按墙钟计算。纯调度等待未获超时升级授权时继续排队。编排完成后的静默卡死不自动升级 |
| 共同约束 | 只对已归属的故障或显式订阅的失败执行 | 无 NodeD，覆盖范围较窄。换主后缺少故障新发证据时可能漏触发。预算与拓扑也有差异 |

### 恢复范围和自动回退

| 编号与场景 | 原生行为或证据 | v10 结果及差异 |
| --- | --- | --- |
| C01　直接 Job | [销毁全部训练容器、隔离、重新调度并拉起](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L97)。启用重调度后 Job 为默认粒度 | **目标一致，待真机。** 显式选择 Job。重新准入 PodGroup，不要求额外的训练进度回报 |
| C02　单个普通非零成员 | [只替换故障相关 Pod，所有训练进程重拉](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L135) | **目标一致，待真机。** 8 个中只换 1 个，7 个健康容器保留。原版 TaskD 能否实际重组见 C07 |
| C03　同时坏多个非主成员 | 普通拓扑先[逐个标记故障成员](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L49)，再做[逐成员选择](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L409)。输入 3、6 时选出 3、6。[无卡回放](./experiments/fault-recovery/README.md#原生重调度的范围选择)已验证选择函数 | **目标对齐，待 P06–P08。** 同批 3、6 一次提交，共扣一次。提交后新增故障按 C06 处理 |
| C04　0 号、上限和角色 | [常规说明](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L119)为 0 号直接 Job。[上限](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/01_configuring_fault_handling_policies.md#L30)设为 `pod` 时，[选择函数](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L416)先限制范围。[主成员判定](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L352)还排除特定 worker 标签。两种例外在回放中都只选中 0 号，未证明后续能续训 | **有条件对齐**。首接固定 0 号为 Manager。`[Pod, Job]` 须有 `NotApplicable` 和预算才能直接 Job，省略 `fallbackOn` 只含 `Failure`。`[Pod]` 不升级且不能替换 Manager。只限制范围时两边都不能擅自整组，局部可恢复性另验。不能把标签例外当成普通 VCJob 保证 |
| C05　补位长期 Pending | [故障缓存](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L351)中旧实例删除完成、分配数仍不足 `minAvailable` 时，普通路径在[允许升级且关闭进程级恢复](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L427)时计数。第 [12](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/common/util/constants.go#L249) 次清除已执行标记，[后续调度可再次选整组](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L1202)。普通路径上限为 Pod 时跳过。此处不含 C16 的超节点分支 | **触发机制不同。** 授权 Timeout 才计算从提交起的自然时间，包含排队。否则正常排队。没有容量预检或暂停计时。会话数无法直接换算成秒 |
| C06　局部重建后再次失败 | [新 Pod 失败会重新打开删除判断](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L548)，受缓存、角色、策略上限和后续调度影响。不能由“允许回退”推出每次启动失败都立即整组 | **行为有差异。** 当前 Pod 动作未完成时，新故障导致该范围不足按 Failure 处理，只有获授权才能升级一次。完成后独立新故障重新匹配 |
| C07　故障进程或 Agent 来不及上报 | 普通 Pod 模式除 [TaskD 自主判断](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L186) 外，原生[调度会话关闭前](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/factory.go#L555)还有[按条件更新 reset](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/job.go#L453)的路径。当 `SchedulingTaskNum == 0` 且通过模式与去重检查时，按[局部调度标志](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/plugin/factory.go#L129)递增 `RetryTime` 或归零 | **验证端到端续训。** 全组绑定补齐后，Volcano 按原生协议更新一次 reset。Agent 缺报时仍核实实际进度。TaskD 内部重启次数只供排查，单凭次数差异不判失败 |

### 两种粒度共用的故障、资源与续训约束

| 编号与场景 | 原生行为或证据 | v10 结果及差异 |
| --- | --- | --- |
| C08　设备故障命中和清除 | 常规判定会取[节点不健康卡清单](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/node.go#L121)与[任务实际用卡的交集](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/task.go#L115)，[组装原因](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L1044)时过滤 `NotHandleFault`。故障明细、健康清单和作业归属各有用途 | **统一按当前分配求交，保留保守限制。** 同一完整视图中不健康清单、可处理级别和有效分配一致才触发。隔离类需确认实际占用，复位类不并发处理。缺少明细、跨片冲突或 A5 映射不明时仍可能比原生少触发。分别验明故障去重和恢复可分配。清除丢失可能漏识别同码复发，不能阻塞已提交动作。 |
| C09　节点、网络、关联和亚健康 | [节点数据](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/node.go#L241)和[任务分类](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L1121)还判断节点不健康、非首轮节点缺失、适用的 DPU/RDMA 影响、关联故障及亚健康。[可选策略](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/01_configuring_fault_handling_policies.md#L47)允许忽略或按条件退出重调度。单独一条网络告警不保证触发 | **覆盖较窄**。无 NodeD。Node Ready、污点和可选 NPD 默认用于诊断。启用可信来源、故障归属明确且节点已显式禁调才可据此触发。无完整网络、公共故障、关联域推导或亚健康退出策略。节点仍 Ready 的局部故障可能漏报。需按源证明影响域、隔离、解隔离与重调度，不能把 NPD 当成全部原生信号 |
| C10　业务异常和信号乱序 | [无条件重试](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/15_yaml_configuration.md#L411)要求异常能转为失败且有可用次数。[原生 VCJob 配置](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/15_yaml_configuration.md#L426)按场景去掉普通策略或用 `PodFailed → Ignore`，让原生插件接管。硬件可在 Pod 仍运行时单独触发 | **配置可映射，时序有差异**。目标侧若两类故障都要快恢，显式订阅两个事件的 `Recover`。只复制 `Ignore` 不会启动业务快恢。保留普通 `PodFailed → RestartJob` 时仅提交前可关联，窗口初值 10 秒。普通重启先提交会失去局部机会。全员同时失败时在普通终态判断前先裁决有效请求，见 I13 |
| C11　重试次数和连续故障 | [VCJob 文档](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/15_yaml_configuration.md#L120)描述 `maxRetry` 缺省或 0 时默认 3 次重调度，并规定与 `fault-retry-times` 的组合上限。[原生插件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L611)在重启调用成功且原因为 `PodFailed` 时扣业务余量。该点尚未证明训练已恢复 | **预算不等价。** 实际提交的局部和 Job 动作各计一次。`spec.maxRetry: -1` 可取消 Job 次数上限。重复投递不扣，跳过局部直达 Job 只扣一次。TaskD 内部余量独立 |
| C12　失联和删除超时 | [原生删除策略](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/06_api/15_yaml_configuration.md#L143)可配置 `force` 或 `grace`，后者文档默认 15 分钟后可转强删，[实现按宽限期判断](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L343)。删除对象本身不能证明远端已停止写入 | **有意保留的安全差异**。v10 未确认退出或隔离时阻塞，禁止凭超时强删并复用同一 rank。网络分区下自动恢复率可能降低。若要达到同样可用性，须有可核实的旧进程、通信或存储隔离证据且能自动继续，不能用强删替代隔离 |
| C13　避让、备用卡与布局 | [原生说明](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/00_feature_description.md#L70)要求隔离坏设备，优先未导致本次重调度的节点。能否留在同机受具体资源与调度策略限制 | **放置策略有差异。** 按实际绑定保护需保留成员的节点共享目录。没有原厂优先换机逻辑。集群未禁调的节点仍可使用其余健康卡。解除禁调后，待调度 Pod 可重新竞争原机资源。抢占与回收按现有策略执行 |
| C14　首份检查点前、加载与回滚 | [原生重调度](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L105)描述重新拉起，[训练恢复](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/02_configuring_training_recovery.md#L9)另要求训练侧保存和加载。未见普通重调度把已提交检查点作为删前统一前提，不能承诺无检查点时保留进度 | **由工作负载决定。** 不在删前选择或冻结检查点。对比冷启动、实际加载版本、丢失步数及持续训练。不能把重新拉起等同于进度恢复 |
| C15　编排后卡死和再次触发 | [Device Plugin 检测](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/hangdetection/hang_detector.go#L291)按指标和持续阈值判断。发布包的 [`200001002`](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/build/faultCode.json#L15) 位于 `NotHandleFaultCodes`，可[调整处理级别](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/04_fault_detection_and_diagnosis/03_configuration/05_task_hang_detection.md#L61)。检测、汇总与实际触发是三件事 | **默认不保证再触发。** 只有新的有效来源或当前 PodFailed 才重新评估。Volcano 不从日志或无进度推断故障 |
| C16　部署、产品与组网 | 发布版列出[Job](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L84) 与 [Pod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L125) 的产品和框架矩阵，其中 A3 列出 PyTorch 与 MindSpore，A5 对应的 950PR/950DT 列出 PyTorch。Pod 模式另有 [RankTable 挂载和拓扑限制](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md#L116)。[超节点和多层级路径](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L424)可以按故障域扩大范围，[950 相关分支](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule_v2.go#L51)还有不同规则。产品表不保证每种 VCJob 组合都可用 | **首接范围受限。** A3、A5 分别验证独占整卡、一个固定副本数的 Task 模板、每 Pod 一个申请 NPU 的训练容器和多个可选辅助容器、等进程数的 PyTorch 组合。静态 RankTable、超节点与专用分组升级不在首接范围 |

**恢复速度和回滚量另行比较。** 原生可按条件启用 [ACP 异步检查点、TTP 临终保存](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/02_recovery_acceleration.md#L60)、[内存加载](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/02_recovery_acceleration.md#L139)及[通信初始化优化](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/02_recovery_acceleration.md#L155)。这些配置有各自的依赖。首接只以 MindIO ACP 共享持久路径和完整提交为基线，未承诺临终保存、零步回滚或相同建链耗时。对照 C14 时先固定双方的保存周期和加载方式。若参照作业依赖上述选项，另记能否沿用、实际回滚步数和追平时间。

### 开发优先级与发布口径

社区 PR 先通过无卡编排测试。厂商联调优先验证 C07、C08、C16。若原版组件无法稳定通知或重新组网，记录失败组合，不能要求客户补脚本。功能、能力对照和性能收益分别验收。只有 Job 成功、Pod 全部升级时，不能发布为两种粒度均已支持。

## 分区恢复增量复核

[本次设计](./multi-vendor-fault-recovery.md#43-partition-级路径)新增 `Partition`，保持一个局部动作和至多一次向 Job 回退。下方 v10 记录及原厂 C01–C16 是原有对照基线。新增范围单独按 [Q01–Q09](./multi-vendor-fault-recovery-acceptance.md#q--分区恢复)验证，不能复用 Pod 成功结论。

| 核查位置 | 分区恢复约束 |
| --- | --- |
| [恢复枚举](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/recovery.go#L25)和[策略校验](../../pkg/controllers/job/recovery/policy.go) | 增加 Partition 和 Partition → Job，保留最多两步。控制器按有效规则核实 Task 分区定义，公共 API 无设备或训练框架专属字段 |
| [提交与重放](../../pkg/controllers/job/job_controller_recovery_actions.go) | 先计算分区并集再检查全部目标。保留旧 UID，写实际范围。重放、原组缺失、到期复核与通知均复用局部路径 |
| [插件](../../pkg/controllers/job/plugins/ascend/ascend.go)和[通知](../../pkg/controllers/job/plugins/ascend/reset.go#L103) | 支持有效布局，展开后判断 Manager 限制。分区级恢复整批只通知一次，无需修改厂商组件 |

## v10 公共 API 复核

评审目标是让用户从一条规则读出触发事实、允许重建的范围和进入下一步的条件。下列拼写是 Volcano 提案。Kubernetes 和其他编排系统的接口用作语义参考，厂商故障码不进入公共枚举。

| 评审对象 | 决定 | 依据和边界 |
| --- | --- | --- |
| `PodFaultDetected` | 采用工作负载事件 | 与 [PodFailed、PodEvicted](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/events.go#L26) 采用一致的对象命名。必须将外部故障归属到具体 Pod UID，允许 Pod 仍在运行。Kubernetes 的 [DisruptionTarget](https://kubernetes.io/docs/concepts/workloads/pods/pod-condition/#disruptiontarget) 涵盖驱逐和抢占等中断，不能代替此事件 |
| `Recover` 与 `recovery` | 保留一个动作和同条规则内的参数 | [现有 Restart 和 Resume 动作](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/actions.go#L28) 已有固定含义。新动作支持整组重建、局部替换及条件升级。命名为 RecoverJob 容易让用户误以为一定重建整组，按范围增设动作又会重复编码步骤顺序。这是 LifecyclePolicy 的首个动作专属参数，类似 Kubernetes [Queue 与 queuing 的条件关联](https://kubernetes.io/docs/reference/kubernetes-api/flowcontrol/priority-level-configuration-v1/#LimitResponse)。其他动作不增加空参数 |
| `steps` 与 `scope` | 保留，明确步骤顺序与替换范围 | [JobSet 失败规则](https://jobset.sigs.k8s.io/docs/tasks/failure_policy/)的首个匹配决定动作，[Tekton 步骤](https://tekton.dev/docs/pipelines/tasks/#specifying-a-timeout)可各有时限。本提案的恢复步骤按条件推进，一旦成功即停止。scope 表示替换哪些副本，健康 Pod 内部的进程仍可能重新启动 |
| `timeoutSeconds` | 新步骤使用正整数秒，旧规则的 `timeout` 保留 | [Kubernetes API 单位约定](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#units)要求时长字段在名称中标单位。现有规则的动作前延迟与步骤执行时限起算点不同，分别验证。只有授权 Timeout 的非末步设置升级时限，其他步骤不计时 |
| `fallbackOn` | 保留，补充显式 `NotApplicable` | 旧稿在执行前可以直接跳过 Pod，导致仅选择超时回退也可能重建整组。现在提交前不适用、提交后明确失败、执行到期分别授权。[Argo 的重试分类](https://argo-workflows.readthedocs.io/en/latest/retries/#retry-policies)也区分执行失败和控制器错误。Volcano 的下一步可能扩大范围，API 短暂错误只重试调和 |
| 预算 | 复用 Job 的 `maxRetry`、`retryCount`、`version` | 提交动作与记账同次状态更新。动作键从 Job UID、版本和计数导出，不另发编号 |
| 当前恢复 | `status.recovery` 共用 `scope`、`podGroupUID`，局部按需使用 `targets` 和 `startedAt` | 只保存无法从当前对象安全反推的范围、起点和旧身份。拒绝同组冲突步骤，不存规则快照、倒计时或逐副本进度 |
| 编排结果 | 完成清空，诊断使用已有状态、事件和日志 | 无新增 JobPhase 或恢复条件列表。历史明细由测试归档，日志丢失时不能从 Job 还原完整历史 |

**兼容性提醒。** 新 API 已在本分支实现，默认关闭。更新 CRD、webhook 和 controller 后再启用新规则。尤其要用严格字段校验提交测试样本，确认拼错的步骤时限不会被裁剪后按默认值执行。旧控制器不理解新动作，降级前必须处理已启用作业。验收用例见[联合验收](./multi-vendor-fault-recovery-acceptance.md)。

## 一、先解决会阻断昇腾首接的问题

### 1. 区分 ClusterD 的输出和旧 rescheduler 的内部缓存

ClusterD 发布的节点和设备视图是 `mindx-dl/cluster-info-node-cm` 和分片的 `cluster-info-device-<i>`。旧方案中的 `volcano-system/vcjob-fault-npu-cm` 由 Ascend-for-Volcano 的重调度逻辑组织故障节点和剩余重试等缓存，再由调度插件写出。旧组件退出后，该对象可能不存在，也可能一直保留旧值。

首接监听 [ClusterD 集群资源视图](https://github.com/Ascend/mind-cluster/blob/master/docs/zh/scheduling/06_api/04_clusterd/00_cluster_resources.md)，结合受保护的实际分配识别作业。按分片维护快照，处理空分片、重分片、断线重列和冷启动。标准 Pod 失败事件是另一个显式可选输入。不能将任务所在节点的任意告警直接当成本任务故障。

- 用节点身份、资源类型和物理卡 ID 建反向索引，交叉核对实际分配记录（昇腾候选字段为 `huawei.com/AscendReal`）、Pod UID、控制器属主和 Job UID。按节点作用的故障走节点索引。仅凭资源请求、同节点部署或 Pod 名称，证据不足以删除 Pod。
- 将“禁止新分配”和“必须中断当前训练”分别判断。厂商负责解释故障级别、作用范围和恢复信号。通用策略只处理明确授权的动作。数据过期、映射缺失则重查并报告，不能把一个分片暂时消失当作故障解除。
- 持续故障不能随新 UID 重开。优先核对原始发生时间和分配区间。重列仍检查当前分配区间，缺少可信发生时间时告警并复核。时间戳前进或长时间静默均不等于清除。仅提供单向事件的厂商可用独立事件身份和可信发生时间区分新旧，无需提供清除接口。

源码依据见 MindCluster `component/clusterd/pkg/application/resource/report.go:163–204`，`component/ascend-for-volcano/internal/rescheduling/{type.go:39–45,cache.go:222–249,task.go:77–95}` 和 `plugin/factory.go:652–697`。

### 2. 原版 Device Plugin 能否配合标准调度

**评审判断**　从源码看具备试验条件。应优先验证普通整卡分配与故障上报，不能把原厂重调度场景的认证范围直接推广到这个组合。以下路径均指 MindCluster `component/ascend-device-plugin/`。

| 需要证明的能力 | 源码发现 | 最小实验 |
| --- | --- | --- |
| 无指定物理卡也能运行 | `main.go:56,72,160` 为参数和约束。`pkg/server/plugin.go:207–248,1311–1362` 中 `UseVolcanoType=false` 时走 kubelet ID 路径，跳过 `useVolcano` | 使用 `schedulerName: volcano` 与 `-volcanoType=false`。分别申请单机所有卡及部分卡，确认无预选卡注解仍可启动、设备数量和 ID 正确 |
| 无额外节点代理也能获得分配 | `pkg/server/plugin.go:563–572,655–718` 读取本地 PodResources，`pkg/server/manager.go:1183–1235` 回填缺失的注解，`pkg/device/ascendcommon.go:1001–1047` 写设备和组网信息 | 明确 Kubernetes ResourceID、昇腾逻辑/物理 ID 与 ClusterD 上报的映射。测试节点重启、同名新 Pod、用户预填伪注解、分配先于回填。缺少可信归属时无删除 |
| 设备故障能被调度路径感知 | `pkg/server/manager.go:503–525,754–777,1041–1056` 分别有设备健康通知与上报路径。独立验证到 kubelet 的设备健康和到 ClusterD 的故障数据 | 交错注入两侧信号，检查 Pod 仍 Running 时可定位，未知状态不触发破坏性动作。仅当故障 ID 已被节点侧屏蔽才允许原节点重用 |
| 无定制调度器时 TaskD 仍能读到重置状态 | 普通 [ascendplugin.yaml](https://github.com/Ascend/mind-cluster/blob/master/component/ascend-device-plugin/build/ascendplugin.yaml) 与 [另一份清单](https://github.com/Ascend/mind-cluster/blob/master/component/ascend-device-plugin/build/ascendplugin-volcano.yaml) 的差异包含 `/user/restore/reset` 挂载。`pkg/device/ascend910.go:145–153` 和 `pkg/device/ascendtolerance.go:122–154,235–268,346–364` 有监听及落盘路径 | 只调整允许组件的配置，验证 `reset=true` 标签、作业身份、文件权限、目录可见性和更新延迟。优先限定为训练 Pod 只读本作业目录，禁止任意读写其他租户文件。若不满足，不能声明支持该 Pod 快恢模式 |

官方重调度示例 `docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/03_examples_and_verification/menu_examples_and_verification.md:33` 使用 `-volcanoType=true`。所以 `false` 是新组合的验证选项，绝不能写成已验证的安装建议。尤其要验证部分卡分配，整节点请求在某些条件下也会跳过预选卡逻辑，单靠整机用例可能掩盖依赖。

**隔离的责任**　[设备健康上报](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/#device-plugin-and-unhealthy-devices)能改变资源计数，调度器据此无法判断卡号。坏卡由节点设备分配链路屏蔽，整机故障由集群在 Node 上显式禁调。仅有告警、错误容忍或调度配置未执行禁调时，不能承诺隔离。此前在开启可选缓存且跨命名空间复用同名模板时观察到的容忍结果误用，属于通用调度器问题，独立跟进。快恢不改变缓存键、算法或配置。

### 3. 无 Ascend Operator 和 NodeD 时验证启动、上报和组网

MindCluster 的 VCJob 整卡静态组网流程中，Volcano 创建 PodGroup 和 Pod，Ascend Operator 仍根据分配结果写入 `hccl.json`。现有 [hcclrank 插件](../../pkg/controllers/job/plugins/distributed-framework/hcclrank/hcclrank.go#L83) 提供 rank 索引，首接不负责静态表发布。ClusterD 安装指南要求先启动 Ascend Operator，源码中 ACJob 和 VCJob informer 分别异步启动。仅凭这个依赖关系无法断言缺少 ACJob CRD 后整个 ClusterD 必然无法运行。

按约定组件部署，测试无 AscendJob CRD 时的首次启动和重启，区分进程存活、持续报错、VCJob 识别、设备故障视图更新、训练首次建链及换卡重建。安装指南同时说明 Device Plugin 与 NodeD 均存在时才有全量信息。需要单独注入设备故障和 Kubernetes Node 状态变化，不能把缺失的节点数据解释为健康。若 ClusterD 的所需能力不可用，则记录为当前版本不兼容，不能用其他故障源代替昇腾链路验收。

首接使用原有 torchrun 组网。服务发现和 rank 注解不能代替完整静态 RankTable，依赖此表的作业必须标明不支持。新增插件校验配置并按需注入作业身份。

依据见 MindCluster `docs/zh/scheduling/04_usage/03_basic_scheduling/03_full_npu_scheduling.md:104–110`、`05_developer_guide/00_installation_deployment/00_manual_installation/06_clusterd.md:6`，以及 `component/` 下的 `ascend-operator/pkg/ranktable/plugins.go:211–229`、`clusterd/main.go:95–113`、`clusterd/pkg/interface/kube/informer.go:906–927`、`taskd/taskd/python/toolkit/fault_checker/fault_check.py:176–193`。

### 4. 训练运行时的协作边界

普通重调度只替换故障 Pod 也可能重新拉起全部训练进程。保留目标外 Pod、容器和共享网络资源由 Volcano 保证，进程重组由原版 TaskD 管理。测试对照 Pod UID、容器重启次数、训练进程和实际进度。

原方案有多个路径写入 `reset-config-<job>`。新方案排除了昇腾调度插件的写入，仍需核对 Device Plugin 热复位、ClusterD 进程恢复与 Volcano Job worker的写入边界。应按模式和阶段逐项定义创建、更新和清理权限。所核代码中 `restartType` 是与 `reset.json` 并列的 data 键，另有校验字段。TaskD 会观察 `RetryTime` 变化，Device Plugin 存在将 ConfigMap 写入节点文件的路径。API 更新成功不能证明各进程已经读到新值。不得将 Volcano 的重试计数直接当成 `RetryTime`。若不能可靠隔离其他写入者，先关闭冲突模式。进程模式还要区分 PodGroup 上 `ProcessRecoverStrategy` 键缺失与空值，ClusterD 会按键是否存在判断平台模式。

**已有可复用的身份信息**　[Volcano 创建 Pod 时](../../pkg/controllers/job/job_controller_util.go#L150)已写入 `volcano.sh/job-name` 标签。Device Plugin 的 `pkg/common/common.go:670–684` 和 `pkg/common/constants.go:439–444` 会读取这个键。TaskD 的 `taskd/go/common/constant/const.go:439` 和 `taskd/python/toolkit/constants/constants.py:25–32` 定义了重置文件路径。先验证现有标签、ConfigMap 名称、命名空间、实际卷和文件版本能否贯通。标签仅用于定位，作业同名重建仍须校验 UID。

**26.2.1 补充复核。** [原厂两种路径与源码依据](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#51-普通重调度与进程级恢复的区别)表明，特定进程级修复会等待正常 rank 的最大步数超过恢复点，再经 TaskD 向 ClusterD 报告策略结果。普通 Job、Pod 重调度没有相同的强制回执。当前组合关闭该进程模式，不使用 `ProcessRecoverStatus` 判定编排完成或实际续训。

**首接选择。** 仅按原生重调度语义更新 reset，已有训练环境自行执行。没有控制器专属的训练成员管理、检查点提交或回报协议。

依据见 MindCluster `docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md:97–143,168–174` 及 [Volcano 对接协议](https://github.com/Ascend/mind-cluster/blob/master/docs/zh/scheduling/06_api/01_volcano.md)。对应 `component/` 下的 `ascend-device-plugin/pkg/{kubeclient/client_server.go:239–288,device/ascendtolerance.go:346–364}`、`clusterd/pkg/domain/common/utils.go:106,176–228`、`ascend-for-volcano/plugin/job.go:494–520` 及 `taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go:87–138,342–367`。

**TaskD 内部行为。** 同一文件 `pod_rescheduling.go:187–232` 先检查是否走 ClusterD 指令分支，再根据故障 rank 选择动作，普通模式还会检查重置计数变化。Agent 0 故障有专门的跳过逻辑。`RetryTime` 只比较是否变化，不能把它当作天然防重令牌。管理面测试覆盖通知写入成功但返回超时，确认重读后不会再次递增计数。原版自主恢复与文件通知重叠由 TaskD 处理，Volcano 不引入仲裁、补偿或进程级状态。

**部署证据。** MindCluster `docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/01_configuring_fault_handling_policies.md:104–194` 给出训练镜像适配、TaskD 端口、Manager 启动与框架变量要求。`component/ascend-device-plugin/pkg/common/file_manager.go:156–167` 定义节点文件名。`component/ascend-for-volcano/plugin/{type.go:84–87,job.go:494–520}` 和 `common/util/util.go:250–270` 用于核对外部消息与校验码格式。Volcano 仅实现对外协议，不能依赖这些组件运行。

## 二、Volcano 现有重启路径需要补齐的保护

### 5. 保留一个 Job 生命周期写入者，故障监听负责唤醒它

**与上游实现对照。** 设计分支和本地 `center/master` 快照有差异。开发时应先核对目标分支，避免重复实现已经合入的保护。

- 上游 `ad94316f0` 已按 [Job UID 取缓存并校验请求](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L387-L397)，[定向重启检查 Pod UID](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L78-L87)，并为[失同步标记](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/helpers/helpers.go#L237-L240)、[删除 Pod](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L978) 和[删除 PodGroup](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L294)增加 UID 条件。这些保护直接复用。
- 仍须处理跨事件互斥和换主重放。上游[延迟回调](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L539-L567)校验 Job 身份和版本后仍会直接执行动作，[状态重建](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L638-L664)逐字段复制。当前恢复记录需要显式保留。启用快恢的作业应当让延迟动作回到同一个 Job worker 处理。

建议新增恢复控制逻辑，但把最终决策与执行放在现有 Job worker 的串行调和路径内。独立监听器只维护故障与分配索引、投递 Job key。以下冲突仅靠两个 controller 分别重试 `UpdateStatus` 无法解决。

[addPod](../../pkg/controllers/job/job_controller_handler.go#L184) 和 [updatePod](../../pkg/controllers/job/job_controller_handler.go#L272) 产生事件的方式不同。[runningState](../../pkg/controllers/job/state/running.go#L68) 在普通同步时可能依据全部副本的结果进入终态。[延迟动作](../../pkg/controllers/job/job_controller.go#L485) 也会直接调用 Execute。只增加一个新事件处理分支无法覆盖这些入口。首轮列表、事件、定时唤醒均应在同一 Job worker 中处理，并重新检查当前对象。

| 原有行为与源码 | 对恢复的影响 | 建议处理 |
| --- | --- | --- |
| [syncJob 重建 JobStatus](../../pkg/controllers/job/job_controller_actions.go#L617) 后整体赋值 | 即使无版本冲突，也可能清空新增的恢复字段 | 同一 worker 负责合并并持久化 Job phase、恢复状态和预算。回归测试覆盖每条更新路径 |
| [Job 更新过滤](../../pkg/controllers/job/job_controller_handler.go#L102)与 [PodGroup 更新过滤](../../pkg/controllers/job/job_controller_handler.go#L479) 主要关注 spec 或 phase | 只有恢复状态或原生通知改变时，流程可能永久等待 | 监听相关字段，按需观察实际分配。仅在授权超时升级时从 startedAt 和不可变策略重算时刻，换主时重新入队 |
| [显式 Action 提前返回](../../pkg/controllers/job/job_controller_util.go#L202)，[延迟动作直接执行](../../pkg/controllers/job/job_controller.go#L478) | 旧的超时动作可能在新 Pod 已运行后再触发一次重启 | 所有破坏性入口都在执行前复查实例身份和当前决策。延迟回调仅重新入队，不直接调用状态机 |
| [finishedState](../../pkg/controllers/job/state/finished.go#L27) 对作业终态执行整组清理 | 直接将单步快恢失败映射为 Job Failed 会绕过用户的回退授权 | 分离恢复结果与作业主状态，补测仅 Pod 失败后的普通同步、预算耗尽和用户终止 |
| [syncJob 补齐缺失副本](../../pkg/controllers/job/job_controller_actions.go#L496) | 停训、隔离未完成即可能重建 | 依据已提交范围、源 UID、现有 Pod 和隔离事实计算可补建范围，不另存阶段 |
| [定向删除仍执行插件清理](../../pkg/controllers/job/job_controller_actions.go#L248) | [svc](../../pkg/controllers/job/plugins/svc/svc.go#L159) 可删 Service 和 NetworkPolicy，[ssh](../../pkg/controllers/job/plugins/ssh/ssh.go#L115) 可删 Secret | 定向恢复默认保留共享对象，单独通知需要刷新的插件。未验证的组合拒绝启用局部恢复。旧插件回到 `OnJobDelete` 仍有风险 |

**采用一条生命周期规则承载有序恢复步骤。** 现有 [LifecyclePolicy](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L198) 已有 `event`、`events`、`exitCode`、`action` 和动作前的 `timeout`。[applyPolicies](../../pkg/controllers/job/job_controller_util.go#L190) 先看 Task，再看 Job，同层命中后返回。[准入](../../pkg/webhooks/admission/jobs/validate/util.go#L62) 限制同层重复事件。两条规则无法表示第一步开始后超时或失败再进入第二步。新增动作 `Recover` 使用同一规则内的 `recovery.steps`，每步设置 `scope`，非末步可选择 `fallbackOn`，授权 Timeout 时可指定 `timeoutSeconds`。具体组合、冲突裁决与计时边界见[设计第 3、4 节](./multi-vendor-fault-recovery.md)。

| 当前代码路径 | 开发时应防止的问题 |
| --- | --- |
| [bus 事件枚举](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/events.go#L19) 和 [AnyEvent 匹配](../../pkg/controllers/job/job_controller_util.go#L235) | 新增 `PodFaultDetected` 后，Task 和 Job 两处都需排除通配符对该新事件的隐式匹配。其他事件仍按原规则处理。同步更新 CRD 枚举和 webhook 允许列表 |
| [退出码校验分支](../../pkg/webhooks/admission/jobs/validate/util.go#L65) 与 [Command 请求](../../pkg/controllers/job/job_controller_handler.go#L437) | 动作与 recovery 参数的联合校验应在事件和退出码分支之前。显式命令会预填 Action，不能凭该字符串启动快恢。硬件事实由受信来源归属后交给策略匹配，禁止预填动作 |
| [Pod 延迟动作清理](../../pkg/controllers/job/job_controller.go#L415) 和 [动作类型推断](../../pkg/controllers/job/job_controller_util.go#L463) | 不能把 Running 视为外部故障已消失。新事件按 Pod UID 重新检查故障证据。Recover 不能因未知动作默认归为 Job 就直接整组处理，必须先解析步骤 |
| [GetStateAction](../../pkg/controllers/job/job_controller_util.go#L440) 与 [worker 分发](../../pkg/controllers/job/job_controller.go#L374) | 匹配时读取步骤，在普通动作前分流 Recover。首接同组步骤唯一，按当前 scope 可重新定位。延时回调仅唤醒 worker |
| [Task 分区定义](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L285)、[分区标签](../../pkg/controllers/job/job_controller_util.go#L176)和[分区目标查找](../../pkg/controllers/job/job_controller_actions.go#L122) | 既有分区按 Task 和分区 ID 定位，普通分区重启无法证明训练已恢复。本次 `scope: Partition` 复用 Task 分区映射。展开全部命中分区，冻结每个目标的旧 UID，整批核实退出后才补位。既有 `RestartPartition` 不变 |

### 6. 连续故障只用一条调和路径

对照[连续故障与幂等规则](./multi-vendor-fault-recovery.md#33-连续故障与幂等)。

1. 同一批故障 UID 去重，提交范围后固定。旧 UID 的迟报不操作同名新 Pod，持续的硬件故障不能转给新分配。
2. 局部动作未完成时，新增独立故障使本步失效就判断 Failure 授权。已完成后才重新选策略。明确失败不能转成超时扩大权限。
3. 重入先看 Job 是否已提交、目标 UID 是否已换、所需通知是否已经提交。分别用状态条件更新、UID 删除前置条件和同次写入数据与动作键保证重放安全。写结果未知先重读。没有跨对象原子事务。

[Running 路径](../../pkg/controllers/job/state/running.go#L35)会增加 `RetryCount`，[Restarting 路径](../../pkg/controllers/job/state/restarting.go#L31)在有限重试时按 `>= maxRetry` 判断失败，期间再次定向重启也没有相同的自增逻辑。[默认化逻辑](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go#L161)会将零值改为默认值。因此不能先在恢复模块扣一次，再调用原动作重复扣，也不能把 `maxRetry: 1` 宣传为保证一次成功重建的机会。建议沿用当前 Job 预算语义，用一处代码按实际提交的重启动作记账。同一动作重放不扣，已执行的 Pod 恢复再升级到 Job 重启另算一次，显式允许跳过的动作不扣。用默认值、1、2 及最后一次回退锁定边界。特别要测试最后一次有效尝试。现有 [killPods](../../pkg/controllers/job/job_controller_actions.go#L162) 在有限重试时读取 `retryCount >= maxRetry - 1` 决定是否保留终态 Pod。若快恢已预先扣账再进入这个分支，可能留下失败的同名 Pod，阻止新副本创建。局部按冻结的源 UID 替换，整组按控制属主和旧版本找齐成员，再分别以实读 UID 条件删除。不能用扣账后的计数重新计算是否保留旧实例。

## 三、让第二家厂商真的接得进来

### 7. 保留现有 controller 和 VCJob 插件，分清四处变化

按现有插件名选择接入，不让用户再声明一个 provider，不把通信协议或训练框架要求写入公共策略。具体职责见[接入调用点](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#62-跨厂商边界)。

| 谁实现 | 向下一环提供什么 | 有哪些可选项 |
| --- | --- | --- |
| 故障源和设备关联模块 | 有效期、涉及的资源及其实际占用者、对现有作业的影响、对未来分配的限制 | 可来自 ClusterD、其他厂商事件或集群健康服务。厂商码不进入核心策略 |
| 现有 Job worker | 控制范围、预算、终止与回退 | 不解析设备故障码或训练进程状态 |
| VCJob 插件及厂商接入 | 核验环境，按需补齐原生训练身份、同步原生通知 | 不需要训练侧通知的厂商可跳过，公共状态不携带厂商字段 |
| 社区调度器和节点 Device Manager | 社区调度器按约束绑定节点，kubelet 和 Device Plugin 执行设备分配 | 仅当已有约束无法满足通用场景时另提调度能力。故障恢复不引入厂商专用调度算法 |

按资源变化找到受影响 Job，再核对当前快照。避免按作业轮询或另建处理训练程序的公共框架。

**API 与交付**　在现有 Job 和 Task 的 `policies` 中增加 `Recover` 动作和 `recovery.steps` 参数，使用 `status.recovery` 记录进度。故障输入经 `PodFaultDetected` 或已有 `PodFailed` 明确订阅。新增 `ascend-recovery` 作业插件，配套更新 [Job 插件注册表](../../pkg/controllers/job/plugins/factory.go#L34) 和[准入校验](../../pkg/webhooks/admission/jobs/validate/admit_job.go#L190)。无需调度器动态加载机制。

**信任边界**　只允许受信任的组件提交能触发删除的故障和分配证据。用户可写的 Pod 注解、同名 ConfigMap 或自报故障不能直接授权重启其他 Job。按命名空间和属主校验目标，限制协议写入权限。厂商监听逻辑只读。它与 Job worker 共用进程和服务身份，代码分工不构成 RBAC 隔离。平台限制设备注解和 reset 对象的写入，不向 VCJob webhook 增加全局 Pod 或 ConfigMap 拦截。

**扩展验证**　先用只支持 Job 的模拟实现，再用不区分 0 号且没有通知协议的对等副本实现，跑通直接 Job、局部和一次回退。模型不代表第二家真实产品已可用。第二个产品若需要新恢复粒度或不同的交接流程，再按具体需求评审，不提前设计新的生命周期。
