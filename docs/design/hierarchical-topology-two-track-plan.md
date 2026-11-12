# Volcano 万卡训练多级拓扑调度：目标方案与最小改造方案

> 状态：历史两方案对照稿，2026 年 11 月 11 日。当前 VCJob 用户 API 设计见[`spec.workloadTopology[]` 主文档](vcjob-topology-members-api.md)；本文的 `spec.workload.groups + taskTemplates`、`spec.groups[]`、`tasks[].group`、固定 `parentPartition` 和 VCJob `spec.topologyAffinity` 均为早期候选，**当前 VCJob 不增加亲和/反亲和字段**。PodGroup 层级 API 已确定为 `spec.subGroupPolicy[].parent`，详见[字段契约](podgroup-group-tree-api.md)；本文方案 B 原先提出的 PodGroup `parentGroup` 及相应固定父层调度器、工作量估算属于历史对照，**不再作为实施建议**。所有 PodGroup，无论有无 `parent`，都先归一化为组树，再共用同一 Gang、拓扑与放置内核；不存在两套生产调度路径。PodGroup 的 `spec.topologyAffinity.podGroupAntiAffinity` 已存在，其余关系字段见[组间拓扑关系设计](hierarchical-group-topology-affinity.md)。

## 共同的算例和设计边界

一个训练 Pod 使用 8 张 GPU；8 个 Pod 组成一个 64 卡 EP；16 个 EP 组成一个 1,024 卡 FSDP；10 个 FSDP 组成 10,240 卡训练任务。因此共有 **1,280 个 Pod、160 个 EP、10 个 FSDP**。逻辑树为 `训练任务 → FSDP → EP → Pod`。假设集群的物理 HyperNode 树有对应的三个可用层级：EP 不超过 tier 1，FSDP 不超过 tier 2，整任务不超过 tier 3。层级编号仅为示意，实际值应由集群拓扑确定。这里讨论的是**硬拓扑亲和、全员 Gang**，即所有 1,280 个 Pod 均可放置才启动。

Pod 角色与通信组是两回事。此例只有一种 GPU worker Pod 模板，但有 160 个 EP 和 10 个 FSDP 的通信组。未来若增加 launcher、master 或 evaluator，应该增加角色模板，并明确这些角色参与哪个 Gang、是否受网络拓扑约束；不能把它们误认为新的 EP/FSDP 层。

现状是：Job `networkTopology` 管整任务；Task `partitionPolicy` 将一个 Task 切成等大的 partition；Job 控制器将其转成 PodGroup 的一层 `subGroupPolicy`；每个 Pod 由 `index / partitionSize` 获得 `volcano.sh/partition-id`；调度器的 `SubJobInfo` 是平铺的，分配主路径按 `Job → SubJob → Pod`。现有 `partitionPolicy` **没有“16 个 partition 归属同一个 FSDP”**的父子信息。参见 [Job API](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go)、[控制器转换](../../pkg/controllers/job/job_controller_actions.go)、[Pod 分区编号](../../pkg/controllers/job/job_controller_util.go)、[JobInfo](../../pkg/scheduler/api/job_info.go) 和 [分配入口](../../pkg/scheduler/actions/allocate/allocate.go)。

以下两个方案都要满足：物理 HyperNode 树不改；有硬 `networkTopology` 的组，其所有后代必须落在同一个满足该层约束的物理域内；父域包含子域；兄弟组在指定 tier 的硬亲和/反亲和与 PodGroup 间反亲和同时成立；对已运行 Pod 要从实际节点重建**占用域集合**；试放失败不能遗留资源或域状态；抢占、回收、预选计划与普通分配使用同一约束语义。只加 API 字段和一个过滤器，不能保证上述行为。

## 方案 A：目标方案——可复用的任务组树

### 用户 API

