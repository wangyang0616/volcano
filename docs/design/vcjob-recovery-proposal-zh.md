# VCJob 故障快恢生命周期策略提案

| 项目 | 说明 |
| --- | --- |
| 状态 | 中文讨论稿，分支原型。尚未合入上游 |
| 涉及模块 | Batch API、VCJob controller、作业插件、Job 准入、安装清单 |
| 启用方式 | `JobRecovery`，Alpha，默认关闭。准入和控制器同时启用 |
| 首个接入 | 昇腾。以 MindCluster v26.2.1 普通训练重调度为参照，优先验证 A3、A5 |
| 配套材料 | [详细设计](./multi-vendor-fault-recovery.md) · [原生对照](./multi-vendor-fault-recovery-mindcluster-26.2.1.md) · [用户手册](../user-guide/how_to_use_job_recovery_zh.md) · [测试手册](../development/job-recovery-testing-zh.md) |

## 摘要

建议为既有 VCJob 生命周期策略增加 `Recover` 动作。用户声明哪些事件允许恢复、先替换哪些成员、何时允许扩大到整组。Job controller 负责副本与 PodGroup 的变更。硬件厂商负责把故障归属到当前分配，并按需衔接已有训练运行时。调度器沿用现有节点选择和资源分配机制。

## 动机与用户场景

一个 3 副本训练作业每个副本使用 8 卡，另有一台备用节点。1 号副本的一张卡损坏。用户希望保留 0 号和 2 号的容器，补建同名的 1 号。若受损的是 0 号协调者，或替代副本在规定时间内没有运行，则按预先授权的规则选择整组重建。

![在相同设备故障下比较两种替换范围](./images/job-recovery/04-pod-vs-job.svg)

`RestartJob` 适合明确要求整组重启的作业。训练恢复还需要区分同名副本的新旧 UID、关联晚到的设备告警、保留未受影响的容器、在多成员补齐后通知既有运行时。把各厂商的判断都放在调度会话里，会让生命周期决策依赖特定调度插件。

### 目标

- 一个 VCJob 可选择直接 Job 恢复、仅 Pod 恢复或有条件的 Pod → Job 升级。一次局部动作可包含多个目标。
- 对重复事件、请求重试和控制器重启使用同一份持久化意图。允许明确失败、超时和不适用分别授权。
- 将设备命名、故障格式、角色限制和通知协议留在厂商实现内。其他厂商可以先只支持 Job。
- 未启用的作业继续使用既有策略。在纯 CPU 环境验证编排结果。

### 非目标

不引入独立恢复 CRD、恢复控制器、专用调度算法或训练进度回执。不负责节点隔离、物理选卡、复位、检查点选择或静默卡死检测。首版不支持 Partition、跨集群、弹性扩缩、多训练组和混合厂商训练。`DeviceUnhealthy` 独立演进。

## API 与行为

以下是 `spec` 片段。完整的作业还需满足[模板约束](../user-guide/how_to_use_job_recovery_zh.md)。

