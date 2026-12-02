# 同构 SubJob 的 HyperNode 精确增量调度索引详细设计

| 项目 | 内容 |
| --- | --- |
| 基线 | Volcano v1.16.0 正式版本 |
| 状态 | 实施中；反向成员索引、原路径基础指标、回滚加固和默认开启的 SubJob 结果缓存已落地；商用 NPU 契约和 60 秒目标尚未验收 |
| 范围 | `volcano-scheduler` 的 `allocate` 路径 |
| 配套提案 | [同构 SubJob 的 HyperNode 调度结果缓存](hypernode-subjob-scheduling-cache-proposal.md) |

## 1. 背景与价值

### 1.1 客户负载与适用场景

本方案以客户侧的**万卡级大模型训练作业集中启动**为主场景：一个训练 VCJob 同时下发大量资源与拓扑要求相同的训练组；在本次压测模型中，每个 4 Pod 组由一个 SubJob 表示。调度器要在同一个父拓扑范围内为这些组反复选择物理域。业务关心的是训练 Pod 全部就位前的等待时间，尤其是最后一批 Pod 完成绑定的时刻；本方案优化的是这一调度阶段，不改变训练运行中的计算、网络通信或模型吞吐。实际训练并行通信关系需以客户作业定义确认，不能仅从 SubJob 结构推断。

用于设计和验收的具体输入为 6000 节点、每节点 8 张 NPU 卡；每 8 节点组成一个一层 HyperNode，每 8 个一层域组成一个二层域，所有二层域归属一个三层域。一个 VCJob 创建 1250 个同构 SubJob，每组 4 个 Pod、每 Pod 申请 8 张 NPU 卡，合计 5000 Pod、40000 NPU。Job 使用 Hard 拓扑且最高允许三层域，SubJob 使用 Hard 拓扑且最高允许二层域。**最高允许二层不等于只选择二层**：v1.16.0 按 tier 从低到高生成梯度，若一层域能容纳当前组，会先在一层梯度中选优；一层无解才继续二层。运行中不改变 HyperNode 归属；本设计不假设客户一定采用某种特定的张量并行、流水并行或数据并行实现。

6000 节点恰好形成 750 个一层域，但 750 不能被 8 整除。压测拓扑应固定为 93 个完整二层域加 1 个包含 6 个一层域的尾域，共 94 个二层域。若要求每个二层域严格有 8 个一层域，则需 6016 节点；两种拓扑的结果不可混用。目标组只需 4 个整卡节点，而每个完整一层域有 8 个节点，因此初始空闲时一层梯度就可能有大量可行候选；实际被访问的域数仍取决于插件梯度交集、资源过滤和动态占用，不能直接把 750 或 94 当作每组固定候选数。

同样的集群规模不等于同样的收益。是否适用取决于**同一次 Job 候选根域试算**中有多少同构 SubJob、每组会访问多少域，以及胜出后有多少域被改变；缓存不跨 Job 或 Session 复用。下表是基于负载组织方式的适用性判断，不代表这些场景已经在客户环境中测得收益。

| 业务负载 | 预期价值 | 原因与边界 |
| --- | --- | --- |
| 大模型预训练或大规模微调：一个 VCJob 集中调度大量同构训练通信组 | 高，作为第一阶段主场景 | SubJob 数多、资源声明接近、共同的候选域反复被评估；前提是负载声明通过准入、试放回调可逆，且本轮确实访问大量候选域 |
| 离线批量推理：一个作业把大量相同的多 Pod 推理分片组织为 SubJob，并一起下发 | 有条件地有价值 | 若分片共享拓扑策略和资源模板，计算形态与训练场景相同；若每个分片是独立 Job，则不能共享本缓存 |
| 多 Pod 大模型在线推理服务的**一次性大规模部署** | 有条件地有价值 | 只有服务控制器将大量相同的模型并行副本表示为同一 Job 内的 SubJob，并在同一次试算中调度，才能复用；是否具备这种组织方式须按客户实际资源对象确认 |
| 常见在线推理扩容、滚动更新：独立 Pod/Deployment 逐批调度 | 低或无 | 通常没有同一个 Job 内的大量同构 SubJob；跨 Job、跨 Session 的重复计算不在本方案缓存范围内 |
| 单个通信组的训练、小规模微调或少量 SubJob 的作业 | 低 | 首组仍须完整建立候选信息，后续复用次数不足以摊销索引成本 |
| 大量异构资源请求、身份相关设备约束或高度碎片化的作业 | 不确定，可能低 | 资源请求差异会拆分同构类；节点级身份约束与碎片可能降低历史成功候选覆盖率、增加高分未知域或回退次数，须由准入率和 CPU profile 判断 |

因此优先验证“大量同构 SubJob 的集中启动”，而不是把所有训练或推理负载都纳入收益承诺。对推理场景，首先确认客户工作负载是否真的生成同一个 Job 内的多组拓扑调度；只有满足这一点，才值得跑本方案的 A/B 测试。

### 1.2 当前问题

v1.16.0 的 `allocateForSubJob` 对每个 SubJob 重新执行梯度生成、`FilterGradientsByMinResource`、各候选 HyperNode 内的 Pod 试放，最后对成功域调用 `PrioritizeHyperNodes`，选择当前梯度的最高分域并恢复其 `Statement`。NTA 的 Allocate/Deallocate 回调在试放与回滚时还需要定位节点所属 HyperNode。

这些计算大多与 SubJob 的身份无关。当前一组完成后，通常只有少数节点及其所属域的资源状态改变，但下一组仍重复扫描大量未变化的域。只缓存“上一组在某域试放成功”也不够：梯度、资源过滤、评分及插件回调仍可能保留随全体域数增长的工作。

| 重复工作 | 第一阶段的消减方式 |
| --- | --- |
| 每组重新生成梯度 | 按同构类保存首组的完整原顺序梯度；建类时为全部候选域建立分数索引 |
| 每组扫描所有域的聚合资源 | 仅对实际资源变化的域重新调用原粗过滤逻辑 |
| 每组对大量域完整试放 Pod | 复用首组在未变化域的真实成功观测；保留现有聚合资源粗过滤；仅验证可能胜出的未知域与最终胜出域。逐节点容量证书留待后续阶段 |
| 每组给全部成功域评分 | 维护可更新的单域分数索引，从最高分桶查找 |
| 每次试放/回滚扫描所有 HyperNode | 用节点到全部包含域的反向索引更新 NTA 资源账本 |

### 1.3 预期价值与现有证据

预期价值是把同构组的重复计算从“每组固定遍历大量候选域”转为“首组建立索引，后续按变化域刷新并验证胜出候选”。对万卡训练作业，这应缩短从 Pod 创建完成到全部绑定的调度等待；对具备相同组织方式的批量推理也可能有价值。方案只优化 scheduler 的搜索与试放，若 Pod 创建、API Server 或设备绑定成为主导耗时，端到端收益会小于调度器内部收益。它也不承诺最坏情况恒定时间。

