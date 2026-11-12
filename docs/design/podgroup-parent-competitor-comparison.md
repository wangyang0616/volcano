# PodGroup 多级 SubGroup 方案与业界调度 API 对比

> 状态：设计对照稿，核对日期 2026 年 11 月 11 日。本文把问题中的“queue”按 **Kueue** 理解；Koordinator 自身的 Koord-Queue 另在队列部分说明。Volcano 的 `subGroupPolicy[].parent` 已确定为 PodGroup 层级 API，但当前仓库尚未实现；父实例作用域的 `minSubGroups` 是其配套语义，子组间关系字段仍待独立评审。KAI 的资料采用其官方仓库当前 `main` 文档，Kubernetes 原生能力按 v1.37 文档，其他产品按文中链接的官方文档。以下万卡 YAML 中的 `example.com/*` 拓扑标签均需替换为真实集群标签。

更完整的 kube-scheduler v1.37 / KAI-Scheduler API、成套 YAML 与技术图，见[多级训练拓扑竞品对比](workload-topology-kube-kai-comparison.md)。

## 同一个算例与比较标准

每个训练 Pod 请求 8 卡；一个 EP 有 8 个 Pod，即 64 卡；一个 FSDP 有 16 个 EP，即 128 个 Pod、1,024 卡；整任务有 10 个 FSDP，即 1,280 个 Pod、10,240 卡。物理层级从小到大为**节点 → 机框 → 超节点 → 参数面**；在本算例中，Pod、EP、FSDP、训练根依次映射到这四层。期望同时表达：根级全员 Gang、每个 EP 和 FSDP 的聚集边界、同一父实例下兄弟组的硬/软拓扑反亲和，以及与其他训练任务的 PodGroup 反亲和。

比较时必须分清三件事：**物理网络拓扑有多层**，不等于**训练组有多层**；Pod 数在一个域里是 8 的倍数，不等于这 8 个 Pod 有稳定的 EP 身份；队列准入/配额，不等于 Pod 或组的最终节点放置。各系统可以在这些层面分别很强，但不能混为一项“支持多级拓扑”。

| 维度 | Volcano：`subGroupPolicy + parent` 提案 | KAI-Scheduler | Koordinator | Kueue | kube-scheduler v1.37 |
| --- | --- | --- | --- | --- | --- |
| 逻辑组模型 | 单 PodGroup 中多级策略；Pod 标签键生成每层实例 | 单 PodGroup 中显式 `subGroups[]`，实例带 `parent` | 平铺 PodGroup；多个 PodGroup 可组成 GangGroup | Workload/PodSet；同构 PodSet 可按大小切片 | Workload 模板 + 运行时 CompositePodGroup/叶子 PodGroup 树 |
| 本例声明规模 | 2 条策略，运行时 170 个 SubGroup 实例 | 手写约 170 条 SubGroup；部分控制器可自动生成 | 1 个或少数 PodGroup；无稳定 EP/FSDP 组树 | 1 个 PodSet 的 128/8 两层切片规则 | 少量模板；运行时约 10 个 FSDP CompositePodGroup、160 个 EP PodGroup，另有根组 |
| Pod 归属 | 同一 Pod 带 `fsdp-id`、`ep-id`，形成祖先链 | Pod 通过标签加入一个命名叶子 SubGroup | Pod 加入 PodGroup，可带拓扑序号 | Job 控制器生成 PodSet/索引；TAS 提供域分配 | Pod `spec.schedulingGroup.podGroupName` 指向叶子 PodGroup |
| 每层 Gang | 根 `minMember`；策略实例 `subGroupSize`；有父时 `minSubGroups` 按父实例计数，均为提案语义 | 根/中间 `minSubGroup`，叶子 `minMember` | PodGroup `minMember` 与 GangGroup 协同 | Workload 准入与配额；切片大小是放置粒度，不是每层组 Gang | 叶子 `gang.minCount`；父组 `gang.minGroupCount` |
| 物理层级 | HyperNode 树；每层 SubGroup 聚集 | Topology CRD；各层 `topologyConstraint` | ClusterNetworkTopology；`MustGather`/`PreferGather` 与 `podCountMultiple` | Topology + ResourceFlavor；最多 3 层切片约束 | 每个组可用拓扑键要求同域，子候选域受父域限制 |
| 同父兄弟组反亲和 | 计划提供子组级 `required/preferred`，按真实占用域比较 | 官方多级文档展示同域聚集，未给出等价的兄弟组互斥 API | 官方网络拓扑文档未展示具名 EP/FSDP 兄弟组互斥 API | 有跨 Workload 拓扑 spreading；不是一个 Workload 内具名兄弟组互斥 | 可组合 Pod 级反亲和/扩散；官方组级 API 未展示等价的兄弟组互斥字段 |
| 队列与准入 | Volcano Queue，PodGroup 归队列；组树由 Volcano 调度器放置 | PodGroup `queue`，层级队列 | ElasticQuota/Koord-Queue 与 Coscheduling | LocalQueue → ClusterQueue，配额预留和 TAS 准入是核心 | 调度队列与组调度；不是 Kueue 式多租户配额准入系统 |

