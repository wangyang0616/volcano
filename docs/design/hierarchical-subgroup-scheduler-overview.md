# 基于 `subGroupPolicy.parent` 的多级 HyperNode 调度概要设计

> 状态：概要设计，2026 年 11 月 11 日；本文描述**拟实现能力**，不是当前代码已有行为。PodGroup 层级 API 已确定为现有 `spec.subGroupPolicy[]` 增加可选 `parent`，并沿用现有 Pod 标签归组方式。子组间硬/软亲和、反亲和字段仍在设计中；其关系语义见[组间拓扑关系设计](hierarchical-group-topology-affinity.md)，完整字段契约见[PodGroup API 设计](podgroup-group-tree-api.md)，VCJob 用户入口见[`workloadTopology` API 与转换设计](vcjob-topology-members-api.md)。以下重点讨论调度器；VCJob 控制器生成稳定分组标签是前置条件。

## 目标、边界与当前基线

万卡示例：1,280 个各请求 8 卡的 worker Pod；8 Pod 构成 64 卡 EP；16 EP 构成 1,024 卡 FSDP；10 FSDP 构成 10,240 卡 PodGroup。逻辑树为 `PodGroup → FSDP → EP → Pod`；需要四级时可再插入 TP 或其他组，调度算法不写死层数。**逻辑树深度与 HyperNode 物理 tier 数没有一一对应要求**；两个逻辑层可约束同一物理 tier，但必须满足全部硬条件。

当前[归组代码](../../pkg/scheduler/api/job_info.go)只按策略列表找到第一个匹配项，`TaskToSubJob` 每个 Pod 只有一个 SubJob；`MinSubJobs` 按策略族全局计数。[allocate](../../pkg/scheduler/actions/allocate/allocate.go)按 `Job → SubJob → Pod` 两层试放；[gang](../../pkg/scheduler/plugins/gang/gang.go)只检查根和单层子组；[HyperNode 回调](../../pkg/scheduler/api/types.go)分为 Job 与 SubJob；[抢占试放](../../pkg/scheduler/actions/utils/simulate.go)也逐个 SubJob 处理。这些位置共同决定：**只给 CRD 增加 `parent`，调度语义不会自动变成多级**。

目标是让 PodGroup 根及每个 SubGroup 实例拥有独立的成员门槛、后代资源、候选物理域和兄弟关系；一个 Pod 只计入一个直属组，但其状态变化传播到全部祖先。旧的无 `parent` PodGroup 保持现有可观察约束语义，队列和资源消耗仍按 Pod/Job 计一次，不能因祖先链重复计费。**是否设置 `parent` 只决定输入如何归一化，不决定选择哪套调度算法。**

```mermaid
flowchart LR
  API[PodGroup 策略与 parent] --> C[兼容语义归一化]
  POD[Pod 标签与当前状态] --> C
  C --> I[统一 GroupTree]
  I --> G[统一 Gang 与资源下界]
  H[HyperNode 物理树] --> P[递归选域与 Pod 试放]
  G --> P
  P --> T[Statement 提交或回滚]
  T --> R[状态重建与抢占复用]
```

## 核心数据契约

`parent` 指向父**策略定义名**，不是某个实际 FSDP 编号。策略编译时检查名称唯一、引用存在、无环、最多一个父定义，并把 `matchLabelKeys` 规范为从根到叶的严格有序前缀。例如 FSDP 键为 `[fsdp-id]`，EP 键为 `[fsdp-id, ep-id]`。selector 可以不同，但匹配子策略的 Pod 必须同时匹配其全部祖先 selector；若要支持任意复杂 selector，按 Pod 实际匹配结果验证，不能假定静态包含关系。带 `parent` 的链上，每层至少增加一个实例键；旧无 `parent` 配置保留原匹配语义。

建议在 `JobInfo` 旁增加会话内的规范组模型，名称暂定如下；它是内部设计，不要求用户创建新的 CRD：

