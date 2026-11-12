# Volcano Job 多级工作负载拓扑 API：竞品对照与设计提案

> 状态：竞品分析与**早期 VCJob API 对照稿**。本文的 `spec.workload.groups + taskTemplates` 以及后续的 `spec.groups[]`、`tasks[].group` 都是历史候选；当前设计见[`spec.workloadTopology[]` 主文档](vcjob-topology-members-api.md)。现有 `spec.tasks[]` 与旧 `partitionPolicy` 保持兼容，VCJob 不增加亲和/反亲和字段。下文旧 YAML 不是实施目标。PodGroup 层级 API 已确定采用现有 `spec.subGroupPolicy[].parent`，见[字段契约](podgroup-group-tree-api.md)。竞品能力依据截至 2026 年 11 月 10 日核对的官方文档；标为“建议”的演进方向是本文的分析，不代表对方项目的公开路线图。PodGroup 子组间软/硬亲和、反亲和及现有 PodGroup 反亲和的集成见[补充设计](hierarchical-group-topology-affinity.md)，目标方案与固定父 partition 方案的历史比较见[两方案对照](hierarchical-topology-two-track-plan.md)。**补充核对**：Kubernetes v1.37 已提供 Beta 的原生 Workload/PodGroup Gang 和 Alpha 的 CompositePodGroup 多级组；截至 2026 年 11 月 11 日的对照、Kueue 与 Koordinator 队列边界见[PodGroup 竞品比较](podgroup-parent-competitor-comparison.md)。

## 问题、术语与算例

Volcano 的 HyperNode 描述物理网络拓扑树，而现有 Volcano Job 主要通过 Job 和 Task 的 partition/SubGroup 表达调度边界。一个 Task 只有一份 <code>partitionPolicy</code>，partition 没有父 partition，无法在同一个 Job 中同时声明逐层嵌套的 FSDP 与 EP 边界。现有实现入口包括 [Job API](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go)、[调度器的 JobInfo 与 SubJobInfo](../../pkg/scheduler/api/job_info.go) 和 [allocateForJob](../../pkg/scheduler/actions/allocate/allocate.go)。

