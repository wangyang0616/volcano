# VCJob 用户拓扑 API：平铺成员表与多级执行单元

> 状态：**备选方案**，2026 年 11 月 11 日，尚未实现。这里用平铺表的 `parent` 表达单父关系；当前优先评估[使用 `spec.workloadTopology`、由执行单元的 `members` 列出直接成员的写法](vcjob-topology-members-api.md)。下文的 `spec.topology` 是该备选方案成文时使用的旧字段名，仅供对照。[前一版 `replicaLayout`](vcjob-replica-layout-api.md)与直接嵌套形态均不再推荐。

## 先确定用户在声明什么

万卡任务需要描述的是：整个 Job 有 10 个 FSDP 单元，每个 FSDP 有 16 个 EP 单元，每个 EP 有 8 个 worker Pod，每个 Pod 申请 8 GPU。`10 × 16 × 8 × 8 = 10240 GPU`。FSDP、EP 是用户命名的**执行单元**；其数量与包含关系形成一棵树。每个单元还可以附着物理网络域要求。现有 `spec.tasks[]` 仍定义 worker、helper、launcher 等角色的 Pod 模板、生命周期和状态。

前一版做错了两件事：第一，`replicaLayout` 只说“副本排布”，没有点明执行单元及其拓扑关系；第二，`partitionTemplates` 与 `partitionRef` 把一棵任务树人为拆成模板表与引用表。直接嵌套虽容易顺着读，但树深度进入 YAML 结构，增减层级要移动整段定义，CRD 的递归 schema 也难以完整表达。这里采用**一张平铺成员表 + 每行一个父引用**：单字段、单列表、无模板表，层数不改变 API 形状。`partitionPolicy` 是旧 Task 的等大一层切分规则，不决定新 API 的概念边界。

## 用户声明的目标形态

建议单个新入口 `spec.topology`，含义是**此 Job 的逻辑执行拓扑**。它只有一个 `members[]` 列表，所有项都用 `name` 标识，用 `type` 区分 `unit`（FSDP/EP 等用户命名的执行单元）和 `task`（`name` 必须匹配现有 `tasks[].name`）。`parent` 指向一个 `unit` 的名称，省略表示直接属于 Job。只有 `unit` 在成员表中写 `replicas`，表示每个父实例有几个该单元；`task` 的 Pod 总数仍只写在原有 `tasks[].replicas`。现有 `networkTopology` 仍表示该单元必须满足的物理网络域约束。用户不声明调度对象，也不用写另一份模板表。

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: training-10240
spec:
  schedulerName: volcano
  queue: train
  minAvailable: 1280
  topology:
    members:
      - name: fsdp
        type: unit
        replicas: 10
        networkTopology:
          mode: hard
          highestTierName: fsdp-domain
      - name: ep
        type: unit
        parent: fsdp
        replicas: 16
        networkTopology:
          mode: hard
          highestTierName: ep-domain
      - name: worker
        type: task
        parent: ep
  tasks:
    - name: worker
      replicas: 1280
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

`fsdp.replicas: 10` 表示 Job 下有 10 个 FSDP 单元；`ep.replicas: 16` 表示**每个 FSDP**下有 16 个 EP 单元。worker 的总数继续由既有 `tasks[worker].replicas: 1280` 给出；因为 worker 的父链一共有 `10×16=160` 个 EP 实例，所以每个 EP 恰有 `1280÷160=8` 个 worker Pod。每 Pod 请求 8 GPU，因此每 EP 64 GPU、每 FSDP 1,024 GPU、整个 Job 10,240 GPU。控制器只计算和校验每父实例的数量，不把推导值再作为一份用户输入。

每个 EP 同时有 helper 时，在成员表加 `{name: helper, type: task, parent: ep}`，在既有 `tasks[]` 中定义 `helper.replicas: 160`；于是每 EP 一个 helper。launcher 可用 `{name: launcher, type: task}` 直接属于 Job，并在 `tasks[]` 中声明 `launcher.replicas: 1`。四级或更深时，在表中增加一行 `unit`，并把其孩子的 `parent` 指向它；无需改变已有项的嵌套形状。Task 总副本数若不能被祖先单元实例总数整除，准入直接拒绝，不做不均匀分配。

