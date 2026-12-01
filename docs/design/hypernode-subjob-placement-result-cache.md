# 同构 SubJob 的 HyperNode 精确增量调度索引详细设计

| 项目 | 内容 |
| --- | --- |
| 基线 | Volcano v1.16.0 正式版本 |
| 状态 | 实施中；反向成员索引、原路径基础指标与回滚加固已落地；SubJob 结果缓存和 60 秒目标尚未验收 |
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
| 大量异构角色、身份相关设备约束或高度碎片化的作业 | 不确定，可能低 | 同构类被拆散、历史成功候选覆盖率下降或高分未知域增多，可能频繁回退原路径；须由准入率和 CPU profile 判断 |

因此优先验证“大量同构 SubJob 的集中启动”，而不是把所有训练或推理负载都纳入收益承诺。对推理场景，首先确认客户工作负载是否真的生成同一个 Job 内的多组拓扑调度；只有满足这一点，才值得跑本方案的 A/B 测试。

### 1.2 当前问题

v1.16.0 的 `allocateForSubJob` 对每个 SubJob 重新执行梯度生成、`FilterGradientsByMinResource`、各候选 HyperNode 内的 Pod 试放，最后对成功域调用 `PrioritizeHyperNodes`，选择当前梯度的最高分域并恢复其 `Statement`。NTA 的 Allocate/Deallocate 回调在试放与回滚时还需要定位节点所属 HyperNode。

这些计算大多与 SubJob 的身份无关。当前一组完成后，通常只有少数节点及其所属域的资源状态改变，但下一组仍重复扫描大量未变化的域。只缓存“上一组在某域试放成功”也不够：梯度、资源过滤、评分及插件回调仍可能保留随全体域数增长的工作。

| 重复工作 | 第一阶段的消减方式 |
| --- | --- |
| 每组重新生成梯度 | 按同构类保存原顺序梯度，尚未访问的梯度按需初始化 |
| 每组扫描所有域的聚合资源 | 仅对实际资源变化的域重新调用原粗过滤逻辑 |
| 每组对大量域完整试放 Pod | 复用首组在未变化域的真实成功观测；用可靠资源上界排除明显不可行域；仅验证可能胜出的未知域与最终胜出域 |
| 每组给全部成功域评分 | 维护可更新的单域分数索引，从最高分桶查找 |
| 每次试放/回滚扫描所有 HyperNode | 用节点到全部包含域的反向索引更新 NTA 资源账本 |

### 1.3 预期价值与现有证据

预期价值是把同构组的重复计算从“每组固定遍历大量候选域”转为“首组建立索引，后续按变化域刷新并验证胜出候选”。对万卡训练作业，这应缩短从 Pod 创建完成到全部绑定的调度等待；对具备相同组织方式的批量推理也可能有价值。方案只优化 scheduler 的搜索与试放，若 Pod 创建、API Server 或设备绑定成为主导耗时，端到端收益会小于调度器内部收益。它也不承诺最坏情况恒定时间。

现有本地对照记录（原始结果文件待补充）来自另一个 2100 节点、500 SubJob、2000 Pod、16000 NPU 的场景：v1.16.0 从提交到全部绑定的三次运行中位为 199.31 秒，Pod 创建完成到全部绑定中位为 160.68 秒；实验性拓扑反向索引版本分别为 140.94 秒和 102.26 秒。该实验只说明拓扑访问有可优化成本，**不是本文 SubJob 缓存的实测收益**。本文方案尚未在 6000 节点和商用 NPU 插件下完成性能验证。

## 2. 目标与非目标

### 2.1 目标

1. 对同一 Job 候选根域内的大量同构 SubJob，避免重复的全域梯度构建、资源扫描、完整试放和评分。
2. 在缓存命中时保持原梯度顺序和最高分选择能力：按当前试放结果从第一个有解梯度的最高分候选中选域；胜出域必须用当前 Pod 真试放成功。同分抽签分布允许因乐观成功候选而变化。
3. 无法证明缓存判断有效时自动回退原路径；不得因缓存产生误调度、误判不可调度或残留试放状态。
4. 在正式商用配置下测量“Pod 创建完成到全部绑定 < 60 秒”能否达成，同时独立报告调度器内部耗时、CPU、内存和缓存覆盖率。
5. 保持默认行为不变，允许调度员通过 `allocate` action 参数逐步启用和回滚。

### 2.2 非目标

- 不修改 VCJob、PodGroup、HyperNode API 或运行中的 HyperNode 归属。
- 不跨 Job、候选根域或 Session 共享缓存，不缓存可重放的 Pod→Node 绑定和设备 Reserve 结果。
- 第一阶段不新增或改造同一 SubJob 内多个 Pod 的 Filter 复用机制，不复用候选节点、节点评分或绑定结果，也不改变每 Pod 的设备 Reserve 和 `Statement` 流程；稳定 Filter 复用留待第二阶段评估。
- 不在第一阶段设置候选域访问预算，也不牺牲当前梯度的最高分选择能力；有界搜索属于第二阶段。
- 不把一般碎片化资源布局变成完整约束求解器，也不改写现有域内贪心放置算法。
- 不以 KWOK 标量 NPU 的结果代替真实商用设备插件验证。

## 3. 需求与能力约束

### 3.1 功能与性能要求

| 编号 | 要求 | 验收方式 |
| --- | --- | --- |
| R1 | 缓存仅在一个 Job 候选根域的试算中共享；根域放弃或 Session 结束即销毁 | 生命周期与回滚测试 |
| R2 | 同构类覆盖被直接复用的梯度、HyperNode 分数和严格不可行证书输入；节点级过滤、排序及设备差异由胜出域真试放与失败回退处理 | 近似同构误命中及胜出域复验测试 |
| R3 | 域资源、历史结果、评分与当前状态版本一致；节点变更刷新全部包含域 | 脏域差分测试 |
| R4 | 不遗漏更高分或同分的可能成功域；胜出域用当前 Pod 真试放 | 原路径差分测试 |
| R5 | 失败诊断、Gang、Queue 与拒绝跟踪不因缓存而失真 | 失败及回退测试 |
| R6 | 记录完整域试放、单域评分、回退及阶段耗时，能归因性能收益 | 压测指标与 CPU profile |
| R7 | 同负载、同资源限额、同商用插件配置下验证 2100 和 6000 节点场景 | 多次 A/B 压测 |
| R8 | 缓存峰值条目数有界，跨 Session 分配与 GC 成本可观测 | 容量回退测试；多周期 alloc/heap/GC 对照 |

### 3.2 首版适用条件

**复用作用域。** 对于本次 VCJob，调度器的一个 `JobInfo` 持有同一 PodGroup 下由 `partitionPolicy` 产生的多个 `SubJobInfo`。本方案的 `subJobPlacementCache` 只在该 Job 的**一个候选根域试算**中，由满足同构类条件的不同 SubJob 共享。仅属于同一 PodGroup 还不够：换了候选根域、同构输入不同或进入下一 Session 都不复用；不同 PodGroup 更不能共享。没有多组的 Job 即使走同一路径，也几乎没有跨组收益。

“同一候选根域”不是要求每个 SubJob 预先选中相同的一层或二层 HyperNode。根域是 `allocateForJob` 当前正在试算的 Job 级范围；在该范围内，各组仍可选择不同的一层或二层域。目标拓扑的全部二层域都在唯一三层域下；若完整 Job 的资源门槛过滤掉更小的候选域，且该三层域能够容纳全部 1250 组，则同一类别仅首组承担建索引成本，后续至多 1249 组可在该次试算中复用。反之，若 Job 级门槛较低、外层试算多个根域、提前达到 JobReady，或跨 Session 分批调度，每个实际访问的根域/Session 通常都要重新建索引，命中数会降低；若某根域已在本次 Session 因历史成功候选真试放失败而降级，仅该根域不再建索引，其他根域仍可独立建索引。压测须按根域记录首次建索引的组数、后续命中组数、实际访问组数与根域试算耗时，不能仅报告全 Job 的缓存条目数。

缓存原理并不要求 Job 或 SubJob 在 API 中声明 Hard，也不要求 Job 的 `MinAvailable == Pod 数`。**首版以 Session 转换后的有效拓扑为准：当前 SubJob 必须进入可确定最高允许 tier 的 Hard 梯度路径，且该组为完整 Gang（`K=M`）。** 原始 Hard 和转换后的 Soft 均可满足这一条件；部分 Gang、未形成有效梯度路径或已部分放置的 SubJob 走原路径。下表是其余准入条件。不满足时当前组走原调度路径；它若改变了缓存依赖的状态，必须刷新受影响域或失效当前类别。

| 首版先排除的状态 | 为什么现有缓存结果不能直接复用 | 如何放宽 |
| --- | --- | --- |
| 当前 SubJob 中有已就绪或已放置的 Pod（如 Bound/Binding/Running/Allocated/Succeeded） | `SubJobReady` 的剩余门槛变为 `MinAvailable - ReadyTaskNum`；已有 Pod 的 `AllocatedHyperNode` 可能收窄梯度，NTA 并列补分也可能读到现有 Task 节点。仅比较新 Pod 的资源模板和空闲节点数会漏掉这些输入 | 在类键中加入剩余门槛、既有放置与评分输入，重建域状态；首版先让当前组走原路径 |
| 当前 SubJob 有 nominated 节点或 `NominatedHyperNode` | `allocateForSubJob` 会先尝试 nomination 指定域和节点，成功时绕过普通梯度遍历；直接用缓存选域会覆盖这项优先路径 | 仅当前组先执行原 nomination 路径；失败并清除 nomination 后可重新判断缓存资格。成功后按实际变化节点刷新受影响的域，并核对 Job 级放置约束、梯度和评分输入是否改变；若改变则重建相关类别，若无法跟踪则失效根域缓存。其他未 nominated 的组无需因这个标记被整体禁用 |
| 有 BestEffort Pod | Pending BestEffort 也计入 `SubJobReady`，且不计入 `GetMinResources` 的常规需求；“需要 `M` 个整卡节点”不再等于真实就绪门槛 | 用真实剩余就绪数和 BestEffort 规则重新证明，或走原路径 |
| 使用 Pipeline / FutureIdle | `FutureIdle = Idle + Releasing - Pipelined`；调度器可在当前空闲资源不足时对将来释放的资源执行 Pipeline。只数当前空闲整卡节点会把可流水放置的域错判为不可行 | 分别建模 Idle 与 FutureIdle、Pipeline 就绪状态及相应失效事件；首版缓存不处理，走原路径 |
| 当前 Job 有 `SchGated` Pod，或启用 `SchedulingGatesQueueAdmission` 且 Pod 带 `QueueAllocationGate` 注解 | `Allocatable` 成功时 capacity 可能写入 Queue 预留缓存；随后还可能异步移除 gate、跳过本次试放。这些动作发生在 `Statement.Allocate` 之外，不能仅靠试放 `Discard` 恢复 | 首版整个 Job 的当前候选根域走原路径；后续若支持，须单独证明 Queue 预留与异步 gate 状态的事务边界 |
| 当前 Job 的 Pod 声明 Pod 间亲和或反亲和 | 本 Job 新放置的 Pod 可能改变后续组在其他域的过滤或评分结果，单域资源版本不足以覆盖这种关系 | 首版不缓存该 Job；后续单独设计关系约束的失效规则 |
| 不同组之间的亲和或反亲和 | 其他组的放置会改变候选梯度或分数；单域资源未变也不代表结果未变 | 首版不缓存这类 Job；后续单独设计组关系版本与增量失效 |
| Pod 显式声明 `topologySpreadConstraints` | 硬约束的拓扑计数和全局最小值可跨 HyperNode 变化；首版不维护分布状态版本 | 当前 Job 的候选根域不建缓存，直接走原路径；软约束也按同一准入规则处理，保持实现简洁 |

