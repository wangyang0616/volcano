# VCJob 单字段 PodGroup 层级 API

> **历史候选：**VCJob 用户入口当前优先评估[平铺执行单元及其 `members` 的写法](vcjob-topology-members-api.md)。本文保留早期将调度对象名称写入 VCJob 的方案，仅供设计对照；下文的“当前建议”以成文时为准。

> 状态：历史 VCJob 用户 API 候选，2026 年 11 月 11 日，未实现。当时建议在 Job 的 `spec` 仅新增一个入口 `podGroupHierarchy`；现有 `spec.tasks[]` 继续定义 Pod 模板和 Task 生命周期。PodGroup 底层 API 仍采用已确定的 `spec.subGroupPolicy[].parent`，由 VCJob 控制器编译生成。VCJob 本轮不增加组间亲和或反亲和字段。

## 命名和边界

建议使用 **`spec.podGroupHierarchy`**。它表达“这个 Job 生成的 PodGroup 内部如何组织 Task Pod”，既说明其 Kubernetes 调度对象语境，也明确是层级关系。`groups` 太泛，`trainingTopology` 会把通用 VCJob 限定为训练作业，`topology` 容易与现有物理网络 `networkTopology` 混淆。JobSet 使用较宽泛的 [`spec.scheduling`](https://jobset.sigs.k8s.io/docs/workload-aware-scheduling/declarative_scheduling/)，Kubeflow TrainJob 使用 [`podGroupPolicy`](https://github.com/kubeflow/trainer/blob/master/docs/operator-guides/job-scheduling/volcano.md) 配置 Volcano；这里的字段还包含重复实例与 Task 成员关系，故取更具体的 `podGroupHierarchy`，而不把它称作单纯的 policy。

Kubernetes 的 [Workload API](https://kubernetes.io/blog/2026/09/08/kubernetes-v1-37-advancing-workload-aware-scheduling/)使用 CompositePodGroupTemplate/PodGroupTemplate 描述父子调度组，印证“PodGroup 层级”是贴近 Kubernetes 的术语。不过 Workload 是内置 API，而 VCJob 是 CRD。CRD 的校验 schema [不支持 `$ref`](https://github.com/kubernetes/apiextensions-apiserver/blob/master/pkg/apis/apiextensions/validation/validation.go)；把任意深度的子组对象递归嵌进自身，就无法生成完全展开、可逐层校验的有限 schema。因此用户入口保持一个对象，其内部以命名 `subGroupTemplates[]` 和 `members[]` 引用构成任意深度的树，而不是把一棵递归 Go 结构原样写进 CRD。

## 唯一新增的 JobSpec 字段

```go
type JobSpec struct {
    PodGroupHierarchy *PodGroupHierarchySpec `json:"podGroupHierarchy,omitempty"`
    // 现有 tasks、minAvailable、networkTopology、queue 等字段保留。
}

type PodGroupHierarchySpec struct {
    Members           []PodGroupMemberSpec    `json:"members"`           // Job/PodGroup 根的直接成员
    SubGroupTemplates []SubGroupTemplateSpec  `json:"subGroupTemplates,omitempty"`
}

type SubGroupTemplateSpec struct {
    Name            string                `json:"name"`
    Members         []PodGroupMemberSpec  `json:"members"`
    MinAvailable    *int32                `json:"minAvailable,omitempty"`
    NetworkTopology *NetworkTopologySpec  `json:"networkTopology,omitempty"`
}

type PodGroupMemberSpec struct {
    SubGroupRef       string `json:"subGroupRef,omitempty"`       // 与 taskRef 恰好填一个
    TaskRef           string `json:"taskRef,omitempty"`
    Replicas          int32  `json:"replicas"`                   // 每个直接父实例包含的成员数
    MinReadyInstances *int32 `json:"minReadyInstances,omitempty"` // 仅 subGroupRef 有效
}
```

`podGroupHierarchy.members` 是 Job 根的直接成员；每个 `subGroupTemplates[].members` 使用**同一个成员类型**，引用子组定义或现有 `spec.tasks[].name`。`replicas` 始终表示“每个直接父实例包含多少个这个成员”：成员是子组时计组实例，成员是 Task 时计 Pod。`minReadyInstances` 是同一父实例下至少多少个子组实例达到其 `minAvailable`，省略时默认等于 `replicas`。子组自身的 `minAvailable` 和网络拓扑约束留在 `subGroupTemplates[]`，因为它们作用于**每个子组实例**，不随引用次数变化。

原有 `spec.minAvailable`、`spec.networkTopology` 继续作为整个 Job/PodGroup 根的 Gang 与网络边界，不在新字段中再写一份；`queue`、`schedulerName`、Task 生命周期也不迁移。`podGroupHierarchy` 只解决根以下的层级组合与 Task 成员映射。这样对 JobSpec 是一个增量字段，根级语义没有两个真值来源。

## 万卡训练声明

10 个 FSDP、每个 FSDP 16 个 EP、每个 EP 8 个 worker Pod、每个 Pod 8 GPU，总计 `10×16×8×8=10,240 GPU`。以下为**建议 API 示例，当前代码尚未实现**；tier 名须与实际 HyperNode 配置一致。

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
  podGroupHierarchy:
    members:
      - subGroupRef: fsdp
        replicas: 10
    subGroupTemplates:
      - name: fsdp
        networkTopology:
          mode: hard
          highestTierName: fsdp-domain
        members:
          - subGroupRef: ep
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

控制器计算 worker 总 `replicas=1280`，PodGroup 中生成根→FSDP→EP 的策略树。若每个 EP 还有一个不请求 GPU 的 helper Pod，在 `ep.members` 中追加 `{taskRef: helper, replicas: 1}`，并在现有 `tasks[]` 增加 helper 模板；helper 总数为 160。若全部 Pod 都参与 Gang，根 `minAvailable` 为 1440，EP 每实例默认 `minAvailable=9`，FSDP 每实例默认 `minAvailable=144`。

四级或更深只需在 EP 的 `members` 中改为 `{subGroupRef: tp, replicas: 4}`，增加一个 `tp` 模板，其 `members` 引用 `{taskRef: worker, replicas: 2}`。模板定义顺序不决定 Pod 身份；组路径和索引由引用链与副本序号稳定生成。根直属 launcher 也可直接写在 `podGroupHierarchy.members` 中，使用 `{taskRef: launcher, replicas: 1}`。

## 语义、校验与收编

第一版要求每个 `subGroupTemplates[]` 条目和每个 `tasks[]` 条目在 `podGroupHierarchy` 模式下恰好被引用一次；引用不可缺失、重复或成环，每个成员 `replicas>0`，并检查展开规模与整数溢出。这样声明始终是一棵树，不会因同一模板多父引用悄悄变成 DAG。若将来需要复用同一模板在不同分支，须单独设计模板与实例身份，而不是放松唯一引用约束。`TaskSpec.Replicas` 对已引用 Task 仍是整个 Task 的总 Pod 数：用户可省略或写入与树推导结果相等的值，webhook 在现有控制器消费前填充该字段。新模式中未显式设置的 `tasks[].minAvailable` 不再自动补成 Task 总副本数，避免覆盖局部弹性门槛。

默认 Gang 门槛从叶到根计算：每个直接 Task 成员贡献其 `replicas`，每个子组成员贡献 `minReadyInstances × 子组 minAvailable`。如果用户降低某层 `minReadyInstances`，未显式设置的祖先门槛随之调整；若根 `spec.minAvailable` 显式填写，则遵循原有根门槛并校验可满足性。没有弹性设置时，各层默认仍是全员 Gang。显式零值需要指针字段区分省略，不能把旧 `minPartitions: 0` 当成新模式的默认全员。

旧 `tasks[].partitionPolicy` 继续作为原有用户入口，不改写已存 Job 或运行中 Pod。其一层结构可在控制器内部收编为：根成员 `{subGroupRef: <Task 名>, replicas: totalPartitions, minReadyInstances: minPartitions}`，一个同名 `subGroupTemplate` 包含 `{taskRef: <Task 名>, replicas: partitionSize}`，并保留该 partition 的网络拓扑、Task/Job 门槛和旧 Pod 身份规则。创建**新**多层 Job 时，用户改用 `podGroupHierarchy`；第一版不在同一 Job 中混用两种入口。旧一层和新多层最终都编译为 PodGroup 的统一组树调度输入。

VCJob 控制器从 `members` 引用反向建立每个子组的唯一父模板，并生成 PodGroup `subGroupPolicy[].parent`、稳定祖先标签及各层 Gang/网络拓扑配置。用户 API 与 PodGroup API 的树边方向可以不同，因为前者描述工作负载的组成，后者描述调度策略的父引用；这一步是确定性的线性遍历，不增加万卡放置算法的渐进复杂度。