在 VCJob 增加 `spec.workload`：用**组定义引用**表达任意有限深度的逻辑树，用每个父实例下的相对子实例数避免列出 171 个组实例。叶子引用 Task 模板，Task 模板保留原有 Pod 模板、生命周期、重试、依赖等角色语义。`spec.tasks` 与 `spec.workload` 二选一；旧声明通过内部适配器收编到同一调度模型，不要求用户改写旧 YAML。下面是完整算例的声明意图，细节如字段名和 Gang 默认值仍需 API 评审：

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: training-10240
  labels:
    training-pool: large
spec:
  schedulerName: volcano
  queue: train
  topologyAffinity:
    podGroupAntiAffinity:
      preferred:
        - podGroupSelector:
            matchLabels:
              training-pool: large
          topologyTier: 3
          weight: 50
  workload:
    root: training
    groups:
      - name: training
        networkTopology:
          mode: hard
          highestTierAllowed: 3
        gang:
          minAvailable: 1280
        members:
          - groupRef: fsdp
            replicas: 10
        topologyAffinity:
          childGroupAntiAffinity:
            required:
              - groupRefs:
                  - fsdp
                topologyTier: 2
      - name: fsdp
        networkTopology:
          mode: hard
          highestTierAllowed: 2
        members:
          - groupRef: ep
            replicas: 16
        topologyAffinity:
          childGroupAntiAffinity:
            preferred:
              - groupRefs:
                  - ep
                topologyTier: 1
                weight: 80
      - name: ep
        networkTopology:
          mode: hard
          highestTierAllowed: 1
        members:
          - taskRef: worker
            replicas: 8
    taskTemplates:
      - name: worker
        template:
          spec:
            restartPolicy: Never
            containers:
              - name: trainer
                image: example.com/trainer:latest
                resources:
                  requests:
                    nvidia.com/gpu: 8
                  limits:
                    nvidia.com/gpu: 8
