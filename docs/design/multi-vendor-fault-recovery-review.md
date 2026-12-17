# VCJob 作业级与 Pod 级快恢源码核查

评审对象为[开发设计 v5](./multi-vendor-fault-recovery.md)。本次评审只允许引入 Ascend Device Plugin、ClusterD、TaskD 和 MindIO。核对版本为 Volcano `01dd1ff0b` 和 MindCluster `86cd376e6`，相对源码链接对应这两个快照。另对照了上游提交 `ad94316f0` 的 UID 保护，差异见第 5 节。尚未在昇腾集群上验证部署组合、续训效果或恢复耗时。测试步骤与通过条件统一见[联合验收方案](./multi-vendor-fault-recovery-acceptance.md)。

## 结论与尚待实测的风险

**两种恢复粒度共享调度和故障来源，但对运行时的要求不同。** 本次同时交付整组恢复、局部恢复和受控回退。重点核实原版组件在没有定制调度注解、NodeD 和 Ascend Operator 的环境中，能否产生可用的故障、分配、进程协调和续训证据。独立设备健康事件不进入本次控制链。

| 目标 | 判断 | 最小通过条件 |
| --- | --- | --- |
| 只复用四个昇腾组件 | 源码存在候选路径 | 原版镜像可通过部署配置适配，列清上下游权限、挂载和框架前提，无其他 MindCluster 服务 |
| 社区调度器和任务管理 | 需实测 | 只按普通扩展资源调度，能定位故障、避让、首次组网和换卡后组网，全程无昇腾选卡插件或 Operator |
| 多厂商扩展性 | 以契约回放验证 | 不含昇腾字段的输入和模拟运行时可沿用同一决策、替换与回退流程 |
| 提供快恢收益 | 两种粒度必须联合验收 | 同一训练任务对照整 Job 重建和局部替换。区分直接成功、回退成功和实际节省的时间 |

## v5 公共 API 复核

评审目标是让用户从一条规则读出触发事实、允许重建的范围和进入下一步的条件。下列拼写是 Volcano 提案。Kubernetes 和其他编排系统的接口用作语义参考，厂商故障码不进入公共枚举。