这里的“全部 Pending”按**当前准备缓存复用的 SubJob**判断，不要求整个 Job 的所有 Pod 都 Pending。已经满足 `SubJobReady` 的组不会进入待调度 Worksheet；部分已放置、但仍需调度的组走原路径。同一 Job 内其他全 Pending 的同构组仍可在同一候选根域复用缓存。若原路径处理部分已放置的组后改变了节点资源、Job/SubJob 的已放置域、梯度或评分输入，须在下一组查询前刷新受影响域或失效相关类别；无法完整跟踪时使该根域缓存失效。

**以负载声明和实际生效的调度约束准入，而不是仅按调度器是否加载插件准入。** 首版在创建当前 Job 候选根域缓存前，按 Session 中实际 Pod/PodGroup 的有效声明检查下表；命中任一项时，**整个 Job 的当前候选根域**走原 `allocateForSubJob`，不只排除某个 SubJob。这里的“声明”指创建与准入变异后的 Pod 对象；只看 VCJob 模板会漏掉 webhook 注入的约束。

| 声明位置 | 不建缓存的条件 | 缓存污染原因 |
| --- | --- | --- |
| 当前 Job 任一 Pod 的 `spec.affinity.podAffinity` | `requiredDuringSchedulingIgnoredDuringExecution` 非空或 `preferredDuringSchedulingIgnoredDuringExecution` 非空 | 其他 Pod 的放置可能改变当前 Pod 的可用节点或偏好；仅标脏放置域不足以覆盖所有关联域 |
| 当前 Job 任一 Pod 的 `spec.affinity.podAntiAffinity` | required 或 preferred 条目非空 | 本组放置可能使其他域的反亲和判断变化 |
| 当前 Job 任一 Pod 的 `spec.topologySpreadConstraints` | 列表非空，包含 `DoNotSchedule` 和 `ScheduleAnyway` | 分布计数及全局最小值可能受域外 Pod 影响；首版不维护其失效索引 |
| 将来新增的 SubGroup 间亲和/反亲和字段 | 出现此类声明 | 首版没有组间依赖版本与失效规则 |

**其他已放置 Pod 的亲和/反亲和可能反向匹配当前 Job 的 Pod，但不应仅因集群里存在这类 Pod 就禁用缓存。** 反向检查会读取新 Pod 的标签和命名空间，因此首组成功不保证标签不同的后续组也成功。当前 Job 的 Pod 均无 Pod 间亲和/反亲和声明时，本 Job 后续放置不会新增由自身规则引起的跨域约束；其他已放置 Pod 在本次根域试算期间作为固定背景。首版不扫描其他 Job 的 selector，也不因 Pod 标签不同拆分同构类：历史成功只作为乐观候选，胜出域仍用当前组真实试放，失败即回滚、禁用该 Job 当前根域本次 Session 的缓存并重走原路径；历史谓词失败不复用为不可行证书。外部 Pod 位置、相关命名空间标签或商用扩展的其他输入若可在本次根域试算中变化且无法跟踪，该路径不能复用历史成功结果。其他 Job 的 `topologySpreadConstraints` 同样不因其存在而触发全局回退。准入失败只关闭优化，不拒绝作业；记录低基数回退原因。

这里排除的是**当前 Job 内不同 Pod 或不同 SubGroup 之间的关系约束**，不是 Pod 的 `nodeSelector`/`nodeAffinity`，也不是 SubJob 内 Pod 共同落在同一 HyperNode 的网络拓扑要求；目标场景的二层 HyperNode 亲和继续走缓存。现有 PodGroup 级 `topologyAffinity.podGroupAntiAffinity` 匹配的是**其他 PodGroup**，不会将同一 PodGroup 的 SubJob 相互视为反亲和对象，因此其 required/preferred 声明本身不禁用本缓存。SubGroup 间关系字段在 v1.16.0 尚不存在；若后续增加，首版遇到此类声明走原路径。

本次主压测的工作负载声明为每 Pod 请求 8 NPU、每节点提供 8 NPU；这**不是**缓存功能要求 Pod 独占设备。1/2/4 卡 Pod 也可复用首组真实成功观测，无需证明域内所有节点选择顺序均能成功；胜出域始终用当前组 Pod 真试放，失败则按第 5.5 节回退。首版仅在资源有严格、可靠的计数时，额外用每节点资源容量的上界排除显然无法放下 `M` 个 Pod 的域；不开发设备插件连续容量下界或通用设备拓扑求解器。容量上界不能证明可行，成功观测也不保证下一次贪心试放成功。压测初始化还应确认新 Pod 对应的 Task 全部 Pending、无 nomination、非 BestEffort。若 Pod 分批创建、一次 Job 跨多个 Session 才调度完成，缓存不能跨轮复用；必须测量每轮真正命中的 SubJob 数。

v1.16.0 的 Session 在调度前把 **Job Soft** 转为以集群顶层为最高允许 tier 的有效 Hard 搜索范围；把 **SubJob Soft** 转为以 Job 的有效上限（或集群顶层）为上限的 Hard 路径。原始 Hard 的有效 tier 保持不变。缓存准入、同构键及梯度/评分等价判断应读取 Session 中的 `JobInfo.NetworkTopology`、`SubJobInfo.NetworkTopology` 和实际梯度结果，包含有效上限及候选根域，不能只比较 API 中的原始模式。`PodGroup.Spec` 保留原始声明，并不是转换后的调度对象；标准调度路径不依赖原始 Soft/Hard 区分。若扩展插件仍读取原始模式并影响决策，需把该输入纳入同构键或让该路径回退。正常根域变化时重新建缓存；已在本次 Session 降级的根域不再建缓存，其他根域仍可建缓存。Job 已放置域改变时仍须按第 5 节刷新或失效相关类别。Job 级 `minAvailable` 决定外层何时停止尝试 SubJob，不要求等于整个 Job 的 Pod 数；性能对照必须固定此配置。

当前 VCJob 的 `partitionPolicy.partitionSize` 会被控制器写为 PodGroup 的 `SubGroupSize`，而 Job 校验要求 `replicas = totalPartitions × partitionSize`，所以本次每组 4 Pod 形成 `K=M=4`。`M<K` 属于后续扩展，不计入首版验收。

这里的“输入等价”针对**被跳过试放时仍直接复用的决定**，包括梯度、域基础分、严格资源不可行证书及状态版本；不要求不同组的 Pod YAML、名称、UID 或标签逐字相同。比较对象是按 `TaskOrder` 进入试放的整组 Pod 序列，而不只是其中一个 Pod：每个位置的命名空间、有效资源请求/限制、NPU 设备类型与卡组要求、NodeSelector/NodeAffinity、tolerations、priority、TaskRole、相关注解，以及组的拓扑策略、`MinAvailable` 和插件配置应按实际生效值规范化。Pod 标签及其引起的节点级 Predicate、NodeOrder、BestNode 和设备选择差异不进入同构键；这些差异只可能使历史成功提示失准，胜出域真试放会使用当前组 Pod 重新判断。若启用的 HyperNodeGradient/HyperNodeOrder 或其他被缓存且不再执行的决策直接依赖 Pod 标签、名称、UID 等未入键字段，则不能用该类索引，须重算该决策或走原路径。只比较 VCJob 模板名或“每 Pod 8 NPU”均不够，准入后变异的非标签调度字段也要计入。

例如两组各 4 个 Pod，均请求 4 NPU、同一设备型号和卡组约束、相同节点亲和与容忍规则，即使 Pod 标签与名称不同，仍可共用乐观成功提示。若第二组多了一个 `nodeSelector` 或 NPU 拓扑注解不同，首版将它们分为不同类别；若插件用 Pod 名称/UID 只改变域内节点排序，仍由胜出域真试放确认，若改变梯度或 HyperNode 分数则不能复用该索引。Pod 间亲和/反亲和、组间关系和显式 TopologySpread 直接由上面的准入规则排除。

缓存准入的主判断是上述**负载声明及当前状态**，不要求管理员为插件名单逐项配开关。首组真实成功只作为后续组的**乐观可行候选**，不要求证明全部节点选择顺序都成功；但试放的 Allocate/Deallocate 必须能恢复状态，域版本与评分输入必须准确跟踪，最终胜出域必须真试放。商用 NPU 扩展若使用 Pod 字段以外的全局共享状态，或者把设备检查推迟到绑定阶段，仍须核对这些状态和回滚边界；不能跟踪时走原路径。这不是把“启用了某插件”本身当作拒绝条件。对 PrePredicate、Predicate、NodeOrder、BestNode、设备选择、Statement Allocate/Deallocate、HyperNodeGradient 和 HyperNodeOrder，应在目标实现路径上确认：

- 相同类别与未变化域中结果是否可复用，以及依赖哪些 Pod 或 Job 字段；
- 是否读取域外、全局或随机状态，状态改变时能否准确失效；
- 首组成功观测能否在相同输入和未变化域中作为候选提示；失败结论何时有严格不可行证明，评分能否按单域精确更新；
- 临时试放及回滚是否会留下影响其他候选的副作用。

首版只对一种 A 域放置影响**不在 A 祖先链上的 B 域**的情况设计增量处理：

