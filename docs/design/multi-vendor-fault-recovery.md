# Volcano VCJob 作业级与 Pod 级故障快恢设计

开发基线 v5 · 昇腾首接 · [API 复核](./multi-vendor-fault-recovery-review.md#v5-公共-api-复核) · [联合验收方案](./multi-vendor-fault-recovery-acceptance.md) · [源码核查与兼容风险](./multi-vendor-fault-recovery-review.md)

本次定稿范围为设计和验收。下文 API、状态及控制器改动均待实现，文中时限为开发初值，未在昇腾集群上测得恢复时延。

## 1. 同一个特性，两条恢复路径

**同一版本必须跑通整 Job 恢复、单 Pod 恢复、单 Pod 尝试失败后回退到整 Job 三条链路。** 只完成任一粒度，或者每次都回退到整 Job，均不满足交付要求。两条路径共享故障归属、恢复记录、重试预算、调度约束和训练进度确认。

| 决策 | Job 级快恢 | Pod 级快恢 |
| --- | --- | --- |
| 选择条件 | 首步为 Job，或下一步为 Job 且命中前一步明示的回退条件 | 单个可替换的非零 rank 副本故障，训练运行时能协调全组，具备重建条件和所选步骤需要的预算 |
| Kubernetes 变更 | 保留 VCJob UID，整组旧 Pod 退出，PodGroup 按整 Job 重启语义重建，Job 版本加一 | 仅替换目标 Pod，保留 Job 版本、PodGroup、健康 Pod 及依赖的服务和密钥 |
| 训练变更 | 新一代进程从已提交的检查点重新建链，恢复全组训练 | 昇腾首接需协调**全部训练进程**退出并重启。健康 Pod 保留，内部进程参与恢复 |
| 完成证据 | 新成员集合、检查点来源及首个有效训练步与本轮匹配 | 相同证据，另需证明目标 UID 改变、健康 UID 不变、原有逻辑 rank 连续 |
| 失败处理 | 不自动转回 Pod 路径，按失败原因结束或等待人工干预 | 只有规则列出 Job 且命中回退条件时才允许升级一次，先隔离旧尝试，再走同一条 Job 路径 |

**独立跟进**　`DeviceUnhealthy` 事件不在本次范围。本次增加厂商无关的 VCJob 策略事件 `PodFaultDetected`，不依赖 `ResourceHealthStatus`、`allocatedResourcesStatus` 或某个 Kubernetes 版本的设备状态特性。进程级原地恢复、进程迁移、弹性变更和厂商定制调度算法均不纳入。Pod 级快恢所需的进程协调属于本次必交付行为。

### 1.1 首接部署约束

**首接只复用四个 MindCluster 组件。** 管理面仅保留 ClusterD。计算节点的设备管理使用 Ascend Device Plugin。TaskD 和 MindIO 随训练环境按能力启用，不要求将它们部署成独立 DaemonSet。优先使用原版镜像和公开协议，所需启动参数、挂载、权限与版本必须可列举。

| 归属 | 组件或功能 | 职责 |
| --- | --- | --- |
| 昇腾社区，节点侧 | Ascend Device Plugin | 向 kubelet 注册设备、上报健康状态、按节点分配结果挂载设备，提供已验证的实际分配信息 |
| 昇腾社区，集群侧 | ClusterD | 汇聚可用故障信息，提供昇腾故障等级和作用范围。仅启用所选模式需要的协议 |
| 昇腾社区，训练侧 | TaskD、MindIO | 按训练框架和版本提供进程协调、检查点及恢复能力。具体组合通过兼容测试后开放 |
| Volcano 社区，管理面 | 故障监听、VCJob controller、Job 插件 | 关联故障、执行策略、管理 Pod 与 PodGroup、协调训练成员、控制重试和回退、记录结果 |
| Volcano 社区，调度面 | 现有 Volcano Scheduler | 根据扩展资源数量、队列、Gang、拓扑与节点约束选择节点。首期不新增厂商调度算法 |
| Kubernetes | kubelet、Device Manager | 在已选节点管理可用设备集合，分配设备 ID，调用 Device Plugin。将支持的设备健康状态反映到 Pod 和 Node |

不部署 NodeD、Ascend Operator、Ascend-for-Volcano、其专项 rescheduler 或其他 MindCluster 管理组件。不引入其源码补丁、调度插件、外部动态库或定制 Volcano 镜像。也不把旧算法改写成社区内部的昇腾分支。现有驱动、容器设备运行环境、训练框架和检查点存储属于工作负载前提。首期不新增节点代理。

**范围取舍**　无 NodeD 时只使用实际存在的设备信号及 Kubernetes 节点状态，不承诺原方案的节点硬件、网络和存储故障诊断覆盖率。原版 ClusterD 在无 Ascend Operator、无 AscendJob CRD 环境中的可用性必须验证。任何依赖缺失均按能力降级或报告不支持，不追加第五个组件。

首个联合验收组合选用固定规模同步训练、独占整卡、每 Pod 一个训练容器、每个逻辑副本对应一个节点 rank，训练入口可从共享的已提交检查点恢复。以 PyTorch、torchrun、TaskD Manager 和框架原生 rendezvous 为首个验证组合。TaskD 随训练镜像集成，MindIO 按所选检查点方案使用。固定产品、镜像摘要及训练框架版本后做真机验证。vNPU、共享卡、特殊拓扑组合暂不声明支持。

## 2. 管理面职责与数据流

```mermaid
flowchart TB
    DP["Ascend Device Plugin"] -->|"设备信息"| CD["ClusterD"]
    DP -->|"实际设备分配"| POD["Pod 与分配记录"]
    CD -->|"故障快照"| IN["Volcano 故障监听与关联"]
    POD --> IN
    POD -->|"PodFailed"| JC["Job worker 匹配 Task / Job policies 并仲裁"]
    IN -->|"PodFaultDetected"| JC
    JC -->|"命中普通动作"| LEGACY["沿用现有生命周期行为"]
    JC -->|"Recover"| PLAN["按 recovery.steps 执行，共用记录与预算"]
    PLAN -->|"整 Job"| ALL["重建 PodGroup 和整组 Pod"]
    PLAN -->|"单 Pod"| ONE["保留共享资源，替换故障副本"]
    ONE -->|"满足安全回退条件"| ALL
    ALL --> VS["社区调度器选节点"]
    ONE --> VS
    VS --> KL["kubelet 分配设备"]
    KL -->|"Allocate"| DP
    KL -->|"分配完成"| MEMBERS["Volcano 训练成员管理"]
    MEMBERS -->|"本轮成员与启动条件"| RT["训练入口 / TaskD / 可选 MindIO"]
    RT -->|"检查点和有效训练步"| JC
```

- **故障监听**在 controller-manager 内复用共享 informer，更新故障和分配索引，按 Job key 投递待核实的故障。它不写 Job 状态，不直接删除 Pod。
- **Job worker**串行处理用户意图、现有策略和故障证据。每个 Job UID 同时最多一个活动故障、一个有效动作。只有该入口能承诺动作、更新预算、删除和补建副本。
- **VCJob 插件**在创建前声明 rank、环境、端口与卷。持续运行的成员管理逻辑负责观察实际分配、更新成员信息和决定何时可放行。不能依赖一次插件回调的实例内存保存进度。
- **社区调度器**处理扩展资源、队列、Gang、NodeAffinity 和拓扑。训练协议的更新不依赖调度器的会话结束回调。

### 2.1 两条输入都独立于设备健康事件特性

| 输入 | 归属与有效性 | 行为 |
| --- | --- | --- |
| `PodFaultDetected` | 昇腾来源为 ClusterD 的 `mindx-dl/cluster-info-device-<i>`。从节点条目的 `<资源名>-Fault` 解析 `npu_name`、故障类型、处理级别及故障发生时间。与 Device Plugin 可信实际分配求交 | 仅为已确认受影响的当前 Pod 生成候选事件。Pod 可以仍在 Running，由匹配到的规则决定是否发起恢复 |
| `PodFailed` | 仅处理显式开启触发的当前训练 Pod 失败。核对控制器属主、Job 版本、Pod UID、任务与 index，排除已标记的主动删除、已过期实例与非训练容器 | 无硬件证据时也可执行。业务失败本身不构成设备隔离依据。近同时到达的硬件信号合并到同一动作 |
| 信息不完整或过期 | 没有可信分配记录，两个同名 Pod 无法区分，或 ClusterD 分片尚未同步 | 重列并报告 `AttributionPending`，不根据资源请求、同节点部署或 Pod 名称猜测受影响 Job。已确认归属的独立业务失败仍按其策略执行 |

**事件边界。** `PodFaultDetected` 是拟新增的 Volcano bus 策略事件。受信故障源确认外部基础设施故障已影响当前 Pod，控制器完成 Job UID、版本、Task、逻辑副本及 Pod UID 的归属校验后才产生此事件。它不改变 Pod phase，不要求 Pod 退出。一次故障影响多个 Pod 时逐个校验归属，再按故障和 Job 归并。未分配的坏卡、已经换代的旧实例和无法定位到具体 Pod 的告警不触发。仅有训练脚本退出时沿用 `PodFailed`。

例如某节点两张卡分属两个作业，只有第 0 张卡故障。仅为实际使用第 0 张卡的 Pod 产生 `PodFaultDetected`。设备、节点或其他厂商的故障类型保留在证据和诊断信息中。用户只订阅工作负载事件，无需监听 Kubernetes Event 资源或等待设备健康标记。

**故障分级。** 首接按[ClusterD 集群资源协议](https://github.com/Ascend/mind-cluster/blob/master/docs/zh/scheduling/06_api/04_clusterd/00_cluster_resources.md)建立版本化映射。对训练场景确认需要重启的 `RestartBusiness`、`RestartRequest` 进入候选。已确认影响业务且需隔离的卡同时加入本轮避让集合。`NotHandleFault` 忽略，`SubHealthFault`、仅预隔离、未知等级或含义冲突时只记录并复查。涉及设备复位的故障在未确认复位所有权及隔离前不与原厂动作并发。映射表以实测样本校正，不根据故障码大小推断严重性。

**分配与去重。** 用节点 UID、资源类型和规范化物理 ID 建反向索引，落到 Pod UID、逻辑副本和 Job UID。读取受保护的 `huawei.com/AscendReal`、设备配置和实际分配时点，拒绝用户预置或覆盖的身份字段。故障视图变化和分配信息补齐均能唤醒调和。使用源故障编号或资源、故障码和发生时间构造有效期标识，分片刷新时间不能作为新故障编号。对同一故障在重列或换主后继续去重，明确清除后再发生才开启新一轮。

## 3. VCJob API 与动作选择

在现有 `spec.policies[]` 和 `spec.tasks[].policies[]` 内增加 `Recover` 动作及其参数 `recovery.steps`。用户在一条规则内声明触发条件、恢复范围、执行时限和回退条件。同一目标的同因信号确定一条有效规则，后续步骤由同一 Job worker 推进。未选用新动作的作业沿用原有重启语义。以下为拟议 API，当前版本尚不能提交。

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
            timeoutSeconds: 600
  plugins:
    svc: []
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

以 worker-3 为例，先给局部恢复 2 分钟。若故障发生在无法局部替换的 rank 0，示例中的 `NotApplicable` 允许直接选择 Job。若第 35 秒确认替换失败，立即开始安全交接。若到第 120 秒仍未完成，按 `Timeout` 路径评估能否交接。一旦验证训练已恢复，整个列表立即结束。整组步骤从自身提交时起独立计时 10 分钟。示例时长可调整，不代表生产环境推荐值。

**只允许整组恢复**时，用以下片段替换上例的规则。只订阅已归属的外部故障时无需同时接管普通业务失败。

```yaml
policies:
  - event: PodFaultDetected
    action: Recover
    recovery:
      steps:
        - scope: Job
          timeoutSeconds: 600
```

**字段与准入约定**

| 位置 | 契约 |
| --- | --- |
| `event` / `events` | 首期 `Recover` 选择 `event` 或非空去重的 `events` 之一，显式匹配 `PodFaultDetected`、`PodFailed` 或两者。不接受 `*`、其他事件或直接用 `exitCode` 触发新动作。原有退出码规则可继续选择普通动作 |
| `action` / `recovery` | 保留 `RestartPod`、`RestartPartition`、`RestartJob` 的现有行为。仅 `Recover` 要求并允许 `recovery`。禁用特性时拒绝新配置，其他动作不受影响 |
| `recovery.steps` | 有序、非空、整体更新。首期合法顺序为 `[Job]`、`[Pod]`、`[Pod, Job]`。每个范围最多出现一次，只允许扩大范围，Job 只能在末尾。没有下一步就没有扩大删除范围的授权 |
| `steps[].scope` | 必填，首期枚举 `Pod`、`Job`，表示本步的副本重建范围。Pod 只换一个逻辑副本，Job 重建整组 Pod 及 PodGroup，均保留 VCJob UID。训练进程的协调范围可更大 |
| `steps[].timeoutSeconds` | 可选正整数秒，省略时默认 600。自本步提交起计时，包括停训、调度、建链和训练进度验证。重新入队、换主和重放不重置时钟 |
| `steps[].fallbackOn` | 非末步可选，省略时仅允许 `[Failure]`。显式配置为非空、无重复的 `NotApplicable`、`Failure`、`Timeout` 子集。多个值取或，顺序无关。末步禁止配置。仅允许进入紧邻的下一步 |
| `policies[].timeout` | 保留既有 `metav1.Duration`，例如 `30s` 表示首次动作前等待 30 秒。仅等待一次，计入端到端时延，不占用步骤时限。到期重新核对目标和故障，原信号解除且无其他有效信号则取消。首期不提供额外的步骤间等待参数 |
| `spec.maxRetry` | 沿用 Job 预算。仅已提交的尝试扣账。在 Task 规则中选择 `Recover` 仍使用 Job 预算。`spec.tasks[].maxRetry` 继续服务于 [TaskFailed 判断](../../pkg/controllers/cache/cache.go#L309)，TaskD 进程重启上限和协议计数独立 |

**API 实现边界。** 在 [LifecyclePolicy](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L198) 中新增可选指针 `Recovery *RecoverySpec`，protobuf 字段号 6。在 [JobStatus](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L426) 中新增可选指针 `Recovery *RecoveryStatus`，字段号 14。事件常量 `PodFaultDetectedEvent` 和动作常量 `RecoverAction` 分别使用已有 bus.Event、bus.Action 类型。以下为拟议字段摘要，省略生成标记和序列化标签。

```go
type RecoverySpec struct {
    Steps []RecoveryStep
}

type RecoveryStep struct {
    Scope          RecoveryScope
    TimeoutSeconds *int32
    FallbackOn     []RecoveryFallbackReason
}

type RecoveryScope string          // Pod, Job
type RecoveryFallbackReason string // NotApplicable, Failure, Timeout
```

- `steps` 按原顺序作为整体更新，使用 `+listType=atomic`。`fallbackOn` 是集合，使用 `+listType=set` 和 `minItems: 1`。枚举、正数及数组边界在 CRD 中校验。非末步的缺省回退条件由控制器解析并在本轮固定，避免给末步自动填值。对外使用 JSON 小驼峰字段名。
- 生成 CRD、客户端与深拷贝代码。准入统一校验 Job 和 Task 规则，错误带数组下标。新事件和动作未开启时拒绝提交。仅对新规则检查 `event` 与 `events` 互斥，旧规则保持原校验行为。静态缺失所声明范围的运行时能力、预算或模板支持时拒绝准入，不能借 `NotApplicable` 跳过校验。运行时决策见 3.1。

### Recover 与 RestartJob 如何共存

`action` 选择行为，`recovery` 是 `Recover` 的专属参数。沿用现有动作的作业无须修改。`RestartJob` 负责普通整组重启，训练应用可以自行加载检查点。`Recover` 中的 `scope: Job` 还要检查旧成员隔离、故障避让、检查点和全组有效训练步。仅看到新 Pod 全部 Running 不能宣告快恢成功。

| 配置 | 判断 | 生效方式 |
| --- | --- | --- |
| 同一列表用两条规则分别给 PodFailed 配置 RestartJob 和 Recover | 拒绝 | `event` 与 `events` 数组展开后同样检查重复事件。改变书写顺序不能构成回退链 |
| Job 对 PodFailed 配置 RestartJob，worker Task 对 PodFailed 配置 Recover | 允许 | worker 只执行匹配的 Recover，其他未覆盖的 Task 沿用 Job 默认规则。worker 快恢失败不重新匹配 Job 规则 |
| PodFaultDetected 配置 Recover，PodFailed 配置 RestartJob | 允许 | 适用于保留原有失败处理的作业。同因双信号按下表仲裁，无法保证每次优先尝试单 Pod |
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
          timeoutSeconds: 600
  - event: PodFailed
    action: RestartJob
```

**先匹配，再仲裁。** 每个事件先查对应 Task，再查 Job，同层按[声明顺序首次匹配](../../pkg/controllers/job/job_controller_util.go#L225)。[准入分别校验两层](../../pkg/webhooks/admission/jobs/validate/admit_job.go#L167)，同一列表[禁止重复事件](../../pkg/webhooks/admission/jobs/validate/util.go#L93)。同层退出码特例应置于通用 PodFailed 之前。对新事件 PodFaultDetected，跳过所有通配符，包括 Task 层的 `*`。其他事件仍沿用旧规则。禁止通过 bus Command 直接指定 Recover 绕过归属与策略校验。

**同一故障只启动一条路径。** 对启用快恢的 VCJob，Job worker 在派发普通动作和快恢动作前，按 Job UID、源版本、逻辑副本和 Pod UID 核对故障有效期、当前分配与最新 Pod 状态。不能只凭两个消息的出队顺序或时间接近推断同因。每次重新调和先处理用户删除、终止或取消。下表以上述混合配置为例。

| 决策点 | 行为 |
| --- | --- |
| 尚未选定规则，同时可见同一 Pod 的两个有效信号 | 先求值 PodFailed。若命中 RestartJob，执行普通重启，硬件信息只补充避让证据。若未命中，才选用匹配的 PodFaultDetected 规则。两个来源均匹配 Recover 时同样只采用一条完整规则 |
| 已记录动作前延迟，收到第二个信号 | 持久化补充证据，保留原到期时间，不并发启动第二条路径。到期时若原信号仍有效则执行原规则。若原信号已失效且尚未提交动作，清除待执行意图并重新匹配仍有效的独立事实，保留该事实的首次观测时间，避免漏掉 PodFailed 或重复等待 |
| Recover 已提交后收到源实例的 PodFailed | 合并证据，禁止追加普通重启。受控删除产生的事件不算新故障。若本轮替代实例明确启动失败，按本步 Failure 和 fallbackOn 处理 |
| RestartJob 已提交后收到旧代的 PodFaultDetected | 禁止启动 Recover 或重复计数。仅更新仍有效的避让信息，不将旧告警直接归给同名新实例 |
| 快恢结束、阻塞或没有后续步骤 | 同一故障不再匹配任何兜底重启。新实例独立故障或明确清除后复发，需重新核对归属和版本 |

**跨目标处理。** 若同一基础设施故障同时影响多个副本，逐一检查各规则是否直接选择 Job 或允许按本次实际原因转入 Job。缺少授权则报告 `PolicyConflict`。不能把某个 Task 的局部授权扩大到整个作业。多个快恢规则都允许整组时，等最晚的初始延迟到期，采用最短有效的整组时限，在规则快照中记录全部命中路径。独立故障在同一 worker 中串行复核。活动期间禁止更改训练副本数和模板。

**后续扩展 Partition。** 下面是未来在有 `partitionPolicy` 的 Task 内使用的规则示意。首期准入明确拒绝此范围，不能悄悄整组重启。

```yaml
policies:
  - event: PodFaultDetected
    action: Recover
    recovery:
      steps:
        - scope: Partition
          timeoutSeconds: 240
          fallbackOn: [NotApplicable, Failure, Timeout]
        - scope: Job
          timeoutSeconds: 600
```

这样可直接从分区开始，也可以在未来依次配置 Pod、Partition、Job。每步独立定义超时和转入下一步的条件。以 `(Job UID, version, taskName, partitionID)` 确定分区，冻结分区内成员 UID，核实所属 Task 的分区声明、所有旧成员失效、替代成员到齐、分区外 UID 保持及训练进度。已有 [RestartPartition 目标选择](../../pkg/controllers/job/job_controller_actions.go#L122) 可用于定位，仍需开发多成员安全交接和训练协同。只有经过这些验证才能开放相应枚举和组合。

**多厂商接入点。** 内部将故障输入和训练能力分开注册。输入实现提供来源标识、有效期、作用范围、受影响的当前副本及避让约束。训练实现提供本轮可执行动作、阶段进度、可重放的通知凭据及确认结果。进度区分已完成、等待、明确失败和结果不确定。前两者推进或重新排队，后两者分别进入回退判断或安全等待。核心只持有这些结果，不解析硬件故障码或 TaskD 文件。管理面配置选择已验证的组合，不新增一套外部服务或公共 CRD。

### 3.1 确定性选择与预算

**从第一步开始，任何扩大范围的动作均须有明确授权。** 只有后续步骤存在、当前原因命中 `fallbackOn`、预算足够且可以安全交接时，才进入下一步。先检查用户终止、实例身份、故障归属和有效检查点。信息缺失先等待证据，不计为步骤不适用。

| 原因 | 判定时点与证据 | 不允许回退时 | 预算 |
| --- | --- | --- | --- |
| `NotApplicable` | 本步提交前，确认范围不适用。首接包括 rank 0、Manager、多个副本受影响，或双步骤仅余一次且须保留整组预算 | 报告 `NoApplicableStep` 或 `InsufficientRetryBudget`，不得执行后续步骤 | 跳过的步骤不扣，实际提交的下一步扣一次 |
| `Failure` | 本步已提交，确认替换失败、建链失败或故障扩大使本步无法完成 | 本轮明确失败，不得等待超时绕过限制 | 本步已扣，若提交下一步再扣一次 |
| `Timeout` | 本步已提交，到达绝对截止时间且未确认成功或失败 | 停止本步的新操作。根据证据阻塞或等待可信结果 | 到期和评估均不扣，下一步提交时才扣 |

例如仅配 `fallbackOn: [Timeout]`，即使下一步是 Job，rank 0 故障也不能直接跳过 Pod 步骤。若只允许采取整组措施，直接写 `[Job]`。没有可用检查点、用户取消、静态缺少能力、控制器 API 请求出错、旧成员未隔离均不能作为上述原因扩大删除范围。API 暂时出错仅重试调和，不增加尝试次数。到期时安全检查见 4.3。

**预算约定。** 按 [Restarting 判断](../../pkg/controllers/job/state/restarting.go#L31)，`retryCount >= maxRetry` 时进入失败。快恢承诺动作前计算 `remaining = max(0, maxRetry - 1 - retryCount)`，使用[默认化](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go#L161)后的上限。准入要求 `maxRetry >= 1 + len(steps)`，多条规则取最长列表。初始计数为 0 时，`maxRetry: 3` 可执行一次 Pod 和一次 Job，`2` 允许单步，`1` 无可用重建机会。若双步骤仅余一次预算，只有显式配置 `NotApplicable` 才能将最后一次用于 Job。仅配置 `[Pod]` 时仍可将最后一次用于 Pod。预算为零时报告 `RetryLimitReached`，不删除、不发通知。失败或超时不退还已消耗的次数。未启用快恢的作业保持原有行为。

### 3.2 持久化状态与幂等

`status.recovery` 由 Job worker 独占写入，保存当前或最后一轮摘要，供用户检查恢复结果及控制器换主后继续调和。以下示例截取一次 Pod 替换明确失败后，已提交整组步骤、正在等待旧成员退出的记录。

```yaml
status:
  retryCount: 2
  recovery:
    incidentID: "i-42"
    event: PodFaultDetected
    policyPath: "spec.policies[0]"
    stepIndex: 1
    scope: Job
    attempt: 2
    sourceJobVersion: 7
    sourcePodGroupUID: "pg-old"
    fallbackReason: Failure
    stepStartTime: "2026-12-17T02:01:00Z"
    stepDeadline: "2026-12-17T02:11:00Z"
    conditions:
      - type: Progressing
        status: "True"
        observedGeneration: 1
        reason: WaitingForTermination
        message: "Waiting for the previous training group to stop."
        lastTransitionTime: "2026-12-17T02:01:00Z"
      - type: Succeeded
        status: "Unknown"
        observedGeneration: 1
        reason: RecoveryInProgress
        message: "Training progress has not been verified for attempt 2."
        lastTransitionTime: "2026-12-17T02:01:00Z"
```

**状态字段。** `policyPath` 是当前 VCJob 内的字段路径，Task 示例为 `spec.tasks[0].policies[1]`。多目标时按 Task 名和逻辑副本序号排序，主路径取首个目标的匹配规则。路径只用于诊断，执行依据是持久化的有效规则快照和目标 UID。`event` 记录最初生效的事件，`fallbackReason` 仅在确实转入后续步骤时填写，取值与 `fallbackOn` 共用枚举。原始设备码及后到的同因信号不覆盖这两个字段。

- `stepIndex` 从 0 开始，标识策略中的位置。`attempt` 从 1 开始，仅已提交的步骤占用尝试号。跳过 Pod 时，Job 的索引为 1、尝试号为 1。先执行 Pod 再执行 Job 时，Job 的索引为 1、尝试号为 2。首次提交前省略尝试号和步骤起止时间。使用 `(Job UID, incidentID, attempt)` 判定回执是否属于当前尝试。
- `stepStartTime`、`stepDeadline` 为 RFC 3339 绝对时间，用 `metav1.Time` 表示。用首次提交时间和本步有效时限计算截止时间。初始延迟、交接另存截止时间。交接未完成时保留旧尝试的索引、时间和编号，记录待交接的目标索引、原因和已完成的隔离证据。
- 持久化规则快照、来源指纹、故障有效期、影响范围、检查点引用、成员摘要、通知版本及已完成的操作。Pod 步骤另存 `task + index + oldPodUID` 和替代 UID。整组使用源 Job 版本和源 PodGroup UID 定界。通过已提交的尝试及其证据重建进度，不根据条件的提示文字决定删除范围。

**可观察结果。** 在 `status.recovery.conditions` 使用按 `type` 合并的 `[]metav1.Condition`，保留 VCJob 现有 `status.state.phase` 和 `status.conditions`。每次提交新尝试时重置旧尝试的就绪和成功结论，避免把旧组状态归给新组。条件记录作业的 `metadata.generation`，它和控制器的 `status.version`、本次 `attempt` 各有用途。

| 条件 | 约定 |
| --- | --- |
| `Progressing` | 控制器正推进时为 True，完成、阻塞或取消时为 False。`reason` 指明当前原因，如 `WaitingForTermination`、`InsufficientCapacity`、`IsolationUnconfirmed` |
| `InfrastructureReady` | 本步所需 Pod、设备分配和成员信息已核验时为 True。不能据此推断训练已恢复 |
| `Succeeded` | 仅本轮训练进度已验证时为 True。已确认失败且没有后续步骤为 False。执行中、阻塞或结果不明为 Unknown，原因分别可用 `RecoveryInProgress`、`RecoveryBlocked`、`TrainingProgressUnverified` |

条件按类型读取，缺失按 Unknown 处理。`reason` 用简短的 CamelCase 程序标识，`message` 提供可读上下文。换主时依据已提交操作、实际资源及运行时证据继续执行。条件不代替恢复记录。

**一致性保护**

- 对同时配置普通重启与快恢的作业，仲裁记录必须覆盖两条入口。在第一次外部副作用前持久化故障标识、选中规则、源版本、目标 UID 和是否已提交。先记录等待意图时不扣账，定时器只负责重新入队。普通动作仍按原路径计数，不生成快恢成功条件。换主后先核对已提交的路径和目标代际，再处理迟到信号。无快恢规则的作业不新增该记录。
- 对 Recover，每个实际执行的步骤在第一个不可逆操作前，以 Job 的资源版本条件一次提交动作、目标、截止时间和 `retryCount + 1`。提交失败不得操作外部对象。重放读取原意图，不再调用会重复自增计数或 Job 版本的旧回调。全量代际只推进一次，局部替换保持原版本。控制器在副作用前后崩溃时都能从现有目标重建进度。
- 失同步标记采用 JSON Patch 的 UID 测试，删除使用 UID 前置条件。旧目标为 NotFound 时只验证替换进度。出现同名新 UID，核对本轮创建标识与属主，禁止按名称重删。操作 PodGroup、协议对象、成员版本与回执时同样校验身份。
- 对同一 Job UID 使用同一队列串行调和。等待通过对象变化与带截止时间的重入队推进。启动时重新列举活动作业，恢复计时和分配索引。Job 状态重建必须保留恢复字段，更新不得只依赖 Job phase 变化。
- 动作提交时原 Job phase 进入 `Restarting`，活跃尝试由恢复分支接管，避免通用 Restarting 处理再次执行清理。按现有调度和副本就绪条件恢复 Pending、Running 等状态，训练确认仍独立推进。等待有效回执期间不阻塞终止命令。Job 达到业务终态时停止发出恢复动作，并保留本轮真实结果。

## 4. 两条路径与安全回退

```mermaid
stateDiagram-v2
    [*] --> Assessing
    Assessing --> Quiescing: 当前步骤适用并提交
    Assessing --> Assessing: 显式允许 NotApplicable 且存在下一步
    Assessing --> Blocked: 无适用步骤或预算不足
    Quiescing --> Replacing: 确认旧成员退出或已隔离
    Replacing --> WaitingForCapacity: 等待调度和设备
    WaitingForCapacity --> Regrouping: 验证实际分配
    Regrouping --> Verifying: 成员就绪并已放行
    Verifying --> Succeeded: 本轮有效训练步
    Replacing --> Evaluating: 启动失败或超时
    Regrouping --> Evaluating: 组网失败或超时
    Verifying --> Evaluating: 已确认训练失败
    Evaluating --> Escalating: 命中 fallbackOn 且有下一步
    Evaluating --> Failed: 明确失败且不允许回退
    Evaluating --> Blocked: 超时且不允许回退
    Escalating --> Quiescing: 旧尝试失效并提交下一步
    Escalating --> Blocked: 无法安全交接
    Quiescing --> Blocked: 隔离证据不足
    WaitingForCapacity --> Blocked: 容量等待超时
    Verifying --> Unverified: 到期只有基础设施证据
    Unverified --> Succeeded: 当前尝试的可信回执迟到
    Succeeded --> [*]
```

图中是控制器的执行过程，客户端通过 3.2 的条件观察结果。恢复失败不会自动将 VCJob 主状态置为 `Failed`，否则[终态处理](../../pkg/controllers/job/state/finished.go#L27)会清理整组。无授权、预算耗尽或局部失败且不能回退时，保留未替换成员和补建限制，发布原因并等待用户终止或独立的作业终态。所有活动阶段均可因用户操作取消。整组尝试的明确执行失败进入 `Failed`，不再升级。连通性不明或结果有歧义时进入 `Blocked`，保留补建限制并停止自动破坏性动作，允许用户终止。已过截止时间不得静默续期。已放行但到期仍缺乏进度证明时进入 `Unverified`，只接受本轮迟到的有效回执，不重复发起恢复。明确失败、取消、预算耗尽均记录原因。后续新故障需重新验证当前代际和旧轮是否已经失效。

### 4.1 Job 级路径

1. 确认有效检查点、当前 Job 与 PodGroup 身份、故障避让范围。提交 `scope: Job` 的恢复尝试，限制普通同步补建，记录旧版本并一次性推进目标版本。
2. 以受控删除和原有终止宽限停止全部源版本训练 Pod。允许通过终止旧 Pod 完成停训，不能要求已经故障的进程回复。失联节点需额外的通信组或存储写入隔离证据。
3. 确认源版本成员不会继续写入后，按 UID 释放旧 PodGroup，创建新 PodGroup，遵守原队列和 Gang 准入。所有旧执行者退出后才能初始化新一代的运行时配置。共享检查点存储和 VCJob 本身始终保留。
4. 仅放行目标版本的训练 Pod，复查实际设备与新成员集合。完成建链并从同一已提交检查点启动。验证首个有效训练步，成功后解除本轮补建限制。

### 4.2 Pod 级路径

1. 固定 `(task, index, oldPodUID)`，保存健康成员摘要、PodGroup UID 和当前协议版本。校验非零 rank、Manager 可用、运行时协调范围以及组网方式。记录本轮是否授权扩大范围，再提交局部尝试。
2. 对故障实例发出带 UID 的终止请求或确认其已退出。由原有 TaskD 协调其余训练进程，允许故障 Pod 退出触发运行时处理。保留健康容器、服务和密钥，不调用整个 Job 的删除钩子。故障进程不可达时不能无限等待它的确认。
3. 确认旧目标不会再作为相同 rank 写入，原 PodGroup 可继续调度。只补建目标逻辑副本，新 Pod 同 rank、新 UID，沿用原 Job 版本。暂不允许旧组与替换成员同时提交训练结果。
4. 从实际分配刷新参与者地址与设备映射。成员就绪后按所选运行时协议放行一次。所有参与者完成新一轮建链，验证目标 UID、健康成员摘要、检查点和训练进度。若成功，`retryCount` 只增加一次。

### 4.3 从 Pod 升级到 Job

**明确失败。** 例如 `worker-3` 已从 UID A 替换为 B，B 启动失败。冻结本步结果为 `Failure`，若允许回退，立即停止局部补建和发布旧通知，开始交接。若本步只允许 `Timeout`，明确失败即结束，不能等到超时再回退。

**超时。** 每步首次提交时持久化 `stepStartTime` 和绝对截止时间 `stepDeadline`。换主按原截止时间重排队。到期重新读取当前成员、通知和结果。已确认本轮成功则结束，已确认失败按失败处理。没有确定结果且已经超时，停止发出本步的新操作。只有配置了 `Timeout` 且存在下一步，才允许从超时转入交接。超时不会撤销已经送达运行时的指令。

| 到期时的事实 | 处理 |
| --- | --- |
| 替代实例 B 等待建链，训练从未放行，能够取消旧通知并确认旧尝试失效 | 在授权和预算允许时进入 Job 步骤，记录 `fallbackReason: Timeout` |
| 容量不足或调度约束无法满足 | 记录 `Blocked` 和容量原因，保留健康 Pod，避免通过全量删除争取资源 |
| 节点失联或旧训练进程可能继续写入 | 记录 `Blocked`，禁止放行同 rank 新实例 |
| 已放行训练，仅缺有效步回执 | 记录 `Unverified`，接受当前尝试的可信迟到结果，禁止把回执丢失解释成失败 |
| Job 步骤超时 | 无后续步骤。按证据记录失败、阻塞或待核验，禁止循环回到 Pod |

**交接。** 进入交接时，持久化交接原因、目标步骤和截止时间，锁定本次故障与检查点。撤销旧通知并核对替代实例、保留成员和未完成写入。如果先前已放行，先确认已停止或已隔离。交接中重新检查用户终止、有效回执和预算。无法证明安全时进入 `Blocked`，禁止以超时为由跳过隔离。交接不续期旧步骤，不提前消耗下一步时限。协议撤销和隔离检查须有界，使用运行时适配器的操作时限并持久化交接截止时间，超时进入 `Blocked`。

确认交接后以同一 `incidentID` 加新尝试号提交整 Job，整组范围包含仍在场的 B 及保留成员，不能重放目标 A。原子记录步骤索引、预算和新的截止时间，后续走 4.1。迟到的旧回执不能完成新一轮。若局部步骤在 12:00:00 提交，时限为 2 分钟，12:02:00 到期，12:02:05 完成交接并提交 Job，Job 的 10 分钟时限到 12:12:05 为止。端到端指标包含全部等待与交接耗时。

若新增故障发生在提交局部动作之前，重新评估本步是否适用。只有授权 `NotApplicable` 且存在下一步才可跳过，不扣未执行的 Pod 次数。提交之后的范围扩大按 `Failure` 处理并检查授权。整组进行中发生新故障时先更新避让和当前分配校验，禁止递归重启。

## 5. 选节点、设备分配与训练协作

### 5.1 调度与设备避让

1. VCJob 通过扩展资源请求表达设备类型与数量。社区调度器照常处理队列、Gang、拓扑和 NodeAffinity，绑定到满足条件的节点。
2. kubelet 在节点侧管理健康设备并调用 Device Plugin 的 `Allocate`。Volcano 不计算物理 NPU ID，不写 `predicate-time` 或厂商预选卡注解。
3. 发生故障后，Device Plugin 经 `ListAndWatch` 更新 kubelet。设备标记为不健康可降低 Node 的 allocatable，已经使用该设备的 Pod 仍需作业控制面处理。参考 [Kubernetes Device Plugin 机制](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/#device-plugin-and-unhealthy-devices)。
4. 恢复时按最小可信粒度避让。只有节点侧能确认精确隔离时才允许在原节点重新分配。若 ClusterD 已告警而节点设备状态尚未收敛，先对本轮受影响作业需要该资源的替代 Pod 排除原节点。替换后复查实际分配，确认前不放行依赖该条件的训练。

| 能力与限制 | 执行方式 |
| --- | --- |
| 原节点已可靠屏蔽故障设备 | 允许调度至原节点，物理设备交由 kubelet 分配。仅凭 allocatable 数量下降无法证明具体卡已被屏蔽 |
| 仅能确认故障节点或设备屏蔽未证实 | 在新 Pod 的 required node affinity 追加 `matchFields`，按 `metadata.name NotIn [故障节点]` 临时排除。对每个已有的有效 OR 分支取交集，每个排除节点单列一条要求，不扩宽原有约束 |
| 约束冲突、无备用容量或调度路径不执行该约束 | 不放宽用户约束，不绕过队列。等待有截止时间，报告容量不足或能力缺失。已创建 Pod 的硬约束需通过受控重建才能调整 |
| 需要全局隔离但只有 ClusterD 告警 | 本轮临时排除仅保护恢复中的 Job。全局设备隔离要由节点分配路径生效，未证实前不得声称已隔离，更不能因单卡告警永久封禁节点 |

使用已有 [Volcano NodeAffinity 过滤能力](../../pkg/scheduler/plugins/predicates/predicates.go#L554)，准入或运行前检查实际配置，排除绕过调度器的预绑定模板。若今后需要全局、拓扑或设备级调度扩展，单独按跨厂商场景提案。

原版 Ascend Device Plugin 存在两条路径。首个原型试验 `-volcanoType=false`、`-presetVirtualDevice=true`、整卡独占，VCJob 仍指定 `schedulerName: volcano`。前者选择设备插件内的分配协议，后者选择 Pod 调度器。两者需要联合测试。不要因使用 Volcano 就直接配置依赖定制选卡的分支。

- [Device Plugin 的 Allocate 代码](https://github.com/Ascend/mind-cluster/blob/master/component/ascend-device-plugin/pkg/server/plugin.go)在非定制路径使用 kubelet 传入的 ID。设备插件还有读取 PodResources、回填实际设备和组网信息的逻辑。需检查具体产品上设备 ID、逻辑 ID、物理 ID 的对应关系，尤其是部分整卡申请和同名 Pod 重建。
- 官方重调度示例使用 `-volcanoType=true`。普通部署清单与定制清单的恢复目录挂载不同。**关闭专用分配协议后，原版 TaskD 的文件通知、RankTable 更新和续训尚未证实。** 基础资源分配成功只能证明第一步。

### 5.2 昇腾协议与写入权

以下为首接需要开发和验证的协议实现。原厂源码仅用于核实外部格式和先后条件，不复用其管理组件。具体证据见[源码核查](./multi-vendor-fault-recovery-review.md)。

| 对象或动作 | 唯一责任方 | 约定 |
| --- | --- | --- |
| 作业与资源 | Volcano Job worker | 只在本 Job 的命名空间操作受控资源，依据 UID 认领。外部训练回报不能授权跨 Job 删除 |
| 训练成员 | Volcano 成员管理逻辑 | 初次、局部替换、全量重启均用有序的 `task/index → Pod UID、rank、地址、设备` 生成成员快照和摘要。逻辑序号稳定，替换后地址与设备必须刷新 |
| 作业运行环境 | VCJob 插件与训练镜像 | 使用已有 `volcano.sh/job-name`、稳定服务名、rank 和单独的应用启动等待条件。为 TaskD 校验 9601 通信、Manager 所在 rank、进程数、作业标识、框架适配及剩余重启能力 |
| `reset-config-<job>` | 本模式由 Volcano 昇腾协议模块创建并按阶段更新 | 以 Job 为属主，包含 `reset=true` 标签。关闭会竞争同一份状态的热复位、进程恢复写路径。初始即发现非本 Job 对象时停止，禁止接管 |
| CM 到文件 | 原版 Ascend Device Plugin | 核验节点目录 `/user/restore/reset/<namespace>.reset-config-<job>` 与训练容器 `/user/restore/reset/config/` 的对应关系。训练容器只读本作业目录，禁止挂载其他租户数据 |
| 进程协调 | TaskD 与适配的训练入口 | 由运行时管理退出、重启和重建通信。Volcano 不直接调用内部 Python 接口，不模拟 Agent 消息，不把进程控制搬进调度器 |
| 检查点和训练进度 | 训练应用，按需使用 MindIO | 只接受已原子提交且全组可加载的检查点。校验 Job 身份、模型版本、恢复代际和步数，拒绝半写入或无法读取的快照 |

**启动协作。** 首接按已验证镜像初始化 TaskD。先核对 `MINDX_TASK_ID`、`MASTER_ADDR`、节点数、每节点进程数和稳定 rank 的取值。PyTorch 组合由 rank 0 按原厂公开 API 初始化并启动 Manager。未配置进程级策略且未开启亚健康热切时，按相应版本文档核验 `TASKD_PROCESS_ENABLE=off`。训练入口或已有框架适配负责启动 Manager，控制器不得重复创建。原厂标签仅在实验证实某个保留组件确需读取时由协议模块写入，不能用标签代替恢复决策。

**通知时序。** 首次建组先准备启动信息和初始重置状态。Pod 替换期间观察原厂运行时的故障处理，先核对旧执行者状态、替换分配和本轮成员版本。TaskD 可能根据故障 rank 主动选中恢复，也可能根据 `RetryTime` 的变化选中恢复。需用场景回放和真机试验确定所选版本哪一步由 TaskD 自主完成、哪一步必须由外部发通知。不能把一次故障变成两次进程重启。

若该组合需要通知，在一个带资源版本条件的更新中写入动作标记和 `data`。动作标记放在 Volcano 注解，不改变 TaskD 的 JSON 协议。按已核对的 Pod 恢复路径更新 `reset.json` 中的 `RankList`、`UpdateTime`、`RetryTime` 等字段，`restartType=podReschedule` 与 `checkCode` 为同级键，校验值按原厂结构的 JSON 字节计算 SHA-256 十六进制。保存提交前版本、预期值和摘要，重入时读回核实，禁止盲目递增。整组换代前先结束旧 Manager，再初始化新代计数。不能用 Job 的 `retryCount` 替代运行时协议值。API 更新成功、文件已落盘、进程已消费及训练已恢复分别取证。

**组网。** 主验证组合优先使用训练框架原生 rendezvous，先证实目标镜像在换 Pod 后可重新组网。若目标组合需要静态 RankTable，必须由 Volcano 成员逻辑生成新版本，训练入口从受控的成员快照写入本作业的本地文件，原子切换并核对版本。按 TaskD 所用模式检查 `/user/serverid/devindex/config/version`。禁止直接用 ConfigMap 挂载 RankTable 文件，禁止让公共 controller-manager 挂载租户 PVC。依赖静态表的组合须额外通过换表测试。成员发布等待实际分配，不等待依赖成员表才能 Ready 的训练容器。

### 5.3 如何证明续训

首个可测试实现约定两个 Job 作用域的 Kubernetes ConfigMap。其用途是 Volcano 与已适配训练入口之间的通信，无须改动 ClusterD、TaskD 或引入新服务。可由等价的可信框架回执替代，保留以下语义。

| 对象 | 写入方 | 关键内容 |
| --- | --- | --- |
| `vc-recovery-context-<jobUID>` | Job worker | 当前动作编号、成员版本、按逻辑序号排列的参与者摘要、检查点引用、放行标志。初次启动也提供基线版本 |
| `vc-recovery-result-<jobUID>` | 本轮训练入口的 rank 0 | Job UID、故障和动作编号、rank 0 Pod UID、实际参与者摘要、恢复的检查点 ID 与 step、首个已完成的全组优化器 step |

由控制器预建两对象并设置 ownerReference。训练脚本仅获读取本 Job 上下文和更新本 Job 结果的最小权限，限制对象名称和服务账号。只有 rank 0 负责提交结果，结果对象的写权限仅授予当前上报者。共享同一服务账号的副本不能仅凭资源名称限制区分 rank。首接必须为上报者分离身份或使用可信框架回执。Controller 对照实际 Pod 与动作状态验证，拒绝旧代覆盖当前结果。使用单独的可信校验来源时可免除训练容器的 API 写权限。不得让训练侧上报单独触发销毁、解锁失联成员或突破租户边界。

**故障前的检查点基线。** 初次启动由控制器发布第 0 轮上下文。每次保存完成且所有分片已提交后，训练入口才在结果对象中更新独立的 `lastCommittedCheckpoint` 记录，包含作业 UID、成员版本、检查点 ID、提交清单摘要和步数。控制器核对当前轮次及提交证据，缓存最新有效引用。不得把“开始保存”或某个单独分片完成当作提交。故障发生后在恢复记录里固定该引用，回退继续使用同一份基线。故障发生在首次提交前且无可用初始快照时，报告 `NoCommittedCheckpoint`，不擅自从零开始训练。

训练入口在本轮**建链时**绑定上下文，参与者通过集合通信确认实际成员，使用该轮固定标识回报。不能在写结果时临时读取最新动作号冒充本轮。只有检查点加载一致、成员摘要一致、所有参与者完成同一有效优化器步且 `step > checkpointStep` 才记 `Succeeded=True`。若故障前已训练至 1200、检查点为 1150，恢复至 1151 证明已续训，重新达到 1200 才证明追回进度。两种时间分开记录。仅基础设施已就绪且缺少可信训练回执时，记录 `InfrastructureReady=True`、`Succeeded=Unknown`，超时后原因为 `TrainingProgressUnverified`。

## 6. 开发拆分与合入条件

| 工作项 | 主要改动位置 | 对应联合验收 |
| --- | --- | --- |
| A. API 与准入 | [Job API](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go)、[Webhook](../../pkg/webhooks/admission/jobs/validate/)，补 [bus 事件](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/events.go)与[动作](../../staging/src/volcano.sh/apis/pkg/apis/bus/v1alpha1/actions.go)、schema、生成代码、默认值、组合校验、开关与升级验证 | A01–A10 |
| B. 故障定位 | 建议在 [Job controller](../../pkg/controllers/job/) 下实现故障索引、输入解析和按 Job 入队，隔离厂商字段，只把已确认影响当前 Pod 的故障转换为显式订阅的策略事件 | I01–I07 |
| C. 生命周期执行 | [动作分发](../../pkg/controllers/job/job_controller.go)、[同步和删除](../../pkg/controllers/job/job_controller_actions.go)、[状态机](../../pkg/controllers/job/state/)，落实规则快照、两种目标、预算、分步计时、交接和单写入者 | J01–J03、P01–P04、F01–F04、T01–T06 |
| D. 训练协作 | [Job 插件](../../pkg/controllers/job/plugins/)、持续成员调和、运行时协议及训练入口示例。完成原版组件组合验证和检查点回执 | E01–E04、J01、P01、F01、T01 |
| E. 可靠性与报告 | 控制器重放、冲突、取消、权限和性能测试。记录证据与回归结果 | R01–R08、M01–M02 |

A 至 E 为同一次交付内可并行开发的工作项。管理面可以先用录制的故障数据和模拟训练入口开发，四组件兼容性试验同时开展。相同特性开关覆盖两条路径，默认关闭。未完成[联合验收](./multi-vendor-fault-recovery-acceptance.md)不得标记本次已交付。回滚时先停止接纳新尝试，保持原控制器处理已提交的尝试，完成或安全终止后再降级。旧版本控制器不得接管仍有活动恢复状态的作业。