```text
GroupTree {
  Root: GroupID
  Policies: PolicyName -> CompiledPolicy {Parent, Children, Selector, KeyPrefix, MinPods, MinChildren, Topology, Relations}
  Groups: GroupID -> GroupInfo {Policy, ParentID, ChildIDs, DirectTaskIDs, Counters, ResourceLowerBound, Placement}
  TaskToLeaf: TaskID -> GroupID
}
Placement {ChosenDomain, ObservedLCA, OccupiedDomainsByTier, TopologyGeneration}
```

根 `GroupInfo` 即 PodGroup；`MinPods` 来自根 `minMember` 或策略的 `subGroupSize`，`MinChildren` 是相应**直接子策略**的 `minSubGroups`。`DirectTaskIDs` 只保存在 Pod 实际直属的组，祖先维护聚合计数与资源摘要，避免同一 Pod 在每一层都保存一份完整对象。实例 ID 使用 `(PodGroup UID, 策略名, 按键名与值进行长度编码的完整前缀)`，按键名/值的边界编码以免不同组合碰撞；不能沿用当前 `getSubJobID` 中把值用 `-` 拼接、长值用 32 位哈希的做法。Pod 标签在重建、重试和控制器重启后必须稳定。

**统一输入契约**：不含 `parent` 的 PodGroup 先用旧策略列表按首匹配确定每个 Pod 的归属，再构造 `PodGroup 根 → 各策略实例或默认组 → Pod` 的一层组树。每个策略族的旧 `minSubGroups` 放到根的该策略孩子配额，实例的旧 `subGroupSize`、网络拓扑与默认组规则保持原值；没有任何策略时仍保留当前默认组的 Gang/拓扑语义。含 `parent` 的 PodGroup 按唯一最深匹配策略和完整祖先链构造多层树，`minSubGroups` 在每个直接父实例内计数。**两类输入都产出相同的 `GroupTree` 类型**，后续 Gang、候选域、关系约束、选域、Pod 试放、回滚、抢占与状态恢复不再判断 `HasParent`。首匹配只是旧输入的成员分类规则，不是第二套放置器。

```text
tree = NormalizePodGroupAndPods(podGroup, pods)  // 只在归组阶段处理旧首匹配与新祖先链
plan = PlaceTree(tree, hyperNodes, resourceView, purpose)
if ValidateGangAndHardConstraints(tree, plan) {
    Commit(plan.Statement)
} else {
    Rollback(plan.Statement)
}
```

在内部模型中，`parent` 不作为放置器开关：放置器只看组的父子边、直接成员、门槛及约束。`PodGroup → EP` 与 `PodGroup → FSDP → EP` 的区别只是树深度，深度为一时同一递归自然执行一层。旧 `SubJobInfo` 等兼容视图只能由 `GroupTree` 投影，不能与组树各自维护可变状态。

实例树从观察到的 Pod 生成：对于含 `parent` 的输入，编译 selector 后扫描 Pod，确定唯一最深匹配策略，沿 `parent` 补齐祖先实例；匹配两条互不为祖先的策略、命中子策略却缺少祖先键、或子 Pod 不匹配祖先 selector，均视为归组错误并报告到 PodGroup 条件/事件，不能静默采用列表中的第一条。未命中任何策略的 Pod 可以作为根的直接成员，例如 launcher；旧无 `parent` 输入则按现有默认组语义归一化。对于 VCJob 声明必须处在 EP/FSDP 的 worker，控制器和准入要保证其标签齐全，不能借默认成员掩盖错误。根与非叶子组也可有直接 Pod，且同一个 Pod 只归属一个直接组。

`subGroupSize` 表示本实例至少有多少个满足对应状态的**后代 Pod**，`minSubGroups` 表示每个实际父实例下至少有多少个相应策略的**完整直接子实例**。根 `minMember` 仍是根的 Pod 门槛。举例：根 `minMember=1280`，FSDP `subGroupSize=128,minSubGroups=10`，EP `parent=fsdp,subGroupSize=8,minSubGroups=16`；此时必须分别满足根 Pod 数、根下完整 FSDP 数、每个被选 FSDP 下完整 EP 数。`minSubGroups` 是最低门槛，不代表声明了确切的总实例数；未出现的实例不能凭空作为就绪组，也不能提前精确推算其 Pod 资源。