本文缓存方案在同一开发镜像开关 A/B 的两次本地 KWOK 运行中，提交到全部绑定由 115.1/134.7 秒降至 44.2/48.4 秒；详见 [2100 节点本地 A/B 记录](https://github.com/wangyang0616/volcano/blob/d61e943da/docs/design/hypernode-subjob-placement-cache-2100-local-ab.md)。[静态碎片节点 A/B 记录](https://github.com/wangyang0616/volcano/blob/d61e943da/docs/design/hypernode-subjob-placement-cache-fragmented-local-ab.md)中，1/2/4 卡同构 Job 的单次对照分别从 171.650/189.478/132.236 秒降至 45.595/49.219/51.710 秒；混合卡数 Job 在 35 次缓存命中后触发历史成功域复验失败，已完成样本不足以证明稳定收益。以上缓存 A/B 均早于本次域级降级与持续更新改动，不能作为新实现的性能数据。早先使用 KWOK 默认 Pod 自动完成 Stage 的结果因容量动态释放而剔除。这些都不是未修改 v1.16.0 的直接对照；6000 节点和商用 NPU 插件仍待验证。

## 2. 目标与非目标

### 2.1 目标

1. 对同一 Job 候选根域内的大量同构 SubJob，避免重复的全域梯度构建、资源扫描、完整试放和评分。
2. 对遵守缓存接入契约的插件，保持硬梯度约束；内置 NTA/GTA 路径还保持原梯度顺序和最高分选择能力。胜出域必须用当前 Pod 真试放成功；同分抽签分布允许因乐观成功候选而变化。外部插件不按名称拦截，软评分是否要求与原路径完全等价由接入契约和业务配置确定。
3. 在缓存契约成立的前提下，无法确认有效的历史成功候选由胜出域真试放及回退处理；不得因缓存产生误调度、误判不可调度或残留试放状态。插件接入时须验证其梯度、评分和试放副作用符合契约。
4. 在正式商用配置下测量“Pod 创建完成到全部绑定 < 60 秒”能否达成，同时独立报告调度器内部耗时、CPU、内存和缓存覆盖率。
5. 默认开启；无实际 HyperNode 或无显式 SubGroup 策略时不建立缓存，不分配缓存指标缓冲；允许调度员通过 `allocate` action 参数显式关闭和回滚。

### 2.2 非目标

- 不修改 VCJob、PodGroup、HyperNode API 或运行中的 HyperNode 归属。
- 不跨 Job、候选根域或 Session 共享缓存，不缓存可重放的 Pod→Node 绑定和设备 Reserve 结果。
- 第一阶段不新增或改造同一 SubJob 内多个 Pod 的 Filter 复用机制，不复用候选节点、节点评分或绑定结果，也不改变每 Pod 的设备 Reserve 和 `Statement` 流程；稳定 Filter 复用留待第二阶段评估。
- 不在第一阶段设置候选域访问预算；内置 NTA/GTA 路径保持当前梯度的最高分选择能力，有界搜索属于第二阶段。扩展插件可按商用策略接受软评分近似，但不能以此放宽硬梯度约束。
- 不把一般碎片化资源布局变成完整约束求解器，也不改写现有域内贪心放置算法。
- 不以 KWOK 标量 NPU 的结果代替真实商用设备插件验证。

## 3. 需求与能力约束

### 3.1 功能与性能要求

| 编号 | 要求 | 验收方式 |
| --- | --- | --- |
| R1 | 缓存仅在一个 Job 候选根域的试算中共享；根域放弃或 Session 结束即销毁 | 生命周期与回滚测试 |
| R2 | 同构类覆盖被直接复用的梯度、HyperNode 分数和现有聚合资源粗过滤输入；节点级过滤、排序及设备差异由胜出域真试放与失败回退处理 | 近似同构误命中及胜出域复验测试 |
| R3 | 域资源、历史结果、评分与当前状态版本一致；节点变更刷新全部包含域 | 脏域差分测试 |
| R4 | 不遗漏更高分或同分的可能成功域；胜出域用当前 Pod 真试放 | 原路径差分测试 |
| R5 | 失败诊断、Gang、Queue 与拒绝跟踪不因缓存而失真 | 失败及回退测试 |
| R6 | 记录完整域试放、单域评分、回退及 `allocate` action 总耗时；细分耗时由 CPU profile 分析 | 压测指标与 CPU profile |
| R7 | 同负载、同资源限额、同商用插件配置下验证 2100 和 6000 节点场景 | 多次 A/B 压测 |
| R8 | 缓存峰值条目数有界，跨 Session 分配与 GC 成本可观测 | 容量回退测试；多周期 alloc/heap/GC 对照 |

### 3.2 首版适用条件

**复用作用域。** 对于本次 VCJob，调度器的一个 `JobInfo` 持有同一 PodGroup 下由 `partitionPolicy` 产生的多个 `SubJobInfo`。本方案的 `subJobPlacementCache` 只在该 Job 的**一个候选根域试算**中，由满足同构类条件的不同 SubJob 共享。仅属于同一 PodGroup 还不够：换了候选根域、同构输入不同或进入下一 Session 都不复用；不同 PodGroup 更不能共享。没有多组的 Job 即使走同一路径，也几乎没有跨组收益。

“同一候选根域”不是要求每个 SubJob 预先选中相同的一层或二层 HyperNode。根域是 `allocateForJob` 当前正在试算的 Job 级范围；在该范围内，各组仍可选择不同的一层或二层域。目标拓扑的全部二层域都在唯一三层域下；若完整 Job 的资源门槛过滤掉更小的候选域，且该三层域能够容纳全部 1250 组，则同一类别仅首组承担建索引成本，后续至多 1249 组可在该次试算中复用。反之，若 Job 级门槛较低、外层试算多个根域、提前达到 JobReady，或跨 Session 分批调度，每个实际访问的根域/Session 通常都要重新建索引，命中数会降低；历史成功候选真试放失败仅把该域降为 `Unknown`，不阻断本次 Session 内该根域其他缓存项的复用。压测须按根域记录首次建索引的组数、后续命中组数、实际访问组数与根域试算耗时，不能仅报告全 Job 的缓存条目数。

缓存原理并不要求 Job 或 SubJob 在 API 中声明 Hard，也不要求 Job 的 `MinAvailable == Pod 数`。**首版以 Session 转换后的有效拓扑为准：当前 SubJob 必须进入可确定最高允许 tier 的 Hard 梯度路径，且该组为完整 Gang（`K=M`）。** 原始 Hard 和转换后的 Soft 均可满足这一条件；部分 Gang、未形成有效梯度路径或已部分放置的 SubJob 走原路径。下表是其余准入条件。不满足时当前组走原调度路径；它若改变了缓存依赖的状态，必须刷新受影响域或失效当前类别。

| 首版先排除的状态 | 为什么现有缓存结果不能直接复用 | 如何放宽 |
| --- | --- | --- |
| 当前 SubJob 中有已就绪或已放置的 Pod（如 Bound/Binding/Running/Allocated/Succeeded） | `SubJobReady` 的剩余门槛变为 `MinAvailable - ReadyTaskNum`；已有 Pod 的 `AllocatedHyperNode` 可能收窄梯度，NTA 并列补分也可能读到现有 Task 节点。仅比较新 Pod 的资源模板和空闲节点数会漏掉这些输入 | 在类键中加入剩余门槛、既有放置与评分输入，重建域状态；首版先让当前组走原路径 |
| 当前 SubJob 有 nominated 节点或 `NominatedHyperNode` | `allocateForSubJob` 会先尝试 nomination 指定域和节点，成功时绕过普通梯度遍历；直接用缓存选域会覆盖这项优先路径 | 仅当前组先执行原 nomination 路径；失败并清除 nomination 后可重新判断缓存资格。成功后按实际变化节点刷新受影响的域，并核对 Job 级放置约束、梯度和评分输入是否改变；若改变则重建相关类别，若无法跟踪则失效根域缓存。其他未 nominated 的组无需因这个标记被整体禁用 |
| 有 BestEffort Pod | Pending BestEffort 也计入 `SubJobReady`，且不计入 `GetMinResources` 的常规需求；“需要 `M` 个整卡节点”不再等于真实就绪门槛 | 用真实剩余就绪数和 BestEffort 规则重新证明，或走原路径 |
| 当前 Job 有 `SchGated` Pod（包括带 `QueueAllocationGate` 注解的 gated Pod） | `Allocatable` 成功时 capacity 可能写入 Queue 预留缓存；随后还可能异步移除 gate、跳过本次试放。这些动作发生在 `Statement.Allocate` 之外，不能仅靠试放 `Discard` 恢复 | 首版整个 Job 的当前候选根域走原路径；当前实现检查 `SchGated`，不单独用注解禁用缓存。后续若支持，须单独证明 Queue 预留与异步 gate 状态的事务边界 |
| 当前 SubJob 的 Pod 声明 Pod 间亲和或反亲和 | 本组的新放置可能改变后续组在其他域的节点过滤或评分；不能把本组的成功观测归入普通同构类 | 仅当前组走原路径，不建类、不读取或学习 `ReusableFit`；放置后仍将实际触及节点所属域标脏，后续普通组的胜出域继续对自身 Pod 真试放 |
| 不同组之间的亲和或反亲和 | 其他组的放置会改变候选梯度或分数；单域资源未变也不代表结果未变 | 首版不缓存这类 Job；后续单独设计组关系版本与增量失效 |
| 当前 SubJob 的 Pod 显式声明 `topologySpreadConstraints` | 硬约束的拓扑计数和全局最小值可跨 HyperNode 变化；首版不维护分布状态版本 | 仅当前组走原路径；无该声明的其他组仍可使用缓存。旁路组放置后仍标脏实际触及域 |

Pipeline / FutureIdle 不属于首版排除条件。`FutureIdle = Idle + Releasing - Pipelined`；调度器可在当前空闲资源不足时对将来释放的资源执行 Pipeline。缓存沿用原路径的资源过滤和真实试放；Pipeline 成功可形成历史可行提示，实际放置后按触及节点刷新域。未来若增加不可行证书，须覆盖 FutureIdle，否则不能凭 Idle 不足排除域。

这里的“全部 Pending”按**当前准备缓存复用的 SubJob**判断，不要求整个 Job 的所有 Pod 都 Pending。已经满足 `SubJobReady` 的组不会进入待调度 Worksheet；部分已放置、但仍需调度的组走原路径。同一 Job 内其他全 Pending 的同构组仍可在同一候选根域复用缓存。若原路径处理部分已放置的组后改变了节点资源、Job/SubJob 的已放置域、梯度或评分输入，须在下一组查询前刷新受影响域或失效相关类别；无法完整跟踪时使该根域缓存失效。

**以负载声明和实际生效的调度约束准入，而不是仅按调度器是否加载插件准入。** 创建根域缓存前先检查 Job 级共享状态；每个 SubJob 进入缓存前，再检查该组全部 Pod 的声明。下表前三项只旁路命中的 SubJob，不禁用同 Job 其他普通组；将来的真正 SubGroup 间关系仍是 Job 级约束。这里的“声明”指创建与准入变异后的 Pod 对象；只看 VCJob 模板会漏掉 webhook 注入的约束。

| 声明位置 | 不建缓存的条件 | 缓存污染原因 |
| --- | --- | --- |
| 当前 SubJob 任一 Pod 的 `spec.affinity.podAffinity` | `requiredDuringSchedulingIgnoredDuringExecution` 非空或 `preferredDuringSchedulingIgnoredDuringExecution` 非空 | 当前组完整走原路径，不使用或学习缓存；其他组仍可缓存，最终节点过滤/评分仍对当前 Pod 重跑 |
| 当前 SubJob 任一 Pod 的 `spec.affinity.podAntiAffinity` | required 或 preferred 条目非空 | 同上；其他组的历史成功只作乐观提示，反向反亲和导致试放失败时按原回退处理 |
| 当前 SubJob 任一 Pod 的 `spec.topologySpreadConstraints` | 列表非空，包含 `DoNotSchedule` 和 `ScheduleAnyway` | 当前组完整走原路径；其他组可缓存，但其自身显式分布声明仍须逐组检查 |
| 将来新增的 SubGroup 间亲和/反亲和字段 | 出现此类声明 | 首版没有组间依赖版本与失效规则 |

**其他已放置 Pod 的亲和/反亲和可能反向匹配普通组的 Pod，但不应仅因集群里存在这类 Pod 就禁用缓存。** 反向检查会读取新 Pod 的标签和命名空间，因此首组成功不保证标签不同的后续组也成功。即使声明关系规则的 Pod 属于同一 Job 的旁路组，普通组的历史成功仍只作为乐观候选：胜出域用当前组真实试放，失败即回滚、将失败域降为 `Unknown` 并让当前组重走原路径；历史谓词失败不复用为不可行证书。旁路组成功放置后仍标脏实际触及域，但它对其他域的反向亲和/分布影响不会凭资源标脏完整反映；普通组的节点过滤与节点评分在真试放中重新执行，不能把 Pod→Node 结果或失败结论跨组复用。若扩展插件让这类关系影响**硬梯度或缓存的 HyperNode 基础分**，则须实现更广的失效机制或在该配置下关闭缓存。其他 Job 的 `topologySpreadConstraints` 同样不因其存在而触发全局回退。准入失败只关闭优化，不拒绝作业；记录低基数回退原因。

同一 Session 内新试放的旁路 Pod 也必须进入 Kubernetes InterPodAffinity 的快照节点索引。原有 `predicates` 事件只对 NodeInfo 执行 `AddPodInfo`/`RemovePod`，快照中“含 PodAffinity Pod 的节点”和“含 required PodAntiAffinity Pod 的节点”列表却只在建 Session 时形成；后续普通组的 PreFilter 因此可能漏看刚放下的反向规则，原路径也有此问题。这项通用修复已拆为 [Issue #6447](https://github.com/volcano-sh/volcano/issues/6447) 和 [PR #6448](https://github.com/volcano-sh/volcano/pull/6448)，不作为缓存特性的一部分重复提交。缓存专项测试依赖修复后的谓词快照行为；独立修复已验证分配、Pipeline、驱逐恢复与索引回滚，并完成真实集群正反对照。商用插件组合仍须单独回归。

这里按**当前 SubJob 是否声明 Pod 级关系/分布约束**做旁路，不排除 Pod 的 `nodeSelector`/`nodeAffinity`，也不排除 SubJob 内 Pod 共同落在同一 HyperNode 的网络拓扑要求；目标场景的二层 HyperNode 亲和继续走缓存。现有 PodGroup 级 `topologyAffinity.podGroupAntiAffinity` 匹配的是**其他 PodGroup**，不会将同一 PodGroup 的 SubJob 相互视为反亲和对象，因此其 required/preferred 声明本身不禁用本缓存。SubGroup 间关系字段在 v1.16.0 尚不存在；若后续增加，首版需以 Job 级共享约束重新评估，不能直接套用 Pod 级旁路。

本次主压测的工作负载声明为每 Pod 请求 8 NPU、每节点提供 8 NPU；这**不是**缓存功能要求 Pod 独占设备。1/2/4 卡 Pod 也可复用首组真实成功观测，无需证明域内所有节点选择顺序均能成功；胜出域始终用当前组 Pod 真试放，失败则按第 5.5 节回退。首版只沿用现有聚合资源粗过滤，不开发逐节点容量证书、设备插件连续容量下界或通用设备拓扑求解器。成功观测也不保证下一次贪心试放成功。压测初始化还应确认新 Pod 对应的 Task 全部 Pending、无 nomination、非 BestEffort。若 Pod 分批创建、一次 Job 跨多个 Session 才调度完成，缓存不能跨轮复用；必须测量每轮真正命中的 SubJob 数。

v1.16.0 的 Session 在调度前把 **Job Soft** 转为以集群顶层为最高允许 tier 的有效 Hard 搜索范围；把 **SubJob Soft** 转为以 Job 的有效上限（或集群顶层）为上限的 Hard 路径。原始 Hard 的有效 tier 保持不变。缓存准入、同构键及内置 NTA/GTA 的梯度/评分等价判断读取 Session 中的 `JobInfo.NetworkTopology`、`SubJobInfo.NetworkTopology` 和实际梯度结果，包含有效上限及候选根域，不能只比较 API 中的原始模式。`PodGroup.Spec` 保留原始声明，并不是转换后的调度对象；标准调度路径不依赖原始 Soft/Hard 区分。扩展插件若仍读取原始模式并影响硬梯度，必须证明同一缓存类的该输入等价；现有框架不会自动把它加入键。正常根域变化时重新建缓存；单域历史成功复验失败仅更新该域状态，其他域继续复用。Job 已放置域改变时仍须按第 5 节刷新或失效相关类别。Job 级 `minAvailable` 决定外层何时停止尝试 SubJob，不要求等于整个 Job 的 Pod 数；性能对照必须固定此配置。

当前 VCJob 的 `partitionPolicy.partitionSize` 会被控制器写为 PodGroup 的 `SubGroupSize`，而 Job 校验要求 `replicas = totalPartitions × partitionSize`，所以本次每组 4 Pod 形成 `K=M=4`。`M<K` 属于后续扩展，不计入首版验收。

这里的“输入等价”针对**缓存直接复用的域级决定**，并额外区分常用的节点可选范围。当前同构键包含 SubJob 的 `MinAvailable`、Session 生效的网络拓扑，以及按 `TaskOrder` 出队的每个 Task 的 `Resreq`、`InitResreq`、Pod `nodeSelector`、完整 `NodeAffinity` 和 `tolerations`；Pod 数由 Task 序列长度体现。NodeSelector 的 map 序列化顺序稳定；NodeAffinity 复制后规范化 required 的 OR terms、term 内的 AND 表达式/字段、In/NotIn 取值，以及 preferred 加权条目；tolerations 按内容排序后入键，这些无序声明的排列不同不拆类。NTA 的域评分读取整组 `Resreq`，完整 Pending Gang 的资源粗过滤读取整组 `InitResreq`，GTA 的 PodGroup 关系在同一 Job 内不随当前 SubJob 的节点选择字段改变。Pod 的名称、UID、labels、其余 annotations/PodSpec 字段，以及 Task 的 role、priority、namespace 等均**不参与同构键**：hostPort、卷、设备卡组提示和其他节点级插件差异在最终胜出域对当前 Pod 真实试放，历史成功只作为乐观候选。该范围不保证扩展插件安全；若扩展插件按未入键字段改变**硬梯度**，胜出域真试放无法补验被跳过的域，接入方必须保证同类组梯度相同、扩展键/失效机制或关闭缓存。若按未入键字段改变 HyperNode 基础分，则需接受域优选近似或由接入方重算分数。

**内置 HyperNode 决策的依赖边界。** 下表针对当前 NTA/GTA 的 `PurposeAllocate` SubJob 路径；Job 级候选根域已由外层原路径生成。`NodeSelector`、`NodeAffinity` 和 tolerations 虽在同构键内，但**内置 HyperNode 梯度与基础分并不直接读取它们**：它们改变节点过滤/排序输入，最终由当前组的真试放核对。不能把“入键字段”误写成“所有 HyperNode 回调读取的字段”。

| 决策 | 内置代码实际读取的主要输入 | 本缓存如何处理 |
| --- | --- | --- |
| NTA SubJob 硬梯度 | 当前候选根域、Session 生效的 SubJob 网络拓扑模式/最高 tier、SubJob `AllocatedHyperNode`、HyperNode 层级/成员；`PurposeAllocate` 下的 NTA 回调不拿 Pod 的 `NodeSelector`/`NodeAffinity`/tolerations 生成梯度 | 仅对完整 Pending、无已放置域的同构组复用一次生成的梯度；根域变化重建 |
| GTA SubJob 硬梯度 | 候选根域、SubJob 已放置域、当前 Job 的 required PodGroup 反亲和条目，以及匹配的**其他 PodGroup** 在相关 tier 的占用；无 required 条目时只受搜索根域约束 | 对端 PodGroup 在本 Job 串行根域试算中不因本 Job 放置而变化；若外部状态可能中途变化，接入方须失效或禁用缓存 |
| NTA HyperNode 基础分 | 该组全部 Task 的 `Resreq` 聚合、配置的资源权重、候选域的 allocatable/used 账本；已放置 Task 的并列加分在当前完整 Pending 组为 0 | `Resreq` 入键；触及节点所属域的资源状态改变后重算单域分数 |
| GTA HyperNode 基础分 | 当前 Job 的 preferred PodGroup 反亲和条目，以及匹配的其他 PodGroup 在相关 tier 的占用 | 同一 Job 根域试算内对端占用保持稳定；换根域或 Session 重建 |
| 聚合资源粗过滤与节点级试放 | 粗过滤使用当前组 `InitResreq` 导出的最小资源与域内 `Idle`/`FutureIdle`；节点试放再使用当前 Pod 的 NodeSelector、NodeAffinity、tolerations、关系/分布约束、设备/卷等插件输入 | `InitResreq` 入键、触及域重算粗过滤；不缓存节点过滤、节点评分、设备结果或 Pod→Node 落点 |

其他启用的 HyperNodeGradient/HyperNodeOrder 回调也参与原路径结果；框架无法从其函数签名自动得知私有输入，上表不能替它们背书。它们若读取 Pod label、注解、外部状态等，须遵守后面的接入契约。NodeAffinity 的无序列表在同构键中规范化，但不修改 Pod 原始对象；权重、重复条目和不同表达式仍保留，避免把不同约束错误合并。

例如两组各 4 个 Pod，资源、有效网络拓扑、NodeSelector、NodeAffinity 和 tolerations 相同，即使镜像、卷或 NPU 卡组注解不同，也进入同一类别；若 NodeSelector、NodeAffinity 或 tolerations 不同，则分别建类。当前组的实际节点过滤、设备选择和 Queue 检查仍逐 Pod 执行；胜出域试放失败则回滚、将失败域降为 `Unknown` 并让当前组重走原路径。若扩展插件用未入键字段改变硬梯度，则不符合当前缓存契约，不能在该配置下启用缓存。Pod 间亲和/反亲和、显式 TopologySpread 按 SubJob 旁路；未来的组间关系需单独按 Job 级处理。

API Server 注入的 `kube-api-access-*` 投射卷名及其内容不再需要为同构键单独规范化：键只提取上述 PodSpec 节点选择字段，不编码完整 PodSpec。已有 Kind/KWOK 测试观察到原先完整 PodSpec 入键会把 4 个分组拆成 4 类；此前仅规范化生成卷名可恢复为 1 类。本次收窄键后还需用实际商用 Pod 模板重新测量类别数与命中率；卷或挂载差异可能改变节点级试放结果，仍由胜出域复验与失败回退处理。

缓存准入的主判断是上述**负载声明及当前状态**，不要求管理员为插件名单逐项配开关。首组真实成功只作为后续组的**乐观可行候选**，不要求证明全部节点选择顺序都成功；但试放的 Allocate/Deallocate 必须能恢复状态，最终胜出域必须真试放。外部插件接入时应遵守下面的缓存契约。

**插件接入契约。** 插件配置中的 HyperNode 梯度和评分开关默认为启用，但没有注册对应回调的插件不会执行该决策。HyperNode 场景的扩展通过框架的 HyperNodeGradient、HyperNodeOrder 等插件接口接入，**不支持以 extender 实现 HyperNode 调度**；原生 Node 场景也不再推荐 extender 方式。缓存框架不按插件名维护准入白名单；接入方负责让插件语义与缓存的复用、失效边界一致：

- **硬梯度。** 同一 Job、候选根域和 Session 内，同一 `subJobPlacementKey` 的各组必须得到相同的梯度顺序与候选域；本次根域试算中的试放/放置也不能改变该梯度。缓存只在建类时计算 SubJob 梯度，脏域刷新不会重新调用 HyperNodeGradient。若插件按 Pod 名称、UID、标签、私有状态或动态占用改变硬梯度，现有框架无法自动补键或失效；接入方须修改插件语义、扩展框架的键/失效机制，或在该配置下关闭缓存。
- **域状态与分数。** 一组放置后，框架只按被触及节点及其全部包含域刷新资源过滤和 HyperNode 分数。插件影响可行性或分数的可变状态应局限于这些域，或在根域试算期间保持不变。若要求与原路径相同的域优选结果，HyperNodeOrder 对完整候选集和单域输入的评分必须一致；若业务接受软评分近似，可明确放弃这项优选等价性，但不能放弃硬梯度约束。
- **真试放与回滚。** 节点级过滤、节点选优和设备选择在胜出域对当前 Pod 重跑；它们可以使历史成功提示失准，但插件的 Allocate/Deallocate、Reserve/Unreserve 必须在候选丢弃后恢复可见状态。仅在 Bind/PreBind 才执行的硬检查不能由缓存试放成功代证。
- **接入验证。** 外部插件需用相同缓存键但不同 Pod 身份/标签的多组、其他域放置后的脏域刷新、候选试放失败回滚，以及缓存开关 A/B，验证硬梯度与最终放置。节点级失败应触发域级降级与当前组回退。首版没有插件专用的缓存键或失效回调；不满足以上契约的配置不应启用该功能，而不是由调度器维护插件名白名单。

首版只对一种 A 域放置影响**不在 A 祖先链上的 B 域**的情况设计增量处理：

| 跨域依赖 | B 域结果为何会变化 | 首版处理 |
| --- | --- | --- |
| 节点被多个非祖先 HyperNode 的 selector 同时选中 | 同一节点的资源或设备变化会同时改变 A、B 的聚合资源与试放结果 | 用节点→全部包含域标脏；成员关系无法完整枚举时回退 |

Queue 的 `Overused` 在每次弹出 Queue 时检查，`Allocatable` 则在每个实际试放的 Pod 上检查；外层 JobReady、组内 Gang 和 Task fit error 仍按现有位置判断。这些全局或本组条件不等同于 B 域缓存污染，也不能由历史成功观测跳过。部分放置的当前 SubJob 仍按准入条件走原路径；Pipeline 是原路径认可的试放结果，缓存只把它作为历史可行提示，后续胜出域仍须用当前 Pod 真试放，实际 Pipeline 后按触及节点刷新域。原始 Soft 经 Session 转换后，只要满足有效拓扑与其他准入条件，就不因此回退。

`PodTopologySpread` 的显式声明只让所在 SubJob 走原路径。没有显式声明时，v1.16.0 的 `predicates` 和 `nodeorder` 均以 `SystemDefaulting` 初始化插件；系统默认的 hostname/zone 规则只有 `ScheduleAnyway`，不会形成硬分布过滤，但 Pod 匹配 Service、ReplicaSet、StatefulSet 或 ReplicationController 的选择器时会影响 `nodeorder` 的域内节点分数。首版**不把默认软分布约束作为缓存准入条件**，也不缓存或跳过其节点分数：`Unknown` 域和最终胜出域仍用当前 Pod 执行原 `NodeOrder` 与真实试放。旁路组或其他域的放置改变默认分布计数时，历史 `ReusableFit` 可能误报，胜出后试放失败即按现有设计回滚并降级；首版仅复用与分布分数无关的现有聚合资源粗过滤。`nodeorder` 的默认软分数不属于被缓存的 HyperNodeOrder 基础分。NodeGroup 资源限额、共享卷/DRA 和 `task-topology` 桶评分等域外共享状态未实现通用增量失效；扩展插件若读取这些状态，应遵守前述插件契约，不能依赖框架自动识别其私有变化。`hostPort`、NUMA 和身份相关设备分配不因此自动构成跨域依赖；真实 NPU 设备检查及回滚需按商用路径验证，KWOK 标量资源模拟不能替代这一验证。

**实现期确认：**当前 Session 没有直接暴露“此 Pod 是否得到系统默认软分布约束”的结果；只读 Pod 字段会漏判，Kubernetes 插件还会读取匹配的 Service 和工作负载控制器选择器。但首版不再需要为缓存准入重建这套有效选择器，因为默认软分数仅在原有节点试放路径中计算；这不等于关闭 `podtopologyspread.weight` 或忽略实际节点排序。若后续把节点分数、Pod→Node 结果或默认分布计数也缓存起来，必须重新处理这项依赖。v1.36.1 的 `PreScore` 即使最终 `Skip` 也先列出全部节点；软规则生效时还会遍历全部节点统计匹配 Pod。5000 Pod、6000 节点且每个 Pod 至少一次真实节点评分，单是这条路径就可能处理约 3000 万个节点条目，尚未计入额外域试放；这是工作量估算而非耗时实测。压测应分别覆盖有、无匹配 Service 的作业，测量真实试放失败率、`PreScore` 的 CPU/分配以及总调度时间。关闭 `podtopologyspread.weight` 可作为独立 A/B 实验，但会改变所有使用该软策略的工作负载的节点选择，不属于缓存正确性方案。

梯度是所有启用的 HyperNodeGradient 路径的交集，不能只缓存 NTA 的 BFS 结果。`group-topology-affinity` 的 required PodGroup 反亲和参与 Job/SubJob 候选梯度，preferred 反亲和参与域评分；缓存必须保留两者的结果。同一 Job 候选根域试算期间，该插件排除当前 Job 自身，只读取匹配的**其他 PodGroup** 的占用；正常串行调度下，当前 SubJob 的放置只改变本 Job，不改变这些对端占用，因此 PodGroup 反亲和不因组内连续放置而污染其他域的历史结果或分数。换根域或 Session 后重新建索引；内置路径按现有更新规则刷新。其他扩展回调不触发准入拒绝，其跨域状态变动需要另行验证。启用 `UnschedulableJobCache` 拒绝跟踪的 Job 在首版走原路径，避免改变完整拒绝原因的收集；商用验收须统计这个条件造成的准入损失。

PVC、inline CSI 和 Ephemeral volume 默认允许进入缓存，不按卷类型或绑定状态增加准入拦截。共享 PV/PVC 的预留可能使未触及节点所在域的历史成功提示过时；缓存只保留成功提示，不复用卷过滤或预留结果，胜出域仍用当前 Pod 真试放，失败则将该域降为 `Unknown` 并让当前组走原路径。候选丢弃必须沿用原路径的 Unreserve 回滚；PreBind 和最终卷绑定仍按现有异步流程处理，不能由缓存命中代证成功。卷场景的回滚与最终绑定尚未专项验收。

**首版缓存使用判定总览。** 下表是当前开发分支中默认开启的缓存路径的设计边界；商用设备插件和大规模性能尚未验收，不能将它解读为正式版本已有的运行效果。“根域”指当前 Job 正在试算的候选根 HyperNode，不是 SubJob 最终选择的一层或二层域。前文给出各条件的原因和边界。

| 判定范围 | 条件 | 对缓存的影响 |
| --- | --- | --- |
| `allocate` 开关与作用域 | `subjobPlacementCacheEnable=false`；或不在同一 Job、候选根域、Session 内 | 走原路径；换根域或 Session 重新建索引。每个同构类的首组负责建索引，不算命中 |
| 基础适用范围 | Job 未声明 `SubGroupPolicy`，或 Session 只有虚拟 `ClusterTopHyperNode`、没有实际 HyperNode | 不创建缓存与指标缓冲；沿用既有调度路径。没有显式 SubGroup 的 Job 只有一个默认 SubJob，跨组复用没有收益 |
| 当前 SubJob 准入 | 本组任一 Pod 显式声明 required/preferred Pod 间亲和或反亲和，或显式声明硬/软 `topologySpreadConstraints` | 仅当前组走原路径，不使用、不建立、不学习缓存；其他普通组仍可命中。旁路组成功放置后标脏实际触及的全部包含域 |
| Job × 根域准入 | 当前 Job 存在 `SchGated` Pod、DRA/ResourceClaim；Session 启用拒绝跟踪；当前 Job 有被跳过的 Task；Queue 有 NodeGroup 资源上限，或 PodGroup 有 task-topology 注解。将来出现 SubGroup 间亲和/反亲和属于设计预留，当前版本无此字段 | 现有条件让该 Job 在当前根域走原路径，不只排除单组；`QueueAllocationGate` 注解本身没有单独检查 |
| Job × 根域准入 | 当前 Job 任一 Pod 使用 PVC、inline CSI 或 Ephemeral volume | 不因卷声明拒绝建缓存；胜出域仍对当前 Pod 真实执行节点过滤与预留，失败时回退原路径 |
| Job × 根域准入 | 候选根域任一节点的 `Idle` 与 `FutureIdle()` 不同 | 不因此拒绝缓存；真实试放仍按原路径选择 Allocate 或 Pipeline，实际操作触及的节点及其全部包含域标脏 |
| 扩展插件与共享状态 | 通过框架注册的 HyperNodeGradient/HyperNodeOrder 回调 | 不按插件名拒绝建缓存；接入方须遵守硬梯度、域状态和回滚契约，并用实际配置验证。HyperNode 不支持 extender 实现 |
| 当前 SubJob 准入 | 有效拓扑未形成可确定最高允许 tier 的 Hard 梯度路径，或不是完整 Gang（`K≠M`） | 当前组走原路径；原始 Soft 经 Session 转换后满足条件则可进入缓存 |
| 当前 SubJob 准入 | 组内已有就绪/放置的 Pod，或 BestEffort Pod | 仍需调度的当前组走原路径；已满足 `SubJobReady` 的组不进入待调度集合。其实际放置若改变域状态，仍须刷新已建缓存；完整 Pending 组可在真实试放时使用 Pipeline |
| 当前 SubJob 准入 | Pod 或 SubJob 有 nominated 节点/HyperNode | 当前组先走原 nomination 路径；失败并清除 nomination 后可重新判断。其他未 nominated 组不因此整体禁用 |
| 同构类与容量 | `MinAvailable`、有效拓扑，或按 TaskOrder 排列的 `Resreq`/`InitResreq`、NodeSelector、NodeAffinity、tolerations 不同；或类别/域记录达到容量上限 | 键不同则另建类，首组重新建索引；容量上限触发时该组走原路径；已建类别仍可复用，不截断候选域。其余 PodSpec、注解、role、priority 等差异本身不拆类 |
| 同构类首次建索引失败 | 候选域数量超限、HyperNodeOrder 返回错误或非有限分数 | 当前组保留原路径；当前根域内对该键只记录一个轻量失败标记，后续同键组直接走原路径，不再重复全域建索引；换根域或 Session 后可重试，其他类不受影响 |
| 域状态 | 节点资源、设备、HyperNode 成员或已放置域改变，包含重叠成员域 | 刷新所有受影响域的版本、粗过滤和分数；无法完整定位或刷新时失效相关类别/根域 |
| 搜索与复验 | 域为 `Unknown`；历史成功域被选中；Queue 额度或其他本组条件变化 | `Unknown` 需用本组 Pod 真试放；历史成功域胜出也必须真试放并逐 Pod 检查 Queue。Queue 不作建缓存前的一次性许可判断 |
| 运行中失败 | 历史成功域真试放失败 | 回滚后仅将失败域降为 `Unknown`，本组走原路径；其他域和后续组继续使用缓存，原路径再次试放成功可更新成功观测 |
| 清理失败 | 候选试放或 `RecoverOperations` 的部分重放清理报错 | 当前组返回空结果与错误，记录日志后继续下一 SubJob；已有根域缓存保留，历史成功域试放报错仅降级该域。根域整体试放的丢弃错误只记日志，最终 Job 方案恢复失败沿用 master 的空结果处理。Session 一致性风险作为通用 `Statement` 问题独立跟踪 |

以下字段差异**本身不禁用缓存，也不拆分同构类**：Pod label、镜像、命令、环境变量、hostPort、卷、注解或 Task role/priority。NodeSelector、NodeAffinity、tolerations 不同会拆类，但不会禁用整个 Job；NodeAffinity 的无序表达式及 tolerations 仅改变声明顺序不拆类。若 role/priority 改变实际 TaskOrder 且导致键中的请求/节点选择序列不同，仍会拆类；其余节点级差异由胜出域真试放处理。其他 Job 的 Pod 声明亲和/反亲和、系统默认的软 `PodTopologySpread` 评分、对其他 PodGroup 的 required/preferred 反亲和、原始 Soft 拓扑经 Session 转换后形成有效梯度、Pod 申请 1/2/4 卡、根域内有 Releasing/Pipelined 资源、Pod 使用 PVC/inline CSI/Ephemeral volume，以及已配置其他 HyperNode 框架插件，也不因此禁用缓存；不同卡数会按资源请求拆类。插件作者须保证其硬梯度与域状态满足上文接入契约。

能建缓存不等于每组都能有效命中：首组建索引、多个根域或多个 Session 重建、大量高分 `Unknown` 域、频繁变脏、类别分散、JobReady 提前结束，以及胜出域复验失败，都会降低实际节省的域试放次数。验收须分别报告准入率、建索引组数、历史成功候选覆盖率、真实试放失败/降级率与实际域试放减少量，不以缓存条目数代替加速效果。

### 3.3 正确性不变量

每次缓存命中必须同时满足：类别输入等价；硬梯度顺序与成员未变；资源过滤和域状态对应当前版本；所选域已用本组 Pod 真试放。要求原路径优选等价的配置，还需保证分数对应当前域版本，且不存在分数严格更高但未经验证的候选域。内置 NTA/GTA 已覆盖这些条件；框架插件须按接入契约自行保证并验证。最终真试放只覆盖 Pod→Node 可行性，不能补验被缓存跳过的硬梯度。

历史一次试放成功只证明当时的一条试放路径可行；被缓存的硬梯度和基础分输入等价、相关域状态未变时，可将其记为 `ReusableFit` 候选提示，省去该域在非胜出情况下的本组试放。未入键的 PodSpec、注解、Task 身份或标签不同都可能使提示失准；最终选中仍必须真试放，失败后完整回滚、将该域降为 `Unknown` 并让当前组重走原路径。当前实现只有现有资源粗过滤用于**排除**候选；它必须仅依赖入键资源和当前域状态，不可从首组节点级谓词失败推导硬不可行。成功观测允许误报，绝不作为跳过胜出域试放的许可。

## 4. 架构方案

### 4.1 组件与职责

现有 `HyperNodeIndex` 已在 Session 拓扑快照中保存节点所属的最细域及其祖先链。本方案在该索引上提供节点→全部包含域的查询：普通树形拓扑直接复用祖先链，仅对节点选择器产生的重叠成员关系补充索引，避免另建一份覆盖所有节点的反向表。NTA 的 Allocate/Deallocate 回调用它更新相关域；`allocate` 使用它标记本组胜出后需要刷新的域。

`subJobPlacementCache` 由 `allocateForJob` 的**单个候选根域试算**拥有；内部按 `subJobPlacementKey` 管理同构类。`subJobPlacementClassCache` 保存梯度及每梯度的域记录和分数索引。`allocateForSubJob` 在通过适用性检查后使用索引；原路径仍是权威回退实现。首版由 `allocate` 私有的 `subJobPlacementContext` 管理开关、缓存、建类状态和指标生命周期；主流程只负责开始根域试算、调度当前组、通知放置变化及结束根域试算。不新增跨插件或跨 Action 的通用缓存接口；配置开关本身不构成正确性证明。

```mermaid
flowchart LR
    A[Session 拓扑与节点快照] --> B[HyperNodeIndex<br/>节点到全部包含域]
    B --> C[NTA Allocate/Deallocate<br/>局部更新账本]
    B --> D[allocateForJob<br/>候选根域试算]
    D --> E[subJobPlacementCache]
    E --> F[subJobPlacementClassCache<br/>梯度与域状态]
    F --> G[ScoreBuckets<br/>最高分候选]
    G --> H[当前 SubJob 真实试放]
    H --> I[Statement 恢复]
    I --> J[变化节点与脏域]
    J --> F
    F -->|无有效证明或异常| K[原 allocateForSubJob]
```

索引不持有跨组可重放的 `Statement`。本组所有临时试放结果只存在于本组选择过程；候选根域放弃时直接销毁整份缓存。此所有权边界避免跨 Session informer 失效协议，也避免把 Job 级 `UnschedulableJobCache` 误用作域级结果缓存。

### 4.2 数据结构

以下为当前 `allocate` 包内的简化模型，遵循现有 `allocateContext`、`nominationPlanEntry` 等包内私有类型的小写命名方式；仅跨包使用的现有 `api.JobID` 等类型保留导出名称。域记录和分数桶原位更新，不依赖不断追加的惰性堆条目。

```go
type subJobPlacementKey string // 有固定字段顺序的域级输入编码

type placementTaskKey struct {
    Resreq       *api.Resource
    InitResreq   *api.Resource
    NodeSelector map[string]string
    NodeAffinity *corev1.NodeAffinity
    Tolerations  []corev1.Toleration // 按内容排序后的副本
}

type subJobPlacementStatus uint8

const (
    placementUnknown subJobPlacementStatus = iota
    placementReusableFit                  // 历史成功的乐观候选，胜出仍须真试放
)

type hyperNodePlacementCacheEntry struct {
    resourceFit bool
    status      subJobPlacementStatus
    baseScore   float64
}

type placementScoreBucket struct {
    fit      []string
    fitIndex map[string]int
    unknown      []string
    unknownIndex map[string]int
}

type subJobGradientCache struct {
    entries        map[string]*hyperNodePlacementCacheEntry
    scoreBuckets   map[float64]*placementScoreBucket
    scores         *btree.BTreeG[float64]
}

type subJobPlacementClassCache struct {
    gradients []*subJobGradientCache
    dirty     sets.Set[string]
    minRes    *api.Resource
    valid     bool
}

type subJobPlacementCache struct {
    rootHyperNodeName string
    classes           map[subJobPlacementKey]*subJobPlacementClassCache // 同构 SubJob 类别 -> 共享的域结果索引
}

```

`classes` 是当前 Job、候选根域和 Session 内的同构 SubJob 类别表，不是按 SubJob ID 保存的一组结果。域级输入得到相同 `subJobPlacementKey` 的多个 SubJob 共用一个 `subJobPlacementClassCache`，其中保存该类别的梯度、各域结果索引和待刷新域。一个 Job 内若所有 1250 个 SubJob 均符合准入条件，且组规模、有效拓扑、每个 Task 的两类资源请求及节点选择声明相同，`classes` 只有一个条目；镜像、卷等其余 PodSpec 差异不额外建类。

`subJobPlacementKey` 使用确定性 JSON 编码，直接按值比较，不设计额外摘要或碰撞校验。键包含 SubJob 最小就绪数 `M`、生效拓扑，以及按 `TaskOrder` 出队的每个 Task 的 `Resreq`、`InitResreq`、`nodeSelector`、`NodeAffinity` 和规范化后的 `tolerations`；Pod 总数 `K` 由序列长度体现。Job、根域和本次 Session 配置由缓存所有权限定。**不把已计算的梯度列表放入键中**，否则每组为查缓存仍需先生成梯度。首组建立的梯度及各域分数存入类别；每次实际放置后，根据变更节点将全部包含域加入该类别的 `dirty` 集合；再次查询前刷新这些域的粗过滤、成功提示与分数，然后清空该类别的集合。串行的单根域试算不需要额外常驻版本号。`valid` 仅表示首组索引初始化成功；根域不再适用时直接丢弃缓存。

`scoreBuckets` 以精确分数映射候选域集合，`scores` 使用仓库已有依赖 `google/btree` 管理非空分数桶。每个桶把历史成功域和 `Unknown` 域分别保存在可按下标访问的数组中，用各自的下标表完成常数时间的增删与抽取。同分桶有历史成功域时直接随机抽一个真试放；否则从随机起点遍历 `Unknown`，首个成功即结束。资源粗过滤未通过的域不进入可选索引；单域分数更新无需扫描全部 `H` 个域，每域仅一条有效记录，避免 1250 组后索引膨胀。

**节点级条件乐观复用：**VCJob 控制器为每个 partition 写入不同的 `volcano.sh/partition-id` Pod label，还为每个 Pod 写入不同的 `volcano.sh/task-index` label 与 annotation；业务也可能改变镜像或卷。首版不把这些字段编入 `subJobPlacementKey`，但把 NodeSelector、NodeAffinity 和 tolerations 纳入键，避免常见节点可选范围差异反复触发失败回退。其余差异可能改变当前组的节点过滤、排序或设备选择，但只影响 `ReusableFit` 这一乐观成功提示：胜出域真试放使用当前 Pod 的实际声明，失败后回滚、将该域降为 `Unknown` 并让当前组走原路径。当前实现不从首组的节点级谓词失败推导不可行；只复用现有资源粗过滤。逐节点容量证书需先核对商用设备资源计量与超卖语义，作为后续扩展。

本策略以**被缓存的硬梯度不依赖任何未入键的 Pod/Task 字段**为边界。内建 NTA 和 GTA 的目标路径已核对；商用 HyperNodeGradient 若按注解、标签、设备型号、role 或其他未入键字段改变候选域，胜出域真试放无法补救漏掉的域，必须由插件保证同类组结果等价、扩展键/失效机制或关闭缓存。HyperNodeOrder 若依赖这些字段，业务须接受软评分近似，或由插件重算相应分数。显式 `PodTopologySpread` 继续按 SubJob 准入条件处理；系统默认软分布评分只在真实节点试放中计算。未入键字段或默认软评分导致胜出域真试放失败时，该域降为 `Unknown`；验收须分别统计此类失败率和回退成本。

### 4.3 内存生命周期与容量

一个调度周期创建一份 Session；`subJobPlacementCache` 则只属于 `allocateForJob` 当前正在试算的一个 Job 候选根域，不按 SubJob 创建，也不保留跨组 `Statement`、Pod 副本或历史试放轨迹。当前 `allocate` 顺序试算候选根域，前一个根域退出后其缓存即不再被引用；Session 关闭后索引随 Session 失去引用，由 Go GC 后续回收，不能假定关闭时 RSS 立即下降。

设 `C` 为同时建索引的同构类数，`H` 为每类实际初始化的域数，`R` 为额外保存的重叠域成员引用数。缓存新增的存活对象目标为 `O(C × H + R)`，而不是 `O(SubJob 数 × H)`；每个域最多一条记录、一个分数桶引用，更新必须原位替换，不能让惰性堆中的旧条目随 1250 组累积。类别键保存规范化输入，不持有整组 Pod 对象；键构建的分配与 CPU 也应在 profile 中确认。当前实现使用域名 map、分数 B-tree 与可随机访问的桶内数组，并将类别数限制为 32、每类初始化的候选域数限制为 4096。是否改成 Session 内稳定域编号和紧凑数组，由商用 heap/alloc profile 决定。

以 6000 节点的目标拓扑估算，一层梯度为 750 域，二层梯度为 94 域；建类时对粗过滤后保留的全部域建立索引，单类记录数至多 844 个，但实际堆占用还包括 map、分数索引、类别键和分配器开销，不能只按 Go 结构体字段估算。节点到域的查询优先复用已有祖先链，避免为普通树形拓扑再复制一份节点成员表。以 HeapAlloc、HeapInuse、allocs 和 GC CPU 的压测结果确定具体表示和容量上限。

风险主要来自大量不同 `subJobPlacementKey` 同时建立近乎相同的域表，或跨多个调度周期反复构建但复用组数很少。实现需设置每个活动根域的类别数和域记录数上限，入表前检查；达到上限时不建立新类别、让该组走原路径；已建立的类别仍供其他同构组复用，不通过丢弃部分候选域来省内存。上限数值由商用配置压测确定，首版不向用户暴露额外调参项。若作业跨很多 Session 才完成，必须把重建分配和 GC CPU 纳入净收益评估；首版不引入对象池。

## 5. 详细方案

### 5.1 初始化与同构类准入

Job 候选根域确定后、进入逐根域试放前，只计算一次与根域无关的 Job 级准入原因，并对本次 Job 的各候选根域复用；根域对象有效性仍逐根域检查。这样多根域试算不重复遍历 Job 全部 Task，且结果不跨 Job 或 Session 保存。Job 级条件不满足时不创建缓存，Pod 级关系或分布约束只让所在 SubJob 旁路。合格时才为当前根域创建 `subJobPlacementCache`。首个合格 SubJob 沿原路径计算梯度、资源过滤、完整域试放和成功域评分；当前实现为所有通过粗过滤的梯度域建立基础分索引，首组最后仍由原调度流程决定和恢复胜出方案。未被首组试放的梯度域保持 `Unknown`，后续若进入其分数桶必须真试放。

首组原路径只为试放成功域计算最终分数；建索引时为所有通过资源粗过滤的域建立当前基础分。首组在某域的成功试放可以作为该时刻的**成功观测**：满足输入等价、状态依赖和可回滚条件时，记为后续组的 `ReusableFit` 候选提示，无需额外证明所有节点选择顺序都成功。首组试放失败保持 `Unknown`，不能导致该域从下组索引中消失。索引初始化成功且原路径正常返回时，即使首组没有可行方案，也保留该类别，避免后续同键组重复建表；这些组仍对 `Unknown` 域真实试放，成功后更新观测。内置 NTA/GTA 的基础分与完整路径等价；其他扩展评分回调被放行，但若依赖完整候选集合，单域建索引所得分数可能不同。历史成功候选失败时保留当前类别索引，原路径对各域的成功试放可更新其观测；刷新失败时只让当前组走原路径，该类在下一组查询前重试刷新。

若首次建索引本身失败，只对**当前 Job 候选根域内的该同构键**记录不可建类，不保留部分生成的梯度与分数。当前组及后续同键组仍按原路径完整试放；后续组不再重复全域建索引。这个状态与已有类别的脏域 `refresh_error` 不同：后者保留有效索引，下一组仍会重试刷新。失败标记占用一个类别名额，和正常类别一起受类别数上限约束；根域试算结束即释放。

后续 SubJob 先核对负载声明、当前状态和 `subJobPlacementKey`；不满足时直接走原路径。**不新增一次性的“整组 Queue 检查”，也不声称 Job 开始时的 Queue 检查能替代 Pod 检查。** 现有路径在 `enqueue` 阶段可检查 `JobEnqueueable`，在 `allocateResourcesForQueues` 每次弹出 Queue 时检查 `Overused`，但 `allocateResourcesForTasks` 仍会在每次候选域试放中、按 Pod 顺序调用 `ssn.Allocatable(queue, task)`；每个成功的 `Statement.Allocate` 还会通过事件更新 proportion/capacity 等队列账本。缓存不保存或复用 Queue 许可：所有执行的 `Unknown` 域试放和最终胜出域试放继续走这条逐 Pod 路径，`JobReady`、Task fit error 与 Gang 判断也保持原调用位置。非胜出域的 `ReusableFit` 是**历史成功候选**，不代表当前队列必然许可整组。在本阶段 `K=M`、Queue 检查只依赖 Queue/Task 状态而不依赖候选节点的前提下，若当前额度不足以放下整组，则所有候选域都不能完成该组；最终真试放会发现这一点。若商用扩展让 Queue 判定依赖域或节点，该技术前提不成立，走原路径。最终真试放若因 Queue 或本组条件失败，在确认试放已回滚后将该域降为 `Unknown`，并执行至多一次原路径，以保留原结果与诊断。

Queue 额度充足时，后续同构组的历史成功候选命中不受 Queue 账本逐组增长影响；胜出域仍按原流程检查本组每个 Pod。额度临界时，历史成功候选可能命中，但胜出域真试放被 `Allocatable` 拒绝，继而回退原路径；失败域降为 `Unknown`，其他索引保留。此时应区分**历史成功候选命中率**与**真试放成功并省去其他域试放的有效加速率**。若全员 Gang 的 Job 总请求超过当前 Queue 可分配额度，缓存不能使 Job 成为可调度；首版不引入另一套 Queue 余量账本或整组预判，先用商用配置测量此类回退的频率与耗时。

### 5.2 域结果状态

缓存状态针对“同一类别、当前域状态”。成功观测是可复用的候选提示；首版不缓存试放失败结果。框架只跟踪被触及节点所属域；外部插件若有未纳入该范围的私有可变状态，须按接入契约调整实现或在该配置下关闭缓存：

| 状态 | 可以省略的计算 | 使用条件 |
| --- | --- | --- |
| `ReusableFit` | 非胜出域的本组完整试放 | 首组真实成功、类别输入等价、域版本未变；作为乐观候选，最终选中仍须真试放，失败则回退原路径 |
| `Unknown` | 无法凭历史结果省略试放 | 若分数可能进入最高分集合，用本组 Pod 完整试放 |

`ReusableFit` 来自**真实成功试放**：首次建索引时，原 `allocateForSubJob` 对实际访问梯度的候选域完整试放；后续 `Unknown` 域试放成功或当前组回退原路径时，成功域也可更新观测。非胜出域的成功 `Statement` 经 `SaveOperations` 保存后再 `Discard`；实际胜出域随后按触及节点标脏。后续组与建索引组在被缓存的硬梯度、内置 HyperNode 分数和资源粗过滤输入上须等价；SubJobReady、Queue 与节点级 PrePredicate、Predicate、NodeOrder、BestNode 和设备选择仍对当前组真实执行，可能因未入键字段得到不同结果。候选域的节点资源、设备状态和拓扑成员须未变，试放与 `Discard` 须无残留副作用。这些条件允许复用“曾成功”的观测，**不保证**后续组的贪心试放必然成功。对卡组/NUMA 等约束，只有它们确实在试放路径执行并成功时才算已验证；延迟到绑定阶段的检查不能由试放成功代证。缓存不重放旧组的 Pod→Node 选择或 `Statement`；选中域仍对本组真实 Pod 试放。

例如，同一组中 Pod A 可选节点 1/2、Pod B 只能选节点 1；首组 A→2、B→1 成功，后续同构组若让 A→1，B 可能失败。本方案不为这种节点顺序另设证明或 `Unknown` 门槛：该域仍是 `ReusableFit` 候选，若被选中，当前组真试放失败后按第 5.5 节回退。它若未被选中，不会造成错误放置；但乐观候选可能进入同分抽签，随机选择分布不承诺与“每域均真试放”完全一致。第一阶段对遵约的插件保留硬梯度约束；内置 NTA/GTA 还保留最高分有效放置。扩展 HyperNodeOrder 是否要求同样的优选等价性由接入约定决定；需把真试放失败率与回退成本纳入验收。

“域未变”若要保持域级决策等价，必须覆盖域结果和评分的**全部**状态依赖，而不只是 `NodeInfo.Idle`。首组最终提交到域 A 后，其他域 B 的资源虽可能未变，但 Pod 间/组间关系、TopologySpread、跨域共享限额或插件私有状态仍可能使 B 的结果变化；首版仅让声明 Pod 级关系/显式 TopologySpread 的组走原路径，不学习其成功观测；后续普通组的节点级关系与分布检查仍在胜出域真试放中重跑，失败即回退。真正影响硬梯度或 HyperNode 基础分的组间依赖仍须整体禁用缓存或实现失效；其余扩展状态由插件接入契约约束。Queue 额度与本组 Gang/fit-error 条件不能由成功观测代替，仍在当前组执行的真实试放及外层流程中按原位置检查。v1.16.0 在 NodeOrder 最高分节点并列时会随机选一个；这类**仅影响域内贪心成败**的差异允许由胜出域真试放与失败回退处理，不增加逐节点排列证明。插件若使硬梯度或其他候选域状态受未跟踪的副作用影响，不符合当前缓存契约，胜出域复验不能补救。

首组**失败观测**不对称：一次试放失败可能只是当前 Pod 顺序、节点顺序或贪心选择失败，不能据此证明该域不存在其他成功放置。即使某插件的失败结果在相同输入下可确定性复现，也需先核对原路径的诊断与下一组状态语义；第一阶段不缓存这类失败。

**逐节点容量证书尚未接入当前实现。** 后续若商用设备资源计量和超卖语义通过验证，可只用证书**证明不可行**，不能把资源余量推断为设备一定可放置。设本组有 `M=K` 个待调度 Pod，且参与此证书的每个 Pod 有相同的有效请求向量 `q`；组内请求不同则跳过这项容量证书，成功观测仍可按完整有序模板判断。仅对严格扣减、无超卖且 `InitResreq` 与实际 `Resreq` 一致的正请求资源维度 `r`，按域内每个候选节点当前空闲量 `a[n,r]` 计算 `u[n] = min_r floor(a[n,r]/q[r])`，负值按 0 处理；若不存在可靠且实际限制放置数的维度，就不签发该证书。`U = min(M, Σu[n])` 是安全上界。只有 `U < M` 且无 FutureIdle/Pipeline 等旁路时，未来才可签发 `ReusableNoFit`；否则保持 `Unknown`，除非有首组成功观测可签发 `ReusableFit`。例如 4 卡 Pod、`M=4`，单个 8 卡节点的上界为 2，可排除该域；两个 8 卡节点的上界为 4，仍需真实试放或历史成功观测。对于 2/4 卡 Pod，这种计算不会误用“节点数小于 Pod 数”作为不可行条件。

2 的幂次请求只使整除容量易于计算，**不证明设备拓扑可分割**。卡组互联、故障卡、NUMA 或设备选择顺序可能令实际可放置数低于标量上界，这不会使 `U<M` 的排除失真。若设备资源被 `api.NewResource` 的 `IgnoredDevicesList` 排除，`NodeInfo.Idle.Get(NPU)` 可能为 0；后续若实现证书，也不得直接使用该值判不可行，除非商用插件提供可审计、可精确读取的设备容量。资源值按 Kubernetes Quantity 的精确单位计算；无法保证取整方向或存在共享/超卖时，不使用该维度签发不可行证书。商用设备检查若未在试放路径执行，首组的 `ReusableFit` 仅表示当前 Session 中可见的调度条件曾通过，不能代表真实设备可绑定；该配置不得在完成设备插件契约验证前启用缓存。首版不新增设备容量接口或逐节点可行下界计算；这类域由当前组真实试放，后续视 profile 和插件契约再扩展。

一次贪心试放失败绝不能升级成 `ReusableNoFit`。若候选域之间的临时试放有共享随机或全局副作用，改变试放顺序可能改变本组结果；首版让该类别整组走原路径。正常路径须保持梯度与分数索引完整、验证可能胜出的 `Unknown` 域，并对胜出历史候选真试放；同分候选中可能含乐观误报，单次抽签分布不承诺与原路径完全一致。

### 5.3 资源过滤、评分与增量失效

现有 `FilterGradientsByMinResource` 逐域汇总 `RealNodesSet` 的 `Idle` 与 `FutureIdle()`。首版缓存是否通过粗过滤；域变脏时重新调用现有 `hyperNodeSatisfiesMinResource`，确保空域、缺失节点与资源求和语义一致。若后续 profile 证明脏域重算仍昂贵，可在同一阶段进一步维护增量资源账本，并先做逐步差分验证。

NTA 的 HyperNode 得分含单域 binpack 基础分和特定并列情况下的 `scoreWithTaskNum` 补分。首版限定全 Pending、Task `NodeName` 为空，使该补分为 0。v1.16.0 的 NTA 基础分按 SubJob 的**全部 `K` 个 Task 请求**计算；即使将来扩展到 `M<K`，也不能擅自把评分请求量改成 `M` 个 Task。NTA 完整评分和索引评分共用同一个单域基础分函数及最终缩放逻辑；不能通过分数量化或容差改变同分集合。当前基础分会遍历 `tasksRequest` 的 Go map，多个加权资源维度下浮点累加顺序可能变化；实现已让共用函数使用固定资源顺序，并在开关关闭与开启时都调用它。非有限分数直接回退原路径。其他 HyperNodeOrder 回调也不按插件名阻断建缓存；若业务要求原路径优选等价，接入方须保证批量评分与单域刷新可分解。若业务接受软评分近似，应明确记录该取舍；硬梯度仍须满足接入契约。

Session 中复用 `HyperNodeIndex` 的节点→最细域及祖先链；普通树形拓扑无需再复制每个节点的祖先列表。对重叠节点选择器，只为实际重叠节点补充其全部包含域，确保不能遗漏非祖先域。NTA 的 Allocate/Deallocate 回调按此索引更新临时资源账本；不再扫描 `ssn.HyperNodes`。**当前根域内任何 SubJob** 经缓存路径或原路径成功恢复操作后，都由同一个更新入口收集实际变化节点，经反向索引取并集，把已初始化的变化域加入各类别自己的待刷新集合；若该次放置还改变梯度成员、排序或其他跨域输入，则删除受影响类别。某类别下一组查询前先计算所有待刷新域的粗过滤与基础分，全部成功后才更新旧分数桶；原有成功观测因域状态变化而失效，`status` 回到 `Unknown`。刷新成功后清空**该类别**的待刷新集合；失败时索引不变、待刷新集合保留，当前组走原路径。候选试放中的 Allocate→Discard 属于临时状态，不标脏跨组域，但必须验证插件设备状态及其他回调也被完整恢复。

显式 `topologySpreadConstraints` 在当前 SubJob 进入缓存前逐组检查，包含 `DoNotSchedule` 与 `ScheduleAnyway`，不解析 selector、拓扑域计数或 `minDomains`。命中的组走完整原路径，不使用或学习缓存；其他普通组仍可使用已建类。旁路组成功放置后按实际触及节点标脏所有包含域；其跨域分布影响只在后续普通组的节点级真试放中体现，缓存不保留节点过滤、节点评分或失败观测。没有显式声明时不检查 `SystemDefaulting` 是否为当前 Pod 生成默认软规则，直接按其他条件判断缓存准入。`nodeorder` 默认注册的 PodTopologySpread Score 在实际试放时照常执行；缓存不持有它的分数或节点选择结果。若胜出域因分布评分改变贪心节点选择而试放失败，先回滚并按第 5.5 节走原路径。

公共 `PrioritizeHyperNodes` 还会按 Go map 顺序累加各插件的浮点分数。仅固定 NTA 内部资源顺序不足以保证单域索引与完整评分稳定一致；实施时已同时固定插件名累加顺序，并增加浮点非结合性回归测试。该改动对开关关闭的原路径同样生效，正式 v1.16.0 对照仍须单独记录评分差异。

### 5.4 按分数选域与最终复验

对当前梯度，从最高分桶开始检查。同分桶若有 `ReusableFit`，先随机抽一个，用**本组真实 Pod**真试放；成功立即返回，失败则把该域降为 `Unknown`，当前组回退原路径完整选域，不沿旧索引直接改选。其他域及类别的缓存保留，后续组继续使用。若该桶没有历史成功候选，从随机起点依次试放 `Unknown` 域，首个成功立即返回，并将该域记为 `ReusableFit`；失败仅写本组临时结果，不更改跨组状态。全部失败才检查下一低分桶或下一梯度。这样仍选择首个有解梯度中的最高可行分数，但不保证同分域与原路径具有相同的随机分布。

`ReusableFit` 最终被选中时仍需调用原 `allocateResourcesForTasks`，用**当前 SubJob 的 Pod**在胜出域完成一次真试放；它会按原路径执行逐 Pod 的 `Allocatable`、`PrePredicateFn`、域内候选节点的 `PredicateNodes`、节点选优和 `Statement.Allocate`，不沿用首组的 Pod→Node 映射。这里不要求对全局所有节点重新过滤。本组刚试放成功的 `Unknown` 直接保留本次成功的 `Statement`，无需先丢弃再恢复，也无需再次运行 Predicate。若选中的 `ReusableFit` 域在本组真试放时因 Queue、Gang、Predicate 或其他原因失败，可能是本组条件变化或历史成功观测的乐观误报；在确认试放回滚并恢复本组入口状态后，仅将该域降为 `Unknown`，当前组至多一次重走原 `allocateForSubJob`。原路径在每个候选域的成功试放也可更新该域的 `ReusableFit` 观测；实际胜出域在当前组放置后会按触及节点标脏，下一组查询前重算并回到 `Unknown`。普通 `Unknown` 域试放失败仅记为本组临时结果，继续检查其他候选。若无梯度可用或需要完整 FitErrors/拒绝原因，在本组失败试放都已回滚后执行原路径生成诊断。

```text
for gradient in original_order:
    initialize_if_first_visit(gradient)
    refresh_dirty_domains(gradient)
    for bucket in descending_score_order:
        if reusable_fit_domains(bucket).non_empty():
            winner = random_choice(reusable_fit_domains(bucket))
            if not full_trial_with_current_pods(winner).success:
                restore_group_state_or_report_subjob_error()
                demote_winner_domain_to_unknown()
                return run_original_path_once_and_record_successes()
            keep_successful_statement()
            mark_changed_domains()
            return
        for domain in unknown_domains_from_random_start(bucket):
            result = full_trial_with_current_pods(domain)
            if result.success:
                keep_successful_statement()
                mark_changed_domains()
                return
run_original_path_for_complete_failure_diagnostics()
```

内置 NTA/GTA 路径的精确性前提是现有聚合资源粗过滤不错误排除域、索引分数与当前完整评分一致、未知域试放可按分数顺序独立验证。明确检测到的刷新或分数异常仍整组回退。框架无法自动检测外部插件的隐藏依赖，接入方须按契约验证；若业务接受软评分近似，只放宽优选等价性。极端碎片化时高分 `Unknown` 可能很多，最坏仍需遍历全部候选；第一阶段不会用访问预算改变内置路径的选优语义。

### 5.5 事务与回退

原 `allocateForSubJob` 对每个候选域复制 `SubJobWorksheet`，调用 `allocateResourcesForTasks`；失败时后者自行 `stmt.Discard()`，成功时调用方先 `SaveOperations(stmt)` 再 `stmt.Discard()`，并恢复试放前的 Job/SubJob HyperNode 放置字段。选定胜出域后，新的 `finalStmt` 通过 `RecoverOperations` 重放所保存的当前组操作；外层 `allocateForJob` 对各 Job 根域也采用“保存操作→丢弃试放→恢复胜出”的模式。缓存路径无需比较同分桶内所有可行域，因此对首个成功域直接保留当前 `Statement`；不保存跨组 `Statement`，也不新增通用事务层。首版真实试放沿用原路径的 `Allocate` 和 `Pipeline`；两者成功后均按触及节点标脏，候选试放丢弃时均须确认回滚。缓存不把 Pipeline 当作 Pod 已 Ready，也不凭当前 Idle 不足签发不可行结果。

`Discard` 不是通用的内存快照恢复。前置实现已让 `Statement.Allocate` 记录原 `Pod.Spec.NodeName`，在分配失败、丢弃或提交失败时恢复该字段；`SaveOperations` 克隆 Task 时仍保留同一 Pod 指针，因此后续任何会修改 Pod 注解、设备状态等输入的试放回调仍须单独核对可逆性。缓存实现必须对比开启/关闭时后续候选的输入与结果，不能仅因调用了 `Discard()` 就假定全部插件私有状态已恢复。

因此回退分三种情况，不能合并为一条“异常时重试”：

1. **尚未试放就发现准入、键或索引失效。** 直接调用原 `allocateForSubJob`，无需事务恢复。
2. **历史成功候选选中的域真试放失败。** `Unknown` 域试放失败是正常候选结果，恢复该次临时状态后继续搜索；`ReusableFit` 胜出域失败时，复用 `allocateResourcesForTasks` 的失败 `DiscardWithError`，恢复 Job/SubJob 放置字段，并把该域的状态降为 `Unknown`。当前组不沿旧索引改选，至多一次执行原 `allocateForSubJob`，以保留完整选域和失败诊断。缓存路径在每次换域前与原路径一样清理当前 SubJob 的 `NodesFitErrors`；回退前恢复入口的 `NodesFitErrors` 和 `JobFitErrors`，避免失败记录污染原路径。原路径对每个候选域做真实试放；成功域可重新标记为 `ReusableFit`，失败域保持 `Unknown`，不能把一次失败缓存为永久不可行。原路径选中的域在实际放置后按触及节点标脏，下组查询前刷新。当前 Job/根域的其他缓存项及其他根域均继续可用。SubJob 试放或清理返回错误时，外层记录 Job、SubJob、候选根域和错误，继续处理同一 Job 的下一组。历史成功域的当前试放返回错误时，同样仅将该域降为 `Unknown`；已建立的根域和其他类别索引继续保留。`Pipeline` 的 Deallocate 回调错误由 `unPipeline` 上报给当前试放调用方，不能当作清理成功。Queue 拒绝也可能导致域级降级，但不证明该域资源或节点条件永久不可行。
3. **原路径的 `RecoverOperations` 在恢复胜出操作时失败。** 缓存命中路径直接保留当前成功的 `Statement`，不新增重放；但首组建表和缓存回退仍会进入原路径。重放失败可能已处理前几个 Pod，不能直接重试。`Statement.Allocate` 会上报自身回滚错误，`RecoverOperations` 自动丢弃本次恢复新增的操作，`DiscardWithError` 返回清理结果；SubJob 恢复失败后返回本组空结果与错误，由外层记录日志并继续下一 SubJob。成功组仍参与原有 JobReady、JobPipelined 和 Gang 判定。根域整体试放的丢弃错误也只记录日志，继续原有候选评估；最终 Job 方案的恢复失败则沿用 master 的处理，当前 Job 返回空结果。缓存开关两侧遵循相同推进方式。回归测试覆盖清理成功的重放失败、清理回调报错、后续组继续试放以及部分/全量 Gang 的提交门槛。

`Unknown` 表示可行性尚未由当前组证实，仍要求有当前有效的基础分，不能用它掩盖刷新评分失败。刷新采用先计算、后提交：所有待刷新域的粗过滤和分数均成功后，才批量替换该类别的旧分数桶并清空待刷新集合。若任一域刷新失败，旧索引及待刷新集合保持原样；当前组直接走完整原路径，不从旧索引选域，也不学习本次原路径的成功观测。原路径实际放置后仍按触及节点标脏所有类别，下个同构组可重试刷新。其他类别及其他根域的缓存不受影响。若同一插件持续失败，该类别会持续回退，不能把旧分数当作有效分数继续使用；若原路径返回错误，记录日志并继续下一 SubJob，沿用 master 的外层推进方式；已有根域索引继续保留。

`refresh_error` 仅发生在**已有有效类别、且前一组放置标脏某域后，下一同构组刷新该域**时；普通节点过滤失败或 `ReusableFit` 胜出域真试放失败不属于此原因。刷新会调用 `PrioritizeHyperNodes` 对单域重算：HyperNodeOrder 插件返回 error、结果不能形成恰好一个单域分数，或分数为 `NaN`/`Inf`，都会报错。记录低基数 `fallback/refresh_error`，日志保留插件错误和 Job/SubJob/根域信息。该错误只旁路当前组；待刷新域下次仍可重试，不禁用整个根域缓存。

上述真试放与重放发生在本次 Session 的 `Statement.Commit` 前。若之后异步 PreBind 或 Kubernetes Bind 失败，已经超出这份候选根域缓存的生命周期；沿用现有任务 resync/后续 Session 重试路径，不用旧缓存结果在原 Session 内改选域。

这里的完整回滚仍要求目标路径的设备与扩展回调可逆；如果其私有状态无法随现有 Deallocate 恢复，就不能复用历史成功结果。根域整体正常回滚时销毁缓存，不反向恢复各域状态。

同一 Task 在不同候选域的试放和胜出方案重放中可能经历多轮 Allocate/Deallocate；这不等于对**同一次放置**重复释放。`Statement.Allocate` 的回调失败会触发一次补偿 Deallocate，失败操作不写入 `Statement.operations`；`RecoverOperations` 只丢弃此前成功写入的操作，`discardFrom` 清空已丢弃记录。设备/扩展回调仍须只释放自己实际预留的状态，并能处理本轮 Allocate 尚未完成时的补偿。当前 `predicates` 对 `Devices.Release` 失败只写日志、未设置 `event.Err`，可能使上层误判回滚成功；该错误传播需在商用设备路径专项修正与验证，不能由上述操作次数测试代替。

缓存不能把“未访问低分域的失败详情”当作完整诊断，也不能凭索引直接把 Job 标成 Unschedulable。启用 `UnschedulableJobCache` 拒绝跟踪时首版直接走原路径。缓存容量达到上限时，不再建立新类别，未命中现有类别的 SubJob 走原路径；已有类别仍可复用，不裁剪候选域来控制内存。

## 6. 关键时序

### 6.1 首组建立缓存与后续组命中

```mermaid
sequenceDiagram
    participant A as allocateForJob
    participant C as subJobPlacementCache
    participant P as 插件与原试放路径
    participant I as 域分数索引
    participant S as Statement
    A->>C: 创建当前候选根域缓存
    A->>P: 首个 SubJob 原路径完整梯度/过滤/试放/评分
    P-->>C: 实际访问梯度、域状态与分数
    C->>I: 建立当前梯度分数桶
    P->>S: 恢复首组胜出操作
    S-->>C: 变化节点及全部包含域标脏
    A->>C: 下一个同构 SubJob
    C->>C: 校验负载声明、同构键和域版本
    C->>I: 仅刷新脏域并查最高分桶
    I-->>C: 历史成功候选及可能胜出的未知域
    C->>P: 用本组 Pod 验证必要未知域和胜出域
    P->>S: 保留当前组成功试放的 Statement
    S-->>C: 推进变化域版本
    C-->>A: 返回经当前 Pod 验证的调度结果
```

### 6.2 异常回退与根域切换

```mermaid
sequenceDiagram
    participant A as allocateForJob
    participant C as subJobPlacementCache
    participant P as 当前组缓存试放
    participant O as 原 allocateForSubJob
    participant S as Statement
    A->>C: 请求调度当前 SubJob
    C->>P: 验证高分未知域/胜出域
    alt 试放前发现缓存不适用
        C->>O: 直接走原路径
    else ReusableFit 胜出域真试放失败
        P->>S: 按现有路径 Discard
        C->>C: 恢复组局部状态，仅将失败域降为 Unknown
        C->>O: 当前组至多一次原路径重试
        O->>C: 成功试放域更新为 ReusableFit
        O-->>A: 原路径结果，保留当前根域其他缓存项
    else SubJob 试放清理或重放报错
        P->>S: 按原路径尝试清理临时操作
        C->>C: 历史成功域降为 Unknown，保留根域索引
        C-->>A: 返回当前组空结果与错误
        A->>A: 记录日志并继续下一 SubJob
    end
    A->>C: 切换其他根域时仍可独立建缓存
    A->>C: 根域退出或 Session 结束时销毁该根域缓存
```

## 7. 用户行为与用法

本能力是调度器侧的优化。工作负载用户仍按现有 VCJob 拓扑与 partitionPolicy 声明 Job/SubJob 约束；不添加新的 Job 字段。当前开发分支的 `allocate` action **默认开启**缓存，无需增加配置；需要关闭时，在 `volcano-scheduler.conf` 的 `allocate` action 参数中显式设置 `subjobPlacementCacheEnable: false`。该参数**仅影响 `allocate`**，不会开启 `gangpreempt` 或 `gangreclaim` 的缓存，也不会改变其他 Action 的配置。正式 v1.16.0 不识别该参数：

```yaml
actions: "enqueue, allocate, backfill"
configurations:
  - name: allocate
    arguments:
      subjobPlacementCacheEnable: false
tiers:
  - plugins:
      - name: priority
      - name: gang
      - name: conformance
  - plugins:
      - name: predicates
      - name: nodeorder
      - name: network-topology-aware
```

管理员应保留商用环境原有 actions、tiers 和插件配置；需要关闭时仅在对应 `allocate` 配置中增加上述参数。默认开启不代表所有 Job 都能命中：调度器按当前 Job 的有效 Pod/PodGroup 声明、同构键和状态边界判断是否适用；不适用的负载自动走原路径。若商用插件不满足前述梯度、失效与回滚契约，应显式关闭缓存，直到完成接入验证。关闭参数后，新 Session 不再建缓存；配置变更不在已有根域试算中途改变语义。

下面是**使用现有 VCJob 字段的负载片段**，说明目标场景的用户声明方式；具体 NPU 扩展资源名和 tier 编号由集群实际配置决定。完整压测需生成相应 HyperNode、节点和 5000 个 Pod，并核对各组确实为 4 Pod。

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: training-40000-npu
spec:
  schedulerName: volcano
  minAvailable: 5000 # 压测选择全员 Job Gang；缓存本身不要求此值等于 5000
  networkTopology:
    mode: hard
    highestTierAllowed: 3
  tasks:
    - name: worker
      replicas: 5000
      partitionPolicy:
        totalPartitions: 1250
        partitionSize: 4
        networkTopology:
          mode: hard
          highestTierAllowed: 2
      template:
        spec:
          containers:
            - name: trainer
              image: example.com/trainer:tag
              resources:
                requests:
                  example.com/npu: "8"
                limits:
                  example.com/npu: "8"
```

对用户可观察行为应保持一致：Pod 能否调度、根域与 SubJob 硬拓扑约束、Gang/Queue 判定和失败原因仍由原语义决定；同分随机时，不要求两次运行选中同一 HyperNode。管理员通过低基数指标查看适用率、历史成功候选覆盖率、未知域复验率、完整域试放次数和回退原因，确认优化是否真正命中商用配置。

## 8. Use case 与预期行为

### 8.1 业务 Use Case

| 场景 | 作业组织方式 | 本能力的预期作用 |
| --- | --- | --- |
| BUC1：万卡级大模型训练集中启动 | 一个 VCJob、1250 个同构 SubJob 同时参与同一根域试算 | 主验收场景；比较 Pod 创建完成到全部绑定时间及 scheduler 内部重复计算量 |
| BUC2：离线批量推理 | 一个 Job 将大量同构多 Pod 推理分片表示为 SubJob | 若插件和拓扑契约通过，可复用同一索引；应单独测量，不从训练结果外推 |
| BUC3：在线推理逐批扩容 | 独立 Pod/Deployment 或不同 Job 分批进入多个 Session | 不依赖本缓存；保留原调度行为，若有性能问题需分析 Pod 级路径 |
| BUC4：小规模训练或异构组 | 单组/少量组，或每组资源与约束明显不同 | 命中机会少或建索引不划算；应自动走原路径或显示低适用率，不承诺收益 |

### 8.2 调度与正确性 Use Case

| 场景 | 输入/触发 | 预期行为与关键验证 |
| --- | --- | --- |
| UC1：同构整卡训练 | 1250 组，每组 4×8 NPU，无排除性负载声明 | 首组建索引并记录真实成功域；后续主要刷新变化域、从最高分桶选候选，胜出域真试放；比较完整域试放次数、回退率和总耗时 |
| UC1a：首版范围外的拓扑与 Gang | 无可确定上限的有效组梯度路径、部分 Gang `M<K` 或已有 Pod 放置 | 当前组走原路径；验证其实际放置造成的相关域刷新或类别失效，避免影响之后的合格组 |
| UC1b：Pod/SubGroup 间关系与分布约束 | 一个 Job 内混合普通组与声明 Pod 间亲和/反亲和或显式 `topologySpreadConstraints` 的组；将来声明 SubGroup 间关系另测 | 仅声明策略的组走原路径，不建类、不学习成功观测；放置后标脏触及域，后续普通组仍命中且胜出域真试放。真正影响硬梯度/HyperNode 基础分的组间关系不适用此旁路方案 |
| UC1c：其他 Pod 的反向约束与标签差异 | 其他 Job 的已放置 Pod 有 required/preferred 亲和/反亲和，分别构造 selector 只匹配首组、只匹配后续组和均不匹配；另构造设备标签规则 | 不因外部 Pod 或标签差异而全局禁用缓存；同构类可复用乐观成功提示，但绝不把首组谓词失败缓存为不可行；胜出域用当前标签真试放，失败后该域降为 `Unknown`，由原路径给出当前组结果；对照原路径核对最高分有效域与节点选择 |
| UC1d：Soft 转换与有效拓扑等价 | Job Soft + SubJob Hard、Job Hard + SubJob Soft、两级均 Soft，分别构造有效上限及根域相同或不同的同构组 | 只在有效梯度、评分输入和根域等价时复用；与关闭缓存的原路径比较梯度、评分及最终放置约束；随机试放导致的单次集合差异单独分析；有效上限变化时重建或失效 |
| UC1e：PodGroup 级反亲和 | 当前 Job 声明对其他 PodGroup 的 required、preferred 或两者兼有规则，匹配的对端 PodGroup 已占用部分域 | 当前 Job 可建缓存；required 与原路径得到相同的候选梯度，preferred 与原路径得到相同的域评分；本 Job 连续放置 SubJob 不因自身占用使对端约束变化；根域或 Session 变化时重新建索引 |
| UC2：域资源逐步耗尽 | 某胜出域的空闲整卡节点从 4 降到 3 | 所有包含该节点的域版本推进；该域历史成功观测与分数刷新，不会凭旧 `ReusableFit` 越过版本检查 |
| UC2a：首组无可行方案 | 聚合资源粗过滤通过、索引初始化成功，但首组在全部域试放失败；后续同键组分别仍失败或因节点级输入差异变得可行 | 保留初始化成功的同一类别，未成功域保持 `Unknown`；后续组继续真实试放，成功后更新观测，避免重复全域建表 |
| UC3：高分未知域 | 设备/谓词结果没有可复用的历史成功观测 | 该域若可能胜出必须真试放；首个成功即可返回，失败仅记本组临时结果 |
| UC4：同分域 | 多个域基础分完全相同 | 历史成功候选先真试放；若没有，则从随机起点尝试未知域，首个成功即返回；同分选择分布可与原路径不同 |
| UC5：碎片化与近似同构 | NodeSelector/NodeAffinity/tolerations 不同，或其他 Pod 约束与节点可用性随顺序变化 | 节点选择声明不同则分别建类；其他约束与组内贪心顺序差异由胜出域真试放和失败回退处理，不能把上组失败当永久失败 |
| UC5a：节点可容纳多 Pod | 8 卡节点上请求 2/4 NPU，另含 CPU/内存限制；分别构造完整、残缺和拓扑受限卡组 | 首版仅沿用现有聚合资源粗过滤，首组真实成功可记乐观候选，胜出时仍需当前组真试放；不得仅凭节点数排除多 Pod/节点场景。`U<M` 的逐节点容量证书只属于后续扩展 |
| UC5c：首组成功观测复用 | 首组在多个域真实试放成功，最终只占用域 A；随后分别测试未变域 B、已变域 A、域内最高分节点随机并列和跨域插件状态变化 | B 在输入等价、状态未变且回滚完整时可保持 `ReusableFit`；随机选择导致胜出域真试放失败时仅将该域降为 `Unknown` 并让当前组重走原路径；A 与跨域依赖变化的域须失效并重算或真实试放 |
| UC6：重叠域/多个梯度 | 节点属于祖先域和标签形成的重叠域；低层梯度无解 | 刷新全部包含域；按原梯度顺序进入下一梯度，不跨梯度混排分数 |
| UC6a：显式 PodTopologySpread | 一个 SubJob 的任一 Pod 声明硬或软 `topologySpreadConstraints` | 仅该组走原路径；其他普通组继续使用缓存，分别核对硬/软规则的原有结果 |
| UC6b：仅系统默认软分布约束 | Pod 无显式 `topologySpreadConstraints`，分别构造匹配与不匹配其标签的 Service/控制器选择器；再让先前 SubJob 放置改变 hostname/zone 计数 | 两种情况均可建缓存；胜出域必须用当前 Pod 运行默认非零权重的 `nodeorder` Score 并真实试放；评分改变导致历史成功提示失准时回滚并将该域降为 `Unknown`。与关闭缓存的原路径比较最高分有效域、实际节点分数和放置，记录回退率与耗时 |
| UC7：试放及重放异常 | `ReusableFit` 胜出域当前 Pod 真试放失败；分别构造可解释的本组条件失败、未知 Predicate/设备失败、普通 `Unknown` 域失败，以及 `RecoverOperations` 在第二个及以后 Pod 失败 | 历史成功候选胜出域失败且回滚完成时仅将该域降为 `Unknown`，本组至多一次原路径重试；原路径成功试放的域更新为 `ReusableFit`，本 Job 当前根域的其他域和后续组继续复用缓存。`Unknown` 失败只影响本组候选；SubJob 清理或重放报错后记录日志，继续同一 Job 的下一组并保留根域缓存；最终提交仍须满足 Job 的 Gang 门槛。核对 Task/Pod 节点字段、设备注解、回调账本及回退前后 fit errors/拒绝跟踪 |
| UC7a：Queue 动态变化 | Job 已进入 `allocate`；首组成功后 Queue 余额仅够下组部分 Pod | Queue 弹出时仍检查 `Overused`；每个实际试放 Pod 继续检查 `Allocatable`，胜出域试放失败后按原路径生成结果，不把首组的 Queue 许可缓存为后续组许可 |
| UC8：不支持能力/容量上限 | 启用拒绝跟踪或缓存达到内存上限 | 自动走原路径；不截断候选域、不改变最终诊断。扩展插件缺少域级等价性契约不再触发准入回退 |

UC1 是性能主场景；UC2–UC8 用于证明“计算减少”没有改变调度语义。节点选择随机并列是 `ReusableFit` 乐观观测和失败回退的重点验收边界，不改变原有选节点策略。

## 9. 性能模型、观测与验收

设 `S` 为同类 SubJob 数、`H` 为首次访问的候选域总数、`F` 为一次完整域试放成本、`D` 为本组变化域数、`N_d` 为脏域平均成员节点数、`H_u` 为必须真试放的高分未知域数、`K` 为本组 Pod 数、`A` 为变化节点平均所属域数。原路径的域试放接近 `O(S × H × F)`，另有每组全域资源过滤、评分和 NTA 回调扫描。索引常见路径的目标为：

```text
冷启动：O(H × (F + N_d) + H log H + 拓扑成员关系总数)
后续每组：O(D × N_d + (D + 1) log H + (H_u + 1) × F + K × A + T)
```

`T` 是分数桶维护与同分抽取成本；桶内全为历史成功候选时，抽取可做到 `O(1)`。上式按主场景 `C=1` 个同构类估算；多个类别时，每次放置还需为各类别标记已初始化的变化域，额外成本与 `C×D` 同阶，故要限制活动类别数。若重叠域使 `A` 接近 `H`，收益会下降；极端情况下仍是全域工作。若实际每组访问 750 域，原路径 1250 组最多约 93.75 万次域试放；假定首组访问 750 域、后续每组仅真试放一个胜出域，则约 1999 次。**这是理想工作量示意，不是时间预测或实测结果；声明显式 TopologySpread 的 SubJob 不走这条缓存路径。**

当前开发分支先暴露三组聚合指标，统一由 `pkg/scheduler/metrics` 管理；正式 v1.16.0 尚无这些指标。名称中的 `volcano_` 沿用现有 Subsystem。`result`、`reason` 等标签只使用代码定义的有限枚举，不能写入 Job、Pod、Queue、HyperNode 名称、插件错误文本或同构类键。

| 建议指标（类型） | 统计口径与诊断价值 |
| --- | --- |
| `volcano_subjob_placement_cache_decisions_total{result,reason}`（Counter） | `result` 为 `admit`、`build`、`hit`、`bypass` 或 `fallback`；`reason` 为代码内固定枚举，见下文。它记录决策事件，不等于每组恰好一条。 |
| `volcano_subjob_placement_cache_domain_work_total{operation,path}`（Counter） | `path` 为 `original` 或 `cache`。原路径统计梯度构建、资源过滤、域试放、域评分；缓存路径统计建类、查类、脏域刷新、历史成功提示、未知域试放、胜出复验及失效。对照 `domain_trial` 时还要加上缓存的 `winner_trial`。 |
| `volcano_subjob_placement_cache_duration_seconds{phase}`（Histogram） | 开启缓存且本次 action 实际进入可建缓存的 Job 根域时记录一次 `allocate_session`，覆盖本次 allocate action 的总耗时；SubJob 细分用独立 CPU profile 分析。 |

热点循环只更新 Action 内的低基数计数表，在本次 allocate action 结束时批量写入 Counter；单个 SubJob 结束时不会立即体现在 Prometheus 中。默认开启时也仅在首次尝试有显式 SubGroup 且存在实际 HyperNode 的 Job 根域时分配指标缓冲；没有实际 HyperNode、没有显式 SubGroup 或显式关闭时不采集本组缓存指标。不对每个节点、候选域或 SubJob 调用 `WithLabelValues`。根据准入、建类、命中和回退事件计算缓存覆盖，再用域试放数、耗时和 CPU profile 判断**实际收益**；单看候选命中率不能证明加速。常态不增设逐 Job 指标；调试个案用已有事件/日志关联 Job，并用 HeapAlloc/HeapInuse、每周期分配与 GC/RSS 分析剩余热点。端到端“最后一个 Pod 创建完成至全部绑定”由压测工具计时，不能用 scheduler 内部直方图代替。活动缓存条目 Gauge 与胜出域来源细分指标留待商用压测确认是否需要，不能把未实现的指标当作现有能力。

原 `bypass/job_policy_or_state` 已拆成固定原因，便于区分优化覆盖损失；同一根域只记录一个按固定优先级选择的 Job 级原因，Pod 级原因则按实际进入的 SubJob 记录；同组有多项策略时也按固定优先级记录一项。`bypass` 的 `reason` 包括：Job/根域级 `invalid_context`、`rejection_tracking`、`skipped_tasks`、`queue_nodegroup_limit`、`task_topology_affinity`、`task_topology_anti_affinity`、`task_topology_order`、`missing_task`、`scheduling_gate`、`dra_request`、`resource_claim`；SubJob 级 `pod_affinity`、`pod_anti_affinity`、`topology_spread`、`subjob_state_or_key`、`class_limit`、`class_initialization_failed`。其余决策保持 `admit/root`、`build/class`、`hit/winner_succeeded`，以及 `fallback/class_initialization_failed`、`fallback/refresh_error`、`winner_retry_failed`、`no_candidate`。这些标签不携带对象名或错误文本；刷新错误详情只进日志。

NTA 的节点成员访问在插件内聚合，Session 关闭时写入独立的 `volcano_hypernode_membership_visits_total{event}`。缓存命中、回退和脏域工作量已接入上述指标；商用基准仍需记录这些指标与实际端到端耗时的关系。

内置 NTA/GTA 路径的正确性以**同一代码版本、开关关闭**的原路径为 oracle。对确定性场景对照梯度、域评分、最终放置、资源账和失败诊断；对随机节点/域并列场景，核对每次最终选中的域确实在当前 Pod 真试放中成功、位于本次最高分候选梯度，及失败后完整回滚并重走原路径。乐观成功观测允许改变同分域的单次抽签与选择分布，不要求它与逐域真试放路径逐次一致；但内置路径不允许因索引遗漏而跳过严格更高分、尚未验证的候选，或把未经证明的失败用于排除候选。其他扩展梯度/评分回调需独立对照；本轮放宽准入不代表已通过这些检查。NTA 固定浮点累加顺序是双方共用的前置改动，须单独记录它相对未修改 v1.16.0 的评分差异；正式 v1.16.0 仍保留为性能基线。测试覆盖第 8 节所有用例、首组成功观测的等价与失效边界，以及 1/2/4/8 卡、CPU/内存先耗尽、设备资源被忽略、碎片/故障卡、插件分配失败及不同节点顺序。

性能以**Pod 创建完成到全部绑定 < 60 秒**为目标，同时报告提交到全部绑定、P50/P95、scheduler CPU/峰值内存及上述内部工作量。用正式商用插件配置、真实 NPU 插件或经验证的等价适配进行 A/B；正式 v1.16.0、仅反向索引、完整第一阶段三组对照，统一 CPU 限额、QPS/Burst、日志和负载脚本。2100 节点/16000 NPU 与 6000 节点/5000 Pod 场景各至少三次无 pprof 计时，再独立采 CPU profile 和 heap/alloc profile。另保持 Job 规模不变，对 2000、5000、10000 节点测试候选域增长的影响；再用多个连续 Session 测试同一作业分批完成时的建表分配与 GC。分别在前期、中期、末期 SubJob 注入一次可完整回滚的 `ReusableFit` 真试放失败，记录当前组原路径试放数、失败域降级后的后续命中率和总耗时；单根域及多根域场景都须报告域级降级频率，不能只报告无回退的理想路径。本地 2100 节点 KWOK A/B 已初步满足 60 秒目标，但商用与 6000 节点验收、缓存内存开销仍未完成。

性能工具和测试输入单独保留在[开发验证分支](https://github.com/wangyang0616/volcano/tree/d61e943da/benchmark)，不随功能 PR 提交。其中 `benchmark/testcases/gang/cases/subjob-hypernode-{2100,6000}.yaml` 与 `benchmark/README.md` 给出两个规模的 KWOK 标量资源输入、三层 HyperNode 生成方法及开关 A/B 配置。2100 节点档位申请 16000 张 NPU，500 个四 Pod SubJob；6000 节点档位申请 40000 张 NPU，1250 个四 Pod SubJob。该输入用于先确认同一调度器实现的相对收益和热点。测试程序记录提交至全部 Pod 绑定以及最后一个 Pod 创建完成至全部绑定的墙钟时间，以 `spec.nodeName` 为绑定依据；建 Pod 与调度可重叠，后一个数不能解释为纯 scheduler 耗时。`collect-pod-latency` 基于 PodScheduled 条件；若 KWOK 保留旧的 False 条件，该脚本不能用作绑定时间依据。正式验收仍须按上文采集 scheduler 内部耗时和商用设备插件数据。KWOK 节点脚本已用假 `kubectl` 验证精确生成 2100/6000 节点及其 263/750 个一层域；2100 档位另验证了 33 个二层域和一个三层根域。本地 Kind/KWOK 2100 节点场景已完成两次开关 A/B，详情见 [实测记录](https://github.com/wangyang0616/volcano/blob/d61e943da/docs/design/hypernode-subjob-placement-cache-2100-local-ab.md)；6000 节点与真实设备集群尚未压测。

小规模自动看护用例位于 `test/e2e/hypernode/subjob_placement_cache_test.go`，使用 8 个 KWOK 节点与三层 HyperNode。现有四条专项用例分别验证同构组的拓扑落点与缓存建类/命中、Pod 反亲和声明的原路径回退、预占 4 卡后 2 卡 Pod 的碎片化放置，以及显式 PodTopologySpread 声明的原路径回退。碎片用例使用 KWOK 节点的 `example.com/npu` 标量资源，不代表真实设备插件验证。`.github/workflows/e2e_hypernode.yaml` 复用标准 CI 调度器配置，不显式设置该开关，以验证默认开启路径。本地 Kind v0.29.0/Kubernetes v1.34.0 已基于生产代码提交 `906787894` 运行四条专项用例，4/4 通过；同轮常规 HyperNode 回归 44/44 通过，独立控制器运行用例 4/4 通过。相关 scheduler 组件的 17 个包完成 race 回归并全部通过。后续 `a444f67e2` 仅删除重复的专项 CI 配置，未修改生产 Go 代码。社区 CI 运行结果仍待流水线确认，且小规模正确性用例不能替代上述大规模商用性能验收。

缓存专项 UT 原有八组风险场景覆盖 1/2/4/8 卡标量资源与静态碎片的开关对照、命中后重新执行动态节点评分、其他 Pod 的反向 PodAntiAffinity、第二个 Pod 失败后的资源回滚、单域评分刷新异常的原路径回退、重叠 HyperNode 的脏域标记、根域与 Job 试算隔离，以及类别数/候选域上限。本次再补 Job 级指标原因、三类 Pod 策略的 SubJob 级旁路、普通组跨过旁路组继续复用、同 Session 新放置的 required 反亲和和快照索引回滚。现有测试使用框架内置或测试回调；默认软 PodTopologySpread 的实际 `nodeorder` 评分、真实 NPU 设备插件和商用扩展插件仍需独立验证。

## 10. 实施顺序与代码落点

| 阶段 | 主要改动 | 完成标准 |
| --- | --- | --- |
| 0. 可观测性 | `allocate`、NTA 回调和评分埋点 | 能区分梯度、过滤、试放、NodeOrder、HyperNodeOrder 与回退成本 |
| 1. 反向成员索引 | `pkg/scheduler/api/hyper_node_index.go` 和 NTA Allocate/Deallocate 回调 | 节点查询覆盖祖先/重叠域；资源账本与旧扫描差分一致 |
| 2. 同构类与域状态 | `allocateForSubJob` 接入内部缓存组件 | 首组原路径；历史成功候选失败后仅该域降为 `Unknown`，当前组回退，后续组仍可复用；无误判与状态残留 |
| 3. 梯度、资源和分数索引 | NTA 共用固定资源顺序的单域评分函数；`allocate` 维护域版本与分数桶 | 命中后不再每组遍历全体域；内置路径评分与梯度一致，随机路径仍以胜出域真试放和失败回退确认节点级有效放置 |
| 4. 商用负载覆盖 | 验证负载声明准入、真实 NPU 试放及回调可逆性 | 适用率、历史成功候选覆盖率、回退率可观测 |
| 5. 大规模验收 | 2100/6000 节点压测及 CPU profile | 有证据判断是否达到 60 秒及剩余瓶颈 |

当前实现由 `pkg/scheduler/actions/allocate/subjob_placement_cache.go` 封装类别键、域记录与分数索引；`subjob_placement_context.go` 管理候选根域和 Session 生命周期；`subjob_placement_metrics.go` 负责指标缓冲；`allocate.go` 保留少量接入点并继续掌握真实试放与原路径回退。反向成员查询位于现有 `HyperNodeIndex`，`pkg/scheduler/metrics` 提供低基数指标。NTA 现有批量评分在完整 Pending SubJob 上的任务数并列加分恒为 0，因此当前缓存对内置 NTA/GTA 评分按域刷新；其他 HyperNode 框架插件可按相同缓存接口进入，但接入方须验证硬梯度与状态失效契约。配置参数 `subjobPlacementCacheEnable` 默认 `true`，只在 `allocate` 的配置项中读取；显式设为 `false` 可关闭。首版不暴露候选置信度阈值或搜索预算。后续若 `gangpreempt` / `gangreclaim` 接入，应由各自 Action 独立控制，并在验证试放语义后再抽取可共享的键与失效机制，不能隐式读取 `allocate` 的参数。

### 10.1 实现期验证与结论记录

以下事项随对应阶段实现验证，不在设计阶段推定为已满足。每项完成后在本节写明**结论（通过、限定回退或未通过）、代码与测试证据**；性能项还需附商用配置和 A/B 数据。正确性项未通过时须修复或使受影响负载走原路径；若无法可靠隔离，发布前应重新评估默认开启的决定，不能仅凭理论分析放宽准入。

| 待验证事项 | 对应阶段与明确结论所需证据 | 当前状态 |
| --- | --- | --- |
| 同构键与商用 NPU 插件契约 | 阶段 2、4：列出目标路径实际读取的 Pod/组字段及状态；验证 TaskOrder、过滤、设备选择、回调可逆性及节点随机并列时的胜出域真试放和失败回退；给出目标负载的准入率。扩展回调的域级差异单独报告 | 内置路径的同构复用和标签差异测试已通过；原先 ServiceAccount 投射卷名规范化测试由更宽的 PodSpec 差异共类测试取代。本地 8 节点 Kind/KWOK 四条专项 e2e 基于生产代码 `906787894` 全部通过，相关 17 个包的 race 回归通过。商用 NPU 字段依赖、设备回调和目标负载准入率待验证 |
| 试放、回滚及部分重放失败 | 阶段 2：对照试放前后 Task、Pod、Node、Queue、设备及诊断/拒绝跟踪状态；在第 2 个及以后 Pod 的 `RecoverOperations` 注入失败并核对临时操作清理；注入 SubJob 清理错误，验证下一组继续试放、根域缓存保留和原有 Gang 门槛 | 已增加 `DiscardWithError`、清理 Pod 节点字段和部分重放自动回滚。回归单测覆盖缓存开关两侧的 SubJob 错误继续下一组、根域清理错误继续评估、失败域降级及根域索引保留。设备私有状态与完整诊断隔离尚待商用路径验证 |
| 混合卡数碎片场景的历史成功域复验失败 | 后续加固：定位 [静态碎片 A/B](https://github.com/wangyang0616/volcano/blob/d61e943da/docs/design/hypernode-subjob-placement-cache-fragmented-local-ab.md) 中 35 次成功命中后的首次 `winner_retry_failed`；记录失败域、Pod、谓词、节点余量和此前候选域试放结果。比较修正后的域级降级与旧版根域禁用在后续组上的命中率；补“先失败的 Unknown 域、后可行的历史域”定向单测 | 已确认旧版聚合指标为 `class_lookup=36`、`cache_hit=35`、`winner_retry_failed=1`，没有逐域证据，不能认定唯一根因。现已在缓存路径每次试放前清理当前组 `NodesFitErrors`，历史成功失败仅降级该域，原路径成功域可更新观测；三组定向单测通过，混合卡数大规模复测按用户要求暂缓 |
| 梯度与评分索引等价 | 阶段 3：覆盖原始 Hard、原始 Soft 及混合模式的 Session 转换，以及 PodGroup required/preferred 反亲和；对照开关关闭路径的梯度顺序、域评分和确定性场景的最高分结果；随机场景验证最终胜出域真试放、失败回退及不跳过严格更高分候选；记录固定浮点累加顺序相对原 v1.16.0 的差异。扩展插件不按插件名拦截，单独记录其域级差异 | 已实现内置 NTA/GTA 路径；Hard/Soft 四种组合及 required/preferred PodGroup 反亲和在相同 Session 状态下与原路径评分差分通过；历史成功域真试放失败后回退原路径找到首组未知域的测试通过。其他梯度/评分插件的域级等价性未验证，商用配置仍待验证 |
| 重叠 HyperNode 的反向成员查询 | 阶段 1、3：覆盖祖先域与重叠域的成员、账本和失效差分测试；证明目标热路径不再因重叠成员逐次扫描全部 HyperNode | 阶段 1 已实现，普通树、重叠和缺失祖先成员单测通过；大规模 CPU 对照待测 |
| Queue、gate 与缓存有效收益 | 阶段 4、5：在商用配置记录 `minResources`、Queue 余量、gate 使用情况、历史成功候选命中、胜出真试放失败及回退比例；分别报告准入率和实际加速组比例 | 待实测 |
| 60 秒目标与内存上限 | 阶段 5：按第 9 节完成 2100/6000 节点对照及跨 Session 测试，报告 P50/P95、CPU、域试放数、峰值内存和 GC；据结果确定缓存容量上限与是否达标 | 本地 2100 节点 KWOK 两次 A/B 的开启组均 < 60 秒，见 [实测记录](https://github.com/wangyang0616/volcano/blob/d61e943da/docs/design/hypernode-subjob-placement-cache-2100-local-ab.md)；6000 节点、商用环境耗时与内存待实测 |

## 11. 第二阶段候选方向

有界搜索可在第二阶段另行设计和评估。它会改变最高分选择能力，不能混入本阶段的正确性与性能验收。部分 Gang、已有放置的 SubJob，以及设备插件容量下界或专用接口，须分别证明就绪数、评分和失效条件后再扩展首版范围。

同一 SubJob 内同构 Pod 的稳定 Filter 复用也留待第二阶段。现有 `predicates` 插件提供默认关闭的 `predicate.CacheEnable`，覆盖 `NodeUnschedulable`、`NodeAffinity` 和 `TaintToleration` 的部分静态判断；但当前键仅使用节点名与 `PodTemplateKey`，而 VCJob 写入的模板标记不含 namespace/Job UID，也不能代表准入后 Pod 的全部有效输入。失败结果仅以布尔值缓存还可能改变具体拒绝原因。若第一阶段完成后的 profile 表明这些过滤确为剩余热点，再单独设计键、失效、诊断和容量边界并做 A/B。第一阶段不新启用或改造该缓存；商用环境若已启用，应在对照实验中保持相同配置并记录其状态。
