# VCJob 多级训练拓扑：需求、现状与设计方案

> 状态：设计草案，2026 年 11 月 11 日；**本文提出的 `spec.workloadTopology[]`、`PodGroup.spec.subGroupPolicy[].parent` 和多级放置算法均尚未在当前仓库实现**。PodGroup 的层级字段方案已确定为在现有 `subGroupPolicy` 上增加可选 `parent`；组间关系字段仍待单独评审。现有 `partitionPolicy` 保持兼容。

本文是主设计文档。完整的八组 VCJob／PodGroup YAML 放在[场景示例附录](vcjob-topology-members-examples.md)，调度数据结构和搜索过程见[调度器概要设计](hierarchical-subgroup-scheduler-overview.md)，API 字段细节见[PodGroup 层级设计](podgroup-group-tree-api.md)。[技术图集](vcjob-workload-topology-technical-diagrams.md)和[kube-scheduler／KAI-Scheduler 成套 YAML 对比](workload-topology-kube-kai-comparison.md)供评审时展开阅读。本文的“现有”均以本仓库代码为准；友商状态以文内官方资料在上述日期的公开内容为准。

## 1. 业务背景与诉求

大规模训练的通信和故障边界并不只有“整个任务”与“单个 Pod”两层。以本设计统一使用的预训练算例为例：一个 worker Pod 占用一台 8 卡节点；8 个 Pod 组成一个 64 卡 EP；16 个 EP 组成一个 1,024 卡 FSDP；10 个 FSDP 组成 10,240 卡训练任务。由此产生 **1,280 个 Pod、160 个 EP 实例、10 个 FSDP 实例**。EP 内通信希望限制在机框，FSDP 内通信希望限制在超节点，整个任务落在一个参数面；物理层级从小到大是**节点 → 机框 → 超节点 → 参数面**。这只是一个映射实例，逻辑层级数不必与物理 tier 数相等。

训练框架和控制器还会引入混合角色：一个重复单元里可能同时有 worker、helper、rollout 或 policy；PS、chief、reward 服务可能直接属于任务根，不随 EP 复制。部分弹性训练可允许 10 个 FSDP 中先启动 8 个，但被选中的 FSDP 和 EP 仍须分别达到自己的完整门槛。后续可能在 EP 下继续插入 TP 或其他并行维度，因此 API 不能把层级写死为两级或三级。

这里有四类不同要求，不能用一个“尽量靠近”覆盖：

| 要求 | 本例中的含义 | 判定单位 |
| --- | --- | --- |
| 实例身份 | `fsdp-3/ep-7` 与 `fsdp-4/ep-7` 是不同通信组 | 从根到叶的稳定路径 |
| 逐层 Gang | 根、每个 FSDP、每个 EP 分别满足启动门槛 | Pod 数与完整直接子实例数 |
| 组内拓扑亲和 | EP 在机框内、FSDP 在超节点内、训练根在参数面内 | 当前实例的全部后代 Pod |
| 组间拓扑关系 | 同父 EP 可在指定 tier 软／硬分散；不同 Job 可在参数面反亲和 | 同一父实例的兄弟组，或不同 PodGroup |

![多级训练拓扑的对象映射与放置过程](images/workload-topology/13-principle-summary.svg)

## 2. Volcano 当前有什么能力