| 跨域依赖 | B 域结果为何会变化 | 首版处理 |
| --- | --- | --- |
| 节点被多个非祖先 HyperNode 的 selector 同时选中 | 同一节点的资源或设备变化会同时改变 A、B 的聚合资源与试放结果 | 用节点→全部包含域标脏；成员关系无法完整枚举时回退 |

Queue 的 `Overused` 在每次弹出 Queue 时检查，`Allocatable` 则在每个实际试放的 Pod 上检查；外层 JobReady、组内 Gang 和 Task fit error 仍按现有位置判断。这些全局或本组条件不等同于 B 域缓存污染，也不能由历史成功观测跳过。部分放置和 Pipeline 会引入额外的就绪或未来资源路径，已由本节准入条件排除；原始 Soft 经 Session 转换后，只要满足有效拓扑与其他准入条件，就不因此回退。

`PodTopologySpread` 的显式声明仍直接触发上述回退。没有显式声明时，v1.16.0 的 `predicates` 和 `nodeorder` 均以 `SystemDefaulting` 初始化插件；系统默认的 hostname/zone 规则只有 `ScheduleAnyway`，不会形成硬分布过滤，但 Pod 匹配 Service、ReplicaSet、StatefulSet 或 ReplicationController 的选择器时会影响 `nodeorder` 的域内节点分数。首版**不把默认软分布约束作为缓存准入条件**，也不缓存或跳过其节点分数：`Unknown` 域和最终胜出域仍用当前 Pod 执行原 `NodeOrder` 与真实试放。其他域的放置改变默认分布计数时，历史 `ReusableFit` 可能误报，胜出后试放失败即按现有设计回滚并降级；严格不可行证书只用与分布分数无关的资源上界。`nodeorder` 的默认软分数不属于被缓存的 HyperNodeOrder 基础分；若商用扩展将分布计数用于梯度或 HyperNode 分数，须重算这些决策或走原路径。其余跨域共享状态暂作为技术约束：配置 NodeGroup 资源限额、工作负载使用共享卷/DRA 资源、实际使用 `task-topology` 桶评分或未审计的全局 extender 时，当前 Job 候选根域走原路径；首版不设计这些状态的增量失效。`hostPort`、NUMA 和身份相关设备分配不因此自动构成跨域依赖，但没有明确的同构与回滚语义时仍走原路径。真实 NPU 设备检查及回滚需按商用路径验证；KWOK 标量资源模拟不能替代这一验证。

**实现期确认：**当前 Session 没有直接暴露“此 Pod 是否得到系统默认软分布约束”的结果；只读 Pod 字段会漏判，Kubernetes 插件还会读取匹配的 Service 和工作负载控制器选择器。但首版不再需要为缓存准入重建这套有效选择器，因为默认软分数仅在原有节点试放路径中计算；这不等于关闭 `podtopologyspread.weight` 或忽略实际节点排序。若后续把节点分数、Pod→Node 结果或默认分布计数也缓存起来，必须重新处理这项依赖。v1.36.1 的 `PreScore` 即使最终 `Skip` 也先列出全部节点；软规则生效时还会遍历全部节点统计匹配 Pod。5000 Pod、6000 节点且每个 Pod 至少一次真实节点评分，单是这条路径就可能处理约 3000 万个节点条目，尚未计入额外域试放；这是工作量估算而非耗时实测。压测应分别覆盖有、无匹配 Service 的作业，测量真实试放失败率、`PreScore` 的 CPU/分配以及总调度时间。关闭 `podtopologyspread.weight` 可作为独立 A/B 实验，但会改变所有使用该软策略的工作负载的节点选择，不属于缓存正确性方案。

梯度是所有启用的 HyperNodeGradient 路径的交集，不能只缓存 NTA 的 BFS 结果。`group-topology-affinity` 的 required PodGroup 反亲和参与 Job/SubJob 候选梯度，preferred 反亲和参与域评分；缓存必须保留两者的结果。同一 Job 候选根域试算期间，该插件排除当前 Job 自身，只读取匹配的**其他 PodGroup** 的占用；正常串行调度下，当前 SubJob 的放置只改变本 Job，不改变这些对端占用，因此 PodGroup 反亲和不因组内连续放置而污染其他域的历史结果或分数。换根域或 Session 后重新建索引；若商用扩展允许对端 PodGroup 的占用在同一次试算中变化，须跟踪版本并失效相关结果，否则该路径回退。若其他扩展路径使梯度或评分依赖未跟踪的共享状态，也走原调度。启用 `UnschedulableJobCache` 拒绝跟踪的 Job 在首版走原路径，避免改变完整拒绝原因的收集；商用验收须统计这个条件造成的准入损失。

**首版缓存使用判定总览。** 下表是本方案拟实现的行为；缓存主路径尚未接入代码，不能将这些条件解读为当前版本已有的运行效果。“根域”指当前 Job 正在试算的候选根 HyperNode，不是 SubJob 最终选择的一层或二层域。前文给出各条件的原因和边界。

| 判定范围 | 条件 | 对缓存的影响 |
| --- | --- | --- |
| 全局开关与作用域 | `subjobPlacementCacheEnable=false`；或不在同一 Job、候选根域、Session 内 | 走原路径；换根域或 Session 重新建索引。每个同构类的首组负责建索引，不算命中 |
| Job × 根域准入 | 当前 Job 任一 Pod 显式声明 required/preferred Pod 间亲和或反亲和，或任一 Pod 显式声明硬/软 `topologySpreadConstraints` | 整个 Job 在该根域不建缓存；其他根域也须独立执行同样的准入检查 |
| Job × 根域准入 | 将来出现 SubGroup 间亲和/反亲和；当前 Job 存在 `SchGated` Pod 或符合前述 `QueueAllocationGate` 条件；启用 `UnschedulableJobCache` 拒绝跟踪且当前 Job 在跟踪范围内 | 该 Job 在当前根域走原路径，不只排除单组 |
| 插件与共享状态 | 被缓存的梯度、HyperNode 分数或资源证书依赖无法跟踪的域外状态；单域评分与完整路径不等价或分数非有限；商用设备试放/回滚契约无法确认 | 相关类别或根域走原路径。NodeGroup 共享限额、共享卷/DRA、实际使用 `task-topology` 桶评分及未审计的全局 extender 属于首版待排除路径 |
| 当前 SubJob 准入 | 有效拓扑未形成可确定最高允许 tier 的 Hard 梯度路径，或不是完整 Gang（`K≠M`） | 当前组走原路径；原始 Soft 经 Session 转换后满足条件则可进入缓存 |
| 当前 SubJob 准入 | 组内已有就绪/放置的 Pod、BestEffort Pod，或需要 Pipeline/FutureIdle | 仍需调度的当前组走原路径；已满足 `SubJobReady` 的组不进入待调度集合。其实际放置若改变域状态，仍须刷新已建缓存 |
| 当前 SubJob 准入 | Pod 或 SubJob 有 nominated 节点/HyperNode | 当前组先走原 nomination 路径；失败并清除 nomination 后可重新判断。其他未 nominated 组不因此整体禁用 |
| 同构类与容量 | 资源、设备/卡组要求、NodeSelector/NodeAffinity、容忍规则、优先级、组规模或有效拓扑等被缓存输入不同；或类别/域记录达到容量上限 | 输入不同则另建类，首组重新建索引；容量上限触发时该类及后续组走原路径，不截断候选域 |
| 域状态 | 节点资源、设备、HyperNode 成员或已放置域改变，包含重叠成员域 | 刷新所有受影响域的版本、粗过滤和分数；无法完整定位或刷新时失效相关类别/根域 |
| 搜索与复验 | 域为 `Unknown`；历史成功域被选中；Queue 额度或其他本组条件变化 | `Unknown` 需用本组 Pod 真试放；历史成功域胜出也必须真试放并逐 Pod 检查 Queue。Queue 不作建缓存前的一次性许可判断 |
| 运行中失败 | 历史成功域真试放失败 | 回滚后丢弃该 Job 当前根域缓存，本组走原路径；本次 Session 内该 Job 不再为该根域建缓存，其他根域仍可使用 |
| 清理失败 | 候选试放或 `RecoverOperations` 的部分重放不能确认清理完成 | 停止当前 allocate 流程，不能带着不确定状态继续试其他域或 Job |

以下情况**本身不禁用缓存**：Pod label 不同；其他 Job 的 Pod 声明亲和/反亲和；系统默认的软 `PodTopologySpread` 评分；当前 Job 的 `nodeSelector`/`nodeAffinity` 或对其他 PodGroup 的 required/preferred 反亲和；原始 Soft 拓扑经 Session 转换后形成有效梯度；Pod 申请 1/2/4 卡而不是独占 8 卡。标签与默认软分数造成的节点级差异由胜出域真试放处理；不同 `nodeSelector` 等缓存输入则会拆成不同同构类，而不是让整个 Job 回退。插件仅被加载也不是禁用理由，关键是该负载实际生效的声明与被缓存决策的依赖。

能建缓存不等于每组都能有效命中：首组建索引、多个根域或多个 Session 重建、大量高分 `Unknown` 域、频繁变脏、类别分散、JobReady 提前结束，以及胜出域复验失败，都会降低实际节省的域试放次数。验收须分别报告准入率、建索引组数、历史成功候选覆盖率、真实试放失败/降级率与实际域试放减少量，不以缓存条目数代替加速效果。

### 3.3 正确性不变量

每次缓存命中必须同时满足：类别输入等价；梯度顺序与成员未变；资源过滤、域状态和分数对应当前域版本；可能进入最高分集合的未知域已用本组 Pod 验证；胜出域通过原 `Statement` 流程完成真实试放与恢复。任一硬条件无法确认，即停止该组缓存路径并回退。

历史一次试放成功只证明当时的一条试放路径可行；被缓存的梯度与基础分输入等价、相关域状态未变时，可将其记为 `ReusableFit` 候选提示，省去该域在非胜出情况下的本组试放。标签不同可能使提示失准；最终选中仍必须真试放，失败后完整回滚、禁用本 Job 当前根域本次 Session 的缓存并重走原路径。只有 `ReusableNoFit` 和资源过滤用于**排除**候选，因此它们必须有与标签无关的严格不可行证明；成功观测允许误报，绝不作为跳过胜出域试放的许可。

## 4. 架构方案

### 4.1 组件与职责

现有 `HyperNodeIndex` 已在 Session 拓扑快照中保存节点所属的最细域及其祖先链。本方案在该索引上提供节点→全部包含域的查询：普通树形拓扑直接复用祖先链，仅对节点选择器产生的重叠成员关系补充索引，避免另建一份覆盖所有节点的反向表。NTA 的 Allocate/Deallocate 回调用它更新相关域；`allocate` 使用它标记本组胜出后需要刷新的域。

