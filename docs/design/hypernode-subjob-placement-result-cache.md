# HyperNode 同构 SubJob 精确增量调度索引（Volcano v1.16.0）

社区评审稿见[同构 SubJob 的 HyperNode 精确增量选择提案](hypernode-subjob-scheduling-cache-proposal.md)；本文保留算法细节与工作记录。

状态：设计细化，尚未完成精确索引实现或 60 秒性能验收。范围只包括 `volcano-scheduler` 的 `allocate` 路径。运行中不修改 HyperNode 归属；有界搜索和牺牲选优质量属于第二阶段，不纳入本方案。

## 要解决的线性开销

目标场景为 6000 节点、每节点 8 NPU、每 8 节点一个一层 HyperNode、每 8 个一层域一个二层域、一个三层根域。VCJob 含 1250 个同构 SubJob，每组 4 Pod、每 Pod 8 NPU，SubJob 限定二层域、VCJob 限定三层域。二层域约 94 个，一层域约 750 个；具体候选数由实际拓扑和梯度决定。

v1.16.0 每个 SubJob 先调用 `HyperNodeGradientForSubJobFn` 和 `FilterGradientsByMinResource`，再对当前梯度的每个候选域完整试放 4 个 Pod。只有试放完成，才用 `PrioritizeHyperNodes` 对成功域评分，选最高分并 `RecoverOperations`。所以仅复用“上组试放成功”仍留下每组 `O(H)` 的梯度生成、资源扫描和评分。

已有的保守实现通过 `subJobPlacementCacheEnable`（默认关闭）缓存成功试放结论，在选中域对当前 Pod 重新试放；它**尚未**实现本方案的梯度缓存、失败域处理、资源增量过滤和评分索引。它不能作为 1 分钟目标已达成的证据。

```mermaid
flowchart LR
    A[第一个同构 SubJob：原路径全量试放] --> B[按梯度保存候选状态及 NTA 基础分]
    B --> C[每个梯度的精确有序索引]
    D[胜出 Statement 恢复] --> E[根据实际变化节点标记所属 HyperNode]
    E --> F[只刷新脏域：资源过滤、试放状态、基础分]
    F --> C
    C --> G[从高分到低分验证未知候选及同分集合]
    G --> H[仅对胜出域放置本组真实 Pod]
    H -->|成功| D
    H -->|失败或证书失效| I[当前组原路径全量回退]
```

这里的“精确”指保留原调度器**当前梯度中所有可行 HyperNode 的最高分集合**，并保持先尝试低层梯度、同分随机选域的行为；原调度器本身没有求整个 VCJob 的组合全局最优。索引不能用“先找到一个可行域就停”替代选优，也不能把二层和一层域混为一个排序。

## 可复用范围与能力证书

缓存只活在一次 `allocateForJob` 对一个 Job 候选根域的试算内。外层根域的 `Statement` 被丢弃、Job 候选切换或 Session 结束时，整个缓存销毁；不跨 Job、根域或 Session 共享。它缓存的是候选域的**判断与评分输入**，不缓存可重放的 `Statement`、Pod 到节点的选择或设备 Reserve 结果。

第一个支持的类别刻意收窄：同一 Job 根域、相同 Hard 拓扑层级与梯度、完整 Gang、全部 Pending 且无 nominated/已绑定节点、相同任务数和调度相关 Pod 声明、没有 Pipeline/FutureIdle 路径。Pod 的资源、NodeSelector、污点容忍、优先级、TaskRole、插件读取的标签/注解和插件配置都属于类别签名。卷、DRA、host port、Pod 亲和、拓扑分布、NUMA、会按 Pod 身份变化的回调等暂不签发等价证书。

配置中的插件必须逐项确认：

| 能力 | 必须证明的性质 | 未满足时 |
| --- | --- | --- |
| Gradient | 同类 SubJob、同一根域的成员与层级顺序在本次试算内稳定 | 每组原路径；不能只复用旧梯度 |
| Predicate / NodeOrder / Reserve | 未变化域中的同构 Pod 试放结论稳定；所有跨域或全局依赖都可跟踪 | 该类别原路径 |
| HyperNodeOrder | 可按单域刷新基础分，并且候选集合相关补分可精确处理 | 原路径全候选评分与试放 |
| 状态事件 | 每次胜出恢复后可以定位全部变化节点和其所属域 | 整个类别失效 |