| 层面 | 当前已经提供的能力 | 代码或文档依据 |
| --- | --- | --- |
| VCJob | `tasks[]` 定义多个 Pod 模板及各自总 `replicas`；根 `minAvailable` 和 Task `minAvailable` 给出 Gang 门槛；根 `networkTopology` 约束整个任务 | [JobSpec 与 TaskSpec](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go) |
| Task 分段 | `tasks[].partitionPolicy` 以 `totalPartitions × partitionSize = replicas` 对**单个 Task**等大分段，可给每段设置 `networkTopology` 和 `minPartitions`；控制器按 Pod 索引生成 partition 标签 | [API](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go)、[标签生成](../../pkg/controllers/job/job_controller_util.go) |
| PodGroup | 根有 `minMember`、`networkTopology`；`subGroupPolicy[]` 通过 selector 与 `matchLabelKeys` 动态形成一层 SubGroup 实例，并提供 `subGroupSize`、`minSubGroups` 和每组网络约束 | [PodGroup API](../../staging/src/volcano.sh/apis/pkg/apis/scheduling/v1beta1/types.go) |
| 组间关系 | `topologyAffinity.podGroupAntiAffinity` 已支持 PodGroup 之间的硬／软反亲和；VCJob 当前没有对应的用户字段或自动透传 | [PodGroup API](../../staging/src/volcano.sh/apis/pkg/apis/scheduling/v1beta1/types.go)、[Job 控制器](../../pkg/controllers/job/job_controller_actions.go) |
| 物理拓扑与调度 | HyperNode 描述多层物理树，网络拓扑插件能为 Job／一层 SubJob 选域和评分；allocate、gang、抢占试放围绕 Job→SubJob→Pod 工作 | [HyperNode API](../../staging/src/volcano.sh/apis/pkg/apis/topology/v1alpha1/hypernode_types.go)、[网络拓扑插件](../../pkg/scheduler/plugins/network-topology-aware/network_topology_aware.go)、[调度器现状分析](hierarchical-subgroup-scheduler-overview.md) |