```yaml
maxRetry: 3
plugins:
  ascend-recovery: []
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

沿用 `spec.policies` 和 `spec.tasks[].policies`，按 Task 优先、同层声明顺序匹配。`recovery` 是 `Recover` 的参数，无新增的顶层策略。同组生效的恢复步骤必须一致。同一列表不能把 `PodFailed` 同时分给两条规则。`PodFaultDetected` 需要显式声明，不能由通配事件授权，也不接受外部直接提交恢复命令。

| 输入或状态 | 行为 |
| --- | --- |
| 仅配置 `[{scope: Job}]` | 保留 VCJob UID，版本和重试计数各加一，清理全部旧版成员，重建 PodGroup 和成员 |
| 仅配置 `[{scope: Pod}]` | 仅替换已核实的目标，保留版本和 PodGroup，不能自动扩大范围 |
| 两步且省略 `fallbackOn` | 默认仅 `Failure`。末步不得设置回退条件或时限 |
| `NotApplicable` | 例如首接的 0 号不可单独替换，已授权且有预算时直接 Job，只计一次。身份缺失或模板错误不授予整组删除权 |
| `Failure` | 局部动作尚未完成时有明确新失败，允许升级一次。未授权的失败不转为超时 |
| `Timeout` | 从局部动作提交起计时，含调度等待。默认 600 秒，可配置正整数。旧实例退出与身份校验仍须满足 |
| 重试预算 | 可用次数为 `maxRetry - 1 - retryCount`。单步至少配置 2，两步至少 3。局部提交和实际升级各占一次，同批多个目标只占一次 |

若保留 `PodFailed → RestartJob`，另用 `PodFaultDetected → Recover`，普通重启按失败时间至少等待 10 秒，与原规则延时取较大值。只接受能归属到同一实例的设备报告。普通重启一旦提交，迟到告警不撤销它。两个事件共用同一条 `Recover` 时无须等硬件告警才开始处理 Pod 失败。

## 架构与职责

![Volcano 作业控制面、调度器、Kubernetes 和外部组件的边界](./images/job-recovery/02-controller-architecture.svg)

1. **准入**校验开关和规则形状。检测到 `ascend-recovery` 时补齐 `svc` 和 `hcclrank`，保留用户参数。仅配置插件的普通作业仍按原流程建 Pod。配置 `Recover` 后由 Job worker 校验训练组、角色、挂载及有效策略。
2. **故障归属**使用分片事件唤醒相关 Job。worker 重读实际对象，按作业 owner、版本、Pod UID、节点、设备和时间范围核实。故障源不删除 Pod。独立的 Pod 失败策略不依赖 ClusterD 可用。
3. **唯一执行者**在既有 Job 工作队列中先处理活动恢复，再进入普通同步。通过带资源版本的 Job 状态更新提交本次范围和预算。删除使用 UID 前置条件。显式终止和中止仍可打断恢复。
4. **资源调度**按原模板和插件链补建。调度器遵守队列、Gang、亲和性和显式禁调条件。容量不足时正常排队。没有隐式避让、预留检查或无条件抢占。
5. **完成条件**要求成员齐全、身份有效且 Running。局部路径还需完成所需通知。工作负载的日志和检查点用于单独验收续训，控制器不等待业务步数。

### 状态、重复投递与并发

`status.recovery` 仅保存当前动作。共同字段为 `scope`、原 `podGroupUID`。局部动作额外保存目标 `name/uid`，只有允许超时升级时才保存 `startedAt`。已提交的目标集合保持不变。升级以一次状态更新替换当前动作，清理含已补位实例在内的所有旧版本成员。完成后清空活动字段。

厂商通知使用 `JobUID/version/retryCount` 区分动作。昇腾把动作键和原生数据放在同一次 ConfigMap 更新中，重复处理同一动作不再次增加 `RetryTime`。这只约束管理面的写入次数。TaskD 自主触发和文件触发可能重叠。重启后，首次 LIST 也按可信发生时间和当前分配区间判断。汇总 `UpdateTime` 用来排序，静默不会让故障失效。归属不明发 `AttributionPending`，保留独立的 `PodFailed` 策略。

### 首接与扩展

![MindCluster 组件复用与职责替代](./images/job-recovery/01-mindcluster-comparison.svg)

[按 MindCluster 原图编号查看 Volcano 整体架构](./images/job-recovery/06-mindcluster-recovery-architecture.svg) · [核对八项职责和接入边界](./multi-vendor-fault-recovery-mindcluster-26.2.1.md#与原图编号的对应关系)

原生重调度器按故障、上限和拓扑选择删除范围，调度会话按条件写 reset。新方案把这两项移入 Job worker。管理面保留 ClusterD，节点保留 Ascend Device Plugin，训练镜像使用原版 TaskD 和已有 MindIO 能力。本方案不部署 Ascend Operator、NodeD 或 Ascend-for-Volcano。原厂要求先启动 Operator，省去它之后 ClusterD 能否稳定发布设备分片仍需真机验证。缺少 NodeD 后，节点、网络和关联故障的覆盖会收窄。专用拓扑升级和 RankTable 生成不在替换范围内。

新增厂商在二进制中注册作业插件和 [Provider](../../pkg/controllers/job/recovery/provider.go)。可以用 `Validate` 限定范围，`VerifyPod` 和 `CanReplace` 检查身份和角色，`Fault` 与 `VerifyAllocation` 提供设备事实。无需通知时初始化、通知和清理可直接返回。仅用 `PodFailed` 可跳过硬件输入。若有独立故障源，还需增加对应的监听和唤醒逻辑，当前分支只装配了昇腾来源。第二厂商模拟验证了对等副本可替换 0 号，无需昇腾专属协议。

## 备选方案与取舍

| 方案 | 取舍 |
| --- | --- |
| 单列顶层 `recoveryPolicy` 或固定组合动作 | 需要再定义与现有优先级、退出码和延迟的关系。选用动作参数并限制首版只有两种范围 |
| 外部控制器直接删 Pod | 和现有同步、延迟动作争用同一副本，难以保证清理次序。使用已有 Job worker |
| 全量接入原生调度栈 | 能保留专用拓扑和选卡能力，但要求维护专用调度路径。首版选择标准扩展资源和明确的产品限制 |

## 上线、安全与验证

- 新字段随 VCJob 和 CronJob CRD、深拷贝和客户端一起交付。先更新 CRD 与兼容的控制器和准入，再开启两处门控。旧客户端整对象写回可能丢失新字段。回滚前停止新增规则，先让活动作业完成或安全终止。不要让旧控制器接管活动动作。
- 只有受信组件可写故障分片、设备归属注解和 reset。节点失联时按平台隔离流程处置。局部路径依赖作业专属只读目录，不向训练进程发放写集群权限。
- 观察 `RecoveryStarted`、`RecoveryCompleted`、`RecoveryBlocked` 事件和 Job、PodGroup、Pod UID 的变化。局部路径还需核对 reset。单凭 Running 不能判定续训成功。
- [CPU 测试](../development/job-recovery-testing-zh.md)覆盖两种范围、回退、信号先后和资源不足。A3、A5 上需分别证明无 Operator 的 ClusterD 汇总、标准设备映射、文件消费、Agent 重组及有效优化器更新。大规模 API 读取开销、控制器换主和长时故障重放仍待验证。

## 希望社区评审的决策

1. 是否接受用固定 10 秒窗口兼容旧重启规则，以及省略回退条件时仅允许明确失败升级？
2. 能否接受沿用现有重试上限、两步策略为升级预留一次预算的语义？
3. 首版是否维持进程内 Provider 注册，等真实第二厂商接入后再抽取更多公共能力？