```

三个 `networkTopology` 分别约束整任务、每个 FSDP 实例和每个 EP 实例。根组要求 10 个 FSDP 在 tier 2 **硬分散**，每个 FSDP 要求其 16 个 EP 在 tier 1 **优先分散**；顶层 `podGroupAntiAffinity` 让同标签训练 Job 优先使用不同 tier 3 域，并由控制器映射到现有 PodGroup 字段。`replicas` 是**每个直接父组**的子实例数；最终展开 10 × 16 × 8 个 worker Pod。组实例以 Job UID 和完整路径标识，例如 `training/fsdp-3/ep-7`。Pod 模板只写一次，Pod 获得稳定的组路径和全局 rank；控制器不能因重试或重启重新编号。若后续要表达 4 级、混合子组、不同深度或多个 Task 模板，复用相同的 `groupRef`/`taskRef` 结构，无须再增加 `grandParentPartition` 字段。

组定义使用平铺的命名表和引用，**语义上仍是树**，也便于生成结构化 CRD Schema。准入必须检查唯一根、引用存在、无环、最大展开规模、Pod 数溢出、模板/组名称及不合法的混合 Gang。Kubernetes CRD v1 要求结构化 Schema，且其 OpenAPI 子集不允许 `$ref`；因此不宜把无限递归的内联 `children` 作为唯一 API 形态。[Kubernetes CRD 文档](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/)。

### 控制面和调度算法

控制器将可用稳定标签前缀表示的 VCJob 组层转换为 PodGroup 的多条 `spec.subGroupPolicy[]`，并通过新增 `parent` 串成策略树；为每个 Pod 写入各层实例 ID 标签，同时复制 VCJob 顶层 PodGroup 反亲和。PodGroup 本身是根；目标 VCJob 根组的 Gang 和网络边界分别映射到现有 `spec.minMember`、`spec.networkTopology`，其直接子组关系映射到顶层 `topologyAffinity.subGroup*`，其他关系放到对应父策略的子组关系字段。若 VCJob 分支无法以稳定标签前缀表示，控制器应拒绝转换并给出明确原因，不能悄悄丢失父子语义。调度器在会话中由 Pod 标签重建实例，构建 `GroupInfo{Parent, Children, Tasks, Topology, Gang, AllocatedDomain, OccupiedDomains}`。旧 `tasks`/`partitionPolicy` 和直接提交的旧 PodGroup 经适配器转为同一内部树，保持原有默认值、Pod 名称、partition ID 和 Gang 结果。关于旧语义的具体收编见[目标 API 设计](hierarchical-workload-topology-api.md)，PodGroup 示例见[具体 API](podgroup-group-tree-api.md)。

放置器先按组树自底向上汇总完整组资源下界和硬反亲和所需的不同子域数量，再自顶向下选择父域和子域。原来不带组间关系的同构、全员 Gang 任务可走容量汇总快速路径；**本例新增 FSDP 硬分散后不能直接沿用那条路径**。对“每个子组只占一个比较 tier 域”的规则场景，可尝试建立子组到可行物理域的二分图，先用匹配检查硬分散，再以完整 Pod 试放验证；一般异构、组跨多个比较域或局部资源碎片场景用带预算的局部回溯。每一次候选试放都在现有 `Statement` 中进行；只有整个 Job 满足拓扑、组间硬关系与 Gang 才提交。组自身的聚合域按实际 Pod 节点的 HyperNode LCA 重建；**反亲和占用**要按指定 tier 的所有真实域维护集合，不能用一个 LCA 代替。

不仅 `allocate` 要改：`network-topology-aware` 需要任意组层级的候选域接口，`group-topology-affinity` 需要组级硬关系过滤与软关系评分，`gang` 需要递归就绪判定；`gangpreempt`、`gangreclaim`、`BuildNominationPlanInDomain` 和 `CreateJobBundles` 要使用同一个组树放置/受害者保护逻辑；预选兑现需要校验完整祖先链及组间冲突。若支持部分就绪，`minAvailable` 与“至少 N 个**完整直接子组**”是两种独立条件，不能只用根 Pod 数替代。完整算法及测试反例见 [多级调度设计](hierarchical-workload-topology-api.md)和[组间拓扑关系设计](hierarchical-group-topology-affinity.md)。

### 优点与代价

优点是用户语义直接、Pod 角色与通信组分离、深度和分支结构可演进、同一内核可服务新旧 Job 与直接 PodGroup 用户；未来增加软约束、部分 Gang、混合角色或四级以上结构有明确落点。代价是 API、控制器、PodGroup、调度器主路径、Gang/抢占/回收都要联动；树实例展开、回溯预算、缓存失效和可观察性都需要专门设计，首版验证周期较长。尤其要严格限制用户声明的展开规模，避免一个短 YAML 在调度会话内产生失控的组数。

## 方案 B：最小改造——在现有 partition 上增加固定父层

### 用户 API

保留 `spec.tasks`、Task Pod 模板、现有 `partitionPolicy` 和 `volcano.sh/partition-id`。给 `partitionPolicy` 增加一个**不可递归**的 `parentPartition` 对象，用 `partitionsPerParent` 表示连续多少个现有 EP partition 属于一个 FSDP 父组；在 EP 与父 partition 两层分别增加同类兄弟组关系。顶层另增加 VCJob 到现有 PodGroup 反亲和的映射。下面新增的 VCJob 字段是提议，不是现成 API：

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: training-10240
  labels:
    training-pool: large
spec:
  schedulerName: volcano
  queue: train
  minAvailable: 1280
  networkTopology:
    mode: hard
    highestTierAllowed: 3
  topologyAffinity:
    podGroupAntiAffinity:
      preferred:
        - podGroupSelector:
            matchLabels:
              training-pool: large
          topologyTier: 3
          weight: 50
  tasks:
    - name: worker
      replicas: 1280
      partitionPolicy:
        totalPartitions: 160
        partitionSize: 8
        minPartitions: 160
        networkTopology:
          mode: hard
          highestTierAllowed: 1
        topologyAffinity:
          siblingAntiAffinity:
            preferred:
              - topologyTier: 1
                weight: 80
        parentPartition:
          partitionsPerParent: 16
          networkTopology:
            mode: hard
            highestTierAllowed: 2
          topologyAffinity:
            siblingAntiAffinity:
              required:
                - topologyTier: 2
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: example.com/trainer:latest
              resources:
                requests:
                  nvidia.com/gpu: 8
                limits:
                  nvidia.com/gpu: 8
```

