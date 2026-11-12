# 多级训练拓扑：kube-scheduler、KAI-Scheduler 与 Volcano 方案对比

> 调研基准：2026 年 11 月 11 日。Kubernetes 以 v1.37 官方说明和 KEP-6012 为准；KAI-Scheduler 以官方多级拓扑、Topology CRD、分段放置及 Pod Grouper 文档为准。本文的 Volcano `workloadTopology` 是[设计草案](vcjob-topology-members-api.md)，**尚未实现**。示例中的 `example.com/*` 网络标签和镜像仅供说明，须由集群和训练镜像实际提供。

本文统一采用用户给定的物理层级：**节点 → 机框 → 超节点 → 参数面**。图按从大域到叶节点的方向画为**参数面 → 超节点 → 机框 → 节点**；万卡算例将训练根、FSDP、EP、worker 依次映射到这四层。竞争产品的官方文档使用过 zone、block、rack 等通用标签；下方 YAML 保留其 API 结构，但将示意标签替换为本算例的物理层级，不能视为官方原样清单。

![三种多级训练拓扑方案的用户声明、运行时组树、逻辑树到物理树映射及调度差异](images/workload-topology/13-principle-summary.svg)

## 1. 先区分 Kubernetes 的两代能力

传统 kube-scheduler 的 `podAffinity`、`podAntiAffinity` 和 `topologySpreadConstraints` 都写在 **Pod 模板**上，表达 Pod 与其他 Pod 的关系或各拓扑域中的数量偏斜。它们本身不建立“训练任务 → FSDP → EP → Pod”的组树，也不提供各层 Gang 门槛。Kubernetes v1.37 另外推出了 [Workload-Aware Scheduling](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)：Workload/PodGroup 与 Gang 升为 **Beta，但默认关闭**；层级 `CompositePodGroup` 和多级拓扑感知仍是 **Alpha，也默认关闭**。所以说“kube-scheduler 没有多级组调度”已不准确，但把它当成默认可用的成熟能力同样不准确。

传统写法的一个可提交示例是按机框分散四个 worker；`maxSkew: 1` 控制每个机框的副本数差。它解决的是**分散**，不是每 2 个 Pod 组成一个不可拆的 EP：

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: workers
spec:
  serviceName: workers
  replicas: 4
  selector:
    matchLabels:
      app: workers
  template:
    metadata:
      labels:
        app: workers
    spec:
      terminationGracePeriodSeconds: 10
      topologySpreadConstraints:
        - maxSkew: 1
          topologyKey: example.com/chassis
          whenUnsatisfiable: DoNotSchedule
          labelSelector:
            matchLabels:
              app: workers
      containers:
        - name: trainer
          image: example.com/trainer:latest
          command:
            - "sh"
            - "-c"
            - "sleep 3600"
```

若再加 `podAffinity` 或 `podAntiAffinity`，它们仍以 Pod 标签和拓扑键匹配；需由上层控制器给不同 EP/FSDP Pod 打稳定的实例标签，且无法仅凭这些规则得到多级 Gang。官方说明见 [Pod 分配到节点](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/) 和 [Pod 拓扑分布约束](https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/)。

## 2. kube-scheduler v1.37：Workload 模板树与运行时对象树

### 2.1 对象职责和开关

`Workload.spec.compositePodGroupTemplates[]` 是**静态调度模板**；模板可递归包含 `compositePodGroupTemplates[]` 和 `podGroupTemplates[]`。非叶运行时对象是 `CompositePodGroup`（CPG），叶子是 `PodGroup`（PG）；两者用 `parentCompositePodGroupName` 形成树，用 `workloadRef` 回指模板。Pod 通过 `spec.schedulingGroup.podGroupName` 加入叶 PG。业务控制器负责从训练对象创建 Workload、各个 CPG/PG 实例和 Pod；**单独创建 Workload 不会生成训练 Pod，也没有通用的 `replicas` 展开字段**。上层训练 API 如何给出副本数，由对应控制器设计。[官方示例](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)展示了静态模板和控制器生成的运行时对象；[KEP-6012](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)解释了控制器职责和校验。

根 CPG 的 `schedulingPolicy.gang.minGroupCount` 统计**直接子组**；叶 PG 的 `schedulingPolicy.gang.minCount` 统计 **Pod**。`schedulingConstraints.topology[].key` 表示本组成员须落入同一个该级拓扑域；父域先定，子域只能在父域内选。每组当前最多一个 topology 约束。要启用下面的层级示例，至少要启用 `GenericWorkload`、`CompositePodGroup` 和 `TopologyAwareWorkloadScheduling`，并使 `scheduling.k8s.io/v1alpha3` API 可用；具体组件开关以[官方启用说明](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)为准。

### 2.2 根据官方两级示例改写：参数面中的 worker 和 driver

下面 Workload 沿用 Kubernetes 官方 zone/rack 示例的 API 结构，改用本算例的参数面/机框标签。根要求两个子 PG 均可调度，worker 至少 8 Pod、driver 至少 1 Pod；两个叶组都在所选参数面内各自选择机框，**不要求它们在同一机框，也不要求不同机框**。

```yaml
apiVersion: scheduling.k8s.io/v1beta1
kind: Workload
metadata:
  name: training-workload
  namespace: train