`subJobPlacementCache` 由 `allocateForJob` 的**单个候选根域试算**拥有；内部按 `subJobPlacementKey` 管理同构类。`subJobPlacementClassCache` 保存梯度及每梯度的域记录和分数索引。`allocateForSubJob` 在通过适用性检查后使用索引；原路径仍是权威回退实现。首版在 `allocate` 内维护负载字段准入、同构键和域状态失效规则，不新增跨插件的通用能力接口；配置开关本身不构成正确性证明。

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

以下为 `allocate` 包内建议的内部模型，遵循现有 `allocateContext`、`nominationPlanEntry` 等包内私有类型的小写命名方式；仅跨包使用的现有 `api.JobID` 等类型保留导出名称。字段名以实现时的 Go 代码为准。域记录和分数桶必须支持原位更新，不能依赖不断追加的惰性堆条目。

```go
type subJobPlacementKey string // 有固定字段顺序的完整规范化输入

type subJobPlacementStatus uint8

const (
    placementUnknown subJobPlacementStatus = iota
    placementReusableFit                  // 历史成功的乐观候选，胜出仍须真试放
    placementReusableNoFit                // 严格不可行，可排除本组试放
)

type hyperNodePlacementCacheEntry struct {
    resourceFit bool
    status      subJobPlacementStatus
    baseScore   float64
    version     uint64
}

type subJobGradientCache struct {
    hyperNodeNames []string                            // 原梯度中的域及顺序
    entries        map[string]*hyperNodePlacementCacheEntry
    scoreBuckets   hyperNodeScoreBuckets               // 精确分数 -> 历史成功候选/未知域
    initialized    bool
}

type subJobPlacementClassCache struct {
    gradients       []*subJobGradientCache
    dirtyHyperNodes map[string]struct{}
}

type subJobPlacementCache struct {
    jobID             api.JobID
    rootHyperNodeName string
    classes           map[subJobPlacementKey]*subJobPlacementClassCache // 同构 SubJob 类别 -> 共享的域结果索引
    hyperNodeVersions map[string]uint64
}

```

`classes` 是当前 Job、候选根域和 Session 内的同构 SubJob 类别表，不是按 SubJob ID 保存的一组结果。调度输入规范化后得到相同 `subJobPlacementKey` 的多个 SubJob 共用一个 `subJobPlacementClassCache`，其中保存该类别的梯度、各域结果索引和待刷新域。一个 Job 内若所有 1250 个 SubJob 均符合准入条件且调度输入等价，`classes` 只有一个条目；若存在不同资源申请或亲和条件，则分别建类，不能混用结果。

`subJobPlacementKey` 使用完整、确定性编码的规范化字符串，直接按值比较，不设计额外摘要或碰撞校验。键至少包含 Pod 总数 `K`、SubJob 最小就绪数 `M`、生效拓扑级别/策略、TaskOrder 可观察输入及各 Pod 的调度相关声明；映射字段编码前必须固定顺序。Job、根域和本次 Session 配置已由缓存所有权限定，无需在每个类别键中重复编码；建类前仍须检查上述负载字段与技术约束。**不把已计算的梯度列表放入键中**，否则每组为查缓存仍需先生成梯度；梯度在首组生成后由类别保存，其成员或顺序可能受状态影响时该路径不进入首版缓存。域名由 `entries` 的键持有，梯度由外层 `subJobGradientCache` 确定，避免每条记录重复保存。`version` 同时标识该条记录中的粗过滤、状态和基础分；只有全部在同一域快照上计算完成后才整体替换记录，并在 `version == hyperNodeVersions[domain]` 时读取。根域记录版本，每个类别各自保留待刷新域；刷新某一类后只清空该类的待刷新集合，不影响其他类。`status` 只表示**该版本是否允许跨 SubJob 复用判断**；当前组临时试放的成功或失败保留在本组局部变量中。类或根域不再适用时直接删除相应缓存，不维护多层 `valid` 标志。容量上界只在建域记录或域变脏时临时计算，不常驻保存。

`hyperNodeScoreBuckets` 表示按精确分数查找最高分候选域的可更新索引，名称与训练任务的 rank ID 区分。首版可使用仓库已有依赖 `google/btree` 管理非空分数桶；桶内的 `ReusableFit` 历史成功候选用数组加反向下标实现常数时间抽取与删除，`Unknown` 域单独保存供逐个验证。这样单域分数更新不退化为扫描全部 `H` 个域，也无需维护自定义平衡树。`placementReusableNoFit` 和资源粗过滤未通过的域只留元数据，不进入可选索引。每域仅一条有效记录，避免 1250 组后索引膨胀。

**标签乐观复用：**VCJob 控制器为每个 partition 写入不同的 `volcano.sh/partition-id` Pod label，还为每个 Pod 写入不同的 `volcano.sh/task-index` label 与 annotation。完整 labels 入键会把目标负载的 1250 组拆成大量类别。首版不把 Pod labels 编入 `subJobPlacementKey`，不因 `task-index`、`partition-id` 或其他标签值不同禁用缓存；当前 Job 显式声明 Pod 间亲和/反亲和时仍按前述规则整体走原路径。其他 Pod 的反向亲和/反亲和和可配置设备标签规则可能改变当前组的节点过滤、排序或设备选择，但只影响 `ReusableFit` 这一乐观成功提示：胜出域真试放使用当前 Pod 的实际标签，失败后按原路径回退。`ReusableNoFit` 只由与标签无关的严格资源容量上界签发，不能从首组的标签相关谓词失败推导。

本策略以**被缓存的梯度和 HyperNode 分数不依赖被忽略的 Pod 标签**为边界。内建 NTA 和 PodGroup 级拓扑亲和的目标路径需在实现中核对；商用 HyperNodeGradient/HyperNodeOrder 若直接按 Pod 标签改变候选域或分数，必须重算相应结果或走原路径，不能仅靠胜出域真试放兜底错误的域排序。`volcano.sh/task-index` annotation 等非标签输入仍按实际读取路径决定是否入键。显式 `PodTopologySpread` 继续按 Job 准入条件处理；系统默认软分布评分只在真实节点试放中计算，不因它生效而拆分标签类别。标签或默认软评分导致胜出域真试放失败时，该根域本次 Session 降级；验收须分别统计此类失败率和回退成本。

### 4.3 内存生命周期与容量

一个调度周期创建一份 Session；`subJobPlacementCache` 则只属于 `allocateForJob` 当前正在试算的一个 Job 候选根域，不按 SubJob 创建，也不保留跨组 `Statement`、Pod 副本或历史试放轨迹。当前 `allocate` 顺序试算候选根域，前一个根域退出后其缓存即不再被引用；Session 关闭后索引随 Session 失去引用，由 Go GC 后续回收，不能假定关闭时 RSS 立即下降。

设 `C` 为同时建索引的同构类数，`H` 为每类实际初始化的域数，`R` 为额外保存的重叠域成员引用数。缓存新增的存活对象目标为 `O(C × H + R)`，而不是 `O(SubJob 数 × H)`；每个域最多一条记录、一个分数桶引用，更新必须原位替换，不能让惰性堆中的旧条目随 1250 组累积。类别键保存规范化输入，不持有整组 Pod 对象；键构建的分配与 CPU 也应在 profile 中确认。生产实现优先使用 Session 内稳定的域编号和紧凑数组；是否采用这种表示以基准结果决定，但不得为相同域在名称列表、记录 map 和分数桶中反复复制字符串内容。

以 6000 节点的目标拓扑估算，首个一层梯度为 750 域；若随后访问二层梯度，最多再加入 94 域。单类记录数与 844 个已访问域同阶，但实际堆占用还包括 map、分数索引、类别键和分配器开销，不能只按 Go 结构体字段估算。节点到域的查询优先复用已有祖先链，避免为普通树形拓扑再复制一份节点成员表。以 HeapAlloc、HeapInuse、allocs 和 GC CPU 的压测结果确定具体表示和容量上限。

风险主要来自大量不同 `subJobPlacementKey` 同时建立近乎相同的域表，或跨多个调度周期反复构建但复用组数很少。实现需设置每个活动根域的类别数和域记录数上限，入表前检查；达到上限时该类及后续组走原路径，释放不再复用的缓存，不通过丢弃部分候选域来省内存。上限数值由商用配置压测确定，首版不向用户暴露额外调参项。若作业跨很多 Session 才完成，必须把重建分配和 GC CPU 纳入净收益评估；首版不引入对象池。

## 5. 详细方案

### 5.1 初始化与同构类准入

进入一个 Job 候选根域时先做 Job 级准入；Pod 间或组间关系约束命中时不创建缓存。合格时才创建 `subJobPlacementCache`。首个合格 SubJob 沿原路径计算梯度、资源过滤、完整域试放和成功域评分；只为**实际访问的梯度**建索引，未访问梯度保留原始成员并在将来首次需要时按原路径初始化。首组最后仍由原调度流程决定和恢复胜出方案。

首组原路径只为试放成功域计算最终分数；建索引时还必须调用共用的单域基础分函数，为所有通过资源粗过滤但状态为 `Unknown` 的域建立当前版本分数。首组在某域的成功试放可以作为该时刻的**成功观测**：满足下节的输入等价、状态依赖版本和可回滚条件时，记为后续组的 `ReusableFit` 候选提示，无需额外证明所有节点选择顺序都成功。首组试放失败不能直接升级为 `ReusableNoFit`，也不能导致该域从下组索引中消失。若单域分数不能与完整路径一致，则不创建该类索引，后续组继续走原路径。建索引只发生在当前 Job 的当前根域本次 Session 尚未触发真试放失败降级时；失败后不复用该根域的原路径观测重新建表。

后续 SubJob 先核对负载声明、当前状态和 `subJobPlacementKey`；不满足时直接走原路径。**不新增一次性的“整组 Queue 检查”，也不声称 Job 开始时的 Queue 检查能替代 Pod 检查。** 现有路径在 `enqueue` 阶段可检查 `JobEnqueueable`，在 `allocateResourcesForQueues` 每次弹出 Queue 时检查 `Overused`，但 `allocateResourcesForTasks` 仍会在每次候选域试放中、按 Pod 顺序调用 `ssn.Allocatable(queue, task)`；每个成功的 `Statement.Allocate` 还会通过事件更新 proportion/capacity 等队列账本。缓存不保存或复用 Queue 许可：所有执行的 `Unknown` 域试放和最终胜出域试放继续走这条逐 Pod 路径，`JobReady`、Task fit error 与 Gang 判断也保持原调用位置。非胜出域的 `ReusableFit` 是**历史成功候选**，不代表当前队列必然许可整组。在本阶段 `K=M`、Queue 检查只依赖 Queue/Task 状态而不依赖候选节点的前提下，若当前额度不足以放下整组，则所有候选域都不能完成该组；最终真试放会发现这一点。若商用扩展让 Queue 判定依赖域或节点，该技术前提不成立，走原路径。最终真试放若因 Queue 或本组条件失败，在确认试放已回滚后丢弃旧索引、禁用该 Job 在当前根域本次 Session 的缓存，并执行至多一次原路径，以保留原结果与诊断。