这里不硬编码 `fsdp`、`ep`、`tp` 等训练框架术语为字段，也不把调度对象的名称带进用户字段。FSDP 与 EP 在 PyTorch 等框架中常作为[命名并行维度](https://docs.pytorch.org/docs/stable/distributed)使用，但 VCJob 不应推断它们必然是某个特定框架或算法；这里只把名称当作用户定义的执行单元标识。

## 字段契约与校验

成员列表的结构只定义一次，层级由 `parent` 的值形成，不因三层、四层或更多层而变化。Kubernetes [CRD 的结构化 schema](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/)可以逐字段校验这张平铺表，`parent` 的存在性、环路、任务引用唯一性、展开规模等跨行约束再交给 webhook。无需为了递归树引入 `x-kubernetes-preserve-unknown-fields`，也无需预设最大深度。

```go
type JobTopologySpec struct {
    // +listType=map
    // +listMapKey=name
    Members []TopologyMemberSpec `json:"members"`
}

type TopologyMemberSpec struct {
    Name            string               `json:"name"`                      // 在本列表中唯一
    Type            string               `json:"type"`                      // unit 或 task
    Parent          string               `json:"parent,omitempty"`          // 省略则直接属于 Job
    Replicas        *int32               `json:"replicas,omitempty"`         // 仅 unit：每个父实例的单元数
    MinAvailable    *int32               `json:"minAvailable,omitempty"`     // 仅 unit 可设置
    NetworkTopology *NetworkTopologySpec `json:"networkTopology,omitempty"`  // 仅 unit 可设置
}
```

第一版校验：`name` 在成员表中唯一，`type` 只能是 `unit` 或 `task`；`type: unit` 必须写正数 `replicas`，`type: task` 不得写该字段；`type: task` 的 `name` 必须匹配既有 `tasks[].name`，只能出现一次，不能成为别人的 `parent`；`parent` 只能指向 `type: unit` 的 `name`，且全表无环；已定义的 Task 都应在成员表中出现，且新模式要求其 `tasks[].replicas` 为正数，并能被祖先单元的 `replicas` 连乘结果整除；连乘结果不得溢出；同一父单元下的不同 Task 可并列。成员声明顺序不参与 Pod 身份计算。稳定身份使用执行单元的名称链和各层实例索引，工作负载运行中不允许任意更换父子关系。

统一 `name` 后，成员表可以按 `name` 作为 [list-map 的键](https://kubernetes.io/docs/reference/using-api/server-side-apply/)，让服务端 apply 按成员合并。`type` 是必须显式填写的判别字段，而不是根据 `name` 是否碰巧出现在 `tasks[]` 中推断；否则增加或删除 Task 可能悄悄改变某个成员的含义。这里也不用 `kind`，因为这些成员不是独立的 Kubernetes API 资源。

`minAvailable` 若出现在执行单元上，应与根级字段一致，表示**每个该单元实例所需的 Pod 数**。若还要表达“每个父实例至少需要几个子单元就绪”，必须增加另一个名称明确的可选计数字段，不把这两个门槛混用。新 API 暂不引入组间亲和或反亲和字段。

## 兼容与演进边界

现有 `tasks[].partitionPolicy` 保持原有用户语义与运行中 Pod 身份，不要求原地改写旧 Job。新 Job 选用 `spec.topology` 时不得同时在 Task 上使用 `partitionPolicy`；控制器可在内部把旧的一层 partition 规范化为相同的平铺成员表，再交给统一调度算法。旧 `minPartitions=0`、Task/Job `minAvailable` 默认化需按原语义保留，不能用新模式默认值覆盖。

若将来需要同一个 Task 模板在不同分支复用，应明确 Pod 全局索引与生命周期归属，再增加可验证的复用语义，不能简单放宽引用次数。平铺形式允许任意分叉和深度；例如 FSDP 下除了 EP 还能有其他执行单元，或在某层挂直接 Task。新的单元只增加列表项，现有 Task 模板不复制。当前的整除规则意味着同一 Task 在每个同级单元中等量分布；不均匀分布需要未来单独设计，不能用取整偷偷丢 Pod。

这一版的关键变化是：平铺结构本身成为用户 API，而非为了 CRD 限制而临时造出的“模板表 + 引用”。`name`、`type`、`parent` 描述训练单元与角色关系；单元的 `replicas` 描述每父实例的重复次数，Task 的总 `replicas` 仍由现有 `tasks[]` 唯一定义。`topology` 这个入口名仍需评审，但不应再把调度对象名称带进 VCJob。