spec:
  compositePodGroupTemplates:
    - name: root
      schedulingPolicy:
        gang:
          minGroupCount: 2
      schedulingConstraints:
        topology:
          - key: example.com/parameter-plane
      podGroupTemplates:
        - name: workers
          schedulingPolicy:
            gang:
              minCount: 8
          schedulingConstraints:
            topology:
              - key: example.com/chassis
        - name: driver
          schedulingPolicy:
            gang:
              minCount: 1
          schedulingConstraints:
            topology:
              - key: example.com/chassis
```

业务控制器至少要据此生成以下对象；这里展示根和一个叶 PG，另一个 `training-driver` PG 同样指向根，`templateName: driver`、`minCount: 1`：

```yaml
apiVersion: scheduling.k8s.io/v1alpha3
kind: CompositePodGroup
metadata:
  name: training-root
  namespace: train
spec:
  workloadRef:
    workloadName: training-workload
    templateName: root
  schedulingPolicy:
    gang:
      minGroupCount: 2
  schedulingConstraints:
    topology:
      - key: example.com/parameter-plane
---
apiVersion: scheduling.k8s.io/v1beta1
kind: PodGroup
metadata:
  name: training-workers
  namespace: train
spec:
  parentCompositePodGroupName: training-root
  workloadRef:
    workloadName: training-workload
    templateName: workers
  schedulingPolicy:
    gang:
      minCount: 8
  schedulingConstraints:
    topology:
      - key: example.com/chassis
---
apiVersion: v1
kind: Pod
metadata:
  name: training-worker-0
  namespace: train
spec:
  schedulingGroup:
    podGroupName: training-workers
  restartPolicy: Never
  containers:
    - name: trainer
      image: example.com/trainer:latest
```

上面运行时片段**不是一份完整可启动的九 Pod 清单**：还须生成 driver PG、至少 8 个 worker Pod 和 1 个 driver Pod。它刻意展示模板、实例和 Pod 之间的引用边界。

![Kubernetes Workload 模板树、运行时对象树及 Pod 归属](images/workload-topology/10-kube-workload-tree.svg)

### 2.3 扩展到 FSDP / EP / Pod 三层

从官方结构直接递归可以得到以下**调度模板**。假设每 Pod 8 GPU，则 EP 有 8 Pod/64 GPU，FSDP 有 16 EP/1,024 GPU，根有 10 FSDP/10,240 GPU。`minGroupCount` 是实例组数量门槛，**不是模板副本声明**。

```yaml
apiVersion: scheduling.k8s.io/v1beta1
kind: Workload
metadata:
  name: train-10240
  namespace: train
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

若业务控制器支持该训练形态，还须创建 **1 个根 CPG、10 个 FSDP CPG、160 个 EP PG 和 1,280 个 worker Pod**；同一个模板可由控制器用于多个运行时组实例，运行时对象有各自的父引用。Kubernetes 原生 `batch/v1 Job.spec.scheduling` 在 v1.37 能让**一个 Job**使用 Gang/拓扑约束，但其控制器生成的是平铺 Workload + PG，不会从上面模板自动生成 FSDP/EP 组树；层级训练需要对应的高阶控制器集成。这是 API/控制器职责的差异，不应把模板 YAML 当成完整训练作业。官方 [Job 集成说明](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/) 和 [KEP 对象生命周期](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)可供核对。