首版可以给经过审计的商用插件组合提供内部适配器，不把一个配置布尔值当作安全证明。当前保守代码使用已核对插件列表，并要求 predicates 的 PodAffinity 和 PodTopologySpread 显式关闭；精确索引必须再核对实际启用的 `EnabledHyperNodeOrder`、设备插件和节点选择逻辑。若实际商用组合大多不符合，KWOK 标量 NPU 的收益不能外推。

## 索引中的状态

每个同构类别按**原梯度顺序**保存原始候选域，梯度首次被访问时才构建结果。每个域最多一条索引记录：

```go
type DomainEntry struct {
    HyperNode       string
    Gradient        int
    Version         uint64
    ResourcePass    bool
    Outcome         Outcome // CertifiedFit、CertifiedNoFit、Unknown
    BaseScore       float64 // 当前类别、当前域资源状态下的 NTA 基础分
    Rejection       RejectionSummary
}

type GradientIndex struct {
    Ranking        OrderedScoreBuckets // score -> {CertifiedFit 稠密数组, Unknown 集合}
    ResourcePassed Set[string]
}
```

`CertifiedFit` 不是“上一组成功”的别名，而是插件能力契约和当前域版本共同保证：本组同构 Pod 按当前调度路径试放会形成完整方案。目标整卡独占场景可以为它建立具体证明：至少 4 个满足全部静态 Predicate 的节点各有完整 8 NPU、CPU/内存也满足单 Pod，且 NodeOrder/Reserve 不会使这些节点失效。没有这个证明时，即使历史试放成功也记为 `Unknown`，本组必要时重新试放；选中后始终对本组 Pod 真试放。

`CertifiedNoFit` 必须附有**充分的不可行证明**。例如在上述整卡独占场景，满足所有静态条件的可用整卡节点少于 4 个；随资源仅被分配、不会释放或改变约束，该证明仍成立。一次贪心试放失败**不是**这种证明：节点分数变化可能让下一组改用另一组节点，即使总空闲资源减少，也可能由失败变成功。无证明的失败一律记为 `Unknown`，不能永久排除。设备插件无法承诺这些性质时，类别须回退原路径。

有序索引包含资源粗过滤通过的 `CertifiedFit` 和 `Unknown`；被资源过滤排除或经证明不可行的域保留元数据，不作为可选项。索引需要每个域一条可更新记录，避免惰性堆删除使 1250 组后内存膨胀。用分数有序树定位最高分桶；桶内用可按下标删除的稠密数组、域到下标的映射及未知域集合。这样在 750 个域**同分且都已证明可行**时，随机选域是 `O(1)`，不会又线性遍历整个同分桶；只有桶内未知域才逐一试放。冷启动成本 `O(H)` 空间及 `O(H log H)` 建索引；后续查询无需物化完整梯度。

## 精确选择算法

1. **首次建类。** 原路径计算梯度与资源粗过滤；在每个实际访问的梯度上完整试放所有候选域，保存成功、失败与诊断，并计算每域当前基础分。仅当对应证明成立时，才将历史结果提升为 `CertifiedFit` 或 `CertifiedNoFit`；否则记为 `Unknown`。尚未访问的较高梯度保持惰性，之后首次需要时才走原路径建索引。首次胜出方案仍按原代码恢复。
2. **每组准入。** 比较类别签名与插件能力证书，重新检查当前 Job/Queue 的 `Allocatable`、预存 fit error 和 Gang 条件。它们是全局或本组状态，不能因为某个域的资源版本未变而跳过。
3. **脏域刷新。** 胜出 `RecoverOperations` 后收集实际改变的节点，经 `HyperNodeIndex.HyperNodesForNode` 去重得到全部受影响域，包括重叠域和祖先域。下一组查询前只对这些域重算资源粗过滤和基础分；原证明失效时置为 `Unknown`，能建立新证明时才置为 `CertifiedFit` 或 `CertifiedNoFit`。未变化域保留原版本判断。
4. **按梯度查最高分。** 在当前梯度，从有序索引最高分向下看。如果最高分及其并列域有 `Unknown`，必须逐一真试放并更新本组状态；若更高分 `Unknown` 未验证，不能选低分 `CertifiedFit`。把所有同分域验证完后，才在该分的完整可行集合中按原随机规则选一个。若该梯度没有可行域，进入原顺序中的下一梯度。
5. **本组胜出试放。** `CertifiedFit` 只省掉候选枚举；选中的域对当前 Pod 执行完整试放，`SaveOperations` / `RecoverOperations` / worksheet 处理保持原事务边界。若复验失败、当前状态与证书矛盾或插件返回异常，丢弃本组试算，并对**本组**执行原路径完整枚举；必要时使整个类别失效。
6. **无解与诊断。** 若索引认定当前组无解，或历史失败摘要不足以重现 `FitErrors` / rejection tracking，走原路径生成诊断，不把缓存结果直接报告为 Unschedulable。