组完整性从叶子向根计算：`Complete(g) = 满足本组 MinPods ∧ 每类直接孩子满足 MinChildren ∧ 已选孩子自身 Complete`。对可选的额外子组，不能因为一个未被选中的不完整实例就使整个 Job 失败；对已运行或本轮选中参与 Gang 的组则必须检查其完整性。根的现有 Task 角色门槛仍与组树门槛取交集。`Ready` 与 `Pipelined` 使用同一树形判定，只是 Pod 状态集合不同；成功完成或正在释放的 Pod 按现有状态语义处理，不能在多级路径上另造一套口径。

## 递归放置与物理拓扑约束

调度器先在会话中编译策略树、从实际 Pod 构建实例树，并从已运行/已绑定 Pod 的 `NodeName` 重建各组的实际占用；随后从叶子向根汇总待放 Pod 资源下界和每层硬反亲和所需的最少不同物理域。下界仅用于**安全剪枝**：资源可用量看似足够不等于 Predicate/GPU 碎片可放置成功；Pod 未创建时不能猜测其资源请求。

放置器以根候选 HyperNode 为起点，在当前父域内对**直接子实例**递归选域，并在叶子或有直接 Pod 的组内执行原有 Pod Predicate、打分及 `Statement.Allocate/Pipeline`。每次尝试均需同时满足：

1. 当前组硬 `networkTopology` 的聚合边界包含**全部后代 Pod**；候选子域位于父组当前选定域内，且兼容已运行 Pod 推导出的允许范围。软 `networkTopology` 只参与排序，不越过祖先硬约束。
2. 每个父实例的直接孩子满足其自身硬约束和该父实例的兄弟组硬亲和/反亲和；根级既有 PodGroup 间反亲和继续生效。反亲和比较指定 tier 的**真实占用域集合**，而非仅比较两个组的 LCA；组可跨多个比较域时尤其如此。
3. 经过试放后，已选实例满足树形 Gang、根 Pod 数和 Task 角色门槛。优先选候选域少、资源需求大或硬关系紧的实例；软关系只为完整的硬可行方案打分。

```text
Place(g, parentDomain, trial):
  allowed = 祖先已选域 ∩ 本组硬拓扑可行域 ∩ 已运行 Pod 的允许范围
  对 allowed 中按硬可行性及软评分排序的候选域 d:
    checkpoint = trial.Savepoint()
    在 d 内试放 g 的直接 Pod
    按约束优先顺序递归试放所需的直接子实例
    若所有硬关系与 GroupComplete(g) 成立，保留候选方案
    否则 trial.Rollback(checkpoint)
  返回预算内得分最高的已验证可行方案，或明确的不可行原因
```

对“每个孩子只占一个对比 tier 域”的同构硬分散场景，可先建立 `孩子实例 → 可承载完整孩子的物理域` 二分图，做匹配剪枝；**匹配不是最终放置证明**，结果还须执行全部 Pod Predicate 和事务试放。一般异构、跨多个比较域或资源碎片场景需有界回溯。搜索预算耗尽应明确报告 `SearchBudgetExceeded` 并保持 Pending，不能把未验证的方案提交，也不能将预算耗尽缓存为永久无解。若无可行方案，保留按组路径与物理 tier 定位的拒绝原因。

有已运行 Pod 时，`ObservedLCA` 只表示实际放置范围；允许继续放置的最大域仍要按该组硬拓扑上限与父域求交。组若已违反新硬约束或物理拓扑发生变化，停止新增绑定并报告冲突，不通过本功能自动迁移或驱逐运行 Pod。物理 HyperNode 树可不变，但其索引应提供组级 `OccupiedHyperNodes(group,tier)` 与选域包含关系；跨 PodGroup 插件现有[实际占用域索引](../../pkg/scheduler/api/hyper_node_index.go)的算法可复用。

## 事务、一致性与调度入口