全文使用同一算例：每个训练 Pod 使用 8 张 GPU；每个 EP 组有 8 个 Pod，即 64 张 GPU；每个 FSDP 组有 16 个 EP 组，即 1,024 张 GPU；整个任务有 10 个 FSDP 组，即 1,280 个 Pod、10,240 张 GPU。逻辑关系是“任务 → FSDP → EP → Pod”，物理关系是 HyperNode 或其他物理拓扑树。下文出现的 <code>example.com/*</code> 拓扑键和 Volcano tier 编号均为示意，提交前必须替换为集群真实配置。

需要区分三类“组”：

| 概念 | 回答的问题 | 本例 |
| --- | --- | --- |
| Pod 角色或模板 | Pod 运行什么程序、请求什么资源？ | GPU worker；可另有 CPU launcher |
| 应用通信组 | 哪些 Pod 一起进行高频通信或一起满足 Gang？ | 10 个 FSDP 组，每组 16 个 EP 组 |
| 物理拓扑域 | 这些 Pod 应落在什么网络范围？ | HyperNode、机柜、block、spine 等 |

EP 和 FSDP 是通信与放置层级，不必被建模为两种 Pod 角色。一个 worker 模板可以重复出现在所有 EP 中；若训练框架需要 master、launcher、parameter server 等角色，再增加相应模板。

## 竞品概览

| 系统 | 用户主要定义对象 | 逻辑组层级 | 万卡算例的直接表达能力 |
| --- | --- | --- | --- |
| KAI Scheduler | 工作负载控制器的 Pod，加上 PodGroup/SubGroup | PodGroup 中可显式建立任意层 SubGroup；Pod 只加入叶子 | 能表达完整层级和逐层拓扑；显式 API 需要列出 10 个 FSDP 与 160 个 EP 实例，或由工具生成 |
| Koordinator | PodGroup、平铺的 GangGroup、物理 ClusterNetworkTopology | 多个 PodGroup 协同；物理拓扑可多层 | 可按物理层聚集和要求 Pod 数倍数，但没有公开的递归 EP/FSDP 组身份 |
| JobSet | ReplicatedJob → Job 副本 → Pod | 工作负载生成层有固定层级；当前 alpha 调度 API 在互斥粒度间选择 | 可用 10 个 Job 副本各放 128 个 Pod，约束 FSDP；不能再原生声明内部 16 个 EP 组及同时保留全局父 Gang |
| Kueue TAS | Job/JobSet 产生的 PodSet，及 PodSet 切片 | 规则切片最多三层，按大小而非命名的组节点 | 很适合 1,280 → 128 → 8 的规则切片；没有每层独立的应用组 Gang |
| kube-scheduler v1.37 | Workload 模板、运行时 CompositePodGroup 与叶子 PodGroup | 原生多级组树；Alpha，默认关闭，模板深度最多 4 层 | 可通过控制器创建 10 个 FSDP 与 160 个 EP 运行时组并做每层 Gang/同域拓扑；尚无本文所需的组级兄弟反亲和 |
| Kubeflow Trainer v2 | TrainJob、TrainingRuntime、JobSet 模板 | TrainJob/ReplicatedJob/Job 三种可选调度粒度，当前不能叠加 | 可声明训练节点与 Pod 模板；当前调度 API 不直接描述完整 EP/FSDP 树 |
| KubeRay | RayCluster 的 head 与多个 workerGroup | 角色分组，不是递归的训练通信组 | 可建 1,280 个同构 worker Pod；EP/FSDP 关系需交由其他机制 |
| Slurm | Job/异构组件及管理员配置的网络拓扑 | 物理树；部分拓扑插件支持单一大小的 segment | 能优化整任务或一层规则 segment 的放置；不能直接提交逐层命名的 EP/FSDP 树 |

### KAI Scheduler：最接近的调度层参照

**定义方式。** 集群管理员用 <code>Topology</code> 定义有序物理层级；用户或控制器用 <code>scheduling.run.ai/v2alpha2</code> 的 PodGroup 定义逻辑树。根 PodGroup 使用 <code>minSubGroup</code> 表示需要多少个直接子组；中间 SubGroup 可用 <code>parent</code> 与 <code>minSubGroup</code>；叶子用 <code>minMember</code> 表示需要多少个 Pod。根与每个 SubGroup 都可带 <code>topologyConstraint</code>。Pod 通过 <code>pod-group-name</code> 注解和 <code>kai.scheduler/subgroup-name</code> 标签加入某个叶子，不能直接加入中间组。[官方多级拓扑说明](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)、[物理 Topology 说明](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/README.md)。

物理拓扑独立定义，按从粗到细的顺序列出节点标签：

~~~yaml
apiVersion: kai.scheduler/v1alpha1
kind: Topology
metadata:
  name: cluster-topology
spec:
  levels:
    - nodeLabel: example.com/large-domain
    - nodeLabel: example.com/fsdp-domain
    - nodeLabel: example.com/ep-domain
    - nodeLabel: kubernetes.io/hostname
~~~

下面将官方字段应用到本算例。代码只展开第一个 FSDP 和第一个 EP，其余同型实例需继续列出；这是可读性裁剪，不是一份完整可提交的万卡清单。

~~~yaml
apiVersion: scheduling.run.ai/v2alpha2
kind: PodGroup
metadata:
  name: training
spec:
  queue: train
  minSubGroup: 10
  topologyConstraint:
    topology: cluster-topology
    requiredTopologyLevel: example.com/large-domain
  subGroups:
    - name: fsdp-0
      minSubGroup: 16
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/fsdp-domain
    - name: ep-0-0
      parent: fsdp-0
      minMember: 8
      topologyConstraint:
        topology: cluster-topology
        requiredTopologyLevel: example.com/ep-domain
    # 还需列出 fsdp-1 至 fsdp-9，以及总计 160 个 EP 叶子组
---
apiVersion: v1
kind: Pod
metadata:
  name: worker-0
  annotations:
    pod-group-name: training
  labels:
    kai.scheduler/subgroup-name: ep-0-0
    kai.scheduler/skip-podgrouper: "true"
spec:
  schedulerName: kai-scheduler
  containers:
    - name: trainer
      image: example.com/trainer:latest
      resources:
        limits:
          nvidia.com/gpu: 8
~~~

**自动生成与边界。** KAI 的 Pod Grouper 能为 JobSet 生成“根 → ReplicatedJob 组 → Job 副本组”的两层 SubGroup；文档明确说 JobSet 根和叶子可带拓扑约束，而中间父组不带拓扑约束。PyTorchJob 与 LeaderWorkerSet 可通过 Pod 模板上的 <code>kai.scheduler/segment-size</code> 自动切出一层等长叶子组，Pod 序号按 <code>floor(index / segment-size)</code> 归组。它们让简单场景更省事，但不能直接把本例的所有 FSDP 和 EP 约束写成一个可复用的树模板。外部控制器若自行创建 PodGroup，还须显式管理 Pod 的 PodGroup/叶子归属，并在 Pod 或其上级可读取对象上设置 <code>kai.scheduler/skip-podgrouper: "true"</code>，避免自动 Pod Grouper 改写归属。[Pod Grouper 文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/developer/pod-grouper.md)、[segment 文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md)。

**演进启示（本文建议）。** Volcano 不应再把“调度器能识别多级组”当作独有能力。应重点解决 VCJob 用户侧的重复声明：用组模板与相对副本数把 10 + 160 个实例折叠成 10 × 16，再由控制器生成 Pod、叶子路径和 PodGroup。KAI 的 <code>minSubGroup</code> 也表明，仅有“后代 Pod 最少数量”不够；还要定义“至少多少个完整直接子组”这一 Gang 条件。

### Koordinator：多层物理域与平铺的 GangGroup

**定义方式。** 管理员用 <code>ClusterNetworkTopology</code> 指定物理层，例如 SpineLayer → BlockLayer → NodeTopologyLayer。每种 Pod 角色可以属于一个 <code>scheduling.sigs.k8s.io/v1alpha1</code> PodGroup，各 PodGroup 各有 <code>minMember</code>。若 master 和 worker 需要协同，在每个 PodGroup 写相同的 <code>gang.scheduling.koordinator.sh/groups</code> 注解，形成 GangGroup。<code>network-topology-spec</code> 注解按物理层设置 <code>MustGather</code> 或 <code>PreferGather</code>，还可在一层设置 <code>podCountMultiple</code>；Pod 可携带 <code>network-topology-index</code>。[Job 模型](https://koordinator.sh/docs/architecture/job)、[网络拓扑调度指南](https://koordinator.sh/docs/next/user-manuals/network-topology-aware-scheduling)。

物理层可以这样声明；本例逻辑上的 FSDP/EP 是否映射到 Spine/Block，仍由集群真实容量与网络设计决定：

~~~yaml
apiVersion: scheduling.koordinator.sh/v1alpha1
kind: ClusterNetworkTopology
metadata:
  name: default
spec:
  networkTopologySpec:
    - labelKey: [example.com/spine]
      topologyLayer: SpineLayer
    - labelKey: [example.com/block]
      parentTopologyLayer: SpineLayer
      topologyLayer: BlockLayer
    - parentTopologyLayer: BlockLayer
      topologyLayer: NodeTopologyLayer
~~~

下例只展示 1,280 个 worker 所在的单个 PodGroup。这里的 <code>podCountMultiple: 8</code> 仅要求每个 Block 中的 Pod 数是 8 的倍数；若另加一个 master 并组成 GangGroup，需重新检查包括 master 在内的 Pod 总数是否满足这一倍数约束，不能直接复用此示例。

~~~yaml
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: workers
  annotations:
    gang.scheduling.koordinator.sh/network-topology-spec: |
      {
        "gatherStrategy": [
          {"layer": "SpineLayer", "strategy": "MustGather"},
          {"layer": "BlockLayer", "strategy": "PreferGather", "podCountMultiple": 8}
        ]
      }
spec:
  minMember: 1280
---
apiVersion: v1
kind: Pod
metadata:
  name: worker-0
  labels:
    pod-group.scheduling.sigs.k8s.io: workers
  annotations:
    gang.scheduling.koordinator.sh/network-topology-index: "0"
spec:
  schedulerName: koord-scheduler
  containers:
    - name: trainer
      image: example.com/trainer:latest
      resources:
        limits:
          nvidia.com/gpu: 8
~~~

**边界。** 若需要把 master 和 worker 两个 PodGroup 组成 GangGroup，应在两个 PodGroup 上都写相同的 <code>gang.scheduling.koordinator.sh/groups: '["default/master","default/workers"]'</code>，并按官方要求保持相同的网络拓扑配置。物理拓扑树有多层，不等于应用通信组也有多层。<code>podCountMultiple: 8</code> 可避免某个物理域承载不完整的 8-Pod 批次，却不能证明“这 8 个 Pod 属于同一个稳定 EP，且这个 EP 属于指定的 FSDP”。公开文档中的 GangGroup 是命名 PodGroup 列表，并未展示递归父子组、逐层 <code>minSubGroup</code> 或逐层稳定的训练组身份。其优势是拓扑感知的 GangGroup 抢占与资源预留，而不是训练组树声明。[拓扑示例与 Pod 数倍数](https://koordinator.sh/docs/next/user-manuals/network-topology-aware-scheduling)。

**演进启示（本文建议）。** <code>podCountMultiple</code> 可以成为 Volcano 对规则训练组的放置优化，但不能替代显式的叶子成员关系。若要覆盖 EP/FSDP，仍需在 Pod 或 PodGroup 层传递完整逻辑路径，并在抢占后保持祖先拓扑边界。

### JobSet：角色和 Job 副本清晰，调度粒度目前互斥

**定义方式。** 一个 JobSet 有多个 <code>replicatedJobs[]</code>。每项的 <code>replicas</code> 是 Kubernetes Job 副本数，每个 Job 模板的 <code>parallelism</code> 是 Pod 数，因此天然可定义 driver、worker 等角色与固定规模的 Job 副本。新 <code>spec.scheduling</code> API 可选择整个 JobSet 一个 PodGroup、按 ReplicatedJob 建 PodGroup，或按每个 Job 副本建 PodGroup；后两种写法用 <code>targetReplicatedJobs</code> 选择角色。目前 alpha 版本不允许把顶层父 PodGroup 与这些叶子 PodGroup 组合成一个层级。[JobSet API](https://jobset.sigs.k8s.io/docs/reference/jobset.v1alpha2/)、[声明式调度说明](https://jobset.sigs.k8s.io/docs/workload-aware-scheduling/declarative_scheduling/)。

以下示意把每个 FSDP 当作一个 Job 副本：10 个 Job × 每 Job 128 个 Pod × 每 Pod 8 GPU。每个 Job 可有自己的 Gang 和 FSDP 拓扑约束，但 Job 内的 16 个 EP 组没有单独对象。

~~~yaml
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: training
spec:
  scheduling:
    replicatedJobs:
      - targetReplicatedJobs: [worker]
        job:
          schedulingPolicy:
            gang: {}
          schedulingConstraints:
            topology:
              - key: example.com/fsdp-domain
  replicatedJobs:
    - name: worker
      replicas: 10
      template:
        spec:
          parallelism: 128
          completions: 128
          completionMode: Indexed
          template:
            spec:
              restartPolicy: Never
              containers:
                - name: trainer
                  image: example.com/trainer:latest
                  resources:
                    limits:
                      nvidia.com/gpu: 8
~~~

**边界与演进启示（本文建议）。** 这里的 JobSet → Job → Pod 是资源生成层级，并不自动等于“整个任务 → FSDP → EP”三个同时生效的调度层级。<code>spec.scheduling</code> 为 alpha，且顶层策略与 <code>replicatedJobs</code> 策略互斥。官方文档明确称 alpha 尚未实现把父 PodGroup 和叶子 PodGroup 连接的 composite Gang-of-Gangs；这是现状，不等于官方承诺了交付时间。Volcano 应把全局 Gang 与子组拓扑同时可用作为明确目标，并避免把资源生成层级误当成调度层级。[声明式调度限制](https://jobset.sigs.k8s.io/docs/workload-aware-scheduling/declarative_scheduling/)。

### Kueue TAS：规则切片最简洁，组身份与逐层 Gang 较弱

**定义方式。** Kueue 管理队列、配额和准入；管理员通过 Topology 与指向该 Topology 的 ResourceFlavor 提供物理层级。用户在 Pod 模板注解中设置所需或偏好的拓扑。多层切片注解 <code>kueue.x-k8s.io/podset-slice-required-topology-constraints</code> 是按外粗内细排列的 JSON 数组，每项有拓扑键和切片大小，最多三层；内层大小须整除外层大小。<code>podset-group-name</code> 另可把多个 PodSet 合在同一个放置域，但不是递归的命名树。[Kueue TAS 文档](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/)。

管理员侧的 Topology 与 ResourceFlavor 是两个对象；下面的 <code>nodeLabels</code> 仅作资源池选择示意：

~~~yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Topology
metadata:
  name: training-topology
spec:
  levels:
    - nodeLabel: example.com/large-domain
    - nodeLabel: example.com/fsdp-domain
    - nodeLabel: example.com/ep-domain
    - nodeLabel: kubernetes.io/hostname
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: training-flavor
spec:
  nodeLabels:
    example.com/node-pool: training
  topologyName: training-topology
~~~

对于本例，1,280 个 Pod 可按 1,280 → 128 → 8 切片。以下是 Pod 模板中的关键声明；Job 其余常规字段省略。真实拓扑键需要出现在所使用 ResourceFlavor 的 Topology 中。

~~~yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: training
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
            {"topology": "example.com/large-domain", "size": 1280},
            {"topology": "example.com/fsdp-domain", "size": 128},
            {"topology": "example.com/ep-domain", "size": 8}
          ]
    spec:
      restartPolicy: Never
      containers:
        - name: trainer
          image: example.com/trainer:latest
          resources:
            limits:
              nvidia.com/gpu: 8
~~~

**边界与演进启示（本文建议）。** 这是本例规则规模最紧凑的现有声明之一，但 slice 是按大小生成的放置单元，不是带名称、父路径、角色成员和独立 Gang 条件的应用组。它也受当前最多三层及整除关系限制。官方文档当前把多层切片列为默认开启的 beta 特性；从 Volcano 的设计视角看，值得保留这种简洁的“重复规则”，同时让它展开为可识别的组实例，而非仅作为拓扑注解。[多层切片示例与限制](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/)。

### Kubeflow Trainer v2：训练意图和运行时模板分离

**定义方式。** 用户用 TrainJob 选择 Runtime 并指定训练节点数；管理员用 TrainingRuntime 或 ClusterTrainingRuntime 管理框架配置、JobSet 模板和调度策略。Runtime 的 <code>template.spec.replicatedJobs[]</code> 描述实际 Job/Pod 模板。其新的 Workload-Aware Scheduling 集成在 Runtime 的 <code>spec.scheduling</code> 处配置，可在 TrainJob、ReplicatedJob、Job 三个粒度中选择一个，而不是把这三个粒度同时叠成树。[Runtime 指南](https://trainer.kubeflow.org/en/latest/operator-guides/runtime.html)、[Job 模板指南](https://trainer.kubeflow.org/en/latest/operator-guides/job-template.html)、[WAS 指南](https://trainer.kubeflow.org/en/latest/operator-guides/workload-aware-scheduling.html)。

以下展示“Runtime 定义 Pod 与全任务 Gang，TrainJob 只给规模”的接口关系。该示例意在说明职责分离；完整运行还需要训练命令、镜像和集群实际配置。

~~~yaml
apiVersion: trainer.kubeflow.org/v1alpha1
kind: ClusterTrainingRuntime
metadata:
  name: torch-distributed
spec:
  mlPolicy:
    numNodes: 1
    torch:
      numProcPerNode: auto
  scheduling:
    schedulingPolicy:
      gang: {}
    schedulingConstraints:
      topology:
        - key: example.com/large-domain
  template:
    spec:
      replicatedJobs:
        - name: node
          template:
            metadata:
              labels:
                trainer.kubeflow.org/trainjob-ancestor-step: trainer
            spec:
              template:
                spec:
                  containers:
                    - name: node
                      image: example.com/trainer:latest
                      resources:
                        limits:
                          nvidia.com/gpu: 8
---
apiVersion: trainer.kubeflow.org/v1alpha1
kind: TrainJob
metadata:
  name: training
spec:
  runtimeRef:
    name: torch-distributed
    kind: ClusterTrainingRuntime
    apiGroup: trainer.kubeflow.org
  trainer:
    numNodes: 1280
~~~

**边界与公开演进方向。** 这个声明能产生 1,280 个训练节点，并在 TrainJob 粒度施加一个拓扑/Gang 条件，但没有 EP/FSDP 树。官方 WAS 文档明确写明：目前每个 ReplicatedJob 只支持一个调度层级；后续阶段计划支持 CompositePodGroups，以组合 TrainJob 的 PodGroup 为层级，例如跨 ReplicatedJob 的 Gang-of-Gangs。该功能当前为 alpha，具体能力和接口仍会变化。[Kubeflow 官方限制与计划](https://trainer.kubeflow.org/en/latest/operator-guides/workload-aware-scheduling.html)。

### KubeRay：角色分组，不把训练通信组放进 CRD

**定义方式。** RayCluster 用 <code>headGroupSpec</code> 描述 head Pod，用 <code>workerGroupSpecs[]</code> 描述一个或多个同构 worker 角色，每组有 <code>groupName</code>、<code>replicas</code>、Pod 模板及可选伸缩范围。Kubernetes 的 <code>nodeSelector</code>、亲和性等写在 Pod 模板；Ray 自己的节点标签用于 Ray 运行时任务调度，两者作用层不同。[RayCluster 配置指南](https://docs.ray.io/en/latest/cluster/kubernetes/user-guides/config.html)、[标签调度说明](https://docs.ray.io/en/latest/cluster/kubernetes/user-guides/label-based-scheduling.html)。

~~~yaml
apiVersion: ray.io/v1
kind: RayCluster
metadata:
  name: training-cluster
spec:
  rayVersion: "2.56.1"
  headGroupSpec:
    rayStartParams: {}
    template:
      spec:
        containers:
          - name: ray-head
            image: rayproject/ray:2.56.1
  workerGroupSpecs:
    - groupName: gpu-workers
      replicas: 1280
      rayStartParams: {}
      template:
        spec:
          containers:
            - name: ray-worker
              image: rayproject/ray:2.56.1
              resources:
                limits:
                  nvidia.com/gpu: 8
~~~

**边界与演进启示（本文建议）。** workerGroup 表示配置相同且可伸缩的一类 Ray 节点；1280 个 worker 并不会自动形成 10 个 FSDP 和 160 个 EP 的 Kubernetes 放置组。Volcano 的 API 应保留“角色模板”和“通信组”两个正交维度，避免为了表达 EP/FSDP 而复制 160 份相同的 worker Pod 模板。KubeRay 的 RayCluster 更接近集群生命周期对象，也不应与一次性训练 Job 完全等同。

### Slurm：物理网络树、整任务放置与单层 segment

**定义方式。** 管理员用 <code>topology.conf</code> 描述交换机父子关系，并选择 <code>topology/tree</code>、<code>topology/block</code> 等拓扑插件。<code>topology/tree</code> 会找能容纳任务的较低级交换机；用户可用 <code>--switches=count[@time]</code> 控制期望的叶交换机数量。异构 Job 可用冒号分隔不同资源组件。对于 block/ring/torus3d 拓扑插件，<code>--segment=N</code> 可把分配切成同大小的节点段；它与 tree 模式下的 <code>--switches</code> 属于不同插件场景，不应混成一条命令。[Slurm 拓扑指南](https://slurm.schedmd.com/topology.html)、[sbatch 选项](https://slurm.schedmd.com/sbatch.html)、[异构 Job](https://slurm.schedmd.com/heterogeneous_jobs.html)。

下面是两个相互独立的示意。第一个是管理员定义的物理树，第二个是启用 block 拓扑插件时的用户任务命令。

~~~text
# topology.conf，供 topology/tree 使用
SwitchName=leaf0 Nodes=node[0000-0007]
SwitchName=leaf1 Nodes=node[0008-0015]
SwitchName=parent0 Switches=leaf[0-1]
~~~

~~~sh
# 假定每节点 8 GPU；需要管理员启用支持 segment 的拓扑插件
sbatch --nodes=1280 --gpus-per-node=8 --segment=8 train.sh
~~~

**边界与演进启示（本文建议）。** 上述 <code>--segment=8</code> 可形成 160 个 8 节点段，接近 EP 的一层规则分组，却不会再声明“每 16 段组成一个指定 FSDP 组并放到同一更高拓扑域”。<code>--switches</code> 则优化整任务叶交换机数量，也不声明应用组父子关系。Slurm 说明物理网络树和应用通信树应分开建模，再由调度器执行两棵树间的约束映射。

## 对 Volcano API 的归纳

竞品形成三条不同路线：KAI 明确建立逻辑组树；Kueue 用尺寸切片紧凑表达规则嵌套；Koordinator 和 Slurm 更侧重物理网络域及整任务/规则组放置。JobSet、Kubeflow Trainer、KubeRay 则体现“先定义 Pod 角色与生成规模，再交给调度层”的分工。Volcano 的目标可以是组合这几种长处：用户只写一次 Pod 模板，用相对副本数建立可命名的逻辑组树，并为任意组实例配置拓扑和 Gang。

这也限定了“演进方向”的含义：上文 KAI、Koordinator、Kueue、KubeRay、Slurm 的演进启示是对 Volcano 的设计建议；只有明确引用官方文档的 Kubeflow CompositePodGroups 等文字才是竞品公开计划。不要把推测写成对方已承诺的路线图。

## 建议的 Volcano Job 用户 API

新增可选的 <code>spec.workload</code>：一个根组、若干可复用的组定义、若干 Pod/Task 模板。每个组通过 <code>members</code> 引用子组或 Task 模板；<code>replicas</code> 是**每个父组实例**中要创建多少个子实例。根只实例化一次。组定义虽然存为平铺列表，但引用关系构成逻辑树；这避免在 Kubernetes CRD 中使用无法以结构化 schema 表达的无限递归 <code>children</code> 类型。[Kubernetes CRD 校验规则](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#validation)。

下面是完整的万卡声明意图；所有新字段均属提案，不能直接提交到当前 Volcano 集群：

~~~yaml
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
              - groupRefs: [fsdp]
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
              - groupRefs: [ep]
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
~~~

展开后有 10 × 16 × 8 = 1,280 个 Pod，总计 10,240 张 GPU。每个 EP 是 8 个 Pod，每个 FSDP 是 16 个 EP。三个 `networkTopology` 约束分别施加在根、各 FSDP 实例和各 EP 实例；根组硬性要求 10 个 FSDP 在 tier 2 不同域，每个 FSDP 软性要求其 16 个 EP 尽量分散在 tier 1 域。顶层 PodGroup 反亲和使同标签 Job 尽量处于不同 tier 3 域，由 VCJob 控制器复制到生成的 PodGroup；当前 VCJob 尚无这个字段。<code>highestTierAllowed</code> 的具体编号须按集群 HyperNode 的 tier 定义解释。若某 tier 3 域不足 10 个可容纳完整 FSDP 的 tier 2 域，硬规则使 Job 保持 Pending。

### 字段语义及待定点

| 字段 | 语义 |
| --- | --- |
| <code>workload.root</code> | 根组定义名；只实例化一次 |
| <code>groups[].name</code> | 可复用组定义名；在本 Job 内唯一 |
| <code>groups[].members[]</code> | 子成员；每项恰好选择 <code>groupRef</code> 或 <code>taskRef</code> |
| <code>members[].replicas</code> | 每个父组实例产生的子实例数，必须为正整数 |
| <code>groups[].networkTopology</code> | 作用于该组实例所有后代 Pod 的本层拓扑约束 |
| <code>groups[].topologyAffinity.childGroupAffinity/childGroupAntiAffinity</code> | 当前父实例的直接子组间在指定 HyperNode tier 的亲和/反亲和，支持硬、软；规则作用域不跨父实例 |
| <code>spec.topologyAffinity.podGroupAntiAffinity</code> | 新 VCJob 入口，映射到当前已存在的 PodGroup 级反亲和；不改变该字段现有语义 |
| <code>groups[].gang.minAvailable</code> | 本组实例至少有多少个后代 Pod 满足调度器就绪条件；未设置时不额外加入本层 Gang 阈值 |
| <code>taskTemplates[]</code> | 可被多处引用的 Task/Pod 模板；单独声明模板不会生成 Pod |

**需要在冻结 API 前决定的 Gang 扩展：** <code>minAvailable</code> 统计后代 Pod，不能表示 KAI 式的“至少 N 个完整子组”。建议增加独立的直接子组阈值，例如 <code>gang.minReadyChildren</code>；子组是否“就绪”须按该子组自己的 Gang 条件递归判断。还需明确它与 <code>minAvailable</code> 同时出现时是相与、互斥还是择一，以及混合 <code>groupRef</code>/<code>taskRef</code> 的父组如何计数。在这些语义决定前，万卡示例先用全局 <code>minAvailable: 1280</code> 表示全员 Gang，不把未定字段伪装成现成接口。

一个组实例的身份是 Job UID 加完整路径，例如 <code>training/fsdp-1/ep-0</code>。同名 <code>ep-0</code> 在不同 FSDP 下是不同实例。Pod 名称、组路径、训练 rank 与拓扑成员关系必须稳定且可重建。对于固定规模树，可从展开顺序确定全局 rank；训练 launcher 必须采用同一映射。组可以有不同子定义和深度，Task 模板也可在多个叶子复用。

### 组内聚合与组间关系的边界

组自身的 `networkTopology` 决定其后代的聚合边界；父组的 `childGroupAffinity/childGroupAntiAffinity` 决定它选定的**直接子组实例**之间的关系。两者都可有硬、软语义，但作用不同。反亲和比较的是每个子组在指定 tier 上**实际占用域的集合**，不能只比较其 LCA；硬亲和要求被选子组最终处于同一个指定 tier 域。软规则只给已经满足全部硬条件的候选解评分。对同一对子组，硬亲和的层级必须比硬反亲和的层级更粗，否则静态无解；不同父实例下的同名 EP 不因复用同一组定义就自动互斥。详细 term 语义、异构示例、旧 SubGroup 草案的衔接和测试见[组间拓扑关系设计](hierarchical-group-topology-affinity.md)。

### Pod 角色与通信组的正交关系

同一个 GPU worker 模板可覆盖所有 EP/FSDP。其他训练框架会带来额外角色：Volcano 已有的 PyTorch/MPI 插件使用 master/worker，Ray 插件使用 head/worker，TensorFlow 插件可涉及 chief、worker、parameter server、evaluator。[Volcano 分布式框架插件设计](distributed-framework-plugins.md)。这些角色是 Pod 模板差异，不能自动对应 EP/FSDP 等通信组。

若还有一个 CPU launcher，可把它放在训练拓扑组之外，但仍计入整任务 Gang：

~~~yaml
workload:
  root: job
  groups:
    - name: job
      gang: {minAvailable: 1281}
      members:
        - {groupRef: training, replicas: 1}
        - {taskRef: launcher, replicas: 1}
    - name: training
      networkTopology: {mode: hard, highestTierAllowed: 3}
      members:
        - {groupRef: fsdp, replicas: 10}
    # fsdp 与 ep 定义沿用上例
  taskTemplates:
    - name: worker
      template: {}   # 实际配置 GPU worker Pod 模板
    - name: launcher
      template: {}   # 实际配置 CPU launcher Pod 模板
~~~

这里 <code>1281 = 1280 + 1</code>。launcher 不继承 <code>training</code> 的 GPU 网络拓扑边界。如果 launcher 本身参与训练通信，应把它放到相应训练分支，而不是留在边界之外。

## 校验与兼容收编

准入校验应检查：

1. 根引用存在；组名与 Task 模板名各自在本 Job 内唯一。
2. 每个组至少有一个成员；每个成员只设置一种引用，引用能解析，副本数为正。
3. 组引用无环；所有组从根可达；非根组定义只被一个成员条目引用。组定义可产生多个实例，但定义关系仍是一棵树。Task 模板可被多个叶子引用。
4. 展开后的深度与 Pod 数不超过实现限制；每个 <code>gang.minAvailable</code> 不超过该组的后代 Pod 数。
5. 每层网络拓扑约束符合现有 hard/soft 与 tier 规则；子级硬约束不能越出祖先硬约束的物理边界。
6. 新的 <code>spec.workload</code> 与旧的 <code>spec.tasks</code>、Job 顶层网络拓扑和 <code>minAvailable</code> 声明互斥；队列、调度器名称等公共 Job 字段仍可使用。

旧 API 不应被废弃或强迫用户手工改写。控制器与调度器应把旧字段转换到同一内部组树，但转换必须保留现有行为：

| 旧字段 | 内部规范化含义 |
| --- | --- |
| Job <code>networkTopology</code> | 根组拓扑约束 |
| Job <code>minAvailable</code> | 根组后代 Pod 就绪阈值 |
| Task <code>minAvailable</code> | 仅作用于该角色的合成组就绪阈值；不新增拓扑边界 |
| Task <code>replicas</code>、<code>template</code> | 保留现有 Pod 生成数量、角色、索引、名称和模板 |
| Task <code>partitionPolicy.totalPartitions</code> | partition 组实例数量 |
| Task <code>partitionPolicy.partitionSize</code> | 各 partition 的 Pod 成员及原有就绪要求 |
| Task <code>partitionPolicy.networkTopology</code> | 各 partition 的拓扑边界 |
| Task <code>partitionPolicy.minPartitions</code> | 该 Task 需要的完整 partition 数；零值保持现有“不增加额外下限”行为 |
| PodGroup <code>subGroupPolicy</code> | 沿用现有选择器、标签匹配及其优先级，转成组成员和条件 |

转换生成的合成组不得额外改变放置范围或 Gang 阈值。旧 Pod 名、<code>volcano.sh/task-index</code>、<code>volcano.sh/partition-id</code> 和默认值必须保持稳定。尤其是旧 <code>minPartitions</code> 缺省或为零时，不能把 Task 原本的 <code>minAvailable</code> 意外归零。

当前 Job mutating webhook 从 <code>spec.tasks</code> 推导 Job/Task 的 <code>minAvailable</code>。这套默认化只应处理旧 Job；新 <code>spec.workload</code> 应按自己的展开 Pod 数校验和默认化。创建/更新校验同样要接受恰好一种声明形式。已运行的旧 Job 保持原规格；原地改写运行中的拓扑树不在本提案范围。

这是**内部单向收编**，并非把新树无损转换回旧 CRD 字段。任意多级树通常无法装回旧的两级字段；未来若服务新的 Kubernetes API 版本，需要单独设计存储与版本转换策略。[Kubernetes CRD 版本管理](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definition-versioning/)。

## 控制器、PodGroup 与调度器的实现边界

Job 控制器应把可由稳定实例标签前缀表达的组定义转换成 PodGroup 现有 `spec.subGroupPolicy[]` 的多条策略，通过新增 `parent` 关联父策略：PodGroup 本身是根，VCJob 根组的 `gang.minAvailable` 与 `networkTopology` 分别写入现有 `spec.minMember` 与 `spec.networkTopology`；非根组变成对应策略，Pod 带各层稳定实例 ID 标签；VCJob 根组的 `childGroup*` 关系转成 PodGroup 顶层 `topologyAffinity.subGroup*`，其他父组关系放在对应父策略。Pod 模板仍留在 VCJob。调度器按 Pod 标签重建组实例和祖先链，无需为每个实例持久化 CRD 条目。不同分支复用同名组定义、同一个 Pod 属于非祖先分支等无法被单一标签前缀表达的 VCJob 结构，应在 API 准入时明确限制或另行设计映射，不能静默转换。旧的无 `parent` 策略继续按原匹配顺序工作。具体字段、Pod 示例与最小方案的 PodGroup 形状见[PodGroup 具体 API](podgroup-group-tree-api.md)。[Job 到 PodGroup 的现有控制器转换](../../pkg/controllers/job/job_controller_actions.go)。

调度器不能简单地独立选择每个子组的“局部最好” HyperNode：兄弟组之间会竞争容量，局部最优可能使整体可行的树误判为不可调度。对不带组间关系的规则同构、全员 Gang 组树，可用完整组容量的自底向上汇总与自顶向下分配；带同层硬反亲和、且每个子组只占一个比较域时，可在容量筛选后做子组到物理域的匹配；其他情形用约束优先的递归试放，并仅在需要时启用有预算的局部回溯。各路径都沿用当前 Statement 的试分配、撤销与恢复能力。组的聚合状态记录后代 Pod 所在 HyperNode 的最近公共祖先，组间反亲和另记录指定 tier 的真实占用域集合，并在拓扑变化或 Pod 删除后重算。队列用量仍按 Job/Pod 计，不按祖先组重复累加。

实施顺序建议是：先建立规范化组树和旧 API 对照测试；再接入新 Job/PodGroup 字段与 Pod 身份；最后让新树走递归放置。旧路径在此期间继续服务旧任务。迁移判定应比较旧、新路径在分组、Gang、硬拓扑、扩缩容和恢复上的实际调度决策，而不是仅比较生成对象的形状。

## 现有 HyperNode 调度逻辑的改造评估

**结论：物理拓扑计算基本可复用，工作负载拓扑调度属于较大的模型与编排改造。** 当前 HyperNode 已经是树，并有祖先、指定层祖先、最近公共祖先等索引；问题主要不是物理树只支持两层，而是调度器把逻辑工作负载固定为 Job → SubJob → Pod。以下范围依据本仓库当前代码判断，不是工时或代码行数估算。

| 范围 | 当前实现与改造点 | 判断 |
| --- | --- | --- |
| HyperNode 对象、物理树与索引 | <code>HyperNodeIndex</code> 已提供祖先与最近公共祖先；组节点仍可在任意物理层选择候选域。为逻辑组增加“后代 Pod 的已占用公共域”查询即可 | 小，核心索引复用 |
| 调度对象与 Pod 归组 | <code>JobInfo.SubJobs</code> 和 <code>TaskToSubJob</code> 只表达单层子组；<code>SubJobInfo</code> 无父子关系。需建立组实例树、稳定路径、叶子 Pod 归属和从叶子到根的聚合状态 | 大，新内部模型 |
| 候选域过滤与插件接口 | Session 暴露 Job/SubJob 两套梯度与候选回调；网络拓扑和跨 PodGroup 反亲和插件按这两个对象读约束。应改为按通用组上下文求候选域，同时保留 PodGroup 级反亲和语义 | 中，过滤算法多可复用，接口要改 |
| 资源分配与评分 | <code>allocateForJob</code> 内循环遍历 SubJob，<code>allocateForSubJob</code> 再给 Pod 试放；评分仅区分 Job 与 SubJob。需增加规则任务的完整组容量快速路径，以及异构任务的递归试放与可选局部回溯 | 大，核心编排重构 |
| Gang 与可驱逐余量 | 当前只按 Job <code>MinAvailable</code>、Task 角色门槛、<code>MinSubJobs</code> 做单层判断；受害者打包也按单层子组余量分类。需从叶子向根递归计算就绪、pipelined 与驱逐后状态 | 中到大，语义必须先定义 |
| 抢占、回收与 nomination | <code>BuildNominationPlanInDomain</code> 平铺试放 SubJob；nomination 保存在 SubJob 上，allocate 快速路径仅验证 Job/SubJob 两级约束。需复用递归放置计划并校验完整祖先链 | 大，不能只改普通 allocate |
| 状态恢复与持久化 | 会话重算与 SchedulerCache 回写仅维护 Job/SubJob 的已分配域；多级组需逐层重算 LCA、处理拓扑变化，并决定哪些状态仅留在内存 | 中 |
| VCJob、PodGroup、准入与代码生成 | 当前控制器把每个 Task 的 <code>partitionPolicy</code> 变成一条平铺 <code>subGroupPolicy</code>，Pod 只有 partition ID。需新增用户 API、PodGroup 传递结构、稳定叶子路径及旧字段收编；同时更新校验、默认化、CRD 与生成代码 | 大，端到端必需 |

以 10,240 卡任务为例，内部应出现 1 个训练根、10 个 FSDP 实例、160 个 EP 实例和 1,280 个 Pod。当前把 160 个 EP 作为平铺 SubJob，只能保证每个 EP 的 8 个 Pod 在其候选域内，不能保证同一 FSDP 的 16 个 EP 落在同一个父域。因此仅增加一个“第三层 tier”字段，或只改候选域过滤，无法实现三级亲和。

建议把工作分为三个可验收阶段：第一阶段建立新旧 API 共用的规范化组树、Pod 归属与逐层 Gang 判定，确保旧任务结果不变；第二阶段将普通 allocate 改为递归放置，覆盖多级硬拓扑、软偏好、评分和拓扑变化后的恢复；第三阶段将 gangpreempt、gangreclaim、受害者打包与 nomination 迁入同一组树语义。若第一阶段之后就对外宣称完整支持，而抢占等路径仍按平铺模型工作，会在资源紧张时出现约束违反或误判不可调度。

评估与实现应特别关注规模：本例有 171 个逻辑组实例。若每层对所有 HyperNode 重扫和重复汇总后代资源，候选搜索成本会迅速放大；规则任务应优先使用一次自底向上的整数容量汇总，其他任务按父域剪枝、缓存组资源与就绪统计，并为必要的局部回溯设置明确预算和性能基线。

## 调度侧方案：以 `parent` 关系组织多级组

本节假定上层已经把 VCJob 的逻辑层级转成 PodGroup 可见的组实例：每个组有唯一身份、可选的 `parent`、本层拓扑策略和 Gang 策略；每个 Pod 能稳定指向它所属的组。调度器不负责解释用户是手写了全部组、用模板展开，还是由旧 `partitionPolicy` 转换。调度器入口只接收一棵已解析的逻辑树和 Pod。以万卡例子为例，逻辑树共有根组 1 个、FSDP 组 10 个、EP 组 160 个，Pod 为 1,280 个；`training/fsdp-0/ep-0` 只是稳定路径示例。

### 一、调度器要维护的两个树与三个不变量

HyperNode 是物理域树，工作负载组是逻辑树；两棵树之间没有固定的一一对应层数。一个逻辑组只需选择一个能容纳其后代 Pod 的物理域，子组的选择必须落在父组选择的域内。不同逻辑层可选择相同物理层；没有拓扑策略的中间组也可以只传递父域而不引入新的约束。

对于每个逻辑组 `g`，计划中的域 `D(g)`、已落位 Pod 的公共域 `LCA(g)` 和 Gang 状态必须满足：

1. 所有计划放置在 `g` 下的 Pod 都属于 `D(g)`；每个子组 `c` 的 `D(c)` 是 `D(g)` 的子域或其自身。
2. 若 `g` 有硬拓扑上限，则所有已落位后代 Pod 的最近公共祖先不能高于该上限。已有 Pod 的位置也必须落在本次候选域内；调度器不得通过换一个候选域“搬动”已运行 Pod。
3. 只有根组的递归 Gang 条件与现有 Job/队列准入条件同时满足，试放结果才能提交。组内满足 `minAvailable` 与满足“完整直接子组数量”是两种独立条件，不能用 Pod 数替代子组数量。

`D(g)` 是一次搜索的候选边界，`LCA(g)` 是从实际已绑定或本次试放的 Pod 节点计算的状态，二者不能混用。尤其在软拓扑模式下，本轮偏好的候选域不应自动变成后续调度的硬锁定域；在硬模式下，后续 Pod 必须继续满足已有 Pod 所确定的允许祖先域。现有 `HyperNodeIndex` 的祖先与最近公共祖先函数可以继续承担物理域计算。

### 二、用通用组对象替换调度器里的固定两级假设

建议在调度器 API 中新增 `GroupInfo`，由 PodGroup 的 `parent` 关系建树，并让 `JobInfo` 持有 `RootGroup`、`GroupsByID` 与 `TaskToGroup`。每组维护稳定组路径、父子引用、直接成员 Pod、拓扑/Gang 策略、后代资源需求摘要，以及已有 Pod 的公共域。组路径需要包含 Job UID，避免同名子组在不同父组下发生冲突。待调度 Pod 必须恰好归属一个组；组可以同时有直接 Pod 与子组，资源与就绪计数在父级汇总时只计一次。

组状态至少分为两类：会话基线来自当前真实或 pipelined Pod；一次候选搜索的试放状态放在单独的 `PlacementPlan` 中。后者记录每组暂选的域、增量 LCA、就绪计数、剩余待放 Pod、候选进度和回溯检查点，不直接修改 `JobInfo.AllocatedHyperNode`。否则当前 `allocateForSubJob` 一类试放中的字段修改会让另一个兄弟候选看到错误的放置状态。旧 `SubJobInfo` 可在过渡期由旧 API 转成一个子树，再用对照测试逐步收编；不建议递归嵌套 `SubJobInfo`，因为现有字段与插件回调都把它当作叶子组。

内部类型可以先按以下边界实现，字段名仅用于说明职责，不是用户 API：

~~~go
type GroupInfo struct {
    ID          GroupID             // Job UID 加组实例路径
    Parent      *GroupInfo
    Children    []*GroupInfo
    DirectTasks map[TaskID]*TaskInfo // 只存直属 Pod，祖先不复制
    Topology    *NetworkTopologySpec
    ChildRelations []GroupTopologyRelation // 当前父实例的子组亲和/反亲和
    Gang        GroupGangPolicy
}

type GroupPlanState struct {
    SelectedDomain string // 本轮搜索边界
    OccupiedLCA    string // 已有 Pod 加本轮试放 Pod 的公共域
    OccupiedDomainsByTier map[int]map[string]int // 关系规则使用的实际占用域计数
    ReadyPods      int32
    PipelinedPods  int32
    ReadyChildren  int32
    PipelinedChildren int32
}

type PlacementPlan struct {
    Groups map[GroupID]*GroupPlanState // 带检查点的试放状态
    Pods   map[TaskID]string           // 本轮 Pod 到 Node 的决策
}
~~~

建树时一次性校验：唯一根、父引用存在、无环、每个 Pod 仅有一个归属、所有组与 Pod 从根可达，以及同一 Job 的组路径稳定。缺失 Pod 或尚未观察到的 Pod 要按期望成员计算 Gang 上限，但不能伪造已就绪成员。`TaskToGroup` 可以让状态变化只沿一条祖先链更新，而不是每次扫描全部 Pod。

对应的主要代码位置是 `pkg/scheduler/api/job_info.go`、`pkg/scheduler/api/sub_job_info.go`、拟新增的 `pkg/scheduler/api/group_info.go`，以及 `pkg/scheduler/framework/session.go` 的会话初始化。当前 Pod 归组在 `getOrCreateSubJob` 中只选择第一条匹配的平铺策略；新树的 Pod 归组应在建树时一次完成。

### 三、把候选域插件统一到“当前组 + 父域”

建议新增组级上下文，而不是继续增加 `HyperNodeGradientForFSDPFn`、`HyperNodeGradientForEPFn` 之类按层命名的接口。上下文应包含 `Job`、`Group`、`ParentDomain`、`ExistingPlacement`、`EffectiveHardTier`、候选用途（普通分配或驱逐模拟）、当前父实例已选子组的比较 tier 占用域，以及可用于安全剪枝的最小资源需求。插件返回的仍是当前 Session 已支持的梯度与排除统计，多个插件仍取交集。网络拓扑插件把现有 `hyperNodeGradientFn` 与 `getSearchRoot` 泛化为按组调用；`group-topology-affinity` 的跨 PodGroup 条件仍以整个 Job 为对象，在每个组的候选域上检查；同一父组的 `childGroup*` 关系则在组级回调中按直接子组实例检查硬冲突并计算软分。关系状态与资源试放共同回滚，不能依赖放置完成后的补验。

接口形态可以是 `GroupHyperNodeGradientFn(context) -> HyperNodeGradientResult`、`GroupHyperNodeOrderFn(context, candidates) -> scores` 和 `GroupReadyFn(group, plan) -> bool`。其中 `context` 带本轮计划的只读视图，避免插件从 `JobInfo` 读取到尚未提交的旧放置字段。插件可继续使用原来的 `HyperNodeGradientResult`，因此梯度交集、诊断统计和已有候选域优化无需另造一套。

候选构造顺序是：先取父组候选域，再与本组已有 Pod 所允许的域求交；之后应用本组硬 tier 上限、跨 PodGroup 约束、父组对直接子组的硬亲和/反亲和以及资源下界过滤。所有中间结果都必须是父域的子树。若子组候选域比反亲和比较 tier 更粗，需向下细化到可确定实际比较域后再判断，不能直接宣布通过。软拓扑和软关系仅改变候选顺序或得分，不得越过祖先硬边界。若本组无独立约束，不必把它强行映射到更细的 HyperNode；可以在父域内继续向下放置。

旧的 Job/SubJob 回调可作为一层旧树的适配接口保留过渡期，但深层组不能在第三方插件没有实现组级接口时静默视为“无限制”。对参与拓扑约束的插件应做能力检查，缺少新接口时拒绝新树任务并给出明确原因。内置 `network-topology-aware` 和 `group-topology-affinity` 应首先迁入组级接口；HyperNode 候选交集、按 tier 分梯度、资源缓存和节点 Predicate/NodeOrder 仍可复用。

### 四、算法选择：规则组容量快速路径与通用递归放置

业界没有一种可以直接移入 Volcano、同时对任意组树和任意 Kubernetes Pod 约束保持最优且搜索成本可控的算法。可借鉴的公开设计各有适用边界：

| 来源 | 公开做法 | 对本方案的借鉴与边界 |
| --- | --- | --- |
| [Kueue 多层 TAS 设计](https://github.com/kubernetes-sigs/kueue/blob/main/keps/2724-topology-aware-scheduling/README.md) | 把规则工作负载按拓扑层切成可整除的切片，逐层计算切片容量，并从粗层向细层确定放置；其多层能力在该设计中为 Alpha、默认关闭 | 最贴近 10×16×8 同构任务，可借鉴整数切片容量和层级分配；它面向 Kueue 的准入和 PodSet 模型，不能把实现代码直接当成 Volcano 的 allocate 插件 |
| [KAI-Scheduler 多级 PodGroup 文档](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/multilevel.md)及[源码分析](kai-scheduler-hierarchical-topology-algorithm.md) | 以父子 SubGroup 描述层级；调度时递归选本轮 Gang 成员、筛候选物理域并用 Statement 试放；失败会换当前组或祖先候选域 | 可借鉴组树模型、候选 Node 集与事务回滚；当前源码没有完整子组容量汇总，也不枚举同一父域下兄弟组的放置组合 |
| [Kubernetes CompositePodGroup 提案](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md) | 对父候选域递归模拟子组，按兄弟组顺序放置；提案明确不对兄弟候选回溯，以避免组合搜索，并承认可能漏掉可行解 | 适合异构组的通用基线；这是 Kubernetes 的提案，不能等同于 KAI 的现行实现，也不能据此宣称任意树的完整性 |
| [OR-Tools 装箱与 CP-SAT](https://developers.google.com/optimization/pack/bin_packing) | 通用整数优化求解器，可对小规模离线实例求可行解或最优基线 | 适合作为测试中的对照求解器；在线调度仍需融合 Pod Predicate、动态资源、Gang 事务与抢占，不宜把通用求解器作为默认热路径 |

原先不带组间关系的 10×16×8 算例，建议把以下**规则组容量算法**作为首选。假定所有 worker Pod 的资源需求与约束相同，逻辑分组固定为每 EP 8 Pod、每 FSDP 16 EP、根组 10 FSDP，且全员 Gang；物理 HyperNode 在这些层级上构成互不重叠的嵌套子树。还要求没有已运行 Pod 固定组域、跨组反亲和、DRA/PVC 等非可加性约束，且 Pod 静态过滤可在 Node 级准确处理。条件不满足时进入通用路径，不能把下面的整数计数当作充分可行性证明。

设 `S(n)` 为 Node `n` 可容纳的完整 worker Pod 数：对 GPU、CPU、内存和 Pod 数上限等资源，分别计算 `floor(空闲量/单 Pod 需求量)` 后取最小值；不满足静态 Pod 过滤的 Node 记为零。由叶子向根计算：

~~~text
E(ep域)   = floor(Σ 该域下 Node 的 S(n) / 8)        // 完整 EP 数
F(fsdp域) = floor(Σ 该域下 ep域的 E(ep域) / 16)  // 完整 FSDP 数
J(根域)   = Σ 该域下 fsdp域的 F(fsdp域)            // 可放的 FSDP 数
本例须满足 J(根域) >= 10
~~~

“先求和再除以组大小”必须发生在组允许的**同一个物理域内**。例如两个 EP 域分别只有 7 个 Pod 空位，合计 14 个也不能放一个要求单 EP 域内 8 Pod 的 EP。反过来，同一个 EP 域的 8 个 Pod 可以分布在该域内多个 Node。若层级之间插入不承载逻辑约束的 HyperNode，则把容量沿树汇总到对应约束层；不能因为物理树层数不同而任意跨域求和。

在上述严格条件下，这个计数对完整组的可行性是精确的：同构 Pod 可交换，所以一个 EP 域中每 8 个可用 Pod 槽位构成一个 EP；同构 EP 又可交换，所以同一个 FSDP 域中每 16 个 EP 槽位构成一个 FSDP。自顶向下按计数给 10 个 FSDP 分配父域、给每个 FSDP 分配 16 个 EP 组所需的域容量，再落到 Node；多个 EP 组可以共享同一个有足够容量的 EP 域。BestFit 只能决定选择哪个可行域，不改变可行性判断。树汇总本身是线性遍历量级，实际 Pod Predicate、Node 评分与候选排序仍有额外开销。这是根据 Kueue 切片思想对本任务结构所作的特化推导，不能声称 Kueue 直接实现了上述公式。

**补上本文新增的兄弟组反亲和后，上述计数不再是充分条件。** 示例要求 10 个 FSDP 在不同 tier 2 域，因此 `F(fsdp域)` 即使大于 1，该域也最多承载一个 FSDP；EP 的软分散则需比较候选方案的冲突数。如果每个被约束的子组都保证只占一个比较 tier 域，可把逻辑子组与其可行物理域构造成二分图，用最大匹配判断硬分散；同构子组时可先筛出至少 10 个各自可容纳完整 FSDP 的 tier 2 域。再以实际 Pod Predicate 和 `Statement` 验证完整方案，失败的边或域由本轮搜索重试。软分散可在硬可行匹配之间以有界候选或带代价匹配优化。子组可能跨多个比较域、候选可行性相互依赖，或资源/PVC 非可加时，回到下述通用递归试放，不把单域匹配误当成通用解法。细节见[组间拓扑关系设计](hierarchical-group-topology-affinity.md)。

落到 Node 的所有 Pod 仍须经过现有 Predicate，并在同一个 Statement 中验证整棵逻辑树的硬拓扑与 Gang 后提交。若计数判定为可行但最终试放失败，说明资源快照变化或快速路径的前提没有被完整识别，应撤销试放，记录失败原因并转入通用路径；不能提交部分 Pod，也不能把错误的计数结果长期缓存。物理域重叠、已有 Pod 位置固定或资源与约束不对称时，也直接走通用路径。

通用路径借鉴 CompositePodGroup 的“父候选域内递归模拟子组”，先安排固定域、候选少或约束强的子组，再按剩余容量和评分选择候选域。默认只做这种有序启发式搜索；兄弟组选择失败且保守容量界限未证明无解时，可以在明确的候选数与时间预算内回退少量组域决策，或使用固定宽度的 beam search。预算耗尽只能报告“本轮未找到”，不能报告“已证明无解”。通用优化问题在公开提案中被视为 NP-hard；默认穷举兄弟域组合会让调度延迟不可控。[CompositePodGroup 提案的复杂度与回溯取舍](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/6012-composite-podgroup-api/README.md)。

### 五、递归放置器：父域内联合安排直接 Pod 与子组

当前 `allocateForJob` → `allocateForSubJob` → `allocateResourcesForTasks` 的固定流程，应收敛为一个接收任意组的放置器。下面的伪代码表示控制流，具体实现仍需遵守现有 Session 和 Statement 的事务语义：

~~~text
放置组(组, 父域, 计划):
    若本组及祖先传入的本轮目标均已满足，且无额外待放成员，返回空增量
    候选域 = 组级插件求交(组, 父域, 已落位状态)
    对候选域按拓扑优先级和评分逐个尝试:
        保存计划检查点；创建 Statement
        在候选域内试放本组直接 Pod
        按约束强度和 Gang 缺口选择子组，递归试放
        每次放置后更新本组与所有祖先的增量 LCA、资源和就绪状态
        若本组目标成立，返回 Statement 与组域决策
        否则撤销 Statement，恢复计划检查点
    返回不可行或搜索预算耗尽

根组成功后，再调用迁移后的 JobReady/JobPipelined 与队列检查；
仅 Ready 的计划可以 Commit；Pipelined 的试放不能被误当作已绑定成功。
~~~

实现时应复用 `Statement.Allocate`、`Pipeline`、`Discard`、`Merge`、`SaveOperations` 与 `RecoverOperations` 管理 Pod 和节点状态；为组域决策和 Gang 摘要另设可回滚的计划状态。每个候选试放必须成对恢复 Pod 事务和组状态。比较多个候选时，保存 Pod 操作与组域决策的快照，撤销试放，再恢复获胜计划；获胜计划恢复后重新检查根 Gang 条件。现有 `Recorder` 只记录 Job/SubJob 两层决策，需要改成按组 ID 记录，或者由获胜计划统一写回。

子组不能简单按“各自局部最优”依次固定。若 FSDP 的第一个 EP 占用了唯一能放下第二个 EP 的机架，即使另一个机架能容纳第一个 EP，局部最优也会把可行解误判为失败。建议先安排已有 Pod 已固定域的组，再按候选域数量少、硬约束强、资源需求大的顺序安排其余组；只在默认启发式失败且剩余容量仍可能可行时，尝试有预算的局部回退。`minReadyChildren` 允许选择一部分子组时，还需对“剩余子组最多能补足多少”做上界剪枝。全局根已 Ready 后的增量 Pod 调度沿已有祖先硬域继续执行，不必每轮重排全部已运行 Pod。

在万卡例子中，优先根据完整组容量汇总选择可容纳 10 个 FSDP 的根域，再自顶向下分配 FSDP、EP 和 Pod 槽位；若进入通用路径，一次实际搜索可以是：根组先选择物理域；`fsdp-0` 在其中选一个 FSDP 级域；其 16 个 EP 再各选满足 64 卡需求的更细域；最后 8 个 worker Pod 经原有 Predicate/NodeOrder 选 Node。若第 16 个 EP 无法落位，先尝试另一个 FSDP 级域；仅在预算允许且容量界限仍显示可能可行时，回退先前兄弟 EP 的候选决策。这个过程不改变其他 FSDP 已运行 Pod 的位置。

通用搜索应有每 Job 每轮的候选数、局部回溯数和时间预算，并区分“已证明约束不可行”与“预算耗尽，尚未找到解”。预算耗尽只能让本轮保持 Pending 并记录诊断，不能提交部分硬 Gang，也不能作为长期不可调度事实缓存；后续轮次要增加预算或续接未试候选，避免每轮重复相同的前几个候选而永久饥饿。为了减少万卡任务的搜索量，可以缓存静态的父域子树和 tier 候选、按组增量维护资源需求与就绪计数，并沿祖先链更新 LCA；节点/HyperNode 空闲资源随试放变化，不能把动态可行性结果跨试放直接复用。组级资源下界必须保守：当父组只需要部分子组就绪时，不能把所有子组资源相加后拿来拒绝候选域。

评分只在可行候选之间进行。应先满足所有硬约束与 Gang 条件，再比较各层软拓扑偏好、HyperNode binpack 与节点排序。多级分数需按层归一化或使用明确权重，不能简单累加 160 个 EP 得分，使其无意压过 10 个 FSDP 或根组的策略。相同得分按稳定组路径与 HyperNode 名称打破平局，保证重试可复现。现有 `HyperNodeOrderFn` 以 `SubJobInfo` 为参数，也需要改成组级评分接口；节点 Predicate/NodeOrder 保持原有接口。

### 六、逐层 Gang、部分就绪与旧语义收编

每组维护两套状态：`Ready` 统计已分配、绑定、运行、成功及现有 BestEffort 特例；`Pipelined` 在此基础上包含已预留但尚未绑定的 Pod。组的 `minAvailable` 只统计其后代 Pod 一次；`minReadyChildren` 只统计满足自己完整就绪条件的**直接**子组。若父组要计数一个没有显式 Gang 阈值的子组，该子组默认以其全部预期后代 Pod 就绪作为“完整”，避免一个空条件子组在尚无 Pod 时就被计为 Ready。一个组同时配置两个门槛时二者取交集。没有配置门槛、也没有被父组按完整子组计数的中间组，仅传递拓扑域，不额外阻塞调度。

对本例的全员 Gang，根组 `minAvailable=1280` 足够保证 10 个 FSDP、160 个 EP、1,280 个 Pod 都落位；如果想表达“至少 8 个完整 FSDP 才启动”，根组应再有 `minReadyChildren=8`，而 FSDP 自己须定义“完整”的条件，例如 `minReadyChildren=16` 或后代 Pod 门槛 128。若只设根 Pod 数门槛 1,024，则可能由 10 个不完整 FSDP 凑满，不能等价于 8 个完整 FSDP。祖先的硬拓扑要求无论 Gang 门槛是否已满足，始终约束其后代 Pod。

旧 `partitionPolicy` 收编不能只把 `MinSubJobs` 翻成根组一个 Pod 数门槛：现有 Gang 同时检查 Job `minAvailable`、Task 角色门槛和每种 SubGroupPolicy 的完整子组数，而且角色检查还有特定的旁路条件。建议先在规范化树上保留一个兼容谓词，精确复现当前 `CheckTaskReady`、`CheckSubJobReady` 与 pipelined 行为；待对照测试覆盖默认值、零值、BestEffort、混合角色和部分就绪后，再把它简化为统一组策略。新增组级 Ready/Pipelined 判定供 Gang 递归调用，但保留 Session 的根级 `JobReady`、`JobPipelined` 插件链：SLA、TDM、Extender 等插件仍须在整 Job 提交前投票。旧 `SubJobReady` 与 `SubJobPipelined` 只服务旧树适配期；若第三方插件在 SubJob 层施加额外条件，则深层组任务也需要对应的组级能力检查，不能静默绕过。

Gang 的其他入口也必须一起迁移：`JobValid` 要按组树检查期望成员是否足够；`JobStarving` 要把“Pod 总数已达标但完整子组仍不足”识别为缺口，否则不会触发拓扑感知抢占；`JobOrderFn`、`SubJobOrderFn`、`NeedContinueAllocating` 和会话关闭时的不可调度信息应使用同一递归状态，不能继续只看根 Pod 数或单层 SubJob。

### 七、抢占、回收与预选域使用同一个放置器

`gangpreempt` 和 `gangreclaim` 当前都调用 `BuildNominationPlanInDomain`，函数内部按平铺 SubJob 试放。新方案应把上面的递归放置器抽成可复用的计划内核：普通 `allocate` 在当前 Idle/FutureIdle 上试放；抢占与回收先用一个 Statement 暂时标记候选受害者释放，再在同一父域内按 `PurposeEvict` 搜索目标组树，并用 Pipeline 验证 Job 是否满足递归 Gang。失败时按逆序撤销试放 Pod 与受害者，成功时保留同一事务链。这两种入口应共用“组候选域过滤、Pod Predicate、组就绪、搜索预算、域决策”的实现，避免普通分配与抢占出现两套不一致的拓扑语义。

受害者筛选也要改。当前 `CreateJobBundles` 用单层 `MinSubJobs` 的余量判断一个 Pod 是否可安全驱逐；新树应模拟移除 Pod 后沿祖先链重算 `Ready` 与角色门槛。若一个 EP 或 FSDP 因首个受害 Pod 变得不完整，其父组的完整子组计数只扣一次；此后再驱逐该组的 Pod 不应重复扣减。可以继续区分安全 Pod 和需要整体处理的 bundle，但 bundle 的边界应由最小受影响的逻辑组和最终 Job Gang 条件决定。

还要审查未使用 `BuildNominationPlanInDomain` 的旧 `preempt`、`reclaim` 等动作。只要它们仍可能处理新树 Job，其受害者保护与目标 Job 判定就必须调用同一个树级 Gang 谓词；若某动作暂时无法升级，应在该动作中明确跳过新树 Job，而不能按旧的 Job `minAvailable` 余量继续驱逐。

预选计划需同时携带各相关组的候选域和各 Pod 的预选节点。后续 `allocateFromNomination` 在使用快速路径前，要检查完整祖先链的硬拓扑、跨 PodGroup 反亲和、HyperNode 拓扑代数、Pod 当前状态与 Predicate；任一条件变化就丢弃预选计划并回到普通递归放置。不能只验证叶子 EP 和根 Job，否则 FSDP 父域可被绕过。旧的 SubJob nomination 字段可在兼容路径中继续使用；新树采用按组路径索引的会话内计划，不必把 171 个组域全部写成 PodGroup 注解。

### 八、运行中任务、拓扑变化与可观察性

已有 Pod 的真实节点是组已占用域的权威来源。会话开始时，从叶子归属开始对组树逐层计算后代已占用节点的 LCA；新 Pod 试放只更新其所在组到根的祖先链。与当前 `reconcileAllocatedHyperNode` 一样，若有已占用 Pod 暂时无法映射到最新 HyperNode 树，保留旧的收窄域或暂停该 Job 的新拓扑分配，不能把空值当成“自由扩展”。拓扑代数或 Pod 放置代数变化时使组状态失效并重建。根组原有 `volcano.sh/job-allocated-hypernode` 注解仍供跨 PodGroup 逻辑使用；中间组状态优先放在 SchedulerCache，并可由 Pod 和拓扑重建，不为每个组新增外部注解。

失败信息应指向组路径和层级，例如 `training/fsdp-3/ep-7`、父候选域、允许 tier、候选数，以及失败类别：拓扑交集为空、资源下界不足、Pod Predicate 不通过、Gang 余量不足或搜索预算耗尽。既保留 Job 级汇总，也暴露最深的失败组，避免万卡任务只有一个笼统的“无法调度”。

### 九、可拆分的代码改造与验收条件

| 步骤 | 重点文件或模块 | 验收条件 |
| --- | --- | --- |
| 组树与兼容适配 | `pkg/scheduler/api/job_info.go`、新 `group_info.go`、PodGroup 到 Session 的建树入口 | `parent` 关系、Pod 归属、资源/就绪汇总正确；旧 partition 任务的归组与 Gang 结果保持一致 |
| 组级插件接口 | `pkg/scheduler/api/types.go`、`pkg/scheduler/framework/session_plugins.go`、`network-topology-aware`、`group-topology-affinity` | 父域包含、硬 tier、已有 Pod、软评分及跨 PodGroup 约束在任意深度一致生效 |
| 普通分配 | `pkg/scheduler/actions/allocate/allocate.go`、`recorder.go`、新组容量汇总与递归计划实现 | 规则 10×16×8 任务走容量快速路径；异构树走递归路径；失败试放无状态残留，预算耗尽不提交部分 Gang |
| 抢占与回收 | `pkg/scheduler/actions/utils/simulate.go`、`bundle.go`、`gangpreempt`、`gangreclaim`、nomination 快速路径 | 同一组树语义下模拟、驱逐、Pipeline、兑现计划；父层硬约束无法被绕过 |
| 恢复与性能 | `pkg/scheduler/framework/session.go`、`pkg/scheduler/cache/cache.go`、拓扑索引及基准测试 | 重启/Pod 删除/拓扑变化后域不被意外放宽；1,280 Pod、171 组的快速路径耗时、通用路径候选数、回溯次数和内存有稳定基线 |

关键测试应包含：根 → FSDP → EP → Pod 的 10×16×8 算例及快速路径等价性；两个 EP 域各有 7 个 Pod 槽位但没有完整 EP 的反例；四层及不同分支深度；有些组只有软拓扑、有些祖先有硬拓扑；已有 Pod 固定在某域后的增量调度与快速路径回退；`minAvailable` 与完整子组数同时存在；兄弟组局部最优导致失败但局部回溯后成功；抢占后预选域失效；拓扑变更期间 Pod 节点暂时无法映射。旧 Job 的分组、就绪和最终节点选择应做新旧路径对照，而不是只验证能通过准入。
