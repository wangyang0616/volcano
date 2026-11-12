# VCJob 副本组织 API：单字段、多层组合

> 状态：**已否决的历史候选**，2026 年 11 月 11 日，未实现。`replicaLayout`、`partitionTemplates`、引用式 `members` 把用户声明拆成了模板表，命名也没有准确表达用户意图。当前优先评估[平铺执行单元及其 `members` 的写法](vcjob-topology-members-api.md)，`parent` 写法见[备选](vcjob-topology-api-reassessment.md)。下文仅作取舍记录。

## 用户概念与命名

VCJob 的用户要声明的是**一个 Task 的副本如何与其他 Task 副本组合成重复的通信单元**。例如，1,280 个 worker Pod 按每 8 个 Pod 组成 160 个 EP 单元，再按每 16 个 EP 组成 10 个 FSDP 单元。这是任务副本的逻辑组织，物理网络域约束只附着在这些单元上。

建议顶层字段名为 **`spec.replicaLayout`（副本组织）**。它可以服务训练中的 FSDP、EP、TP、PP，也能描述非训练作业的多角色重复单元；不会把 VCJob 固定到某个训练框架，也不会与现有 `networkTopology` 的物理网络概念混为一谈。`podGroupHierarchy` 暴露了调度器内部对象，不适合作为 VCJob 用户入口。`parallelism` 在 Kubernetes Job 中通常表示并发 Pod 数，用来命名一棵多角色树也容易误解。

`replicaLayout` 内部使用 `members[]` 表达每个单元直接包含什么，使用 `partitionTemplates[]` 定义可按父单元重复的**分区模板**。`partition` 沿用 VCJob 既有 [`tasks[].partitionPolicy`](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go) 的用户词汇，但扩展为跨 Task、可多层组合；这里的模板是用户声明的逻辑单元类型，不是额外的 Pod 模板。`taskRef` 始终指向现有 `tasks[].name`。

## API 草案

```go
type JobSpec struct {
    ReplicaLayout *ReplicaLayoutSpec `json:"replicaLayout,omitempty"`
    // 现有 tasks、minAvailable、networkTopology、queue 等字段保留。
}

type ReplicaLayoutSpec struct {
    Members            []ReplicaMemberSpec     `json:"members"`
    PartitionTemplates []PartitionTemplateSpec `json:"partitionTemplates,omitempty"`
}

type PartitionTemplateSpec struct {
    Name            string               `json:"name"`
    Members         []ReplicaMemberSpec  `json:"members"`
    MinAvailable    *int32               `json:"minAvailable,omitempty"`
    NetworkTopology *NetworkTopologySpec `json:"networkTopology,omitempty"`
}

type ReplicaMemberSpec struct {
    PartitionRef      string `json:"partitionRef,omitempty"`      // 与 taskRef 恰好填一个
    TaskRef           string `json:"taskRef,omitempty"`
    Replicas          int32  `json:"replicas"`                   // 每个直接父单元包含的实例数
    MinReadyInstances *int32 `json:"minReadyInstances,omitempty"` // 仅 partitionRef 可填
}
```

`replicaLayout.members` 是 Job 根的直接成员；每个 `partitionTemplates[].members` 使用完全相同的成员类型。对 `partitionRef`，`replicas` 是每个父单元中的分区实例数；对 `taskRef`，是每个父单元中的该 Task Pod 数。`minReadyInstances` 是每个父单元中至少多少个该分区实例需要满足自身 `minAvailable`，省略时默认等于 `replicas`。`partitionTemplates[].minAvailable` 和 `networkTopology` 属于**每个分区实例**，而不是分区定义在全 Job 的总量。

现有根级 `spec.minAvailable`、`spec.networkTopology` 仍分别约束整个 Job 的 Gang 门槛和物理网络边界，不在 `replicaLayout` 里再定义一份。一个 Task 可直接列在根 `members`，也可列在任意分区模板的 `members` 中。Task Pod 模板仍只写在原有 `spec.tasks[]`，不用复制进 `replicaLayout`。