现有 `partition-id = floor(taskIndex / 8)`，范围为 0～159；新增的 FSDP 父组身份可由 `parent-id = floor(partition-id / 16)` 推导，范围为 0～9。父组身份由 Task 名和编号共同构成，不必在第一版额外给每个 Pod 写标签；调度器从现有 Task 标签和 partition ID 重建即可。FSDP 兄弟间的 tier 2 反亲和为硬约束；同一 FSDP 内的 EP 兄弟在 tier 1 尽量分散。VCJob 顶层规则复制到生成的 PodGroup。`minPartitions: 160` 与 `minAvailable: 1280` 让本例保持全员 Gang。此方案**不提供独立的“至少 8 个完整 FSDP”阈值**；若需要弹性、不同 FSDP 大小或额外层级，应选择方案 A。

准入检查至少包括 `replicas = totalPartitions × partitionSize`（现有规则）、`totalPartitions % partitionsPerParent = 0`、`partitionsPerParent > 0`、父组层级不比 EP 更窄，以及该新增父约束首版只允许 `hard`。运行中的 Job 不允许新增或修改 `parentPartition`；当前 Job 更新校验本来就只允许少数字段变化，不能借此改变现有 Pod 的分组身份。建议第一版只支持单个 Task 内等大、连续的 partition 聚合；多个 Task 可各自聚合，但**不支持跨 Task 的同一个 FSDP 父组**。这与本例完全匹配。

### 控制面和调度算法

Job API 增加 `parentPartition`、两层 `topologyAffinity.sibling*` 和顶层 `topologyAffinity.podGroupAntiAffinity`；PodGroup 的 `SubGroupPolicySpec` 增加 `totalSubGroups`、固定 `parentGroup` 和兄弟关系配置。Job 控制器在 `getSubGroupPolicy` 中把 `totalPartitions` 转为 `totalSubGroups`、`partitionsPerParent` 转为 `subGroupsPerParent`，并将顶层反亲和复制到 PodGroup 已有字段。旧 PodGroup 不携带新增配置时走原有代码路径。为该配置构建会话内的 10 个 `ParentPartitionInfo`，每个指向 16 个现有 `SubJobInfo`。**不引入每个 FSDP 一个 CRD，也不改变 EP 的 Pod 编号和 Pod 模板**。直接手写 PodGroup 的用户若想使用此配置，也必须提供与 VCJob 一致、可解析的数字 partition ID；首版可明确只开放 VCJob 入口，避免给任意 `matchLabelKeys` 承诺无法推导的父组关系。

调度时仍先选择 Job 候选 HyperNode，然后对每个父分组选择满足 tier 2、容量可容纳其 16 个完整 EP、且没有与其他 FSDP 硬反亲和冲突的候选域；在该父域内复用现有 `allocateForSubJob` 为 16 个 EP 各选择 tier 1 域并试放 8 个 Pod，EP 软反亲和参与候选解评分。候选父域试放失败要撤销这 16 个子组的 `Statement`、放置状态和反亲和占用，继续尝试其他父域；提交整任务时仍要通过 Job Gang。不能先把 160 个 EP 独立放完，再事后验证其 FSDP 祖先：那样可能选出全局上不可行的组合。现有 `SubGroupPolicy` 按首个匹配策略把 Pod 归入**一个**平铺 `SubJobInfo`，不能再加一条 FSDP 策略就自动获得双层归属；必须有显式父组模型。为避免本例的组合爆炸，可先计算父域内可容纳完整 EP 的容量下界、优先处理候选域少的 FSDP，并对失败父域设置有限重试预算。这里的“最小”是**固定增加一层模型和搜索**，不是只改一个过滤器。

