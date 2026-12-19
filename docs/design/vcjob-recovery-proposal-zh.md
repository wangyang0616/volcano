# 面向分布式训练的 VCJob 分级故障恢复提案

**一张加速卡故障，需要重建全部 128 个训练 Pod 吗？** 假设一次同步训练使用 128 个 worker，每个 Pod 申请 8 张卡。若故障只影响一个 worker，整组重建需要重新调度并启动 128 个 Pod。若运行时支持单成员替换，只需重建 1 个 Pod。若每 4 个 worker 必须一起重建，按分区恢复可以保留其余 124 个 Pod。两种局部恢复成功时都保留原 PodGroup。

**建议 Volcano 提供与硬件厂商和训练框架无关的恢复策略。** 用户在 VCJob 现有的 `policies` 中声明 `Recover`，选择替换故障 Pod、重建受影响的 Partition 或重建整个 Job，也可授权局部恢复失败或超时后回退到 Job。Job Controller 统一执行这套策略，无需新增恢复 CRD 或独立控制器。设备故障如何上报、哪些成员可以替换、训练进程如何重新组网，由各平台和运行时适配。

| 项目 | 内容 |
| --- | --- |
| 社区议题 | [volcano-sh/volcano#6573 · Support Multi-Level Fault Recovery for Distributed Training Workloads](https://github.com/volcano-sh/volcano/issues/6573) |
| 状态 | 中文讨论稿，供社区评审。分支原型已实现 Pod、Partition 和 Job 三种范围，真机续训与性能待验收 |
| 变更范围 | VCJob 生命周期策略、Job Controller、作业插件、准入与安装清单 |
| 启用方式 | `JobRecovery`，Alpha，默认关闭。准入和控制器同时开启 |
| 接入进展 | 已完成[首个接入插件](#附录-昇腾接入示例)的原型，另有模拟运行时测试。真机续训与时延尚待验证 |
| 评审入口 | [恢复策略](#2-用户如何声明恢复策略) · [分区示例](#22-按分区恢复) · [跨厂商扩展](#5-如何接入不同硬件和训练运行时) · [验证计划](#8-验证计划与社区交付) · [待讨论问题](#9-待社区决定的问题) |

## 1. 背景与社区价值

### 1.1 局部故障为什么会中断整个训练组

同步训练中的多个 worker 需要共同完成集合通信。一个成员因设备故障退出，其他成员即使容器和设备都健康，也可能停在下一次通信。训练能否继续，取决于运行时能否重新组建通信组、恢复一致的训练状态，以及编排系统能否及时补齐所需成员。

整组重建会释放健康副本已占用的资源。新训练组需要重新满足调度条件，等待容器启动和训练环境初始化。作业越大，一次局部故障牵连的健康副本就可能越多。有些运行时只能以一组成员为单位恢复通信或共享状态。假设每 4 个 worker 组成一个这样的单元，用户可以把它映射为 VCJob 的一个 Partition。这样既能让这 4 个成员一起重建，也能保留其余 31 个分区。健康 Pod 内的训练进程仍可能一起重启并加载检查点。要评估训练中断缩短了多久，需要比较两种路径从故障发生到首个有效训练步的耗时。

### 1.2 现有重启动作还缺什么

VCJob 已有 `RestartPod`、`RestartPartition`、`RestartTask` 和 `RestartJob`，适用于重启范围明确的场景。例如，只需重启失败副本时，用户可以继续使用 `RestartPod`。

**现有动作无法在一条规则中表达“先确认能否局部替换，补位失败或等待超时后再按授权重建整组”。** 把这段逻辑写进外部脚本，还需要自行跟踪替代 Pod 的身份、作业的剩余重试次数，以及控制器是否已经开始重启。

| 训练中发生的情况 | 用户需要表达的意图 |
| --- | --- |
| 设备已报故障，Pod 仍在 Running，或 Pod 先退出、设备报告后到 | 确认故障属于哪个 Pod 实例，同一故障只处理一次 |
| 同一分区的成员需要一起替换 | 明确授权重建故障所在分区的全部成员，包括其中仍健康的 Pod，保留分区外的成员 |
| 普通 worker 可以补位，协调者却无法单独替换 | 优先替换故障成员，无法单独替换时按用户授权重建整组 |
| 替代 Pod 启动失败，或排队超过 120 秒 | 分别决定失败、超时能否扩大恢复范围，所有尝试共用作业的重试上限 |

社区在 [#4744](https://github.com/volcano-sh/volcano/issues/4744) 中讨论过设备管理与故障信息来源，[#5385](https://github.com/volcano-sh/volcano/issues/5385) 记录了局部重启时删除 PodGroup 的影响。本提案聚焦两者之间的编排问题，即如何把可信故障映射到当前作业成员，并按用户授权执行恢复。

### 1.3 为什么由 Volcano 提供公共能力

设备平台最清楚故障影响了谁，训练运行时最清楚哪些成员可以替换。VCJob 控制器已经管理作业版本、重试次数、Pod 和 PodGroup 生命周期。如果每个设备平台都另写一套删建逻辑，就要分别处理与作业补副本、重启、终止之间的竞争，用户也需要学习多套回退规则。

| 受益方 | 社区提供的能力 | 如何验证 |
| --- | --- | --- |
| 训练用户 | 用同一组策略字段控制恢复范围、超时和回退，保留恢复范围外的副本 | 对比重建 Pod 数、回滚步数和到首个有效训练步的时间 |
| 集群运维人员 | 沿用现有队列、Gang 和抢占机制，统一查看恢复事件、阻塞原因和已用重试次数 | 故障重放或控制器重启后，确认没有重复删建、重复扣账 |
| 硬件与框架接入方 | 按自身能力提供故障归属、角色判断和必要通知，复用 VCJob 的恢复执行逻辑 | 更换适配实现后，公共策略、状态字段和回退规则保持一致 |
| Volcano 维护者 | 在一个 Job worker 中协调恢复与正常作业生命周期，公共逻辑可在 CPU 环境回归 | 用不同运行时行为验证同一套控制器和 API |

### 1.4 同一故障下的三种恢复范围

8 个 worker 各申请 8 张卡，每个节点提供 8 张卡。Task 按副本序号分成 4 个分区，每区 2 个 Pod。假设 worker-3 故障，资源可用且运行时允许相应操作，三种策略各自执行如下。

![worker-3 故障时，Pod 更换 3，Partition 更换 2 和 3，Job 更换全部 8 个成员](./images/job-recovery/08-recovery-scopes.svg)

选择 `Partition` 就授权替换同区仍健康的 worker-2。只想替换 worker-3 时应选 `Pod`。分区由作业声明，设备故障位置和节点拓扑不会自动扩大删除范围。

### 1.5 首版范围

| 支持 | 边界 |
| --- | --- |
| 一个固定规模训练组，支持替换故障 Pod、重建受影响分区、整组重建，以及局部向整组回退一次 | 支持一个 Task 模板创建多个 Pod。多个 Task 模板、弹性扩缩和混合厂商训练留待后续讨论 |
| 接收 Pod 失败和能归属到当前 Pod 的外部故障 | 设备诊断、选卡、复位、节点隔离与解隔离由现有平台负责。`DeviceUnhealthy` 独立演进 |
| 局部恢复保留目标集合外的 Pod 和容器，按需通知训练运行时 | 运行时仍可能重启所有训练进程。Volcano 不修改训练脚本，不注入进程重启代理，不要求训练进度回执 |
| 复用现有调度机制 | 不承诺备用容量或恢复时延。平台通过明确的节点和设备健康约束阻止错误分配 |

## 2. 用户如何声明恢复策略

### 2.1 用同一条规则处理两类故障

下面只展示公共策略。提交完整作业时，还需在 `spec.plugins` 中选择一个支持这些步骤的恢复插件。插件名称、设备资源名和训练镜像随平台配置，均不进入 `policies`。

```yaml
spec:
  maxRetry: 3
  policies:
    - events: [PodFailed, PodFaultDetected]
      action: Recover
      recovery:
        steps:
          - scope: Pod
            fallbackOn: [NotApplicable, Failure, Timeout]
            timeoutSeconds: 120
          - scope: Job
```

`PodFailed` 可以独立触发这条规则。新增的 `PodFaultDetected` 表示控制器已确认外部故障影响当前 Pod，Pod 仍为 Running 时也可以触发。两者共用一条规则时，无需为等待设备告警而延迟处理 Pod 失败。

| 用户选择 | 执行结果 |
| --- | --- |
| 只配置 `Pod` | 仅替换已确认的故障副本，保留健康副本、Job 版本和原 PodGroup。无法局部处理时报告原因，不自动扩大范围 |
| 只配置 `Partition` | 重建所有受影响分区内的 Pod，保留分区外成员、Job 版本和原 PodGroup。不能局部处理时报告原因 |
| 只配置 `Job` | 保留 VCJob UID，版本加一。旧组退出后重建 PodGroup 和全部训练 Pod |
| `[Pod, Job]` 或 `[Partition, Job]` | 先评估能否局部处理。只在获得相应授权且预算足够时跳过局部或回退到整组，最多扩大一次 |

### 2.2 按分区恢复

下面是分区策略的配置片段，省略插件、训练容器和资源请求。它复用 [Task 的 `partitionPolicy`](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go#L283)。仅配置分区不会启用恢复，只有显式选择 `scope: Partition` 才会重建同区的其他成员。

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

分区编号为从 0 开始的副本序号整除 `partitionSize`。例如 worker-3 属于分区 1。若 worker-2、worker-3 同时报错，只重建这两个成员一次。若 worker-3、worker-6 同批报错，目标为 2、3、6、7，仍只提交一个动作、消耗一次重试。所有目标共用 120 秒的时限。满足通知条件后，控制器按整个动作通知运行时一次。

**为什么保留 `RestartPartition`？** 只需按既有生命周期事件重启一个分区时可继续使用它。`Recover` 额外处理外部故障归属、同批多分区合并、运行时通知和条件回退。两者各自保持独立语义，控制器不会串联执行。

### 2.3 回退条件与时间起点

| 首步的 `fallbackOn` | 何时成立 | 示例中的处理 |
| --- | --- | --- |
| `NotApplicable` | 局部动作提交前，确认目标中有不可替换成员、目标覆盖全组，或剩余预算不足以同时支持局部尝试和后续回退 | 运行时确认故障成员是无法单独替换的协调者，直接提交 Job 动作，只扣一次 |
| `Failure` | 局部动作提交后出现明确失败。包括替代 Pod 失败、新故障影响保留成员、确认保留 Pod 被删除，或原 PodGroup 被删除或正在删除 | 停止局部补建，转为整组恢复。清理范围包含刚补建的 Pod |
| `Timeout` | 从局部动作提交起计时，包含资源排队、绑定和启动。到期复核仍缺成员、未运行、必要的分配证据仍不齐，或确认通知未写入 | 到 120 秒时允许回退。已完成的动作直接收尾，通知结果未知时先核实 |

两步策略省略 `fallbackOn` 时默认仅允许 `Failure`。只有显式选择 `Timeout` 才计时，此时省略 `timeoutSeconds` 取 600 秒。未授权超时回退时，容量不足的替代 Pod 可能一直等待。整组重建也无法增加物理容量。

**明确失败优先于超时。** 例如只授权 `Timeout`，替代 Pod 在第 35 秒明确失败，控制器会报告阻塞，不能等到第 120 秒再按超时扩大范围。无法确认对象属主、旧实例安全退出或通知写入结果时，也不能以超时跳过核验。

现有规则的 `policies[].timeout` 控制首次动作前的延迟。若配置 `timeout: 30s`，故障在第 0 秒发生、局部动作在第 30 秒提交，步骤时限为 120 秒，则最早在第 150 秒按超时复核。重复事件和控制器换主不重置已提交步骤的起点。

### 2.4 保留普通重启策略

如果希望普通训练错误继续触发整组重启，只有设备故障才优先局部恢复，可沿用第 2.1 节的重试预算，改用以下两条规则。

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

仅在这类混合策略下，原型把普通重启的最早执行时间设为失败时间加 `max(原规则延迟, 10 秒)`。有容器结束时间时以它为准，否则使用控制器首次观察到失败的时间。下例假设容器在第 0 秒退出，控制器同时收到失败事件。

- 如果第 4 秒收到属于同一实例的可信设备报告，则执行硬件恢复规则。
- 如果没有可信报告，普通规则原本无延迟，则第 10 秒起可执行 `RestartJob`。归属不明只告警，不重新开始等待。
- 如果普通重启已提交，迟到报告不能撤回重启，也不能作用于同名的新 Pod。其他成员已到期且独立要求整组重启时，整组重启优先。

这个选择会给纯软件失败带来最多 10 秒的额外策略等待。只使用原有动作的作业不受影响。

## 3. API、重试预算与兼容性

### 3.1 策略契约

在 [LifecyclePolicy](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go) 中增加可选的 `recovery` 字段，类型为 [RecoveryPolicy](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/recovery.go)。它是本条 `Recover` 动作的参数，不增加与 `policies` 并列的顶层策略。

| 字段 | 约束 |
| --- | --- |
| `event` 或 `events` | 二选一，显式指定 `PodFailed`、`PodFaultDetected` 或两者。恢复规则不接受通配事件、重复事件和 `exitCode` |
| `action` 与 `recovery` | 使用 `Recover` 时必须提供 `recovery`，其他动作不接受该字段。`PodFaultDetected` 只与 `Recover` 配合使用 |
| `recovery.steps` | 有序列表，整体更新。只允许 `[Pod]`、`[Partition]`、`[Job]`、`[Pod, Job]`、`[Partition, Job]`，末步不得设置回退条件或时限 |
| `fallbackOn` | 无序、非空、不可重复。仅两步策略的第一步可设 |
| `timeoutSeconds` | 仅授权 `Timeout` 后可设，取正整数秒 |

**一次只选择一种局部范围。** `Pod` 和 `Partition` 是两种替换单位。两者都可直接回退到 `Job`。不接受 `[Pod, Partition]` 或 `[Pod, Partition, Job]`，避免一次局部失败后再次替换刚补建的成员。缺少有效分区配置或插件不支持该范围，按配置错误处理，不自动改用 Pod 或 Job。

沿用 [Task 优先、Job 其次的匹配规则](../../pkg/controllers/job/recovery/policy.go)。同一列表不能将同一个事件同时分配给 `RestartJob` 和 `Recover`。如果同一训练组的两个事件分别匹配到 `Recover`，解析默认值后的步骤、回退授权和步骤时限必须一致，允许各自设置首次动作延迟。这样，即使两路信号同时影响多个成员，控制器也只有一套恢复步骤需要执行。

### 3.2 复用现有重试上限

Job 的 `spec.maxRetry: -1` 允许普通重启和快恢不限次数，仍记账、去重并遵守单次故障的回退授权。省略或设为 0 仍默认 3。正数时可用恢复次数为 `max(0, spec.maxRetry - 1 - status.retryCount)`。首次运行占一次。为单步或完整两步留足次数，建议分别设置至少 2 或 3。执行动作时检查剩余次数，启动时不按步骤数拦截。同批多个目标合并为一次局部动作。

以下结果均从 `maxRetry: 3`、`retryCount: 0`、`version: 0` 独立开始。

| 实际执行路径 | 最终 `retryCount` | 最终 `version` | 哪些对象换 UID |
| --- | --- | --- | --- |
| Pod 或 Partition 成功，替换一个或多个目标 | 1 | 0 | 只有目标 Pod |
| 直接 Job 或因 `NotApplicable` 跳过局部步骤 | 1 | 1 | 全部 Pod 和 PodGroup |
| 已提交 Pod 或 Partition，再因 `Failure` 或 `Timeout` 回退 | 2 | 1 | 全部 Pod 和 PodGroup，含局部补建成员 |
| 重放同一已提交动作 | 不变 | 不变 | 不因重放再次替换 |

**连续故障的例子。** 第一次局部成功后仅剩一次尝试。若再次命中两步策略，剩余次数已不足以先尝试局部恢复再回退。此时仅在授权 `NotApplicable` 时直接执行 Job，否则报告阻塞。控制器不会为回退提前扣账，也不会为一次新故障重置预算。

## 4. 控制器如何执行恢复

![VCJob 的恢复策略与执行由 Volcano 统一管理，设备与运行时差异由插件适配](./images/job-recovery/07-recovery-boundaries.svg)

### 4.1 数据流与职责

1. **准入。** Webhook 校验功能开关和规则格式，按需补齐插件依赖。Job worker 负责解析生效规则、检查训练组和厂商前提。模板不满足要求时报告原因，禁止据此扩大恢复范围。
2. **归属。** Pod 事件与厂商报告唤醒同一个 [Job worker](../../pkg/controllers/job/job_controller_recovery.go)。控制器核对 VCJob UID、版本、Task、逻辑序号和 Pod UID。硬件路径还要核实节点、实际设备分配和故障发生时间。外部报告不能直接下达删除命令。
3. **提交。** Pod 范围取已确认的故障成员。Partition 范围将其扩展为受影响分区的并集，核对每个成员的身份和可替换性。分区标签缺失、与序号矛盾或成员身份不明时，等待复核，不删除、不扣账。详见[分区目标计算](./multi-vendor-fault-recovery.md#43-partition-级路径)。同一 Job 只有一个活动动作。控制器先用带 `resourceVersion` 的状态更新写入执行范围、重试计数和版本，再开始删建。该动作优先于普通副本同步，显式终止或中止仍可打断恢复。
4. **执行。** [局部路径](../../pkg/controllers/job/job_controller_recovery_actions.go)按旧 UID 删除目标，按相同逻辑名称和原模板补建。整组路径清理全部旧版本成员，再重建 PodGroup 和训练 Pod。所有删除都核对对象身份，不接管同名异 UID 的 PodGroup。
5. **调度与通知。** 现有调度器按资源请求、队列策略、Gang 和节点可调度性为新 Pod 选择节点。局部恢复要求所有预期成员均已绑定，且运行中成员通过适用的分配校验，才向训练运行时发送必要通知。
6. **完成。** 控制器重读并核对成员身份和状态。所有预期 Pod 均为 Running、必要通知写入成功且没有新确认的失败，才清空 `status.recovery`。训练是否真正恢复，需另查检查点加载和后续迭代。

以 Pod 范围为例，两个 worker 同时故障、仅有一个备用位置时，先提交两个替代 Pod 参与正常调度。只绑定一个时不发送整组通知。容量恢复后继续执行，或在授权时限到达后复核回退条件。控制器不做容量预检，不主动抢占其他作业，也不注入临时节点避让。

### 4.2 最小持久化状态与幂等性

`status.recovery` 只保存当前动作。完成后清空，故障历史和厂商设备码不进入公共状态。

| 字段 | 写入时机与用途 |
| --- | --- |
| `scope`、`podGroupUID` | 每次动作保存范围和原组 UID。转为整组时沿用原 UID，防止误删替代组 |
| `targets[].name`、`targets[].uid` | 两种局部动作保存全部目标的旧身份。分区内健康成员也在其中，提交后不再按标签扩大范围 |
| `startedAt` | 仅授权超时回退的局部动作保存，换主后沿用原起点 |

用 `Job UID / version / retryCount` 标识一次动作。控制器重启、状态写入冲突或请求响应丢失时，先重读对象。已经提交就继续该动作，过期请求直接丢弃。Kubernetes 不提供跨对象事务，厂商通知也必须支持按同一标识重复调用。

- **局部恢复中再次故障。** 同一旧 UID 的重复事件不重复扣账。若替代实例或其他保留成员出现新失败，在当前动作内按 `Failure` 判断，不能并行开启第二个局部动作。
- **局部恢复完成后再次故障。** 新故障重新匹配策略并检查剩余预算。旧报告不能因 Pod 同名、复用同一张卡或汇总时间变化而自动归属到新实例。
- **结果不明。** 读取失败、对象身份冲突或旧节点不可达时保留现场并重试核验。原型没有外部隔离回执接口，不能将节点禁调、Pod 对象消失或超时视作旧进程安全退出的证明。

## 5. 如何接入不同硬件和训练运行时

### 5.1 同一条策略在不同运行时如何生效

假设两个作业都使用第 2.1 节的 Pod 策略，预算充足，故障都发生在 worker-0。决定恢复范围的是该成员能否被独立替换。副本序号本身没有特殊的公共语义。

| 运行时提供的事实 | Job Controller 按同一条策略执行 | 运行时协同 |
| --- | --- | --- |
| 所有 worker 对等，worker-0 可以替换 | 只替换 worker-0，保留健康 Pod 和 PodGroup，消耗一次重试 | 运行时自行发现新成员，无需额外通知 |
| worker-0 承载无法独立替换的协调者 | 命中已授权的 `NotApplicable`，直接重建整组，消耗一次重试 | 新组按正常启动流程建立通信 |

若用户未授权 `NotApplicable`，第二个作业会报告阻塞。插件只能说明成员是否可替换，不能自行决定扩大删除范围。只支持整组恢复的平台也可以从 `PodFailed` 加单步 `Job` 开始接入。

若改用第 2.2 节的策略，即使只有 worker-1 故障，也必须检查同区的 worker-0。对等组可以一起替换 0 和 1。若 0 是不可替换的协调者，按 `NotApplicable` 和预算决定直接重建整组或阻塞。不得只替换 1 来绕过用户选择的分区边界。

### 5.2 哪些能力可以复用

**不同平台共用 VCJob 的事件、恢复步骤、重试预算和状态。** 设备型号、故障码、报告格式、特定角色编号和通知协议由接入实现处理。平台无需提供另一套作业 CRD、调度算法或负责删建 Pod 的控制器。

每个作业通过 `spec.plugins` 选择一个恢复实现。原型在控制器进程内注册 [Provider](../../pkg/controllers/job/recovery/provider.go)，使用内部 Go 接口，暂不定义外部协议。

| 插件职责 | 接口 | 公共控制器如何使用 |
| --- | --- | --- |
| 检查作业和成员 | `Validate`、`VerifyPod`、`CanReplace` | 检查模板与 Pod 身份。接入方结合所有成员和整批目标判断能否安全替换，包括对 0 号角色的处理 |
| 提供故障事实 | `Fault`、`VerifyAllocation` | 区分已归属的故障、无匹配故障和证据不足。独立校验新分配，不等待历史故障清除 |
| 管理运行时通知 | `Initialize`、`Notify`、`Cleanup` | 在初次创建、整组切换、局部补位和结束时调用。无需通知的实现可直接返回 |

### 5.3 新增接入方需要做什么

1. 在作业插件中实现并注册 Provider，校验所支持的作业模板与恢复步骤。仅支持整组恢复的实现应拒绝两种局部策略。支持 Pod 的实现也要显式校验是否能按分区替换。
2. 如需支持 `PodFaultDetected`，接入平台故障源，定位受影响的作业并唤醒 Job worker。仅使用 `PodFailed` 的实现可以复用现有 Pod 事件。
3. 用相同的回归场景验证故障归属、局部替换、授权回退及重放，按需补充运行时通知测试。接入新平台时应能保持 `policies`、`status.recovery` 和公共调度流程不变。

**原型验证范围。** [模拟运行时测试](../../pkg/controllers/job/job_controller_recovery_test.go)覆盖了仅支持整组恢复、对等成员独立替换和局部失败后回退，且无需专用通知对象。当前[控制器初始化代码](../../pkg/controllers/job/job_controller_recovery.go#L54)只注册了[首个接入实现](#附录-昇腾接入示例)。新增真实故障源仍需修改注册和事件监听代码，尚未验证第二家硬件平台。

## 6. 备选方案与取舍

| 备选方案 | 选择依据与代价 |
| --- | --- |
| 仅复用 `RestartPod`、`RestartPartition` 或 `RestartJob` | 固定范围重启仍推荐使用原动作。将运行时通知、关联窗口和多步回退直接加到旧动作会改变已有作业语义，因此建议显式选择 `Recover` |
| 增加顶层 `recoveryPolicy` 或固定组合动作 | 顶层策略需要再定义与 Task、事件、延迟的优先关系。固定组合动作会使每种执行顺序都需要一个新名字。有序步骤复用现有匹配机制，三种范围共用一套回退条件 |
| 独立控制器监听故障并直接删除 Pod | 能独立部署，但与 VCJob 的补副本、延迟重启和终止操作存在竞争。保留现有 Job worker 作为唯一执行者，代价是需要在控制器内接入厂商实现 |
| 依赖厂商定制调度器 | 专用拓扑和选卡策略需要单独维护调度路径。公共恢复机制沿用标准扩展资源与调度约束，不引入厂商专用调度栈 |

## 7. 上线、可观测性与回滚

- **启用。** 更新 VCJob 和 CronJob CRD、对应客户端、准入和控制器后，在准入与控制器同时开启 [`JobRecovery`](../../pkg/features/volcano_features.go)。调度器无需开启该门控。旧客户端整对象写回可能丢失新字段。
- **权限。** 平台限制故障报告、设备分配证据和运行时通知的写入者。训练作业不能自行声明设备分配结果或伪造控制面的恢复通知。
- **观察。** `AttributionPending` 表示故障归属待核实，独立的 Pod 失败规则仍可执行。`RecoveryStarted` 表示动作已提交，`RecoveryBlocked` 指出无法继续的原因，`RecoveryCompleted` 表示编排完成。联合查看 Job 版本、重试计数、Pod 和 PodGroup UID。
- **回滚。** 先停止提交新策略，等待启用功能的作业结束或正常终止并确认旧成员退出，再停用门控并回滚组件。避免旧控制器接管仍有 `status.recovery` 的作业。

## 8. 验证计划与社区交付

### 已完成的无卡验证

社区开发者可按[测试手册](../development/job-recovery-testing-zh.md#1-cpu-环境)准备依赖，在原型仓库根目录运行以下目标。独立控制面与 Kind 共用[同一组场景](../../pkg/controllers/job/recovery_integration_test.go)，两者均模拟设备与厂商报告。下表记录 2026-12-18 的无卡验证结果。分区用例覆盖普通退出、模拟设备故障、不可替换成员、明确失败和超时回退。

| 命令 | 验证内容 | 已有结果 |
| --- | --- | --- |
| `go test ./pkg/controllers/job -run '^TestRecoveryPeerProvider$' -count=1` | 模拟另一种运行时，验证仅支持 Job、对等成员替换和失败回退 | 3/3 通过 |
| `make test-recovery` | 生命周期规则、回退授权、重启重放、丢失响应、分配核验、插件兼容 | 专项测试通过 |
| `make test-recovery-integration` | 独立 API Server、etcd 和调度器，模拟 kubelet 状态 | 18/18 通过，包含 A3 资源别名 |
| `make e2e-test-recovery` | 临时 Kind 集群、真实 kubelet、模拟 Device Plugin 和 CPU 容器 | 分区版本 17/17 通过，未覆盖资源别名 |

验收局部恢复要确认目标外成员的 **Pod UID、容器 ID、重启次数和原 PodGroup UID 均不变**。整组恢复要确认 VCJob UID 保持不变、全部 Pod 与 PodGroup 更换、版本增加一次。重复报告不能再次扣账。混合策略还要覆盖先收到 `PodFailed`、后收到同一实例的设备故障，以及局部成功后再次发生普通整组重启。

### 尚待验证

- **Partition 真机验证。** 按[分区验收用例](./multi-vendor-fault-recovery-acceptance.md#q--分区恢复)在真实训练中确认分区内健康成员被替换、区外成员原地保留并且训练继续推进。回退到 Job 成功不能算分区恢复成功。
- **跨平台复用。** 邀请另一家硬件或训练框架接入方使用相同的策略与测试，核对是否需要修改公共字段、回退判断或调度逻辑。记录不能复用的环节，作为调整接口的依据。
- **真机续训。** 按平台分别验证故障归属、实际分配、成员重组和检查点加载。以故障后出现有效训练迭代作为续训证据。仅凭 Pod Running 或写入通知无法通过验收。
- **收益与稳定性。** 同一硬件和工作负载下对照局部恢复与整组恢复，分别记录故障发生到编排完成、到首个有效训练步的时间，以及回滚步数与重建 Pod 数。补测长时间故障重放、控制器换主及大规模集群的 API 读负载。当前没有真机恢复时延结论。

### 建议的评审拆分

1. 先评审公共 API、兼容性和回退默认值，附策略校验测试。
2. 评审 Job Controller 的三种恢复范围、预算及幂等处理，附模拟厂商和控制面回归。
3. 单独评审首个接入插件、部署权限和端到端验证，按硬件型号记录真机结果。

公共能力与具体接入分别提交测试。功能默认关闭，已有作业保持原有重启行为。

## 9. 待社区决定的问题

1. **策略表达。** `Recover` 加有序步骤能否覆盖其他训练框架的场景？哪些场景仍需使用独立的恢复范围或不同的角色判断？
2. **默认授权。** 两步策略省略 `fallbackOn` 时是否只允许 `Failure`？仅剩一次尝试时，是否接受由 `NotApplicable` 决定直接整组或阻塞？
3. **信号先后。** 混合策略下固定 10 秒的关联窗口，能否平衡迟到设备报告与普通重启延迟？希望接入方提供两路事件实际到达的时间差。
4. **扩展边界。** 对于不同的设备平台和训练框架，哪些故障归属、成员替换或通知需求无法通过现有 Provider 表达？哪些差异确实需要进入公共 API？

## 附录 昇腾接入示例

昇腾是首个接入示例。下文以 MindCluster 26.2.1 普通训练重调度为参照，说明一种平台如何实现第 5 节的接口。其他平台可使用自己的故障源、角色规则和训练协议。

**长期架构边界。** 昇腾侧仅复用 ClusterD、Ascend Device Plugin、TaskD 和已有的 MindIO 能力。作业管理和恢复决策由 VCJob 控制器负责，调度沿用 Volcano 社区实现。方案不引入 NodeD、Ascend Operator、AscendJob CRD、Ascend-for-Volcano 及其专用重调度器。

![MindCluster 原生重调度与 Volcano 接入方案的组件复用和职责变化](./images/job-recovery/01-mindcluster-comparison.svg)

| 环节 | 原型行为与约束 |
| --- | --- |
| 作业接入 | 使用 `ascend-recovery: []` 选择实现。含局部步骤时自动补齐 `svc` 与 `hcclrank`，保留显式参数。仅选 Job 时沿用原有网络和 rank 配置。没有 `Recover` 规则时按普通作业创建和重启 Pod |
| 作业配置 | 一个名称可自定义的 Task 模板可创建多个 Pod。允许初始化容器和多个辅助容器。昇腾局部恢复或硬件故障归属通过唯一申请 NPU 的普通容器识别训练成员，纯 `PodFailed → Job` 无需 NPU。`minAvailable` 可低于副本数，局部通知仍等待全部成员绑定 |
| 设备归属 | 通过 Device Plugin 回写的设备集合、Pod UID 和主机地址核对 ClusterD 汇总，再将故障发生时间与当前 Pod 的调度、启动和退出时间比对。首次 LIST 同样参与判断。`UpdateTime` 用于排序，静默不表示清除或过期。A3 可配置一个 [Kubernetes 资源别名](../user-guide/how_to_use_job_recovery_zh.md#34-可选的-a3-资源别名)，分配注解和 ClusterD 故障键保持原厂标准 |
| 训练协同 | 0 号承载 TaskD Manager，不能单独替换。局部补位后控制器幂等更新 reset ConfigMap，设备插件同步本地文件，TaskD 管理训练进程。启用局部协议的作业发生整组恢复或普通 `RestartJob` 时，在旧组退出后、新组启动前将 `RetryTime` 归零。仅配置 Job 步骤时无需局部通知协议 |

**分区接入。** [昇腾插件](../../pkg/controllers/job/plugins/ascend/ascend.go)复用 TaskD 的作业级通知。命中含 0 号 Manager 的分区即判局部不适用，即使 0 号本身健康。一次多分区恢复只更新一次 reset。分区由 VCJob 定义，不依赖原厂拓扑算法。A3、A5 均需单独验证。

**部署权限。** Volcano 控制面独占受管 reset 对象的写权限。训练作业不得预填设备分配证据。校验和不提供身份认证。详见[权限配置](../user-guide/how_to_use_job_recovery_zh.md#33-限制-reset-写入)、[完整 VCJob 示例](../../example/job-recovery/ascend.yaml)和[用户手册](../user-guide/how_to_use_job_recovery_zh.md#4-作业用户提交训练作业)。

**能力差异。** 节点隔离与解除由集群平台负责。方案不提供 NodeD 的节点、网络和关联故障诊断，也不实现原厂专用拓扑重调度或 RankTable 生成。控制器只保证同一动作不会重复递增通知，TaskD 自主恢复与文件通知的协调由 TaskD 负责。

**A3、A5 分开验收。** 原厂安装流程要求先部署 Ascend Operator。需在不安装 Ascend Operator、AscendJob CRD 和 NodeD 的环境中验证 ClusterD 能否持续发布有效设备汇总。再分别验证标准调度下的实际设备映射、TaskD 文件消费、训练重组和检查点续训。未通过设备汇总验证的环境不能宣称支持基于 ClusterD 的硬件故障触发。

[昇腾控制面与通知路径](./images/job-recovery/02-controller-architecture.svg) · [两路信号到达顺序](./images/job-recovery/03-signal-sequence.svg) · [双故障与容量不足](./images/job-recovery/05-capacity-fallback.svg)

[按原厂架构图核对组件编号](./images/job-recovery/06-mindcluster-recovery-architecture.svg) · [原生职责与替代关系](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#原生职责与替代关系) · [能力差异与约束](./multi-vendor-fault-recovery-review.md#与-mindcluster-v2621-的能力对照)

[公共技术设计](./multi-vendor-fault-recovery.md) · [昇腾接口详设](./multi-vendor-fault-recovery-mindcluster-26.2.1.md) · [联合验收清单](./multi-vendor-fault-recovery-acceptance.md) · [用户手册](../user-guide/how_to_use_job_recovery_zh.md) · [CPU 与真机测试手册](../development/job-recovery-testing-zh.md)