现有 `Statement` 已能对 Pod 的 Allocate、Pipeline、Evict 操作回滚，但[allocate 的 Recorder](../../pkg/scheduler/actions/allocate/recorder.go)只快照 Job/SubJob 两级域。新增树路径需要一个试放上下文：保存组域选择、祖先 LCA、每个比较 tier 的占用计数、已选孩子与软分数，并支持嵌套 savepoint。`Statement` 继续作为 Pod/节点资源的事实来源；组元数据用同一试放上下文随 `Statement` 一起撤销或从当前事务的实际 Pod 节点重算。**不得先回滚 Pod，保留未回滚的祖先域/兄弟占用缓存**。最终方案通过现有 `SaveOperations/RecoverOperations` 恢复后，重建并复验组树硬约束，再 Commit；每个搜索分支的候选状态隔离。

普通 allocate、gangpreempt、gangreclaim 应调用同一个 `PlaceTree` 内核，区别仅在候选域、资源视图和 `PurposeAllocate/PurposeEvict`。当前[预选试放](../../pkg/scheduler/actions/utils/simulate.go)逐 SubJob 放置并返回 `map[SubJobID]HyperNode`，需改为记录选中组路径与 Pod 节点的计划。预选命中时须复验完整祖先链、兄弟关系、现有 PodGroup 间关系与 Pod Predicate；任何变化都使预选失效并重新搜索。普通抢占/回收、backfill、BestEffort 等未调用树形放置器的入口也要审计：带硬组关系的 Pod 不得通过绕开这些检查的路径绑定。

[抢占受害者打包](../../pkg/scheduler/actions/utils/bundle.go)目前只计算根/Task/单层 SubJob 的余量，需改为沿受害 Pod 的祖先链递减就绪数：一次驱逐可能同时打破 EP、FSDP、根的门槛。只要一条祖先路径会从完整变为不完整，除非选择整组驱逐并重新验证目标 Job 的可运行性，否则不能把该 Pod 归为安全受害者。队列公平、配额、Pod 的资源请求仍只计一次。

[Session 状态重建](../../pkg/scheduler/framework/session.go)现在针对 Job/SubJob 更新 `AllocatedHyperNode`；[SchedulerCache 写回](../../pkg/scheduler/cache/cache.go)也仅处理这两级。建议首版把组实例树作为 PodGroup 策略和 Pod 标签、NodeName 的**派生状态**，在会话启动和相关 Pod/拓扑变化时重建；若确需跨会话保存选域或 nomination，按稳定 GroupID、拓扑 generation 和 PodGroup generation 记录，并在读入时复验。缓存失配或节点未映射时沿现有做法关闭扩大候选域的路径，不能用过期的祖先域继续绑定。

## 代码改动范围

| 模块 | 主要改动 | 量级 |
| --- | --- | --- |
| [PodGroup API 与生成代码](../../staging/src/volcano.sh/apis/pkg/apis/scheduling/v1beta1/types.go)、[准入](../../pkg/webhooks/admission/podgroups/validate/validate_podgroup.go) | 增加 `parent` 和组关系字段；验证名称、环、键前缀、深度、关系作用域；更新内部/版本化类型、deepcopy、conversion、CRD | 中 |
| [JobInfo / SubJobInfo](../../pkg/scheduler/api/job_info.go) | 编译策略树、实例化组、`TaskToLeaf`/祖先索引、增删 Pod 与 Clone、层级就绪和稳定 ID；保留旧平铺适配 | 大 |
| [framework](../../pkg/scheduler/framework/session_plugins.go) 与 [HyperNodeIndex](../../pkg/scheduler/api/hyper_node_index.go) | 组级候选域/评分回调，层级域交集，组占用域查询，增量与回滚可见性 | 大 |
| [allocate](../../pkg/scheduler/actions/allocate/allocate.go) 与 [Recorder](../../pkg/scheduler/actions/allocate/recorder.go) | 树形 worksheet、递归试放、资源下界、匹配剪枝、有界回溯、事务快照及诊断 | 很大 |
| [network-topology-aware](../../pkg/scheduler/plugins/network-topology-aware/network_topology_aware.go)、[group-topology-affinity](../../pkg/scheduler/plugins/group-topology-affinity/group_topology_affinity.go) | 从 Job/SubJob 回调扩展到任意组层级；同父兄弟硬过滤与软评分，沿用 PodGroup 间反亲和 | 大 |
| [gang](../../pkg/scheduler/plugins/gang/gang.go)、[预选试放](../../pkg/scheduler/actions/utils/simulate.go)、[受害者打包](../../pkg/scheduler/actions/utils/bundle.go) | 递归就绪/Pipeline/驱逐保护；普通分配与抢占复用同一放置器 | 大 |
| [cache](../../pkg/scheduler/cache/cache.go)、[不可调度诊断](../../pkg/scheduler/unschedulable/hint.go) | 组树重建、拓扑 generation 失效、按组路径报告失败；避免永久缓存搜索预算超限 | 中 |
| [VCJob 控制器](../../pkg/controllers/job/job_controller_actions.go) | 从新 `spec.workloadTopology[]` 的 `members` 生成每层稳定标签及带 `parent` 的 PodGroup 策略；旧 partition 转换不变 | 中，属调度器前置 |