## 万卡训练示例

下面仅 `replicaLayout` 是新增用户字段，**当前 Volcano 还不能直接接收**。10 个 FSDP 单元 × 每单元 16 个 EP 单元 × 每 EP 8 个 worker Pod × 每 Pod 8 GPU，共 10,240 GPU；FSDP/EP 是用户自定义的分区名称，不要求调度器理解其训练框架含义。

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: training-10240
spec:
  schedulerName: volcano
  queue: train
  minAvailable: 1280
  networkTopology:
    mode: hard
    highestTierName: training-domain
  replicaLayout:
    members:
      - partitionRef: fsdp
        replicas: 10
    partitionTemplates:
      - name: fsdp
        networkTopology:
          mode: hard
          highestTierName: fsdp-domain
        members:
          - partitionRef: ep
            replicas: 16
      - name: ep
        networkTopology:
          mode: hard
          highestTierName: ep-domain
        members:
          - taskRef: worker
            replicas: 8
  tasks:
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

控制器推导 `worker.replicas=10×16×8=1280`。如果每个 EP 还要一个不请求 GPU 的 helper Pod，只需在 `ep.members` 增加 `{taskRef: helper, replicas: 1}`，在顶层 `tasks[]` 加 helper 模板；其总副本数为 160。若全部 Pod 同时启动，根 `minAvailable` 应为 1440，EP 每实例默认 `minAvailable=9`，FSDP 每实例默认 `minAvailable=144`。四级或更深只需继续添加一个分区模板和一条 `partitionRef` 成员，不复制 Task 模板。

## 校验、兼容与实现边界

第一版要求每个分区模板、每个 Task 在新模式下恰好被引用一次；拒绝缺失引用、重复引用、环、空分区、非正副本数和展开规模溢出。这样用户声明是一棵树；若未来要让同一分区模板或 Task 在多个分支复用，应先单独定义稳定实例身份与索引范围。多个 Task 同在一个 EP 时，各自的 Pod 全局索引映射到同一 EP 实例路径，路径不依赖 YAML 列表顺序。活跃 Pod 存在后，改变成员关系或重复次数需要新的更新语义，初版按不可变处理。

用户省略分区内 Task 的 `tasks[].replicas` 时，webhook 从成员边的 `replicas` 连乘推导整个 Task 的总 Pod 数并写入现有字段；若用户显式写正数，必须与推导值一致。新模式下未显式写 `tasks[].minAvailable`，不再自动生成 Task 级全员 Gang 门槛。未填写的分区与根门槛可自底向上推导：直接 Task 成员贡献 Pod 数，子分区成员贡献 `minReadyInstances × 子分区 minAvailable`；显式门槛仍需校验可满足性。

旧 `tasks[].partitionPolicy` 保留，旧 Job 不原地改写。控制器在内部把它看作根下的一层分区：`totalPartitions` 对应根成员的 `replicas`，`partitionSize` 对应该分区的 Task 成员 `replicas`，`minPartitions` 对应根成员 `minReadyInstances`，并保留旧 Job/Task Gang 门槛与 Pod 身份。旧 `minPartitions=0` 与新模式的“省略后默认全部”不同，转换清单时必须显式保留零值。初版不在同一个新 Job 中混用 `replicaLayout` 与旧 `partitionPolicy`。

调度实现仍按既定设计使用 PodGroup 的 `subGroupPolicy[].parent`；**这个名称不进入 VCJob 的用户 API**。控制器从 `replicaLayout` 反向构建唯一父关系、生成 Pod 稳定路径标签与调度策略，旧一层和新多层进入同一个调度算法。命名分区模板放在一个字段内，而不是递归嵌套 Go 类型，是为了在支持任意层数的同时保持完整的 CRD 字段校验：CRD 校验 schema [不支持 `$ref`](https://github.com/kubernetes/apiextensions-apiserver/blob/master/pkg/apis/apiextensions/validation/validation.go)。