因此，当前**物理网络树已经能表示多层**，VCJob 的 Task 模板也能表示多角色；缺的是把一个训练任务里的 **FSDP／EP／Pod 实例树**作为一等调度对象，逐层约束其 Gang 和物理域。`partitionPolicy` 是重要的单层能力和兼容输入，不应被描述成完全没有分组能力。[Volcano 官方网络拓扑调度指南](https://volcano.sh/docs/userguide/user_guide_how_to_use_network_topology_aware_scheduling/)也以 Job 和 partition 说明现有用户入口。

## 3. 哪些点尚不满足

| 需求 | 当前阻碍 | 不解决的结果 |
| --- | --- | --- |
| FSDP→EP→Pod 及 4 级以上 | `partitionPolicy` 只分一个 Task；`subGroupPolicy` 无父边，调度器只记录一个直接 SubJob | 不能独立约束每个 FSDP 下的 EP，也容易跨 FSDP 混并同名 EP |
| 每父实例的数量与 Gang | 现有 `minPartitions`／`minSubGroups` 作用于平铺策略族，缺少“每个 FSDP 至少 16 个完整 EP”的作用域 | 根 Pod 数达标并不等于每个选中 FSDP 完整 |
| 一个训练单元含多个 Task 模板 | 旧 partition 绑定一个 Task；仅在 Task 上挂分段无法让 worker 与 helper 同属一个 EP | 混合角色不能共享组内网络边界和局部门槛 |
| 同父组间软／硬反亲和 | 现有反亲和是不同 PodGroup 之间的规则；组内 `networkTopology` 只表达聚集 | 不能直接声明同一 FSDP 的 EP 在指定 tier 分散 |
| 正确且可回滚的多级选域 | 当前 Job／SubJob 回调、Gang、试放缓存和抢占按一层组织 | 只加 `parent` 字段会出现 API 能提交、调度仍按平铺运行的错误状态 |
| 平滑演进 | 旧 `partitionPolicy` 的默认化、Pod 标签和生命周期已经在使用 | 原地改写语义会影响已运行任务与既有配置 |

## 4. 我们要建设的能力与边界

1. **用户层表达训练结构。**VCJob 仅新增 `spec.workloadTopology[]`：平铺声明可重复实例化的逻辑单元定义，`members` 以 `type: unit/task`、`name` 和每父实例的 `replicas` 连接单元或现有 Task 模板。三层、四层及更深层使用同一结构；不把 PodGroup／SubGroup 术语暴露给训练用户。
2. **逐层 Gang 与组内拓扑。**单元 `gang.minAvailable` 统计其后代 Pod 门槛；成员 `minAvailable` 统计完整直接成员实例；单元 `networkTopology` 限制该实例及其后代。允许部分 Gang，但不能用根级 Pod 门槛代替局部完整性。
3. **调度侧单一组树。**PodGroup 现有 `subGroupPolicy[]` 仅增加 `parent`；控制器生成稳定实例标签。无 `parent` 的旧对象归一化为一层树，有 `parent` 的新对象归一化为多层树，后续使用同一套 Gang、选域、试放、回滚和抢占算法。
4. **关系能力分层处理。**保留已实现的 PodGroup 间反亲和；同父子组间的软／硬亲和、反亲和按独立的[PodGroup 关系设计](hierarchical-group-topology-affinity.md)推进。当前 VCJob 版本只声明组内网络亲和，不增加子组间关系字段。
5. **兼容现有入口。**旧 `partitionPolicy`、Task 副本和 PodGroup 规则继续可用；输入阶段区分新旧声明，调度阶段不维护两套放置器。存量 Job 不改写 Pod 身份或拓扑约束。

首版不承诺动态改写运行中训练树、不自动调整训练框架 world size，也不在 VCJob 中提供兄弟组关系；这些需要单独的身份、弹性和关系语义设计。调度性能以同一负载实测为准，不把 API 条目数减少直接当作吞吐提升。

## 5. 友商目前怎么考虑

比较时要分开看**用户工作负载 API、调度组模型、物理拓扑与队列准入**，它们不是同一层产品能力。下表按 2026 年 11 月 11 日的官方公开资料整理；将通用拓扑标签替换为本例机框／超节点／参数面的 YAML，见[竞品详细对比与图](workload-topology-kube-kai-comparison.md)和[Koordinator／Kueue 对照](podgroup-parent-competitor-comparison.md)。

| 系统 | 逻辑训练组如何表达 | 物理放置与 Gang | 对本设计的启示 |
| --- | --- | --- | --- |
| kube-scheduler v1.37 | `Workload` 保存递归模板；控制器创建根／中间 `CompositePodGroup` 与叶 `PodGroup` 实例，Pod 指向叶组 | CPG 按直接子组计 Gang，PG 按 Pod 计；父组拓扑域限制子组。核心 Workload／PG 为 Beta，CPG 与多级 TAS 为 Alpha，均默认关闭 | 模板与运行时实例分离清楚；但业务控制器仍需负责副本展开和对象生成，万卡例会形成 171 个组对象。[官方说明](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)、[KEP-6012](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md) |
| KAI-Scheduler | 一个 PodGroup 中显式列出带 `parent` 的 `subGroups[]`，Pod 只加入叶组；另有部分工作负载的固定大小自动分段入口 | 根／中间组按直接子组数、叶组按 Pod 数计 Gang；Topology CRD 指定层级及 required／preferred 聚集 | 多级组与拓扑直接关联；显式实例直观，但本例约 170 条子组实例需控制器生成。[多级文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)、[分段文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md) |
| Koordinator | 平铺 PodGroup／GangGroup，加网络拓扑策略和拓扑索引 | `MustGather`／`PreferGather` 与按域 Pod 数倍数聚集；官方示例未提供具名 EP→FSDP 实例树 | “某域放 8 个 Pod”不等于“这 8 个 Pod 是指定 EP”；身份与聚集需要同时建模。[官方文档](https://koordinator.sh/docs/user-manuals/network-topology-aware-scheduling) |
| Kueue | Workload／PodSet 加多层等大小 slice；主要负责队列准入、配额和拓扑容量匹配 | 多层 slice 可按外层 128、内层 8 放置；截至当前官方文档，多层 TAS slice 为 Beta，最多 3 层；slice 不提供每个命名组的独立 Gang | 同构等大切片可以很紧凑，但不能取代混合角色、稳定组身份和逐层 Gang。[官方文档](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/) |

从公开演进看，Kubernetes 将 Workload／PG 的 GA、CPG／TAS 的 Beta 和更多业务控制器接入列为后续方向；这是[官方规划](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)，并非当前已交付状态。KAI 同时保留显式多级 SubGroup 与固定大小自动分段两个入口；其公开[分段文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md)尚未给出任意深度的 EP／FSDP 自动建树语法。Koordinator 和 Kueue 的公开接口分别更强调网络聚集与队列／拓扑准入；不能从其现有示例缺少具名训练组树，推断它们不能通过控制器扩展实现。

我们的取舍是：借鉴 Kubernetes 的“定义／实例分离”和 KAI 的父子组调度语义，但利用 VCJob 已有的 Task 模板与副本控制，避免让用户手写 170 个实例；物理域继续使用 Volcano 的 HyperNode。Kueue 的准入职责与最终节点放置不同，不应直接作为同类调度器性能对照。**以上启示是对官方接口的设计推论，不是其他系统的性能结论。**

## 6. 我们怎么做

### 6.1 用户与调度对象的边界

VCJob 用户声明训练任务的**逻辑拓扑**：一个单元由多少个下级单元、多少个 Task Pod 组成，每层需要多少个完整成员才能参与 Gang，以及每层的网络拓扑约束。PodGroup 承载控制器转换后的**调度约束**。前者保留 Task 模板、生命周期、框架插件等原有能力；后者不承担目标副本数的持久化。三层、四层或更深层级均使用同一种平铺单元定义和 `members` 引用，不递归嵌套 YAML。

![VCJob、控制器、PodGroup、调度器与 HyperNode 的技术边界](images/workload-topology/01-overview.svg)

本文采用的物理拓扑从小到大是**节点 → 机框 → 超节点 → 参数面**，绘图从大域向叶节点展开时反向显示。`chassis`、`supernode`、`parameter-plane` 是分别对应机框、超节点、参数面的示意 HyperNode tier 名，需按部署方实际 tier 名替换；节点是物理叶子。万卡示例把 EP、FSDP、训练根分别约束在机框、超节点、参数面。逻辑层级不要求与物理层级一一对应。VCJob 本轮只声明**组内**网络亲和；兄弟组之间的软/硬亲和或反亲和留在 [PodGroup 组间关系设计](hierarchical-group-topology-affinity.md)，不向 VCJob 增加这类字段。

| 用户字段 | 计数或作用域 | 转换后的主要位置 |
| --- | --- | --- |
| `workloadTopology[].name` | 单元定义名；唯一根定义整个 Job | 根映射到 PodGroup；非根映射到一条 `subGroupPolicy` |
| `members[].name`、`type` | 引用一个单元定义或一个现有 Task 模板 | 子策略的 `parent` 或 Task 叶策略 |
| `members[].replicas` | **每个父实例**的目标成员实例数 | 控制器展开为 Pod 总数和稳定实例标签；PodGroup 没有等价的目标副本数字段 |
| `members[].minAvailable` | 每个父实例至少多少个该成员实例完整就绪 | 子单元的 `minSubGroups`；Task 叶策略的局部门槛 |
| `gang.minAvailable` | **每个本单元实例**至少多少个后代 Pod 就绪 | 根 `minMember`；非根 `subGroupSize` |
| `networkTopology` | 本单元实例及其后代 Pod 的网络约束 | 根或对应子策略的同名字段 |
| `tasks[]` | Pod 模板、生命周期和框架配置 | 继续生成 Pod；总 `replicas` 从成员树推导 |

`workloadTopology` 描述任务如何组织；单元内的 `networkTopology` 描述该单元受什么物理网络约束。一个单元的 `members` 可以同时引用下级单元和不同 Task，所以既支持 SPMD 单模板预训练，也支持混合模板的重复训练单元、根级 launcher/reward 等不随单元复制的角色。

### 6.2 VCJob API 与数量语义

```go
// JobSpec 新增一个用户入口。此处是草案，不代表当前代码已有这些字段。
WorkloadTopology []ExecutionUnitSpec `json:"workloadTopology,omitempty"`

type ExecutionUnitSpec struct {
    Name            string               `json:"name"`
    Members         []TopologyMemberSpec `json:"members"`
    Gang            *UnitGangSpec        `json:"gang,omitempty"`
    NetworkTopology *NetworkTopologySpec `json:"networkTopology,omitempty"`
}

type TopologyMemberSpec struct {
    Name         string `json:"name"`
    Type         string `json:"type"` // unit 或 task
    Replicas     int32  `json:"replicas"`
    MinAvailable *int32 `json:"minAvailable,omitempty"`
}

type UnitGangSpec struct {
    MinAvailable *int32 `json:"minAvailable,omitempty"`
}
```

万卡例子的用户层骨架如下。`tasks[]` 保留原来的 Pod 模板；完整资源请求、PodGroup 结果和 Pod 路径标签见[场景示例附录](vcjob-topology-members-examples.md)中的“三层预训练”。

```yaml
spec:
  workloadTopology:
    - name: training
      gang:
        minAvailable: 1280
      networkTopology:
        mode: hard
        highestTierName: parameter-plane
      members:
        - name: fsdp
          type: unit
          replicas: 10
          minAvailable: 10
    - name: fsdp
      gang:
        minAvailable: 128
      networkTopology:
        mode: hard
        highestTierName: supernode
      members:
        - name: ep
          type: unit
          replicas: 16
          minAvailable: 16
    - name: ep
      gang:
        minAvailable: 8
      networkTopology:
        mode: hard
        highestTierName: chassis
      members:
        - name: worker
          type: task
          replicas: 8
          minAvailable: 8
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/trainer:latest"
```

根是唯一**未被其他单元引用**的定义，不依赖数组顺序，也不要求叫 `training`。其余单元各被引用一次，形成单父无环树；Task 模板各被一条成员边引用一次。`type` 区分单元名与 Task 名，因此两类名称即使相同也不歧义。首版不支持复用同一单元定义或 Task 模板到多个父定义；如果将来放宽，必须同时定义不同父路径下的 Pod 索引和实例身份。根、非根均允许直接 Task 成员。

本文的“就绪”指调度器在 Gang 试放与已分配成员统计中认为该成员可参与本轮调度，并非 Kubernetes Pod 的 `Ready` condition；Pod 真正启动与应用健康仍由现有控制器和框架处理。

`members[].replicas > 0`；省略 `members[].minAvailable` 等于该边的 `replicas`，显式值范围为 `0..replicas`。`type: task` 时成员实例是一个 Pod；`type: unit` 时成员实例是一个完整的该单元实例。单元实例就绪须同时满足自己的后代 Pod Gang 门槛、直接 Task 门槛以及每类直接子单元的完整实例门槛。省略 `gang.minAvailable` 时，按直接成员最低就绪要求递归推导；Task 边贡献其 `minAvailable` 个 Pod，子单元边贡献 `minAvailable × 子单元递归最低 Pod 数`。显式 `gang.minAvailable` 统计 Pod，不统计单元数；它可以高于推导下界，低于下界则约束冗余，应由准入给出诊断。任何单元最终有效门槛至少为 1，且不超过其目标后代 Pod 数。

同一单元 `networkTopology` 的硬约束限制该实例所有后代 Pod 的选域，子域必须落在所选父域内。`mode: soft` 只影响候选域偏好，不能放宽祖先硬约束。首版不把 `highestTierName`/`highestTierAllowed` 解释成软模式的精确目标层级；示例中的软模式仅写 `mode: soft`。兄弟单元可能选择同一物理域；需要分散时，必须另行声明调度侧组间关系，不能由 `members` 自动推断。

新模式中，`tasks[].replicas` 仍是现有的**Task Pod 总数**，由控制器沿成员树计算并写入对象。因当前字段是 `int32`，省略或写 `0` 都表示交给新模式推导；显式正数必须等于推导值，超出 `int32` 范围拒绝。新模式不得同时填写旧 `spec.minAvailable`、旧 `spec.networkTopology`、`tasks[].minAvailable` 或 `tasks[].partitionPolicy`，避免两个根门槛、两套拓扑或不一致的分组来源。现有 mutating webhook 对旧门槛和 Task 副本的默认化必须按模式分支；新模式先展开成员树再写入 Task 总数，调度和 Job 状态逻辑读取有效根门槛。`minSuccess` 等完成条件仍按 Job 的原有语义处理；Gang 就绪不自动等同训练成功。

### 6.3 从 VCJob 到 PodGroup 的转换

控制器为每个非根单元生成一条策略，名称示例采用 `u.<单元名>`；为每条正数 Task 成员门槛生成一条内部叶策略，名称示例采用 `t.<Task 名>`。两类前缀属于转换产物，用户不写在 VCJob 中。根映射为 PodGroup 本身，不生成 `u.<根名>`。每条子策略的 `parent` 指向其直接父单元策略；根的直接子策略省略 `parent`。内部 Task 叶策略只执行局部角色 Gang，不额外声明 `networkTopology`。若 `members[].minAvailable: 0`，不生成该 Task 的叶门槛策略，Pod 仍作为直属父单元成员参与父级 Pod 计数。

| VCJob 来源 | PodGroup 结果 |
| --- | --- |
| 根 `gang.minAvailable` 的有效值 | `spec.minMember` |
| 根 `networkTopology` | `spec.networkTopology` |
| 非根单元的有效 `gang.minAvailable` | `u.*.subGroupSize` |
| 父单元到子单元边的有效 `minAvailable` | 子单元 `u.*.minSubGroups`，在**每个父实例内**计算 |
| 父单元到 Task 边的有效 `minAvailable = N > 0` | `t.*.subGroupSize: N`、`minSubGroups: 1` |
| 单元之间的包含边 | 子策略的 `parent`、Pod 稳定分组标签及键前缀 |

**重要区分：**PodGroup 的 `minSubGroups` 是最低完整子实例数，不能表示 VCJob 的目标 `replicas`。目标数量由 Job 中的成员树决定，控制器据此创建 Pod 并给每个 Pod 固定路径标签；实际子实例从标签值动态生成。`subGroupSize` 是实例的最低可调度 Pod 数，也不等于该实例的目标 Pod 数；全员 Gang 时两者才相等。新模式不设置全局 `minTaskMember`，因为它不能表达“每个 EP 至少 8 个 worker”之类的局部角色门槛。

示例附录用 `volcano.sh/fsdp-id`、`volcano.sh/ep-id`、`volcano.sh/tp-id`、`volcano.sh/cell-id` 展示控制器保留的实例标签。正式实现应由单元名稳定生成冲突受控的标签键，限制名称/长度并防止用户模板覆盖；键和值在重建、重试和控制器重启后必须稳定。`volcano.sh/task-spec` 是现有 Task 标签。非根单元策略使用其实例键 `Exists` 选择所有后代 Pod，不能只按某个 Task 名选择；Task 叶策略再用 `volcano.sh/task-spec` 选择角色。`matchLabelKeys` 按从根到当前策略的实例键排列，Task 叶在末尾追加 `volcano.sh/task-spec`。只有命中完整祖先 selector 和键前缀的 Pod 才进入该实例；缺键、跨分支多重匹配必须报告归组错误。

[示例附录](vcjob-topology-members-examples.md)里的 PodGroup YAML 省略控制器生成的 UID、OwnerReference、资源摘要和状态；`metadata.name` 是说明用的示意值，实际名称由控制器生成。其余给出的 `spec` 字段是该场景的目标调度约束。内部 Task 叶策略即使在某些全员单模板场景可被等价消去，附录仍完整列出，以展示统一转换后的作用域。PodGroup 根、单元策略、Task 叶策略全部进入**同一组树调度内核**，没有新旧两套放置算法。

![VCJob 单元定义、PodGroup 策略和 Pod 实例标签之间的逐层映射](images/workload-topology/03-api-mapping.svg)

### 6.4 准入、默认化和更新规则

1. **图与引用。**`workloadTopology[]` 非空，单元 `name` 唯一且满足约定的 DNS 名称限制；恰有一个未被引用的根；非根各被引用一次，无自引用和环；`type: unit` 必须引用存在的单元，`type: task` 必须引用存在的 Task；每个 Task 恰好出现一次；从根能到达全部定义。`members[]` 不得在一个父定义里重复引用同一名称和类型。列表顺序不参与语义。
2. **数量与门槛。**逐层用有界整数乘法计算每个单元实例的目标后代 Pod 数、Task 总 Pod 数、有效 Gang Pod 门槛；验证 `replicas > 0`、`0 ≤ members.minAvailable ≤ replicas`、`1 ≤ gang.minAvailable ≤ 目标后代 Pod 数`。显式根门槛不能代替完整子实例门槛；低于子门槛递归下界的根值应提示冗余。超出 `int32` 的 Task 总副本或 PodGroup 门槛直接拒绝，不能截断。
3. **网络约束。**同一 `networkTopology` 不得同时设置 `highestTierName` 和 `highestTierAllowed`；硬模式的 tier 名称和父子选域包含关系在调度时对实际 HyperNode 树验证，准入只做字段结构检查。软模式的精确目标 tier 语义未定义前，不接受将该字段组合解释为“尽量在指定 tier 内”。
4. **新旧互斥。**有 `workloadTopology` 的 Job 不再使用旧根 `minAvailable/networkTopology`、Task `minAvailable/partitionPolicy`。旧 Job 完全沿当前准入、默认化和控制器路径生成 Pod/PodGroup，再归一化为相同内部组树。不能因为 Go 字段零值把新模式“未写”误判为用户显式填写了旧门槛；mutating webhook 应先识别模式，再决定默认化。
5. **稳定身份。**Pod 名和 Task 索引继续沿用现有规则；每个 Pod 根据从根到 Task 的成员序号确定唯一单元路径，写入控制器保留的路径标签。重试、控制器重启和调度会话重建不得重排该路径。用户 Pod 模板若试图写入同名保留标签，应拒绝或由控制器明确覆盖并报告，不能产生两套分组身份。
6. **更新限制。**存在活跃 Pod 时，禁止会改变既有 Pod 到单元映射的单元重命名、父子引用、成员顺序/数量和分组键修改。非结构字段更新也须检查已有绑定是否违反新硬约束；不通过这项能力自动迁移已运行 Pod。静态 `replicas` 首版不声称支持运行中改变训练单元规模。

### 6.5 控制器与调度器改动

**Job API 与 webhook。**在 [JobSpec/TaskSpec](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go) 增加新入口及其内部/版本化类型、deepcopy、CRD schema 和校验。当前 [Job mutating webhook](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go)会从 Task 副本数填根与 Task 的 `minAvailable`；新模式必须先编译成员树，再推导 Task 总副本数和有效根门槛，不把旧门槛补到用户对象中。当前 [Job validating webhook](../../pkg/webhooks/admission/jobs/validate/admit_job.go)假设 `tasks[].replicas` 由用户直接给出，需按新模式调整引用、溢出和更新校验。

**Job 控制器。**[现有 PodGroup 构建逻辑](../../pkg/controllers/job/job_controller_actions.go)会把旧 `minAvailable`、`minTaskMember`、`partitionPolicy` 转成根和单层策略。新模式应共用一个已验证的编译结果完成三件事：设置 Task 总副本数；为每个 Pod 写稳定的单元路径标签；生成根、单元和 Task 叶策略。非根策略的 selector 以**单元实例键**选择所有后代 Pod，不能复制旧 partition 转换中“按 `volcano.sh/task-spec` 只选单模板”的写法。生成的 PodGroup 仍保留现有队列、优先级、OwnerReference、`minResources` 等控制器字段；`minResources` 的计算要按实际可选的完整单元和局部角色门槛求资源下界，不能简单从旧全局 `minAvailable` 截取前 N 个 Pod。

**调度器统一内核。**[PodGroup 层级方案](podgroup-group-tree-api.md)只给现有 `subGroupPolicy` 加 `parent`，但当前调度器的首匹配归组、`TaskToSubJob` 单值、单层 Gang、Job/SubJob 拓扑回调及抢占试放都需要改成组树。完全没有 `parent` 的旧对象先按原有首匹配和全局 `minSubGroups` 语义归一化为一层树；带 `parent` 的新对象按完整标签前缀归一化为多层树。之后的 Gang、硬域过滤、软评分、Pod 试放、事务回滚、抢占和状态恢复走**同一个**递归放置内核。具体状态模型、搜索预算、性能验收和故障反例见[调度器概要设计](hierarchical-subgroup-scheduler-overview.md)。

放置的核心顺序是：先由 PodGroup 策略与 Pod 标签编译出实例树，再从已绑定 Pod 重建每个实例实际占用的物理域；计算安全的资源下界后，**在万卡示例中**从训练根选择参数面候选，在父域内递归为 FSDP 选超节点、为 EP 选机框，最后执行原有 Pod 资源与 Predicate 检查。每一层同时验证自己的后代 Pod 门槛和完整直接子实例门槛。某候选失败时回滚本分支的 Pod 试放和组域状态，再尝试下一候选；只有根也完整可行才提交。抢占、回收和调度器重启恢复都必须复用这套判定，而不是绕过祖先约束。

```text
输入适配：旧平铺规则 / 新 parent 规则 → 同一 GroupTree
预处理：Pod 身份与已绑定域 → 实例树 → 资源下界与候选域
PlaceTree(根, 参数面候选): 递归选子域、试放 Pod、逐层校验 Gang 与硬约束
候选失败：撤销 Pod 资源操作和全部组状态；预算耗尽则保持 Pending 并报告原因
候选成功：复验完整路径与真实占用域后提交
```

![旧新 PodGroup 归一化后统一进行递归选域、Gang 检查和事务回滚](images/workload-topology/06-scheduler-flow.svg)

**可观测性。**Job/PodGroup 条件至少区分：成员图非法、Pod 缺少路径标签、子实例不完整、根/局部 Gang 不足、物理 tier 不存在、祖先硬边界冲突、资源不足和搜索预算耗尽。事件应给出逻辑单元路径，例如 `fsdp(03)/ep(07)`，而不是只报告一个 Task 名。调度器重建后从 PodGroup 策略、Pod 标签和实际 NodeName 恢复实例树，不依赖易过期的内存映射。

### 6.6 兼容性与首版边界

现有 `tasks[].partitionPolicy`、旧 `spec.minAvailable/networkTopology` 和 PodGroup 无 `parent` 的配置继续接受；其 Gang、分组标签及默认值不因新 API 而改变。新旧入口只在控制器**输入**阶段区分，调度阶段只有一套组树实现。向新入口迁移应创建新 Job 并按框架检查 world size、Pod 索引和 checkpoint 恢复；不把存量对象的分组路径原地转换。

![旧 partitionPolicy 与新 workloadTopology 经不同输入适配后进入同一组树调度内核](images/workload-topology/07-compatibility.svg)

首版不包含：VCJob 子单元间软/硬反亲和、同一个 Task 模板在多条成员边复用、同一单元定义在多个父定义下复用、运行中动态改变 `replicas`、指定软约束的精确目标 tier、由调度器自动调整训练框架的 world size。这些诉求分别涉及关系作用域、实例身份、弹性控制或软评分语义，不应通过放宽当前字段校验来暗中实现。训练角色与 Task 模板为何可能一对多或多对一，另见[训练场景与业界绑定方式对照](vcjob-group-task-binding-industry-comparison.md)。

### 6.7 实施顺序与验收标准

| 阶段 | 交付内容 | 进入下一阶段的条件 |
| --- | --- | --- |
| 1. 契约与编译器 | 冻结 VCJob 单元图、`parent` 的父策略作用域、稳定路径标签和新旧默认化规则；实现准入与纯编译函数 | 三层／四层／混合 Task／部分 Gang／非法环与溢出等输入能得到确定、可复现的转换结果 |
| 2. 统一组树 | 调度会话构建 `GroupTree`；旧无 `parent` 输入只在归组阶段保留旧首匹配与默认组语义 | 现有平铺 Job、partition、PodGroup 的 Gang 和拓扑回归通过；调度后续路径不再按新旧模式分叉 |
| 3. 多级放置 | HyperNode 上递归选域、逐层 Gang、资源下界、安全剪枝、事务回滚及明确的搜索预算 | 万卡算例中每个选中 EP、FSDP 与训练根同时满足硬约束；故意制造不可放场景不会产生部分绑定或脏缓存 |
| 4. 全路径一致性 | allocate、gangpreempt、gangreclaim、预选试放、受害者打包、重启恢复和诊断统一使用组树结果 | 抢占／回收不能破坏已运行祖先门槛；控制器或调度器重启后实例身份、占用域与结果一致 |
| 5. 灰度与性能 | 以显式开关控制新 VCJob 入口；记录候选域、回溯、Predicate、调度时延和失败原因 | 与同规模旧单层任务做 A/B；报告 P50/P95/P99、内存、搜索预算命中率和不可放诊断，达不到目标时调优同一内核 |

这些是**拟议的交付门槛**，不是当前测试结果。性能不能预设为“只增加 6.25% 组对象所以只慢 6.25%”：父域筛选可能缩小候选范围，资源碎片和兄弟约束也可能使回溯显著增加。先按[调度器概要设计的性能验收口径](hierarchical-subgroup-scheduler-overview.md)建立基线，再决定候选域缓存、匹配剪枝和搜索预算。示例输入及其目标 PodGroup 输出统一放在[场景示例附录](vcjob-topology-members-examples.md)，避免主文档与 YAML 各维护一份不同语义。