例如某 tier 2 域总计空闲 1,024 张 GPU，但分散在多个 tier 1 域，每个 tier 1 域最多只有 7 个 8 卡 Pod 的空位，则连一个 8 Pod EP 都装不下。`GPU 空闲量 ≥ 1,024` 只能作为剪枝的必要条件，不能代替 16 个 EP 的逐组试放。多个 FSDP 又会竞争 tier 2 域，故候选父域的选择与回滚仍是核心成本。

还须让 `gangpreempt`/`gangreclaim` 的模拟试放保持父域与硬关系，受害者筛选不能拆散已承诺的父分组，`allocateFromNomination` 必须复核父域和兄弟占用；否则普通分配正确而抢占或预选兑现错误。普通 `preempt`/`reclaim` 入口也要审计，防止沿用旧的平铺就绪判断。若第一版不准备升级这些动作，应明确禁止新配置 Job 进入相应动作，并接受功能缺失；本文工作量估算按**升级完整调度闭环**计算。根 Job 与 EP 的现有拓扑插件接口尽量不改，新增一个父域候选/校验入口；已占用 FSDP 域由其后代 Pod 节点 LCA 重建，反亲和占用按比较 tier 的域集合重建。

### 优点与代价

优点是 YAML 与现有 Task/partition 用法接近，Pod 身份和框架插件基本保持不变；只处理等大、规则的 `160 → 10×16` 聚合，同类兄弟反亲和的作用域明确，首版范围可控。代价是 API 把 FSDP 写成了“EP partition 的父层特例”，用户难以表达第四级、跨角色组、子集选择或非规则树；硬分散与软评分仍要进入调度核心，若以后再上方案 A，这些固定父层代码可能成为重复实现。该方案适合**明确只需要本例的三层规则通信组**，不适合作为长期多级树 API。

## 横向比较

| 维度 | 方案 A：组树目标方案 | 方案 B：固定父 partition |
| --- | --- | --- |
| 用户声明 | `workload.groups` 中声明 `training → fsdp → ep → worker`，Pod 模板只写一次 | 保留 `tasks.worker`，在现有 `partitionPolicy` 里写 `parentPartition` |
| 本例声明规模 | 3 个组定义 + 1 个 Task 模板；自动展开 171 个组实例 | 1 个 Task + 原有 partition 字段 + 1 个父层对象；自动推导 10 个父组 |
| 用户理解成本 | 需理解 `groupRef`、相对副本数、组路径、Gang | 已用 partition 的用户只需理解“每 16 个 EP 一个父组” |
| 拓扑表达 | 任意有限深度、可异构、可混合角色；各层硬/软策略可独立演进 | 固定 Job/FSDP/EP 三层；首版 FSDP 的组内聚合为硬约束，兄弟关系可硬可软，等大且连续 |
| 组间亲和/反亲和 | 任意父组声明直接子组之间的 required/preferred 关系，可选择多个组定义 | EP/FSDP 同类兄弟实例的 required/preferred 关系；不支持跨 Task 或选子集 |
| PodGroup 间反亲和 | VCJob 顶层配置，映射到已有 PodGroup 字段 | 同左；用户仍需理解现有 PodGroup 单向规则 |
| Gang 表达 | 可设计每层 Pod 数和完整子组数门槛 | 本例靠 `minAvailable=1280`、`minPartitions=160`；无独立 FSDP 门槛 |
| 对现有 Pod 声明 | 新 API 的 Task 模板承载原有 Pod 字段，控制器生成 Pod；旧 `tasks` 保持兼容 | 完全沿用原有 `tasks[].template`、replicas 和 partition ID |
| 调度正确性核心 | 通用父子域搜索、逐层 Gang、带预算回溯、事务回滚 | 特化的一层父域搜索 + 原有 EP 搜索；同样需要事务回滚 |
| 与现有插件 | `network-topology-aware` 和 `group-topology-affinity` 都要有组级过滤/评分，保留旧接口兼容 | 复用现有跨 PodGroup 规则，补父层过滤和 EP/FSDP 兄弟关系评分；抢占/回收仍须改 |
| 运行时开销 | 树展开与候选域搜索；规则任务可走容量快速路径 | 只增加 10 个父组及其候选域；规则任务开销可控，但仍受候选组合影响 |
| 后续演进 | 可直接加第四层或异构分支 | 再加一层就要修改 API 和调度器，易累积特例 |
| 主要风险 | 首版范围大；Gang 旧语义收编、异构树性能和状态恢复复杂 | 容易低估调度改动；两套放置器维护成本，后期迁移可能返工 |