证明很直接：每个域要么被充分证明不可行，要么分数准确且在候选索引中；任何可能高于或等于当前胜出分数的未知域都先被验证。因此提交前不存在被跳过的更高分可行域，同分集合也完整。本算法可能在极端碎片化情况下重新试放许多高分 `Unknown`，最坏仍为 `O(S × H × F)`。这是维持原选优语义的必要代价，第一阶段不承诺每组固定访问预算。

### NTA 分数不能直接缓存最终值

v1.16.0 的 NTA 先按 `(used + 本组请求) / allocatable` 算每域 binpack 基础分；**只有当前可行候选中的最高基础分并列时**，才对这些域调用 `scoreWithTaskNum`，再统一缩放。因此“上组最终得分”不一定是本组得分；`used` 增加还可能使域过量而基础分变成 0。

首版可把适用范围限定到所有 Task 的 `NodeName` 均为空、且完整 Gang 的新 SubJob：此时 `scoreWithTaskNum` 对所有域都是 0，NTA 最终分只是当前单域基础分乘相同权重；在试算与回滚完成后按脏域刷新即可。要覆盖部分已分配的 SubJob，必须另做与候选集合一致的并列补分器，不能沿用这个简化。若存在其他启用的 HyperNodeOrder 插件而没有同等分解能力，整组回退原路径。

索引评分必须与 `PrioritizeHyperNodes` 的浮点计算、权重、0 分处理和最高分集合一致；不能给分数加量化桶或容差来改变并列边界。同分候选集合验证完成后再随机选择，避免固定排序偏向某个域。

### 资源粗过滤的增量实现

`FilterGradientsByMinResource` 对每域遍历 `RealNodesSet`，分别累加 `Idle` 和 `FutureIdle()`，条件是 `minResource <= idle || minResource <= futureIdle`；没有节点时按原逻辑保守放行。首个实现把“是否通过”缓存在域记录中，胜出后只对脏域调用**现有** `hyperNodeSatisfiesMinResource` 重算。这已去掉每组全域扫描，且避免增量账本的浮点求和顺序、缺失节点和 FutureIdle 语义差异。

若 profile 显示脏域重算仍贵，再把同一阶段扩展为按变化节点维护每域 `Idle` / `FutureIdle` 聚合账本；并对照原函数做逐步差分验证。包含三层根域或大量重叠域时，脏域本身可能很大，账本可减少这部分成本。Pipeline/释放资源路径在证明账本与原语义一致前仍回退。

### 事务、版本与回退

试放中的 `Statement.Allocate` 和随后 `Discard` 只是临时状态，不能在事件回调中立即把索引当成已提交。域版本与脏标记只在胜出 `RecoverOperations` 成功后更新；失败恢复、外层 Job 试算回滚、共享插件状态发生无法跟踪的变化时直接丢弃类别缓存。节点到域的反向索引要覆盖所有包含关系，而非只更新最靠近的父域。

回退必须从本组进入缓存路径前的 worksheet、SubJob/Job 放置字段与 fit-error 基线开始，且只允许一次缓存到原路径的重试，防止回退环。原路径的 `SubJobReady`、Job Gang 就绪、队列准入、拒绝原因及外层 Job 根域试算仍是最终判定。

## 复杂度与规模预期

记 `S` 为同类 SubJob 数、`H` 为当前梯度域数、`F` 为一次完整域试放成本、`D` 为每组变化域数、`M` 为单个脏域平均节点数、`U` 为本组必须验证的高分未知域数。原路径试放接近 `O(S × H × F)`，另有每组全域过滤和评分。当前仅成功结果缓存虽可能降低完整试放，仍保留 `O(S × H)` 遍历。精确索引的常见路径目标为：