表中“未展示等价 API”只表示核对的官方公开接口没有直接声明**同一父组下具名子组之间互斥**；不能推出这些系统无法用 Pod 规则、控制器或自定义插件实现相近行为。上述比较依据：[KAI 多级文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)、[Koordinator Job 模型](https://koordinator.sh/docs/architecture/job)、[Kueue TAS](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/)、[Kubernetes Workload API](https://kubernetes.io/docs/concepts/workloads/workload-api/) 与 [CompositePodGroup 说明](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)。

## Volcano：复用现有 SubGroup 策略的提案

`SubGroupPolicySpec` 当前是**动态分组策略**：`labelSelector` 选 Pod，`matchLabelKeys` 的值组合决定实际 SubJob 身份，`subGroupSize` 是每个实际组的 Pod 门槛，`minSubGroups` 是策略族的最少组数。[当前 PodGroup API](../../staging/src/volcano.sh/apis/pkg/apis/scheduling/v1beta1/types.go)、[当前归组实现](../../pkg/scheduler/api/job_info.go)。只增加 `parent` 后，必须规定父策略键是子策略键的前缀，且一个 Pod 同时加入叶子及祖先；现有实现的“首个匹配策略 + 单值 `TaskToSubJob`”尚不支持这一点。

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: training-10240
spec:
  queue: train
  minMember: 1280
  networkTopology:
    mode: hard
    highestTierName: parameter-plane
  subGroupPolicy:
    - name: fsdp
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
      subGroupSize: 128
      minSubGroups: 10
      networkTopology:
        mode: hard
        highestTierName: supernode
    - name: ep
      parent: fsdp
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 8
      minSubGroups: 16  # 提议：对每一个 FSDP 实例分别计数
      networkTopology:
        mode: hard
        highestTierName: chassis
```

一个 Pod 带 `volcano.sh/fsdp-id: "3"`、`volcano.sh/ep-id: "7"` 时，属于 `fsdp=3/ep=7`。VCJob 控制器必须稳定地产生这两个值。旧的无 `parent` 策略保留原有平铺语义。上例只显示**层级和聚集**；子组兄弟硬/软反亲和需要另加父实例作用域的关系规则，现有 PodGroup 间反亲和则保留 `spec.topologyAffinity.podGroupAntiAffinity`。完整方案见[PodGroup API 设计](podgroup-group-tree-api.md)。

此设计的优势是**一个 PodGroup 和两条规则**就可描述大量同构实例，天然对接已有 VCJob partition 标签。风险是实例数和完整资源需求通常要等 Pod 出现才知道；`minSubGroups` 在有父策略时改变为“每个父实例的门槛”，必须条件化定义并验证；调度器仍需真正的祖先链、事务试放和组间关系检查。不能因外部 API 只多一个 `parent` 就估计调度器也是小改。

## KAI-Scheduler：一份 PodGroup 内显式列出多级 SubGroup

KAI 的根 PodGroup 和每个中间 SubGroup 可设 `minSubGroup`，叶子 SubGroup 设 `minMember`；每层可带 `topologyConstraint`，用 `parent` 形成层级。Pod 通过 `pod-group-name` 注解和 `kai.scheduler/subgroup-name` 标签加入**叶子**。下面只写一个 FSDP 与一个 EP 的结构示意，远非可直接提交的万卡完整清单：[KAI 官方多级示例](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)。

```yaml
apiVersion: scheduling.run.ai/v2alpha2
kind: PodGroup
metadata:
  name: training-10240
spec:
  queue: train
  minSubGroup: 10
  topologyConstraint:
    topology: cluster-topology
    requiredTopologyLevel: example.com/parameter-plane
  subGroups:
    - name: fsdp-0
      minSubGroup: 16
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/supernode
    - name: ep-0-0
      parent: fsdp-0
      minMember: 8
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/chassis
    # 还须列出其余 9 个 FSDP 和 159 个 EP
```

KAI 的优势是每个实例有明确名字，任意父子结构与每层完整子组 Gang 均直观。代价是本例需要在一份 PodGroup 中列出约 170 个 SubGroup 实例，除非工作负载控制器替用户展开。KAI 的 [Pod Grouper](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/developer/pod-grouper.md) 能自动为 JobSet 生成两层实例；[segment 模式](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md) 能按索引自动生成一层等大 SubGroup，但其公开说明列出的接入工作负载和层级有限。官方多级拓扑文档的 `requiredTopologyLevel`/`preferredTopologyLevel` 是**组内聚集**，不能直接等同于同层兄弟组硬/软反亲和。KAI PodGroup 自带 `queue`，官方还描述了[层级队列](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/developer/scheduler-concepts.md)。

## Koordinator：多层物理聚集与 GangGroup，缺少应用组树身份

Koordinator 的公开模型用多个平铺 PodGroup 构成 GangGroup，并用 PodGroup 注解 `network-topology-spec` 对 `SpineLayer`、`BlockLayer` 等物理层指定 `MustGather` 或 `PreferGather`。`podCountMultiple` 能使一个拓扑域的 Pod 数成为指定倍数。例如可让 EP 域人数按 8 取整，但这仍不能证明任意 8 个 Pod 是**同一个指定 EP**：[Koordinator Job 文档](https://koordinator.sh/docs/architecture/job)、[网络拓扑调度文档](https://koordinator.sh/docs/user-manuals/network-topology-aware-scheduling)。

```yaml
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: workers
  annotations:
    gang.scheduling.koordinator.sh/network-topology-spec: |
      {
        "gatherStrategy": [
          {
            "layer": "SpineLayer",
            "strategy": "MustGather"
          },
          {
            "layer": "BlockLayer",
            "strategy": "PreferGather",
            "podCountMultiple": 8
          }
        ]
      }
spec:
  minMember: 1280
```

Koordinator 的强项是聚集策略、GangGroup 级拓扑感知抢占、以及物理域容量计算。它还提供[层级 ElasticQuota](https://koordinator.sh/docs/user-manuals/capacity-scheduling)与 [Koord-Queue](https://koordinator.sh/docs/user-manuals/queue-management)；这些是多租户资源管理/排队，不能拿配额树充当 EP/FSDP 通信组树。当前官方示例没有给每个 EP/FSDP 一个稳定的父子组身份，也没有展示“同一 FSDP 的 EP 互斥、不同 FSDP 的 EP 各自计算”的直接 API。

## Kueue：队列准入与规则切片最强，组关系较弱

Kueue 的 `LocalQueue → ClusterQueue` 决定 Workload 何时获得配额；TAS 使用 `Topology` 和 `ResourceFlavor` 在准入时做物理容量匹配。多层 slice 注解可把一个 PodSet 按**外层 128、内层 8**切分，并分别要求每片落在对应拓扑域。下面是本例 Pod 模板的核心片段；它还需要集群侧配置 Queue、Topology、ResourceFlavor，且此片段不声明根级训练域：[Kueue TAS 概念](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/)、[运行示例](https://kueue.sigs.k8s.io/docs/tasks/run/topology_aware_scheduling/)。

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: training-10240
  labels:
    kueue.x-k8s.io/queue-name: train
spec:
  parallelism: 1280
  completions: 1280
  completionMode: Indexed
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-slice-required-topology-constraints: |
          [
            {
              "topology": "example.com/supernode",
              "size": 128
            },
            {
              "topology": "example.com/chassis",
              "size": 8
            }
          ]
    spec:
      restartPolicy: Never
      containers:
        - name: worker
          image: example.com/trainer:latest
          resources:
            requests:
              nvidia.com/gpu: 8
            limits:
              nvidia.com/gpu: 8
```

规则切片对**同构、等大的训练组**很紧凑；截至 2026 年 11 月的官方文档，多层切片是 Beta，`TASMultiLayerTopology` 默认开启，最多支持 3 个 slice 层级，内层大小须整除外层大小。[多层切片定义](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/#multi-layer-topology)。不过 slice 是按人数与索引形成的放置单位，不是带独立 Gang、角色与兄弟关系的命名组。Kueue 的 `podset-topology-spreading` 能在域上限制匹配的**已准入 Workload**份额，属于跨 Workload 分散规则；不能直接当作单个训练 Workload 内 16 个 EP 的兄弟反亲和。[Topology Spreading 官方定义](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/#topology-spreading)。Kueue 的准入与 Volcano 的队列/最终节点调度位于不同层，比较时应分别评估；Kueue 可以与其他调度器集成，而不是一一替代。

## kube-scheduler v1.37：原生多级组已出现，但对象模型不同

截至 Kubernetes v1.37，原生 `Workload`/`PodGroup` Gang 是 **Beta、默认关闭**；`CompositePodGroup` 多级组是 **Alpha、默认关闭**，还依赖拓扑感知工作负载调度等 feature gate。Pod 通过 `spec.schedulingGroup.podGroupName` 指向**叶子 PodGroup**，中间/根是独立的 CompositePodGroup；Workload 保存静态组模板，控制器创建运行时对象。[官方发布说明](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)、[Pod 归属说明](https://kubernetes.io/docs/concepts/workloads/pods/scheduling-group/)。

下面是把万卡结构套入官方模板形状的**示意**；模板不等于运行时组实例，控制器还须创建根组、10 个 FSDP CompositePodGroup、160 个 EP PodGroup，并让 1,280 个 Pod 引用正确叶子。`compositePodGroupTemplates` 最大深度 4，每个模板列表最多 8 项；示意只用各层一个可复用模板，不受“10 个实例 > 8 个模板”的直接限制。[Workload API 的模板与限制](https://kubernetes.io/docs/concepts/workloads/workload-api/)、[KEP-6012 的模板/实例分离图](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)。

```yaml
apiVersion: scheduling.k8s.io/v1beta1
kind: Workload
metadata:
  name: training-10240
spec:
  compositePodGroupTemplates:
    - name: training
      schedulingPolicy:
        gang:
          minGroupCount: 10
      schedulingConstraints:
        topology:
          - key: example.com/parameter-plane
      compositePodGroupTemplates:
        - name: fsdp
          schedulingPolicy:
            gang:
              minGroupCount: 16
          schedulingConstraints:
            topology:
              - key: example.com/supernode
          podGroupTemplates:
            - name: ep
              schedulingPolicy:
                gang:
                  minCount: 8
              schedulingConstraints:
                topology:
                  - key: example.com/chassis
```

原生模型的优势是组级 Gang、拓扑、抢占/扰动语义由 kube-scheduler 统一维护，且用户侧模板与运行时状态分离。它把叶子 PodGroup 与非叶子 CompositePodGroup 视为不同概念，避免“一个类型同时代表 Pod 集合和组集合”；[KEP 明确讨论并否定了递归扩展单个 PodGroup 类型的方案](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)。代价是运行时组对象多、控制器须创建并维护完整父引用，而且 Alpha 调度器对子组按固定顺序贪心试放，**不回溯兄弟组**，异构资源竞争时可能漏掉可行解；这是 [KEP 明确记录的限制](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)。当前官方组级拓扑约束主要是 **同域聚集**；Pod 级亲和/反亲和或扩散可以组合使用，但没有看到与本文“父实例作用域、以完整子组占用域为单位比较”的同等组级接口。[拓扑感知 Workload 调度](https://kubernetes.io/docs/concepts/workloads/workload-api/topology-aware-scheduling/)。

## 对 Volcano API 选择的影响

1. **不要把“支持多级”作为唯一差异。** KAI 与 kube-scheduler 已有多级组；应明确我们的差异是对现有 `subGroupPolicy` 的兼容、规则压缩的 PodGroup 声明、HyperNode 占用域级的兄弟组硬/软关系。
2. **将组定义和组实例分开。** 一个 `parent` 指向父策略名仍不足以确定父实例，必须规定父键是子键前缀、同一 Pod 的祖先链、重复实例键、标签缺失/冲突时的处理。万卡场景应能从固定 `fsdp-id`/`ep-id` 直接重建稳定实例。
3. **单独定义组数门槛。** 现有 `minSubGroups` 是策略族全局门槛；在带 `parent` 的策略上改成每父实例门槛需明确兼容规则。不要把 10、16、128、8 都塞进一个含糊的 `minMember`。
4. **反亲和应是组关系，不是 Pod 数扩散。** 硬反亲和比较同一父实例的不同孩子在指定 HyperNode tier 的实际占用域集合；软反亲和只给已满足硬约束的候选布局打分。根级现有 PodGroup 间反亲和保持独立作用域。
5. **控制调度复杂度。** 借鉴 Kueue 的大小/整除预校验、Kubernetes 的深度和展开规模限制、KAI 的组级就绪语义。对于全同构完整 Gang，可优先走容量汇总与确定性分配；对带兄弟反亲和的组需要域分配/匹配及有预算的回溯。原生 Kubernetes KEP 的无回溯限制提示我们不能把“贪心失败”误报成数学上无解。

原生 Kubernetes 官方已经公开把 [CompositePodGroup/TAS 后续成熟、与 Kueue 对接](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)列为规划。对 Volcano 来说，设计长期接口时应保留将 VCJob 组树转换到标准 Workload/CompositePodGroup 或继续由 Volcano 调度器执行的可能性；这属于架构推论，并非当前已可无损转换，尤其是我们提议的子组间反亲和目前缺少标准组级对等字段。