### 改动影响范围与研发量级

| 工作包 | 方案 A | 方案 B |
| --- | --- | --- |
| Job/PodGroup API、CRD、生成代码、准入 | 新 `workload`、组定义/模板、父组 `childGroup*` 关系；VCJob 顶层 PodGroup 反亲和映射、树与冲突校验 | `parentPartition`、两层 `sibling*` 关系、VCJob 顶层 PodGroup 反亲和映射、整除/冲突校验 |
| Job 控制器与 Pod 身份 | 展开规则、稳定组路径/rank、传递关系规则和顶层反亲和、旧 Job 适配 | 复制父层与兄弟关系配置；原有 Pod 名、partition ID 不变 |
| 调度缓存、Session、Gang | 通用 `GroupInfo`、祖先状态、关系占用域集合和递归 Gang，旧语义适配 | 固定父层对象、父域与兄弟占用状态；根/EP Gang 尽量沿用 |
| allocate 与拓扑插件 | 通用逐层候选域、`group-topology-affinity` 的组级硬过滤/软评分、规则快速路径及异构树搜索预算 | 在 Job 与 SubJob 间插入 FSDP 父域试放；对两层兄弟关系增加过滤/评分并复用 EP 试放 |
| 抢占、回收、nomination | 通用树级模拟、受害者保护、祖先域与组间关系兑现 | 对父层与兄弟关系做定向改造；同样不能略过这些入口 |
| 测试、性能、恢复、诊断 | 旧/新对照、多深度/异构、硬/软冲突、1,280 Pod 压测、重启恢复 | 10×16×8、兄弟硬/软反亲和、碎片/回滚、抢占/预选、旧任务回归、重启恢复 |

**估算口径：**熟悉 Volcano 代码的工程师，包含设计评审、API/CRD、控制器、完整调度闭环、单元/集成测试和 1,280 Pod 基准；不含真实万卡集群资源排队、生产灰度和训练框架联调。下表先保留**仅多级树/父 partition、尚未计算组间关系**时的原始人周基线；完整要求还应加上第二张表的亲和/反亲和工作量。范围级估算需以性能原型和现有测试覆盖率校准。

| 工作包 | 方案 A | 方案 B |
| --- | ---: | ---: |
| API、CRD、准入、控制器和 Pod 身份 | 4～6 | 1～2 |
| 会话组模型、Gang 和状态重建 | 4～6 | 1～2 |
| 候选域搜索、allocate 和拓扑插件 | 6～9 | 3～5 |
| 抢占、回收、预选与受害者保护 | 4～7 | 2～3 |
| 回归、故障、性能测试及诊断 | 6～8 | 3～4 |
| **合计** | **24～36** | **10～16** |