Queue 额度充足时，后续同构组的历史成功候选命中不受 Queue 账本逐组增长影响；胜出域仍按原流程检查本组每个 Pod。额度临界时，历史成功候选可能命中，但胜出域真试放被 `Allocatable` 拒绝，继而回退原路径；旧索引随即丢弃。此时应区分**历史成功候选命中率**与**真试放成功并省去其他域试放的有效加速率**。若全员 Gang 的 Job 总请求超过当前 Queue 可分配额度，缓存不能使 Job 成为可调度；首版不引入另一套 Queue 余量账本或整组预判，先用商用配置测量此类回退的频率与耗时。

### 5.2 域结果状态

缓存状态针对“同一类别、当前域版本、当前插件契约”。成功观测是可复用的候选提示；排除候选的 `ReusableNoFit` 才是严格证书：

| 状态 | 可以省略的计算 | 使用条件 |
| --- | --- | --- |
| `ReusableFit` | 非胜出域的本组完整试放 | 首组真实成功、类别输入等价、域版本未变；作为乐观候选，最终选中仍须真试放，失败则回退原路径 |
| `ReusableNoFit` | 本组在该域的试放和评分 | 本组在该域不可能成功，且无 FutureIdle/Pipeline/释放资源旁路 |
| `Unknown` | 无法凭历史结果省略试放 | 若分数可能进入最高分集合，用本组 Pod 完整试放 |

首版只用**建索引组的真实成功观测**记录 `ReusableFit`：首次建索引时通过原 `allocateForSubJob` 对实际访问梯度内的候选域使用本组真实 Pod 完整试放，成功域的 `Statement` 经 `SaveOperations` 保存后再 `Discard`。后续组与建索引组在被缓存的梯度、HyperNode 分数、资源证书和 SubJobReady 输入上须等价；节点级 PrePredicate、Predicate、NodeOrder、BestNode 和设备选择可以因标签不同而得到不同结果，历史成功只作为乐观候选。候选域的节点资源、设备状态和拓扑成员须未变，试放与 `Discard` 须无残留副作用。这些条件允许复用“曾成功”的观测，**不保证**后续组的贪心试放必然成功。对卡组/NUMA 等约束，只有它们确实在试放路径执行并成功时才算已验证；延迟到绑定阶段的检查不能由试放成功代证。缓存不重放建索引组的 Pod→Node 选择或 `Statement`；选中域仍对本组真实 Pod 试放。

例如，同一组中 Pod A 可选节点 1/2、Pod B 只能选节点 1；首组 A→2、B→1 成功，后续同构组若让 A→1，B 可能失败。本方案不为这种节点顺序另设证明或 `Unknown` 门槛：该域仍是 `ReusableFit` 候选，若被选中，当前组真试放失败后按第 5.5 节回退。它若未被选中，不会造成错误放置；但乐观候选可能进入同分抽签，随机选择分布不承诺与“每域均真试放”完全一致。第一阶段保留**梯度优先和最高分有效放置**，不承诺逐次随机轨迹等价；需把真试放失败率与回退成本纳入验收。

“域未变”必须覆盖域结果和评分的**全部**状态依赖，而不只是 `NodeInfo.Idle`。首组最终提交到域 A 后，其他域 B 的资源虽可能未变，但 Pod 间/组间关系、TopologySpread、跨域共享限额或其他未审计的全局状态仍可能使 B 的结果变化；首版通过建缓存前的负载准入和技术约束排除这些路径。Queue 额度与本组 Gang/fit-error 条件不能由成功观测代替，仍在当前组执行的真实试放及外层流程中按原位置检查。v1.16.0 在 NodeOrder 最高分节点并列时会随机选一个；这类**仅影响域内贪心成败**的差异允许由胜出域真试放与失败回退处理，不增加逐节点排列证明。若随机性或插件副作用会改变跨域梯度、分数或其他候选域的状态，仍须准确失效或走原路径，不能仅靠胜出域复验。

首组**失败观测**不对称：一次试放失败可能只是当前 Pod 顺序、节点顺序或贪心选择失败，不能据此证明该域不存在其他成功放置。即使某插件的失败结果在相同输入下可确定性复现，也需先核对原路径的诊断与下一组状态语义；第一阶段只用下面的安全容量上界签发 `ReusableNoFit`。

首版的容量证书只用于**证明不可行**，不把资源余量推断为设备一定可放置。设本组有 `M=K` 个待调度 Pod，且参与此证书的每个 Pod 有相同的有效请求向量 `q`；组内请求不同则跳过这项容量证书，成功观测仍可按完整有序模板判断。仅对严格扣减、无超卖且 `InitResreq` 与实际 `Resreq` 一致的正请求资源维度 `r`，按域内每个候选节点当前空闲量 `a[n,r]` 计算 `u[n] = min_r floor(a[n,r]/q[r])`，负值按 0 处理；若不存在可靠且实际限制放置数的维度，就不签发该证书。`U = min(M, Σu[n])` 是安全上界。只有 `U < M` 且无 FutureIdle/Pipeline 等旁路时，才签发 `ReusableNoFit`；否则保持 `Unknown`，除非有首组成功观测可签发 `ReusableFit`。例如 4 卡 Pod、`M=4`，单个 8 卡节点的上界为 2，可排除该域；两个 8 卡节点的上界为 4，仍需真实试放或历史成功观测。对于 2/4 卡 Pod，这种计算不会误用“节点数小于 Pod 数”作为不可行条件。

2 的幂次请求只使整除容量易于计算，**不证明设备拓扑可分割**。卡组互联、故障卡、NUMA 或设备选择顺序可能令实际可放置数低于标量上界，这不会使 `U<M` 的排除失真。若设备资源被 `api.NewResource` 的 `IgnoredDevicesList` 排除，`NodeInfo.Idle.Get(NPU)` 可能为 0；首版不使用该维度签发不可行证书，除非商用插件已经提供可审计、可精确读取的设备容量。资源值按 Kubernetes Quantity 的精确单位计算；无法保证取整方向或存在共享/超卖时，不使用该维度签发不可行证书。设备检查未在试放路径执行时，不能把首组成功观测记为 `ReusableFit`。首版不新增设备容量接口或逐节点可行下界计算；这类域由当前组真实试放，后续视 profile 和插件契约再扩展。

一次贪心试放失败绝不能升级成 `ReusableNoFit`。若候选域之间的临时试放有共享随机或全局副作用，改变试放顺序可能改变本组结果；首版让该类别整组走原路径。正常路径须保持梯度与分数索引完整、验证可能胜出的 `Unknown` 域，并对胜出历史候选真试放；同分候选中可能含乐观误报，单次抽签分布不承诺与原路径完全一致。

### 5.3 资源过滤、评分与增量失效

现有 `FilterGradientsByMinResource` 逐域汇总 `RealNodesSet` 的 `Idle` 与 `FutureIdle()`。首版缓存是否通过粗过滤；域变脏时重新调用现有 `hyperNodeSatisfiesMinResource`，确保空域、缺失节点与资源求和语义一致。若后续 profile 证明脏域重算仍昂贵，可在同一阶段进一步维护增量资源账本，并先做逐步差分验证。

NTA 的 HyperNode 得分含单域 binpack 基础分和特定并列情况下的 `scoreWithTaskNum` 补分。首版限定全 Pending、Task `NodeName` 为空，使该补分为 0。v1.16.0 的 NTA 基础分按 SubJob 的**全部 `K` 个 Task 请求**计算；即使将来扩展到 `M<K`，也不能擅自把评分请求量改成 `M` 个 Task。NTA 完整评分和索引评分必须共用同一个单域基础分函数及最终缩放逻辑；不能通过分数量化或容差改变同分集合。当前基础分会遍历 `tasksRequest` 的 Go map，多个加权资源维度下浮点累加顺序可能变化。实现前须让共用函数使用固定资源顺序，并在开关关闭与开启时都调用它，再做最高分集合差分验证；若商用配置不能保证这种评分一致性，该组合不得启用索引。非有限分数直接回退原路径。若其他 HyperNodeOrder 插件没有单域可分解契约，或评分依赖整个成功候选集合，则该类别走原路径。

Session 中复用 `HyperNodeIndex` 的节点→最细域及祖先链；普通树形拓扑无需再复制每个节点的祖先列表。对重叠节点选择器，只为实际重叠节点补充其全部包含域，确保不能遗漏非祖先域。NTA 的 Allocate/Deallocate 回调按此索引更新临时资源账本；不再扫描 `ssn.HyperNodes`。**当前根域内任何 SubJob** 经缓存路径或原路径成功恢复操作后，都由同一个更新入口收集实际变化节点，经反向索引取并集，推进相应域版本，并把已初始化的变化域加入各类别自己的待刷新集合；若该次放置还改变梯度成员、排序或其他跨域输入，则删除受影响类别。某类别下一组查询前先将其待刷新域移出旧分数桶，重算粗过滤与基础分；原有成功观测因域版本变化而失效，`status` 只能由当前容量上界重新判为 `ReusableNoFit`，否则为 `Unknown`。所有字段在同一快照上算完后整体替换记录并插入新桶，再清空**该类别**的待刷新集合。候选试放中的 Allocate→Discard 属于临时状态，不推进跨组域版本，但必须验证插件设备状态及其他回调也被完整恢复。

显式 `topologySpreadConstraints` 在建缓存前按 Job 检查，包含 `DoNotSchedule` 与 `ScheduleAnyway`，不解析 selector、拓扑域计数或 `minDomains`。命中后当前候选根域不创建缓存，整个 Job 继续走原路径；不会出现一个 SubJob 走原路径后，其他 SubJob 仍使用可能受其影响的旧缓存结果。没有显式声明时不检查 `SystemDefaulting` 是否为当前 Pod 生成默认软规则，直接按其他条件判断缓存准入。`nodeorder` 默认注册的 PodTopologySpread Score 在实际试放时照常执行；缓存不持有它的分数或节点选择结果。若胜出域因分布评分改变贪心节点选择而试放失败，先回滚并按第 5.5 节走原路径。

