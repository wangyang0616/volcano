# Volcano 抢占能力全景与 Gang 感知驱逐设计

本文面向调度器开发者、插件作者和集群运维人员，先梳理 Volcano 已有的资源抢占与回收场景，再说明 Gang 感知驱逐的实现与兼容性，最后给出面向训练和推理的能力演进项。实现细节以本地提交 `f2b3a585a` 为基线；社区当前状态核对至 2026 年 12 月 4 日的 [`master` 提交 `237ada21`](https://github.com/volcano-sh/volcano/commit/237ada21b528bb8ec952aec9090aa097d731f9dc)。两者存在版本差异时明确标出，不把后续合并的代码写成本地已有能力。

## 第一部分：当前抢占能力、用法与场景价值

### 业务场景与价值

企业的共享算力平台往往同时承载模型训练、模型验证、推理服务和日常实验。关键业务需要及时取得资源，让出资源的业务也有自己的运行依赖和交付目标。一次抢占会影响哪些作业、这些作业还能否继续工作，直接关系到整个平台的有效产出。

**Gang 级抢占的核心业务价值是：选择被抢占任务时考虑其所属作业的 Gang 关系，识别哪些资源可以让出、哪些任务退出会让整组作业停下来，并据此控制业务打断范围。** 普通 Pod 级抢占也可以在确认发起作业满足 Gang 要求后才提交驱逐。这里的能力增量主要体现在被抢占作业的选择与影响判断，而不能仅用“让发起作业成组启动”解释。

#### 核心场景：万卡昇腾 NPU 训练的热备复用与故障快速恢复

在该万卡昇腾 NPU 分布式训练环境中，业务面临较高的设备和节点故障压力，需要随时承接资源故障后的任务快速恢复诉求。为达到 98% 的训练可用度目标，平台预留了约 30% 的热备资源，希望平时由小任务使用，故障时能够按超节点拓扑及时收回。

| 业务约束 | 当前场景的目标或现状 |
| --- | --- |
| 主要负载 | 万卡规模的昇腾 NPU 分布式训练 |
| 训练可用度目标 | 98%，按业务既定统计口径衡量 |
| 热备资源现状 | 预留比例高达约 30%，比例沿用业务现有口径 |
| 热备复用诉求 | 平时承载可中断的小任务，故障时优先用于大规模训练恢复 |
| 资源位置要求 | 替代资源须健康，并满足本次恢复所需的超节点与通信拓扑约束 |
| 被抢占业务的保护诉求 | 借用热备的小任务也可能是分布式作业，归还资源时须判断其 Gang 运行关系，控制整组停训和恢复代价 |

**热备可借用，但借用作业的成员不能被当成彼此独立的资源随意取走。** 小任务规模虽小，也可能依赖多个进程共同工作。若在回收时分别从多个借用作业各取走部分必要成员，这些作业可能同时停止推进，剩余成员仍占用资源却无法继续训练。此时，大训练的恢复需求可能已经满足，整个共享平台却产生了多份停训、重算和重新排队的代价。

例如，两个借用训练各有 4 个必须共同工作的 Worker，本次故障恢复需要收回 4 个 Worker 对应的资源。若分别从两个作业各取走 2 个必要成员，两份训练都会停下来；若拓扑和策略允许从其中一个作业取得所需资源，另一个作业仍可继续。若存在不影响借用作业继续运行的富余成员，应优先考虑这些资源。业务需要按这种作业级影响做取舍，而不只看取回了多少个 Pod。

**Gang 感知的资源归还，应先判断“可以让出什么”，再判断“需要接受哪些作业被打断”。** 平时允许符合中断约定的小任务使用热备；发生故障时，在满足超节点拓扑的候选资源中，评估每个借用作业让出成员后的运行状态。优先取回不破坏相关运行门槛的富余资源；仍不足时，在策略允许范围内评估会导致借用作业失去运行条件的选择，有意识地接受相应业务损失。当前能力提供这种影响分类和选择顺序，尚不保证每次都找到被打断作业最少或重算代价最低的方案。

**超节点拓扑限定可用资源的位置，被抢占作业的 Gang 关系决定归还这些资源的业务代价。** 万卡训练所需的替代资源可能必须位于特定通信域内；同一域内，又可能有多种借用作业可供选择。两种约束需要同时满足，避免为了取得对应位置的资源而忽略借用作业之间的差异。

```mermaid
flowchart LR
    A[训练正常运行] --> B[热备资源承载借用作业]
    C[万卡训练发生资源故障] --> D[确定恢复需求及超节点范围]
    B --> E[按借用作业评估 Gang 影响]
    D --> E
    E --> F[优先取回可让出的富余资源]
    F -->|满足恢复需求| I[归还资源并恢复大训练]
    F -->|不足且策略允许| H[选择需接受停训影响的借用作业]
    H -->|满足恢复需求| I
    I --> J[修复故障并补足热备]
    J --> B
```

这个场景需要同时兑现三项业务收益：**大训练达到 98% 的可用度目标，约 30% 的热备在非故障时段产生有效产出，资源归还时控制借用作业的停训与重算损失。** 因此既要控制小任务退出、替代资源就绪和训练重建的耗时，也要观察被打断的完整作业数、仍能继续运行的借用作业数，以及恢复代价。

故障检测、恢复任务提交、热备使用权益、借用任务退出时限和训练重建仍须由恢复体系共同完成。Gang 感知选择在其中负责评估和组织被抢占资源，98% 可用度是端到端目标；热备借用管理与故障恢复触发的完善项见第三部分。

#### 保护被抢占作业的有效运行

分布式训练的一个必要进程退出，可能让整组训练停下来；协同推理实例失去必要组件，也可能让其他已运行组件无法继续提供完整服务。退出 Pod 的数量与被打断业务的数量并不成正比：少量分散的驱逐，也可能影响多个完整作业。

Gang 级抢占把被抢占作业能否继续运行纳入选择，优先利用其富余资源，并区分需要接受整组运行条件被打破的情况。业务价值是减少未被识别的连带停训，保留更多作业的有效进度，让关键任务优先运行时，平台也能解释和管理其他业务付出的代价。策略允许时仍可打破低优先级 Gang，相关影响需要明确呈现。

#### 关键训练与验证按期交付

在模型发布、业务活动准备或紧急问题修复期间，关键训练和验证任务有明确的完成时间。优先级抢占支持这些任务先获得资源；Gang 感知进一步关注让出资源的其他训练与实验，判断它们能否保留必要成员并继续推进。

业务期望是在保障重点任务交付的同时，减少其他作业被连带打断的数量和已有计算进度的损失。评价效果时，既看关键任务的排队与完成时间，也看为此停止了哪些作业、这些作业恢复需要多长时间。

#### 协同推理服务上线与故障后恢复

新推理实例上线或故障重建需要争取资源，共享池中已有的低优先级推理实例也可能由多个组件共同提供服务。资源让出时，需要判断一个成员退出后，所属实例是否仍具备运行条件，避免把必要组件当作可独立减少的副本。

Gang 感知可用于识别这类被抢占任务的组内依赖，区分可让出的富余成员与可能使整组失去运行条件的成员。严格健康容量、请求时延和流量迁移仍需服务侧机制配合，不能把调度 Gang 门槛直接当作服务可用性保证。

#### 多团队共享算力与资源权益兑现

不同团队的训练高峰往往不在同一时间。允许借用闲置份额、需要时再按约定收回，可以让共享算力服务更多业务。Gang 级回收在份额与授权规则之内，进一步评估被回收作业的运行依赖和中断范围。

借用方让出一部分资源后，如果仍能保留必要成员继续训练，平台就能在兑现出借方资源权益的同时保留这部分产出；若必须打断借用作业，也应将作业级损失纳入决策。跨团队份额回收与被回收作业的 Gang 影响是两项需要共同考虑的条件。

#### 业务收益的观察口径

| 业务目标 | 建议观察的结果 |
| --- | --- |
| 万卡训练可用度达到 98% | 按业务既定口径统计训练可用度，记录每次故障的停训与恢复时间，并检查热备借用是否延长恢复 |
| 约 30% 热备资源得到有效使用 | 热备承载的小任务有效产出，以及取回部分资源后仍能持续运行的借用作业情况 |
| 控制资源归还的作业级影响 | 每次被打破运行条件的 Gang 数、被影响的必要角色或子组、作业恢复时长与重算损失 |
| 故障快恢及时获得替代资源 | 对应超节点内资源获取耗时，并同时记录为此中断了哪些借用作业 |
| 关键训练按期交付 | 关键任务排队时长、按期完成率，以及为其让出资源的其他作业所付出的恢复代价 |
| 控制协同推理实例受损范围 | 被抢占后失去完整运行条件的实例数量，结合服务侧健康与容量指标评估实际影响 |
| 共享资源使用权益兑现 | 团队收回应得份额的耗时，以及借用方继续运行、停训和重新排队的情况 |
| 提高算力的有效产出 | 保持可推进状态的训练或服务产出，识别因必要成员缺失而无法工作的资源占用 |

这些是业务评估口径，需要结合平台任务记录和训练、推理服务指标采集；后文的调度器事务指标只反映其中部分过程。

### 名词解释

以下术语按本文代码基线解释。尤其要区分调度器的“就绪、预选、提交”和 Pod 已实际运行、服务已健康、资源已释放这几种不同结果。

#### 工作负载与参与方

| 名词 | 含义与边界 |
| --- | --- |
| Job／`JobInfo` | 调度器组织一组相关 Pod 的作业对象。本文的 Job 通常指 Volcano 调度器中的作业，不专指 Kubernetes 原生 `batch/v1 Job`。 |
| Task／`TaskInfo` | 调度器中的单个任务实例，通常对应一个 Pod。“逐任务抢占”指逐 Pod 选择和试放；Volcano Job 的 `spec.tasks[]` 则是任务模板或角色，一个模板可产生多个 Pod。 |
| Role／任务角色 | 同一 Job 中一类任务的身份，例如 PS、Worker。角色可有独立的最小成员数，Job 总 Pod 数达标不代表所有角色都达标。 |
| PodGroup | 声明一组 Pod 的调度关系和 Gang 门槛。Volcano PodGroup 属于 `scheduling.volcano.sh`；横向对比中的 Kubernetes 原生 PodGroup 属于 `scheduling.k8s.io`，两者是不同 API。 |
| Gang／Gang 门槛 | 一组任务须满足最低成员数或分组条件才具备运行条件。本文涉及 Job 总门槛、角色门槛和就绪子组数量门槛；具体检查哪些条件由接口及插件实现决定。 |
| `minAvailable`／`minMember` | 最低成员数。Volcano Job 的用户字段是 `spec.minAvailable`，对应 PodGroup 的 `spec.minMember`，调度器中主要保存为 `JobInfo.MinAvailable`。它是调度门槛，不直接表示在线服务的健康副本或容量目标。 |
| SubJob／子组 | 调度器内部划分的任务集合，用于子组门槛、拓扑放置和预选提示。它不等同于一个独立提交的 Job；本文基线按平铺 SubJob 工作表处理。 |
| Preemptor／Reclaimer／发起者 | 正在申请通过抢占或回收获得资源的 Pod 或 Job。旧动作逐 Pod 搜索；Gang 动作以 Job 的目标任务集合发起计划。 |
| Victim／受害者 | 被考虑驱逐以释放资源的 Pod，或这些 Pod 所属的 Job。候选受害者经过过滤与试算后才可能成为最终受害者。 |
| Preemption／抢占 | 本文主要指同 Queue 的优先级资源竞争，由 `preempt` 或 `gangpreempt` 处理；旧 `preempt` 还支持同 Job 内任务竞争。 |
| Reclaim／回收 | 本文指跨 Queue 的份额借还，由 `reclaim` 或 `gangreclaim` 处理。回收资格由队列与插件规则决定，不天然要求受害 Job 优先级更低。 |
| 热备资源／热备复用 | 为训练故障恢复预留的健康替代资源。复用指正常时允许可中断小任务借用，恢复需求到来时优先归还；借用本身须有准入、拓扑和退出时效约定，不等同于调度器的提名提示。 |
| 故障快恢 | 从识别资源故障、确定恢复需求、取得替代资源，到训练任务重建并恢复推进的过程。Gang 抢占主要参与其中的恢复资源获取阶段。 |

Job、任务状态与子组结构见 [`job_info.go`](../../pkg/scheduler/api/job_info.go) 和 [`sub_job_info.go`](../../pkg/scheduler/api/sub_job_info.go)。

#### Bundle 与 Gang 影响

| 名词 | 含义与边界 |
| --- | --- |
| Bundle／受害任务包 | Gang 动作按“受害 Job + 当前候选拓扑域”组织的候选 Pod 集合，是驱逐选择与排序单位。当前一次划分对每个受害 Job 最多生成一个 Safe 包和一个 Whole 包；包只包含通过初筛的域内候选任务。 |
| Safe Bundle／Safe 包／`BundleSafe` | 按当前划分规则，可以从受害 Job 的余量中依次选出的任务集合。对原本满足相关门槛的 Job，选择这些任务后仍可保持划分代码所检查的 Job、角色和子组条件。Safe 不表示零业务影响：吞吐仍可能下降；当 Job 总就绪任务数已经低于 `MinAvailable` 时，当前实现会直接把本域候选任务全部归为 Safe。 |
| Whole Bundle／Whole 包／`BundleWhole` | 同一次有序划分中，不能继续归入 Safe 的剩余候选任务集合。选择它可能使受害 Job 失去 Gang 就绪条件，因此按更大的影响代价处理。Whole **不表示受害 Job 在全集群的所有 Pod**，也不保证被驱逐 Job 会整体退出。 |
| Surplus／余量 | 在某个门槛以上可进一步减少的数量。例如 Job 余量为 `ReadyTaskNum - MinAvailable`，角色有各自任务余量，子组组别有完整就绪子组数量的余量。Safe 划分会逐任务消耗这些余量。 |
| `LocalRes`／域内资源收益 | 包中候选任务的资源请求之和，表示驱逐这个包在当前域内可释放的资源量；不是目标任务最终一定可使用的资源。 |
| `GlobalRes`／全局影响代价 | 用于包排序的资源代价估计。当前 Safe 包记为零资源，Whole 包使用受害 Job 全部任务的资源请求之和；它不是本次实际驱逐资源量，也不是训练检查点或推理服务损失的度量。 |
| ROI／资源收益比 | 根据目标需求各资源维度归一化后的 `LocalRes` 收益与 `GlobalRes` 代价之比。Safe 的代价为零时记为正无穷；实际排序还先比较包类型和 Job／Queue 顺序，ROI 不独立决定最终受害者。 |
| `allowWholeBundle` | 两个 Gang 动作的配置项，决定能否继续选择 Whole 包，默认 `true`。设为 `false` 后仅选择当前规则判为 Safe 的包，尚不等价于严格的业务健康下限保护。 |

例如，受害 Job 有 4 个同角色、同规格的就绪 Pod，`minAvailable=2`，没有额外角色或子组门槛，且这 4 个 Pod 都是当前域的合格候选者。划分会按任务优先级和稳定键把前 2 个放入 Safe，余下 2 个放入 Whole。动作先考虑 Safe；若仍不足且允许 Whole，则继续考虑 Whole。包的划分依赖候选集合和顺序，不是为某些 Pod 永久打上“安全”或“核心”标记。详见 [`bundle.go`](../../pkg/scheduler/actions/utils/bundle.go)。

#### 调度状态、拓扑与策略接口

| 名词 | 含义与边界 |
| --- | --- |
| Session／调度会话 | 一轮 action 执行所使用的 Job、Queue、Node 和插件状态视图。试算可临时改变会话内状态；这不代表外部 Pod 已改变。 |
| Statement／操作记录 | 在会话中记录驱逐、分配、Pipeline 等操作，并支持撤销与提交。`Statement.Evict` 先修改会话记账，`Commit` 才执行相应外部操作；它不是 Kubernetes API 的原子事务。 |
| Commit／Discard | 分别表示提交已记录的操作、撤销会话内试算操作。Commit 成功走完本地流程，不等于受害 Pod 已退出或目标 Gang 已实际运行。 |
| Ready／`ReadyTaskNum` | 调度器的就绪计数。当前计入 Bound、Binding、Running、Allocated、Succeeded 等状态，不能直接等同于 Pod 的 `Ready=True` 或推理服务健康。 |
| Pipeline／Pipelined | 在会话中把目标任务安排到某个节点的未来资源上，通常等待已有任务释放资源。`Pipelined` 是调度器内部状态，不是 Kubernetes Pod Phase，也不表示已绑定或运行。 |
| `JobReady`／`JobPipelined` | 插件框架对 Job 当前就绪、或计入计划任务后是否满足条件的判断接口。`gang` 插件会检查 Job、角色及子组条件；旧动作跨 Job 路径与 Gang 动作使用 `JobPipelined` 决定是否提交。 |
| `JobStarving` | 判断 Job 是否还需要通过动作争取资源的接口。典型 `gang` 配置按当前就绪与 Pipelined 任务之和是否低于 `MinAvailable` 判断，不等于“只要有 Pending Pod 就触发”。 |
| Releasing／`FutureIdle` | Releasing 是会话中已计划释放的任务／资源状态；`FutureIdle = Idle + Releasing - Pipelined` 表示扣除已有计划后预计可用的资源，尚未实际释放的资源也可能计入。 |
| HyperNode／拓扑域 Domain | HyperNode 用树形结构表示一组具有拓扑关系的节点，可对应机架、交换机或更高层域。本文的候选域是一次 Gang 试放允许搜索的节点集合。 |
| 超节点 | 本业务场景中具有特定高速互联关系的一组计算资源。平台须将其通信边界表达为调度可识别的拓扑；HyperNode 是表达此类关系的抽象，不是固定等同于某一种硬件超节点。 |
| Gradient／候选域梯度 | 插件返回的分层候选 HyperNode 列表。调度器按梯度和顺序尝试候选域；它是搜索顺序与边界，不表示已预留这些域的资源。 |
| Nomination／提名或预选 | 成功试算后保留的落位提示。`NominatedNodeName` 指具体节点；`NominatedHyperNode` 指子组域提示，当前保存在调度器内存缓存中。后续分配还须复核约束，提名不等同于强资源预留或绑定。 |
| Predicate／Filter | 检查目标任务能否放到某个节点的约束判断，例如资源、亲和性和设备条件。`PrePredicate` 准备状态；普通 Predicate 与专用 `SimulatePredicateFn` 的覆盖范围须分别核对。 |
| Dry Run／试算；Reprieve／回加保留 | 试算是在会话或副本中验证一个计划；回加是在移除候选受害者后逐个恢复它们，保留不会妨碍目标落位的任务，以缩小最终受害集合。 |
| CycleState／周期状态 | 插件为本次目标任务保存的调度计算状态。并行节点试算复制它，模拟增删 Pod 时也须维护其中依赖的计数，不能只改节点资源。 |
| Tier／插件层 | 调度配置中组织插件回调的层级。受害者回调通常在同层求交并按层回退，具体语义见实现；它不是集群机架等网络拓扑层级。 |
| `UnifiedEvictableFn` | Gang 路径统一过滤候选受害任务的接口，通过上下文区分抢占和回收。只实现旧 `PreemptableFn`／`ReclaimableFn` 的插件不会自动参与此接口。 |
| `Overused`／`Preemptive`／`Reclaimable` | 分别判断发起 Queue 是否已超用、是否有发起回收资格，以及受害 Queue／候选任务能否被回收。三者处于不同检查位置，任一许可都不能代替全部条件。 |
| Deserved／Guarantee | 队列份额规则中的应得资源与保障资源。它们由队列配置和所选插件解释，用于判断借用、回收及保护边界，不是 Job 优先级。 |
| PDB／PodDisruptionBudget | Kubernetes 中声明一组 Pod 可接受中断预算的对象。本文关注它如何参与受害者过滤、回加和排序；是否生效取决于版本、路径及插件组合，不能等同于严格服务可用性承诺。 |

上述状态和接口分别见 [`Statement`](../../pkg/scheduler/framework/statement.go)、[`JobInfo`](../../pkg/scheduler/api/job_info.go)、[`NodeInfo`](../../pkg/scheduler/api/node_info.go)与[会话插件调用](../../pkg/scheduler/framework/session_plugins.go)。第三部分提出的 `SurplusOnly`、`victimImpact` 等是待设计的策略名称，含义以相应建议方案为准，不属于本基线已实现的 API。

### 1. 统计口径与总体关系

Volcano 的 `actions` 定义每个调度会话按顺序执行的步骤，`tiers` 为这些步骤提供排序、准入、受害者过滤和落位校验。按“**为待调度任务争取资源**”统计，当前有 `preempt`、`reclaim`、`gangpreempt`、`gangreclaim` **4 个 action、5 个基本场景**：旧 `preempt` 同时覆盖同队列不同 Job 和同 Job 内任务抢占。拓扑开关、PriorityClass 和插件改变已有路径的准入或算法，不增加 action 数量。动作注册见 [`actions/factory.go`](../../pkg/scheduler/actions/factory.go)；社区当前注册表见[上游源码](https://github.com/volcano-sh/volcano/blob/237ada21b528bb8ec952aec9090aa097d731f9dc/pkg/scheduler/actions/factory.go)。

| 编号 | 场景 | Action 与决策单位 | 主要触发与受害范围 | 场景价值 |
| --- | --- | --- | --- | --- |
| 1 | 同队列不同 Job 的优先级抢占 | `preempt`；逐个 Pending Pod、逐节点尝试 | 同 Queue 的其他 Job；`priority` 插件通常要求受害 Job 严格低优先级 | 让紧急验证、关键计算等任务优先推进，减少重要业务排队 |
| 2 | 同一 Job 内任务抢占 | `preempt`；逐个 Pending Pod | 同 Job 的其他任务；`priority` 插件比较任务优先级 | 让同一作业中更重要的任务先获得资源，支持业务自身的执行优先顺序 |
| 3 | 跨队列份额回收 | `reclaim`；逐个 Pending Pod、逐节点尝试 | 发起 Queue 未超用且允许发起回收；其他可回收 Queue 中的运行 Pod | 让空闲算力可以出借，团队需要时又能收回，兼顾共享效率与资源权益 |
| 4 | 同队列 Gang 抢占 | `gangpreempt`；目标 Job、受害 Job 包和拓扑域 | 同 Queue、严格低优先级的其他 Job | 选择让出资源的作业时识别其 Gang 依赖，优先保留其继续运行的条件，控制关键任务插队造成的停训范围 |
| 5 | 跨队列 Gang 回收 | `gangreclaim`；目标 Job、受害 Job 包和拓扑域 | 其他可回收 Queue；按队列份额许可，不要求受害 Job 优先级更低 | 收回资源份额时同时评估借用作业的 Gang 影响，控制借用方的停训、重算和重新排队代价 |

`preempt` 与 `gangpreempt` 解决同 Queue 的优先级竞争；`reclaim` 与 `gangreclaim` 解决跨 Queue 的份额借还。这两条轴分别是**资源关系**和**决策粒度**。回收不是 Kubernetes 原生的同名能力，也不能简单解释成“高优先级 Pod 驱逐低优先级 Pod”。[社区 Actions 说明](https://volcano.sh/docs/scheduler/actions/)

### 2. 四个资源竞争 action 的行为边界

**`preempt`：**从 `JobStarving` 的 Job 中取 Pending 任务，在同队列其他 Job 或同 Job 内寻找可抢占任务。发起 Pod 的 `preemptionPolicy=Never` 会拒绝这次抢占；受害者还要满足 `Preemptable`、状态、插件 `PreemptableFn` 与节点落位条件。其默认路径逐节点累加受害任务，直到目标 Pod 可放置；`enableTopologyAwarePreemption=true` 切换为移除、回加受害任务并重跑模拟 Predicate 的路径。该开关主要处理节点级约束变化；含 `networkTopology` 的发起 Job 目前仍被旧 `preempt` 跳过。见 [`preempt.go`](../../pkg/scheduler/actions/preempt/preempt.go)。

**`reclaim`：**发起 Queue 不得 `Overused`，待处理 Pod 须通过 `Preemptive`，受害 Queue 须 `Reclaimable`。动作从其他 Queue 的 Running、可抢占任务中取候选者，再用 `ReclaimableFn` 结合份额规则过滤，并验证目标 Pod 可放置；发起 Pod 的 `preemptionPolicy=Never` 同样阻止回收。优先级不是该动作的固定受害者硬门槛。见 [`reclaim.go`](../../pkg/scheduler/actions/reclaim/reclaim.go)。

**`gangpreempt`：**以 Job 为发起单位，在候选 HyperNode 域内寻找同 Queue、低优先级其他 Job 的受害任务，先尝试当前规则归为 Safe 的包，必要时尝试 Whole 包。对于已就绪的受害 Job，Safe 包尽量保持其 Gang 门槛；已低于门槛的 Job 存在特殊划分规则，见第二部分。动作把资源总量、子组门槛、节点 Predicate 和目标 Job 的 `JobPipelined` 结果放入一次模拟。当前没有显式检查发起 Pod 的 `preemptionPolicy=Never`，也不处理同 Job 内任务抢占。见 [`gangpreempt.go`](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)。

**`gangreclaim`：**采用相同的包、域搜索和模拟机制，但发起者和受害者位于不同 Queue。发起 Queue 须未超用并通过 `Preemptive`，受害 Queue 须可回收；已接入 `UnifiedEvictableFn` 的份额插件进一步判断受害任务。当前不要求受害 Job 优先级更低，也没有显式检查发起 Pod 的 `preemptionPolicy=Never`。见 [`gangreclaim.go`](../../pkg/scheduler/actions/gangreclaim/gangreclaim.go)。

### 3. 配合抢占的插件与接口

旧 `preempt` 调用 `PreemptableFn`，旧 `reclaim` 调用 `ReclaimableFn`；两个 Gang 动作调用 `UnifiedEvictableFn`。插件还可通过 `JobStarvingFn`、`JobPipelinedFn`、`OverusedFn`、`PreemptiveFn`、`QueueOrderFn`、`JobOrderFn`、Predicate 和拓扑梯度影响决策。启用插件本身不等于它的每个受害者接口都覆盖所有 action。[接口调用](../../pkg/scheduler/framework/session_plugins.go)

| 插件或配置 | 提供的关键能力 | 旧动作 | Gang 动作及注意事项 |
| --- | --- | --- | --- |
| `priority` | Job／任务顺序、同队列优先级过滤、`JobStarving` | `preempt` 的跨 Job 和 Job 内优先级比较 | `gangpreempt` 要求严格低优先级；`gangreclaim` 不以优先级过滤受害 Job |
| `gang` | Job／子组就绪与 Pipeline 门槛、受害 Gang 保护 | `PreemptableFn`、`ReclaimableFn` 通常仅放行 `minAvailable` 以上的任务 | Unified 回调放行候选者，由 Safe／Whole 包划分受害影响 |
| `conformance` | 排除系统关键 Pod 与 `kube-system` Pod | 两种旧受害者回调 | 已注册 Unified 回调；仍受 tier 组合语义影响 |
| `pdb` | 按 PDB 状态过滤受害 Pod | 本地基线与社区当前均覆盖旧动作 | 本地基线未注册 Unified 回调；社区当前 `master` 已通过 [#6303](https://github.com/volcano-sh/volcano/pull/6303) 增加，部署时按版本核对 |
| `proportion` | Queue 权重、`Overused`、`Preemptive`、旧回收过滤 | 支持 `reclaim` 的份额回收 | 可影响 `gangreclaim` 发起 Queue 准入，但没有 Unified 受害者份额过滤 |
| `capacity` | Queue `deserved`、`guarantee`、层级份额与受害 Queue 排序 | 支持 `reclaim` | Unified 回调过滤 `gangreclaim` 受害者；对 `gangpreempt` 不做份额过滤 |
| `drf` | Dominant Resource Fairness 排序与旧受害者判断 | `PreemptableFn`；层级模式下的 `ReclaimableFn` | 可通过排序回调影响 Job 顺序，没有 Unified 受害者回调 |
| `cdp` | 新启动任务的冷却期保护 | 旧 `PreemptableFn`、`ReclaimableFn` | 无 Unified 回调，冷却保护不会自动迁移到 Gang 受害者选择 |
| `extender` | 交由外部服务判断受害者及部分队列条件 | 旧受害者回调 | 无 Unified 受害者回调；队列侧条件可能仍影响 `gangreclaim` |
| `predicates`、`nodeorder`、设备插件 | 腾资源后的节点可行性与排序 | 决定目标 Pod 能否实际落位 | 参与域内模拟，但本身不发起驱逐 |
| `network-topology-aware`、`group-topology-affinity` | Job／子组的 HyperNode 梯度 | 旧 `preempt` 不因此支持声明 `networkTopology` 的 Job | 为 Gang 动作提供合法的候选域及子组约束 |

`capacity` 与 `proportion` 是替代性的 Queue 份额方案，[社区指南](https://volcano.sh/docs/userguide/user_guide_how_to_use_capacity_plugin/)明确要求不要同时使用。`enablePreemptable`、`enableReclaimable` 是旧接口的启用开关；当前 `UnifiedEvictable` 没有对应的同名开关，不能仅凭旧开关推断 Gang 路径的插件保护。[插件配置结构](../../pkg/scheduler/conf/scheduler_conf.go)、[Unified 调用](../../pkg/scheduler/framework/session_plugins.go)

### 4. 配置方法与工作负载入口

抢占 action 通过调度器 ConfigMap 的 `actions` 显式启用，并按配置顺序执行。社区 Helm 默认值只有 `enqueue, allocate, backfill`，不主动运行四个资源争用动作。[默认配置](https://github.com/volcano-sh/volcano/blob/237ada21b528bb8ec952aec9090aa097d731f9dc/installer/helm/chart/volcano/config/volcano-scheduler.conf)

旧动作的典型配置轮廓如下；`capacity` 可按队列方案替换为 `proportion`，两者不同时启用：

```yaml
actions: "enqueue, allocate, backfill, reclaim, preempt"
tiers:
- plugins:
  - name: priority
  - name: gang
    enablePreemptable: true
    enableReclaimable: true
  - name: conformance
  - name: pdb
- plugins:
  - name: predicates
  - name: capacity
  - name: nodeorder
  - name: binpack
```

Gang 动作的典型配置轮廓如下。这里的 `pdb` Unified 回调要求包含社区修复 #6303 的版本；本地基线不能据此宣称 Gang 路径已受 PDB 插件保护。

```yaml
actions: "enqueue, allocate, backfill, gangreclaim, gangpreempt"
tiers:
- plugins:
  - name: priority
  - name: gang
  - name: conformance
  - name: pdb
- plugins:
  - name: predicates
  - name: capacity
  - name: network-topology-aware
  - name: group-topology-affinity
  - name: nodeorder
  - name: binpack
configurations:
- name: gangpreempt
  arguments:
    maxDomains: 8
    allowWholeBundle: true
- name: gangreclaim
  arguments:
    maxDomains: 8
    allowWholeBundle: true
```

工作负载侧需要分别声明“**能否发起**”与“**能否成为受害者**”：PriorityClass／Pod 的 `preemptionPolicy=Never` 限制发起抢占；Pod 或 PodGroup 的 `volcano.sh/preemptable=false` 限制被选为受害者；PodGroup 的 `minMember` 和子组门槛决定 Gang 就绪语义；Queue 的 `reclaimable=false` 阻止其任务成为跨队列回收对象。Pod 的可抢占标记缺省为允许，Queue 的 `reclaimable` 缺省也为允许；对需要保护的对象应显式设置。[Pod 标记解析](../../pkg/scheduler/api/pod_info.go)、[Queue 标记解析](../../pkg/scheduler/api/queue_info.go)

下面的最小例子声明一个需要两个 Worker 协同启动的 Volcano Job。Scheduler ConfigMap 须选择前述一种动作链；若要触发 `gangpreempt`，同 Queue 还须有较低优先级且可驱逐的受害 Job；若要触发 `gangreclaim`，还须有其他可回收 Queue 及相应份额条件。单独提交这些对象不会保证发生驱逐。

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: Queue
metadata:
  name: training
spec:
  reclaimable: true
---
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: training-high
value: 1000
preemptionPolicy: PreemptLowerPriority
---
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: training-gang
  annotations:
    volcano.sh/preemptable: "true"
spec:
  schedulerName: volcano
  queue: training
  priorityClassName: training-high
  minAvailable: 2
  tasks:
  - name: worker
    replicas: 2
    template:
      spec:
        containers:
        - name: worker
          image: busybox
          command: ["sh", "-c", "sleep 3600"]
          resources:
            requests:
              cpu: "1"
              memory: 1Gi
```

Job 的 `priorityClassName` 决定默认优先级；任务模板可以指定自己的 PriorityClass，以支持同 Job 内不同任务的优先级。Job 的 `minAvailable` 会被控制器写入 PodGroup 的 `minMember`，Job 注解也会传入关联 PodGroup。跨 Queue 回收是否成立仍取决于选用的 `capacity` 或 `proportion` 份额配置，不能仅靠 `reclaimable: true`。[Job 优先级示例](../user-guide/how_to_configure_priorityclass_for_job.md)、[PodGroup 创建逻辑](../../pkg/controllers/job/job_controller_actions.go)

| 业务场景 | 优先考虑的路径 | 业务诉求与使用价值 |
| --- | --- | --- |
| 万卡昇腾 NPU 训练故障快恢，取回被小任务借用的热备 | 同 Queue 采用 `gangpreempt`；跨 Queue 按授权与份额规则采用 `gangreclaim` | 在合法超节点范围内评估借用作业的 Gang 影响，优先取富余，控制归还热备造成的整组停训与重算代价 |
| 资源让出方均为可独立中断的任务 | `preempt`／`reclaim` | 通过任务级优先级或份额规则争取资源；发起方的 Gang 提交条件仍可由插件检查 |
| 资源让出方包含分布式训练或协同推理组 | `gangpreempt`／`gangreclaim` | 区分让出富余成员与打破整组运行条件的影响，即使发起方只需一个 Pod，也需关注受害侧依赖 |
| 团队内部的紧急验证或重点训练 | `preempt` 或 `gangpreempt` | 保障关键任务优先级；若需要识别被抢占作业的 Gang 影响，采用 Gang 感知选择 |
| 团队收回借出的共享算力 | `reclaim` 或 `gangreclaim` | 兑现份额权益；若借用方有 Gang 依赖，回收时同时管理其作业级中断影响 |

Gang 路径使用 HyperNode 梯度，`maxDomains` 默认 8，`allowWholeBundle` 默认 `true`。NodeShard 的 `hard`／`soft` 模式影响可选节点或优先顺序，不构成独立抢占 action。旧 `preempt` 内部的拓扑抢占开关还会改变试算状态、受害者裁剪和节点选择算法，下面单独展开。见[域选择工具](../../pkg/scheduler/actions/utils/util.go)与[节点分片候选排序](../../pkg/scheduler/util/predicate_helper.go)。

### 5. `enableTopologyAwarePreemption` 的两条实现路径

这个开关在 `preempt.preempt()` 内选择 `normalPreempt` 或 `topologyAwarePreempt`，影响旧动作的跨 Job 与同 Job 内抢占；`reclaim` 和两个 Gang 动作不读取它。开启后仍使用单个目标 Pod 和单节点受害者集合，只是搜索、模拟和排序机制发生变化。`Execute()` 中对 `ContainsNetworkTopology()` 的跳过早于该分支，所以开关不能使旧动作支持声明了 `networkTopology` 的 Job。[`preempt.go`](../../pkg/scheduler/actions/preempt/preempt.go)

#### 5.1 两条路径的共同前置与提交条件

两条路径都先检查发起 Pod 的 `preemptionPolicy`，运行 `PrePredicateFn` 初始化状态，再检查已有提名节点上是否仍有因抢占而退出的低优先级 Pod。之后排除 `UnschedulableAndUnresolvable` 等不可通过驱逐解决的节点，结合 `PredicateForPreemptAction` 和 NodeShard 获得候选节点。受害者初筛、`PreemptableFn` 以及 Job／任务顺序仍由相同的动作与插件规则提供，开启开关不会绕过这些条件。

选定单 Pod 的计划后，两条路径都把操作合并到外层 `Statement`。跨 Job 路径仍须发起 Job 通过 `JobPipelined` 才 `Commit`，失败则 `Discard`；同 Job 内路径仍在目标任务成功 Pipeline 后提交。`enableTopologyAwarePreemption` 不改变这个提交协议，也不把会话内 `Evict` 变成即时 API 驱逐。

#### 5.2 关闭时的顺序试算

`normalPreempt` 先调用 `PrioritizeNodes`，用普通节点打分插件确定节点访问顺序；随后逐节点尝试：

1. 从节点收集受害候选 Pod，调用 `PreemptableFn`，并建立受害者优先队列。
2. 建立该节点的临时 `Statement`；先判断 Queue `Allocatable`、节点 `FutureIdle` 和普通 `PredicateFn` 是否已经允许目标 Pod 落位。
3. 若不可放置，按受害者顺序逐个调用 `Statement.Evict`。这会把会话中的任务改为 `Releasing`，更新节点资源与插件事件记账；每次操作后重新判断目标 Pod 是否可放置。
4. 第一个成功节点完成 `Pipeline` 后，节点操作合并到外层；失败节点的临时操作撤销，然后访问下一节点。

这条路径也有模拟、Predicate 和回滚。其特征是**先按普通节点得分决定访问顺序，再取第一个可行节点，受害者选择只有向前累加**；成功后不回加前面已选 Pod，也不把多个成功节点放在一起比较受害者代价。若已选集合为 A、B，B 单独就能满足需求，顺序累加仍可能保留 A、B 两者。

#### 5.3 开启时的并行试算与回加

`topologyAwarePreempt` 通过 `findCandidates`、`DryRunPreemption` 和 `SelectVictimsOnNode` 生成多个节点方案：

1. 随机确定候选节点的起始偏移；对每个被访问节点复制 `NodeInfo` 和目标任务的 `CycleState`，并行评估不同节点。
2. 在节点副本中通过相同的受害者回调和顺序逐个移除候选 Pod。每次移除先执行 `SimulateRemoveTaskFn`，再修改节点副本；用 `SimulateAllocatableFn`、`FutureIdle` 与 `SimulatePredicateFn` 判断是否已可放置，成功则停止继续移除。
3. 将已移除任务按原受害队列的逆序逐个回加（reprieve）。每次执行 `SimulateAddTaskFn`、恢复节点任务并重新校验；若仍可放置，保留该 Pod，若不可放置则再次移除，并保留为最终受害者。
4. 返回该节点的最终受害集合；积累足够成功节点后停止搜索，再通过 `SelectCandidate` 比较成功方案。
5. 只把获选节点的最终受害者写入真实会话的临时 `Statement`，并 Pipeline 目标任务，然后合并到外层提交协议。

这里的回加是在副本中恢复原受害任务，并非允许它重新选择节点。节点设备账本也须随任务移除和回加保持一致，否则可能把设备重新布局后的“可放置”误认为无需驱逐。当前 `predicates` 插件在模拟增删中显式维护 `InterPodAffinity` 状态，在模拟 Predicate 中检查 Pod 亲和性和请求的设备可用性；`capacity`、`proportion` 另提供 Queue 模拟回调。**该模拟接口的覆盖范围并不等于普通 `PredicateFn` 的全部插件**：例如不能仅凭开关已开启，就宣称 `PodTopologySpread` 等所有插件状态已在每次模拟增删后同步更新。扩展插件必须审计其模拟回调、状态复制和资源记账。[Predicate 模拟实现](../../pkg/scheduler/plugins/predicates/predicates.go)、[NodeInfo 复制](../../pkg/scheduler/api/node_info.go)、[模拟回调调度](../../pkg/scheduler/framework/session_plugins.go)

`SelectCandidate` 当前依次偏好：受害 Pod 的最高优先级较低、优先级总和较低、受害 Pod 数较少，以及最高优先级受害者运行时间的时间比较。它采用受害者代价，不再沿用 `normalPreempt` 的普通节点打分顺序。排序注释提到 PDB，但实际默认评分列表没有 PDB 违反数，`SelectVictimsOnNode` 中仍有 PDB TODO；已配置的 `pdb` 插件过滤与 kube-scheduler 内建的 PDB 回加和候选评分是不同机制。

两条路径的直接区别如下：

| 维度 | `false`：`normalPreempt` | `true`：`topologyAwarePreempt` |
| --- | --- | --- |
| 节点选择目标 | 普通节点评分后的第一个可行节点 | 成功候选中的受害者代价较低节点 |
| 节点评估 | 按评分顺序串行尝试 | 多节点并行试算，受成功候选目标数限制 |
| 试算状态 | 会话 `Statement`、`Releasing` 状态、事件记账与撤销 | 节点和 CycleState 副本，专用模拟增删与 Predicate 接口 |
| 受害者选择 | 顺序累加到目标 Pod 可放置 | 顺序移除后逆序回加，裁剪可保留的 Pod |
| Predicate | 每次试算调用普通 `PredicateFn` | 每次副本变化调用已注册的 `SimulatePredicateFn` |
| 是否全局最优 | 否，取首个成功节点 | 否，候选搜索有界，节点内回加为贪心算法 |
| 是否改为 Gang 决策 | 仍是单 Pod，外层保留 Job Pipeline 提交条件 | 同左；不会引入 Safe／Whole 包或 HyperNode 域联合计划 |

例如一个节点无空闲资源，A 请求 2 CPU、B 请求 6 CPU，目标 Pod 需要 6 CPU，受害顺序是 A、B。普通路径移除 A 后仍不足，再移除 B，可能提交两个受害者；开启路径在回加 B 时失败，但回加 A 后目标仍可获得 6 CPU，最终只保留 B 为受害者。又如两个节点都可行，普通路径可能选得分更高但要驱逐优先级 90 Pod 的节点；开启路径可能选另一个只需驱逐优先级 10 Pod 的节点。例子只展示算法差异，实际还须通过 Queue、Predicate 和所有保护规则。

#### 5.4 配置与搜索成本

下面是加在旧 `preempt` 动作链配置中的 `configurations` 部分：

```yaml
configurations:
- name: preempt
  arguments:
    enableTopologyAwarePreemption: true
    topologyAwarePreemptWorkerNum: 16
    minCandidateNodesPercentage: 10
    minCandidateNodesAbsolute: 1
    maxCandidateNodesAbsolute: 100
    predicateErrorCacheEnable: true
```

`enableTopologyAwarePreemption` 默认 `false`，其余示例数值为当前默认值。开启时，给定本轮候选节点数 N，成功候选目标数按 `min(N, maxCandidateNodesAbsolute, max(floor(N × percentage / 100), minCandidateNodesAbsolute))` 计算。它限制的是**成功方案的收集数**，不是“最多访问多少节点”；大量节点不可行时仍可能遍历全部候选节点。复制状态、执行增删回调、回加校验都会增加计算成本，因此应同时观察搜索耗时、候选成功率和最终受害 Pod 数。开启开关无需增加新 action，两个 Gang 动作也不受上述参数控制。

### 6. 与 kube-scheduler 抢占机制的横向对比

#### 6.1 比较基线

Volcano 实现仍以本地 `f2b3a585a` 为准；默认单 Pod 路径的算法比较固定为 **Kubernetes v1.36.1**，与仓库 [`go.mod`](../../go.mod) 的依赖版本一致。原生 PodGroup 抢占单独对照 **v1.36.1 与 v1.37.0**，说明特性门控、API、算法和拓扑支持的版本差异；下文默认单 Pod 对照表不混入显式开启的组级能力。

#### 6.2 kube-scheduler 默认单 Pod 抢占流程

`DefaultPreemption` 是默认注册的 `PostFilter` 插件。常规调度未找到可行节点后，它按当前 Pod 发起一次抢占评估，而非 Volcano 的周期性 action 链。[默认插件配置](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/apis/config/v1/default_plugins.go)、[DefaultPreemption 实现](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

1. **发起资格与候选节点。** 检查 `preemptionPolicy=Never` 和已有提名节点上的抢占退出状态；只对状态为 `Unschedulable`、可能被驱逐解决的节点评估，跳过无法通过驱逐解决的节点。
2. **节点内完整移除试算。** 在节点快照和 CycleState 副本中，先移除该节点所有满足资格的低优先级 Pod，并调用框架的 `PreFilterExtensions.RemovePod`。移除后仍不能通过 `RunFilterPluginsWithNominatedPods`，该节点即被排除。它与 Volcano 开启路径“逐个移除、可行后提前停止”的策略不同。
3. **按 PDB 与重要程度回加。** 对可能受害 Pod 分为会违反和不会违反 PDB 的两组，先回加受 PDB 影响的任务；各组内优先回加重要任务。每次恢复都会运行 `PreFilterExtensions.AddPod` 和 Filter，保留无法回加的 Pod 为受害者，并计入 PDB 违反数。
4. **并行搜索与方案比较。** 随机起点、并行评估节点；优先收集不违反 PDB 的方案。依次比较 PDB 违反数、最高受害优先级、受害优先级总和、受害 Pod 数和运行时间。结果是有界搜索中的优选，不保证全局最少驱逐。
5. **执行与重试调度。** 选定方案后，执行器对运行 Pod 设置抢占中断条件并请求删除，对框架内 Waiting／PreBind Pod 可取消等待或绑定。单 Pod 路径返回获选节点的提名结果，后续等待资源释放并再次调度绑定；该路径没有 Volcano 的发起 Job `JobPipelined` 提交门槛，也不保证被提名 Pod 最终一定运行在该节点。[评估器与候选排序](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/preemption.go)、[执行器](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/executor.go)

v1.36.1 的 `DefaultPreemption` 默认参数为 `minCandidateNodesPercentage=10`、`minCandidateNodesAbsolute=100`，没有 Volcano 上述 `maxCandidateNodesAbsolute=100` 的同名上限。`SchedulerAsyncPreemption` 为默认开启的 Beta：异步执行 API 操作时会记录正在抢占的发起者，并通过 `PreEnqueue` 防止其在执行阶段重复进入调度队列；异步执行和候选节点并行试算是两个阶段，不能混称为一种并行能力。[参数默认值](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/apis/config/v1/defaults.go)、[特性默认值](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/features/kube_features.go)

PDB 在默认抢占中为尽力遵守：没有合法的无违反方案时仍可能驱逐，执行器也不把 PDB 当成不可突破的 Eviction API 事务门禁。默认单 Pod 路径的受害者来自目标节点；它不会为了在节点 A 放一个 Pod，而另行驱逐节点 B 上造成跨节点反亲和冲突的 Pod。这与多目标 Pod 的 Gang 级多节点计划是两个不同边界。[Kubernetes v1.36 抢占语义](https://v1-36.docs.kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/)

#### 6.3 默认单 Pod 路径与 Volcano 的对照表

| 维度 | Volcano `preempt` 关闭开关 | Volcano `preempt` 开启开关 | kube-scheduler v1.36.1 默认单 Pod 抢占 | Volcano Gang 动作 |
| --- | --- | --- | --- | --- |
| 入口 | 会话内 `preempt` action | 同左 | 常规调度失败后的 `DefaultPreemption.PostFilter` | `gangpreempt`／`gangreclaim` action |
| 发起搜索单位 | 单 Pod | 单 Pod | 单 Pod | Job 的目标任务集合 |
| 受害范围 | 同 Queue 其他 Job 或同 Job，由插件过滤 | 同左 | 目标节点上严格低优先级 Pod，无 Volcano Queue 边界 | 同 Queue 低优先级 Job，或跨 Queue 可回收 Job |
| 节点／域搜索 | 普通节点评分顺序，首个成功 | 节点副本并行搜索，按受害者代价比较成功方案 | 节点快照并行搜索，含 PDB 代价比较 | HyperNode 域梯度、包累加和域内多任务试放 |
| 节点内试算 | `Statement.Evict` 后检查普通 Predicate | 逐个模拟移除，满足后提前停止 | 先移除全部合格低优先级 Pod，再检查 Filter | 模拟所选 Safe／Whole 包并逐任务 Pipeline |
| 回加裁剪 | 无 | 对已移除 Pod 逆序回加 | 对全部潜在受害者按 PDB 与重要程度回加 | 当前没有同类逐 Pod 回加裁剪，Safe 包可能整包过量 |
| 状态更新接口 | 会话状态与分配／释放事件 | `Simulate*TaskFn`、`SimulatePredicateFn` | 框架 PreFilter 增删扩展与 Filter 链 | Statement、Job／子组门槛和普通 Predicate |
| PDB | 可配置 `pdb` 受害过滤 | 同左；没有内建违反数评分 | 回加顺序、候选收集与节点评分均识别违反数 | 本地基线未接入；社区修复后由 Unified 回调过滤 |
| 发起 Job 提交门槛 | 跨 Job 路径检查 `JobPipelined` | 同左 | 默认单 Pod 路径无此门槛 | 检查 `JobPipelined` |
| 受害 Gang 语义 | 可选旧 `gang` 回调保护总成员数 | 同左，开关本身不增加 Gang 包模型 | 默认单 Pod 路径不采用 Volcano Gang 门槛 | Safe／Whole 同时考虑 Job、角色与子组余量 |
| 网络拓扑 Job | 声明 `networkTopology` 时跳过 | 同左 | 不使用 Volcano HyperNode API | Job／SubJob HyperNode 域内联合试放 |
| 跨 Queue 份额回收 | 由独立 `reclaim` 处理 | 同左，开关不影响 `reclaim` | 无 Volcano Queue／份额回收机制 | 由 `gangreclaim` 处理 |

因此，`enableTopologyAwarePreemption=true` 让旧 `preempt` 的“副本试算、受害者回加、候选节点代价比较”更接近 kube-scheduler 默认单 Pod 抢占，但二者在受害资格、移除顺序、PDB、模拟插件覆盖和外层提交条件上仍有明显差异。Gang 动作则进一步改变目标计划与受害者的组织粒度，不能视为该开关开启后的别名。

#### 6.4 kube-scheduler 原生 PodGroup 级抢占详解

##### 6.4.1 能力定位与版本

原生工作负载感知抢占（Workload-Aware Preemption，以下称 WAP）同时解决两个问题：**发起者以一组待调度任务争取资源，受害者按工作负载声明的中断粒度处理**。它可跨多个节点选取受害者，并在发起组满足调度条件后才进入实际抢占。成功条件由组的调度策略决定，例如 Gang 的 `minCount`，不要求无条件调度全部期望副本，也不代表训练进程已经通信就绪。

| 项目 | Kubernetes v1.36.1 | Kubernetes v1.37.0 |
| --- | --- | --- |
| 核心特性 | `WorkloadAwarePreemption`，Alpha，默认关闭；依赖 `GangScheduling`、`GenericWorkload` | 组调度与 WAP 收敛到 `GenericWorkload`，Beta，仍默认关闭 |
| 原生 API | `scheduling.k8s.io/v1alpha2` | 本节使用 `scheduling.k8s.io/v1beta1` PodGroup；不要直接复用 v1alpha2 字段写法 |
| 组级入口 | 组调度失败后调用 `runWorkloadAwarePreemption` | 组调度失败后运行 `PodGroupPostFilter` 插件链 |
| 发起者策略 | 从本次待调度成员 Pod 聚合 `preemptionPolicy` | 可用独立 Alpha 门控 `PodGroupPreemptionPolicy` 启用组级字段 |
| 受害者中断模式 | 字符串 `Pod`／`PodGroup` | 对象 `single: {}`／`all: {}` |
| 带组拓扑约束的抢占 | 显式拒绝 | 复用组放置算法验证约束；须启用 `TopologyAwareWorkloadScheduling`，该特性仍为默认关闭的 Alpha |
| 组层级 | 平铺 PodGroup | `CompositePodGroup` 可扩展为层级组，独立 Alpha，默认关闭 |

这套原生 API 不等同于 Volcano 的 `scheduling.volcano.sh` PodGroup。开启原生能力不会把 Volcano Job、Queue 配额或 HyperNode 自动转换成原生语义。[v1.36 特性定义](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/features/kube_features.go)、[v1.37 特性定义](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/features/kube_features.go)、[v1.36 API](https://github.com/kubernetes/kubernetes/blob/v1.36.1/staging/src/k8s.io/api/scheduling/v1alpha2/types.go)、[v1.37 API](https://github.com/kubernetes/kubernetes/blob/v1.37.0/staging/src/k8s.io/api/scheduling/v1beta1/types.go)

##### 6.4.2 用户声明与四类策略

| 声明 | 控制什么 | 不应混淆的语义 |
| --- | --- | --- |
| Pod 的 `spec.schedulingGroup.podGroupName` | 把成员 Pod 关联到同 namespace 的原生 PodGroup | 仅有一个同名 Volcano PodGroup 不会建立该原生关系 |
| `spec.schedulingPolicy.gang.minCount` | 发起组至少需要多少成员满足成组调度条件 | 它不是受害组“至少保留多少成员”的保护预算 |
| `spec.priorityClassName`／`priority` | 组的调度与抢占优先级 | 优先级数值通常由准入根据 PriorityClass 解析，不应手工绕过准入赋值 |
| `spec.disruptionMode` | 该组成为受害者时允许单成员还是整组中断 | 不是发起抢占的许可，也不是禁止该组被抢占的开关 |
| `spec.preemptionPolicy`（v1.37，需门控） | 该组是否允许主动抢占低优先级工作负载 | `Never` 限制发起者，不代表该组不能成为别人的受害者 |
| `spec.schedulingConstraints.topology` | 组放置需要满足的节点标签拓扑范围 | 与 Volcano HyperNode 的 API 和搜索方式不同 |

成员创建与 Gang 门槛也分两个阶段：`GangScheduling.PreEnqueue` 可等待至少 `minCount` 个成员出现；放置与 Permit／PlacementFeasible 再判断是否有足够成员真正可调度。组成员尚未创建足够时，驱逐其他任务也不能补足这个条件。[v1.37 GangScheduling 插件](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/gangscheduling/gangscheduling.go)

v1.37 调度入口还校验成员使用相同的 `schedulerName`，成员优先级与根组优先级一致。开启 `PodGroupPreemptionPolicy` 时，成员策略须与根组一致；关闭时，成员策略也须彼此一致。不能把“不同成员各填一个优先级或抢占策略”当作受支持的组内优先级机制。[`validatePodGroup`](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)

##### 6.4.3 架构与调用路径

```mermaid
flowchart TD
    A[控制器创建原生 PodGroup 和成员 Pod] --> B[组进入调度并尝试放置]
    B -->|成功| C[进入后续绑定流程]
    B -->|Unschedulable| D[DefaultPreemption 的组级入口]
    D --> E[PodGroupEvaluator 构造发起者和受害单元]
    E --> F[模拟移除合格受害者并试放发起组]
    F -->|失败| G[恢复试算状态并等待重试]
    F -->|成功| H[按 PDB 与重要程度回加受害单元]
    H --> I[Executor 执行最终受害集合]
    I --> J[等待资源释放后重新调度发起组]
```

| 模块 | 责任 |
| --- | --- |
| `schedule_one_podgroup.go` | 组调度入口、成员一致性校验、试调度回调及结果分发；只在适用的调度失败状态调用组级抢占 |
| `DefaultPreemption.PodGroupPostFilter` | 接入调度框架，管理模拟快照的临时修改边界，再调用组级评估器 |
| `PodGroupEvaluator` | 发起资格、受害单元构造、移除试算、回加裁剪与最终计划 |
| `domain`／`DomainVictim` | 表示搜索范围、受害者成员及其分布节点；原生组路径当前以整个集群为 domain |
| 组调度回调 | 在模拟状态下运行原生组放置算法，判断门槛及其他约束是否满足 |
| `Executor` | 发起真实的 Pod 抢占操作，处理异步执行、等待状态和错误重试 |

这里的“整个集群域”描述受害者搜索边界；组仍可有合法的拓扑放置范围，不表示它可以忽略拓扑任意分散运行。[v1.37 组调度入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)、[插件入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)、[组评估器](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/podgrouppreemption.go)

##### 6.4.4 发起资格、优先级与受害者排序

发起者使用原生 PodGroup 的优先级；受害单元优先级必须**严格低于**发起者。原生算法没有 Volcano 的跨 Queue 份额回收关系，同优先级的资源使用不公平不会因此获得 WAP 资格。

v1.36 从传入的待调度成员中聚合 `preemptionPolicy`：任一成员为 `Never`，本次组抢占即拒绝。v1.37 开启 `PodGroupPreemptionPolicy` 后，以组字段作为权威策略，未设置时按默认值解析，并在前述入口校验成员与组的一致性；门控关闭时仍从成员策略判断。组配置为 `Never` 可以优先排队，但不能主动通过 WAP 让其他低优先级任务退出。[v1.36 发起者构造](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/types.go)、[v1.37 策略解析](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/types.go)

已通过低优先级资格判断的受害候选，回加时优先保留更重要者。v1.37 的重要程度依次比较：优先级、受害单元类型（CompositePodGroup 高于 PodGroup，高于单 Pod）、同类型组的成员数，以及开始时间；更大或运行更久的同级组优先保留。这里“同优先级比较”指两个受害候选之间的比较，不能据此驱逐与发起者同优先级的组。PDB 还会改变回加分组顺序，见后文。[v1.37 `MoreImportantVictim`](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/util.go)

##### 6.4.5 受害组的 `single` 与 `all`

| 受害者配置 | 候选与最终驱逐粒度 | 对业务的含义 |
| --- | --- | --- |
| v1.36 `Pod`；v1.37 `single: {}`，均为各版本默认模式 | 将成员作为独立 Pod 受害单元，按需移除与回加 | 可只让出部分成员，但不自动保证该受害组仍满足自己的 `minCount` |
| v1.36 `PodGroup`；v1.37 `all: {}` | 将快照中该组已调度、可能分布在不同节点的成员聚合为一个受害单元；按单元移除、回加与执行 | 避免只破坏一个必要成员却让其他成员继续占资源，但实际退出数量可能超过发起组的资源缺口 |

例如，一个低优先级训练组有 8 个已调度成员，新的高优先级组只缺 2 个成员对应的资源。受害组为 `all` 时，如果最终选中这个受害单元，就会对该单元包含的 8 个成员发起抢占；为 `single` 时可以只选其中部分，但没有“保证保留其自身最小运行数”的默认含义。`all` 也不覆盖未出现在调度快照中的 Pending 副本，不是删除 PodGroup 对象或控制器本身；后者仍可能按自己的策略重建成员。

这与 Volcano Whole Bundle 的含义不同：原生 `all` 声明的是**受害者的整组中断契约**；Whole Bundle 是按当前域和余量划分出来的候选包，未必包含该 Job 全集群所有 Pod。原生没有与 Volcano Safe 包完全相同的“按 Job、角色、子组余量优先让出富余成员”模型。[v1.36 单元构造](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/types.go)、[v1.37 跨节点受害单元构造](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/types.go)

##### 6.4.6 v1.36 的移除与重新试调度算法

1. 组调度失败后，调用方备份调度快照；`PodGroupEvaluator` 从集群节点构造受害单元，排除优先级不低于发起者的单元。
2. **只在模拟快照中**移除全部合格受害单元的成员，然后调用组调度回调。即使移除全部候选仍无法调度发起组，也不会执行本轮真实抢占。
3. 发起组可调度时，按 PDB 与重要程度排序受害单元，逐个把它们加回原节点。
4. 每回加一个单元，都**重新运行组调度算法**。发起组仍可调度，则保留这个受害单元；否则再次移除它，并加入最终受害集合。
5. 评估成功后将最终集合交给执行器；调用方恢复模拟快照。真实 Pod 请求的执行与快照撤销是不同阶段，恢复快照不会撤回已经发出的删除请求。

这种方式每次回加都可能重新寻找发起组的放置方案，代价是受害候选多时重复调度开销较大；它仍是顺序回加的贪心搜索，不保证最小驱逐数。[v1.36 `PodGroupEvaluator`](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/podgrouppreemption.go)、[快照备份与恢复](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/schedule_one_podgroup.go)

##### 6.4.7 v1.37 的固定放置方案与回加校验

v1.37 保留“先移除候选，再尽可能回加”的框架，但把主要计算改为：

1. `DefaultPreemption.PodGroupPostFilter` 通过可变快照的 mutation 边界隔离试算；构造全局 domain 和发起者，并检查 `Never`。
2. 若发起成员已有提名节点，且上面仍有低优先级 Pod 因抢占而退出，则优先返回已有提名，避免重复选择更多受害者。
3. 移除所有合格受害单元后，**只运行一次组放置算法**，拿到每个已获有效放置的发起 Pod 的节点与 CycleState；不能放置则终止评估。
4. 逐个回加受害单元的成员，同时为发起成员的 CycleState 调用 PreFilter AddPod 扩展；按发起成员原试调度顺序，在已选节点运行 Filter，并临时假定、预留前面的发起成员。
5. 所有相关放置仍可行，则保留回加单元；否则再次移除该单元并更新 PreFilter 状态。每轮都清理发起成员的临时 Assume／Reserve 结果。
6. 返回最终受害 Pod 集合和各发起成员的节点提名；评估期间的快照修改在退出 mutation 边界时恢复。

这个版本减少了重复搜索放置方案的成本，但回加围绕已选放置进行。如果换一组节点本来可以保留更多受害者，算法也不一定重新搜索该方案。因此“成组试算成功”与“全局最小中断方案”是不同结论。[v1.37 组评估器](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/podgrouppreemption.go)、[mutation 边界](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

##### 6.4.8 PDB、执行与失败收敛

**PDB 参与回加顺序，不是绝对禁止驱逐。** 算法根据匹配 PDB 的 `DisruptionsAllowed` 把受害单元分为违反和不违反两组，优先尝试保留会造成违反的单元；组受害者须考虑其所有成员的影响。若保留某单元会让发起组无法调度，仍可能将它作为最终受害者。这里不会因为 `all` 就免除 PDB 影响，也不会把整个集合变成 PDB 预算的原子预留。[PDB 受害单元判断](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/util.go)

**评估成功后才发起真实抢占，实际退出和绑定仍是异步过程。** 执行器可为运行 Pod 设置 `DisruptionTarget` 并请求删除；对于框架中的 Waiting／PreBind Pod，可取消等待或绑定。默认开启的 `SchedulerAsyncPreemption` 可在后台执行请求，并跟踪当前正在抢占的发起组，减少执行阶段的重复进入；执行错误会促使发起任务重新进入调度队列。

**整组中断契约不等于多个 Pod API 操作原子完成。** 多个成员的退出时间可能不同，也可能只有部分请求成功。发起组在等待抢占后重新入队，下一轮复核资源与组条件，再进入绑定；提名也不是不可撤销的持久资源预留。因此仍需要观察真实资源释放、后续调度与应用恢复结果，不能把组级评估成功当作训练已经恢复。[v1.37 执行器](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/executor.go)、[结果分发与重试](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)

##### 6.4.9 拓扑、普通 Pod 发起者与层级组

**v1.36 的组拓扑限制明确存在。** `runWorkloadAwarePreemption` 遇到非空 `SchedulingConstraints.Topology` 就返回不支持；成员的默认单 Pod PostFilter 也会跳过相关组，不能依赖逐 Pod 抢占绕过此限制。[v1.36 组入口](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/schedule_one_podgroup.go)

**v1.37 组入口已移除上述拒绝，复用完整的组放置回调。** 启用拓扑特性并配置原生拓扑约束后，候选移除后的发起组试调度会运行对应放置算法，回加再验证已选结果。这是原生标签拓扑与放置框架的能力，不意味着自动理解昇腾超节点的全部通信或设备约束；平台仍须准确表达拓扑，设备分配和健康状态也须进入调度约束。[v1.37 组放置入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)、[拓扑插件注册](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/apis/config/v1/default_plugins.go)

**普通 Pod 抢占组成员也有版本差异。** v1.36 默认单 Pod 抢占不按受害原生 PodGroup 的组级 priority／disruption mode 处理；v1.37 在 `GenericWorkload` 生效时引入组感知受害单元，普通 Pod 发起者也须按受害组的中断粒度选择。因而 `all` 的实际覆盖应连同发起路径和特性门控检查。[v1.37 默认抢占实现](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

**CompositePodGroup 扩展为树形工作负载。** v1.37 需额外开启 `CompositePodGroup`；根组可以作为发起者，受害者构造会沿层级查找最高的 `all` 祖先，把对应子树中已调度的成员聚为一个单元。该粒度可能超出当前接触到的叶子组和节点，适合需要共同恢复的层级任务，但也会扩大一次抢占的影响范围。[层级受害单元构造](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/types.go)

##### 6.4.10 v1.37 最小配置示例

集群须在相关组件开启 `GenericWorkload` 并确认原生 PodGroup API 可用，调度器保留 `DefaultPreemption` 的组级回调。拓扑约束、组级 `preemptionPolicy` 和层级组各需相应的独立门控；下面只演示基础 Gang 与受害组中断策略，不要求这些扩展字段。

```yaml
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: native-training-high
value: 1000
preemptionPolicy: PreemptLowerPriority
---
apiVersion: scheduling.k8s.io/v1beta1
kind: PodGroup
metadata:
  name: native-training
  namespace: default
spec:
  priorityClassName: native-training-high
  schedulingPolicy:
    gang:
      minCount: 2
  disruptionMode:
    all: {}
---
apiVersion: v1
kind: Pod
metadata:
  generateName: native-worker-
  namespace: default
spec:
  schedulerName: default-scheduler
  priorityClassName: native-training-high
  schedulingGroup:
    podGroupName: native-training
  restartPolicy: Never
  containers:
  - name: worker
    image: busybox
    command: ["sh", "-c", "sleep 3600"]
    resources:
      requests:
        cpu: "1"
        memory: 1Gi
```

最后一段是成员 Pod 模板，需由控制器或分别创建的请求生成至少两份，只有一个成员不足以满足 `minCount=2`。`all` 描述 `native-training` 将来成为受害者时的粒度；它不是让该组发起抢占的参数。真正产生抢占还需要组调度因资源等可解决原因失败，并存在符合条件的低优先级受害者。若改用 v1.36，API 和 `disruptionMode` 须相应改为 v1alpha2 与字符串 `PodGroup`，同时启用该版本的独立 WAP 门控。

##### 6.4.11 与 Volcano Gang 抢占及热备快恢的关系

| 维度 | kube-scheduler 原生组路径 | Volcano 当前 Gang 动作 |
| --- | --- | --- |
| 发起者模型 | 原生 PodGroup／可选 CompositePodGroup，按组策略验证放置 | Job、角色、SubJob 门槛与目标任务集合 |
| 受害者粒度 | `single`／`all` 声明，按单 Pod、整组或层级子树处理 | 按域内候选和全局余量划分 Safe／Whole |
| 富余成员保护 | `minCount` 本身不构成受害侧富余保护 | Safe 划分识别 Job、角色、子组余量，但仍有已失去就绪等特殊规则 |
| 受害集合缩减 | 先移除，再回加；v1.36 重复试调度，v1.37 固定放置复核 | 逐包累加试放，当前缺少等价的最终回加裁剪 |
| 拓扑 | v1.36 拒绝组拓扑抢占；v1.37 可结合原生组放置约束 | HyperNode 域梯度及域内多任务试放 |
| 权益与隔离 | 没有 Volcano Queue 的 guarantee／deserved 回收关系 | `gangpreempt` 同 Queue 优先级；`gangreclaim` 跨 Queue 份额规则 |
| 成功结果 | 计划可行后执行受害集合，发起组重新调度；v1.37 返回逐 Pod 提名 | Job Pipeline 成功后提交 Statement，并保留节点与子组域提示 |

对万卡 NPU 训练的热备复用场景，应同时比较恢复请求能否满足、借用作业被如何中断。原生 WAP 通过受害组的 `single`／`all` 表达中断粒度，Volcano Gang 动作通过 Safe／Whole 识别受害 Job 的门槛余量与影响；二者都不能仅以“发起组可成组调度”作为业务价值比较依据。v1.37 原生组路径还可结合拓扑放置。借用作业需要整组恢复时可评估原生 `all`；允许独立成员中断时可评估 `single`，但仍须明确可接受的业务损失。

端到端快恢仍需平台提供故障检测、替代 Pod／组的创建、健康资源与超节点表达、热备使用权益，以及借用任务退出时限。触发也取决于恢复任务如何表示、组门槛和本轮调度失败状态，不能从已有组抢占推导出任意补卡或扩容都会自动触发。选择原生 WAP 或 Volcano Gang 动作时，都应以对应拓扑内恢复资源获取耗时和真实训练恢复结果评估 98% 可用度目标，不能仅比较是否存在一个“组级抢占”开关。

## 第二部分：Gang 感知抢占的架构、实现与兼容性

### 业务背景与价值

Gang 级抢占重点解决被抢占作业的中断影响。普通 Pod 级 `preempt` 和 `reclaim` 已可通过发起作业的 Gang 提交条件，避免目标未达到要求就提交驱逐；在此基础上，Gang 感知进一步把让出资源的作业及其运行依赖纳入选择，判断哪些成员可以减少、哪些成员退出会让整个作业停止工作。

万卡昇腾 NPU 训练的热备复用是重点场景：平台为 98% 训练可用度目标预留约 30% 热备，平时允许小任务借用。故障快恢取回资源时，需要在超节点拓扑范围内识别这些借用作业的 Gang 关系。优先利用可让出的富余，必要时明确接受某些作业失去运行条件的影响，可以帮助平台在保障大训练恢复的同时，控制借用业务的连带停训和重算损失。

同样的诉求也存在于关键训练插队、协同推理资源竞争和跨团队份额归还中。业务效果应同时评估发起任务的交付或恢复结果、被打断的完整作业数，以及让出资源后仍能继续推进的作业产出。当前机制识别 Gang 影响并提供受害包选择顺序，完整的业务损失度量和最优选择仍需继续演进。

### 产品定位与调度语义

`gangpreempt`、`gangreclaim` 是面向被抢占作业运行依赖的 Gang 感知抢占与回收能力，主要服务于分布式训练、协同推理和类似的协同计算业务。其核心增量是识别受害 Job、角色和子组的运行门槛，把让出富余成员与可能使作业失去运行条件的选择区分开，并结合优先级、份额与拓扑形成计划。

选择哪条路径，应同时看发起方和资源让出方。发起方是单 Pod，资源让出方也可能包含复杂 Gang；发起方是分布式作业，也不能据此认为旧 `preempt` 就不检查其 Gang 提交条件。旧动作保留任务级搜索和可配置的受害者保护，新动作增加按受害 Job 划分 Safe／Whole 包的影响模型及域内试放。两个新动作仍由全局 `actions` 配置启用，当前没有自动按业务类型分流的策略层。

### 能力目标与支持范围

以下按本文代码基线区分三件事：**能力目标**是两个动作已经提供的决策机制；**非目标**是当前动作不负责或不承诺的结果；**能力约束与实现缺口**是使用这些机制必须满足的条件，以及仍需补齐的行为。这里的“非目标”不表示社区永久不演进这些方向，也不能用来解释通用策略未生效等兼容性问题。

#### 已实现的能力目标

| 编号 | 能力目标 | 当前支持方式与边界 |
| --- | --- | --- |
| G1 | 将被抢占作业的 Gang 关系纳入受害者选择 | 按受害 Job 和候选拓扑域创建 Safe／Whole 包，计算 Job `MinAvailable`、适用的角色 `TaskMinAvailable` 与子组 `MinSubJobs` 余量。识别让出资源是否会突破所检查的门槛，而不是将候选 Pod 独立看待；角色、子组判断有下述适用条件。 |
| G2 | 优先选择 Gang 影响较小的受害集合 | Safe 包始终先于 Whole 包；同类包结合受害 Job／Queue 顺序、资源收益比排序。`allowWholeBundle=false` 可关闭 Whole 选择。该目标体现为选择偏好，不保证打断的 Job 数、重算量或驱逐 Pod 数最少。 |
| G3 | 为同队列紧急业务提供 Gang 感知优先级抢占 | `gangpreempt` 仅从同一 Queue、不同 Job、Job 优先级严格更低的受害者中取资源。它覆盖关键训练插队和同队列恢复请求争取资源；是否触发恢复请求还取决于发起 Job 状态。 |
| G4 | 为跨队列资源归还提供 Gang 感知回收 | `gangreclaim` 从其他可回收 Queue 取资源，通过发起队列 `Overused`／`Preemptive` 和已接入 Unified 的份额插件执行回收规则。适用于借用资源归还和队列份额恢复，不要求受害 Job 优先级更低。 |
| G5 | 在合法拓扑范围内验证资源能否用于目标作业 | 按 Job HyperNode 梯度搜索，必要时按 SubJob 梯度限定子域；在域内检查节点资源、Predicate、Queue `Allocatable` 和子组门槛。支持多任务、多节点的落位试算，资源总量足够仍须通过逐节点验证。 |
| G6 | 在发起 Job 达到 Pipeline 提交条件后再提交驱逐 | 先在会话内模拟 `Evict` 与 `Pipeline`，失败回滚；成功恢复计划且通过 `JobPipelined` 才提交。这个发起侧提交原则与旧动作的跨 Job 路径一致，并非 Gang 新动作独有的价值。 |
| G7 | 接入统一受害者过滤并向后续分配传递计划 | 通过 `UnifiedEvictableFn` 接入适配的保护与份额规则；保留目标 Pod 节点提名、SubJob HyperNode 提示，供后续 `allocate` 复核兑现。提示不等于持久资源预留。 |

#### 两个动作的差异

| 能力 | `gangpreempt` | `gangreclaim` |
| --- | --- | --- |
| 发起条件 | 有效、非 Pending 且 `JobStarving` 的 Job | 同左；发起队列还须未被判为 `Overused`，并通过 `Preemptive(queue, pending)` |
| 受害范围 | 同一 Queue、不同 Job、受害 Job 优先级严格更低 | 不同 Queue，且受害 Queue 为 `Reclaimable`；不以 Job 优先级作硬门槛 |
| 受害任务初筛 | `Bound` 或 `Running`、任务可抢占、Job 可抢占 | `Running`、任务可抢占、Job 可抢占 |
| 受害者顺序 | Safe 包先于 Whole 包；同类按逆向 Job 顺序，再按收益比和稳定键 | Safe 包先于 Whole 包；同类按 `VictimQueueOrderFn`，再按收益比和稳定键 |
| 插件过滤 | `EvictionKindGangPreempt` 的 `UnifiedEvictableFn` | `EvictionKindGangReclaim` 的 `UnifiedEvictableFn`，包括已接入插件的份额约束 |
| 共同结果 | 只有模拟满足 `JobPipelined` 后，才提交驱逐及 Pipeline，并记录目标节点与子组 HyperNode 提示 | 同左 |

两个动作均支持 Job 级与 SubJob 级的 HyperNode 候选域搜索、Pod Predicate、队列 `Allocatable` 检查、模拟失败回滚，以及通过 `allowWholeBundle` 禁用 Whole 包。没有硬拓扑约束时，候选域可退回集群根 HyperNode；有硬拓扑或硬 PodGroup 反亲和约束时，空梯度不会退回根域。相关入口见 [`gangpreempt`](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)、[`gangreclaim`](../../pkg/scheduler/actions/gangreclaim/gangreclaim.go) 与[域选择工具](../../pkg/scheduler/actions/utils/util.go)。

例如，同队列中一个低优先级 Gang 有 4 个运行任务、`minAvailable=2`，高优先级 Gang 需要 2 个任务启动。若这 2 个富余任务所在节点可以放下目标 Gang，`gangpreempt` 可只选 Safe 包，使受害 Gang 仍满足门槛。若受害 Gang 没有富余任务，默认配置会继续考虑 Whole 包；禁用 Whole 包后，此次尝试可能失败。`gangreclaim` 使用相同的包与试放机制，但发起者和受害者属于不同队列，是否允许回收取决于队列及插件策略。

#### 与旧 `preempt` 的关系

`gangpreempt` 是独立注册的动作，不是 `preempt` 的参数或内部子流程。两者都处理同队列资源竞争，最终都通过 `Statement` 提交驱逐和 Pipeline，但采用不同的搜索与受害者判定模型。

两者跨 Job 路径都有发起 Job 的 Pipeline 提交判断。Gang 感知的核心增量是把**被抢占 Job 的 Gang 条件纳入候选划分和影响排序**：受害任务不能仅因单 Pod 资源合适就脱离所属作业的运行关系被比较。这里是对受害者选择模型的增强，不意味着任何配置下都禁止打破低优先级 Gang。

| 维度 | `preempt` | `gangpreempt` |
| --- | --- | --- |
| 发起侧搜索单位 | 依次处理 Pending 任务，尝试单节点落位；还有同一 Job 内的任务抢占路径 | 以目标 Job 为单位计算需求，在候选 HyperNode 内试放足够任务 |
| 发起侧 Gang 提交判断 | 跨 Job 路径须 `JobPipelined` 才提交；启用 `gang` Pipeline 回调时检查相关门槛 | 同样须目标 Job `JobPipelined` 才提交 |
| 受害者单位 | 节点上的单个任务，按受害任务队列逐个尝试到目标任务可放置 | 受害 Job 的 Safe、Whole 包，逐包累加并验证目标 Gang |
| 受害侧 Gang 影响 | 若启用旧 `gang` 受害者回调且结果生效，保护 Job 总 `minAvailable`；该回调未逐项检查角色与子组门槛 | 包模型检查受害 Job、角色及子组余量，先选 Safe，再按开关决定是否允许 Whole；存在已失去就绪等特殊划分规则 |
| 插件接口 | `PreemptableFn` | `UnifiedEvictableFn` |
| 拓扑 | 当前代码跳过包含 `networkTopology` 的发起 Job，即使另有节点级拓扑抢占开关 | 使用 `PurposeEvict` 的 Job、SubJob HyperNode 梯度和域内试放 |

旧 `preempt` 还检查发起 Pod 的 `preemptionPolicy=Never`；当前 `gangpreempt` 路径没有相同的显式检查。这是两个独立动作现有语义的一处差别，不能因为二者同时启用就认为该策略由旧动作代为执行。见 [`preempt.go`](../../pkg/scheduler/actions/preempt/preempt.go) 和 [`gangpreempt.go`](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)。

##### 提交条件与受害作业影响

旧 `preempt` 的跨 Job 路径与 `reclaim` 都先在调度会话的 `Statement` 中试算受害 Pod 驱逐及目标 Pod 落位；只有发起 Job 通过 `JobPipelined` 才调用 `Commit`，否则 `Discard` 会撤销会话内操作。启用 `gang` 插件的 Pipeline 回调时，这个提交条件包含发起 Job 的 Gang 门槛。因此，不能把旧动作的局限写成“发起 Gang 未能落位却已驱逐受害 Pod”。旧 `preempt` 的同 Job 内任务抢占是一个例外：目标任务成功落位后即可提交该次操作，不再检查整个 Job 的 `JobPipelined`。[`preempt` 提交条件](../../pkg/scheduler/actions/preempt/preempt.go)、[`reclaim` 提交条件](../../pkg/scheduler/actions/reclaim/reclaim.go)、[`Statement` 实现](../../pkg/scheduler/framework/statement.go)

关键差别在**受害者选择的粒度**。旧动作以节点上的 Pod 为候选者，逐个为发起任务腾资源；即使最终成功使发起 Gang 达到门槛，也可能从多个受害 Job 各选一部分 Pod，缺少按受害 Job 整体比较 Gang 影响和驱逐代价的计划。若旧 `gang` 插件的 `PreemptableFn`／`ReclaimableFn` 已启用且过滤结果生效，它会限制每个受害 Job 的全局就绪任务数不低于 `minAvailable`，所以不能笼统断言旧动作总会打破受害 Gang。该回调没有逐一检查受害 Job 的角色和子组门槛；若未启用相关回调，连全局 `minAvailable` 保护也不能据此假定存在。带网络拓扑约束的作业还要求目标任务位于合法的 HyperNode 域内，旧路径缺少 Gang 路径那样的域级联合试放。见 [`gang` 插件](../../pkg/scheduler/plugins/gang/gang.go)。

例如，受害 Job 有 1 个 PS 和 3 个 Worker，Job `minAvailable=2`，两个角色各要求至少 1 个任务。旧 `gang` 受害者回调只看 Job 当前就绪数是否高于 2，因此可能允许把唯一的 PS 选为受害者。若发起 Job 通过 Pipeline 检查，这次驱逐会提交；受害 Job 虽仍有 3 个就绪 Pod，却失去 PS，角色门槛已经被打破。Gang 新动作的包划分同时计算 Job、角色和子组余量，能把这种任务归入 Whole，而把可驱逐的 Worker 优先归入 Safe。Whole 包在默认配置下仍可能被选择，因此这是一种**影响识别与排序能力**，不是“不打破任何受害 Gang”的保证。

新动作把目标 Job、受害 Job 和候选拓扑域纳入同一次决策。它先考虑受害 Job 的 Safe 包，再考虑可能使其失去 Gang 就绪状态的 Whole 包，并在提交驱逐前模拟目标任务落位。这样可以明确区分受害 Gang 的不同影响程度，减少从多个 Job 分散挑选受害 Pod 的情况，同时保留优先级抢占与队列份额回收的各自语义。该机制提高调度决策的可行性，不保证 Kubernetes 中的实际驱逐、资源释放与绑定一定成功。

#### 与旧 `reclaim` 的关系

`gangreclaim` 同样是独立 action，而非 `reclaim` 的开关。两者共享“跨 Queue、按份额回收”的资源关系，差别在于目标与受害者的决策单位：

| 维度 | `reclaim` | `gangreclaim` |
| --- | --- | --- |
| 发起与成功条件 | 逐个 Pending Pod 找可放置节点，最终检查 Job Pipeline | 以目标 Job 的待启动集合和 Gang 门槛寻找域内整体可行计划 |
| 受害者选择 | 节点上的 Running 任务，调用 `ReclaimableFn` | 候选域内受害 Job 的 Safe／Whole 包，调用 `UnifiedEvictableFn` |
| 份额插件 | `proportion`、`capacity`、层级 `drf` 可通过旧回调过滤受害者 | 本基线中 `capacity` 提供 Unified 份额过滤；`proportion`、`drf` 未提供对应 Unified 受害者回调 |
| 发起者 `preemptionPolicy=Never` | 显式跳过该 Pod | 当前没有同等显式检查 |
| 拓扑 | 逐节点尝试目标任务，受已有 Predicate 与节点分片策略约束 | 按 Job／SubJob HyperNode 梯度搜索，再做域内试放 |

两条回收路径都不应被解释成“仅高优先级抢占低优先级”。旧 `reclaim` 与 `gangreclaim` 都通过发起 Job 的 Pipeline 判断决定提交；`gangreclaim` 进一步按被回收 Job 的 Gang 余量组织受害包，识别份额归还对借用作业运行条件的影响。现阶段它仍在 `JobStarving` 语义下发起，不能直接覆盖所有已运行 Job 的扩容或局部故障恢复需求。

#### 新旧动作同时配置的影响

配置解析器只按 `actions` 中的名称依次装载动作，没有新旧互斥校验；调度周期也按这个顺序在同一个 `Session` 上执行。因此 `preempt` 与 `gangpreempt`、`reclaim` 与 `gangreclaim` 均可混配加载，但没有“旧动作先试、失败后自动安全切换到新动作”的专门协议。先运行的动作会改变后运行者看到的任务状态、节点可用量及队列份额。

- `preempt, gangpreempt`：若旧动作已经把目标 Job 推进到 Gang 门槛，`gangpreempt` 通常会因 `JobStarving` 不成立而跳过它。此时实际受害者由任务级路径决定，配置新动作并不保证采用 Gang 包选择和拓扑域试放。若旧动作失败并撤销，后一个动作仍可能接手。
- `gangpreempt, preempt`：新动作先处理适用的目标 Job。旧动作随后仍会扫描当前会话，可能处理其他仍缺资源的 Job，且保留其 Job 内任务抢占路径；两个动作不会自动组成一个统一的受害者计划。
- 两种顺序都会让旧 `PreemptableFn` 与新 `UnifiedEvictableFn` 在同一调度周期内分别决策。若启用旧 `gang` 受害者回调，它倾向保护 `minAvailable`，而新动作默认可选 Whole 包；PDB 等仅实现旧回调的插件在本基线的新动作上也不会生效。结果取决于动作顺序及各自插件配置，排查和预测驱逐行为更困难。
- `reclaim` 与 `gangreclaim` 的顺序问题相同：旧动作按 Pod、`ReclaimableFn` 和单节点结果决策；新动作按包、`UnifiedEvictableFn` 和目标 Job 的域内计划决策。先运行者可能改变发起 Queue 的份额及受害任务状态，使后运行者跳过目标 Job 或重新选择其他受害者。

同一个已选受害任务通常不会在第二个动作中被再次选中：`Statement.Evict` 已把其会话状态改为 `Releasing`，而两条路径的候选状态筛选均不包含 `Releasing`。这不能防止后一个动作选择其他受害任务，也不能解决两套策略同时生效的问题。

因此需要 Gang 感知抢占时，应在动作链中以 `gangpreempt` 替换 `preempt`；如需跨队列回收，相应地以 `gangreclaim` 替换 `reclaim`。当前实现没有将两种模型合并，也没有为同时启用提供统一的受害者最小化、拓扑一致性或策略保证。动作加载与执行顺序见 [`scheduler/util.go`](../../pkg/scheduler/util.go) 和 [`scheduler/scheduler.go`](../../pkg/scheduler/scheduler.go)。

### 当前非目标

| 编号 | 当前不负责或不承诺的目标 | 具体含义 |
| --- | --- | --- |
| N1 | 保证任何受害 Gang 都不被打破 | 当前目标是识别并区分 Gang 影响。默认允许 Whole，必要时可以使低优先级或需归还资源的受害 Job 失去 Gang 就绪条件。是否允许这种影响，需要由业务策略决定。 |
| N2 | 对被选中的受害 Job 执行全生命周期管理 | Whole 只包含当前域内、通过初筛的剩余候选任务。两个动作不负责清退受害 Job 在其他域的所有 Pod，也不负责整组停止、检查点保存、自动重建或恢复执行。 |
| N3 | 独立提供训练故障快恢与热备池管理闭环 | 不负责故障检测、故障卡隔离、替代任务创建、热备归属和借用权益管理、恢复后的热备补足。它们可作为取回资源的调度环节，但不单独承诺资源归还时限或 98% 训练可用度。 |
| N4 | 求出全局最优受害者和落位组合 | 当前是有界域搜索与贪心试放，不承诺最少 Pod、最少被打断 Job、最少重算成本、最短恢复时间，也不承诺找到所有理论可行解。 |
| N5 | 自动选择业务调度模式并改造旧动作 | 不自动区分训练、推理与普通 Pod，也不自动为 Job 选择 `preempt` 或 `gangpreempt`。旧动作语义保持独立，新动作没有同 Job 内任务抢占路径或统一的新旧回退协议。 |
| N6 | 直接按真实业务健康和损失做决策 | Gang 门槛与资源收益比不直接表达推理 QPS、时延、健康副本容量、训练进度和检查点代价。两个动作不负责推理请求排空、无损缩容或训练无损中断。 |

### 能力约束

#### 发起者与资源关系约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C1 | Job 必须进入可调度且缺资源的状态 | 两者都跳过 `IsPending()`、`JobValid` 失败、队列不存在和非 `JobStarving` 的 Job；还必须存在工作表中可处理的 Pending 任务。这里的 Pending Job 状态不同于其中包含 Pending Pod。没有有效的 `JobStarving` 回调也不会发起抢占。 |
| C2 | 典型触发范围受全局 Gang 门槛限制 | `gang` 插件按 `ReadyTaskNum + WaitingTaskNum < MinAvailable` 判断饥饿。一旦达到门槛，通常不会为额外 Worker、推理副本扩容或未跌破该门槛的局部故障补卡发起抢占。存在已就绪 Job 的 Pending 收集分支，并不代表动作入口一定允许进入。 |
| C3 | 同队列优先级抢占和跨队列回收分开 | `gangpreempt` 要求同 Queue、不同 Job、受害 Job 优先级严格更低；Pod 优先级不能替代这个 Job 级硬条件。`gangreclaim` 只跨 Queue，不要求受害 Job 优先级较低；发起 Queue 须未 `Overused` 且通过 `Preemptive`，受害 Queue 须 `Reclaimable`。 |
| C4 | 受害状态与显式可抢占属性限制 | `gangpreempt` 只选 `Bound`／`Running`，`gangreclaim` 只选 `Running`；两者都要求任务 `Preemptable`。PodGroup 显式设置可抢占属性时还须通过 Job 级检查，未设置该属性时该辅助检查默认放行。插件可进一步收紧。 |

#### Gang 影响模型约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C5 | Safe 的依据是调度门槛与当前计数 | 不等同于应用健康、训练仍有有效进展或零业务损失。当受害 Job 已低于总 `MinAvailable` 时，本域候选任务全部归为 Safe；`allowWholeBundle=false` 因而也不等于严格的“只能取健康作业富余”。 |
| C6 | 角色与子组保护有适用条件 | 角色余量仅在 `MinAvailable >= TaskMinAvailableTotal` 时启用；子组保护依赖 `MinSubJobs` 及任务到子组映射。实现依赖控制器维持 `SubJob.MinAvailable == len(SubJob.Tasks)`，按完整／已破坏子组计数。没有相应声明，就无法从应用通信依赖中自动推导 Gang。 |
| C7 | 当前使用平铺的 SubJob 工作表 | 支持 Job、角色、子组门槛和 HyperNode 域；不能由此推导出任意多级 PodGroup 树的递归放置、递归受害者保护或逐层影响预算。 |
| C8 | 包是选择单位，Whole 不等于整个 Job | 每个受害 Job／域最多一个 Safe 和一个 Whole。Safe 经插件过滤可缩小，Whole 只有所有包内成员均获准才保留；选择后没有把最后一个包裁成满足目标所需最小子集的步骤，可能多驱逐。选择 Whole 后也不会自动清理域外剩余成员。 |

#### 搜索、拓扑与需求约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C9 | 目标需求前置筛选可能比实际最小启动需求更大 | 尚未 `JobReady` 时，`jobNeed` 汇总工作表中全部合格 Pending 任务的 `InitResreq`，而非仅补齐 `minAvailable` 的最小集合。即使存在满足启动门槛的较小方案，也可能因总量检查未通过而不进入试放。已 `JobReady` 的收集分支只取第一个有 Pending 的子组。 |
| C10 | 拓扑结果依赖已配置的梯度与落位插件 | 依赖 HyperNode／真实节点映射、Job／SubJob 的 `PurposeEvict` 梯度以及 Predicate 等插件。有硬拓扑或硬 PodGroup 反亲和时，空梯度不会回退到根域；无这两类硬约束时可回退到集群根域。拓扑内资源总量足够并不代表逐 Pod 都能落位。 |
| C11 | 搜索预算与顺序限制可行性和成本 | `maxDomains` 默认 8，非正值回退到 8；按顺序逐域、逐包尝试，子组和节点使用贪心试放，接受首先成功的计划。不会比较所有成功域再取最优，也不会穷举包组合；试放失败不能证明整个集群无解。 |
| C12 | Whole 与旧拓扑开关的作用范围不同 | `allowWholeBundle` 默认 `true`，每个动作分别配置；关闭后可能失去可行方案。`enableTopologyAwarePreemption` 属于旧 `preempt`，不控制这两个 Gang 动作；Gang 路径自身按 HyperNode 域试放。 |

#### 插件、兼容性与执行约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C13 | 必须显式启用动作，并配置有效插件组合 | `actions` 要写入相应 Gang 动作，`tiers` 要提供适用的排序、Gang 门槛、Predicate、节点打分和队列策略。发起 Job 的门槛保证取决于实际启用的 `JobPipelined` 等回调；仅配置动作名不足以建立完整策略。 |
| C14 | 旧策略与受害者回调不自动继承 | 仅实现 `PreemptableFn`／`ReclaimableFn` 的插件不会参与 Gang 受害者过滤，须适配 `UnifiedEvictableFn`。本基线已接入 `gang`、`priority`、`conformance`、`capacity`；`proportion`、`drf` 的旧受害者份额过滤不能直接继承，但仍可能通过其他回调影响排序或发起者准入。旧 `preempt` 对 BestEffort 发起者不得抢占非 BestEffort 受害者的初筛限制，也没有在 `gangpreempt` 中保留同等显式检查。 |
| C15 | Unified 的启停和 tier 语义需单独核对 | 当前按插件是否注册 Unified 回调调用，不使用旧 `enablePreemptable`／`enableReclaimable` 开关。一个 tier 得到非空结果后不再进入后续 tier；tier 内拒绝／交集为空也可能由后续插件或 tier 再给出候选。不能假定将硬保护插件放入任意 tier 都会对最终集合生效。 |
| C16 | 不内建跨 Queue 的租户硬隔离 | `gangreclaim` 初筛只要求不同 Queue 和受害 Queue 可回收；`capacity` 的 Unified 路径提供受害叶子队列 guarantee／deserved 检查。`ancestorReclaimLevel` 不构成禁止触达其他租户分支的硬边界，严格隔离需补充独立门禁。 |
| C17 | 新旧动作可同时加载，但没有统一策略保证 | 当前没有互斥校验或按 Job 路由。先执行的动作会改变后续输入，旧路径可能先完成抢占而使 Gang 路径跳过。使用新模型时应按资源关系替换对应旧动作，并避免新旧模型在同一资源范围交叉决策。 |
| C18 | 模拟事务不等于外部原子执行 | 会话内试放失败可回滚，提交前检查目标 `JobPipelined`。真正的 Pod 驱逐、退出、资源释放与绑定仍是异步外部过程；`Commit` 的外部驱逐错误会记录日志，不能保证整批全部成功或外部全部撤回。 |
| C19 | 提名是后续复核的提示 | `NominatedHyperNode` 在内存缓存中保存，重启不保留。后续 `allocate` 复核拓扑、节点提名、队列与 Predicate；失效会清理并回退。它不提供持久预留、固定恢复截止时间或排他资源占有。 |

#### 必须与非目标分开的实现缺口

- **发起者 `preemptionPolicy=Never` 兼容性：**旧 `preempt`、`reclaim` 显式跳过该 Pod，两个 Gang 动作当前没有等价显式检查，不能宣称已继承该策略。
- **PDB 接入存在版本差异：**本文本地基线的 `pdb` 尚无 Unified 回调；已核对的社区版本通过 [#6303](https://github.com/volcano-sh/volcano/pull/6303) 补齐。必须按部署提交核对，接入后仍需验证 tier 组合与最终中断效果。
- **强制保护缺少跨 tier 的不可放宽语义：**当前 Unified 的回退与交集行为不能作为硬拒绝的统一保障，属于策略框架应补齐的能力。
- **热备快恢还缺触发、权益和时限契约：**典型 `JobStarving` 触发、动作级 Whole 开关及内存提名，尚不足以直接实现“运行中大训练随时按拓扑取回热备，并保证归还时限”；需要与故障控制器和热备管理配套演进。

其中，`Never` 与 PDB 是已有策略的兼容性检查项；跨 tier 硬保护、租户边界和受害影响上限属于策略完整性演进；热备快恢触发与资源交付时限属于面向业务的新增契约。不能统一写成“Gang 抢占的非目标”而略去。

### 架构设计

```mermaid
flowchart LR
    Config[Scheduler actions 与插件配置] --> GP[gangpreempt]
    Config --> GR[gangreclaim]
    GP --> Domain[PurposeEvict 候选 HyperNode]
    GR --> Domain
    Domain --> Bundle[按受害 Job 划分 Safe 与 Whole 包]
    Bundle --> Filter[UnifiedEvictable 插件过滤]
    Filter --> Sim[BuildNominationPlanInDomain]
    Sim -->|失败| Next[追加包或尝试下一域]
    Next --> Domain
    Sim -->|成功| Stmt[Statement 恢复并提交]
    Stmt --> Nom[Pod 节点预选与 SubJob 域提示]
    Nom --> Alloc[下一轮 allocate 复核并兑现]
```

动作注册在 [`actions/factory.go`](../../pkg/scheduler/actions/factory.go)。`gangpreempt` 和 `gangreclaim` 分别负责准入、候选受害者初筛及排序策略；[`actions/utils/bundle.go`](../../pkg/scheduler/actions/utils/bundle.go) 负责包划分、插件过滤后的重建和收益排序；[`actions/utils/simulate.go`](../../pkg/scheduler/actions/utils/simulate.go) 负责驱逐与目标落位的试算；[`framework/statement.go`](../../pkg/scheduler/framework/statement.go) 负责调度会话内操作记录、撤销及提交；[`actions/allocate/allocate.go`](../../pkg/scheduler/actions/allocate/allocate.go) 兑现预选提示。

#### 数据与控制边界

- **调度会话：** `Session` 持有当前 Job、Queue、Node、HyperNode、真实节点映射及插件回调。试算先临时改变会话状态，失败时通过 `Discard` 逆序撤销。
- **拓扑域：** `HyperNodeGradientForJobFn(job, root, PurposeEvict)` 给出 Job 候选域；硬拓扑或硬 PodGroup 反亲和下，`HyperNodeGradientForSubJobFn(subJob, jobDomain, PurposeEvict)` 再限定子组的合法域。每个候选域通过 `RealNodesList` 展开为实际节点。
- **受害者：** 每个候选域内按受害 Job 收集任务并创建包。候选任务是域内任务，GlobalRes 则用于估算打破整个受害 Job 的全局损失。
- **目标计划：** `BuildNominationPlanInDomain` 产出包含受害者 `Evict` 和目标任务 `Pipeline` 的 `Statement` 操作链，以及 `SubJobID -> HyperNode` 映射。返回前撤销试算对会话的临时修改；调用方用 `RecoverOperations` 恢复成功计划。

### 概要流程

1. 遍历会话 Job，跳过 Pending、`JobValid` 失败、队列不存在和非 `JobStarving` 的 Job；按 QueueOrder 和 JobOrder 建立待处理队列。
2. 收集目标 Pending 任务。已 `JobReady` 时取第一个有待处理任务的子组；尚未就绪时取工作表中所有合格 Pending 任务。跳过调度门控和空资源请求任务。求和 `InitResreq` 得到 `jobNeed`。
3. 查询 `PurposeEvict` 梯度，按顺序尝试最多 `maxDomains` 个 HyperNode。每个域独立收集受害任务并建立包。
4. 将包第一次排序后展平为任务列表，对该域调用一次 `UnifiedEvictable`；按允许任务集合重建包，第二次排序，并按 `allowWholeBundle` 移除禁用的 Whole 包。
5. 逐包累加受害任务。当 `sum(Idle + Releasing) + sum(受害任务 Resreq)` 覆盖 `jobNeed` 时，调用试放。总量检查仅用于决定何时开始试放；最终成功取决于逐节点资源、Predicate、子组和 Job 的 Pipeline 检查。
6. 试放成功时，将计划恢复到外层 `Statement`；只有目标 `JobPipelined` 才 `Commit`，否则 `Discard`。成功提交后记录指标并写入 SubJob 的 `NominatedHyperNode`。

### 详细设计

#### 1. 发起者与受害者准入

`gangpreempt` 要求 `preemptorJob.Priority > victimJob.Priority`，且两者属于同一 Queue。受害任务状态须通过 `PreemptableStatus`，当前只包括 `Bound`、`Running`。`gangreclaim` 只考虑其他 Queue 中 `Running` 的任务，发起队列须未超用并通过 `Preemptive`，受害 Queue 须允许回收。两条路径都检查任务的 `Preemptable` 标记以及显式设置的 PodGroup 可抢占属性；未设置该 PodGroup 属性时，该辅助检查默认放行。插件仍可进一步过滤候选者。

#### 2. 受害包划分

`CreateJobBundles` 先按任务优先级升序和 UID 排序，再以三个余量判定任务能否进入 Safe 包：

```text
jobSurplus       = ReadyTaskNum - MinAvailable
roleSurplus[r]    = roleReady[r] - TaskMinAvailable[r]
groupSurplus[g]   = readySubJobs[g] - MinSubJobs[g]
```

每选入一个 Safe 任务就递减相关余量；若首次驱逐使某个子组不再 Ready，同时递减对应组的完整子组余量。其余任务进入 Whole 包。已经低于 Job Gang 门槛的 Job，其当前域内候选任务整体归为 Safe，因为进一步驱逐不会再次打破已经失效的 Job 就绪状态。实现依赖控制器维持 `subJob.MinAvailable == len(subJob.Tasks)` 的契约。

`Safe.LocalRes` 是 Safe 任务资源之和，`Safe.GlobalRes` 为空资源；`Whole.LocalRes` 是当前域内 Whole 任务资源之和，`Whole.GlobalRes` 是受害 Job 全部任务资源之和。这里的 Whole 表示受害 Gang 的核心部分及其全局扰动成本，不承诺清空整个 Job。

#### 3. 排序与插件过滤

两次排序均先比较包类型，Safe 始终排在 Whole 前。`gangpreempt` 在同类包中使用逆向 `JobOrderFn`，`gangreclaim` 在同类包中使用 `VictimQueueOrderFn`。之后才比较 `ROI = localGain / globalCost`；计算时仅使用目标任务请求的资源维度，`localGain` 的各维贡献截断到目标需求。Safe 的 `GlobalRes` 为零，因而其 ROI 为正无穷；仍由前面的类型排序决定 Safe 与 Whole 的先后。最后用 Job UID、首个任务 UID 等键稳定排序。

第一次排序提供有序的插件输入。`UnifiedEvictable` 只调用已注册该接口的插件：同一 tier 的非弃权结果取交集，得到非空结果后不再进入后续 tier。因此必须检查关键受害者策略所在 tier，而不能仅确认插件名称出现在配置中。插件返回后，Whole 包只有所有成员获准才保留；Safe 包可缩为获准成员，并重新计算 LocalRes。第二次排序使用重建后的包。

本基线中 `gang`、`priority`、`conformance`、`capacity` 注册了 `UnifiedEvictableFn`。`gang` 插件把 Gang 门槛判断交给包模型；`priority` 对 `gangpreempt` 再检查受害 Job 优先级，对 `gangreclaim` 不设优先级门槛；`conformance` 排除系统关键 Pod 和 `kube-system` Pod；`capacity` 对 `gangreclaim` 检查受害队列的 guarantee、deserved，对 `gangpreempt` 放行候选任务。

#### 4. 拓扑域内试放与事务

`BuildNominationPlanInDomain` 先在临时 `Statement` 中把所选受害任务标记为 `Releasing`，然后按工作表顺序试放目标 SubJob。每个任务先通过 Queue `Allocatable`、可调度节点过滤、PrePredicate 和用于抢占的 Predicate，再在 `Idle`、`FutureIdle` 候选节点中评分选节点并 `Pipeline`。每个 SubJob 必须达到 `SubJobReady` 或 `SubJobPipelined`；累计处理到 `JobPipelined` 后停止。

失败的子组试放和整个操作链都会撤销。成功时复制操作链并撤销试算状态，再由动作恢复到外层 `Statement`。外层 `Commit` 逐项请求驱逐；Pipeline 的会话状态由[后续缓存更新](../../pkg/scheduler/cache/cache.go)发布为 Pod 节点提名。这一步不是 Kubernetes 层面的原子事务，外部调用错误以日志体现。`ApplySubJobNominations` 随后记录域提示并标记 Job 缓存为脏。

#### 5. 预选节点兑现

下一轮 `allocate` 优先处理带 `NominatedHyperNode` 的 Job。快速路径检查该域仍满足拓扑约束、每个 Pending 任务有域内的 `NominatedNodeName`，且队列及 Predicate 校验通过。任何校验失败都会清理域与节点提示，回退到常规分配路径。域提示只在 SchedulerCache 内存中保留；它用于优先兑现成功试放的选择，不是跨重启的强绑定。

### 关键结构定义

以下为当前代码的关键字段摘录，省略与本能力无关的字段。

```go
type BundleType int
const (
    BundleSafe BundleType = iota
    BundleWhole
)
type Bundle struct {
    Type      BundleType
    Job       *api.JobInfo
    Tasks     []*api.TaskInfo
    LocalRes  *api.Resource
    GlobalRes *api.Resource
}

type EvictionContext struct {
    Kind      EvictionKind
    Job       *JobInfo
    Task      *TaskInfo
    HyperNode string
}
type UnifiedEvictableFn func(*EvictionContext, []*TaskInfo) ([]*TaskInfo, int)

type SearchPurpose int
const (
    PurposeAllocate SearchPurpose = iota
    PurposeEvict
)
type HyperNodeGradientResult struct {
    Unconstrained bool
    Gradients     [][]*HyperNodeInfo
}
```

`EvictionContext.Kind` 在两个新动作中分别为 `EvictionKindGangPreempt`、`EvictionKindGangReclaim`；`Job` 指发起 Job，`Task` 在 Gang 路径中为空，`HyperNode` 是本次筛选的候选域。`HyperNodeGradientResult` 的外层切片是梯度次序，内层为同梯度候选域。定义分别位于 [`bundle.go`](../../pkg/scheduler/actions/utils/bundle.go) 与 [`api/types.go`](../../pkg/scheduler/api/types.go)。

| 结构或字段 | 当前职责 |
| --- | --- |
| `JobInfo.MinAvailable`、`TaskMinAvailable`、`MinSubJobs` | Job、角色和子组门槛；用于 Safe 包划分与 Pipeline 判定 |
| `SubJobInfo.NominatedHyperNode` | 子组试放成功后的域提示，仅在调度器内存缓存中持有 |
| `TaskInfo.Pod.Status.NominatedNodeName` | 目标 Pod 的预选具体节点，供后续分配复核 |
| `Session.RealNodesList` | HyperNode 到当前可见真实节点列表的映射 |
| `Statement` | 记录 `Evict`、`Pipeline` 等会话操作；支持 `Discard`、`Commit`、计划保存与恢复 |

### 配置、约束与观测

新动作在 `actions` 中显式启用；两者可分别配置相同的参数：

```yaml
actions: "enqueue, allocate, backfill, gangreclaim, gangpreempt"
configurations:
- name: gangpreempt
  arguments:
    maxDomains: 8
    allowWholeBundle: true
- name: gangreclaim
  arguments:
    maxDomains: 8
    allowWholeBundle: true
```

实际配置还须包含适用的 `tiers`，例如 `priority`、`gang`、`conformance`、`predicates`、`nodeorder`、`binpack`，并根据队列策略配置 `capacity` 等插件。`maxDomains` 默认为 8，非正值回退到 8；`allowWholeBundle` 默认为 `true`，设为 `false` 后仅使用 Safe 包，可能导致原本可行的抢占或回收无法成功。试放沿用 `allocate` 的 Predicate 错误缓存开关，未配置时默认开启。

`volcano_eviction_transactions_total{action="gangpreempt"}` 和 `{action="gangreclaim"}` 记录包含至少一个驱逐操作的已提交调度事务，每次事务计一次，不等于驱逐 Pod 数或实际删除成功数。排查时还应结合受害 Pod 的 Evict 事件、目标 Pod 的 `NominatedNodeName`、PodGroup 就绪状态以及调度器错误日志。单元测试覆盖包划分、排序、过滤、模拟失败回滚和提名；[`test/e2e/gangevict`](../../test/e2e/gangevict/gangevict.go) 覆盖同队列抢占、跨队列回收、Safe 与 Whole 选择以及拓扑场景。

## 第三部分：Gang 级抢占待增加的能力

以下为基于当前实现的演进建议，和前述“已支持的能力”分开。优先级按照错误驱逐的风险、能否兑现 Gang 调度结果、以及 AI 工作负载的业务收益排序。

| 优先级 | 能力项 | 当前缺口 | 目标与验收要点 |
| --- | --- | --- | --- |
| P0 | 新旧动作选路与配置保护 | 全局 `actions` 可混配，按顺序重复扫描，没有按 Job 分流 | 近期拒绝混合配置；长期按 Queue／Job 显式选任务级或 Gang 级路径，同一需求只进入一条路径 |
| P0 | 发起者与受害者通用保护 | Gang 动作不显式检查目标 Pod 的 `preemptionPolicy=Never`；旧插件回调不自动进入 Unified 路径 | 两种 Gang 动作遵守发起者 `Never`；逐插件补齐 Unified 回调并验证关键 Pod、冷却期及业务保护 |
| P0 | 跨 Queue 租户隔离 | `gangreclaim` 受害范围主要靠 Queue `Reclaimable` 与份额过滤，`ancestorReclaimLevel` 不提供硬隔离 | 独立的 Queue 祖先／租户触达门禁，任何份额超额都不得越过禁止边界 |
| P0 | 强制保护的跨 tier 语义 | `UnifiedEvictable` 的空结果可被后续 tier 的结果覆盖 | 强制保护在所有 tier 之外累积，并在最终受害集合提交前复核 |
| P1 | 热备资源借用与按拓扑归还 | 当前 Gang 动作提供包选择和域内试放，尚无完整的训练热备池借用与恢复优先权模型 | 标识热备所属训练与拓扑范围，只允许可及时退出的小任务借用；故障时优先取回对应健康资源，恢复后补足热备 |
| P1 | 故障快恢触发与归还时限 | `JobStarving` 不一定覆盖运行中训练的局部故障恢复；提交驱逐也不代表资源按时可用 | 故障恢复请求能独立表达本次需恢复的任务与资源；按端到端恢复预算控制抢占、借用任务退出和资源就绪耗时 |
| P1 | 受害 Gang 的影响上限 | `allowWholeBundle` 是动作级全局开关，已低于门槛的 Job 仍可能被划为 Safe | 受害 Queue／Job 可限制为不得驱逐、仅可取真正富余、允许打破 Gang；按最终受害集合复算门槛 |
| P1 | 精确选择发起目标集合 | 未就绪 Job 的 `jobNeed` 常计入全部合格 Pending 任务 | 只计算达到 Job、角色和子组门槛所需的目标集，并贯穿份额、试放和预选兑现 |
| P1 | 已运行 Job 的弹性扩容抢占 | 达到 `minAvailable` 后通常不再 `JobStarving` | 以明确的扩容批量、目标副本或服务容量触发，避免把启动门槛当扩容目标 |
| P1 | 最少受害者与排序策略 | Safe 包整包选取，Safe 固定先于 Whole，未必符合推理服务目标 | 在可行性验证下缩减末包，并提供受害 Gang 保护与优先级／服务目标的明确排序策略 |
| P1 | 普通分配、单 Pod 模拟与 Gang 试放的约束一致性 | `preempt` 开关两侧分别调用普通与专用模拟 Predicate，状态更新与插件覆盖并不等价；Gang 又采用域内 Statement 试放 | 明确统一的模拟接口契约；验证亲和／反亲和、拓扑分布、设备账本、Queue 和提名状态在各路径一致 |
| P1 | 推理健康下限与驱逐预算 | Gang 门槛与 PDB 状态不足以表示在线服务必须保留的健康容量 | 按受害服务设置并发驱逐上限及严格健康下限，提交前按完整受害计划复核 |
| P1 | 冷却期与反复抢占控制 | `cdp` 仅有旧回调，Gang 路径缺少同等冷却和重复驱逐预算 | 新启动或刚恢复的训练／推理任务在冷却期内不重复成为受害者，记录重试与实际驱逐次数 |
| P1 | 驱逐结果的收敛与观测 | 提交计划不等于外部 Pod 已退出或目标 Gang 已启动 | 区分计划成功、实际驱逐、资源释放、达到门槛、失败回滚及重复抢占 |
| P2 | 训练和推理的扰动成本 | 当前收益比只衡量资源收益与 Job 资源成本 | 引入推理健康副本、服务负载和训练检查点／重算成本等可信信号 |
| P2 | 更复杂的组树和设备拓扑 | 当前试放以平铺 SubJob 为核心，域内放置仍依赖现有设备／Predicate 能力 | 让多级组树、GPU／动态资源及拓扑约束在普通分配、试放和兑现阶段保持一致 |

P0 是启用新动作前应优先解决的策略安全与兼容性问题；P1 决定目标 Gang 的兑现率和受害规模；P2 进一步优化 AI 训练与推理的业务代价。PDB 的 Unified 回调已在社区 `master` 合并，但本地基线尚无该实现；即使接入，也须继续检查插件 tier 语义及异步驱逐结果，不能把候选过滤当作端到端可用性保证。

### 第一阶段：建立清晰的策略边界和安全契约

1. **让通用与 Gang 模式可以明确选路。** 当前 `actions` 是全局链，混配新旧动作会对同一会话重复扫描，先运行者改变后运行者的决策输入。建议在统一入口或调度配置档案中，按 Job、PodGroup 或 Queue 明确选择任务级或 Gang 级路径，并规定受害者保护规则始终适用。至少应为互斥的新旧动作组合增加配置校验，防止把同时启用误认为自动分流。
2. **补齐发起者与受害者的基础策略。** 旧 `preempt`、`reclaim` 会检查发起 Pod 的 `preemptionPolicy=Never`，当前两个 Gang 动作没有同等显式检查。仅实现旧 `PreemptableFn`、`ReclaimableFn` 的插件也不会进入 Gang 路径，应逐个审计 PDB、关键 Pod、队列隔离、设备及业务保护规则。本基线缺少 PDB 的 `UnifiedEvictableFn`，社区后续已通过 [#6303](https://github.com/volcano-sh/volcano/pull/6303) 修复；部署版本必须按实际提交核对。
3. **限制跨租户回收边界。** `gangreclaim` 当前以受害 Queue 的 `Reclaimable` 和插件份额判断为主，不能把份额超用直接解释成允许跨组织或租户驱逐。[#5964](https://github.com/volcano-sh/volcano/issues/5964) 记录了层级队列隔离边界缺失的场景；若提供多租户推理服务，应先定义“允许回收到哪一级祖先”的硬策略，再做受害者排序。

#### 策略边界的判定对象与执行顺序

一次驱逐决策涉及发起 Job、实际准备放置的目标 Pod 集合、受害 Job 与 Pod、双方 Queue、候选拓扑域，以及各自的保护策略。策略应按下列顺序判定；前一步的硬拒绝不能被后一步的排序或其他 tier 的放行覆盖。

1. **选路。** 为发起 Job 确定任务级或 Gang 级决策模式，并确定操作是同队列优先级抢占还是跨队列份额回收。模式是调度意图，不应从“AI”标签猜测。同一个 Job 的一次资源需求只进入一条路径。
2. **发起者资格。** 检查 Job 有效性、待放置目标任务、`JobStarving` 或后续扩容触发条件。对本次实际要放置的目标 Pod 检查 `preemptionPolicy=Never`。在目标集合选择能力尚未完善时，保守做法是：若计划包含 `Never` Pod，则不通过驱逐为该计划腾资源；将来可重新选择不含该 Pod、仍满足 Gang 门槛的目标集合。这是拟议规则，当前 Gang 动作未实现。
3. **队列触达范围。** `gangpreempt` 仅允许同 Queue、低优先级的其他 Job；`gangreclaim` 仅考虑其他可回收 Queue，发起 Queue 须通过 `Preemptive`，受害 Queue 的 guarantee、deserved 须满足份额规则。回收与优先级抢占是不同的授权条件：当前 `gangreclaim` 不要求受害 Job 优先级更低，因此高优先级 Job 也可能因队列份额被回收。租户或组织边界应在份额排序之前单独判定。
4. **受害者硬保护。** 检查任务与 PodGroup 的可抢占标记、系统关键 Pod、允许触达的 Queue 祖先，以及受害 Job 允许承受的最大 Gang 影响。任何硬保护拒绝都不可由收益评分、Whole 包开关或后续插件覆盖。
5. **可接受的扰动与偏好。** 对余下候选者应用 PDB 偏好、Safe 与 Whole 包策略、受害 Queue 顺序、Job 优先级与资源收益。PDB 在 Kubernetes 原生抢占中是尽力遵守的约束，不能直接宣称为在线推理的严格可用性保证；若业务要求绝不低于健康副本下限，应定义独立的硬保护与一致性机制。[Kubernetes 抢占与 PDB 说明](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/)
6. **可行性与提交。** 在被允许的域内验证 Predicate、设备资源、子组和 Job 门槛。只有目标计划满足成功条件才提交驱逐；驱逐失败和预选失效应产生可观察的重试或回退结果。

下表把本基线已经执行的规则与需要收紧的边界分开：

| 边界 | 当前实现 | 需要明确的契约 |
| --- | --- | --- |
| 动作选路 | `actions` 全局有序执行；新旧动作可同时加载 | 近期拒绝混合动作配置；长期按发起 Job 显式选一个模式 |
| `preemptionPolicy=Never` | 旧动作检查；两个 Gang 动作没有同等检查 | 对本次目标集合执行发起者硬门禁 |
| 同队列优先级 | `gangpreempt` 在动作内要求目标 Job 优先级严格更高 | 保持硬门槛，且与插件过滤顺序无关 |
| 跨队列份额 | `gangreclaim` 检查 `Overused`、`Preemptive`、受害 Queue 的 `Reclaimable`；`capacity` 可检查 guarantee、deserved | 份额许可与租户触达范围分别判定；不把跨队列回收误写成低优先级抢占 |
| 受害 Gang 保护 | 显式 `preemptable=false` 可阻止选择；`allowWholeBundle=true` 是动作级默认值 | 受害 Job 或 Queue 可设置不得驱逐、仅可取富余、允许打破 Gang 的上限，动作配置不得扩大该上限 |
| 插件组合 | `UnifiedEvictable` 在同 tier 求交集；一个 tier 返回空后，后续 tier 仍可给出候选者 | 系统关键 Pod、租户隔离等硬门禁应跨所有 tier 累积，拒绝不能被后续 tier 重新放行 |
| PDB | 本基线的 PDB 插件只注册旧回调；社区后续已合并 Gang 回调修复 | 对已部署版本检查回调是否生效；说明默认是尽力避免违反 PDB，严格服务可用性另设策略 |

#### 策略模型与权限合成（建议方案）

策略至少区分五个维度，避免一个 `preemptable` 布尔值同时承担发起者授权、受害者保护和业务排序：

| 维度 | 作用对象 | 建议语义 | 权限来源 |
| --- | --- | --- | --- |
| 决策模式 `mode` | 发起 Job | `Task` 或 `Gang`，决定是否用成组受害者与域内试放 | 调度器允许的模式、Queue 默认和 Job/PodGroup 请求；请求不得超出 Queue 授权 |
| 驱逐类型 `kind` | 本次尝试 | `Preempt` 是同 Queue 严格高优先级；`Reclaim` 是跨 Queue 份额回收 | 从资源竞争关系与动作入口确定，不能由受害 Job 自行切换 |
| 发起 Pod 资格 | 本次目标集合 | `preemptionPolicy=Never` 的 Pod 不得借驱逐获得资源 | Pod/优先级类原生字段，适用于两种模式和两种类型 |
| 受害影响上限 `victimImpact` | Queue、受害 Job、受害 Pod | `None < SurplusOnly < GangBreaking`；越小越严格 | 集群与 Queue 定义上限，Job/Pod 只能进一步收紧；显式不可抢占为 `None` |
| 回收触达范围 `reclaimScope` | 发起 Queue 与受害 Queue 关系 | 管理员指定可触达的 Queue 子树或租户边界；份额超用不扩大范围 | 集群与 Queue 管理员；不接受普通 Job 自行声明跨租户权限 |

这些字段是**建议的数据模型，不是当前 API**。有效受害影响上限可表示为 `min(集群上限, 受害 Queue 上限, 受害 Job 上限, 受害 Pod 上限, 动作上限)`；未配置的层级继承上层，显式 `None` 永远不能被低层放宽。实现 `SurplusOnly` 时须按计划中同一受害 Job 的**全部**被选任务重新验算 Job、角色、子组门槛，不能逐 Pod 单独判断，也不能只相信当前 Safe 包分类。`allowWholeBundle=false` 在现有代码仅是包类型过滤，尚不等价于这个严格保护等级。

回收触达范围与份额许可应分别求交集：`允许回收 = 在管理员授权的 Queue 范围内 ∧ 受害 Queue 可回收 ∧ 发起 Queue 有回收资格 ∧ 份额/guarantee/deserved 检查通过`。若任一条件失败，不进入受害者排序。`ancestorReclaimLevel` 当前只参与 `capacity` 的份额计算，不能充当租户隔离开关；层级 Queue 场景应以显式的可触达关系或共享租户根作为硬约束。相反，同 Queue 的 `gangpreempt` 不需要跨 Queue 授权，但必须保持严格的 Job 优先级比较。

建议把策略执行拆为两条单向收紧的链：**强制门禁**在动作入口和候选生成时处理选路、发起者资格、Queue 范围、关键 Pod、显式不可抢占及受害影响上限；**优化插件**只在已经允许的候选集合上决定 PDB 偏好、份额顺序与收益排序。任何插件的输出都必须与强制门禁的结果再次取交集，提交前再校验最终受害集合。仅把强制规则放进 `UnifiedEvictableFn` 不足够，因为当前 tier 回退语义可能重新引入被上一 tier 拒绝的候选者；这个行为已有 [`TestUnifiedEvictable_EmptyCandidatesBlocksTier`](../../pkg/scheduler/framework/session_plugins_test.go) 覆盖。

决策模式的默认值属于兼容性契约。迁移时，未显式选择的 Job 应沿用集群当前的单一路径；开启按 Job 选路后，Queue 管理员先声明可用模式和默认模式，再允许 Job/PodGroup 提出请求。单 Pod 的 AI 推理副本可以选择 `Task`，需要多个 Pod 协同就绪的训练或推理 Job 才选择 `Gang`。模式选择只改变搜索方式，不取消统一的发起者和受害者保护。

#### 近期配置保护与长期选路

近期可在配置解析时拒绝同时包含 `{preempt, reclaim}` 中任一动作与 `{gangpreempt, gangreclaim}` 中任一动作的配置，并给出可操作的错误信息。这样保留现有动作与插件 API，避免生产环境把全局动作链误认为按工作负载自动分流。若集群只选择 Gang 动作，必须同时审计其中的通用 Pod 保护与队列保护能力。

长期混合负载需要显式选路：调度器配置定义允许的模式，Queue 给出管理员控制的默认值和最大权限，Job 或 PodGroup 只在被允许的范围内选择任务级或 Gang 级路径。默认值应保留现有通用路径，以便渐进迁移；不能允许租户通过 Job 标记放宽 Queue 的驱逐保护。实现上可以收敛为单一驱逐入口，由其为每个发起 Job 选择策略并共享强制保护阶段；两条路径的放置算法仍可分别演进。受害者保护无论发起者走哪条路径都要生效。

受害 Job 的 Gang 影响上限建议定义为三个有序等级：**不得驱逐、仅可驱逐不破坏就绪门槛的富余任务、允许打破 Gang**。现有显式 `preemptable=false` 可对应“不得驱逐”；其余两级需要新增受害者级策略。当前动作级 `allowWholeBundle` 只能进一步收紧，不能越过受害者或 Queue 的保护上限。Safe 与 Whole 的选择属于受害 Job 影响控制；优先级与 Queue 份额属于发起者授权和受害者排序，两者需要分别表达。

这里的“仅可驱逐富余任务”应采用**绝对门槛**：受害 Job 在计划提交前后都必须满足 Job、角色和子组的就绪下限。当前 `CreateJobBundles` 对已经不 Ready 的 Job 会把域内候选任务全部划入 Safe 包；如果直接把 Safe 包等同于这个新保护等级，仍可能继续驱逐已低于门槛的 Job。新策略必须在包生成或强制门禁层重新计算这一情形，不能只检查 `BundleSafe` 标签。`Whole` 也只是当前域内的核心候选包，不代表驱逐该 Job 的所有 Pod。

#### 策略验收场景

| 场景 | 预期结果 |
| --- | --- |
| 全局配置同时启用任一新旧驱逐动作 | 在尚未实现按 Job 选路的阶段，加载配置时明确报错 |
| 本次目标集合含 `preemptionPolicy=Never` Pod | 不以驱逐为该计划腾资源；可另选满足门槛的合法目标集合 |
| `gangpreempt` 的受害 Job 同队列但优先级相等或更高 | 始终排除 |
| `gangreclaim` 的受害 Queue 超额但位于禁止触达的租户分支 | 始终排除，不因份额超额或插件 tier 顺序放行 |
| 受害任务或 PodGroup 显式禁止抢占，或受害者是系统关键 Pod | 始终排除 |
| 受害 Job 仅允许富余任务被驱逐 | 即使全局 `allowWholeBundle=true`，仍不能选择 Whole 包 |
| 受害 Job 已低于 Job、角色或子组就绪门槛，策略为 `SurplusOnly` | 不因当前代码把其候选任务标记为 Safe 而继续驱逐；须按绝对门槛拒绝 |
| 存在满足条件的非 PDB 受害者和受 PDB 保护的受害者 | 默认优先尝试不违反 PDB 的选择；若要严格健康下限，须由独立硬策略保证 |
| 硬保护插件置于不同 tier，前一 tier 返回空集合 | 后续 tier 不得重新引入已被硬拒绝的受害者 |

这些验收预期描述目标契约，并不表示当前实现已通过。尤其是配置互斥、发起者 `Never`、Queue 层级隔离、按受害 Job 限制 Whole 包，以及跨 tier 的硬门禁，均需要代码和回归测试支撑。

### 第二阶段：让目标与受害集合足够精确

1. **以本次需要达到的 Gang 门槛选择目标任务。** 当前未就绪 Job 会把所有合格 Pending 任务计入 `jobNeed`，可能因为全量资源不足而跳过一个足以启动的方案。目标任务集合应覆盖 Job、角色和子组门槛，且在资源计算、队列检查、试放、预选与成功验证中保持一致；还须扩展 `allocate` 的子组预选兑现逻辑以支持只提名子组的一部分任务。[#5946](https://github.com/volcano-sh/volcano/issues/5946)
2. **区分启动门槛与弹性扩容目标。** 对已达到 `minAvailable` 的训练或推理 Job，应能按明确的扩容批量、目标副本数或服务容量策略选择是否继续抢占；这需要调整 `JobStarving` 的入口语义、目标任务选择及成功判定。在线推理的容量目标不能仅由 Gang 最小成员数代替。
3. **缩减最后一个 Safe 包。** 当前整包驱逐可能显著超过目标需求。应在保持 Gang 门槛及插件允许集合的前提下，逐步挑选最少的 Safe 任务，并用 Predicate 试放验证，而非只按资源总量裁剪。[`gangpreempt` 复现 #5984](https://github.com/volcano-sh/volcano/issues/5984)、[`gangreclaim` 讨论 #5994](https://github.com/volcano-sh/volcano/issues/5994)
4. **让受害顺序符合服务目标。** 当前固定 Safe 优先于 Whole，之后才比较 Job 或受害 Queue 的顺序。训练可偏好保持更多作业处于可运行状态；在线推理可能更关注服务优先级和健康副本数。应提供明确的 Safe 优先或优先级优先策略，并固定跨队列排序的语义；社区已有[策略提案 #5945](https://github.com/volcano-sh/volcano/issues/5945)。
5. **把单 Pod 抢占的回加与代价比较扩展为 Gang 计划优化。** `enableTopologyAwarePreemption=true` 已能在单节点副本中回加受害 Pod，并比较多个成功节点；Gang 路径可借鉴这一过程，对最终包和域内目标计划进行受害集合缩减，再比较多个成功域的实际影响。应明确比较 Pod 数、被打破的受害 Gang 数、优先级与业务代价的顺序，不能只用整包资源总量判断。kube-scheduler 的 PDB 违反数、回加优先级和多候选排序提供了另一组可对照的机制，但不能直接替代 Volcano Queue 和 Safe／Whole 语义。
6. **围绕万卡训练故障快恢选择恢复集合。** 若部分任务故障后 Job 仍达到 `minAvailable`，现有 `JobStarving` 入口可能不触发 Gang 抢占。应允许恢复系统明确提交本次故障影响的任务集合、优先权和所需超节点范围，按健康资源筛选替代位置，并优先抢回被小任务借用的热备。恢复规模由故障影响与训练恢复策略决定，不固定为整个万卡作业重建。资源获取、借用任务退出和训练重建须纳入同一恢复时间预算，业务验收同时覆盖 98% 可用度目标和热备有效使用情况。

### 第三阶段：优化 AI 负载的兑现率与扰动成本

1. **把推理可用性与训练恢复成本纳入代价模型。** 当前 ROI 只衡量本域释放资源与受害 Job 的资源成本，不知道推理服务的健康副本、请求负载、训练检查点或重算成本。可在受害者可行性过滤和排序中接入这些信号，但不能把未配置的业务指标伪装成已有的硬保证。
2. **把设备和组拓扑作为同一落位计划校验。** 多机训练和协同推理除 CPU、内存外，还依赖 GPU、动态资源分配和网络局部性。当前平铺 SubJob 试放需要随多级组树与设备拓扑演进，确保普通分配、驱逐模拟和预选兑现检查同一组约束。单 Pod 开关已表明模拟接口覆盖是独立问题：须审计每个约束是否具有对应的状态复制、移除、回加及 Filter 实现，避免某条模拟路径漏检或依赖陈旧状态。见[多级工作负载拓扑设计](hierarchical-workload-topology-api.md)。
3. **增强异步驱逐后的收敛与观测。** 调度器提交计划不代表受害 Pod 已退出或目标 Gang 已运行。应分别衡量计划成功、实际驱逐数、目标达到 Gang 门槛的耗时、失败回滚、无效驱逐、重复抢占和推理可用性影响，并在驱逐失败或预选失效后重新规划。社区[版本路线图](https://github.com/volcano-sh/volcano/issues/5365)也将新动作的过滤、稳定性和与旧动作的关系列为后续议题。

### 关联设计

- [Gang-Aware Eviction Design](gang-aware-eviction-design.md)：最初的动机和方案；其中部分 API 草案与当前实现不同，应以代码为准。
- [EvictableFn Evolution for Gang-aware Eviction](evictablefn-evolution-for-gang-eviction.md)：插件回调迁移的设计背景。
- [多级工作负载拓扑调度设计](hierarchical-workload-topology-api.md)：未来递归组树语义与当前平铺 SubJob 路径的边界。
