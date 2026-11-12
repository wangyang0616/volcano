# KAI-Scheduler 多级拓扑亲和调度算法分析

本文基于 KAI-Scheduler 公开仓库的提交 [`eafd7fc1392b9ef91d5ab5a433345a648dae4780`](https://github.com/kai-scheduler/KAI-Scheduler/tree/eafd7fc1392b9ef91d5ab5a433345a648dae4780) 分析**实际调度代码**。公开用户文档用于确认 API 语义；设计文档中未落实或与代码不一致的描述不当作现行算法。这里的“稳定性”和“复杂度”是源码推导，没有万卡集群实测数据。

## 结论

KAI 的多级调度可以概括为：**先递归选出本轮要补齐的最小 Gang 形状，再在物理拓扑树上为每个逻辑组生成候选 Node 集；在候选域内顺序放置直接子组和 Pod；失败时回滚当前候选域，尝试下一个域。**它支持任意层级的 `parent` 组树，也能让每层指定不同的硬、软拓扑级别。它没有对同一个父域下已经成功的兄弟子组做组合回溯，也没有预计算“完整 EP／FSDP 组容量”的多级整数容量表。因此它是一个递归启发式放置器，不是任意异构组树的完整搜索算法。[递归分配入口](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/actions/common/allocate.go#L21-L155)。

## 一、输入被转换为两棵树

逻辑树由一个根 `SubGroupSet`、任意层中间 `SubGroupSet` 和叶子 `PodSet` 构成。根对应 PodGroup；`parent` 引用把中间组和叶子组连起来；Pod 只归属叶子 `PodSet`，由 `kai.scheduler/subgroup-name` 标识。`FromPodGroup` 先按名称建立组表，再按父引用连接。中间组的 `minSubGroup` 表示所需的**直接**子组数；未填写时默认要求所有直接子组。叶子的 `minMember` 表示所需 Pod 数。根和中间组可以同时拥有中间组与叶子组作为直接成员。[公开 API 文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/docs/topology/multilevel.md)、[建树代码](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/api/podgroup_info/subgroup_info/factory.go#L19-L145)、[组门槛代码](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/api/podgroup_info/subgroup_info/subgroupset.go#L105-L169)。

物理树由 `Topology` CRD 的有序 Node label 层级生成。每个 `DomainInfo` 记录当前域内的 Node、子域、资源向量与本轮估算的 Pod 容量。拓扑插件在会话开始时遍历 Node，将其加入各级物理域；缺少任何一级拓扑 label 的 Node 不进入该拓扑树。[物理树构建](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/topology_plugin.go#L44-L119)、[域结构](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/topology_structs.go#L28-L103)、[有效 Node 判定](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/common.go#L14-L77)。

逻辑树不要求与物理树同高，也不要求每个逻辑组都绑定独立的物理层。某个逻辑组没有拓扑约束时，它直接继承父组传入的 Node 集；有约束时，只能在传入集合的范围内进一步选域。这使得“FSDP 在 block，EP 在 rack”成为逐级缩小候选域的过程。[候选 Node 集插件入口](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/framework/session_plugins.go#L415-L438)。

## 二、先选本轮要调度哪些 Pod

`GetTasksToAllocate` 并非直接把所有 Pending Pod 交给放置器。它递归检查树的 Gang 门槛，选出本轮需要补齐的 Pod 集合：

1. 一个组首先要 `IsReadyForScheduling`：至少有 `minSubGroup` 个直接子组已经拥有足够可调度成员；叶子至少已观察到 `minMember` 个非 gated Pod。若未达到这个“成员已到齐”条件，当前模式下不进入放置。
2. 如果组的最小门槛尚未满足，计算还差多少个完整直接子组，按 `SubGroupOrderFn` 排序后，逐个收集对应子树需要的 Pod；已经满足门槛的子组不重复计入本轮核心需求。
3. 如果组的最小门槛已满足，进入弹性阶段；只选择优先级最高且还有待放 Pod 的一个直接子组。叶子低于 `minMember` 时一次收集缺口 Pod；达到后每轮只取一个额外 Pod。

这些行为来自[任务收集代码](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/api/podgroup_info/allocation_info.go#L69-L179)及[叶子任务数量代码](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/api/podgroup_info/allocation_info.go#L251-L290)。`subgrouporder` 的现行实现优先安排未达门槛的成员；两个都未达门槛时，它们在该插件中同序；已达门槛的成员按已分配数与门槛的比例排序，零门槛的弹性成员靠后。[现行排序代码](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/subgrouporder/subgroup_order.go)。较早的[层级 PodGroup 设计文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/docs/developer/designs/hierarchical-podgroup/README.md#L56-L60)在“未达门槛者优先还是靠后”上与现行代码相反，分析实际行为应以代码为准。

这个任务选择过程影响搜索完整性：`minSubGroup=2` 且有 3 个候选子组时，调度器先选定其中 2 个；若其中一个的拓扑放置失败，当前 `GetTasksToAllocate` 不会在同一次尝试中枚举另一个二元子集。对于全部子组都必须到齐的严格 Gang，选择子集问题不存在，但后续域选择仍可能漏解。[任务收集代码](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/api/podgroup_info/allocation_info.go#L101-L129)。

## 三、每个逻辑组如何筛选并排序物理域

拓扑插件注册了 `SubsetNodesFn` 和 `NodeOrderFn`。前者输入父组传下来的 Node 集，返回一组候选 Node 子集；多个注册插件顺序处理这些集合。对一个有拓扑约束的组，主要步骤如下。[插件注册](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/topology_plugin.go#L44-L56)、[插件链执行](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/framework/session_plugins.go#L415-L438)、[拓扑过滤主函数](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L34-L115)。

1. 从输入 Node 集找最近的共同物理域，并排除缺少拓扑 label 的 Node；这构成父组传下来的硬边界。
2. 清理本轮拓扑树的资源缓存，递归汇总空闲与正在释放的资源。如果任务被认为可用“代表 Pod”计数，则逐 Node 计算最多能容纳多少个最大需求 Pod，并向上汇总为 `AllocatablePods`；否则使用所有待放 Pod 的资源向量总和作域级粗过滤。
3. 根据 `requiredTopologyLevel` 和 `preferredTopologyLevel` 确定可尝试的层级。只有硬约束时在该硬层级选域；同时有软层级与更宽的硬层级时，可以先尝试较细的软域，放不下再扩大到硬层级。没有硬约束而有软层级时，可继续扩大到根域。
4. 对候选域做粗资源过滤：代表 Pod 路径检查 `AllocatablePods >= 待放 Pod 数`；向量路径检查需求与空闲量的最大资源比不超过 1。已有运行 Pod 且有硬约束时，优先将候选域限制在已有 Pod 所在的硬域子树。
5. 采用 bin-packing 顺序：代码计算各资源维度 `需求/空闲量` 的最大值，并把比值较高、能容纳任务的子域排在前面；同分按域 ID 排序。最终将域内 Node 与父组传入 Node 集取交，返回候选 Node 集。

对应代码见[资源容量估算](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L146-L269)、[候选域与已有 Pod 约束](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L271-L425)、[层级范围](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L427-L469)、[域排序](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L493-L593)。源码中 `sortTree` 的注释说按 `AllocatablePods` 排序，但实际比较的是资源需求／空闲量比值；这里按执行代码描述。

软约束在 Node 排序中还有一次体现：插件把 `preferredTopologyLevel` 域映射成 Node 分数，Pod 选 Node 时读取本组或最近祖先留下的分数。具体地，候选父域偏向“需求／空闲量”较高的可行域，以做域级 bin-packing；而同一父域内部，偏好层级的子域先按此比值降序排，**后面的子域拿到更高的 Node 分数**，节点评分再按高分优先，因此通常先填该父域内空闲较多的偏好子域。这是两层相反的排序方向，不能概括成所有层都按同一个 BestFit 规则。该分数并不替代硬约束；最终每个 Pod 仍经过 `PrePredicate`、`OrderedNodesByTask`、`FittingNode` 及 NUMA／GPU 等放置检查。[域排序](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L493-L593)、[Node 评分](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/node_scoring.go#L17-L95)、[按分数选 Node](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/framework/session.go#L665-L681)、[Pod 级放置](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/actions/common/allocate.go#L156-L271)。

## 四、递归试放与回滚的准确边界

现行控制流可以简化为：

~~~text
待放 Pod = 按组树门槛选本轮最小需求
试放组(组 g, 父 Node 集 N):
    候选域列表 = SubsetNodesFn(g, N, g 的待放 Pod)
    对每个候选域 D:
        cp = Statement.Checkpoint()
        按 SubGroupOrderFn 顺序遍历 g 的直接成员:
            若成员是叶子 PodSet：在 D 内逐 Pod 试放
            若成员是中间 SubGroupSet：递归调用试放组(成员, D)
            任一成员失败：停止本次候选
        如果所有成员成功：返回成功
        Statement.Rollback(cp)，试下一个 D
    返回失败
根组成功后：根据是否需要 Pipeline 转换操作，再 Commit
~~~

`allocateSubGroupSet` 和 `allocatePodSet` 都对**自己的每个候选域**建立检查点；Pod 级先按节点排序尝试，直到找到一个可放节点。这给出了两类回退：当前叶子域失败时换另一个叶子域；父域失败时回滚该父域下本轮所有放置，再换下一个父域。**没有的回退**是：第一个兄弟子组在域 A 放置成功，第二个兄弟组失败时，重新把第一个兄弟组改放到同一个父域下的域 B，然后重试第二个兄弟组。父域候选列表一旦只有一个，这类可行组合会漏掉。[递归循环与检查点](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/actions/common/allocate.go#L47-L155)、[Statement 回滚](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/framework/statement.go#L39-L64)。

例如一个 block 里有两个 rack，各能放一个 8 Pod EP。EP-A 可以去两个 rack，EP-B 只能去 rack-1。若排序使 EP-A 先试且 rack-1 排在前面，则 EP-A 占满 rack-1，EP-B 失败；真正的可行解是 EP-A 去 rack-2、EP-B 去 rack-1。这个例子是依据上述控制流构造的**漏解反例**，不是声称 KAI 公开测试中已出现这一故障。将“候选少的 EP 先放”可缓解该例，却不能让通用算法变成完备搜索。

每轮 `allocate` 为 Job 建一个 Statement；成功则提交，失败则 `Discard`。Statement 使会话内试放可以回滚，抢占／回收模拟也通过 `common.AllocateJob` 复用相同的组树放置入口。需要区分的是：会话内原子试放与 Kubernetes API 上逐 Pod 执行的最终绑定不是同一个原子事务；`Commit` 逐条处理操作，绑定阶段仍可能返回错误。[普通 allocate](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/actions/allocate/allocate.go#L46-L112)、[模拟入口](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/actions/common/action.go#L76-L125)、[Statement 提交](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/framework/statement.go#L582-L650)。

## 五、代入 10,240 GPU 的三级训练任务

假设每 Pod 8 GPU，物理树为 `zone → block → rack → node`，EP 需落在一个 rack，FSDP 需落在一个 block，整个训练任务需落在一个 zone。逻辑树可表达为：根 PodGroup `minSubGroup=10`；10 个 FSDP 中间组各 `minSubGroup=16`、硬拓扑级别 block；每个 FSDP 下 16 个 EP 叶子组各 `minMember=8`、硬拓扑级别 rack。根约束级别 zone；每个 worker Pod 用叶子 EP 名称标识归属。这里的域大小只是说明算法，不代表所有集群都有足够大的 zone、block 或 rack。[多级 API 示例](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/docs/topology/multilevel.md)。

如果 1,280 个 Pod 都已创建且尚未分配，根的最小门槛尚未满足，`GetTasksToAllocate` 会沿 10×16×8 树收集 1,280 个 Pod。放置器先为根筛 zone，再为每个 FSDP 筛 block，再为每个 EP 筛 rack，最后对每个 Pod 选 Node。一次成功路径至少涉及 171 个非叶组／叶组层面的拓扑筛选调用以及 1,280 次 Pod 放置；候选域失败会导致子树重试。这里的 171 是逻辑组实例数，不是 KAI 官方公布的调用成本或性能测量。[任务收集](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/api/podgroup_info/allocation_info.go#L92-L179)、[递归放置](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/actions/common/allocate.go#L47-L155)。

关键差别是 KAI 的 FSDP 域预过滤看的是“当前 128 个 Pod 的资源总量／代表 Pod 容量”，不是 `floor(完整 EP 容量之和 / 16)`。假设一个 block 总共空出 128 个 Pod 槽位，但其中只有 15 个 rack 各有 8 槽，另有两个 rack 各有 4 槽：汇总槽位正好为 128，父域粗过滤可以通过，但只能形成 15 个完整 EP；当第 16 个 EP 开始选 rack 时才会失败并回滚。因此 KAI 可以**验证**一棵具体放置树，但不会在父层先准确计算完整子组数量。[父域预过滤](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L63-L115)、[代表 Pod 估算](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L146-L269)。

## 六、效率、稳定性与可借鉴边界

| 观察 | 源码依据与推论 | 对 Volcano 的启示 |
| --- | --- | --- |
| 粗过滤先于 Pod Predicate | 域层用资源向量或代表 Pod 容量快速排除明显不可能的候选；最终由 Pod 级检查决定能否落位 | 借鉴“便宜的域过滤 → 精确 Pod 检查”的分层结构 |
| 每次组级拓扑尝试可能重扫物理树 | `treeAllocatableCleanup` 遍历所有域，之后重算当前子树资源、排序候选；成功路径若 171 个组都有拓扑约束，就会重复进行这类处理 | 万卡任务应维护按资源签名与拓扑代数失效的组容量缓存；重点测 171 组、1,280 Pod 的会话耗时 |
| 只在域层回退，不搜索兄弟组合 | 检查点在每个组的候选域循环外围；兄弟组是顺序调用，某兄弟成功后不保留其备选方案 | 一般异构任务需约束优先排序；若要提高可行解发现率，应把有限回溯作为明确有预算的可选路径 |
| 代表 Pod 容量是近似预过滤 | `useRepresentorPodsAccounting` 主要按 GPU／扩展资源的有无分型，CPU、内存可不同；`calcNodeAccommodation` 则使用各维最大请求向量 | 对异构 Pod 不可把代表 Pod 数当成无假阴性的证明；应单独测试资源互补的 Pod 组合 |
| 会话内试放可以恢复 | `Statement.Checkpoint/Rollback/Discard` 恢复失败候选，普通分配与部分模拟入口共享放置器 | Volcano 也应让普通分配、抢占模拟与 nomination 共用同一组树放置内核 |

其中“代表 Pod”风险可以用一个最小反例解释：同一 Node 空闲 9 CPU、9 单位内存；两个 Pod 分别需要 `(8 CPU, 1 内存)` 与 `(1 CPU, 8 内存)`。二者资源和正好可放在该 Node，但逐维最大请求是 `(8, 8)`，按它计算只能容纳 1 个“代表 Pod”。如果这两个 Pod 进入代表 Pod 路径，域级 `AllocatablePods` 可能把可行解提前过滤。此处是根据[分型条件](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L596-L629)与[容量计算](https://github.com/kai-scheduler/KAI-Scheduler/blob/eafd7fc1392b9ef91d5ab5a433345a648dae4780/pkg/scheduler/plugins/topology/job_filtering.go#L156-L269)推导的边界，尚未用上游测试复现。相反，分数 GPU 的估算可能高估容量；代码明确把最终精确校验留给绑定阶段。

对 Volcano 最可复用的是 KAI 的**接口分层和事务模式**：逻辑组递归、`SubsetNodes` 式候选域、父域对子域的限制、Pod 级精确检查、候选失败回滚。你的 10×16×8 严格同构任务还可以增加 KAI 当前没有的“自底向上完整 EP／FSDP 容量聚合”快速路径；异构任务沿 KAI 式递归启发式走，并为漏解情形设计受预算控制的补救搜索。不要把 KAI 的 bin-packing 顺序或资源总量预过滤误认为完整组容量算法。