公共 `PrioritizeHyperNodes` 还会按 Go map 顺序累加各插件的浮点分数。仅固定 NTA 内部资源顺序不足以保证单域索引与完整评分稳定一致；实施时已同时固定插件名累加顺序，并增加浮点非结合性回归测试。该改动对开关关闭的原路径同样生效，正式 v1.16.0 对照仍须单独记录评分差异。

### 5.4 按分数选域与最终复验

对当前梯度，从最高分桶开始检查。桶内全部 `Unknown` 域用**本组真实 Pod**完整试放；失败仅写本组临时结果，不更改跨组状态。桶内未知域全部验证后，若存在本组成功域或 `ReusableFit` 域，该集合是本梯度当前最高分**待确认候选集合**；同分随机选一个，若来自 `ReusableFit` 则必须真试放。真试放成功即得到最高分有效放置；失败则按第 5.5 节回退原路径，不能沿旧索引直接改选次优域。若当前梯度无候选，则按原梯度顺序继续。

`ReusableFit` 最终被选中时仍需调用原 `allocateResourcesForTasks`，用**当前 SubJob 的 Pod**在胜出域完成一次真试放并保存操作；它会按原路径执行逐 Pod 的 `Allocatable`、`PrePredicateFn`、域内候选节点的 `PredicateNodes`、节点选优和 `Statement.Allocate`，不沿用首组的 Pod→Node 映射。这里不要求对全局所有节点重新过滤；没有胜出的 `ReusableFit` 域则省去本组的节点级试放。本组刚试放成功的 `Unknown` 可沿用本组 `SaveOperations`，无需再次运行 Predicate。若选中的 `ReusableFit` 域在本组真试放时因 Queue、Gang、Predicate 或其他原因失败，可能是本组条件变化或历史成功观测的乐观误报；不沿旧索引直接改选次优域。必须先确认试放按原路径丢弃并恢复本组入口状态，丢弃**当前候选根域的整份旧缓存**，为该 Job 的当前根域设置本次 Session 的缓存禁用标记，让本组至多一次重走原 `allocateForSubJob`。不根据本次原路径结果重建当前根域的索引；该 Job 在本次 Session 内再次试算此根域时仍走原路径，其他候选根域可独立建缓存并继续使用。普通 `Unknown` 域试放失败仅记为本组临时结果，继续检查其他候选，不触发这项 Job/根域级 Session 降级。确认胜出后统一经原 `RecoverOperations` 恢复操作；该恢复步骤重放的是当前组已验证的操作，不再次运行 Predicate。若无梯度可用或需要完整 FitErrors/拒绝原因，先丢弃本组所有临时试放并恢复本组入口状态，再执行原路径生成诊断。

```text
for gradient in original_order:
    initialize_if_first_visit(gradient)
    refresh_dirty_domains(gradient)
    for bucket in descending_score_order:
        candidates = reusable_fit_domains(bucket)
        for domain in unknown_domains(bucket):
            result = full_trial_with_current_pods(domain)
            if result.success:
                candidates.add(domain)
            discard_trial_and_keep_this_group_saved_operations(result)
        if candidates.non_empty():
            winner = random_choice(candidates)
            if winner.has_no_current_trial:
                if not full_trial_with_current_pods(winner).success:
                    restore_group_state_or_abort()
                    disable_cache_for_current_job_root_this_session()
                    discard_old_cache_for_current_root()
                    return run_original_path_once()
            recover_winning_statement_or_abort_on_partial_replay()
            mark_changed_domains()
            return
run_original_path_for_complete_failure_diagnostics()
```

精确性的前提是粗过滤与不可行证书不错误排除域、索引分数与当前完整评分一致、未知域试放可按分数顺序独立验证。缺失任何前提则整组回退。极端碎片化时高分 `Unknown` 可能很多，最坏仍需遍历全部候选；第一阶段不会用访问预算改变选优语义。

### 5.5 事务与回退

现有 `allocateForSubJob` 对每个候选域复制 `SubJobWorksheet`，调用 `allocateResourcesForTasks`；失败时后者自行 `stmt.Discard()`，成功时调用方先 `SaveOperations(stmt)` 再 `stmt.Discard()`，并恢复试放前的 Job/SubJob HyperNode 放置字段。选定胜出域后，新的 `finalStmt` 通过 `RecoverOperations` 重放所保存的当前组操作；外层 `allocateForJob` 对各 Job 根域也采用“保存操作→丢弃试放→恢复胜出”的同一模式。首版缓存沿用这些边界，不保存跨组 `Statement`，也不新增通用事务层。首版正常试放只允许 `Allocate`，Pipeline/Evict 已由准入排除。

`Discard` 不是通用的内存快照恢复：`Statement.Allocate` 会设置 `task.Pod.Spec.NodeName`，`unallocate` 清空 `Task.NodeName`，但没有直接清空 Pod 对象的 `Spec.NodeName`；`SaveOperations` 克隆 Task 时还保留同一 Pod 指针。原路径也存在这一行为，缓存实现不能仅因调用了 `Discard()` 就假定所有输入字段回到入口。须确认目标试放回调不读取这个残留值，或对缓存试放增加明确的 Pod 字段快照与恢复，并对比开启/关闭缓存时后续候选的输入与结果。设备注解等可变 Pod 字段同样按实际试放路径核对。

因此回退分三种情况，不能合并为一条“异常时重试”：

1. **尚未试放就发现准入、键或索引失效。** 直接调用原 `allocateForSubJob`，无需事务恢复。
2. **历史成功候选选中的域真试放失败。** `Unknown` 域试放失败是正常候选结果，恢复该次临时状态后继续搜索；只有 `ReusableFit` 胜出域的真试放失败才触发保守降级。复用 `allocateResourcesForTasks` 的失败 `Discard`，并恢复本组 Worksheet、Job/SubJob 放置字段及缓存路径额外改变的 Pod 输入；本组其他成功候选试放也须按既有路径 `SaveOperations` 后 `Discard`。缓存路径还须隔离候选试放对 `JobFitErrors`、`NodesFitErrors` 和拒绝跟踪的改动，回退前恢复本组入口的诊断状态，避免原路径读到缓存试放留下的错误或重复记录拒绝原因；不能只恢复资源和放置字段。确认这些操作完成后，丢弃当前根域的**所有类别旧缓存**，为该 Job 的**当前根域**设置本次 Session 禁用缓存标记，本组至多执行一次原 `allocateForSubJob`。不根据原路径成功与否或失败原因再次建当前根域的索引；该 Job 在本次 Session 内再次试算此根域时仍走原路径，其他候选根域的缓存不受影响，仍可独立建立和使用。其他 Job 也不受影响。下一 Session 使用新快照，当前根域重新检查准入并允许建缓存；若该 Job 已完成调度，则自然不再建表。原路径仍保留每个候选域的 Queue 检查与完整诊断。现有 `Discard()` 不返回清理错误，只记录日志；接入缓存回退前须提供可观测的清理结果或等效状态核对，不能把调用 `Discard()` 本身当作回滚成功。若回滚不能确认完成，不重试并停止当前 allocate 流程。Queue 拒绝可能触发这项保守降级，但它不证明历史成功观测本身错误；须单独统计，以评估性能代价。
3. **`RecoverOperations` 在恢复胜出操作时失败。** 不能当成第二种情况直接重试：它可能已重放前几个 Pod。现有 `Statement.Allocate` 对失败的单 Pod 会尝试 `unallocate`；但 `RecoverOperations` 会保留此前成功的操作并返回错误，当前 `allocateForSubJob` 和 `allocateForJob` 的错误分支只返回 `nil`，没有自动清理该 `finalStmt`。`Statement.Discard()` 又不返回错误，`unallocate` 对部分缺失状态和 Deallocate 回调错误也不提供可靠的失败信号。**这是既有错误路径的缺口，不是外层已有的清理能力。** 在接入缓存前须对这条错误路径做定向加固：错误分支持有并丢弃部分恢复的 `finalStmt`，恢复放置字段与 Worksheet；让 `Discard`/`unallocate` 的实际清理失败可观测，并把失败操作自身的回滚错误与原错误一起上报。`allocateForSubJob`、`allocateForJob` 到 `allocateResourcesForQueues` 需能区分“正常无解”和“清理失败”，后者停止当前 allocate 流程，不能继续试下一个根域或 Job。清理成功前不在当前组重试；首版可直接结束本组/根域试算并记录错误。回归测试须在第 2 个及以后 Pod 的重放中注入 Allocate 回调失败，核对 Task 状态、Node/Queue/NTA 账本和后续候选隔离。

禁用标记建议由本次 `allocate` 的 `allocateContext` 持有，按 `(JobID, rootHyperNodeName)` 查询，例如 `cacheDisabledRoots map[api.JobID]sets.Set[string]`；创建上下文时初始化，下一 Session 使用新上下文时自然清空。进入一个候选根域、创建同构类别前先检查该 Job 和根域的组合。不能只在根域局部缓存中记录，因为 `allocateResourcesForQueues` 在剩余任务未完成时可能将同一 Job 再次入队并重访该根域。这里的根域是 `allocateForJob` 正在试算的 Job 候选根域，不是 SubJob 最终选中的一层或二层域；其他根域可按自身的缓存生命周期独立建表和复用，并不读取失效根域的旧结果。一个根域的试放失败不清理或禁止其他根域的缓存；这要求失败试放和此前临时试放已完整回滚，且跨根域共享状态已由准入和失效契约排除。若发现插件全局契约失效或回滚不能确认完成，不能仅靠根域局部降级继续调度。

上述真试放与重放发生在本次 Session 的 `Statement.Commit` 前。若之后异步 PreBind 或 Kubernetes Bind 失败，已经超出这份候选根域缓存的生命周期；沿用现有任务 resync/后续 Session 重试路径，不用旧缓存结果在原 Session 内改选域。

这里的完整回滚仍要求目标路径的设备与扩展回调可逆；如果其私有状态无法随现有 Deallocate 恢复，就不能复用历史成功结果。根域整体正常回滚时销毁缓存，不反向恢复各域版本。