```text
冷启动：O(H × F + H log H)
后续每组：O(D × M + (D + 1) log H + (U + 1) × F + T)
```

`T` 是同分桶维护及随机选择成本；若桶内均已有证书，随机选择为 `O(1)`。缺少充分的可行或不可行证书时 `U` 可能很大。成本式不包括 Pod 绑定、外层 Job 候选根域遍历及其他 action；它也不是 60 秒的时间预测。对目标场景若首次只访问约 750 个一层域、后续每组主要只试放一个胜出域，完整试放可从旧路径约 54.75 万次降至约 2000 次量级；这是待埋点核验的理想估算，不能当作实测结果。

既有正式 v1.16.0 对照：2100 节点、500 SubJob、2000 Pod、16000 NPU 的端到端中位约 199.31 秒；拓扑反向索引优化后约 140.94 秒，Pod 创建完成到全部绑定中位约 102.26 秒。已有 `predicate_count` 约 276000 是实测值；`scoring_count` 不能直接解释为 HyperNode 评分次数。本方案尚无新的计时数据。数据见 `benchmark/results/hypernode/v1160-scheduler-index-summary.json`；正式版基线为 `41f27d567fb5bdaf2cab01e1caaf48f7e266eefb`，反向索引优化为 `aaf451f169a3b78d0d6a46145f92d1e8b87ed4d1`。

## 实施拆分与验收

| 步骤 | 改动落点 | 完成标准 |
| --- | --- | --- |
| 0. 可观测性 | `allocate` 路径和 NTA 评分 | 单独统计梯度构建次数、全域粗过滤节点访问、完整域试放、HyperNode 基础分计算、未知域复验、胜出域复验、回退、缓存适用比例；不要混用 NodeOrder 的 scoring 指标 |
| 1. 精确候选状态 | 扩展现有 `subjob_placement_cache.go` 与 `allocateForSubJob` | 首组记录每个实际访问域的 `CertifiedFit / CertifiedNoFit / Unknown`，其他域惰性建立；原路径差分无错选 |
| 2. 梯度与资源过滤 | NTA 稳定梯度适配、脏域刷新 | 命中类别后不再每组构建/过滤全域；重叠域、资源恰好耗尽、错误诊断等价 |
| 3. NTA 分数索引 | NTA 暴露单域基础分接口；每梯度可更新有序桶 | 不再每组调用全候选 `HyperNodeOrderMapFn`；最高分集合与原路径一致 |
| 4. 商用插件覆盖 | 对实际启用插件逐项签发能力与失效规则 | 商用配置下缓存适用率和回退率可观测，未知插件自动原路径 |
| 5. 压测与剖析 | 2100/6000 节点环境及 CPU profile | 以相同配置多次 A/B 计时；有确证数据后判断是否达到 60 秒 |

正确性测试要固定同一调度输入，对照原路径比较每组**首个有解梯度、全部可行域、最高分集合、最终资源账**，随机同分只比较集合和分布，不要求相同单次选中域。覆盖同构与近似同构、失败域后变可行的贪心反例、最高分并列、资源耗尽、碎片化、多个梯度、重叠域、外层 Job 候选回滚、队列/Gang、设备 Reserve 失败和未知插件回退。小规模差分和竞态检查通过后，再上大规模性能验证。

性能验收以**Pod 创建完成到全部绑定 < 60 秒**为目标，同时报告提交到全部绑定、P50/P95、scheduler CPU/峰值内存、完整试放次数及缓存适用/回退率。使用正式商用 scheduler 配置、真实设备插件或等价行为适配进行 A/B；2100 节点/16000 NPU 和 6000 节点/5000 Pod 各至少 3 次无 pprof 计时，再独立采 CPU profile。另在 2000、5000、10000 节点下保持 Job 规模固定，分离“候选域增加”和“Pod 总数增加”的影响。若完整试放大幅下降而仍未到 60 秒，按新的 CPU profile 决定后续专项，不预先承诺达标。

第二阶段才讨论 `maxVisitedDomains` / `maxSuccessfulDomains` 等有界搜索预算；它会改变当前梯度的最高分选择能力，需要单独的质量指标、回退策略和开关。
