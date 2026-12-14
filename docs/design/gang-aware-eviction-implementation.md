# Volcano 抢占能力全景与 Gang 感知驱逐设计

本文面向调度器开发者、插件作者和集群运维人员，分为三部分：当前抢占能力与使用场景、Gang 感知抢占的实现与兼容性、后续能力演进。

实现分析以本地提交 `f2b3a585a` 为基线。第一、二部分的社区对照截至 2026 年 12 月 4 日的 [`master` 提交 `237ada21`](https://github.com/volcano-sh/volcano/commit/237ada21b528bb8ec952aec9090aa097d731f9dc)。第三部分的全量替代评估另核对了 12 月 14 日社区提交 `8225ab76`。各部分分别说明版本差异，社区后续合并的代码按对应快照核对。

## 第一部分：当前抢占能力、用法与场景价值

### 业务场景与价值

共享算力平台同时承载模型训练、验证、推理和日常实验。抢占既要为关键业务及时提供资源，也要评估资源回收对现有作业的影响。分布式作业依赖多个进程协同运行，驱逐一个必要成员就可能导致整个作业停顿。

**Gang 感知抢占的核心价值是：选择被抢占任务时，检查其所属作业的 Gang 约束，区分可释放的富余成员和影响整组运行的必要成员，控制业务中断范围。** 传统 `preempt`、`reclaim` 的跨 Job 路径也会在发起作业满足 Gang 提交条件后才驱逐。新能力的主要增量是受害作业的选择和影响评估。

#### 核心场景：万卡昇腾 NPU 训练的热备复用与故障恢复

在本业务场景中，万卡昇腾 NPU 训练面临较高的设备和节点故障压力，需要持续具备故障恢复能力。平台为 98% 的训练可用度目标预留了约 30% 的热备资源，希望平时让小任务借用，发生故障后在指定超节点范围内及时收回。以下比例和目标均来自该业务场景。

| 业务要求 | 说明 |
| --- | --- |
| 主要负载 | 万卡规模的昇腾 NPU 分布式训练 |
| 训练可用度目标 | 98%，沿用业务现有统计口径 |
| 热备比例 | 约 30%，沿用业务现有资源口径 |
| 热备复用 | 正常时承载可中断小任务，故障时优先用于大训练恢复 |
| 替代资源要求 | 资源健康，并满足恢复任务的超节点和通信拓扑约束 |
| 借用作业保护 | 回收前检查其 Gang 约束，控制停训、重算和重新排队的影响 |

借用热备的小任务也可能是分布式作业。如果从多个作业各驱逐一部分必要成员，多个作业可能同时停训，剩余成员仍占用资源却无法继续计算。大训练虽然获得了恢复资源，平台却承担了更多停训和重算损失。

例如，两个借用作业各有 4 个必须协同运行的 Worker，故障恢复需要收回 4 个 Worker 对应的资源。从两个作业各驱逐 2 个 Worker，会中断两个作业；如果拓扑和策略允许从一个作业取得全部所需资源，另一个作业就能继续运行。如果存在不影响 Gang 门槛的富余成员，则应优先回收这些资源。

资源回收需要同时回答两个问题：**所需拓扑域内有哪些可用资源，以及回收这些资源会中断哪些作业。** Gang 感知抢占先选择不破坏相关门槛的富余成员；资源仍不足且策略允许时，再选择可能使受害作业失去运行条件的任务包。当前实现支持这种影响分类和选择顺序，但不保证中断作业数或重算成本最小。

![图 1　万卡训练在指定超节点内收回借用热备，域外空闲卡无法满足恢复要求](images/gang-aware-eviction/01-hot-standby.svg)

该场景有三项业务目标：保障大训练 98% 的可用度、提高约 30% 热备资源的有效利用率、控制借用作业的停训和重算损失。评估时需要同时统计资源获取、借用任务退出和训练重建耗时，以及被中断的作业数量和重算量。

Gang 感知抢占负责资源选择与调度计划。故障检测、恢复任务创建、热备借用规则、任务退出时限和训练重建由平台其他组件负责。98% 可用度需要整个恢复流程共同保障；相关演进项见第三部分。

**5,000 节点集群中的一次单节点故障。** 示例 VCJob 使用 16,384（2¹⁴）张 NPU 卡。每个 Pod 申请 8 卡，每 32 个 Pod 组成一个 256 卡亲和组。整个作业共 2,048 个 Pod，恰好分成 64 个亲和组。每组成员必须位于同一超节点，不同组可以共享超节点。集群按每柜 8 个节点、每超节点 16 柜计算，可组成 39 个完整超节点，另余 1 柜，图中未将余柜算作完整超节点。

![16,384 卡训练的两种恢复路径，以及 gangpreempt 如何从低优先级实验作业 A 驱逐一个富余 Pod，保留推理作业 B 的全部成员](images/gang-aware-eviction/11-vcjob-16384-npu-recovery.svg)

- **整作业重启。** 控制器重启 VCJob，调度器为全部 2,048 个 Pod 重新选址。原作业释放的健康节点可以再次承载训练。对于仍有缺口的超节点，才需要从符合策略的小任务获取资源。因此，16,384 卡是重新放置的规模，实际驱逐量取决于新方案能复用多少资源。
- **只恢复故障亲和组。** 其余 63 组保留 Pod 和资源，暂停同步训练。若原超节点还能复用故障组的 31 个健康位置，只需在该超节点再腾出一个能运行 8 卡 Pod 的健康节点。若必须整组迁移，则要在另一个超节点内为 32 个 Pod 找到共 256 卡的落位方案。该方案能利用的空闲或释放资源越多，需从小任务收回的资源就越少。

**两条路径如何选择被驱逐的 Pod。** 图中以同队列的 `gangpreempt` 为例。假设训练只差超节点 S 内一个 8 卡位置。实验 A 和推理 B 的作业优先级都低于训练 VCJob，其候选 Pod 各自独占 S 内一个健康的 8 卡节点。两个作业都至少需要 4 个 Pod，且没有更严格的角色或子组要求。A 有 5 个就绪 Pod，可以让出 1 个。B 正好有 4 个，驱逐任意一个都会使 B 跌破门槛。调度器优先选中 A 的 1 个富余 Pod，在模拟中验证训练 Pod 能放入 S。训练 VCJob 达到 `JobPipelined` 条件后才提交驱逐。待该 Pod 退出，训练重新获得 8 卡，A 和 B 各保留 4 个 Pod。

当 Safe Bundle 无法使恢复任务落位时，只有启用 `allowWholeBundle` 才会进一步尝试 Whole Bundle，此时可能中断受害作业。若最终方案未满足训练作业的 Gang 提交条件，本轮撤销模拟驱逐。局部恢复还要求控制器和训练运行时能保留健康组并重建通信。当前 Gang 动作的入口受 `JobStarving` 等条件约束，单个 Pod 故障不会自动触发上述局部恢复流程。

#### 降低被抢占作业的连带中断

分布式训练失去必要进程后可能整组停训，协同推理失去必要组件后也可能无法提供服务。因此，驱逐 Pod 数量少，不代表业务影响小；少量分散驱逐也可能中断多个作业。

Gang 感知抢占将这些依赖纳入受害者选择，优先回收富余成员，并明确识别会打破 Gang 门槛的选择。业务收益是保留更多作业的有效进度，减少连带停训。策略允许时仍可中断受害 Gang，但需要明确记录其影响。

![图 2　从两个作业各驱逐两个成员会使两组停训，从一个作业收回四个成员则保留另一组](images/gang-aware-eviction/02-victim-impact.svg)

#### 保障关键训练与验证按期交付

模型发布、业务活动或紧急修复通常有明确的交付期限。优先级抢占使关键任务先获得资源；Gang 感知进一步评估其他作业让出资源后能否继续运行。

效果评估应同时关注关键任务的排队时间和按期完成率，以及被中断作业的数量、恢复时长和计算进度损失。

#### 支持协同推理上线与故障恢复

协同推理实例可能依赖多个组件共同服务。新实例上线或故障重建争取资源时，应区分现有实例中的可缩减副本和必要组件，避免驱逐一个组件就使整个实例不可用。

Gang 感知抢占可识别已声明的组内依赖。服务健康容量、请求时延和流量迁移仍由服务侧保障，调度 Gang 门槛不能直接代表服务可用性。

#### 支持多团队共享算力与份额回收

不同团队的训练高峰通常错开。允许团队借用空闲份额、需要时再收回，可以提高共享算力的利用率。Gang 感知回收在队列份额规则内，进一步评估借用作业的中断影响。

借用作业让出富余资源后仍能运行，可以同时满足出借方的资源需求并保留借用方产出。必须中断作业时，则应同时评估恢复和重算成本。

#### 业务收益指标

| 业务目标 | 建议指标 |
| --- | --- |
| 训练可用度达到 98% | 训练可用度、每次故障的停训和恢复时间、热备借用引入的恢复延迟 |
| 提高约 30% 热备资源的有效利用率 | 借用任务的有效产出、资源回收后仍可继续运行的借用作业数 |
| 控制资源回收影响 | 失去 Gang 运行条件的作业数、受影响角色和子组、恢复时长、重算量 |
| 及时获得故障替代资源 | 指定超节点内的资源获取耗时、为此中断的借用作业数 |
| 保障关键训练交付 | 排队时长、按期完成率、受害作业恢复成本 |
| 控制协同推理中断范围 | 失去完整服务能力的实例数，以及服务健康和容量变化 |
| 保障团队资源份额 | 应得资源回收耗时、借用作业继续运行或重新排队的情况 |
| 提高有效算力产出 | 可持续推进的训练量和服务量、因必要成员缺失而空耗的资源量 |

这些指标需要结合任务记录和训练、推理服务监控采集。调度器事务指标只能反映部分调度过程。

### 设计用户故事

#### US-01　借出的热备能在万卡训练故障后用于恢复

**作为训练平台负责人，我希望把闲置热备借给低优先级作业，并在训练节点故障时从指定超节点取回资源，让热备平时有产出，也能支撑 98% 的训练可用度目标。**

验收场景沿用约 30% 的热备预留比例。5,000 节点集群中的 16,384 卡 VCJob 分为 64 个亲和组，每组 32 个 Pod，每个 Pod 申请 8 卡。一个节点故障后，替代节点被同队列、严格低优先级的可抢占作业占用。故障节点已被隔离，控制器已创建待恢复 Pod，发起 Job 满足抢占入口条件。

| 恢复方式 | 调度验收条件 |
| --- | --- |
| 整个 VCJob 重启 | 控制器重建 2,048 个 Pod。若高优先级训练可复用已释放的健康节点，按重新放置后的缺口选择受害者。只有模拟结果满足已声明的亲和组拓扑和发起作业的 Gang 门槛，才提交驱逐。 |
| 只恢复故障亲和组 | 控制器与训练运行时支持其余 63 组保留资源并等待。原超节点能复用 31 个位置，且驱逐一个富余 Pod 即可腾出完整的 8 卡位置时，验证只驱逐该 Pod。若要整组迁移，则验证一个合法超节点内能容纳 32 个 Pod、共 256 卡。 |
| 有卡但放不下 | 恢复 Pod 只能放在超节点 S，S 内每台健康节点即使移除合格候选也不足 8 卡，域外有空闲卡。预期本轮真实驱逐数为 0，恢复 Pod 继续等待。 |

调度验收看实际驱逐了谁、目标 Pod 落在哪里。业务验收从故障发生计时，到训练重新推进计算为止，同时统计借用作业的有效产出。控制器选择恢复范围，训练运行时重建通信；若局部缺口没有触发 `JobStarving`，当前 action 不会因故障告警自行启动。[抢占入口](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go) · [放置模拟](../../pkg/scheduler/actions/utils/simulate.go)

#### 其他角色的用户故事与验收条件

| 用户故事 | 验收条件 |
| --- | --- |
| **US-02　保护借用方的必要成员。** 作为分布式训练作业负责人，我愿意在高优先级作业到来时让出富余 Worker，希望训练所需的参数服务器（PS）和最低 Worker 数仍能保留。 | 在同一候选域，作业 A 有 1 个 PS、4 个 Worker，总门槛为 4，角色门槛为 1 个 PS、3 个 Worker。作业 B 的 4 个成员刚好达标。若 A 的 1 个富余 Worker 足以补齐缺口，预期只驱逐该 Worker，A 保留 PS 和 3 个 Worker，B 保留全部成员。 |
| **US-03　控制高优先级作业能造成的中断。** 作为调度策略管理员，我希望能选择让关键任务等待，或允许它中断已无富余成员的低优先级作业。 | 设唯一受害作业刚好达到 Gang 门槛。关闭对应 action 的 `allowWholeBundle` 时，预期本轮驱逐数为 0。开启时，只有该域的 Whole 包通过过滤且目标可落位，才提交驱逐。该开关默认开启。受害 Job 原已低于总门槛时，域内候选会归为 Safe，需单独验收。 |
| **US-04　协同推理能成组上线。** 作为推理服务负责人，我希望新实例凑齐全部必要分片后再打断现有作业，避免旧作业已经停下，新实例仍无法服务。 | 声明 4 个必要分片，每个分片需要一个 8 卡节点，4 个分片须在同一超节点。两个域各能腾出 2 个节点时，本轮不驱逐。若同一合法域能腾出 4 个合格节点，且模拟达到发起 Job 门槛，才提交方案。上线验收另看 4 个分片成功组网并开始接流量。 |
| **US-05　跨团队归还借用份额。** 作为队列 A 的负责人，我希望空闲份额平时能由队列 B 使用，A 再次需要资源时能按份额取回，同时优先保留 B 的必要成员。 | 两个 Job 可以同优先级。A 未超用且通过回收准入，B 可回收，份额插件允许时，`gangreclaim` 可回收 B 的 Running 富余成员。将 B 设为不可回收、且没有其他来源后，预期本轮驱逐数为 0。同队列内严格按 Job 优先级竞争时使用 `gangpreempt`。 |

US-02 和 US-03 适用于两个 Gang 动作。Safe／Whole 根据受害作业在候选域内的合格成员划分，Whole 可能只覆盖作业的一部分。US-04 以同队列 `gangpreempt` 为例，US-05 使用 `gangreclaim`。[受害者分包](../../pkg/scheduler/actions/utils/bundle.go) · [Whole 开关用例](../../pkg/scheduler/actions/gangpreempt/gangpreempt_test.go) · [跨队列回收用例](../../pkg/scheduler/actions/gangreclaim/gangreclaim_test.go)

### 名词解释

以下术语按本文代码基线解释。调度器就绪、计划提交、资源释放和应用健康是不同状态，阅读实现时需要分别判断。

#### 工作负载与参与方

| 名词 | 含义与边界 |
| --- | --- |
| Job／`JobInfo` | 调度器管理的一组相关 Pod。本文通常指 Volcano 调度器内部的 Job，不专指 Kubernetes `batch/v1 Job`。 |
| Task／`TaskInfo` | 调度器中的单个任务实例，通常对应一个 Pod。Volcano Job 的 `spec.tasks[]` 则是任务模板或角色，每个模板可以创建多个 Pod。 |
| Role／任务角色 | Job 中的一类任务，例如 PS、Worker。角色可以设置独立的最小成员数；Job 总成员数达标时，某个必要角色仍可能缺失。 |
| PodGroup | 声明 Pod 的分组关系和 Gang 门槛。Volcano 使用 `scheduling.volcano.sh` API；本文对比的 Kubernetes 原生 PodGroup 使用 `scheduling.k8s.io` API，两者不通用。 |
| Gang／Gang 门槛 | 一组任务运行所需的最小成员或分组条件。本文涉及 Job 总成员数、各角色成员数和就绪子组数；实际检查范围取决于调用接口及插件。 |
| `minAvailable`／`minMember` | 最小成员数。Volcano Job 的 `spec.minAvailable` 对应 PodGroup 的 `spec.minMember`，调度器内部保存为 `JobInfo.MinAvailable`。该值用于调度判断，不直接代表服务健康容量。 |
| SubJob／子组 | Job 内部的任务分组，用于子组门槛和拓扑放置。当前实现按平铺的 SubJob 调度工作表处理，不是任意层级的组树。工作表按调度顺序组织子组及其待处理任务。 |
| Preemptor／Reclaimer／发起者 | 申请通过抢占或回收获得资源的 Pod 或 Job。旧动作逐 Pod 搜索，Gang 动作针对 Job 的目标任务集合生成计划。 |
| Victim／受害者 | 拟被驱逐以释放资源的 Pod，或其所属 Job。候选者须通过过滤和模拟调度，才可能进入最终驱逐集合。 |
| Preemption／抢占 | 本文主要指 `preempt`／`gangpreempt` 处理的同队列优先级竞争。旧 `preempt` 还支持同 Job 内的任务抢占。 |
| Reclaim／回收 | `reclaim`／`gangreclaim` 处理的跨队列份额归还。能否回收由队列和插件规则决定，不要求受害 Job 优先级一定更低。 |
| 热备资源／热备复用 | 为故障恢复预留的健康替代资源。复用是指正常时供可中断任务借用，恢复时优先收回；需要配套借用准入、拓扑和退出时限规则。 |
| 故障快恢 | 从故障检测、恢复需求确定、替代资源获取，到训练重建并恢复计算的完整过程。Gang 抢占主要负责资源获取环节。 |

Job、任务状态与子组结构见 [`job_info.go`](../../pkg/scheduler/api/job_info.go) 和 [`sub_job_info.go`](../../pkg/scheduler/api/sub_job_info.go)。

#### Bundle 与 Gang 影响

| 名词 | 含义与边界 |
| --- | --- |
| Bundle／受害任务包 | 按“受害 Job + 候选拓扑域”划分的候选任务集合，是 Gang 动作的选择和排序单位。每次划分最多生成一个 Safe 包和一个 Whole 包，成员仅限通过初筛的域内任务。 |
| Safe Bundle／Safe 包／`BundleSafe` | 按当前规则从受害 Job 余量中选出的任务集合。原先满足相关门槛的 Job 移除这些任务后，仍满足代码检查的 Job、角色和子组条件。Safe 仍可能降低吞吐；Job 已低于总 `MinAvailable` 时，其域内候选任务也会全部归为 Safe。 |
| Whole Bundle／Whole 包／`BundleWhole` | 同一次划分中未进入 Safe 的剩余候选任务。移除这些任务可能破坏受害 Job 的 Gang 门槛。Whole 仅包含本域候选成员，不代表该 Job 全集群的所有 Pod，也不保证整组退出。 |
| Surplus／余量 | 当前计数超过对应门槛的数量。Job 余量为 `ReadyTaskNum - MinAvailable`；角色按任务数计算，子组组别按就绪子组数计算。Safe 划分时会逐项扣减余量。 |
| `LocalRes`／域内资源收益 | 包内任务的资源请求总量，表示在当前域中预计释放的资源。是否能用于目标任务，还需通过节点和拓扑检查。 |
| `GlobalRes`／全局影响代价 | 用于排序的资源成本估计。Safe 记为零；Whole 取受害 Job 全部任务的资源请求之和。它不代表实际驱逐量，也不直接衡量重算或服务损失。 |
| ROI／资源收益比 | 按目标需求归一化后的域内资源收益与全局资源成本之比。Safe 成本为零，ROI 记为正无穷。排序先比较包类型和 Job／Queue 顺序，再比较 ROI。 |
| `allowWholeBundle` | 是否允许选择 Whole 包，默认 `true`。设为 `false` 时只选择 Safe 包；由于已低于门槛的 Job 也可能归为 Safe，该开关不能替代严格的健康下限保护。 |

例如，受害 Job 有 4 个同角色、同规格的就绪 Pod，`minAvailable=2`，没有额外角色或子组门槛，4 个 Pod 均为本域合格候选。按任务优先级、UID 排序后，前 2 个进入 Safe，剩余 2 个进入 Whole。先尝试 Safe，资源不足且允许 Whole 时再继续选择。每次决策都会重新划分，Pod 没有永久的 Safe／Whole 属性。详见 [`bundle.go`](../../pkg/scheduler/actions/utils/bundle.go)。

#### 调度状态、拓扑与策略接口

| 名词 | 含义与边界 |
| --- | --- |
| Session／调度会话 | 一轮 action 执行使用的 Job、Queue、Node 和插件状态。模拟操作可以临时修改这些状态，但不会立即修改集群中的 Pod。 |
| Statement／操作记录 | 记录会话内的驱逐、分配和 Pipeline 操作，支持提交和撤销。`Evict` 先更新会话状态，`Commit` 再执行外部操作；多个 Kubernetes API 请求不具备原子性。 |
| Commit／Discard | `Commit` 提交已记录的操作，`Discard` 撤销会话内模拟。提交完成后，受害 Pod 可能尚未退出，目标任务也可能尚未运行。 |
| Ready／`ReadyTaskNum` | 调度器内部的就绪计数，包括 Bound、Binding、Running、Allocated、Succeeded 等状态，与 Pod `Ready=True` 或服务健康状态不同。 |
| Pipeline／Pipelined | 将目标任务安排到节点的未来可用资源上，通常需要等待受害任务释放资源。`Pipelined` 是调度器内部状态，不是 Pod Phase，也不表示已绑定或运行。 |
| `JobReady`／`JobPipelined` | 判断 Job 当前是否就绪，或计入计划任务后是否满足条件的插件接口。`gang` 插件检查 Job、角色及子组门槛；跨 Job 抢占路径使用 `JobPipelined` 决定是否提交。 |
| `JobStarving` | 判断 Job 是否需要通过抢占或回收争取资源。典型 `gang` 配置要求当前就绪与 Pipelined 任务数之和低于 `MinAvailable`；仅有 Pending Pod 不一定触发。 |
| Releasing／`FutureIdle` | Releasing 表示会话中计划释放的任务或资源；`FutureIdle = Idle + Releasing - Pipelined` 表示扣除已计划任务后的预计可用资源，可能包含尚未实际释放的资源。 |
| HyperNode／拓扑域 Domain | HyperNode 用树形结构描述节点拓扑，可表示机架、交换机或更大的通信域。候选域是本次 Gang 模拟调度允许使用的节点集合。 |
| 超节点 | 业务中通过高速网络互联的一组计算资源。平台需要把通信边界表达为调度约束；HyperNode 是一种拓扑抽象，不绑定特定硬件实现。 |
| Gradient／候选域梯度 | 插件按优先顺序返回的多层 HyperNode 列表。调度器按梯度搜索，列表中的资源尚未被预留。 |
| Nomination／提名 | 模拟成功后记录的放置提示。`NominatedNodeName` 指具体节点，`NominatedHyperNode` 指子组拓扑域。后者保存在内存中；后续分配仍需校验，提名不提供排他预留或绑定保证。 |
| Predicate／Filter | 检查任务能否放到指定节点，例如资源、亲和性和设备约束。`PrePredicate` 准备计算状态；普通 Predicate 与 `SimulatePredicateFn` 的插件覆盖范围需要分别核对。 |
| Dry Run／模拟；Reprieve／回加保留 | 模拟是在会话或副本中验证调度计划。回加是将已模拟移除的受害任务恢复到原节点：若目标仍可调度，就保留该任务，从而减少最终驱逐量。 |
| CycleState／周期状态 | 插件保存本次调度计算结果的状态对象。并行模拟需要复制它，模拟增删 Pod 时还需同步其中的计数。 |
| Tier／插件层 | 调度配置中的插件分组，用于控制回调顺序和结果合并。不同接口有不同的合并规则，详见框架实现。它与网络拓扑层级无关。 |
| `UnifiedEvictableFn` | Gang 动作统一过滤受害任务的接口，通过上下文区分抢占和回收。旧 `PreemptableFn`／`ReclaimableFn` 不会自动接入该接口。 |
| `Overused`／`Preemptive`／`Reclaimable` | 分别检查发起 Queue 是否超用、是否有资格发起回收，以及受害 Queue／候选任务是否允许回收。各项检查独立执行，不能互相替代。 |
| Deserved／Guarantee | 队列的应得资源和保障资源，由所选份额插件解释，用于借用、回收和资源保护，与 Job 优先级不同。 |
| PDB／PodDisruptionBudget | 声明一组 Pod 的可接受中断预算。抢占中如何使用该预算取决于版本和插件；它不直接保证严格的服务可用性。 |

上述状态和接口分别见 [`Statement`](../../pkg/scheduler/framework/statement.go)、[`JobInfo`](../../pkg/scheduler/api/job_info.go)、[`NodeInfo`](../../pkg/scheduler/api/node_info.go)与[会话插件调用](../../pkg/scheduler/framework/session_plugins.go)。第三部分提出的 `SurplusOnly`、`victimImpact` 等是待设计的策略名称，含义以相应建议方案为准，不属于本基线已实现的 API。

### 1. 统计口径与总体关系

Volcano 按 `actions` 配置顺序执行调度动作，`tiers` 中的插件提供排序、准入、受害者过滤和节点检查。本文统计为待调度任务获取资源的主动抢占与回收：共有 **4 个 action、5 个基本场景**。其中 `preempt` 同时支持跨 Job 和同 Job 内抢占。PriorityClass、插件和拓扑开关用于调整这四个动作，不单独计为 action。 [`actions/factory.go`](../../pkg/scheduler/actions/factory.go)、[上游源码](https://github.com/volcano-sh/volcano/blob/237ada21b528bb8ec952aec9090aa097d731f9dc/pkg/scheduler/actions/factory.go)

| 编号 | 场景 | Action 与决策单位 | 主要触发与受害范围 | 场景价值 |
| --- | --- | --- | --- | --- |
| 1 | 同队列不同 Job 的优先级抢占 | `preempt`；逐个 Pending Pod、逐节点尝试 | 同 Queue 的其他 Job；`priority` 插件通常要求受害 Job 严格低优先级 | 让紧急验证、关键计算等任务优先推进，减少重要业务排队 |
| 2 | 同一 Job 内任务抢占 | `preempt`；逐个 Pending Pod | 同 Job 的其他任务；`priority` 插件比较任务优先级 | 让同一作业中更重要的任务先获得资源，支持业务自身的执行优先顺序 |
| 3 | 跨队列份额回收 | `reclaim`；逐个 Pending Pod、逐节点尝试 | 发起 Queue 未超用且允许发起回收；其他可回收 Queue 中的运行 Pod | 让空闲算力可以出借，团队需要时又能收回，兼顾共享效率与资源权益 |
| 4 | 同队列 Gang 抢占 | `gangpreempt`；目标 Job、受害 Job 包和拓扑域 | 同 Queue、严格低优先级的其他 Job | 选择让出资源的作业时识别其 Gang 依赖，优先保留其继续运行的条件，控制关键任务插队造成的停训范围 |
| 5 | 跨队列 Gang 回收 | `gangreclaim`；目标 Job、受害 Job 包和拓扑域 | 其他可回收 Queue；按队列份额许可，不要求受害 Job 优先级更低 | 收回资源份额时同时评估借用作业的 Gang 影响，控制借用方的停训、重算和重新排队代价 |

抢占能力可按两个维度区分：资源关系上，`preempt`／`gangpreempt` 处理同队列优先级竞争，`reclaim`／`gangreclaim` 处理跨队列份额归还；决策粒度上，旧动作逐任务选择，新动作按受害 Job 划分任务包。Volcano 的 Queue 份额回收不是 Kubernetes 原生优先级抢占。 [社区 Actions 说明](https://volcano.sh/docs/scheduler/actions/)

![图 3　gangpreempt 按同队列 Job 优先级筛选，gangreclaim 按跨队列回收资格筛选](images/gang-aware-eviction/03-queue-boundaries.svg)

### 2. 四个资源竞争 action 的行为边界

**`preempt`：**从 `JobStarving` 的 Job 中选择 Pending 任务，在同 Queue 的其他 Job 或同 Job 内寻找受害者。发起 Pod 为 `preemptionPolicy=Never` 时跳过；受害者须通过状态、可抢占属性和 `PreemptableFn` 检查。默认逐节点累加受害任务，直到目标 Pod 可调度；开启 `enableTopologyAwarePreemption` 后使用移除、回加和候选比较算法。无论开关如何设置，当前都跳过声明 `networkTopology` 的发起 Job。 [`preempt.go`](../../pkg/scheduler/actions/preempt/preempt.go)

**`reclaim`：**从其他 Queue 的 Running、可抢占任务中选择受害者，通过 `ReclaimableFn` 执行份额检查，再验证目标 Pod 能否调度。发起 Queue 不得 `Overused`，待处理 Pod 须通过 `Preemptive`，受害 Queue 须 `Reclaimable`。发起 Pod 为 `preemptionPolicy=Never` 时跳过。受害者优先级更低不是该动作的固定条件。 [`reclaim.go`](../../pkg/scheduler/actions/reclaim/reclaim.go)

**`gangpreempt`：**针对目标 Job，在候选 HyperNode 域内选择同 Queue、Job 优先级更低的其他作业。受害任务按 Safe／Whole 分包，先尝试 Safe，必要时再尝试 Whole。动作检查资源总量、节点 Predicate、子组门槛和目标 `JobPipelined` 条件。Safe 的保护范围及已低于门槛时的特殊规则见第二部分。当前不显式检查发起 Pod 的 `preemptionPolicy=Never`，也不支持同 Job 内任务抢占。 [`gangpreempt.go`](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)

**`gangreclaim`：**复用相同的任务包、拓扑域搜索和模拟机制，但只从其他 Queue 回收资源。发起 Queue 须未超用并通过 `Preemptive`，受害 Queue 须可回收；已适配 `UnifiedEvictableFn` 的份额插件继续过滤候选者。当前不要求受害 Job 优先级更低，也不显式检查发起 Pod 的 `preemptionPolicy=Never`。 [`gangreclaim.go`](../../pkg/scheduler/actions/gangreclaim/gangreclaim.go)

### 3. 配合抢占的插件与接口

旧 `preempt` 使用 `PreemptableFn`，旧 `reclaim` 使用 `ReclaimableFn`，两个 Gang 动作使用 `UnifiedEvictableFn`。其他回调负责发起条件、提交条件、队列份额、排序、Predicate 和拓扑梯度。因此需要按“动作调用哪个接口、插件实现哪个接口”核对能力，不能只检查插件是否已配置。相关接口包括 `JobStarvingFn`、`JobPipelinedFn`、`OverusedFn`、`PreemptiveFn`、`QueueOrderFn` 和 `JobOrderFn`。 [接口调用](../../pkg/scheduler/framework/session_plugins.go)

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

`capacity` 与 `proportion` 是两种可替代的队列份额方案，社区指南要求不要同时使用。旧接口由 `enablePreemptable`、`enableReclaimable` 控制；当前 `UnifiedEvictable` 不使用这些开关，须单独核对其注册和调用情况。 [社区指南](https://volcano.sh/docs/userguide/user_guide_how_to_use_capacity_plugin/)、[插件配置结构](../../pkg/scheduler/conf/scheduler_conf.go)、[Unified 调用](../../pkg/scheduler/framework/session_plugins.go)

### 4. 配置方法与工作负载入口

在调度器 ConfigMap 的 `actions` 中启用抢占动作，动作按配置顺序执行。对照社区版本的 Helm 默认配置只有 `enqueue, allocate, backfill`，不包含本文四个抢占和回收动作。 [默认配置](https://github.com/volcano-sh/volcano/blob/237ada21b528bb8ec952aec9090aa097d731f9dc/installer/helm/chart/volcano/config/volcano-scheduler.conf)

旧动作的配置示例如下。队列份额方案可用 `capacity` 或 `proportion`，两者不能同时启用：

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

Gang 动作的配置示例如下。其中 `pdb` 对 Gang 路径生效需要包含社区修复 #6303；本文本地基线尚未实现该回调。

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

工作负载需要分别声明发起权限和受害者保护。PriorityClass／Pod 的 `preemptionPolicy=Never` 限制主动抢占：旧动作会检查，两个 Gang 动作当前缺少显式检查。Pod 或 PodGroup 的 `volcano.sh/preemptable=false` 限制被抢占；PodGroup 的 `minMember` 和子组门槛定义 Gang 条件；Queue 的 `reclaimable=false` 禁止跨队列回收其任务。Pod 可抢占属性和 Queue 可回收属性均默认允许，需要保护时应显式配置。 [Pod 标记解析](../../pkg/scheduler/api/pod_info.go)、[Queue 标记解析](../../pkg/scheduler/api/queue_info.go)

下面创建一个至少需要两个 Worker 的 Volcano Job。调度器须使用前述一种动作链。触发 `gangpreempt` 还需要同 Queue 中存在可抢占的低优先级 Job；触发 `gangreclaim` 还需要其他可回收 Queue 满足份额条件。因此，仅提交本例对象不一定触发驱逐。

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

Job 的 `priorityClassName` 决定默认优先级，任务模板可指定其他 PriorityClass，用于同 Job 内的任务优先级比较。控制器将 Job 的 `minAvailable` 写入 PodGroup `minMember`，并传递 Job 注解。跨队列回收还须满足 `capacity` 或 `proportion` 的份额规则，`reclaimable: true` 只表示允许成为回收对象。 [Job 优先级示例](../user-guide/how_to_configure_priorityclass_for_job.md)、[PodGroup 创建逻辑](../../pkg/controllers/job/job_controller_actions.go)

| 业务场景 | 优先考虑的路径 | 业务诉求与使用价值 |
| --- | --- | --- |
| 万卡昇腾 NPU 训练故障快恢，取回被小任务借用的热备 | 同 Queue 采用 `gangpreempt`；跨 Queue 按授权与份额规则采用 `gangreclaim` | 在合法超节点范围内评估借用作业的 Gang 影响，优先取富余，控制归还热备造成的整组停训与重算代价 |
| 资源让出方均为可独立中断的任务 | `preempt`／`reclaim` | 通过任务级优先级或份额规则争取资源；发起方的 Gang 提交条件仍可由插件检查 |
| 资源让出方包含分布式训练或协同推理组 | `gangpreempt`／`gangreclaim` | 区分让出富余成员与打破整组运行条件的影响，即使发起方只需一个 Pod，也需关注受害侧依赖 |
| 团队内部的紧急验证或重点训练 | `preempt` 或 `gangpreempt` | 保障关键任务优先级；若需要识别被抢占作业的 Gang 影响，采用 Gang 感知选择 |
| 团队收回借出的共享算力 | `reclaim` 或 `gangreclaim` | 保障队列份额；若借用方有 Gang 依赖，回收时同时管理其作业级中断影响 |

Gang 动作使用 HyperNode 梯度，`maxDomains` 默认 8，`allowWholeBundle` 默认 `true`。NodeShard 的 `hard`／`soft` 模式影响候选节点范围或顺序，不是独立抢占动作。旧 `preempt` 的拓扑开关会改变模拟状态、受害者缩减和节点选择方式，详见下节。 [域选择工具](../../pkg/scheduler/actions/utils/util.go)、[节点分片候选排序](../../pkg/scheduler/util/predicate_helper.go)

### 5. `enableTopologyAwarePreemption` 的两条实现路径

`enableTopologyAwarePreemption` 在 `preempt.preempt()` 中选择 `normalPreempt` 或 `topologyAwarePreempt`，同时影响跨 Job 和同 Job 内路径；`reclaim` 及两个 Gang 动作不读取它。两条路径均为单目标 Pod、单节点受害者评估。旧动作在执行到该分支前就已跳过 `ContainsNetworkTopology()` 的 Job，因此开启开关也不支持这类 Job。 [`preempt.go`](../../pkg/scheduler/actions/preempt/preempt.go)

#### 5.1 两条路径的共同前置与提交条件

两条路径共用发起资格和候选筛选：检查 Pod `preemptionPolicy`，调用 `PrePredicateFn`，检查已有提名节点上是否仍有正在退出的低优先级 Pod；随后排除 `UnschedulableAndUnresolvable` 等驱逐无法解决的节点，并结合 `PredicateForPreemptAction` 和 NodeShard 生成候选。受害者初筛、`PreemptableFn` 及 Job／任务排序规则保持不变。

单 Pod 计划成功后，两条路径都将操作合并到外层 `Statement`。跨 Job 路径要求发起 Job 通过 `JobPipelined` 后才 `Commit`，否则 `Discard`；同 Job 内路径在目标任务成功 Pipeline 后提交。开关只改变计划搜索方式，不改变提交条件；会话内的 `Evict` 也不会立即执行 API 驱逐。

#### 5.2 关闭时的顺序模拟

`normalPreempt` 先调用 `PrioritizeNodes`，用普通节点打分插件确定节点访问顺序；随后逐节点尝试：

1. 从节点收集受害候选 Pod，调用 `PreemptableFn`，并建立受害者优先队列。
2. 建立该节点的临时 `Statement`；先判断 Queue `Allocatable`、节点 `FutureIdle` 和普通 `PredicateFn` 是否已经允许目标 Pod 落位。
3. 若不可放置，按受害者顺序逐个调用 `Statement.Evict`。这会把会话中的任务改为 `Releasing`，更新节点资源与插件事件记账；每次操作后重新判断目标 Pod 是否可放置。
4. 第一个成功节点完成 `Pipeline` 后，节点操作合并到外层；失败节点的临时操作撤销，然后访问下一节点。

普通路径同样支持模拟、Predicate 检查和失败回滚。它先按普通节点得分排序，再选择第一个可行节点；受害者只累加，不回加，也不比较多个成功节点的驱逐成本。例如依次选入 A、B 后，即使 B 单独已足够，也可能同时保留 A、B 作为受害者。

#### 5.3 开启时的并行模拟与回加

`topologyAwarePreempt` 通过 `findCandidates`、`DryRunPreemption` 和 `SelectVictimsOnNode` 生成多个节点方案：

1. 随机确定候选节点的起始偏移；对每个被访问节点复制 `NodeInfo` 和目标任务的 `CycleState`，并行评估不同节点。
2. 在节点副本中通过相同的受害者回调和顺序逐个移除候选 Pod。每次移除先执行 `SimulateRemoveTaskFn`，再修改节点副本；用 `SimulateAllocatableFn`、`FutureIdle` 与 `SimulatePredicateFn` 判断是否已可放置，成功则停止继续移除。
3. 将已移除任务按原受害队列的逆序逐个回加（reprieve）。每次执行 `SimulateAddTaskFn`、恢复节点任务并重新校验；若仍可放置，保留该 Pod，若不可放置则再次移除，并保留为最终受害者。
4. 返回该节点的最终受害集合；积累足够成功节点后停止搜索，再通过 `SelectCandidate` 比较成功方案。
5. 只把获选节点的最终受害者写入真实会话的临时 `Statement`，并 Pipeline 目标任务，然后合并到外层提交协议。

回加是在副本中把受害任务恢复到原节点。节点设备记账也必须恢复，防止把依赖重新分配设备才能成立的方案误判为无需驱逐。当前 `predicates` 模拟增删会维护 `InterPodAffinity` 状态，模拟 Predicate 检查 Pod 亲和性和所请求设备；`capacity`、`proportion` 提供队列模拟回调。但专用模拟接口并未自动覆盖全部普通 `PredicateFn`，例如不能假设 `PodTopologySpread` 状态已同步。扩展插件需要逐项核对状态复制、增删回调和资源记账。 [Predicate 模拟实现](../../pkg/scheduler/plugins/predicates/predicates.go)、[NodeInfo 复制](../../pkg/scheduler/api/node_info.go)、[模拟回调调度](../../pkg/scheduler/framework/session_plugins.go)

`SelectCandidate` 依次比较受害 Pod 的最高优先级、优先级总和、Pod 数量，最后比较最高优先级受害者的运行时间。前三项越低越优先，因此不再按普通节点得分选择。虽然代码注释提到 PDB，默认评分列表实际不包含 PDB 违反数，`SelectVictimsOnNode` 中也保留了 PDB TODO。配置 `pdb` 插件的过滤作用，与 kube-scheduler 内建的 PDB 回加和评分机制不同。

两条路径的直接区别如下：

| 维度 | `false`：`normalPreempt` | `true`：`topologyAwarePreempt` |
| --- | --- | --- |
| 节点选择目标 | 普通节点评分后的第一个可行节点 | 成功候选中的受害者代价较低节点 |
| 节点评估 | 按评分顺序串行尝试 | 多节点并行模拟，受成功候选目标数限制 |
| 模拟状态 | 会话 `Statement`、`Releasing` 状态、事件记账与撤销 | 节点和 CycleState 副本，专用模拟增删与 Predicate 接口 |
| 受害者选择 | 顺序累加到目标 Pod 可放置 | 顺序移除后逆序回加，裁剪可保留的 Pod |
| Predicate | 每次模拟调用普通 `PredicateFn` | 每次副本变化调用已注册的 `SimulatePredicateFn` |
| 是否全局最优 | 否，取首个成功节点 | 否，候选搜索有界，节点内回加为贪心算法 |
| 是否改为 Gang 决策 | 仍是单 Pod，外层保留 Job Pipeline 提交条件 | 同左；不会引入 Safe／Whole 包或 HyperNode 域联合计划 |

例如一个节点无空闲资源，A 请求 2 CPU、B 请求 6 CPU，目标 Pod 需要 6 CPU，受害顺序是 A、B。普通路径移除 A 后仍不足，再移除 B，可能提交两个受害者；开启路径在回加 B 时失败，但回加 A 后目标仍可获得 6 CPU，最终只保留 B 为受害者。又如两个节点都可行，普通路径可能选得分更高但要驱逐优先级 90 Pod 的节点；开启路径可能选另一个只需驱逐优先级 10 Pod 的节点。例子只展示算法差异，实际还须通过 Queue、Predicate 和所有保护规则。

![图 4　同样的 6 核 CPU 缺口，旧 preempt 开启拓扑抢占后可通过回加保留任务 A](images/gang-aware-eviction/04-topology-switch.svg)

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

`enableTopologyAwarePreemption` 默认 `false`，其余示例值也是当前默认值。候选节点数为 N 时，成功方案的目标收集数为 `min(N, maxCandidateNodesAbsolute, max(floor(N × percentage / 100), minCandidateNodesAbsolute))`。该值限制成功方案数，不限制访问节点数；大量节点不可行时仍可能遍历全部候选节点。状态复制、模拟增删和回加检查会增加计算开销，应同时观察搜索耗时、候选成功率和实际受害 Pod 数。这些参数只控制旧 `preempt`。

### 6. Volcano、kube-scheduler 与 KAI Scheduler 的抢占和回收对比

#### 6.1 比较基线

Volcano 以本地提交 `f2b3a585a` 为基线。kube-scheduler 单 Pod 路径对照本仓库依赖的 **Kubernetes v1.36.1**，原生 PodGroup 路径对照 **v1.36.1 和 v1.37.0**。KAI Scheduler 固定在 **v0.19.1**（`45ceacd`），对比因资源不足而等待调度的工作负载。[Volcano 依赖版本](../../go.mod) · [KAI v0.19.1 发布记录](https://github.com/kai-scheduler/KAI-Scheduler/releases/tag/v0.19.1)

**Volcano 与 KAI 的动作对应关系。** 以下按调度器怎样选择被抢占者归类。同一个作业最终让出几个 Pod，取决于它的门槛、成员分布和可行的放置方案。

| 怎样选择被抢占者 | Volcano 同队列抢占 | KAI v0.19.1 同队列抢占 | Volcano 跨队列回收 | KAI v0.19.1 跨队列回收 |
| --- | --- | --- | --- | --- |
| 从候选节点的 Pod 列表中逐个选择 | `preempt` | 无对应的独立内置动作 | `reclaim` | 无对应的独立内置动作 |
| 按受害作业组织候选，再选择该作业可交出的成员 | `gangpreempt` | `preempt` | `gangreclaim` | `reclaim` |

Volcano 的传统动作可以通过 `gang` 插件检查受害 Job 的最低成员数，候选单位仍是单个 Pod。Volcano 的 Gang 动作在候选拓扑域内按受害 Job 构包。KAI 的两个动作从受害 PodGroup 队列中取组，再按组内门槛选成员。即使只驱逐一个 Pod，KAI 也经过这一步。[Volcano gang 回调](../../pkg/scheduler/plugins/gang/gang.go) · [Volcano 分包](../../pkg/scheduler/actions/utils/bundle.go) · [KAI 选择受害成员](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/common/solvers/pod_scenario_builder.go#L211-L216)

**八种机制的场景对照**

| 机制 | 适用场景 | 谁让出资源 | 何时执行驱逐 |
| --- | --- | --- | --- |
| Kubernetes Pod 抢占 | 单个高优先级 Pod 等待一个可用节点 | v1.36 默认路径在候选节点选择严格低优先级 Pod，模拟移除后尽量回加 | 找到能容纳发起 Pod 的节点方案。检查单 Pod 的放置条件 |
| Kubernetes PodGroup 抢占 | 原生分布式作业需在多个节点凑齐启动成员 | 从集群选择较低优先级单元。v1.37 受害组可声明 `single` 按成员中断，或 `all` 将已调度成员作为整体中断 | 组放置模拟满足调度策略。采用 Gang 策略时检查 `minCount` |
| Volcano `preempt` | 同队列关键作业插队，也支持同一 Job 内高优先级任务插队 | 每个目标 Pod 逐节点选择受害任务。典型 `priority` 配置在跨 Job 时比较 Job 优先级，同 Job 时比较任务优先级 | 跨 Job 累计模拟后检查 `JobPipelined`。同 Job 路径按目标任务成功 Pipeline 提交 |
| Volcano `reclaim` | 团队收回借给其他队列的份额 | 为每个目标 Pod，从其他可回收队列选择可抢占的 Running Pod。资格由队列份额决定 | 逐任务模拟，发起 Job 达到 `JobPipelined` 后提交 |
| Volcano `gangpreempt` | 同队列训练恢复、协同推理启动，需要控制对现有作业的中断 | 在候选 HyperNode 内，从严格低优先级的其他 Job 选 Safe／Whole 包，优先让富余成员退出 | 域内模拟多任务放置，发起 Job 达到 `JobPipelined` 后提交 |
| Volcano `gangreclaim` | 借用方在其他队列，归还份额时需考虑其 Gang 门槛和目标拓扑 | 在其他可回收队列中按份额规则筛选，按受害 Job 和拓扑域选 Safe／Whole 包，无严格低优先级要求 | 同样验证域内放置和 `JobPipelined`，另检查发起队列的回收资格 |
| KAI `preempt`（按受害 PodGroup 选成员） | 同一队列内，高优先级的单 Pod 或多成员作业需要资源 | 先选严格低优先级的可驱逐 PodGroup。单成员组可整组让出这一个 Pod，多成员组按门槛和中断策略选择成员 | 模拟后发起组满足门槛，且至少一个待调度任务获得放置方案，才提交 |
| KAI `reclaim`（按受害 PodGroup 选成员） | 同一调度分片内，团队需要取回被其他队列占用的份额 | 按队列份额筛选其他队列的受害 PodGroup，沿用上述组内成员选择规则 | 队列回收策略和放置模拟均通过，采用与 `preempt` 相同的组级成功条件 |

**路径与版本。** Kubernetes v1.37 的 `GenericWorkload` 为 Beta，默认关闭。启用后，声明 `spec.schedulingGroup.podGroupName` 的成员按原生 PodGroup 调度，组失败走组级抢占；普通 Pod 仍走单 Pod 路径，但选中 `all` 受害组时可能连带其他节点的成员。v1.36 使用独立的 `WorkloadAwarePreemption` 开关，组抢占不支持显式组拓扑约束。Volcano 则由调度器的 `actions` 选择机制。旧 `preempt` 的 `enableTopologyAwarePreemption` 改变逐节点搜索与回加算法，Gang 动作独立使用 HyperNode。[Kubernetes 单 Pod 抢占](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/) · [原生组抢占](https://kubernetes.io/docs/concepts/scheduling-eviction/workload-aware-preemption/) · [Volcano preempt](../../pkg/scheduler/actions/preempt/preempt.go)

**受害作业保护。** 原生 `single`／`all` 声明中断单位，`minCount` 是发起组的调度门槛。Volcano Safe／Whole 根据受害作业当前的成员、角色和就绪子组余量计算。Whole 只覆盖本域合格成员。旧 `preempt`／`reclaim` 启用相应 `gang` 回调时也可保护受害 Job 总成员数，角色与子组余量则由 Gang 动作的分包逻辑检查。[Kubernetes 组抢占](https://kubernetes.io/docs/concepts/scheduling-eviction/workload-aware-preemption/) · [Volcano gang 插件](../../pkg/scheduler/plugins/gang/gang.go) · [受害任务分包](../../pkg/scheduler/actions/utils/bundle.go)

#### 6.2 kube-scheduler 默认单 Pod 抢占流程

`DefaultPreemption` 是默认启用的 `PostFilter` 插件。常规调度找不到可行节点后，kube-scheduler 针对当前 Pod 评估抢占；Volcano 则在调度会话中执行抢占 action。 [默认插件配置](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/apis/config/v1/default_plugins.go)、[DefaultPreemption 实现](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

1. **检查发起资格和候选节点。** 检查 `preemptionPolicy=Never` 和提名节点上受害者的退出状态。仅评估状态为 `Unschedulable`、驱逐可能解决问题的节点。
2. **在节点副本中移除候选者。** 复制节点快照和 CycleState，移除该节点全部合格的低优先级 Pod，同时调用 `PreFilterExtensions.RemovePod`。移除后仍不能通过 `RunFilterPluginsWithNominatedPods`，则排除该节点。Volcano 开启拓扑抢占时采用逐个移除、可调度后提前停止的方式。
3. **回加并减少驱逐量。** 按是否违反 PDB 分组，先尝试保留可能违反 PDB 的 Pod，各组内优先保留重要 Pod。每次回加都调用 `PreFilterExtensions.AddPod` 和 Filter；无法回加的 Pod 进入受害集合，并统计 PDB 违反数。
4. **比较节点方案。** 从随机起点并行搜索，优先收集不违反 PDB 的方案，再依次比较 PDB 违反数、最高受害优先级、优先级总和、受害 Pod 数和运行时间。搜索有界，不保证全局最少驱逐。
5. **执行抢占并重新调度。** 对运行 Pod 设置抢占中断条件并请求删除；对框架内 Waiting／PreBind Pod 可取消等待或绑定。返回获选节点提名，等待资源释放后重新调度。默认单 Pod 路径没有 Volcano 的发起 Job `JobPipelined` 检查，提名也不保证最终绑定到该节点。 [评估器与候选排序](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/preemption.go)、[执行器](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/executor.go)

v1.36.1 的默认参数是 `minCandidateNodesPercentage=10`、`minCandidateNodesAbsolute=100`，没有 Volcano 的同名上限 `maxCandidateNodesAbsolute`。`SchedulerAsyncPreemption` 是默认开启的 Beta 特性：后台执行 API 请求，并通过 `PreEnqueue` 阻止正在执行抢占的 Pod 重复进入调度队列。候选节点的并行模拟和 API 请求的异步执行属于不同阶段。 [参数默认值](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/apis/config/v1/defaults.go)、[特性默认值](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/features/kube_features.go)

默认抢占尽量遵守 PDB；不存在不违反预算的可行方案时，仍可能驱逐。执行器不通过 Eviction API 原子预留 PDB 预算。默认单 Pod 路径只选择目标节点上的受害者，不会为节点 A 上的目标 Pod 另行驱逐节点 B 上造成反亲和冲突的 Pod。Gang 路径则可以为多个目标 Pod 生成跨节点计划。 [Kubernetes v1.36 抢占语义](https://v1-36.docs.kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/)

#### 6.3 默认单 Pod 路径与 Volcano 的对照表

| 维度 | Volcano `preempt` 关闭开关 | Volcano `preempt` 开启开关 | kube-scheduler v1.36.1 默认单 Pod 抢占 | Volcano Gang 动作 |
| --- | --- | --- | --- | --- |
| 入口 | 会话内 `preempt` action | 同左 | 常规调度失败后的 `DefaultPreemption.PostFilter` | `gangpreempt`／`gangreclaim` action |
| 发起搜索单位 | 单 Pod | 单 Pod | 单 Pod | Job 的目标任务集合 |
| 受害范围 | 同 Queue 其他 Job 或同 Job，由插件过滤 | 同左 | 目标节点上严格低优先级 Pod，无 Volcano Queue 边界 | 同 Queue 低优先级 Job，或跨 Queue 可回收 Job |
| 节点／域搜索 | 普通节点评分顺序，首个成功 | 节点副本并行搜索，按受害者代价比较成功方案 | 节点快照并行搜索，含 PDB 代价比较 | HyperNode 域梯度、包累加和域内多任务模拟调度 |
| 节点内模拟 | `Statement.Evict` 后检查普通 Predicate | 逐个模拟移除，满足后提前停止 | 先移除全部合格低优先级 Pod，再检查 Filter | 模拟所选 Safe／Whole 包并逐任务 Pipeline |
| 回加裁剪 | 无 | 对已移除 Pod 逆序回加 | 对全部潜在受害者按 PDB 与重要程度回加 | 当前没有同类逐 Pod 回加裁剪，Safe 包可能整包过量 |
| 状态更新接口 | 会话状态与分配／释放事件 | `Simulate*TaskFn`、`SimulatePredicateFn` | 框架 PreFilter 增删扩展与 Filter 链 | Statement、Job／子组门槛和普通 Predicate |
| PDB | 可配置 `pdb` 受害过滤 | 同左；没有内建违反数评分 | 回加顺序、候选收集与节点评分均识别违反数 | 本地基线未接入；社区修复后由 Unified 回调过滤 |
| 发起 Job 提交门槛 | 跨 Job 路径检查 `JobPipelined` | 同左 | 默认单 Pod 路径无此门槛 | 检查 `JobPipelined` |
| 受害 Gang 语义 | 可选旧 `gang` 回调保护总成员数 | 同左，开关本身不增加 Gang 包模型 | 默认单 Pod 路径不采用 Volcano Gang 门槛 | Safe／Whole 同时考虑 Job、角色与子组余量 |
| 网络拓扑 Job | 声明 `networkTopology` 时跳过 | 同左 | 不使用 Volcano HyperNode API | Job／SubJob HyperNode 域内联合模拟调度 |
| 跨 Queue 份额回收 | 由独立 `reclaim` 处理 | 同左，开关不影响 `reclaim` | 无 Volcano Queue／份额回收机制 | 由 `gangreclaim` 处理 |

`enableTopologyAwarePreemption=true` 使旧 `preempt` 采用副本模拟、受害者回加和多候选比较，算法结构更接近 kube-scheduler 默认抢占。两者在受害资格、移除顺序、PDB、插件覆盖和提交条件上仍不同。Gang 动作另有受害任务包和多任务计划，属于独立机制。

#### 6.4 kube-scheduler 原生 PodGroup 级抢占详解

##### 6.4.1 能力定位与版本

原生工作负载感知抢占（Workload-Aware Preemption，简称 WAP）支持按组申请资源，并按受害工作负载声明的中断粒度执行抢占。它可以跨节点选择受害者，在模拟确认发起组满足调度策略后才执行驱逐。Gang 的成功条件可以是 `minCount`，不要求调度全部期望副本，也不代表训练进程已完成通信初始化。

| 项目 | Kubernetes v1.36.1 | Kubernetes v1.37.0 |
| --- | --- | --- |
| 核心特性 | `WorkloadAwarePreemption`，Alpha，默认关闭；依赖 `GangScheduling`、`GenericWorkload` | 组调度与 WAP 收敛到 `GenericWorkload`，Beta，仍默认关闭 |
| 原生 API | `scheduling.k8s.io/v1alpha2` | 本节使用 `scheduling.k8s.io/v1beta1` PodGroup；不要直接复用 v1alpha2 字段写法 |
| 组级入口 | 组调度失败后调用 `runWorkloadAwarePreemption` | 组调度失败后运行 `PodGroupPostFilter` 插件链 |
| 发起者策略 | 从本次待调度成员 Pod 聚合 `preemptionPolicy` | 通过独立 Alpha 特性开关 `PodGroupPreemptionPolicy` 启用组级字段 |
| 受害者中断模式 | 字符串 `Pod`／`PodGroup` | 对象 `single: {}`／`all: {}` |
| 带组拓扑约束的抢占 | 显式拒绝 | 复用组放置算法验证约束；须启用 `TopologyAwareWorkloadScheduling`，该特性仍为默认关闭的 Alpha |
| 组层级 | 平铺 PodGroup | `CompositePodGroup` 可扩展为层级组，独立 Alpha，默认关闭 |

Kubernetes 原生 PodGroup 与 Volcano 的 `scheduling.volcano.sh` PodGroup 是不同 API。原生能力不自动转换 Volcano Job、Queue 配额或 HyperNode 配置。 [v1.36 特性定义](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/features/kube_features.go)、[v1.37 特性定义](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/features/kube_features.go)、[v1.36 API](https://github.com/kubernetes/kubernetes/blob/v1.36.1/staging/src/k8s.io/api/scheduling/v1alpha2/types.go)、[v1.37 API](https://github.com/kubernetes/kubernetes/blob/v1.37.0/staging/src/k8s.io/api/scheduling/v1beta1/types.go)

##### 6.4.2 成员关系与策略字段

| 声明 | 控制什么 | 不应混淆的语义 |
| --- | --- | --- |
| Pod 的 `spec.schedulingGroup.podGroupName` | 把成员 Pod 关联到同 namespace 的原生 PodGroup | 仅有一个同名 Volcano PodGroup 不会建立该原生关系 |
| `spec.schedulingPolicy.gang.minCount` | 发起组至少需要多少成员满足成组调度条件 | 它不是受害组“至少保留多少成员”的保护预算 |
| `spec.priorityClassName`／`priority` | 组的调度与抢占优先级 | 优先级数值通常由准入根据 PriorityClass 解析，不应手工绕过准入赋值 |
| `spec.disruptionMode` | 该组成为受害者时允许单成员还是整组中断 | 不是发起抢占的许可，也不是禁止该组被抢占的开关 |
| `spec.preemptionPolicy`（v1.37，需特性开关） | 该组是否允许主动抢占低优先级工作负载 | `Never` 限制发起者，不代表该组不能成为别人的受害者 |
| `spec.schedulingConstraints.topology` | 组放置需要满足的节点标签拓扑范围 | 与 Volcano HyperNode 的 API 和搜索方式不同 |

成员数量和放置可行性分别检查：`GangScheduling.PreEnqueue` 可等待至少 `minCount` 个成员创建；放置阶段及 Permit／PlacementFeasible 再检查足够成员能否调度。成员尚未创建足够时，抢占无法解决问题。 [v1.37 GangScheduling 插件](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/gangscheduling/gangscheduling.go)

v1.37 要求成员使用相同的 `schedulerName`，且成员优先级与根组一致。开启 `PodGroupPreemptionPolicy` 时，成员抢占策略须与根组一致；关闭时，成员策略也须彼此一致。因此该路径不支持通过不同成员优先级或抢占策略表达组内差异。 [`validatePodGroup`](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)

##### 6.4.3 与单 Pod 抢占的关系及路径选择

内置 `DefaultPreemption` 同时提供单 Pod 和 PodGroup 抢占入口。选择依据是**发起者的调度实体和对应特性开关**，与受害者最终退出一个 Pod 还是整个组无关。

**v1.37：先确定调度实体，再进入对应抢占扩展点。** 对常规待调度 Pod，启用 `GenericWorkload` 且设置 `spec.schedulingGroup.podGroupName` 后，队列按原生 PodGroup 聚合成员，生成 `QueuedPodGroupInfo`；普通 Pod 则生成 `QueuedPodInfo`。`ScheduleOne` 按实体类型分派至 `scheduleOnePodGroup` 或 `scheduleOnePod`。[队列成员判断与聚合](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/backend/queue/scheduling_queue.go)、[ScheduleOne 分派](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one.go)

| 调度实体 | 常规调度失败后的入口 | 内置抢占评估器 |
| --- | --- | --- |
| 单 Pod | `RunPostFilterPlugins` → `DefaultPreemption.PostFilter` | `Evaluator.Preempt`，为当前 Pod 搜索节点方案 |
| 原生 PodGroup | 组整体返回 `Unschedulable` → `RunPodGroupPostFilterPlugins` → `DefaultPreemption.PodGroupPostFilter` | `PodGroupEvaluator.Preempt`，为本次组调度生成资源获取计划 |

组调度仍会逐成员调用节点过滤和评分，但 CycleState 标记为组调度周期。成员失败时，`schedulingAlgorithm` 检查 `IsPodGroupSchedulingCycle()` 并跳过普通 `PostFilter`，由组周期末尾统一处理。组级抢占失败、被 `Never` 拒绝或缺少对应插件时，不会自动退回逐 Pod 抢占。只有组整体返回适用的失败状态才执行组级 PostFilter；成员不足而未入队、不可通过抢占解决的失败或内部错误，不等于触发抢占。[成员 PostFilter 跳过逻辑](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one.go)、[组级失败处理](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)、[两个插件入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

![图 5　kube-scheduler v1.37 按发起实体分派 Pod 和 PodGroup 抢占扩展点](images/gang-aware-eviction/05-native-routing.svg)

**v1.36：还由独立的 `WorkloadAwarePreemption` 开关控制。** 关闭 WAP 时，未受拓扑限制的成员可以执行普通 Pod `PostFilter`；开启 WAP 后，带 `schedulingGroup` 的成员会被 `DefaultPreemption.PostFilter` 显式跳过，由组调度失败后的 `runWorkloadAwarePreemption` 统一评估。v1.36 的组拓扑限制仍然适用。[成员级开关判断](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)、[组级调用条件](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/schedule_one_podgroup.go)

以下配置分别控制不同问题：

| 配置或条件 | 作用 |
| --- | --- |
| 原生组特性开关 + `spec.schedulingGroup.podGroupName` | 决定常规调度请求是否按原生组处理；仅创建同名组、添加普通标签或 Volcano 组注解不足以建立原生成员关系 |
| `minCount`、本次待处理成员数 | 决定组门槛和调度结果，不按数量切换抢占入口；v1.37 组内本次只剩一个 Pending 成员也仍走组路径 |
| `disruptionMode.single`／`all` | 决定该组成为受害者时按单成员还是整组处理，不选择发起者路径 |
| `preemptionPolicy` | 决定发起者是否有权抢占，不选择单 Pod 或组级算法 |
| `schedulerName` 和插件配置 | 决定由哪个 scheduler／profile 处理，以及是否提供对应抢占入口 |

启用原生组能力后，引用的 PodGroup 或层级祖先尚未被观察到时，v1.37 队列会等待相关对象，不会将成员降级为普通 Pod 调度。[缺失组对象的等待逻辑](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/backend/queue/scheduling_queue.go)

最后还需区分**发起粒度**与**受害粒度**：v1.37 的普通 Pod 发起者仍走单 Pod `PostFilter`，但可按受害原生组的 `single`／`all` 构造受害单元。一次单 Pod 请求可能导致整组成员退出，这并不表示发起者改走了 `PodGroupPostFilter`。[单 Pod 路径的组感知受害者](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

##### 6.4.4 架构与调用路径

```mermaid
flowchart TD
    A[控制器创建原生 PodGroup 和成员 Pod] --> B[组进入调度并尝试放置]
    B -->|成功| C[进入后续绑定流程]
    B -->|Unschedulable| D[DefaultPreemption 的组级入口]
    D --> E[PodGroupEvaluator 构造发起者和受害单元]
    E --> F[模拟移除受害者并调度发起组]
    F -->|失败| G[恢复模拟状态并等待重试]
    F -->|成功| H[按 PDB 与重要程度回加受害单元]
    H --> I[Executor 执行最终受害集合]
    I --> J[等待资源释放后重新调度发起组]
```

| 模块 | 责任 |
| --- | --- |
| `schedule_one_podgroup.go` | 组调度入口、成员一致性校验、试调度回调及结果分发；只在适用的调度失败状态调用组级抢占 |
| `DefaultPreemption.PodGroupPostFilter` | 接入调度框架，管理模拟快照的临时修改边界，再调用组级评估器 |
| `PodGroupEvaluator` | 发起资格、受害单元构造、移除模拟、回加裁剪与最终计划 |
| `domain`／`DomainVictim` | 表示搜索范围、受害者成员及其分布节点；原生组路径当前以整个集群为 domain |
| 组调度回调 | 在模拟状态下运行原生组放置算法，判断门槛及其他约束是否满足 |
| `Executor` | 发起真实的 Pod 抢占操作，处理异步执行、等待状态和错误重试 |

全局 domain 表示受害者搜索范围。发起组的放置仍须满足其拓扑约束，不能任意跨域分散部署。 [v1.37 组调度入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)、[插件入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)、[组评估器](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/podgrouppreemption.go)

##### 6.4.5 发起资格、优先级与受害者排序

发起者使用原生 PodGroup 优先级，受害单元的优先级必须严格更低。WAP 不提供 Volcano Queue 的跨队列份额回收；仅有份额不公平，不能抢占同优先级组。

v1.36 汇总本次待调度成员的 `preemptionPolicy`，任一成员为 `Never` 就拒绝本次组抢占。v1.37 开启 `PodGroupPreemptionPolicy` 后使用组级策略，并校验成员一致性；未设置字段时使用默认值。关闭该开关时仍检查成员策略。`Never` 组可以优先排队，但不能主动抢占其他工作负载。 [v1.36 发起者构造](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/types.go)、[v1.37 策略解析](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/types.go)

在合格受害候选之间，回加时优先保留更重要的单元。v1.37 依次比较优先级、类型（CompositePodGroup > PodGroup > 单 Pod）、同类型组的成员数和开始时间；同级组中更大、运行更久的组优先保留。该顺序只比较受害候选，不放宽“严格低于发起者”的资格要求。PDB 还会影响回加分组。 [v1.37 `MoreImportantVictim`](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/util.go)

##### 6.4.6 受害组的 `single` 与 `all`

| 受害者配置 | 候选与最终驱逐粒度 | 对业务的含义 |
| --- | --- | --- |
| v1.36 `Pod`；v1.37 `single: {}`，均为各版本默认模式 | 将成员作为独立 Pod 受害单元，按需移除与回加 | 可只让出部分成员，但不自动保证该受害组仍满足自己的 `minCount` |
| v1.36 `PodGroup`；v1.37 `all: {}` | 将快照中该组已调度、可能分布在不同节点的成员聚合为一个受害单元；按单元移除、回加与执行 | 避免只破坏一个必要成员却让其他成员继续占资源，但实际退出数量可能超过发起组的资源缺口 |

例如，低优先级训练组有 8 个已调度成员，新组只缺 2 个成员对应的资源。`all` 模式下若选中该组，会对受害单元中的 8 个成员发起抢占；`single` 可以只选部分成员，但不保证受害组仍满足自身最小运行数。`all` 不包含快照外的 Pending 副本，也不删除 PodGroup 或控制器，控制器仍可能重建成员。

原生 `all` 是整组中断策略；Volcano Whole Bundle 是按候选域和余量划分的任务包，不一定包含 Job 的全部 Pod。原生也没有完全对应 Volcano Safe 包的 Job、角色、子组余量模型。 [v1.36 单元构造](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/types.go)、[v1.37 跨节点受害单元构造](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/types.go)

##### 6.4.7 v1.36 的移除与重新试调度算法

1. 组调度失败后，调用方备份调度快照；`PodGroupEvaluator` 从集群节点构造受害单元，排除优先级不低于发起者的单元。
2. **只在模拟快照中**移除全部合格受害单元的成员，然后调用组调度回调。即使移除全部候选仍无法调度发起组，也不会执行本轮真实抢占。
3. 发起组可调度时，按 PDB 与重要程度排序受害单元，逐个把它们加回原节点。
4. 每回加一个单元，都**重新运行组调度算法**。发起组仍可调度，则保留这个受害单元；否则再次移除它，并加入最终受害集合。
5. 评估成功后将最终集合交给执行器；调用方恢复模拟快照。真实 Pod 请求的执行与快照撤销是不同阶段，恢复快照不会撤回已经发出的删除请求。

v1.36 每次回加都重新搜索发起组的放置方案。候选受害者越多，重复调度开销越大；算法仍为顺序回加的贪心搜索，不保证最少驱逐。 [v1.36 `PodGroupEvaluator`](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/framework/preemption/podgrouppreemption.go)、[快照备份与恢复](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/schedule_one_podgroup.go)

##### 6.4.8 v1.37 的固定放置方案与回加校验

v1.37 保留“先移除候选，再尽可能回加”的框架，但把主要计算改为：

1. `DefaultPreemption.PodGroupPostFilter` 通过可变快照接口隔离模拟期间的修改；构造全局 domain 和发起者，并检查 `Never`。
2. 若发起成员已有提名节点，且上面仍有低优先级 Pod 因抢占而退出，则优先返回已有提名，避免重复选择更多受害者。
3. 移除所有合格受害单元后，**只运行一次组放置算法**，记录各成功放置的目标 Pod 的节点和 CycleState；不能放置则终止评估。
4. 逐个回加受害单元的成员，同时为发起成员的 CycleState 调用 PreFilter AddPod 扩展；按原调度顺序，在已选节点运行 Filter，并记录前面成员的临时 Assume／Reserve 状态。
5. 所有相关放置仍可行，则保留回加单元；否则再次移除该单元并更新 PreFilter 状态。每轮都清理发起成员的临时 Assume／Reserve 结果。
6. 返回最终受害 Pod 集合和各发起成员的节点提名；评估期间的快照修改在结束快照修改时恢复。

v1.37 减少了重复搜索，但回加仅验证已选节点。即使换一组节点能够保留更多受害者，也未必重新搜索。因此模拟成功只说明已有方案可行，不代表中断成本最小。 [v1.37 组评估器](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/podgrouppreemption.go)、[mutation 边界](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

##### 6.4.9 PDB、执行与失败收敛

**PDB 影响回加顺序，但不是绝对禁止驱逐的条件。** 算法根据 `DisruptionsAllowed` 将受害单元分为违反和不违反预算两组，优先尝试保留可能违反预算的单元。组单元需要统计所有成员的影响；保留后若发起组不可调度，仍会将其作为受害者。`all` 不豁免 PDB，也不提供整组预算的原子预留。 [PDB 受害单元判断](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/util.go)

**评估成功后执行抢占，退出和绑定仍为异步过程。** 执行器对运行 Pod 设置 `DisruptionTarget` 并请求删除，对 Waiting／PreBind Pod 可取消等待或绑定。默认开启的 `SchedulerAsyncPreemption` 在后台执行请求，并跟踪发起组以避免重复进入；失败后任务重新入队。

**整组中断不保证多个 API 操作原子完成。** 不同成员可能在不同时间退出，也可能部分请求失败。发起组重新入队后，还要复核资源和组条件才能绑定。提名不是持久预留，恢复效果需要根据实际资源释放和应用运行结果判断。 [v1.37 执行器](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/executor.go)、[结果分发与重试](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)

##### 6.4.10 拓扑、普通 Pod 发起者与层级组

**v1.36 不支持带组拓扑约束的抢占。** `runWorkloadAwarePreemption` 遇到非空 `SchedulingConstraints.Topology` 时返回不支持，成员的默认单 Pod PostFilter 也跳过相关组。 [v1.36 组入口](https://github.com/kubernetes/kubernetes/blob/v1.36.1/pkg/scheduler/schedule_one_podgroup.go)

**v1.37 支持通过组放置回调检查拓扑。** 启用拓扑特性并配置约束后，移除受害者时运行组放置算法，回加时复核已选结果。平台仍需用节点标签及其他调度约束准确表达超节点通信边界、设备可用性和健康状态。 [v1.37 组放置入口](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/schedule_one_podgroup.go)、[拓扑插件注册](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/apis/config/v1/default_plugins.go)

**普通 Pod 抢占组成员的行为也依赖版本。** v1.36 默认单 Pod 抢占不使用原生受害组的组级 priority／disruption mode。v1.37 启用 `GenericWorkload` 后，普通 Pod 发起者也按受害组的中断粒度构造受害单元。部署时需要同时核对版本、发起路径和特性开关。 [v1.37 默认抢占实现](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/plugins/defaultpreemption/default_preemption.go)

**v1.37 可用 `CompositePodGroup` 表达层级工作负载。** 该特性需单独开启。根组可以发起抢占；构造受害单元时沿祖先查找最高的 `all` 组，将其子树内已调度成员合为一个单元。一次抢占可能影响多个叶子组和节点，适用于需要一起恢复的层级任务。 [层级受害单元构造](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/scheduler/framework/preemption/types.go)

##### 6.4.11 v1.37 最小配置示例

使用下例前，相关组件须开启 `GenericWorkload`，提供原生 PodGroup API，并保留 `DefaultPreemption` 的组级回调。拓扑、组级 `preemptionPolicy`、层级组需要各自的特性开关。本例仅演示基础 Gang 和受害组中断模式。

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

最后一段是成员 Pod 模板，需要通过控制器或分别创建请求生成至少两份，才能满足 `minCount=2`。`all` 控制该组成为受害者时的中断粒度。只有组调度因资源等可由抢占解决的问题失败，且存在合格低优先级受害者时，才会触发抢占。v1.36 需改用 v1alpha2 API、字符串 `PodGroup`，并开启该版本独立的 WAP 特性。

##### 6.4.12 与 Volcano Gang 抢占及热备快恢的关系

| 维度 | kube-scheduler 原生组路径 | Volcano 当前 Gang 动作 |
| --- | --- | --- |
| 发起者模型 | 原生 PodGroup／可选 CompositePodGroup，按组策略验证放置 | Job、角色、SubJob 门槛与目标任务集合 |
| 受害者粒度 | `single`／`all` 声明，按单 Pod、整组或层级子树处理 | 按域内候选和全局余量划分 Safe／Whole |
| 富余成员保护 | `minCount` 本身不构成受害组富余保护 | Safe 识别 Job、角色、子组余量；已低于 Job 门槛时有特殊规则 |
| 受害集合缩减 | 先移除，再回加；v1.36 重复试调度，v1.37 固定放置复核 | 逐包累加模拟调度，当前缺少等价的最终回加裁剪 |
| 拓扑 | v1.36 拒绝组拓扑抢占；v1.37 可结合原生组放置约束 | HyperNode 域梯度及域内多任务模拟调度 |
| 份额与隔离 | 没有 Volcano Queue 的 guarantee／deserved 回收关系 | `gangpreempt` 同 Queue 优先级；`gangreclaim` 跨 Queue 份额规则 |
| 成功结果 | 计划可行后执行受害集合，发起组重新调度；v1.37 返回逐 Pod 提名 | Job Pipeline 成功后提交 Statement，并保留节点与子组域提示 |

在热备复用场景中，应同时评估恢复请求的满足情况和借用作业的中断范围。WAP 通过 `single`／`all` 声明受害组中断粒度，Volcano 通过 Safe／Whole 识别余量和 Gang 影响。借用作业需要整体重建时可评估 `all`；允许独立成员退出时可评估 `single`。v1.37 原生组抢占还可结合拓扑放置，具体选择应基于受害作业的恢复方式和可接受损失。

两种机制都需要平台提供故障检测、替代任务创建、健康资源与超节点描述、热备借用规则和任务退出时限。能否触发抢占取决于恢复任务表示、组门槛和调度失败状态，局部补卡或扩容未必自动触发。98% 可用度应按完整恢复流程评估，重点统计指定拓扑内的资源获取时间和实际训练恢复时间。

#### 6.5 KAI Scheduler 与 Volcano 怎样选择被抢占的作业和 Pod

**按受害者选择单位，KAI v0.19.1 的 `preempt` 对应 Volcano 的 `gangpreempt`。** 两者都把同一受害作业的成员放在一起评估。这里的作业在 Volcano 中对应 `JobInfo`，在 KAI 中对应 PodGroup。Volcano 汇集候选域内各个 Job 的包，先尝试 Safe 包，再尝试 Whole 包。KAI 按受害作业队列取出一个 PodGroup，再计算该组可以交出的成员。[KAI 受害作业队列](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/preempt/preempt.go#L187-L219) · [KAI 组内成员选择](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/common/solvers/pod_scenario_builder.go#L211-L216) · [Volcano 域内候选构造](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)

##### 6.5.1 三种机制怎样筛选受害者

| 同队列抢占机制 | 候选从哪里来 | 怎样决定驱逐哪些成员 |
| --- | --- | --- |
| Volcano `preempt` | 逐节点收集可抢占的 Pod，交给 `Preemptable` 过滤，按 Pod 排序和试驱逐 | 启用旧 `gang` 回调时，它按所属 Job 的就绪数和 `MinAvailable` 限制可交出的 Pod 数。action 最终仍从节点的 Pod 列表中取受害者，没有按受害 Job 构造可整体选择的任务包。开启 `enableTopologyAwarePreemption` 会改变节点搜索和 Pod 回加，候选单位仍是 Pod。[节点选 Pod](../../pkg/scheduler/actions/preempt/preempt.go) · [旧 gang 回调](../../pkg/scheduler/plugins/gang/gang.go) |
| Volcano `gangpreempt` | 先在候选 HyperNode 内收集 Pod，再按受害 Job 归组 | 对每个受害 Job，按其作业、角色和就绪子组余量构造 Safe／Whole 包。在**同一候选域内**跨作业排序，Safe 包排在 Whole 包之前。允许 Whole 时，选择一个 Whole 包可能打破该作业的 Gang，包只覆盖本域合格成员。[域内分组与排序](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go) · [构包规则](../../pkg/scheduler/actions/utils/bundle.go) |
| KAI `preempt` | 筛出同队列、严格低优先级、可驱逐的受害 PodGroup，按受害作业队列取下一组 | `PopNextJob()` 取出受害作业，`GetTasksToEvict()` 再从该组选择成员。对普通可抢占作业，先找组内富余 Pod 或富余子组，耗尽余量后可将该作业全部活跃已分配成员列为候选。`semi-preemptible` 排除核心成员。这套顺序作用于**当前受害组内部**，不能据此推断所有作业的富余 Pod 都会先于任何刚性作业被选中。[取组后选成员](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/common/solvers/pod_scenario_builder.go#L211-L216) · [组内选择规则](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/api/podgroup_info/eviction_info.go) |

**同一个受害作业，三种结果。** 假设高优先级请求只缺一个 8 卡节点。唯一合格的低优先级作业有 4 个 Pod，各占一个节点，4 个必须一起运行。目标超节点 S 内只有其中 1 个，其余 3 个在域外。假定三条路径均已进入候选筛选，旧 `preempt` 的目标 Pod 通过节点亲和性限定到 S。

- Volcano `preempt` 在目标节点看到 1 个 Pod。若插件允许，可以只驱逐这 1 个，使受害作业剩下 3 个。若旧 `gang` 回调生效，因就绪数已等于 4，它会挡住这个候选。
- Volcano `gangpreempt` 识别出驱逐 S 内这 1 个 Pod 会打破该 Job 的门槛，将其归入 Whole。在 S 内尝试时，`allowWholeBundle=false` 会排除它，设为 `true` 时可选中这个仅含 1 个 Pod 的 Whole 包。域外 3 个成员不随该包驱逐。
- KAI `preempt` 看到一个没有富余成员的受害 PodGroup。若该组为 `preemptible`，整组 4 个成员可一起进入候选方案。若为 `semi-preemptible`，4 个都是核心，本组不提供候选。上游测试也覆盖了发起者只需 1 GPU、受害 Gang 的 2 个成员均被驱逐的情况。[整组抢占测试](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/integration_tests/preempt/preemptGang_test.go#L164-L220)

KAI 的 `NodeLocalGreedy` 和 `MultiNodeGang` 都从按作业组织的候选队列中取受害者，区别在于怎样组合节点方案。两者都保留受害组筛选。在这套内置 `preempt` 路径中，没有切换到“忽略受害作业、直接逐 Pod 选人”的模式。一次只驱逐一个 Pod，可能是受害组只有一个成员，也可能是多成员组本轮只交出一个富余成员。[节点内搜索](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/plugins/nodelocalgreedy/generator.go#L59-L74) · [多节点搜索](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/plugins/multinodegang/generator.go#L19-L38)

**发起方的 Gang 门槛单独检查。** 例如，新建普通 `batch/v1 Job` 的 `parallelism: 6` 默认允许副本逐个调度。在 Job 上设置 `kai.scheduler/batch-min-member: "4"`，从零启动时要为 4 个 Pod 找到位置，达标后第 5 个可单独争取资源。这只改变本轮需要放置的成员数，两次抢占都通过受害 PodGroup 选择可驱逐成员。KAI 还会排除与发起方 UID 相同的 PodGroup。[批作业配置示例](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/docs/batch/README.md) · [发起组任务数计算](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/api/podgroup_info/allocation_info.go#L272-L279) · [受害组过滤](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/preempt/preempt.go#L187-L215)

##### 6.5.2 哪些作业可以让出资源

| 场景 | KAI v0.19.1 的判定 | 对照 Volcano 和 kube-scheduler |
| --- | --- | --- |
| 同队列优先级抢占 | `preempt` 要求受害 PodGroup 的优先级严格低于发起组，有活跃的已分配成员，并通过受害者过滤。受保护的成员不能仅因优先级低就被选中 | KAI `preempt` 与 Volcano `gangpreempt` 都以其他作业为受害对象。Volcano 旧 `preempt` 还支持同一 Job 内任务抢占。原生 kube-scheduler 的优先级抢占没有这种 Queue 边界 |
| 跨队列份额回收 | `reclaim` 先检查发起组的回收资格，再按 `proportion` 策略验证候选。默认按公平份额或应得配额回收借用资源，作业优先级更高本身不足以跨队列驱逐 | 按受害者选择方式，KAI `reclaim` 对应 Volcano `gangreclaim`。Volcano 传统 `reclaim` 在其他可回收队列中逐 Pod 选受害者。kube-scheduler 的两条原生路径均不执行队列份额回收 |
| 低优先级队列仍在自身配额内 | KAI 默认保护配额内资源。分片显式启用 `proportion.queuePriorityInQuotaReclaim` 后，严格高优先级的队列可回收低优先级队列内的可驱逐成员，前提是回收后发起队列仍在自身应得配额内 | 这是 KAI 的可选队列策略。Volcano 的 `allowWholeBundle` 控制受害 Gang 的中断范围，不授予额外的跨队列回收权 |

例如，推理作业的优先级高于训练作业，但两者属于不同队列时，KAI 先看队列能否回收资源。如果训练队列仍在配额内、分片采用默认策略，推理作业仍须等待。[KAI preempt 候选过滤](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/preempt/preempt.go) · [KAI reclaim 入口](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/reclaim/reclaim.go) · [份额策略实现](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/plugins/proportion/reclaimable/strategies/strategies.go)

##### 6.5.3 允许驱逐一个 Pod、一个子组，还是整个作业

KAI 用 `minMember` 表示叶子组需要的 Pod 数，用 `minSubGroup` 表示父组需要多少个满足各自门槛的直接子组。普通 `preemptible` 作业已经按这两项门槛选择受害成员。`semi-preemptible` 额外保护最低运行规模，Alpha 状态仅指这项保护策略。受害作业可以在 `PodGroup.spec.preemptibility` 声明策略。省略时默认按 PriorityClass 值判定，低于 100 的作业可抢占，达到或超过 100 的作业受保护。[KAI PodGroup 字段定义](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/deployments/kai-scheduler/crds/scheduling.run.ai_podgroups.yaml) · [弹性作业配置示例](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/docs/elastic/README.md)

| 受害 PodGroup 策略 | KAI 如何选择成员 |
| --- | --- |
| `preemptible` | 在当前受害作业内，先尝试让叶子组交出超出门槛的单个 Pod。父组有多余的已满足子组时，可让出整个子组。没有弹性余量后，可以将该作业全部可驱逐的已分配成员作为候选 |
| `semi-preemptible`（Alpha） | 保护满足最低运行规模的核心集合，核心占用队列配额。已成组后，可先回收未成组且不占核心名额的子组成员，也可逐步回收弹性 Pod 或富余子组。没有整作业驱逐兜底。核心集合每轮重算，声明保护的是最低运行规模 |
| `non-preemptible` | 整个作业排除在这两个 action 的受害者之外 |

Volcano 的 Safe／Whole 根据**受害 Job 的余量和当前候选域**构包。`allowWholeBundle` 按 action 配置，Whole 仅覆盖本域合格成员。KAI 把“核心必须保留”声明在**单个受害作业**上，并按组树挑选成员。Kubernetes v1.37 的 `single`／`all` 同样由受害组声明，但表达的是中断单位。`single` 允许成员单独被驱逐，单凭 `minCount` 无法得到 KAI 半可抢占的核心保护。[KAI 受害成员选择](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/api/podgroup_info/eviction_info.go) · [Volcano 分包实现](../../pkg/scheduler/actions/utils/bundle.go) · [Kubernetes 组抢占](https://kubernetes.io/docs/concepts/scheduling-eviction/workload-aware-preemption/)

##### 6.5.4 热备复用时，能否在指定超节点取回 8 卡

沿用前文的单节点故障。恢复组可复用原超节点 S 内 31 个健康位置，还缺一个完整的 8 卡节点。S 中借用作业 A 有 5 个成员，B 有 4 个，两者最低运行规模都是 4。假设候选 Pod 各独占一个健康的 8 卡节点，恢复请求已进入相应的调度路径。

| 机制 | 该场景下可以预期的行为 |
| --- | --- |
| kube-scheduler | 单 Pod 路径可以为替代 Pod 找节点。若使用 v1.37 原生组抢占，`single` 允许从 A 或 B 选单个合格成员，B 的 `minCount=4` 本身不能保护这 4 个成员。若 B 声明 `all`，选中 B 会连带整组 |
| Volcano | 同队列用 `gangpreempt`，跨队列按份额用 `gangreclaim`。在上述健康状态下，A 的 1 个富余 Pod 可划入 Safe，B 的必要成员只能进入 Whole。若该 Safe 包已能补足 S 内缺口，调度器无需打破 B 的门槛 |
| KAI | 若 A、B 都声明 `semi-preemptible`、`minMember: 4`，A 的 1 个弹性 Pod 可作为受害者，B 没有候选成员。还要通过同队列优先级或跨队列份额检查。若 A 可让出的节点全部在域外，且 S 内只剩受保护成员，本轮不能靠驱逐 B 补卡 |

在 KAI 中，可将每个 32 Pod 亲和组建模为叶子 SubGroup，配置 `minMember: 32`，并用 `requiredTopologyLevel` 要求成员位于同一超节点层级。要回到**原超节点 S**，还需由已有成员的位置或节点选择条件限定 S。组内共域本身允许选择其他符合条件的超节点。[KAI 多层拓扑模型](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/docs/topology/multilevel.md) · [拓扑域过滤](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/plugins/topology/job_filtering.go)

KAI 的两个 action 用同一个 `JobSolver` 模拟驱逐和放置。放置过程逐层筛选候选节点集，失败后回滚。求解器只有在发起组满足 `IsGangSatisfied()` 且活跃使用的任务数确有增加时才返回成功，随后 action 提交 `Statement`。搜索受预算限制。Volcano 则逐域累加 Safe／Whole 包，在 `JobPipelined` 成立后提交。对两者而言，提交驱逐、替代 Pod 取得设备、训练恢复计算是三个独立的时间点。[KAI 求解器](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/common/solvers/job_solver.go) · [分组放置与回滚](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/common/allocate.go) · [回收失败时零驱逐的上游用例](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/actions/integration_tests/reclaim/reclaim_topology_test.go)

上述 8 卡示例比较的是调度策略。KAI v0.19.1 将 NVIDIA 和 AMD 的 GPU 扩展资源映射到内置 GPU 计量项。用于昇腾场景时，需要按实际 NPU 资源名验证节点适配和队列份额计量，再用故障恢复演练验证 98% 的可用度目标。[KAI 资源请求解析](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.19.1/pkg/scheduler/api/resource_info/resource_requirment.go)

## 第二部分：Gang 感知抢占的架构、实现与兼容性

### 设计背景

本设计面向分布式训练、协同推理等多任务协同运行的场景，重点评估受害作业的中断影响。传统动作已检查发起作业的 Gang 提交条件，但逐 Pod 选择受害者时，缺少统一的 Job、角色和子组影响模型。

第一部分的热备复用场景要求在指定超节点内及时取回资源，同时尽量保留借用作业的有效计算。Gang 感知抢占通过任务包表达不同中断影响；真实重算成本和最优受害者选择仍需演进。

### 产品定位与调度语义

`gangpreempt`、`gangreclaim` 在选择受害者时检查其 Gang 约束，适用于分布式训练、协同推理等负载。它们根据 Job、角色和子组门槛划分 Safe／Whole 包，再结合优先级、队列份额和拓扑生成调度计划。

后续产品目标是让 `gangpreempt` 成为同队列抢占的统一 action，承接普通单 Pod、独立副本和分布式作业，逐步替代 `preempt`。所有场景统一检查受害作业允许的中断范围。普通 Pod 和无显式网络拓扑的作业也应使用这一入口。全量替代的差距与验收条件见第三部分。

选择任务级还是 Gang 级路径，需要同时考虑发起者和受害者。即使发起者只有一个 Pod，也可能需要保护受害作业的 Gang；发起者是分布式作业时，传统动作也可检查其 Gang 提交条件。两个新动作由全局 `actions` 启用，目前没有按业务类型自动分流的机制。

### 能力目标与支持范围

本节分别列出已实现目标、当前职责范围和使用约束。兼容性缺口单独列出，避免与非目标混淆。非目标仅描述当前 action 的职责，不限制后续演进。

#### gangpreempt 的场景目标、非目标与约束

`gangpreempt` 面向同一队列内的优先级竞争。它既要判断高优先级作业能否在指定拓扑内启动或恢复，也要判断低优先级作业能让出哪些成员，以及让出后能否继续满足 Gang 门槛。

| 能力目标 | 业务场景与可观察结果 |
| --- | --- |
| 故障后取回指定超节点的热备 | 16,384 卡训练的一个亲和组丢失 1 个 8 卡 Pod。若原域能复用其余 31 个位置，恢复请求可从该域内借用资源的低优先级作业获取一个健康的 8 卡位置。若整组迁移，则须在同一目标域验证 32 个 Pod、共 256 卡能分别落位。 |
| 减少借用作业的连带停训 | 同域小作业 A 有 5 个就绪成员、最低 4 个，B 有 4 个、最低 4 个。若无更严格的角色或子组约束，且 A 的富余成员能补足缺口，优先驱逐 A 的 1 个成员。A、B 都保有最低运行规模。 |
| 为关键训练或协同推理成组获取资源 | 为训练 Worker 或协同推理组件模拟放置，检查节点、队列、拓扑和已声明的 Gang 门槛。若腾出资源后仍缺必要角色或无法在合法域放置，本轮撤销模拟驱逐。传统跨 Job `preempt` 也检查发起者门槛，这里的增量是同时评估受害作业及域内放置。 |
| 允许业务权衡恢复与中断 | 高优先级作业必须尽快启动时，可允许计划在 Safe 不足后尝试 Whole，接受部分受害作业中断。业务只接受 Safe 时可关闭 Whole，并接受恢复任务继续等待。 |

**非目标**

| 业务诉求 | 职责边界 |
| --- | --- |
| 跨团队归还队列份额 | 跨队列借用由 `gangreclaim` 按份额处理。同一 Job 内按任务优先级抢占目前由传统 `preempt` 处理，全量替代时需补齐，列入第三部分的兼容性缺口。 |
| 自动完成训练快恢或管理热备池 | 故障检测与隔离、选择重启整作业或仅恢复故障组、保留其他组、恢复检查点和通信，均由控制器或训练运行时负责。热备预留、借用准入和补足由平台管理。 |
| 承诺训练可用度、推理延迟或最优驱逐 | 98% 训练可用度、约 30% 热备利用效果是端到端业务指标。调度器只验证资源放置可行性，不保证恢复时限、最少受害作业、最少驱逐 Pod 或最低重算成本。 |

**能力约束**

| 约束项 | 对业务的影响 |
| --- | --- |
| 发起资格 | 需启用该 action。发起 Job 已进入调度、通过 `JobValid` 和 `JobStarving`，且有可处理的 Pending 任务。以 2,048 Pod 训练为例，仅按 `gang` 的饥饿判定，剩余 2,047 个就绪、无等待成员时，`minAvailable=2048` 会形成缺口，`minAvailable=2047` 则已达标。故障告警或推理扩容请求本身不会触发抢占。 |
| 受害资格 | 小任务须属于同队列、不同且严格低优先级的 Job。Pod 须为可抢占的 Bound／Running 任务，并通过作业属性与插件过滤。相同优先级、位于另一队列的作业或不可抢占任务均不能作为本动作的资源来源。 |
| 受害门槛 | 角色与子组保护依赖已声明且生效的约束。`allowWholeBundle` 默认开启。Whole 可能打破受害作业门槛，也可能只含该作业的部分成员。若受害 Job 原已低于总门槛，其域内候选按当前实现均归为 Safe。 |
| 拓扑与搜索范围 | 超节点边界、硬亲和和设备可用性须能被调度器识别。8 张卡分散在多台节点上无法承载一个 8 卡 Pod。每轮默认最多尝试 8 个候选域，按包累加，可能多驱逐，也可能错过其他可行方案。 |
| 提交和运行有时间差 | 发起 Job 达到 `JobPipelined` 才提交。受害 Pod 退出后，`allocate` 还需复核节点和域提名。批量驱逐、释放和绑定异步完成，提名不提供排他预留。 |
| 版本与插件 | 本地基线 `f2b3a585a` 的 Gang 路径未显式检查发起 Pod 的 `preemptionPolicy=Never`，旧 `pdb` 回调也不会自动生效。社区后续已适配 PDB，部署时需核对版本和插件。 |

实现依据见 [动作入口与提交](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)、[受害作业门槛](../../pkg/scheduler/actions/utils/bundle.go)、[域内放置模拟](../../pkg/scheduler/actions/utils/simulate.go) 和 [社区 PDB 适配 #6303](https://github.com/volcano-sh/volcano/pull/6303)。

#### 已实现的能力目标

| 编号 | 能力目标 | 当前支持方式与边界 |
| --- | --- | --- |
| G1 | 识别受害作业的 Gang 影响 | 按受害 Job 和拓扑域创建 Safe／Whole 包，检查 Job `MinAvailable`、角色 `TaskMinAvailable` 和子组 `MinSubJobs` 余量。角色、子组保护的适用条件见 C6。 |
| G2 | 优先选择中断影响较小的任务包 | Safe 始终先于 Whole；同类包再按 Job／Queue 顺序和资源收益比排序。`allowWholeBundle=false` 可禁用 Whole，但不保证中断作业数、重算量或驱逐 Pod 数最少。 |
| G3 | 支持同队列优先级抢占 | `gangpreempt` 只选择同 Queue、不同 Job、Job 优先级严格更低的受害者。可用于关键训练插队或恢复任务获取资源，但发起者仍须满足入口条件。 |
| G4 | 支持跨队列份额回收 | `gangreclaim` 从其他可回收 Queue 获取资源，检查发起队列 `Overused`／`Preemptive`，并调用已适配 Unified 的份额插件。不要求受害 Job 优先级更低。 |
| G5 | 验证拓扑域内的多任务放置 | 按 Job／SubJob HyperNode 梯度搜索，检查节点资源、Predicate、Queue `Allocatable` 和子组门槛。资源总量足够后，还须验证各任务能否放到具体节点。 |
| G6 | 满足发起作业提交条件后再驱逐 | 先模拟 `Evict` 和 `Pipeline`，失败回滚；恢复成功计划后，目标 Job 通过 `JobPipelined` 才提交。传统动作的跨 Job 路径也遵循这一原则。 |
| G7 | 接入统一过滤并传递放置计划 | `UnifiedEvictableFn` 执行已适配的保护和份额规则。目标节点提名及 SubJob 域提示供后续 `allocate` 复核使用，不构成持久资源预留。 |

#### 两个动作的差异

| 能力 | `gangpreempt` | `gangreclaim` |
| --- | --- | --- |
| 发起条件 | 有效、非 Pending 且 `JobStarving` 的 Job | 同左；发起队列还须未被判为 `Overused`，并通过 `Preemptive(queue, pending)` |
| 受害范围 | 同一 Queue、不同 Job、受害 Job 优先级严格更低 | 不同 Queue，且受害 Queue 为 `Reclaimable`；不以 Job 优先级作硬门槛 |
| 受害任务初筛 | `Bound` 或 `Running`、任务可抢占、Job 可抢占 | `Running`、任务可抢占、Job 可抢占 |
| 受害者顺序 | Safe 包先于 Whole 包；同类按逆向 Job 顺序，再按收益比和稳定排序键 | Safe 包先于 Whole 包；同类按 `VictimQueueOrderFn`，再按收益比和稳定排序键 |
| 插件过滤 | `EvictionKindGangPreempt` 的 `UnifiedEvictableFn` | `EvictionKindGangReclaim` 的 `UnifiedEvictableFn`，包括已接入插件的份额约束 |
| 共同结果 | 只有模拟满足 `JobPipelined` 后，才提交驱逐及 Pipeline，并记录目标节点与子组 HyperNode 提示 | 同左 |

两个动作共用 HyperNode 搜索、Predicate、Queue `Allocatable`、模拟回滚和 Whole 开关。无硬拓扑及硬 PodGroup 反亲和约束时，空候选梯度可回退到集群根域；存在任一类硬约束时不回退。 [`gangpreempt`](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)、[`gangreclaim`](../../pkg/scheduler/actions/gangreclaim/gangreclaim.go)、[域选择工具](../../pkg/scheduler/actions/utils/util.go)

例如，低优先级作业有 4 个运行任务，`minAvailable=2`。高优先级作业需要 2 个任务启动，且可以使用富余成员所在节点时，`gangpreempt` 可仅选 Safe，保留受害作业的门槛。没有富余成员时，默认继续尝试 Whole；禁用 Whole 后可能失败。`gangreclaim` 的包选择相同，但受害者来自其他 Queue，还须满足回收规则。

#### 与旧 `preempt` 的关系

`gangpreempt` 与 `preempt` 是两个独立 action，均处理同队列竞争，并通过 `Statement` 提交驱逐和 Pipeline。两者的搜索方式和受害者模型不同。

两者跨 Job 路径均检查发起 Job 的 Pipeline 条件。`gangpreempt` 新增的是按受害 Job 划分任务包，并比较 Gang 中断影响；默认允许 Whole，因此仍可能打破低优先级 Gang。

| 维度 | `preempt` | `gangpreempt` |
| --- | --- | --- |
| 发起作业搜索单位 | 依次处理 Pending 任务，尝试单节点落位；还有同一 Job 内的任务抢占路径 | 以目标 Job 为单位计算需求，在候选 HyperNode 内模拟调度足够任务 |
| 发起作业提交条件 | 跨 Job 路径须 `JobPipelined` 才提交；启用 `gang` Pipeline 回调时检查相关门槛 | 同样须目标 Job `JobPipelined` 才提交 |
| 受害者单位 | 节点上的单个任务，按受害任务队列逐个尝试到目标任务可放置 | 受害 Job 的 Safe、Whole 包，逐包累加并验证目标 Gang |
| 受害作业 Gang 影响 | 若启用旧 `gang` 受害者回调且结果生效，保护 Job 总 `minAvailable`；该回调未逐项检查角色与子组门槛 | 检查受害 Job、角色及子组余量，先选 Safe，再按开关考虑 Whole；已低于 Job 门槛时有特殊规则 |
| 插件接口 | `PreemptableFn` | `UnifiedEvictableFn` |
| 拓扑 | 当前代码跳过包含 `networkTopology` 的发起 Job，即使另有节点级拓扑抢占开关 | 使用 `PurposeEvict` 的 Job、SubJob HyperNode 梯度和域内模拟调度 |

旧 `preempt` 显式检查发起 Pod 的 `preemptionPolicy=Never`，当前 `gangpreempt` 没有同等检查。混配两个动作不会让旧动作替新动作执行该检查。 [`preempt.go`](../../pkg/scheduler/actions/preempt/preempt.go)、[`gangpreempt.go`](../../pkg/scheduler/actions/gangpreempt/gangpreempt.go)

##### 提交条件与受害作业影响

旧 `preempt` 的跨 Job 路径和 `reclaim` 先在 `Statement` 中模拟驱逐、目标放置，发起 Job 通过 `JobPipelined` 后才 `Commit`，否则 `Discard`。启用 `gang` Pipeline 回调时，该检查包含发起 Job 的 Gang 门槛。同 Job 内抢占是例外：目标任务成功 Pipeline 后即可提交，不再检查整个 Job。 [`preempt` 提交条件](../../pkg/scheduler/actions/preempt/preempt.go)、[`reclaim` 提交条件](../../pkg/scheduler/actions/reclaim/reclaim.go)、[`Statement` 实现](../../pkg/scheduler/framework/statement.go)

关键差别是受害者选择粒度。旧动作逐 Pod 为目标任务释放资源，可能从多个 Job 分散选择成员。启用旧 `gang` 的 `PreemptableFn`／`ReclaimableFn` 且过滤生效时，会保护受害 Job 总 `minAvailable`，但不逐项检查角色和子组门槛；未启用时也没有这项总数保护。旧路径还缺少 Gang 路径的 HyperNode 域内多任务模拟调度。 [`gang` 插件](../../pkg/scheduler/plugins/gang/gang.go)

例如，受害 Job 有 1 个 PS 和 3 个 Worker，Job `minAvailable=2`，两个角色各至少需要 1 个成员。旧 `gang` 受害者回调仅检查总数，可能允许驱逐唯一的 PS；发起 Job 通过提交检查后，受害 Job 虽保留 3 个 Pod，却失去必要角色。新包模型会将 PS 归入 Whole，优先选择 Safe 中的富余 Worker。默认仍可选择 Whole，区别在于显式识别了这类中断影响。

新动作在同一计划中处理目标任务、受害任务包和拓扑约束，先尝试 Safe，再按开关尝试 Whole。它改进了受害者影响评估和调度可行性验证；实际驱逐、释放资源及绑定仍可能失败，详见执行约束。

#### 与旧 `reclaim` 的关系

`gangreclaim` 与 `reclaim` 都按跨队列份额关系回收资源，主要差异是目标放置方式和受害者选择单位：

| 维度 | `reclaim` | `gangreclaim` |
| --- | --- | --- |
| 发起与成功条件 | 逐个 Pending Pod 找可放置节点，最终检查 Job Pipeline | 以目标 Job 的待启动集合和 Gang 门槛寻找域内整体可行计划 |
| 受害者选择 | 节点上的 Running 任务，调用 `ReclaimableFn` | 候选域内受害 Job 的 Safe／Whole 包，调用 `UnifiedEvictableFn` |
| 份额插件 | `proportion`、`capacity`、层级 `drf` 可通过旧回调过滤受害者 | 本基线中 `capacity` 提供 Unified 份额过滤；`proportion`、`drf` 未提供对应 Unified 受害者回调 |
| 发起者 `preemptionPolicy=Never` | 显式跳过该 Pod | 当前没有同等显式检查 |
| 拓扑 | 逐节点尝试目标任务，受已有 Predicate 与节点分片策略约束 | 按 Job／SubJob HyperNode 梯度搜索，再做域内模拟调度 |

两条回收路径均按份额规则执行，不固定要求受害者优先级更低，也都检查发起 Job 的 Pipeline 条件。`gangreclaim` 增加受害作业的 Gang 影响分类，但入口仍受 `JobStarving` 限制，不能直接覆盖所有扩容和局部故障恢复。

#### 新旧动作同时配置的影响

配置解析器按 `actions` 顺序加载动作，并在同一 `Session` 中依次执行。当前允许混配新旧动作，但没有统一的回退或路径选择协议。先执行的动作会改变任务状态、节点可用资源和队列份额。

- `preempt, gangpreempt`：若旧动作已经把目标 Job 推进到 Gang 门槛，`gangpreempt` 通常会因 `JobStarving` 不成立而跳过它。此时实际受害者由任务级路径决定，配置新动作并不保证采用 Gang 包选择和拓扑域模拟调度。若旧动作失败并撤销，后一个动作仍可能接手。
- `gangpreempt, preempt`：新动作先处理适用的目标 Job。旧动作随后仍会扫描当前会话，可能处理其他仍缺资源的 Job，且保留其 Job 内任务抢占路径；两个动作不会自动组成一个统一的受害者计划。
- 两种顺序都会让旧 `PreemptableFn` 与新 `UnifiedEvictableFn` 在同一调度周期内分别决策。若启用旧 `gang` 受害者回调，它倾向保护 `minAvailable`，而新动作默认可选 Whole 包；PDB 等仅实现旧回调的插件在本基线的新动作上也不会生效。结果取决于动作顺序及各自插件配置，排查和预测驱逐行为更困难。
- `reclaim` 与 `gangreclaim` 的顺序问题相同：旧动作按 Pod、`ReclaimableFn` 和单节点结果决策；新动作按包、`UnifiedEvictableFn` 和目标 Job 的域内计划决策。先运行者可能改变发起 Queue 的份额及受害任务状态，使后运行者跳过目标 Job 或重新选择其他受害者。

同一受害任务通常不会被后续动作重复选择，因为 `Statement.Evict` 已将其改为 `Releasing`，而候选筛选不包含该状态。但后续动作仍可选择其他受害者，两套策略并未合并。

需要使用 Gang 模型时，建议用 `gangpreempt` 替换 `preempt`，跨队列回收则用 `gangreclaim` 替换 `reclaim`。当前混配不保证统一的受害者选择、拓扑检查或插件保护。 [`scheduler/util.go`](../../pkg/scheduler/util.go)、[`scheduler/scheduler.go`](../../pkg/scheduler/scheduler.go)

### 当前非目标

| 编号 | 当前不负责或不承诺的目标 | 具体含义 |
| --- | --- | --- |
| N1 | 保证所有受害 Gang 保持就绪 | 默认允许 Whole，必要时可使受害作业失去 Gang 就绪条件。当前目标是识别影响并按策略选择，不是无条件保护所有 Gang。 |
| N2 | 管理受害 Job 的完整生命周期 | Whole 只包含本域候选任务。动作不负责清理域外全部成员、整组停止、保存检查点、重建和恢复执行。 |
| N3 | 独立完成故障恢复和热备管理 | 故障检测、故障卡隔离、替代任务创建、热备借用及补足由其他组件负责。两个动作仅提供资源获取环节，不独立承诺归还时限或 98% 可用度。 |
| N4 | 求解全局最优抢占方案 | 采用有界搜索和贪心模拟调度，不承诺最少 Pod、最少中断 Job、最低重算成本或最短恢复时间，也不保证找到全部可行解。 |
| N5 | 自动根据业务类型选择动作 | 当前由 `actions` 配置入口。后续同队列抢占统一收敛到 `gangpreempt`，按受害作业策略确定允许中断的范围。同 Job 内抢占和旧配置迁移属于替代目标的待补能力。 |
| N6 | 直接保障应用健康和无损中断 | Gang 门槛和 ROI 不直接表达推理 QPS、时延、健康容量、训练进度及检查点成本。请求排空、无损缩容和训练无损中断由业务机制负责。 |

### 能力约束

#### 发起者与资源关系约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C1 | 发起 Job 须通过入口检查 | Job 不能处于 Pending 状态（`IsPending()`），须通过 `JobValid`、存在所属队列且满足 `JobStarving`，工作表中还须有可处理的 Pending 任务。Job Pending 与 Pod Pending 不同；无有效 `JobStarving` 回调也不会发起抢占。 |
| C2 | 触发条件通常只覆盖总成员缺口 | `gang` 按 `ReadyTaskNum + WaitingTaskNum < MinAvailable` 判断。达到门槛后，即使有额外 Worker、推理副本或局部故障补卡需求，通常也不触发。已就绪 Job 的 Pending 收集分支不能绕过该入口。 |
| C3 | 优先级抢占与份额回收的范围不同 | `gangpreempt` 限同 Queue、不同 Job、严格更低 Job 优先级，不能用 Pod 优先级替代。`gangreclaim` 限其他 Queue，不要求低优先级；发起队列须未 `Overused` 且通过 `Preemptive`，受害队列须 `Reclaimable`。 |
| C4 | 受害任务须满足状态和可抢占属性 | `gangpreempt` 接受 `Bound`／`Running`，`gangreclaim` 仅接受 `Running`，均要求任务 `Preemptable`。PodGroup 显式设置可抢占属性时还检查 Job 属性；未设置时该辅助检查默认放行。插件可继续过滤。 |

#### Gang 影响模型约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C5 | Safe 只反映代码检查的门槛 | Safe 不保证应用健康或零损失。受害 Job 已低于总 `MinAvailable` 时，本域候选全部归为 Safe，因此 `allowWholeBundle=false` 也不能严格保证只回收健康作业的富余资源。 |
| C6 | 角色和子组保护依赖适用条件 | 仅在 `MinAvailable >= TaskMinAvailableTotal` 时检查角色余量。子组保护依赖 `MinSubJobs`、成员映射，以及 `SubJob.MinAvailable == len(SubJob.Tasks)` 的控制器约定。未声明的应用依赖不会被自动识别。 |
| C7 | 当前只处理平铺 SubJob | 已有 Job、角色和子组门槛检查及 HyperNode 放置；尚不支持任意多级组树的递归放置、递归受害者保护和逐层中断预算。 |
| C8 | 任务包可能超过实际资源缺口 | 每个受害 Job／域最多一个 Safe 和一个 Whole。过滤可缩小 Safe，Whole 须全部成员获准才保留。选择时不裁剪末包至最小集合，也不清理 Whole 域外的剩余成员。 |

#### 搜索、拓扑与需求约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C9 | 需求预检查可能过于保守 | 未 `JobReady` 时，`jobNeed` 汇总全部合格 Pending 任务的 `InitResreq`，可能大于最小启动需求，导致可行方案未进入模拟调度。已 `JobReady` 的分支只收集第一个有 Pending 的子组。 |
| C10 | 拓扑搜索依赖梯度和节点约束 | 需要 HyperNode／真实节点映射、Job／SubJob 的 `PurposeEvict` 梯度和 Predicate。有硬拓扑或硬 PodGroup 反亲和时，空梯度不回退根域；无这两类硬约束时可以回退。域内资源总量足够仍须逐任务检查。 |
| C11 | 搜索有预算且受顺序影响 | `maxDomains` 默认 8，非正值回退到 8。按域和包顺序累加，子组及节点使用贪心算法，接受第一个成功计划。不穷举包组合或比较全部成功域，因此失败不证明全局无解。 |
| C12 | 两个开关控制不同机制 | `allowWholeBundle` 由两个动作分别配置，默认 `true`；关闭后可能无法找到方案。`enableTopologyAwarePreemption` 仅控制旧 `preempt`，Gang 动作自行执行 HyperNode 域内模拟调度。 |

#### 插件、兼容性与执行约束

| 编号 | 约束项 | 当前实现及使用影响 |
| --- | --- | --- |
| C13 | 必须配置动作及所需插件 | 在 `actions` 中启用 Gang 动作，在 `tiers` 中提供排序、Gang 门槛、Predicate、节点打分和队列策略。门槛检查取决于实际启用的 `JobPipelined` 等回调。 |
| C14 | 旧接口和内置规则不自动继承 | 受害者过滤须适配 `UnifiedEvictableFn`。本地已接入 `gang`、`priority`、`conformance`、`capacity`；`proportion`、`drf` 只有旧受害者回调，但仍可能影响排序或发起准入。`gangpreempt` 也未保留旧动作“BestEffort 不抢占非 BestEffort”的显式初筛。 |
| C15 | Unified 的插件合并规则有限制 | 不使用旧 `enablePreemptable`／`enableReclaimable` 开关。某 tier 得到非空结果后跳过后续 tier；拒绝或交集为空时，后续插件或 tier 又可能给出候选。保护效果取决于具体组合，空结果不是全局硬拒绝。 |
| C16 | 跨队列回收缺少租户硬隔离 | 初筛只限制不同 Queue 和受害 Queue 可回收。`capacity` Unified 检查受害叶子队列 guarantee／deserved；`ancestorReclaimLevel` 不限制租户访问范围，严格隔离需要独立准入检查。 |
| C17 | 混配新旧动作没有统一决策规则 | 当前不校验互斥，也不按 Job 分流。旧动作先成功后，Gang 动作可能跳过该 Job。采用新模型时应替换对应旧动作，避免两种模型对同一资源范围分别决策。 |
| C18 | 本地事务不保证外部操作原子性 | 模拟失败可回滚，提交前检查 `JobPipelined`；真实驱逐、退出、释放和绑定仍为异步过程。`Commit` 的外部错误会记录日志，不保证整批全部成功或已发请求全部撤回。 |
| C19 | 提名需要复核且不持久 | `NominatedHyperNode` 仅在内存缓存保存，重启丢失。`allocate` 检查拓扑、节点提名、队列和 Predicate，失效时清理并回退。提名不提供排他占有或恢复时限保证。 |

#### 必须与非目标分开的实现缺口

- **发起者策略兼容性：**旧 `preempt`、`reclaim` 显式跳过 `preemptionPolicy=Never` Pod，两个 Gang 动作当前缺少同等检查。
- **PDB 版本兼容性：**本地 `pdb` 尚未实现 Unified 回调，已对照的社区版本通过 #6303 补齐。部署时须核对提交，并验证插件 tier 组合。 [#6303](https://github.com/volcano-sh/volcano/pull/6303)
- **跨 tier 强制保护：**Unified 没有“拒绝后不可再放行”的统一语义，需要独立的强制过滤阶段。
- **热备恢复规则：**当前缺少覆盖局部故障的独立触发、热备借用权限和资源归还时限，需要与故障控制器及热备管理配套建设。

`Never`、PDB 属于兼容性缺口；跨 tier 保护、租户隔离、受害影响上限属于策略完善；热备触发和归还时限属于业务扩展，应分别规划。

### 架构设计

![Volcano Gang 抢占与回收组件图，展示 PodGroup、缓存、两个 action 和插件的关系](images/gang-aware-eviction/12-volcano-scheduler-components.svg)

`gangpreempt` 抢占同队列低优先级作业，`gangreclaim` 按份额跨队列回收。两者共用以下机制。[Gang 驱逐实现 #5250](https://github.com/volcano-sh/volcano/pull/5250)

- **读取约束**。Session 从缓存快照读取 PodGroup 的 Gang 门槛、队列和拓扑信息。[字段映射](../../pkg/scheduler/api/job_info.go)
- **选择受害者**。按受害 Job 划分 Safe／Whole 包，优先选富余成员，再通过 `UnifiedEvictableFn` 过滤候选 Pod。[分包实现](../../pkg/scheduler/actions/utils/bundle.go) · [插件职责](#3-配合抢占的插件与接口)
- **提交驱逐**。模拟放置满足发起 Job 的 `JobPipelined` 条件后才提交。下一轮 `allocate` 复核提名，资源就绪后绑定。[跨周期提名 #5476](https://github.com/volcano-sh/volcano/pull/5476)

![图 6　Volcano 两个 Gang 动作在 Session 内共享候选域搜索、分包、过滤和放置模拟](images/gang-aware-eviction/06-scheduler-architecture.svg)

| 模块 | 职责 |
| --- | --- |
| [`actions/factory.go`](../../pkg/scheduler/actions/factory.go) | 注册 Gang 抢占与回收动作 |
| `gangpreempt`／`gangreclaim` | 检查发起资格、筛选候选受害者、确定包排序策略 |
| [`actions/utils/bundle.go`](../../pkg/scheduler/actions/utils/bundle.go) | 划分任务包、根据插件结果重建任务包、计算排序收益 |
| [`actions/utils/simulate.go`](../../pkg/scheduler/actions/utils/simulate.go) | 模拟驱逐与目标任务放置，生成操作计划 |
| [`framework/statement.go`](../../pkg/scheduler/framework/statement.go) | 记录、撤销、恢复和提交会话操作 |
| [`actions/allocate/allocate.go`](../../pkg/scheduler/actions/allocate/allocate.go) | 根据提名提示复核约束并分配资源 |

#### 数据与控制边界

- **调度会话：** `Session` 持有当前 Job、Queue、Node、HyperNode、真实节点映射及插件回调。模拟先临时改变会话状态，失败时通过 `Discard` 逆序撤销。
- **拓扑域：** `HyperNodeGradientForJobFn(job, root, PurposeEvict)` 给出 Job 候选域；硬拓扑或硬 PodGroup 反亲和下，`HyperNodeGradientForSubJobFn(subJob, jobDomain, PurposeEvict)` 再限定子组的合法域。每个候选域通过 `RealNodesList` 展开为实际节点。
- **受害者：** 每个候选域内按受害 Job 收集任务并创建包。候选任务是域内任务，GlobalRes 则用于估算打破整个受害 Job 的全局损失。
- **目标计划：** `BuildNominationPlanInDomain` 产出包含受害者 `Evict` 和目标任务 `Pipeline` 的 `Statement` 操作链，以及 `SubJobID -> HyperNode` 映射。返回前撤销模拟对会话的临时修改；调用方用 `RecoverOperations` 恢复成功计划。

### 概要流程

![Gang 抢占与回收决策图：比较两个 action 的候选规则，展开域内 Safe／Whole 分包、插件过滤、放置模拟和提交条件](images/gang-aware-eviction/13-gang-action-decisions.svg)

图中有两处 Gang 判断。选受害者时，检查受害 Job、角色和子组能让出多少成员。提交驱逐前，检查这些资源能否让发起 Job 在指定拓扑内达到 `JobPipelined`。资源总量足够才开始试放，节点或子组约束仍可能使方案失败。[分包实现](../../pkg/scheduler/actions/utils/bundle.go) · [放置模拟](../../pkg/scheduler/actions/utils/simulate.go)

1. 遍历会话 Job，跳过 Pending、`JobValid` 失败、队列不存在和非 `JobStarving` 的 Job；按 QueueOrder 和 JobOrder 建立待处理队列。
2. 收集目标 Pending 任务。已 `JobReady` 时取第一个有待处理任务的子组；尚未就绪时取工作表中所有合格 Pending 任务。跳过设置 SchedulingGates 或资源请求为空的任务。求和 `InitResreq` 得到 `jobNeed`。
3. 查询 `PurposeEvict` 梯度，按顺序尝试最多 `maxDomains` 个 HyperNode。每个域独立收集受害任务并建立包。
4. 将包第一次排序后展平为任务列表，对该域调用一次 `UnifiedEvictable`；按允许任务集合重建包，第二次排序，并按 `allowWholeBundle` 移除禁用的 Whole 包。
5. 逐包累加受害任务。当 `sum(Idle + Releasing) + sum(受害任务 Resreq)` 覆盖 `jobNeed` 时，调用模拟调度。总量检查仅用于决定何时开始模拟调度；最终成功取决于逐节点资源、Predicate、子组和 Job 的 Pipeline 检查。
6. 模拟调度成功时，将计划恢复到外层 `Statement`；只有目标 `JobPipelined` 才 `Commit`，否则 `Discard`。成功提交后记录指标并写入 SubJob 的 `NominatedHyperNode`。

### 详细设计

#### 1. 发起者与受害者准入

`gangpreempt` 检查同 Queue、不同 Job 和 `preemptorJob.Priority > victimJob.Priority`，受害状态为 `Bound`／`Running`。`gangreclaim` 检查不同 Queue 和 `Running` 状态，发起队列须未超用且通过 `Preemptive`，受害队列须可回收。两者均检查任务 `Preemptable`；PodGroup 显式配置可抢占属性时，再检查 Job 属性。之后调用插件过滤。

#### 2. 受害包划分

`CreateJobBundles` 先按任务优先级升序和 UID 排序，再以三个余量判定任务能否进入 Safe 包：

```text
jobSurplus       = ReadyTaskNum - MinAvailable
roleSurplus[r]    = roleReady[r] - TaskMinAvailable[r]
groupSurplus[g]   = readySubJobs[g] - MinSubJobs[g]
```

每加入一个 Safe 任务，就扣减相应余量。首次移除导致某子组不再 Ready 时，还扣减其所属组别的就绪子组余量。其余候选进入 Whole。若 Job 总计数原已低于 Gang 门槛，则本域候选全部归为 Safe：代码将其视为已经失去就绪状态。该模型依赖控制器维持 `subJob.MinAvailable == len(subJob.Tasks)`。

`Safe.LocalRes` 和 `Whole.LocalRes` 分别是包内任务的资源请求总量。`Safe.GlobalRes` 为零，`Whole.GlobalRes` 为受害 Job 全部任务的资源请求总量，用于估算中断成本；实际驱逐范围仍限于包内成员。

![图 7　一个 PS、三个 Worker 的运行作业如何划分 Safe 和 Whole 包](images/gang-aware-eviction/07-safe-whole.svg)

#### 3. 排序与插件过滤

![受害者选择时序：action 按受害 Job 分包并排序，Session 调用统一驱逐插件，action 重建并重排获准的候选包](images/gang-aware-eviction/14-victim-filter-sequence.svg)

两次排序依次比较包类型、Job／Queue 顺序、ROI 和稳定排序键。Safe 始终先于 Whole；同类包在 `gangpreempt` 中按逆向 `JobOrderFn`，在 `gangreclaim` 中按 `VictimQueueOrderFn` 排序。`ROI = localGain / globalCost` 仅计算目标请求的资源维度，各维 localGain 不超过目标需求。Safe 的 `GlobalRes` 为零，ROI 为正无穷。最后按 Job UID、首个任务 UID 等稳定排序。

第一次排序确定插件输入顺序。`UnifiedEvictable` 调用已注册的回调，在 tier 内合并结果，非空时不再执行后续 tier；空结果可能被后续回调重新放行，详见 C15。过滤后，Whole 仅在全部成员获准时保留；Safe 可缩小为获准成员，并重算 LocalRes。随后对重建的包再次排序。

本地已注册 Unified 的插件有四个：`gang` 放行候选，由包模型处理门槛；`priority` 检查 `gangpreempt` 的 Job 优先级，对 `gangreclaim` 不设该限制；`conformance` 排除系统关键 Pod 和 `kube-system` Pod；`capacity` 在 `gangreclaim` 中检查 guarantee、deserved，对 `gangpreempt` 放行。

#### 4. 拓扑域内模拟调度与事务

![图 8　候选超节点均有四张可用卡，节点间的分布决定两个 Worker 能否同时落位](images/gang-aware-eviction/08-domain-placement.svg)

![域内模拟时序：按子组试放，在成功时保存操作链，随后清理临时状态。在失败时撤销已模拟的操作并返回 action 重试](images/gang-aware-eviction/15-domain-trial-sequence.svg)

`BuildNominationPlanInDomain` 先用临时 `Statement` 将受害任务标记为 `Releasing`，再按工作表顺序模拟目标 SubJob。每个任务检查 Queue `Allocatable`、候选节点、PrePredicate 和抢占 Predicate，然后在满足 `Idle`／`FutureIdle` 条件的节点中评分并 `Pipeline`。子组须达到 `SubJobReady` 或 `SubJobPipelined`；累计达到 `JobPipelined` 后停止。

模拟失败时撤销相关子组和操作链。成功时保存操作链、撤销临时状态，再由外层 `Statement` 恢复计划。`Commit` 逐项发起驱逐，缓存更新将 Pipeline 状态发布为 Pod 节点提名；外部错误记录到日志，不保证 API 操作原子性。`ApplySubJobNominations` 随后写入域提示，并标记 Job 缓存需要回写。 [后续缓存更新](../../pkg/scheduler/cache/cache.go)

![图 9　从会话内模拟、撤销及恢复计划，到提交驱逐和下一轮分配的时序](images/gang-aware-eviction/09-commit-sequence.svg)

#### 5. 提名节点分配

![跨周期提名时序：本轮关会话时分别回写 SubJob 拓扑域和 Pod 节点提名，下一轮 allocate 复核后分配、等待或回退](images/gang-aware-eviction/16-nomination-handoff-sequence.svg)

提交驱逐后，`ApplySubJobNominations` 写入会话中的子组域并标记 Job 需要回写。关闭会话时，`JobUpdater` 将域提示同步到 SchedulerCache。目标 Pod 仍处于 Pipelined、带节点名且本次发生驱逐时，缓存按需发布 Pod 节点提名。下轮只有预计可用资源满足时继续 Pipeline，实际空闲资源足够且 Job 就绪后才提交分配。[会话回写](../../pkg/scheduler/framework/job_updater.go) · [提名生成](../../pkg/scheduler/api/job_info.go) · [分配路径](../../pkg/scheduler/actions/allocate/allocate.go)

下一轮 `allocate` 优先处理带 `NominatedHyperNode` 的 Job。快速路径检查拓扑域、各 Pending 任务的域内 `NominatedNodeName`、Queue 和 Predicate。任一检查失败即清理提示，回退常规分配。域提示只保存在 SchedulerCache 内存中，重启后无法继续使用该域提示。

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

`EvictionContext.Kind` 分别为 `EvictionKindGangPreempt`、`EvictionKindGangReclaim`。`Job` 是发起 Job，Gang 路径中的 `Task` 为空，`HyperNode` 是当前候选域。`HyperNodeGradientResult` 外层切片表示梯度顺序，内层保存同一梯度的候选域。 [`bundle.go`](../../pkg/scheduler/actions/utils/bundle.go)、[`api/types.go`](../../pkg/scheduler/api/types.go)

| 结构或字段 | 当前职责 |
| --- | --- |
| `JobInfo.MinAvailable`、`TaskMinAvailable`、`MinSubJobs` | Job、角色和子组门槛；用于 Safe 包划分与 Pipeline 判定 |
| `SubJobInfo.NominatedHyperNode` | 子组模拟成功后的拓扑域提示，仅保存在内存缓存中 |
| `TaskInfo.Pod.Status.NominatedNodeName` | 目标 Pod 的提名节点，供后续分配复核 |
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

还需在 `tiers` 中配置 `priority`、`gang`、`conformance`、`predicates`、`nodeorder`、`binpack` 等插件，并按队列方案配置 `capacity`。参数含义如下：

| 参数 | 默认值 | 作用 |
| --- | --- | --- |
| `maxDomains` | 8 | 限制候选域数量，非正值回退到 8 |
| `allowWholeBundle` | `true` | 是否允许选择 Whole；关闭后可能无法满足资源需求 |
| `allocate` 的 `predicateErrorCacheEnable` | `true` | Gang 模拟调度沿用此开关，控制 Predicate 错误缓存 |

`volcano_eviction_transactions_total{action="gangpreempt"}` 和 `{action="gangreclaim"}` 统计含至少一次驱逐操作的已提交事务，每个事务计一次。该指标不代表驱逐 Pod 数或实际删除成功数。排查还应结合 Evict 事件、目标 `NominatedNodeName`、PodGroup 状态和错误日志。单元测试覆盖分包、排序、过滤、回滚及提名，e2e 覆盖同队列抢占、跨队列回收、Safe／Whole 和拓扑场景。 [`test/e2e/gangevict`](../../test/e2e/gangevict/gangevict.go)

## 第三部分：Gang 级抢占待增加的能力

本部分以 `gangpreempt` 全量替代 `preempt` 为目标重新确定优先级。P0 是推荐所有现有用户迁移前的必要条件，P1 是扩大覆盖和改善运行效果的后续能力。P0 描述最终迁移门槛，具体开发顺序按后面的里程碑及依赖确定。以下为设计目标与验收建议，尚未据此修改调度器代码。

### 全量替代的目标与版本范围

`gangpreempt` 应成为通用的同队列抢占 action，支持单 Pod、独立副本和有成员依赖的作业。每次选择受害者都检查其所属作业、角色与子组。单成员作业可只交出一个 Pod，多成员作业按允许的中断范围交出富余成员或任务包。推荐迁移的前提是普通工作负载的启动成功率、受害者保护和调度开销均达到验收标准。

源码基线仍为本文第二部分使用的本地实现。2026 年 12 月 14 日另核对社区 `master` 提交 `8225ab76`，确认 PDB Unified 回调、先尝试 Idle／Releasing 资源的放置，以及包排序修复已在社区存在。这些改进需要随迁移版本交付。本文后面的缺口描述会区分本地代码和社区进展。[社区快照](https://github.com/volcano-sh/volcano/commit/8225ab762823a4f6a81b439e6c3a4803e5b9c5dd) · [社区抢占流程](https://github.com/volcano-sh/volcano/blob/8225ab762823a4f6a81b439e6c3a4803e5b9c5dd/pkg/scheduler/actions/gangpreempt/gangpreempt.go)

### 推荐所有用户迁移前的缺口

| 优先级 | 缺口 | 当前行为与迁移影响 | 必须达到的验收条件 |
| --- | --- | --- | --- |
| P0 | 目标任务集合过大 | 未就绪 Job 以全部合格 Pending 计算 `jobNeed`。4 个 Pending、最低启动 2 个时，只有 2 个位置也可能因需求预检查不通过而不试放 | 同一个必要目标集合贯穿资源计算、队列检查、模拟、提名和 `allocate`。支持补足最低门槛，也支持已达标后的增量目标 |
| P0 | 单 Pod 需求仍可能引起整 Safe 包驱逐 | 受害作业有 10 个富余 Pod，只需让出 1 个时，当前可选中整个 Safe 包。普通副本较多的工作负载会放大这一问题 | 保持受害 Job、角色、子组及插件约束，裁剪多余的 Safe 成员，重新试放验证。节点分布和反亲和会影响裁剪结果 |
| P0 | 受害作业保护默认值发生变化 | 旧 `gang.PreemptableFn` 生效时保护受害 Job 总门槛。新动作默认 `allowWholeBundle=true`，允许打破门槛。关闭 Whole 也不能完整表达“只动健康作业的富余”，已低于总门槛的 Job 可能被归为 Safe | Queue／受害 Job 可声明禁止驱逐、仅富余、允许打破 Gang。提交前复核完整受害集合。升级到新 action 时明确继承旧保护要求 |
| P0 | 发起资格和插件接口兼容 | 缺少 `preemptionPolicy=Never` 的显式检查，BestEffort 受害资格与旧路径有差异。`cdp`、`tdm`、`drf`、`extender` 等受害者回调没有接入 Unified，原来的 `enablePreemptable` 开关也不控制 Unified | 每种支持的旧插件配置都有迁移映射。策略拒绝不因 tier 组合而重新放行。自定义插件只实现旧回调时，迁移工具明确报告需要适配 |
| P0 | 同 Job 内任务抢占缺失 | 旧 `preempt` 有同 Job 内高优先级任务替换低优先级任务的路径，新动作直接排除本 Job。依赖这一行为的用户下掉旧动作后失去功能 | 新入口支持同 Job 内替换，检查替换后的 Job、角色和子组，而非仅检查删除成员后的中间状态。发起与受害任务的优先级及资格保持明确 |
| P0 | 排序与竞争规则无法完整承接旧配置 | 当前 Safe 固定先于 Whole，会先取较高优先级作业的富余成员。`gangpreempt` 在 action 内要求受害 Job 严格低优先级，旧动作可由插件决定资格，DRF 等既有配置不能仅靠迁移回调就等价 | 明确优先级抢占与公平性策略的支持范围。提供受害作业排序策略，任何排序均受统一的 Gang 影响上限约束。停止支持的旧策略必须在迁移中明确提示 |
| P0 | 普通工作负载与调度约束需完成迁移验收 | 平铺作业可使用默认 SubJob 和虚拟集群根域，已有无显式拓扑路径。新工作表过滤资源请求为空的任务，各模拟接口对亲和、设备和状态更新的覆盖也需逐项核对 | 单 Pod、普通 Job／Deployment、部分运行 Job、零请求及异构资源任务都能按明确语义处理。覆盖硬／软亲和、反亲和、拓扑分布、NodeShard、卷及设备。成功试放与真实分配使用一致的约束 |
| P0 | 驱逐等待与计划执行缺少完整闭环 | 旧动作有提名节点上的终止等待检查。Gang 路径的提名不构成排他预留，驱逐可能部分失败，旧计划还未落实时可能再次尝试其他受害者 | 等待已选受害者释放时，避免为同一缺口继续扩大驱逐。超时、驱逐失败、计划失效后可重规划。明确观测计划成功、驱逐成功和目标就绪的区别 |
| P0 | 通用抢占的成本与搜索质量需要验收 | 旧拓扑抢占可并行试节点、回加受害 Pod、比较成功候选。Gang 路径按域和包累加试放，接受第一个成功方案，仅有域数上限 | 对单 Pod 场景提供轻量实现，对 Gang 场景提供有界联合搜索。统计每次搜索的域、节点、包、试放次数及耗时，在 5,000 节点规模比较成功率、时延、CPU 和实际受害者数量 |
| P0 | 配置、监控与发布迁移未完成 | 旧 `preempt` 的参数、回调开关、事件原因和指标不能逐字搬到新 action，混配时也没有统一计划协议 | 提供可执行的配置迁移、插件兼容检查、告警和看板调整。分批启用新动作，有可用的版本回退方式，通过验收后再更新默认推荐 |

目标选择与提名的关联问题见 #5946。过量驱逐复现见 #5984，裁剪 PR #5995 在本次核对时仍未合并。可配置排序 PR #5953 同样未合并。PDB 回调已通过 #6303 合并，但仍要验证包过滤和累计预算，不能仅以回调已注册作为通过迁移验收的依据。[目标集合 #5946](https://github.com/volcano-sh/volcano/issues/5946) · [过量驱逐 #5984](https://github.com/volcano-sh/volcano/issues/5984) · [裁剪 PR #5995](https://github.com/volcano-sh/volcano/pull/5995) · [排序 PR #5953](https://github.com/volcano-sh/volcano/pull/5953) · [PDB PR #6303](https://github.com/volcano-sh/volcano/pull/6303)

同 Job 内替换、旧动作的 `Never` 检查、插件调用和提名等待规则见本地 `preempt`。目标集合、逐包试放和提名消费分别由三个不同位置处理，迁移时须一起验证。[旧 preempt](../../pkg/scheduler/actions/preempt/preempt.go) · [Gang 模拟](../../pkg/scheduler/actions/utils/simulate.go) · [提名分配](../../pkg/scheduler/actions/allocate/allocate.go) · [Unified 合并语义](../../pkg/scheduler/framework/session_plugins.go)

### 业务扩展与迁移验收

已达到 `minAvailable` 的作业能否继续触发抢占，取决于启用的 `JobStarving` 回调。`gang` 与 `priority` 的判定不同，旧动作也受该入口限制。下一代入口需明确启动、扩容和故障补位的目标及成功条件。更强的扩容和恢复触发属于覆盖扩展，已有插件配置能处理的场景则属于迁移回归。[gang 回调](../../pkg/scheduler/plugins/gang/gang.go) · [priority 回调](../../pkg/scheduler/plugins/priority/priority.go) · [回调组合](../../pkg/scheduler/framework/session_plugins.go)

| 阶段 | 验收场景 | 预期结果 |
| --- | --- | --- |
| 基础抢占 | 普通单 Pod 只缺一个位置，受害作业有多个富余成员 | 驱逐足以放置目标的合法子集，保留多余成员，使用根域即可运行 |
| 启动与增量 | 4 个 Pending、最低 2 个，只有 2 个合法位置。已启动作业另请求 1 个成员 | 启动计划使用 2 个必要成员。增量计划若获准，目标中只有本轮需增加的成员 |
| 保护兼容 | 受害作业恰好达到门槛，另有受 `Never`、PDB、冷却或自定义规则约束的请求 | 分别验证发起资格和受害者保护。旧配置的有效保护在迁移后继续生效 |
| 组内替换 | 同 Job 内高优先级必要角色替换低优先级富余成员 | 最终组、角色、子组和放置条件均满足时提交，失败时撤销模拟 |
| 异步故障 | 删除部分失败、退出较慢、提名节点故障、调度器重启 | 状态可恢复，重试不会无约束扩大受害集合，失败原因可定位 |
| 规模与质量 | 5,000 节点、多个队列、大量小作业与 16,384 卡训练共存 | 与旧动作比较端到端等待时间、成功率、受害作业数、Pod 数及调度器资源开销。指标阈值依据现网基线确定 |

P1 继续建设恢复任务显式触发、热备归属及借用规则、归还时限、推理健康容量、训练检查点成本和多级组树。16,384 卡训练的 98% 可用度仍按完整恢复链路验收。

本轮替代目标聚焦同队列 `preempt`。`reclaim` 的迁移需要单独验收 `proportion`、层级 DRF、租户边界和队列份额规则，再决定是否全部收敛到 `gangreclaim`。

![图 10　演进建议：故障恢复控制器、现有 Volcano 调度器与热备管理的职责和交互](images/gang-aware-eviction/10-recovery-architecture.svg)

### Gap 分类、追踪与版本管理

#### 管理层级与场景定义

用目标场景组织需求，用能力域归属 Gap，用里程碑安排交付。一个 Gap 可以服务多个场景，保留一条主记录，在场景验收清单中关联它。实现 PR 和测试用例放在该主记录下面。

| 层级 | 管理对象 | 需要记录的结果 |
| --- | --- | --- |
| 目标 | 通用抢占替代、万卡训练热备复用等最终结果 | 哪些用户可以迁移，哪些业务指标需要达到 |
| 场景 | 可执行的业务过程和故障过程 | 工作负载、配置、输入事件、预期驱逐集合和最终运行结果 |
| 能力 Gap | 阻碍一个或多个场景的具体差距 | 当前证据、目标行为、依赖、负责组件和验收条件 |
| 实现任务 | 设计、代码、上游适配和测试 | 关联 PR、目标分支、测试结果和交付版本 |
| 里程碑 | 一组可以共同交付的场景 | 进入条件、退出条件、遗留阻塞及验证证据 |

先维护以下场景清单。正向用例验证目标能取得资源，反向用例验证保护不允许时不会提交驱逐。

| 场景 | 目标结果 | 主要验收证据 |
| --- | --- | --- |
| 普通 Pod 与独立副本抢占 | 通过 `gangpreempt` 获取所需位置，受害作业有富余时只驱逐必要成员 | 单 Pod／普通 Job／Deployment 的驱逐 UID、落位节点、保护结果及等待时间 |
| Gang 启动与成员保护 | 补足发起组门槛，同时按受害组的 Job、角色和子组策略选择成员 | 4 个 Pending、最低 2 个的启动用例，以及 PS／Worker、Safe／Whole 保护用例 |
| 同 Job 内替换与已运行作业扩容 | 支持旧动作已有的组内替换，按明确目标增加副本 | 替换前后角色和组门槛、增量目标、失败回滚与实际驱逐集合 |
| 5,000 节点规模全量迁移 | 目标用户配置完成迁移，运行效果达到已约定基线 | 旧插件配置矩阵、回退演练、调度时延与 CPU、受害 Pod 数和作业数 |
| 16,384 卡训练故障后的热备复用 | 64 个亲和组，每组 32 Pod、每 Pod 8 卡。一个节点故障后，在合法拓扑内取得替代资源，完成整作业或故障组恢复 | 故障注入、资源获取和训练恢复耗时、借用作业中断范围、约 30% 热备的有效产出 |
| 跨队列份额回收 | 满足租户范围及份额规则，受害作业保护继续生效 | 同一回收场景的 `reclaim`／`gangreclaim` 对照、祖先队列边界与份额变动 |

最后一个场景单独管理回收能力。训练恢复若从同队列低优先级作业取得热备，依赖同队列抢占。若资源借给其他队列，再增加回收范围和份额能力的依赖。

#### 按能力域归属 Gap

每个 Gap 只指定一个主能力域，跨组件影响放入“涉及组件”字段。这样可以同时查看能力完整度和需要参与的组件。

| 能力域 | 管理的问题 | 主要涉及组件 |
| --- | --- | --- |
| 策略与保护 | 谁能发起、谁能被驱逐、允许多大中断、优先级与公平性规则 | action 准入、Unified、Queue／PodGroup 策略 |
| 兼容与通用负载 | 旧行为、插件及开关是否有明确承接，普通工作负载是否可用 | `preempt` 迁移、插件、Pod／Job 表示 |
| 计划与受害者选择 | 本轮需要放置谁、驱逐谁、能否减少多余驱逐 | 目标集合、Bundle、模拟、`allocate` 提名消费 |
| 拓扑与设备 | 模拟位置能否真正提供合法设备及通信拓扑 | HyperNode、Predicate、NodeShard、卷和设备插件 |
| 执行与恢复 | 计划怎样落实，等待、失败和重试怎样收敛 | Statement、SchedulerCache、Pod 删除、提名与绑定 |
| 性能与交付 | 搜索成本、可观测性、配置迁移与发布效果 | 搜索预算、metrics／events、配置与发布流程 |
| 业务恢复与服务保障 | 热备怎样借还，训练和推理怎样恢复有效工作 | 故障控制器、热备管理、训练运行时、服务控制器 |

同时记录 Gap 类型，可选“正确性修复、兼容性补齐、能力扩展、性能与交付验证”。这些类型帮助决定设计和测试方式。例如，需要精确目标集合既是计划能力问题，也是导致可行请求被拒绝的正确性问题。

#### Gap 初始登记表

以下编号是本文的追踪编号，后续可关联实际 Issue。表中的里程碑是建议归属，实施前仍需补充负责人和排期。M1 至 M4 推进通用替代，R1 与 R2 推进训练恢复。共同依赖只维护一次。

| 编号 | Gap | 主能力域 | 首次验收里程碑 |
| --- | --- | --- | --- |
| GAP-01 | `Never`、BestEffort 等发起资格与基础规则 | 策略与保护 | M1 |
| GAP-02 | 受害 Job／Queue 的中断上限和最终集合复核 | 策略与保护 | M1 |
| GAP-03 | 硬保护跨 tier 生效及累计预算校验 | 策略与保护 | M1 |
| GAP-04 | PDB、CDP、TDM、DRF、Extender、自定义回调和开关迁移 | 兼容与通用负载 | M1 验收基础插件，M3 完成目标兼容矩阵 |
| GAP-05 | 竞争资格、Safe 优先／优先级优先和公平性策略 | 策略与保护 | M1 明确默认语义，M3 完成旧策略承接 |
| GAP-06 | 同 Job 内高优先级任务替换 | 兼容与通用负载 | M3 |
| GAP-07 | 必要目标集合贯穿计算、模拟、提名和分配 | 计划与受害者选择 | M1 |
| GAP-08 | Safe 成员裁剪与具体节点上的可行性复核 | 计划与受害者选择 | M1 |
| GAP-09 | 单 Pod、普通 Job／Deployment、零请求等模型覆盖 | 兼容与通用负载 | M1 |
| GAP-10 | 亲和、拓扑分布、卷、NodeShard、设备约束一致 | 拓扑与设备 | M1 验收基础约束，M2 完成目标环境覆盖 |
| GAP-11 | 等待资源释放及同一需求的重复抢占控制 | 执行与恢复 | M2 |
| GAP-12 | 部分失败、超时、提名失效和重启后的恢复 | 执行与恢复 | M2 |
| GAP-13 | 计划、驱逐、释放、落位、Job 就绪的全流程观测 | 性能与交付 | M1 提供诊断，M2 完成故障观测 |
| GAP-14 | 轻量处理、搜索预算及 5,000 节点性能验收 | 性能与交付 | M2 建立基线，M4 完成规模验收 |
| GAP-15 | 包回加、多成功域比较和受害成本优化 | 计划与受害者选择 | M4 按结果补齐，后续持续优化 |
| GAP-16 | 配置迁移、旧参数映射、分批发布和回退 | 性能与交付 | M3 完成工具，M4 验收发布 |
| GAP-17 | 已运行作业的增量目标及扩容触发 | 计划与受害者选择 | M3 验收旧场景，扩展目标另排版本 |
| GAP-18 | 故障补位请求及恢复范围表达 | 业务恢复与服务保障 | R1 |
| GAP-19 | 热备归属、借用资格、退出能力和归还规则 | 业务恢复与服务保障 | R1 |
| GAP-20 | 故障资源隔离和超节点健康容量同步 | 拓扑与设备 | R1 |
| GAP-21 | 控制器与训练运行时的恢复配合及可用度验收 | 业务恢复与服务保障 | R2 |
| GAP-22 | 跨队列份额、租户范围和旧回收插件迁移 | 策略与保护 | 独立回收里程碑；跨队列热备需要时纳入 R1 |
| GAP-23 | 推理最低健康容量、并发驱逐量和流量恢复 | 业务恢复与服务保障 | 按推理场景建立里程碑 |
| GAP-24 | 检查点、重算成本和真实中断成本排序 | 业务恢复与服务保障 | 基础恢复验收后迭代 |

GAP-04 应按插件拆实现子任务，并分别记录目标版本。例如，上游 PDB 回调已经合并，可进入产品集成与场景验收，其余尚未适配的插件继续实现。GAP-10 同样按实际环境拆设备和约束子任务，保留统一的模拟／分配一致性标准。

安排实现和联合验收时，先维护以下关键依赖。涉及较大条目时，依赖到具体配置或设备子任务，便于按场景推进。

| 待交付能力 | 需要共同具备的依赖 | 对应的联合验收 |
| --- | --- | --- |
| Safe 裁剪 GAP-08 | 保护范围 GAP-02、硬过滤 GAP-03、目标集合 GAP-07、放置约束 GAP-10 | 裁剪后受害者仍符合保护规则，目标仍能真实落位 |
| 同 Job 内替换 GAP-06 | 替换语义 GAP-02、目标集合 GAP-07、放置约束 GAP-10 | 以最终替换结果检查门槛，避免中间状态使合法方案被拒绝 |
| 异常恢复 GAP-12 | 等待与重试控制 GAP-11、流程观测 GAP-13 | 驱逐部分失败或退出较慢时，可以追踪同一请求并重新规划 |
| 推荐全量迁移 M4 | M1、M2、M3 的兼容、正确性和执行验收，以及规模与发布 GAP-14／GAP-16 | 对目标用户支持的配置逐项验证，完成规模验收和回退演练 |
| 热备训练恢复 R2 | R1 的请求、借还与健康信息，以及训练恢复 GAP-21 | 从故障注入追踪到训练重新推进计算，再评估可用度与热备产出 |

#### 里程碑和依赖顺序

| 里程碑 | 交付范围 | 退出条件 |
| --- | --- | --- |
| M1 基础场景可用 | 普通负载、最小 Gang 启动、基本受害保护、目标集合和 Safe 裁剪 | 约定的正反用例通过，能够解释实际受害集合和目标位置。保护规则不因插件组合失效 |
| M2 拓扑与异常可收敛 | 目标环境的拓扑／设备、退出等待、失败重试、观测和性能基线 | 故障注入后能恢复或返回明确阻塞原因。已有计划等待期间能控制新增驱逐，模拟与实际分配一致 |
| M3 旧场景可迁移 | 目标用户的插件矩阵、同 Job 内替换、已有增量场景、配置映射 | 旧用户场景逐项通过。每个迁移群体都有兼容说明、目标配置和可执行回退流程 |
| M4 推荐全量替代 | M1 至 M3 的能力、5,000 节点规模与分批发布 | 全部目标兼容场景通过，规模指标达到事先约定的门槛，分批运行与回退演练通过，再更新默认推荐 |
| R1 热备取回可验证 | 在 M1 基础上接入恢复请求、热备规则和健康拓扑，并复用 M2 的执行能力 | 指定超节点内能取回合法资源，受害集合符合保护规则，两种恢复范围均有可执行验证 |
| R2 训练恢复达到业务目标 | R1 加训练控制器／运行时恢复和持续故障演练 | 按既定口径评估 98% 可用度、故障恢复耗时，以及约 30% 热备借用的有效产出和中断成本 |

M1 后可推进 M2、M3 和 R1 各自的准备工作。R1 退出前还需完成 GAP-10 至 GAP-14 中训练试点所依赖的约束、执行和观测子任务。M4 依赖 M2 与 M3 的退出条件，R2 依赖 R1 和恢复链路验证。训练业务可以先在已验收的配置范围试点，同时继续推进普通用户迁移。

每个里程碑至少保留“计划进入版本、实际验证版本、完成场景、待完成场景、阻塞 Gap、验收证据”。P0 表示阻塞最终全量推荐，进入某一迭代还要同时满足前置依赖，并说明本次要解锁哪个场景。

#### 单项 Gap 的记录模板

| 字段 | 填写要求 |
| --- | --- |
| 编号与名称 | 使用稳定编号，名称描述可观察的问题，例如“Safe 包使单 Pod 需求驱逐全部富余成员” |
| 主能力域与类型 | 一个主能力域，记录是修复、兼容、扩展还是验证工作 |
| 受影响场景与范围 | 关联场景，注明作用于 `gangpreempt`、共用逻辑、`gangreclaim` 或平台组件 |
| 证据与版本 | 可复现输入、当前行为、代码／Issue 链接、本地与上游提交、最后核对日期 |
| 目标行为与验收 | 给出预期驱逐集合、目标状态、反向用例、故障用例，必要时增加性能指标 |
| 依赖与负责组件 | 前置 Gap、影响的 action／framework／cache／allocate／插件或外部控制器 |
| 负责人和里程碑 | 明确跟进人、首次验收里程碑及最终交付版本 |
| 上游进展 | 相关 Issue／PR 的实际状态，单独记录合入提交 |
| 产品交付状态 | 待澄清 → 待设计 → 待实现 → 实现中 → 待集成 → 待场景验收 → 已验收 → 已发布 |
| 验收证据与遗留限制 | 测试报告、故障记录、监控结果、配置范围及未覆盖的条件 |

例如，GAP-08 关联普通副本抢占、Gang 启动和训练补位。用受害作业 11 个同构 Pod、最低 1 个、目标仅缺 1 个位置且该成员的位置满足要求的用例，验证只驱逐必要的 1 个。再将受害成员分布到多个节点，验证裁剪后的集合仍能放下目标。关联 #5984／#5995，集成与测评负责人、版本和完成状态在实际安排后填写。

算法优化 GAP-15 根据 M4 的成功率和中断成本结果安排。若达到已约定指标，剩余优化继续进入后续版本。普通 Gang 保护、精确需求和执行正确性则直接进入对应里程碑的退出条件。R2 开始评估前，记录 98% 可用度和热备有效利用的统计口径、统计窗口与故障样本，使验收数据能够重复对照。

#### 日常推进和验收闭环

1. 新发现的问题先关联目标场景，补复现输入和版本证据，确认现有 Gap 是否已经覆盖，再新增或关联记录。
2. 规划迭代时，先解决会放宽保护或破坏状态一致性的问题，再处理当前里程碑的阻塞及其前置依赖。把同 Job 内替换等后续兼容任务保留在对应里程碑。
3. 每次评审更新依赖、负责人、实际分支及上游进展。按“目标场景还缺什么”查看进度，也按能力域查看共用能力是否有重复建设。
4. PR 合并后记录提交和版本，继续完成产品集成、场景测试与故障注入。上游合并状态与产品交付状态分别维护。
5. 里程碑验收时逐项检查场景清单、指标和配置范围。缺口关闭后保留证据及限制，后续发现回归时关联原记录。

上述表格可直接映射到现有 Issue／项目看板。当前文档提供初始分类、依赖和验收模型，负责人、发布版本及实际完成状态由项目安排后补齐。

### 策略边界的设计细化

1. **建立统一入口与迁移配置。** 用 `gangpreempt` 承接同队列抢占，在同一个入口按受害作业规则选成员。已有集群分批迁移，补齐插件和参数映射，识别同时配置新旧动作的冲突。
2. **补齐基础策略。** 为 Gang 动作增加发起 Pod `preemptionPolicy=Never` 检查，并逐项适配 PDB、关键 Pod、队列隔离、设备和冷却保护。本地缺少 PDB `UnifiedEvictableFn`，社区 #6303 已补齐，部署时按实际提交核对。 [#6303](https://github.com/volcano-sh/volcano/pull/6303)
3. **单独检查租户回收范围。** Queue 可回收或份额超用，不代表允许跨租户驱逐。先确定允许回收的 Queue 子树或共同祖先，再执行份额检查和排序。#5964 记录了层级队列边界缺失的场景。 [#5964](https://github.com/volcano-sh/volcano/issues/5964)

#### 策略边界的判定对象与执行顺序

策略输入包括发起 Job、目标 Pod 集合、受害 Job／Pod、双方 Queue 和候选拓扑域。建议按以下顺序检查；任何强制拒绝都应在后续阶段保持有效。

1. **确定操作与目标。** 同队列优先级竞争进入统一抢占入口，跨队列按份额回收进入回收入口。显式确定本轮是启动、扩容、故障补位还是同 Job 内替换，并生成目标任务集合。
2. **检查发起资格。** 检查 Job、目标任务、`JobStarving` 或新增的扩容条件。建议目标集合包含 `preemptionPolicy=Never` Pod 时拒绝该计划；以后可重新选择不含该 Pod、仍满足门槛的集合。当前 Gang 动作尚未实现此规则。
3. **检查队列范围和份额。** `gangpreempt` 限同队列低优先级 Job；`gangreclaim` 限其他可回收队列，并检查发起资格、guarantee 和 deserved。回收不要求低优先级，因此高优先级 Job 也可能被回收。租户范围须独立检查。
4. **执行受害者强制保护。** 检查任务和 PodGroup 可抢占属性、系统关键 Pod、Queue 访问范围及受害 Job 的 Gang 影响上限。后续评分、Whole 开关和插件均不得放宽结果。
5. **应用中断约束和排序偏好。** 对剩余候选应用 PDB、Safe／Whole、Queue 顺序、优先级和 ROI。Kubernetes 原生 PDB 为尽力遵守；严格健康容量下限需要独立保护规则。 [Kubernetes 抢占与 PDB 说明](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/)
6. **验证并提交。** 在允许的域中检查 Predicate、设备和 Gang 门槛，计划成功后才驱逐。驱逐失败或提名失效时记录原因并重试或回退。

下表把本基线已经执行的规则与需要收紧的边界分开：

| 策略项 | 当前实现 | 建议规则 |
| --- | --- | --- |
| 动作路径选择 | `actions` 全局有序执行；新旧动作可同时加载 | 同队列抢占收敛到 `gangpreempt`，同一需求只生成一个计划。配置检查识别两个抢占动作同时作用的风险 |
| `preemptionPolicy=Never` | 旧动作检查；两个 Gang 动作没有同等检查 | 对本次目标集合执行发起者强制准入检查 |
| 同队列优先级 | `gangpreempt` 在动作内要求目标 Job 优先级严格更高 | 保持硬门槛，且与插件过滤顺序无关 |
| 跨队列份额 | `gangreclaim` 检查 `Overused`、`Preemptive`、受害 Queue 的 `Reclaimable`；`capacity` 可检查 guarantee、deserved | 分别检查队列回收范围和份额条件；回收不要求受害者低优先级 |
| 受害 Gang 保护 | 显式 `preemptable=false` 可阻止选择；`allowWholeBundle=true` 是动作级默认值 | 受害 Job 或 Queue 可设置不得驱逐、仅可取富余、允许打破 Gang 的上限，动作配置不得扩大该上限 |
| 插件组合 | `UnifiedEvictable` 在同 tier 求交集；一个 tier 返回空后，后续 tier 仍可给出候选者 | 系统关键 Pod、租户隔离等强制准入检查应跨所有 tier 生效，拒绝不能被后续 tier 重新放行 |
| PDB | 本基线的 PDB 插件只注册旧回调；社区后续已合并 Gang 回调修复 | 对已部署版本检查回调是否生效；说明默认是尽力避免违反 PDB，严格服务可用性另设策略 |

#### 策略模型与权限合成（建议方案）

建议分别定义以下策略，表达本次资源需求、受害保护和排序。字段均为建议方案：

| 维度 | 作用对象 | 建议语义 | 权限来源 |
| --- | --- | --- | --- |
| 目标意图 `intent` | 本轮计划 | 启动、扩容、故障补位、同 Job 内替换，决定需要放置哪些目标任务及其成功条件 | 调度器支持的目标类型、控制器恢复请求和 Job 配置 |
| 驱逐类型 `kind` | 本次尝试 | `Preempt` 是同 Queue 严格高优先级；`Reclaim` 是跨 Queue 份额回收 | 从资源竞争关系与动作入口确定，不能由受害 Job 自行切换 |
| 发起 Pod 资格 | 本次目标集合 | `preemptionPolicy=Never` 的 Pod 不得借驱逐获得资源 | Pod/优先级类原生字段，作用于所有会执行驱逐的计划 |
| 受害影响上限 `victimImpact` | Queue、受害 Job、受害 Pod | `None < SurplusOnly < GangBreaking`；越小越严格 | 集群与 Queue 定义上限，Job/Pod 只能进一步收紧；显式不可抢占为 `None` |
| 受害者排序 `victimOrderPolicy` | 通过保护检查的候选 | Safe 优先或作业优先级优先，均保留受害作业分组与门槛检查 | 调度器及 Queue 默认策略，不能放宽影响上限 |
| 回收范围 `reclaimScope` | 发起 Queue 与受害 Queue 关系 | 管理员指定允许回收的 Queue 子树或租户边界，份额超用不扩大权限 | 集群与 Queue 管理员配置，普通 Job 不能自行申请跨租户权限 |

以上是建议字段，尚不是当前 API。有效影响上限取 `min(集群上限, 受害 Queue 上限, 受害 Job 上限, 受害 Pod 上限, 动作上限)`；未配置时继承上层，显式 `None` 不可放宽。`SurplusOnly` 应按同一受害 Job 的完整驱逐集合复核 Job、角色和子组门槛。当前 `allowWholeBundle=false` 只过滤包类型，不能替代该检查。

第 6.5 节的 KAI `semi-preemptible` 提供了一个可复用的验收场景。同一队列内两个最低规模均为 4 的推理作业，分别运行 5 个和 4 个副本。两者都声明仅允许回收富余成员时，即使 action 允许 Whole，也只能从前者取 1 个。将借用方移到另一队列后，核心保护应继续生效，份额回收资格另行判断。

跨队列回收须同时满足四项条件：管理员允许的 Queue 范围、受害 Queue 可回收、发起 Queue 有回收资格、份额及 guarantee／deserved 检查通过。任一项失败就排除候选。`ancestorReclaimLevel` 仅参与 `capacity` 份额判断，租户隔离应使用独立的 Queue 范围约束。同队列 `gangpreempt` 则保持严格的 Job 优先级条件。

建议分开实现强制过滤和候选优化。强制过滤检查路径、发起资格、Queue 范围、关键 Pod、可抢占属性和影响上限；优化插件只在通过检查的集合中排序。插件输出再次与强制允许集合取交集，提交前复核。仅注册 Unified 回调不足以保证硬保护，因为后续 tier 可能重新放行；现有测试覆盖了这一行为。 [`TestUnifiedEvictable_EmptyCandidatesBlocksTier`](../../pkg/scheduler/framework/session_plugins_test.go)

迁移时保持受害作业保护默认值可解释。原配置启用旧 `gang` 门槛保护的，迁移后继续执行对应的富余限制。原配置允许打破受害 Gang 的，迁移后明确映射为相应影响上限。单 Pod 和多 Pod 请求都由同一个入口检查这些保护。

#### 分批迁移与统一入口

近期提供 `preempt -> gangpreempt` 的配置迁移检查，逐项映射参数、保护回调、排序和观测指标。对同一调度资源范围同时启用两个抢占动作的情况给出明确诊断。按集群或已有调度器隔离范围分批启用，记录旧版本配置以支持回退。

目标版本中，同队列竞争统一进入 `gangpreempt`。内部可按目标规模选择轻量或多任务放置算法，受害作业保护始终执行。`reclaim` 与 `gangreclaim` 按各自的份额兼容验收单独推进，不能仅因本轮替换 `preempt` 就要求用户同时切换跨队列回收。

受害 Job 可接受的影响分三级：**禁止驱逐、仅回收不破坏就绪门槛的富余成员、允许打破 Gang**。`preemptable=false` 对应第一级，其余两级需新增策略。动作级 `allowWholeBundle` 只能收紧，不能放宽 Job 或 Queue 的保护。影响上限与优先级、份额规则分别表达。

`SurplusOnly` 要求受害 Job 在计划执行前后均满足 Job、角色和子组门槛。当前代码会将已不 Ready 的 Job 的域内候选全部归为 Safe，因此新策略必须重新计算完整集合，不能只检查 `BundleSafe`。Whole 也仅代表当前域内任务包，不代表整个 Job。

#### 策略验收场景

| 场景 | 预期结果 |
| --- | --- |
| 同一调度资源范围同时配置 `preempt` 和 `gangpreempt` | 迁移检查明确报告可能重叠的配置，发布模板只配置该阶段选定的抢占入口 |
| 本次目标集合含 `preemptionPolicy=Never` Pod | 不以驱逐为该计划腾资源；可另选满足门槛的合法目标集合 |
| `gangpreempt` 的受害 Job 同队列但优先级相等或更高 | 始终排除 |
| `gangreclaim` 的受害 Queue 超额但位于禁止回收的租户分支 | 始终排除，不因份额超额或插件 tier 顺序放行 |
| 受害任务或 PodGroup 显式禁止抢占，或受害者是系统关键 Pod | 始终排除 |
| 受害 Job 仅允许富余任务被驱逐 | 即使全局 `allowWholeBundle=true`，仍不能选择 Whole 包 |
| 受害 Job 已低于 Job、角色或子组就绪门槛，策略为 `SurplusOnly` | 不因当前代码把其候选任务标记为 Safe 而继续驱逐；须按绝对门槛拒绝 |
| 存在满足条件的非 PDB 受害者和受 PDB 保护的受害者 | 默认优先尝试不违反 PDB 的选择；若要严格健康下限，须由独立硬策略保证 |
| 硬保护插件置于不同 tier，前一 tier 返回空集合 | 后续 tier 不得重新引入已被硬拒绝的受害者 |

上表是建议的验收标准，当前尚未全部实现。迁移检查、`Never`、Queue 层级隔离、Job 级影响上限和跨 tier 强制过滤均需代码及回归测试支持。

### 目标任务与受害者选择的设计细化

1. **精确选择目标任务。** 未就绪 Job 当前按全部 Pending 计算 `jobNeed`，可能漏掉只需部分任务即可启动的方案。建议选择满足 Job、角色、子组门槛的必要集合，并统一用于资源计算、队列检查、模拟、提名和提交。`allocate` 也需支持子组部分任务提名。 [#5946](https://github.com/volcano-sh/volcano/issues/5946)
2. **分离启动与扩容目标。** 已达到 `minAvailable` 的作业可按扩容批量、目标副本或服务容量继续申请抢占。需要同步调整入口、任务选择和成功条件，推理容量不能只用最小成员数表达。
3. **缩减末尾 Safe 包。** 在保持受害 Gang 门槛和插件限制的前提下，选择足够的成员，并重新模拟验证；资源总量裁剪不能代替 Predicate 检查。 [`gangpreempt` 复现 #5984](https://github.com/volcano-sh/volcano/issues/5984)、[`gangreclaim` 讨论 #5994](https://github.com/volcano-sh/volcano/issues/5994)
4. **提供明确的排序策略。** 当前 Safe 固定优先于 Whole。训练可能优先保留更多可运行作业，推理可能更关注服务优先级和健康容量。建议明确 Safe、优先级和跨队列份额的排序关系。 [策略提案 #5945](https://github.com/volcano-sh/volcano/issues/5945)
5. **引入回加和多方案比较。** 借鉴单 Pod 路径，对已选任务包和目标计划做受害者缩减，再比较多个成功域。明确 Pod 数、被打破 Gang 数、优先级和业务成本的比较顺序。kube-scheduler 的 PDB 回加和候选比较可供参考，但需保留 Volcano Queue 与 Safe／Whole 语义。
6. **支持独立故障恢复请求。** 当局部故障未使 Job 低于 `minAvailable` 时，允许恢复系统提交受影响任务、恢复优先权和超节点范围。按健康资源选择替代节点，优先收回借出的热备，恢复范围由故障和训练策略决定。资源获取、任务退出及训练重建共用恢复时间预算，同时验收 98% 可用度与热备有效利用率。

### 业务成本与复杂拓扑的设计细化

1. **接入业务成本信号。** 当前 ROI 只比较域内释放资源和受害 Job 资源成本。后续可将推理健康容量、请求负载、训练检查点和重算成本用于过滤或排序，并验证数据质量与更新时效。
2. **统一设备与组拓扑校验。** 多机任务依赖 GPU、动态资源和网络局部性。普通分配、驱逐模拟和提名执行应检查相同约束，并随多级组树演进。每项约束都需具备正确的状态复制、移除、回加和 Filter 实现，避免漏检或使用过期状态。 [多级工作负载拓扑设计](hierarchical-workload-topology-api.md)
3. **跟踪异步驱逐结果。** 分别统计计划成功、实际驱逐、资源释放、目标达到门槛的时间、模拟回滚、无效驱逐、重复抢占及服务影响。驱逐失败或提名失效后重新规划。社区路线图也列出了过滤、稳定性和新旧动作关系等后续工作。 [版本路线图](https://github.com/volcano-sh/volcano/issues/5365)

### 关联设计

- [Gang-Aware Eviction Design](gang-aware-eviction-design.md)：最初的动机和方案；其中部分 API 草案与当前实现不同，应以代码为准。
- [EvictableFn Evolution for Gang-aware Eviction](evictablefn-evolution-for-gang-eviction.md)：插件回调迁移的设计背景。
- [多级工作负载拓扑调度设计](hierarchical-workload-topology-api.md)：未来递归组树语义与当前平铺 SubJob 路径的边界。