| 评审对象 | 决定 | 依据和边界 |
| --- | --- | --- |
| `PodFaultDetected` | 采用工作负载事件 | 与 [PodFailed、PodEvicted](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/events.go#L26) 采用一致的对象命名。必须将外部故障归属到具体 Pod UID，允许 Pod 仍在运行。Kubernetes 的 [DisruptionTarget](https://kubernetes.io/docs/concepts/workloads/pods/pod-condition/#disruptiontarget) 涵盖驱逐和抢占等中断，不能代替此事件 |
| `Recover` 与 `recovery` | 保留一个动作和同条规则内的参数 | [现有 Restart 和 Resume 动作](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/actions.go#L28) 已有固定含义。新动作包含训练协作与进度验证。命名为 RecoverJob 容易让用户误以为一定重建整组，按范围增设动作又会重复编码步骤顺序。这是 LifecyclePolicy 的首个动作专属参数，类似 Kubernetes [Queue 与 queuing 的条件关联](https://kubernetes.io/docs/reference/kubernetes-api/flowcontrol/priority-level-configuration-v1/#LimitResponse)。其他动作不增加空参数 |
| `steps` 与 `scope` | 保留，明确步骤顺序与替换范围 | [JobSet 失败规则](https://jobset.sigs.k8s.io/docs/tasks/failure_policy/)的首个匹配决定动作，[Tekton 步骤](https://tekton.dev/docs/pipelines/tasks/#specifying-a-timeout)可各有时限。本提案的恢复步骤按条件推进，一旦成功即停止。scope 表示替换哪些副本，健康 Pod 内部的进程仍可能重新启动 |
| `timeoutSeconds` | 新步骤使用正整数秒，旧规则的 `timeout` 保留 | [Kubernetes API 单位约定](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#units)要求时长字段在名称中标单位。现有规则的动作前延迟与步骤执行时限起算点不同，必须独立测试 |
| `fallbackOn` | 保留，补充显式 `NotApplicable` | 旧稿在执行前可以直接跳过 Pod，导致仅选择超时回退也可能重建整组。现在提交前不适用、提交后明确失败、执行到期分别授权。[Argo 的重试分类](https://argo-workflows.readthedocs.io/en/latest/retries/#retry-policies)也区分执行失败和控制器错误。Volcano 的下一步可能扩大范围，API 短暂错误只重试调和 |
| 预算和动作编号 | 保留 `maxRetry`、`retryCount`、`incidentID`、`stepIndex`、`attempt` | Job 计数跨故障，尝试号只在本次故障中递增，步骤索引允许跳过。Task 级 [maxRetry](../../pkg/controllers/cache/cache.go#L309) 用于容器重启统计。禁止把它当成第二个快恢预算 |
| 规则和时间定位 | 用 `policyPath`、`stepStartTime`、`stepDeadline` | `spec.tasks[0].policies[1]` 是[同一对象内的字段路径](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#selecting-fields)，不引用外部策略对象。步骤时间与故障发生、初次延迟、交接时限分开 |
| 恢复结果与执行进度 | 使用 `status.recovery.conditions`，保留已提交意图与操作证据 | 遵循 [Kubernetes 条件约定](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties)，参照 [Volcano HyperJob](../../staging/src/volcano.sh/apis/pkg/apis/training/v1alpha1/hyperjob.go#L84)。现有 [JobCondition](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L440) 的 status 是 JobPhase，不能直接承载 True、False、Unknown。用户可分别查询是否推进、基础设施是否就绪、训练是否恢复 |
| 重复状态和内部协议 | 去掉重复的动作、上一步动作、扣账布尔字段 | 当前范围和上一步结果从同一尝试记录读取。动作意图和 Job 计数必须原子提交。状态中的 `fallbackReason` 表示已采用的转步原因，条件的 `reason` 解释当前事实。训练入口的 checkpoint、有效步数及 TaskD 重置计数继续留在相应协议中 |

**兼容性提醒。** 新 API 仍处于设计阶段。更新 CRD、webhook 和 controller 后再启用新规则。尤其要用严格字段校验提交测试样本，确认拼错的步骤时限不会被裁剪后按默认值执行。旧控制器不理解新动作，降级前必须处理已启用作业。验收用例见[联合验收](./multi-vendor-fault-recovery-acceptance.md)。

## 一、先解决会阻断昇腾首接的问题

### 1. 区分 ClusterD 的输出和旧 rescheduler 的内部缓存

ClusterD 发布的节点和设备视图是 `mindx-dl/cluster-info-node-cm` 和分片的 `cluster-info-device-<i>`。旧方案中的 `volcano-system/vcjob-fault-npu-cm` 由 Ascend-for-Volcano 的重调度逻辑组织故障节点和剩余重试等缓存，再由调度插件写出。旧组件退出后，该对象可能不存在，也可能一直保留旧值。

首接监听 [ClusterD 集群资源视图](https://github.com/Ascend/mind-cluster/blob/master/docs/zh/scheduling/06_api/04_clusterd/00_cluster_resources.md)，结合受保护的实际分配识别作业。按分片维护快照，处理空分片、重分片、断线重列和冷启动。标准 Pod 失败事件是另一个显式可选输入。不能将任务所在节点的任意告警直接当成本任务故障。

- 用节点身份、资源类型和物理卡 ID 建反向索引，交叉核对实际分配记录（昇腾候选字段为 `huawei.com/AscendReal`）、Pod UID、控制器属主和 Job UID。按节点作用的故障走节点索引。仅凭资源请求、同节点部署或 Pod 名称，证据不足以删除 Pod。
- 将“禁止新分配”和“必须中断当前训练”分别判断。厂商负责解释故障级别、作用范围和恢复信号。通用策略只处理明确授权的动作。数据过期、映射缺失则重查并报告，不能把一个分片暂时消失当作故障解除。
- 同一次持续故障反复刷新不能重复触发。故障明确清除后同卡同码复发才开启新一轮。故障源无稳定编号时持久化这段有效期，控制器重新启动的首次观测时间不能替换它。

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

**避让的范围**　[设备健康上报](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/#device-plugin-and-unhealthy-devices)能改变资源计数，调度器据此无法判断卡号。节点侧未确认隔离时，使用 [NodeAffinity 过滤](../../pkg/scheduler/plugins/predicates/predicates.go#L554) 对本轮新 Pod 排除故障节点。验证多条 OR 约束合并、单候选节点、无备用容量以及故障恢复后约束释放。此机制不能保护全局其他新作业，必须单独记录该限制。

### 3. 无 Ascend Operator 和 NodeD 时验证启动、上报和组网

MindCluster 的 VCJob 整卡静态组网流程中，Volcano 创建 PodGroup 和 Pod，Ascend Operator 仍根据分配结果写入 `hccl.json`。现有 [hcclrank 插件](../../pkg/controllers/job/plugins/distributed-framework/hcclrank/hcclrank.go#L83) 提供 rank 索引，替代完整 RankTable 发布还缺少异步处理。ClusterD 安装指南要求先启动 Ascend Operator，源码中 ACJob 和 VCJob informer 分别异步启动。仅凭这个依赖关系无法断言缺少 ACJob CRD 后整个 ClusterD 必然无法运行。

按约定组件部署，测试无 AscendJob CRD 时的首次启动和重启，区分进程存活、持续报错、VCJob 识别、设备故障视图更新、训练首次建链及换卡重建。安装指南同时说明 Device Plugin 与 NodeD 均存在时才有全量信息。需要单独注入设备故障和 Kubernetes Node 状态变化，不能把缺失的节点数据解释为健康。若 ClusterD 的所需能力不可用，则记录为当前版本不兼容，不能用其他故障源代替昇腾链路验收。

[现有插件调用路径](../../pkg/controllers/job/job_controller_plugins.go#L30)会在回调时构造插件实例，不能依赖实例内存跨回调保存进度。建议 VCJob 插件只声明环境、卷和启动等待条件。Volcano 的训练成员管理逻辑监听实际分配，按 Job UID、成员版本和新 Pod UID 生成一致的 RankTable，原子发布并验证各参与者可见。先等设备信息，再发布表，再放行训练。若容器依赖表才能 Ready，发布者等待所有 Pod Ready 会造成死锁。若选用共享存储，应明确具备写权限的发布者和卷挂载，避免让公共 controller-manager 挂载租户卷。原型应选定一种受支持的交付方式并验证版本文件的更新。

依据见 MindCluster `docs/zh/scheduling/04_usage/03_basic_scheduling/03_full_npu_scheduling.md:104–110`、`05_developer_guide/00_installation_deployment/00_manual_installation/06_clusterd.md:6`，以及 `component/` 下的 `ascend-operator/pkg/ranktable/plugins.go:211–229`、`clusterd/main.go:95–113`、`clusterd/pkg/interface/kube/informer.go:906–927`、`taskd/taskd/python/toolkit/fault_checker/fault_check.py:176–193`。

### 4. 训练运行时的协作边界

观察替换结果之前还要核实成员更新、重启通知和训练放行时序。下表对照两种恢复方式及本次排除的进程级场景。

| 场景 | Kubernetes 动作 | 运行时的责任和限制 |
| --- | --- | --- |
| Job 级恢复 | 受影响 Job 的全部训练 Pod 重建 | 由应用启动逻辑加载有效检查点。仅在所选模式确有要求时使用 TaskD 或写重置协议 |
| 昇腾 Pod 级重调度 | 只替换受影响 Pod，保留健康 Pod 与 PodGroup | 文档所述模式会销毁并重新拉起**所有训练进程**。需验证保留 Pod 的进程也完成本轮重启、重新建链和续训 |
| 后续进程级能力 | 在线恢复可能不产生新 Pod，迁移可能更换 Pod | 独立校验 ClusterD、TaskD、框架和平台握手。所核文档将进程级重调度限定为 `acjob`，暂不向 VCJob 开放 |

**以 8 个 worker 的非零 rank 单卡故障为例**，在支持局部恢复的组合上，记录故障 Pod 的旧 UID 和逻辑副本号，协调其余 7 个 Pod 的进程停训，只替换故障 Pod。按原协议验证设备避让、换卡分配、RankTable 版本和重启通知的先后约束。最终要求 7 个健康 Pod 的 UID 不变，8 个 worker 在同一轮完成建链，训练步数从预期检查点继续增长。若命中该模式的 rank 0 限制、使用 ConfigMap 挂载 RankTable 或开启不支持的超节点软亲和，应在删除前改选用户允许的 Job 方案或明确拒绝。

原方案有多个路径写入 `reset-config-<job>`。新方案排除了昇腾调度插件的写入，仍需核对 Device Plugin 热复位、ClusterD 进程恢复与 Volcano 训练协作的写入边界。应按模式和阶段逐项定义创建、更新、转交和清理权限。所核代码中 `restartType` 是与 `reset.json` 并列的 data 键，另有校验字段。TaskD 会观察 `RetryTime` 变化，Device Plugin 存在将 ConfigMap 写入节点文件的路径。API 更新成功不能证明各进程已经读到新值。不得将 Volcano 的重试计数直接当成 `RetryTime`。若不能可靠隔离其他写入者，先关闭冲突模式。进程模式还要区分 PodGroup 上 `ProcessRecoverStrategy` 键缺失与空值，ClusterD 会按键是否存在判断平台模式。

**已有可复用的身份信息**　[Volcano 创建 Pod 时](../../pkg/controllers/job/job_controller_util.go#L150)已写入 `volcano.sh/job-name` 标签。Device Plugin 的 `pkg/common/common.go:670–684` 和 `pkg/common/constants.go:439–444` 会读取这个键。TaskD 的 `taskd/go/common/constant/const.go:439` 和 `taskd/python/toolkit/constants/constants.py:25–32` 定义了重置文件路径。先验证现有标签、ConfigMap 名称、命名空间、实际卷和文件版本能否贯通。标签仅用于定位，作业同名重建仍须校验 UID。

**尚未证明的能力**　目前核对到 TaskD 消费重置状态和版本变化的路径，尚未证实所选 VCJob 模式能向外部控制器提供逐轮停训确认和训练进度。需要区分原厂内部已完成的协作、Volcano 可读取的证据和需要训练应用额外暴露的信号。不能为保持通用状态机的形式，要求未修改的 TaskD 回传它不认识的 `attempt`。接入侧可用当前成员 UID、原厂协议版本和训练步数基线关联结果。首接由适配过的训练入口补充成员和步数回报。不可证明成功时不得以容器就绪代替。

依据见 MindCluster `docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/01_solutions_principles/01_fault_handling.md:97–143,168–174` 及 [Volcano 对接协议](https://github.com/Ascend/mind-cluster/blob/master/docs/zh/scheduling/06_api/01_volcano.md)。对应 `component/` 下的 `ascend-device-plugin/pkg/{kubeclient/client_server.go:239–288,device/ascendtolerance.go:346–364}`、`clusterd/pkg/domain/common/utils.go:106,176–228`、`ascend-for-volcano/plugin/job.go:494–520` 及 `taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go:87–138,342–367`。

**TaskD 自主触发风险。** 同一文件 `pod_rescheduling.go:187–232` 先检查是否走 ClusterD 指令分支，再根据故障 rank 选择动作，普通模式还会检查重置计数变化。Agent 0 故障有专门的跳过逻辑。`RetryTime` 只比较是否变化，不能把它当作天然防重令牌。集成测试必须覆盖“原厂已选中恢复，外部通知随后到达”和“通知写入成功但返回超时”。检查实际发生的进程重启轮次，不能只检查 ConfigMap 更新次数。

**部署证据。** MindCluster `docs/zh/scheduling/04_usage/05_fault_recovery/01_resumable_training/02_configuration/01_configuring_fault_handling_policies.md:104–194` 给出训练镜像适配、TaskD 端口、Manager 启动与框架变量要求。`component/ascend-device-plugin/pkg/common/file_manager.go:156–167` 定义节点文件名。`component/ascend-for-volcano/plugin/{type.go:84–87,job.go:494–520}` 和 `common/util/util.go:250–270` 用于核对外部消息与校验码格式。Volcano 仅实现对外协议，不能依赖这些组件运行。

## 二、Volcano 现有重启路径需要补齐的保护

### 5. 保留一个 Job 生命周期写入者，故障监听负责唤醒它

**与上游实现对照。** 设计分支和本地 `center/master` 快照有差异。开发时应先核对目标分支，避免重复实现已经合入的保护。

- 上游 `ad94316f0` 已按 [Job UID 取缓存并校验请求](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L387-L397)，[定向重启检查 Pod UID](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L78-L87)，并为[失同步标记](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/helpers/helpers.go#L237-L240)、[删除 Pod](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L978) 和[删除 PodGroup](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L294)增加 UID 条件。这些保护直接复用。
- 仍须处理跨事件互斥和换主重放。上游[延迟回调](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller.go#L539-L567)校验 Job 身份和版本后仍会直接执行动作，[状态重建](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L638-L664)逐字段复制。新增的仲裁记录、步骤进度和条件需要显式保留。启用快恢的作业应当让延迟动作回到同一个 Job worker 处理。

建议新增恢复控制逻辑，但把最终决策与执行放在现有 Job worker 的串行调和路径内。独立监听器只维护故障与分配索引、投递 Job key。以下冲突仅靠两个 controller 分别重试 `UpdateStatus` 无法解决。

| 原有行为与源码 | 对恢复的影响 | 建议处理 |
| --- | --- | --- |
| [syncJob 重建 JobStatus](../../pkg/controllers/job/job_controller_actions.go#L617) 后整体赋值 | 即使无版本冲突，也可能清空新增的恢复字段 | 同一 worker 负责合并并持久化 Job phase、恢复状态和预算。回归测试覆盖每条更新路径 |
| [Job 更新过滤](../../pkg/controllers/job/job_controller_handler.go#L102)与 [PodGroup 更新过滤](../../pkg/controllers/job/job_controller_handler.go#L479) 主要关注 spec 或 phase | 只有恢复状态或握手注解改变时，流程可能永久等待 | 显式监听相关字段、分配结果和回执。截止时间持久化并定时重新入队，控制器重启后重建待办 |
| [显式 Action 提前返回](../../pkg/controllers/job/job_controller_util.go#L202)，[延迟动作直接执行](../../pkg/controllers/job/job_controller.go#L478) | 旧的超时动作可能在新 Pod 已运行后再触发一次重启 | 所有破坏性入口都在执行前复查实例身份和当前决策。延迟回调仅重新入队，不直接调用状态机 |
| [finishedState](../../pkg/controllers/job/state/finished.go#L27) 对作业终态执行整组清理 | 直接将单步快恢失败映射为 Job Failed 会绕过用户的回退授权 | 分离恢复结果与作业主状态，补测仅 Pod 失败后的普通同步、预算耗尽和用户终止 |
| [syncJob 补齐缺失副本](../../pkg/controllers/job/job_controller_actions.go#L496) | 停训、隔离未完成即可能重建 | 在恢复状态中持久化允许补建的逻辑副本集合及阶段。普通调和尊重这一限制 |
| [定向删除仍执行插件清理](../../pkg/controllers/job/job_controller_actions.go#L248) | [svc](../../pkg/controllers/job/plugins/svc/svc.go#L159) 可删 Service 和 NetworkPolicy，[ssh](../../pkg/controllers/job/plugins/ssh/ssh.go#L115) 可删 Secret | 定向恢复默认保留共享对象，单独通知需要刷新的插件。未验证的组合拒绝启用局部恢复。旧插件回到 `OnJobDelete` 仍有风险 |

**采用一条生命周期规则承载有序恢复步骤。** 现有 [LifecyclePolicy](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L198) 已有 `event`、`events`、`exitCode`、`action` 和动作前的 `timeout`。[applyPolicies](../../pkg/controllers/job/job_controller_util.go#L190) 先看 Task，再看 Job，同层命中后返回。[准入](../../pkg/webhooks/admission/jobs/validate/util.go#L62) 限制同层重复事件。两条规则无法表示第一步开始后超时或失败再进入第二步。新增动作 `Recover` 使用同一规则内的 `recovery.steps`，每步独立设置 `scope`、`timeoutSeconds`，非末步可选择 `fallbackOn`。具体组合、冲突裁决与计时边界见[设计第 3、4 节](./multi-vendor-fault-recovery.md)。

| 当前代码路径 | 开发时应防止的问题 |
| --- | --- |
| [bus 事件枚举](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/events.go#L19) 和 [AnyEvent 匹配](../../pkg/controllers/job/job_controller_util.go#L235) | 新增 `PodFaultDetected` 后，Task 和 Job 两处都需排除通配符对该新事件的隐式匹配。其他事件仍按原规则处理。同步更新 CRD 枚举和 webhook 允许列表 |
| [退出码校验分支](../../pkg/webhooks/admission/jobs/validate/util.go#L65) 与 [Command 请求](../../pkg/controllers/job/job_controller_handler.go#L437) | 动作与 recovery 参数的联合校验应在事件和退出码分支之前。显式命令会预填 Action，不能凭该字符串启动快恢。硬件事实由受信来源归属后交给策略匹配，禁止预填动作 |
| [Pod 延迟动作清理](../../pkg/controllers/job/job_controller.go#L415) 和 [动作类型推断](../../pkg/controllers/job/job_controller_util.go#L463) | 不能把 Running 视为外部故障已消失。新事件按 Pod UID 重新检查故障证据。Recover 不能因未知动作默认归为 Job 就直接整组处理，必须先解析步骤 |
| [GetStateAction](../../pkg/controllers/job/job_controller_util.go#L440) 与 [worker 分发](../../pkg/controllers/job/job_controller.go#L374) | 现有返回值只带动作和目标，无法保留命中规则的步骤。需保留规则位置、参数和目标 UID，在原状态机执行普通动作前分流 Recover。到期只唤醒同一 worker，区分动作前延迟与已提交步骤的绝对截止时间 |
| [Task 分区定义](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L285)、[分区标签](../../pkg/controllers/job/job_controller_util.go#L176)和[分区目标查找](../../pkg/controllers/job/job_controller_actions.go#L122) | 既有分区按 Task 和分区 ID 定位，普通分区重启无法证明训练已恢复。后续开放 Partition 需补齐成员 UID 快照、整分区隔离与恢复验证。首期对该新 scope 报错，既有 RestartPartition 不变 |

### 6. 区分一次故障、一次动作和一次调和

旧设计用一个 `incidentID` 同时承担去重、升级和重试。假设删除旧 Pod A 后控制器掉电，同名 Pod B 已创建，恢复后仍按名称重放删除会误删 B。即使读取时检查过 UID，检查与写入之间仍有竞争窗口。设计分支的 [Target](../../pkg/controllers/job/state/factory.go#L68) 只描述名称和类型，[标记失同步](../../pkg/controllers/job/job_controller_actions.go#L183)和 [Delete](../../pkg/controllers/job/job_controller_actions.go#L949) 都需要补充写入时的条件。

1. **故障记录**按 Job UID 归并相关信号，保存故障来源及有效期。重复刷新只更新证据。故障扩大时重新计算影响范围。
2. **动作尝试**用 `incidentID + attempt` 标识，固定动作、逻辑副本（Task 和 index）、旧 UID、截止时间和预算记录。Pod 恢复升级到 Job 重启时生成新尝试，先结束或安全隔离旧尝试，拒收旧回执。同一故障涉及多个目标时，先检查所有相关规则是否都授权当前原因进入 Job。缺少授权时不得扩大范围。
3. **调和重放**在同一次状态写入中提交本轮意图、尝试号和 Job 计数，再执行副作用。Patch 加 `test /metadata/uid`，Delete 加 `Preconditions.UID`。目标已消失或 UID 已变时只核对替代实例，禁止追删。全量重启同样要约束 PodGroup 和上一代 Pod，不能重放时重新圈定新一代 Pod。大作业按代际与有限进度记录控制状态大小，不把全量设备清单写入 Job status。
4. **外部协议**写入和 Job status 不能跨对象原子提交。若兼容性允许，把动作编号同协议更新写在同一个对象中并按资源版本重试。无法识别前次写入结果时先读回核对，仍不确定则报告并停止破坏性重放，尤其不能盲增 `RetryTime`。

[Running 路径](../../pkg/controllers/job/state/running.go#L35)会增加 `RetryCount`，[Restarting 路径](../../pkg/controllers/job/state/restarting.go#L31)按 `>= maxRetry` 判断失败，期间再次定向重启也没有相同的自增逻辑。[默认化逻辑](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go#L161)会将零值改为默认值。因此不能先在恢复模块扣一次，再调用原动作重复扣，也不能把 `maxRetry: 1` 宣传为保证一次成功重建的机会。建议沿用当前 Job 预算语义，用一处代码按实际提交的重启动作记账。同一动作重放不扣，已执行的 Pod 恢复再升级到 Job 重启另算一次，显式允许跳过的动作不扣。用默认值、1、2 及最后一次回退锁定边界。特别要测试最后一次有效尝试。现有 [killPods](../../pkg/controllers/job/job_controller_actions.go#L162) 在删除前读取 `retryCount >= maxRetry - 1` 决定是否保留终态 Pod。若快恢已预先扣账再进入这个分支，可能留下失败的同名 Pod，阻止新副本创建。恢复路径按已提交的源 UID 列表执行替换，不能用扣账后的计数重新计算是否保留旧实例。

## 三、让第二家厂商真的接得进来

### 7. 保留现有 controller 和 VCJob 插件，分清四处变化

故障源、设备和训练框架可以分别变化。不要求用户同时声明 `provider: ascend` 和厂商插件，也不要求第二家厂商实现 TaskD 的控制协议。以独立的故障样本与运行时回放验证以下分工。

| 谁实现 | 向下一环提供什么 | 有哪些可选项 |
| --- | --- | --- |
| 故障源和设备关联模块 | 有效期、涉及的资源及其实际占用者、对现有作业的影响、对未来分配的限制 | 可来自 ClusterD、其他厂商事件或集群健康服务。厂商码不进入核心策略 |
| 现有 Job controller 内的恢复逻辑 | 选择允许的最小动作、目标、阶段、预算、回退和终止原因 | 核心取用户允许范围、故障范围、运行时能力、可用调度能力的交集。交集为空则报告原因 |
| VCJob 插件和可选训练运行时协作逻辑 | 插件声明环境和挂载，异步逻辑按动作阶段确认停训、更新成员、放行和报告进度 | 普通 Job 无需停训协议。原地恢复允许没有新 Pod。原厂协议的先后次序留在对应实现 |
| 社区调度器和节点 Device Manager | 社区调度器按约束绑定节点，kubelet 和 Device Plugin 执行设备分配 | 仅当已有约束无法满足通用场景时另提调度能力。首期不引入新的厂商算法 |

建议将按作业轮询的 `ObserveFault(job)` 改为按资源变化找到受影响 Job，再读取当前快照。将一次性的 `Prepare` 扩为按阶段可重复调用的调和操作，每次返回已完成、等待及唤醒条件、不支持或失败，并关联本轮尝试。明确哪些阶段可跳过，哪些步骤由原厂组件主动驱动。按事件推进，等待期间释放 worker。仅当上一轮动作已停止或能验证其失效时才允许回退，容量不足、证据暂缺和确定失败分别处理。

**API 与交付**　在现有 Job 和 Task 的 `policies` 中增加 `Recover` 动作和 `recovery.steps` 参数，使用 `status.recovery` 记录进度。故障输入经 `PodFaultDetected` 或已有 `PodFailed` 明确订阅。若新增训练插件，须配套更新 [Job 插件注册表](../../pkg/controllers/job/plugins/factory.go#L34) 和[准入校验](../../pkg/webhooks/admission/jobs/validate/admit_job.go#L190)。无需调度器动态加载机制。

**信任边界**　只允许受信任的组件提交能触发删除的故障和分配证据。用户可写的 Pod 注解、同名 ConfigMap 或自报故障不能直接授权重启其他 Job。按命名空间和属主校验目标，限制协议写入权限。厂商监听器不持有删除任意 Pod 的权限。

**扩展验证**　用不含厂商字段的模拟信号提供作用域、目标 UID、证据有效期和避让要求。分别模拟仅支持整组恢复、支持局部恢复以及局部失败需升级的运行时。三个场景都必须复用同一套上游逻辑。回放只证明抽象可用，真实厂商支持仍需真机验证。