KEP-6012 给当前模板树设 **最多 4 层、每个模板列表最多 8 项**的安全限制。这里每层只有一个*模板项*，故“10 个 FSDP 实例”不等于在模板列表写 10 项；但能否建立所需运行时实例仍取决于业务控制器。调度器使用根组入队、递归试放和父域约束子域的方式；同一父候选域内兄弟组按顺序尝试，**不做跨兄弟回溯**，因此紧张资源下可能错过可行解。KEP 明确把非贪心放置和回溯作为后续可优化点，并未给出万卡规模的保证性性能数字。[限制与算法原文](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)。

## 3. KAI-Scheduler：一个 PodGroup 内的显式 SubGroup 树

### 3.1 物理拓扑和逻辑树

KAI 的物理树由 `Topology` CRD 中按顺序排列的节点标签构成。这里假设节点带有参数面、超节点、机框和 hostname 标签，超节点处于参数面之下，机框处于超节点之下；标签值和物理包含关系由集群运维保证：

```yaml
apiVersion: kai.scheduler/v1alpha1
kind: Topology
metadata:
  name: cluster-topology
spec:
  levels:
    - nodeLabel: example.com/parameter-plane
    - nodeLabel: example.com/supernode
    - nodeLabel: example.com/chassis
    - nodeLabel: kubernetes.io/hostname
```

一个 `scheduling.run.ai/v2alpha2 PodGroup` 内，根 `minSubGroup` 检查直属子组数，中间 SubGroup 的 `minSubGroup` 检查其直属子组数，叶 SubGroup 的 `minMember` 检查 Pod 数。`subGroups[].parent` 是显式的实例父引用；不写 parent 表示根的直属子组。`topologyConstraint.topology` 引用物理 Topology CR，`requiredTopologyLevel` 是硬同域，`preferredTopologyLevel` 是软偏好。Pod 用 `pod-group-name` 注解指向 PG，用 `kai.scheduler/subgroup-name` 标签指向**叶子** SubGroup。字段及语义见 [KAI 多级拓扑文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md) 和 [Topology 文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/README.md)。

以下是**完整的小型 2 FSDP × 2 EP × 2 worker** 组树，共 8 Pod。各个 EP 的 2 个 Pod 都要有各自的叶子标签；为避免重复，下方只列一个 Pod 样本。

```yaml
apiVersion: scheduling.run.ai/v2alpha2
kind: PodGroup
metadata:
  name: train-2x2
  namespace: train
spec:
  queue: train
  minSubGroup: 2
  topologyConstraint:
    topology: cluster-topology
    requiredTopologyLevel: example.com/parameter-plane
  subGroups:
    - name: fsdp-0
      minSubGroup: 2
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/supernode
    - name: fsdp-1
      minSubGroup: 2
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/supernode
    - name: fsdp-0-ep-0
      parent: fsdp-0
      minMember: 2
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/chassis
    - name: fsdp-0-ep-1
      parent: fsdp-0
      minMember: 2
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/chassis
    - name: fsdp-1-ep-0
      parent: fsdp-1
      minMember: 2
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/chassis
    - name: fsdp-1-ep-1
      parent: fsdp-1
      minMember: 2
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/chassis
---
apiVersion: v1
kind: Pod
metadata:
  name: worker-0
  namespace: train
  annotations:
    pod-group-name: train-2x2
    kai.scheduler/skip-podgrouper: "true"
  labels:
    kai.scheduler/subgroup-name: fsdp-0-ep-0
spec:
  schedulerName: kai-scheduler
  restartPolicy: Never
  containers:
    - name: trainer
      image: example.com/trainer:latest
```

Pod Grouper 默认可依据工作负载识别并创建 PG；**显式创建 PG** 时，需要通过 `kai.scheduler/skip-podgrouper: "true"`（可放在 Pod 或可读取的 owner 链上）阻止它改写 Pod 的 PG/SubGroup 归属，具体见 [KAI Pod Grouper 文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/developer/pod-grouper.md)。这份 YAML 只列出 1/8 个 Pod，不能单独满足 Gang。实际 schedulerName 应以部署配置为准。

![KAI Topology 物理树与一个 PodGroup 中的 SubGroup 逻辑树](images/workload-topology/11-kai-subgroup-tree.svg)

对于 10,240 GPU 形态，若沿用上面的**显式树**，要在一个 PG 的 `subGroups[]` 中列出 10 个 FSDP 实例和 160 个 EP 实例，即 **170 条 SubGroup 条目**，并创建 1,280 个 worker Pod。根 `minSubGroup: 10`、每个 FSDP `minSubGroup: 16`、每个 EP `minMember: 8`。KAI 的字段表达能力可以覆盖这棵树；公开文档没有给出这种万卡对象规模的性能承诺，所以不能从 API 可表达性推断调度吞吐。