| 新增的关系工作包 | 方案 A | 方案 B |
| --- | ---: | ---: |
| VCJob 到 PodGroup 映射、子组关系 API 与冲突校验 | 1～2 | 1～2 |
| 组间硬过滤、占用域集合与事务回滚 | 2～3 | 2～3 |
| 软评分、抢占/预选贯通及关系测试 | 3～5 | 2～4 |
| **新增小计** | **6～10** | **5～9** |
| **两项需求合计** | **30～46** | **15～25** |

方案 B 的主要工作不在字段，而在父域搜索、组间约束、抢占与状态一致性；若只算 API/控制器，数字会严重偏低。若方案 B 从第一天就实现可复用的通用组放置内核，其短期工作量会升高，和方案 A 的差距会缩小，但后续迁移成本会降低。

## 切换与兼容策略

**直接上方案 A。** 新用户使用 `spec.workload`；现有 `spec.tasks` 用户不迁移，控制器/调度器通过内部适配器保持旧行为。先建立旧 Job 的分组、Gang、拓扑、重启恢复对照测试，再让新旧声明走相同放置内核。`v1alpha1` 是否直接新增互斥字段，或发布新的 served API 版本，应在 API 冻结时决定；Kubernetes 支持并行服务多版本和 conversion webhook，但 webhook 不能用来掩盖新树向旧扁平字段不可逆的语义差异。[Kubernetes CRD 版本管理](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definition-versioning/)。

**先 B 后 A。** 方案 B 的规则声明可机械转换为 A：`Job → training`，`parentPartition → fsdp`，`partitionPolicy → ep`，`TaskSpec → worker taskTemplate`；父 partition 的 `sibling*` 关系放到 `training.childGroup*`，EP partition 的 `sibling*` 关系放到 `fsdp.childGroup*`，顶层 `podGroupAntiAffinity` 原样保留。保持 `epIndex = floor(taskIndex/8)`、`fsdpIndex = floor(epIndex/16)`，并保留原 Pod 名、partition ID 与 rank 映射。转换器只用于**新提交的 Job 清单**；运行中的 Job 不原地改写树或 Pod 身份。B 的字段持续兼容一段版本窗口，经适配器进入 A 的内部树，然后再按弃用策略退场。对本例，用户迁移是自动转换和核对；对非等大、跨 Task、弹性 Gang、四级以上结构，用户必须重新设计声明。代码迁移成本取决于 B 是否已共用 A 的组模型：若 B 写死 `Job→Parent→SubJob` 分支，未来需要重写放置、预选和抢占；若先抽出小型组计划内核，迁移成本较低，但 B 的初期收益也较小。

| 切换对象 | 直接采用 A | B 后迁移到 A |
| --- | --- | --- |
| 已有旧 Job YAML | 无强制迁移，旧字段经适配器继续使用 | 同左；B 字段也需继续兼容一个版本窗口 |
| 本例新 Job YAML | 用户一次性学习组树结构与 `childGroup*` 关系 | 可提供机械转换器；需核对 Pod 名、rank、Gang、三个拓扑层级和两层兄弟关系 |
| 运行中的 Job | 保持原规格和放置状态，完成后再切新模板 | 同左，不做原地结构转换 |
| 调度器代码 | 一次完成通用组内核和旧路径适配 | 若 B 是特化代码，A 需要替换父层放置、抢占、预选；若 B 共用组计划内核，主要补通用树和 API |
| 运维与发布 | 新旧声明并行、灰度路由、旧语义对照、回退开关 | 多一次字段及代码切换期，兼容测试矩阵更大 |

**建议的决策门槛：**若产品路线已确定支持四级以上、混合角色组、跨类型子组亲和/反亲和或部分 FSDP Gang，优先投入 A；B 只适合作为有时间边界的同类 EP/FSDP 规则场景交付。无论选择哪条路线，最先做的验证原型都应让 10×16×8 的全员 Gang 在碎片化 HyperNode 树上完成试放、硬反亲和过滤、软反亲和评分、回滚、抢占与重启恢复，并测量候选域访问量、耗时和内存。这个结果比 API 字段的实现难度更能决定计划是否可落地。