缓存不能把“未访问低分域的失败详情”当作完整诊断，也不能凭索引直接把 Job 标成 Unschedulable。启用 `UnschedulableJobCache` 拒绝跟踪时首版直接走原路径。缓存容量达到上限时，后续 SubJob 改走原路径，不裁剪候选域来控制内存。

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
    P->>S: 恢复胜出操作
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
        C->>C: 恢复组局部状态、丢弃旧缓存、禁用本 Job 当前根域缓存
        C->>O: 当前组至多一次原路径重试
        O-->>A: 原路径结果
    else RecoverOperations 重放失败
        P->>S: 清理已成功重放的操作
        C-->>A: 终止本组/根域，不在脏状态上重试
    end
    A->>C: 切换其他根域时仍可独立建缓存
    A->>C: 根域退出或 Session 结束时销毁该根域缓存
```

## 7. 用户行为与用法

本能力是调度器侧的可选优化。工作负载用户仍按现有 VCJob 拓扑与 partitionPolicy 声明 Job/SubJob 约束；不添加新的 Job 字段。管理员在实现落地后可在 `volcano-scheduler.conf` 的 `allocate` action 参数中开启，默认关闭。下面的参数是**本设计拟新增**的配置，当前 v1.16.0 不识别它：

```yaml
actions: "enqueue, allocate, backfill"
configurations:
  - name: allocate
    arguments:
      subjobPlacementCacheEnable: true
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

管理员应保留商用环境原有 actions、tiers 和插件配置，仅在对应 `allocate` 配置中增加参数；启用布尔值不代表所有 Job 都能命中。调度器按当前 Job 的有效 Pod/PodGroup 声明、同构键和状态边界判断是否适用；不适用的负载自动走原路径。关闭参数后，新 Session 不再建缓存；配置变更不在已有根域试算中途改变语义。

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
| UC1b：Pod/SubGroup 间关系与分布约束 | 当前 Job 任一 Pod 有 Pod 间亲和/反亲和或显式 `topologySpreadConstraints`，或将来声明 SubGroup 间亲和/反亲和 | 当前 Job 不建缓存、仍按原插件路径调度；不得只让一个 SubJob 回退后继续沿用其他组的旧缓存结果。仅其他 Job 的 Pod 有 Pod 间亲和/反亲和时，当前 Job 仍可准入；`nodeAffinity` 与组内二层 HyperNode 拓扑要求亦可准入 |
| UC1c：其他 Pod 的反向约束与标签差异 | 其他 Job 的已放置 Pod 有 required/preferred 亲和/反亲和，分别构造 selector 只匹配首组、只匹配后续组和均不匹配；另构造设备标签规则 | 不因外部 Pod 或标签差异而全局禁用缓存；同构类可复用乐观成功提示，但绝不把首组谓词失败缓存为不可行；胜出域用当前标签真试放，失败后该根域本次 Session 降级并由原路径给出结果；对照原路径核对最高分有效域与节点选择 |
| UC1d：Soft 转换与有效拓扑等价 | Job Soft + SubJob Hard、Job Hard + SubJob Soft、两级均 Soft，分别构造有效上限及根域相同或不同的同构组 | 只在有效梯度、评分输入和根域等价时复用；与关闭缓存的原路径比较梯度、评分及最终放置约束；随机试放导致的单次集合差异单独分析；有效上限变化时重建或失效 |
| UC1e：PodGroup 级反亲和 | 当前 Job 声明对其他 PodGroup 的 required、preferred 或两者兼有规则，匹配的对端 PodGroup 已占用部分域 | 当前 Job 可建缓存；required 与原路径得到相同的候选梯度，preferred 与原路径得到相同的域评分；本 Job 连续放置 SubJob 不因自身占用使对端约束变化；根域或 Session 变化时重新建索引 |
| UC2：域资源逐步耗尽 | 某胜出域的空闲整卡节点从 4 降到 3 | 所有包含该节点的域版本推进；该域历史成功观测与分数刷新，不会凭旧 `ReusableFit` 越过版本检查 |
| UC3：高分未知域 | 设备/谓词结果没有可复用的历史成功观测 | 该域若可能胜出必须真试放；成功后进入同分候选集合，失败仅记本组临时结果 |
| UC4：同分域 | 多个域基础分完全相同 | 验证全部可能胜出的未知域，再从最高分候选集合随机选择；历史成功候选胜出时真试放 |
| UC5：碎片化与近似同构 | Pod 约束不同、节点可用性随顺序变化 | 类别不匹配或跨域副作用无法隔离时回退；组内贪心顺序差异由胜出域真试放与失败回退处理，不能把上组失败当永久失败 |
| UC5a：节点可容纳多 Pod | 8 卡节点上请求 2/4 NPU，另含 CPU/内存限制；分别构造完整、残缺和拓扑受限卡组 | `U<M` 才能凭可靠容量上界判不可行；`U≥M` 不能判可行；首组真实成功可记乐观候选，胜出时仍需当前组真试放。不得仅凭节点数排除多 Pod/节点场景 |
| UC5c：首组成功观测复用 | 首组在多个域真实试放成功，最终只占用域 A；随后分别测试未变域 B、已变域 A、域内最高分节点随机并列和跨域插件状态变化 | B 在输入等价、状态未变且回滚完整时可保持 `ReusableFit`；随机选择导致胜出域真试放失败时禁用本 Job 当前根域本次 Session 的缓存并重走原路径；A 与跨域依赖变化的域须失效并重算或真实试放 |
| UC6：重叠域/多个梯度 | 节点属于祖先域和标签形成的重叠域；低层梯度无解 | 刷新全部包含域；按原梯度顺序进入下一梯度，不跨梯度混排分数 |
| UC6a：显式 PodTopologySpread | 任一 Pod 声明硬或软 `topologySpreadConstraints` | 当前 Job 的候选根域不建缓存，原路径完成调度；分别核对硬/软规则的原有结果 |
| UC6b：仅系统默认软分布约束 | Pod 无显式 `topologySpreadConstraints`，分别构造匹配与不匹配其标签的 Service/控制器选择器；再让先前 SubJob 放置改变 hostname/zone 计数 | 两种情况均可建缓存；胜出域必须用当前 Pod 运行默认非零权重的 `nodeorder` Score 并真实试放；评分改变导致历史成功提示失准时回滚并降级。与关闭缓存的原路径比较最高分有效域、实际节点分数和放置，记录回退率与耗时 |
| UC7：试放及重放异常 | `ReusableFit` 胜出域当前 Pod 真试放失败；分别构造可解释的本组条件失败、未知 Predicate/设备失败、普通 `Unknown` 域失败，以及 `RecoverOperations` 在第二个及以后 Pod 失败 | 历史成功候选胜出域失败且回滚完成时丢弃旧根域缓存，本组至多一次原路径重试；该 Job 当前根域本次 Session 不再建缓存，再次入队重访此根域也走原路径；其他根域仍可建缓存，下一 Session 此根域重新评估。`Unknown` 失败只影响本组候选；重放失败先清理已恢复操作并停止当前组/根域。核对 Task/Pod 节点字段、设备注解、回调账本及回退前后 fit errors/拒绝跟踪 |
| UC7a：Queue 动态变化 | Job 已进入 `allocate`；首组成功后 Queue 余额仅够下组部分 Pod | Queue 弹出时仍检查 `Overused`；每个实际试放 Pod 继续检查 `Allocatable`，胜出域试放失败后按原路径生成结果，不把首组的 Queue 许可缓存为后续组许可 |
| UC8：不支持能力/容量上限 | 插件无契约、启用拒绝跟踪或缓存达到内存上限 | 自动走原路径；不截断候选域、不改变最终诊断 |

UC1 是性能主场景；UC2–UC8 用于证明“计算减少”没有改变调度语义。节点选择随机并列是 `ReusableFit` 乐观观测和失败回退的重点验收边界，不改变原有选节点策略。

## 9. 性能模型、观测与验收

设 `S` 为同类 SubJob 数、`H` 为首次访问的候选域总数、`F` 为一次完整域试放成本、`D` 为本组变化域数、`N_d` 为脏域平均成员节点数、`H_u` 为必须真试放的高分未知域数、`K` 为本组 Pod 数、`A` 为变化节点平均所属域数。原路径的域试放接近 `O(S × H × F)`，另有每组全域资源过滤、评分和 NTA 回调扫描。索引常见路径的目标为：

```text
冷启动：O(H × (F + N_d) + H log H + 拓扑成员关系总数)
后续每组：O(D × N_d + (D + 1) log H + (H_u + 1) × F + K × A + T)
```

`T` 是分数桶维护与同分抽取成本；桶内全为历史成功候选时，抽取可做到 `O(1)`。上式按主场景 `C=1` 个同构类估算；多个类别时，每次放置还需为各类别标记已初始化的变化域，额外成本与 `C×D` 同阶，故要限制活动类别数。若重叠域使 `A` 接近 `H`，收益会下降；极端情况下仍是全域工作。若实际每组访问 750 域，原路径 1250 组最多约 93.75 万次域试放；假定首组访问 750 域、后续每组仅真试放一个胜出域，则约 1999 次。**这是理想工作量示意，不是时间预测或实测结果；显式 TopologySpread 作业不走这条缓存路径。**

首版拟新增五组聚合指标，统一由 `pkg/scheduler/metrics` 暴露；当前 v1.16.0 尚无这些指标。名称中的 `volcano_` 沿用现有 Subsystem。统计单位是**一次 Job × 候选根域 × SubJob 的试算**，同一 SubJob 试算多个根域会分别计数。`result`、`reason`、`source` 等标签只使用代码定义的有限枚举，不能写入 Job、Pod、Queue、HyperNode 名称、插件错误文本或同构类键。