实施时先增加规范 `GroupTree`，并在切换调度入口时让**所有** Job 都通过它：无 `parent` 是一层树，有 `parent` 是多层树；普通 allocate、预选、抢占、回收共用同一个 `PlaceTree`、树形 Gang、拓扑/关系求值器和事务上下文。现有 `SubJobInfo`、`TaskToSubJob` 可暂作对旧插件接口的只读兼容投影，组树是唯一可变的分组事实来源；插件若不能表达祖先硬约束，应明确拒绝新层级配置，不能回退到旧平铺放置器。深度为一且没有兄弟关系时，可在**同一内核**内跳过空的祖先循环、关系计算和回溯分支；优化必须保持同一可行性判定、Gang 与回滚语义，不能再维护 `allocateForSubJob` 与 `PlaceTree` 两套生产放置路径。

## 性能预估与验收口径

当前没有同一万卡拓扑上“平铺 EP 调度器”和“实现后的 `parent` 组树调度器”的 A/B 实测，不能把组数量增加比例直接当作调度耗时增加比例。[已有历史性能分析](hypernode-subjob-placement-result-cache.md)在另一组 2,100 节点、500 SubJob、2,000 Pod 负载中记录了约 69,000 次候选域试放（推算）和 276,000 次 Predicate（实测）；它说明**重复试放可能主导耗时**，但不是本方案的性能基线，不能据此外推具体百分比。

把总时延拆成 `T = T_归组与状态 + T_候选域生成/筛选 + T_Pod试放与Predicate + T_回溯/回滚 + T_提交`。本例旧平铺结构有 160 个 EP 实例；新结构有 10 个 FSDP 加 160 个 EP，即 170 个 SubGroup 实例，组元数据规模约增加 `10/160 = 6.25%`。Pod 从一层 SubGroup 归属变为两层，单次状态变化的**组计数更新**大致从一次变两次；这不是整个调度耗时翻倍。用直接成员集合和祖先增量计数，内存可保持 `O(P + G)`，归组/状态成本约为 `O(P×D)` 与 `O(D)`，其中 `P` 是 Pod 数、`G` 是实例数、`D` 是组深度。

决定性能正负的不是上述静态开销，而是候选域试放。设一层 EP 配置每个 EP 平均完整试放 `C_flat` 个物理域，多层配置在已选 FSDP 父域内每个 EP 平均试放 `C_local` 个域，并额外为 10 个 FSDP 各筛选 `C_parent` 个父域；在**同一个内核**中，这两种输入形状的粗略工作量分别为 `160×C_flat×F` 与 `160×C_local×F + 10×C_parent×F_parent + B`，`F` 是 EP 的完整 Pod 试放成本，`F_parent` 是父域筛选成本，`B` 是回溯与重复试放成本。若父域筛选只做容量/关系下界且 `C_local` 显著小于 `C_flat`，多层配置可能更快；若每个父域都重新完整试放其 16 个 EP，或硬反亲和导致大量失败回溯，就可能慢数倍乃至超过 10 倍。理论最坏搜索是组合性的，不能承诺一个固定百分比；必须限制每 Job 每轮的候选数、回溯数和时间预算，并让后续轮次改变搜索起点，避免永久重复同一批失败候选。