### 3.2 KAI 的便捷入口：按固定大小自动分段

KAI 还提供针对特定上层工作负载的 `segment-size` 注解。下面沿用官方 PyTorchJob 示例的结构，改写为“一个参数面内，worker 每 4 Pod 同机框”；Pod Grouper 按稳定的副本索引 `floor(index / 4)` 生成 4 个段子组。它能减少**同构、单层分段**的用户 YAML；目前官方列出的支持对象是 PyTorchJob 的 Worker 和 LeaderWorkerSet，不等价于自动构造任意 FSDP→EP 多层树。[KAI 分段放置文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md)。

```yaml
apiVersion: kubeflow.org/v1
kind: PyTorchJob
metadata:
  name: pytorch-segmented
  annotations:
    kai.scheduler/topology: cluster-topology
    kai.scheduler/topology-required-placement: example.com/parameter-plane
spec:
  pytorchReplicaSpecs:
    Master:
      replicas: 1
      template:
        spec:
          containers:
            - name: pytorch
              image: "pytorch/pytorch:latest"
    Worker:
      replicas: 16
      template:
        metadata:
          annotations:
            kai.scheduler/segment-size: "4"
            kai.scheduler/segment-topology-required-placement: example.com/chassis
        spec:
          containers:
            - name: pytorch
              image: "pytorch/pytorch:latest"
```

此示例依赖已安装的 PyTorchJob CRD、KAI Pod Grouper 和物理 Topology。一个 `segment-size` 只能定义当前 Worker 副本集合的固定段边界；如要同时表达“每 64 GPU 一 EP、每 1,024 GPU 一 FSDP”，仍需更高层控制器生成显式多级 SubGroup 树，或增加新的专门入口。KAI 文档指出，Pod 索引与训练进程运行时 rank 不必相同，动态重排 rank 时要单独处理映射。

## 4. 与拟议 Volcano API 的逐项比较

![三种系统的用户声明、运行时对象和调度边界](images/workload-topology/09-competitor-architecture.svg)

![万卡训练在三种方案中的声明大小与运行时展开](images/workload-topology/12-scale-comparison.svg)

| 维度 | kube-scheduler v1.37 CPG | KAI-Scheduler 显式多级 SubGroup | 拟议 Volcano VCJob + PG |
| --- | --- | --- | --- |
| 用户主要入口 | 业务训练 API；控制器转 Workload 模板树；原生 Job 的内建集成目前是平铺 PG | 直接 PG，或由 Pod Grouper 对已支持对象生成；多级显式树可由上层控制器生成 | VCJob `spec.workloadTopology[]` 平铺单元定义，`members` 引用 Task/单元 |
| 逻辑层级 | Workload 中递归模板树；运行时 CPG/PG 对象树 | 一个 PG 内平铺 `subGroups[]`，`parent` 连接实例树 | VCJob 平铺单元定义树；转换成一个 PG 内 `subGroupPolicy[].parent` |
| 数量声明 | Workload 模板只描述策略；训练副本数留给业务控制器 | 显式多级 PG 列出实例；分段入口支持固定段大小的自动展开 | `members[].replicas` 表示每父实例目标数量；Job 控制器统一展开 |
| Gang 单位 | CPG `minGroupCount` 计直接子组；PG `minCount` 计 Pod | 根/中间 `minSubGroup` 计子组；叶 `minMember` 计 Pod | `members[].minAvailable` 计完整子实例；`gang.minAvailable` 计后代 Pod，转换后由 PG 组树检查 |
| 物理拓扑 | 节点标签 `topology[].key`；父域限制子域；当前每组最多一个键 | 独立 Topology CRD 的有序 `nodeLabel`；SubGroup 指定 required/preferred level | HyperNode 物理树；每个单元的 `networkTopology` 转换为 PG 策略 |
| 层数/列表限制 | KEP 中最多 4 层，模板列表每处最多 8 项 | 查阅的官方文档未给出对应统一层数上限；具体准入/性能仍需实测 | 设计上使用同一平铺结构支持 3、4 或更深；实现时须设资源预算与深度防护 |
| 万卡实例对象 | 1 根 CPG + 10 FSDP CPG + 160 EP PG + 1,280 Pod | 1 PG，内含 170 个显式 SubGroup 条目 + 1,280 Pod | 1 VCJob 的 3 个单元定义和 1 Task 模板；1 PG 的 2 个策略定义 + 1 Task 叶策略；1,280 Pod 带路径标签 |
| 用户 API 的代价 | 需业务控制器集成；静态模板与运行时对象分离清楚 | 直接 PG 显式实例冗长；分段入口简洁但覆盖有限 | 用户数量表达紧凑；Job 控制器、准入和调度器需要新增转换/展开逻辑 |
| 成熟度 | 平铺 WAS Beta；CPG/TAS Alpha，均默认关闭 | 官方文档已有多级 SubGroup 和分段能力；部署版本需核对 | 设计草案，尚未实现 |