| 建议指标（类型） | 统计口径与诊断价值 |
| --- | --- |
| `volcano_subjob_placement_cache_attempts_total{result,reason}`（Counter） | 每次根域试算结束只加一；`result` 为 `build`、`hit`、`bypass`、`fallback` 或 `disabled`。`hit` 表示经过缓存搜索并成功完成本组放置，不等于一定节省了域试放；`fallback` 表示丢弃当前根域缓存并重走原路径，随后重访该根域的组计入 `disabled`。`reason` 对正常路径固定为 `none`，其他路径使用固定的负载准入、插件契约、容量、评分、Queue 拒绝、胜出域试放失败、状态失效或清理失败枚举。 |
| `volcano_subjob_placement_cache_winner_total{source,outcome}`（Counter） | 每次选出最高分候选时计一次；`source` 为 `reusable_fit` 或 `unknown`，`outcome` 为当前 Pod 真试放 `success` 或 `failure`。用它区分历史候选被选中的次数与真正通过复验的次数；没有选出候选时不加。 |
| `volcano_subjob_placement_cache_domain_work_total{operation,path}`（Counter） | 累计实际执行的工作；`operation` 限定为 `gradient_build`、`resource_filter`、`domain_trial`、`domain_score`、`dirty_refresh`、`nta_domain_visit`，`path` 限定为 `original`、`build`、`hit`、`fallback`。`domain_trial` 只统计调用完整域试放的次数，包含未知域、胜出复验和回退；反向索引收益看 `nta_domain_visit`。原路径也在相同调用点计数，才能做 A/B。 |
| `volcano_subjob_placement_cache_duration_seconds{phase}`（Histogram） | `phase` 限定为 `subjob_original`、`subjob_build`、`subjob_hit`、`subjob_fallback`、`refresh`、`search`、`winner_trial`。SubJob 总时长每次试算只观察一次；阶段耗时可重叠计入总时长，用来识别缓存维护反而更贵的情况。桶须覆盖毫秒级到分钟级。 |
| `volcano_subjob_placement_cache_entries{kind}`（Gauge） | `kind` 为 `class`、`domain`、`score_bucket`；表示当前所有活动 Session 的存活条目，建表及组结束时更新，Session 关闭后扣除/清零。与进程 heap/alloc/GC 指标对照，检查是否随 SubJob 数增长。 |

热点循环先在 SubJob 局部累加计数，离开该组时一次性更新 Counter；不得对每个节点或每个候选域调用 `WithLabelValues`。`winner_trial` 的计时只包围本组真实试放，回退计时并入 `subjob_fallback`；清理失败须记录为错误原因，不能静默归入普通无解。根据 `attempts_total` 计算准入率和完成缓存路径比例，根据 `winner_total` 计算历史候选复验成功率，再用 `domain_work_total{operation="domain_trial"}` 和耗时判断**实际收益**；单看候选命中率不能证明加速。常态不增设逐 Job 指标；调试个案用已有事件/日志关联 Job，并用 CPU profile、HeapAlloc/HeapInuse、每周期分配与 GC/RSS 分析剩余热点。端到端“最后一个 Pod 创建完成至全部绑定”由压测工具计时，不能用 scheduler 内部直方图代替。

实施阶段 0 已先为原路径接入 `domain_work_total` 的 `gradient_build`、`resource_filter`、`domain_trial`、`domain_score` 四类计数和 `subjob_original` 耗时；NTA 的节点成员访问在插件内聚合，Session 关闭时写入独立的 `volcano_hypernode_membership_visits_total{event}`。缓存命中、回退、脏域、条目等其余指标待缓存主路径接入时按上表补齐，当前指标不能被解读为已有缓存收益。

正确性以**同一代码版本、开关关闭**的原路径为 oracle。对确定性场景对照梯度、域评分、最终放置、资源账和失败诊断；对随机节点/域并列场景，核对每次最终选中的域确实在当前 Pod 真试放中成功、位于本次最高分候选梯度，及失败后完整回滚并重走原路径。乐观成功观测允许改变同分域的单次抽签与选择分布，不要求它与逐域真试放路径逐次一致；但不允许因索引遗漏而跳过严格更高分、尚未验证的候选，或把未经证明的失败用于排除候选。NTA 固定浮点累加顺序是双方共用的前置改动，须单独记录它相对未修改 v1.16.0 的评分差异；正式 v1.16.0 仍保留为性能基线。覆盖第 8 节所有 use case，并对首组成功观测的等价/失效边界，以及 `U<M`、`U=M`、容量维度未知三类边界做性质测试；覆盖 1/2/4/8 卡、CPU/内存先耗尽、设备资源被忽略、碎片/故障卡、插件分配失败及不同节点顺序。

性能以**Pod 创建完成到全部绑定 < 60 秒**为目标，同时报告提交到全部绑定、P50/P95、scheduler CPU/峰值内存及上述内部工作量。用正式商用插件配置、真实 NPU 插件或经验证的等价适配进行 A/B；正式 v1.16.0、仅反向索引、完整第一阶段三组对照，统一 CPU 限额、QPS/Burst、日志和负载脚本。2100 节点/16000 NPU 与 6000 节点/5000 Pod 场景各至少三次无 pprof 计时，再独立采 CPU profile 和 heap/alloc profile。另保持 Job 规模不变，对 2000、5000、10000 节点测试候选域增长的影响；再用多个连续 Session 测试同一作业分批完成时的建表分配与 GC。分别在前期、中期、末期 SubJob 注入一次可完整回滚的 `ReusableFit` 真试放失败，记录禁用后的原路径组数和总耗时；对仅有一个有效根域的目标场景，前期失败可能让本次 Session 的性能接近未启用缓存；多根域场景须分别报告失败根域与其他根域的命中情况，不能只报告无回退的理想路径。未完成这些实测前，不宣称 60 秒目标已经达成，也不宣称缓存内存开销已验收。

## 10. 实施顺序与代码落点

| 阶段 | 主要改动 | 完成标准 |
| --- | --- | --- |
| 0. 可观测性 | `allocate`、NTA 回调和评分埋点 | 能区分梯度、过滤、试放、NodeOrder、HyperNodeOrder 与回退成本 |
| 1. 反向成员索引 | `pkg/scheduler/api/hyper_node_index.go` 和 NTA Allocate/Deallocate 回调 | 节点查询覆盖祖先/重叠域；资源账本与旧扫描差分一致 |
| 2. 同构类与域状态 | `allocateForSubJob` 接入内部缓存组件 | 首组原路径；历史成功候选胜出域真试放失败后本 Job 当前根域本次 Session 禁用缓存；无误判与状态残留 |
| 3. 梯度、资源和分数索引 | NTA 共用固定资源顺序的单域评分函数；`allocate` 维护域版本与分数桶 | 命中后不再每组遍历全体域；评分与梯度一致，随机路径仍以胜出域真试放和失败回退保证有效放置 |
| 4. 商用负载覆盖 | 验证负载声明准入、真实 NPU 试放及回调可逆性 | 适用率、历史成功候选覆盖率、回退率可观测 |
| 5. 大规模验收 | 2100/6000 节点压测及 CPU profile | 有证据判断是否达到 60 秒及剩余瓶颈 |

建议新增 `pkg/scheduler/actions/allocate/subjob_placement_cache.go` 封装类别键、域记录、梯度索引与版本；`pkg/scheduler/actions/allocate/allocate.go` 管理候选根域生命周期、准入、成功后统一标脏和失败后的 Job/根域级 Session 降级；`pkg/scheduler/plugins/network-topology-aware/network_topology_aware.go` 提供共用单域评分，反向成员查询置于现有 `HyperNodeIndex`；`pkg/scheduler/metrics` 提供低基数指标。配置参数 `subjobPlacementCacheEnable` 默认 `false`，首版不暴露候选置信度阈值或搜索预算。先单独验证反向索引和评分一致性，再接入缓存开关，以便归因和回滚。后续插件或场景扩展先增加对应的等价与失效测试，再扩大准入判断，不修改缓存记录格式来容纳尚未实现的能力。

### 10.1 实现期验证与结论记录

以下事项随对应阶段实现验证，不在设计阶段推定为已满足。每项完成后在本节写明**结论（通过、限定回退或未通过）、代码与测试证据**；性能项还需附商用配置和 A/B 数据。正确性项未通过时保持缓存默认关闭，或使受影响负载走原路径，不能仅凭理论分析放宽准入。

| 待验证事项 | 对应阶段与明确结论所需证据 | 当前状态 |
| --- | --- | --- |
| 同构键与商用 NPU 插件契约 | 阶段 2、4：列出目标路径实际读取的 Pod/组字段及状态；验证 TaskOrder、过滤、设备选择、回调可逆性及节点随机并列时的胜出域真试放和失败回退；给出目标负载的准入率。无法证明的路径明确回退 | 待实现验证 |
| 试放、回滚及部分重放失败 | 阶段 2：对照试放前后 Task、Pod、Node、Queue、设备及诊断/拒绝跟踪状态；在第 2 个及以后 Pod 的 `RecoverOperations` 注入失败，证明清理成功或停止后续试算 | 已增加 `DiscardWithError`、清理 Pod 节点字段和部分重放自动回滚；定向单测通过。设备私有状态与完整诊断隔离尚待商用路径验证 |
| 梯度与评分索引等价 | 阶段 3：覆盖原始 Hard、原始 Soft 及混合模式的 Session 转换，以及 PodGroup required/preferred 反亲和；对照开关关闭路径的梯度顺序、域评分和确定性场景的最高分结果；随机场景验证最终胜出域真试放、失败回退及不跳过严格更高分候选；记录固定浮点累加顺序相对原 v1.16.0 的差异。不能精确分解评分的路径明确回退 | 待实现验证 |
| 重叠 HyperNode 的反向成员查询 | 阶段 1、3：覆盖祖先域与重叠域的成员、账本和失效差分测试；证明目标热路径不再因重叠成员逐次扫描全部 HyperNode | 阶段 1 已实现，普通树、重叠和缺失祖先成员单测通过；大规模 CPU 对照待测 |
| Queue、gate 与缓存有效收益 | 阶段 4、5：在商用配置记录 `minResources`、Queue 余量、gate 使用情况、历史成功候选命中、胜出真试放失败及回退比例；分别报告准入率和实际加速组比例 | 待实测 |
| 60 秒目标与内存上限 | 阶段 5：按第 9 节完成 2100/6000 节点对照及跨 Session 测试，报告 P50/P95、CPU、域试放数、峰值内存和 GC；据结果确定缓存容量上限与是否达标 | 待实测 |

## 11. 第二阶段候选方向

有界搜索可在第二阶段另行设计和评估。它会改变最高分选择能力，不能混入本阶段的正确性与性能验收。部分 Gang、已有放置的 SubJob，以及设备插件容量下界或专用接口，须分别证明就绪数、评分和失效条件后再扩展首版范围。

同一 SubJob 内同构 Pod 的稳定 Filter 复用也留待第二阶段。现有 `predicates` 插件提供默认关闭的 `predicate.CacheEnable`，覆盖 `NodeUnschedulable`、`NodeAffinity` 和 `TaintToleration` 的部分静态判断；但当前键仅使用节点名与 `PodTemplateKey`，而 VCJob 写入的模板标记不含 namespace/Job UID，也不能代表准入后 Pod 的全部有效输入。失败结果仅以布尔值缓存还可能改变具体拒绝原因。若第一阶段完成后的 profile 表明这些过滤确为剩余热点，再单独设计键、失效、诊断和容量边界并做 A/B。第一阶段不新启用或改造该缓存；商用环境若已启用，应在对照实验中保持相同配置并记录其状态。