用一个**仅说明候选规模、不是实测耗时**的例子：如果旧路径每个 EP 都面对 160 个 EP 域，新路径先确定 10 个 FSDP 域、每个 EP 只面对其父域下的 16 个域，则 EP 候选检查上界从 `160×160=25,600` 降到 `160×16=2,560`，另有父域筛选。真实数量会因已占用、资源预过滤、梯度顺序与回溯而变；不能据此声称总时延提升 10 倍。相反，当 10 个 FSDP 硬分散且某些父域只在最后一个 EP 试放时失败，朴素 DFS 可能反复做整组 Predicate，性能明显劣化。先做父域容量界、孩子到域的匹配和最少可选域优先排序，才能控制这种情况。

| 对比场景 | 可以预期的变化 | 建议的验收目标，**不是已测结果** |
| --- | --- | --- |
| 不带 `parent` 的既有 PodGroup | 经旧语义归一化后进入统一内核的一层树；可在同一遍历中跳过无效祖先和兄弟关系计算，仍有组树构建与调用开销 | 同配置 allocate p95 回归不超过 5% |
| 新组树，资源充足，无兄弟硬关系 | 多一层状态与父域筛选；EP 候选空间可能缩小 | 在相同 Pod/物理拓扑下，以平铺 EP 基线为参照，调度时延 p95 不超过 1.2 倍 |
| 新组树，资源充足，兄弟硬反亲和 | 增加完整约束检查，但匹配/剪枝可避免盲目回溯；平铺配置本身不具备等价语义 | 先以不超过 2 倍平铺基线为研发预算，并单列匹配、Predicate 和回溯耗时；上线阈值须由实测决定 |
| 资源碎片或约束无解 | 回溯可能支配总时间；与旧平铺问题不等价 | 不承诺倍数；用搜索预算限定单轮时延，并报告预算耗尽与已证明无解两种不同结果 |

A/B 基准应固定 Pod 模板、节点/HyperNode 结构、插件、队列负载和资源碎片布局，比较：旧平铺 EP、`parent` 但无兄弟关系、`parent` 加软关系、`parent` 加硬关系四组；分别测资源充足、接近满载、硬无解、部分已有 Pod 四类状态。至少记录 `OpenSession`、归组、候选生成、Predicate、回溯/回滚和 Commit 分段耗时，以及候选域数、完整试放次数、内存峰值、每轮 p50/p95/p99、Pod 创建完成至全部绑定时间。硬反亲和版本与旧平铺版本只可比较**成本差异**，不可声称两者提供了相同的调度保证。

## 交付顺序与验收

1. **组模型与兼容层**：实现两种归组规范化、稳定实例 ID、增删/Clone 和树形 Gang；旧首匹配、默认组、`minSubGroups`、Ready/Pipelined 及硬拓扑结果须有对照测试。用假 HyperNode 树验证一层、3/4/更深层的实例归属和每父实例 `minSubGroups`。
2. **统一可行性内核**：完成组级 HyperNode 候选、实际占用域、递归试放、savepoint/回滚和硬关系检查；同一内核同时接管无 `parent` 与有 `parent` Job，覆盖全员及部分 Gang，并供普通 allocate 与模拟试放复用。切换入口时对旧对象做差分验证，不能把旧放置器留作生产分支。
3. **完整调度闭环**：接入抢占/回收、预选兑现、backfill 审计、状态恢复与软评分；最后增加匹配剪枝、搜索预算和压测保护。对用户开放 `parent` 前，必须完成此阶段的硬约束闭环。

关键验收反例：10 个 FSDP 只存在 9 个可行且互斥的父域时保持 Pending；一个 FSDP 中只有 15 个可用 EP 域时硬分散失败、软分散可共享；两个 FSDP 下相同 `ep-id` 不串组；已运行 Pod 将 FSDP 锁在一个父域，新 EP 不可跨出；试放后失败、抢占后失败、拓扑变化和调度器重启均不留下伪占用或放宽硬约束；旧无 `parent` PodGroup 的首匹配和 Gang 语义不变。性能验收使用至少 1,280 Pod、160 EP、10 FSDP 的完整案例，记录组树构建时间、候选域数、Predicate 次数、回溯次数、每轮时延和内存；深度及实例数上限按压测结果确定，API 不写死 3/4 层。