上表的 **3 个 Volcano 单元定义**是 `training`、`fsdp`、`ep`；“2 个策略定义 + 1 Task 叶策略”分别是 `u.fsdp`、`u.ep` 和 `t.worker`，而不是只存在 3 个运行时实例。一个策略会依据 Pod 路径标签对应多个实际实例。详情见[万卡 VCJob 与 PodGroup 成对 YAML](vcjob-topology-members-examples.md)。这也说明本方案与 KAI 的**显式实例列表**、Kubernetes 的**每实例独立对象**具有不同的控制面规模，需用压测确认 cache、匹配和调度内存成本。

## 5. 已公开的演进方向与边界

Kubernetes 官方将 **Workload/PodGroup GA**、**CPG/TAS Beta**、控制器集成能力完善，以及与 JobSet、Kueue 的进一步集成列为 v1.38 方向；这是[2026 年 9 月官方文章中的计划](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)，不是本文调研时已经交付的状态。KEP-6012 同时保留以后增加深度/宽度上限、改进贪心或引入有界回溯的空间，但没有承诺具体交付版本或万卡吞吐。

KAI 官方已提供两种并行入口：通用的**显式多级 SubGroup 树**和面向 PyTorchJob Worker / LeaderWorkerSet 的**自动分段**。公开的分段说明没有宣布任意深度 `segment-size` 链或覆盖所有训练 CRD；将它推广到 EP/FSDP 两级自动建树是可讨论的演进方向，属于本文推论，不能当作现有产品能力。[多级树](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)、[分段文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md)。

## 6. 对 Volcano 方案的直接启示

1. **保留用户层数量语义。**Kubernetes 把副本展开留给业务控制器；KAI 的通用多级 PG 直接列实例。VCJob 既然本来承担 Task 目标副本，就适合把 `members[].replicas` 放在用户层，避免用户手写 170 个实例。
2. **把“定义”和“实例”分开。**Kubernetes 的 Workload/运行时组树证明这是有效边界。Volcano 可用少量策略定义 + Pod 路径标签表达多实例，但必须验证每个实例的 Gang、拓扑和回滚都独立计算，不能把同名 EP 跨 FSDP 混组。
3. **限制和指标要提前设计。**Kubernetes 明确限制模板深度和列表宽度，并承认贪心不回溯的次优性；Volcano 即使 API 不把深度固定为 4，也应在准入侧提供可配置深度、展开实例数、Pod 数和调度预算上限，在调度侧记录候选域数、递归节点数、回滚数、耗时与失败原因。
4. **分段能力可作为高频快捷语法，但不应取代通用树。**KAI 的 `segment-size` 对同构 Worker 很友好，却无法独立覆盖 EP/FSDP 两层或混合 Task；VCJob 通用 `members` 结构先满足完整表达，未来再由框架插件生成等价树。
5. **不要从 API 形态推断性能。**三种方案最终都要在 1,280 Pod 和多级物理域上做试放。对象数量、层级深度、候选域数、硬/软约束和资源紧张程度共同决定耗时；性能结论必须来自等价负载压测。

## 资料

- [Kubernetes v1.37 Workload-Aware Scheduling 官方说明](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)
- [KEP-6012：CompositePodGroup API、限制与调度算法](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)
- [Kubernetes Pod 亲和/反亲和](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/)；[Pod 拓扑分布约束](https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/)
- [KAI 多级拓扑和 SubGroup 示例](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)；[Topology CRD](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/README.md)
- [KAI 固定段放置](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md)；[Pod Grouper 与外部 PG](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/developer/pod-grouper.md)
