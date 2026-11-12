# VCJob 统一 `members` 的多级组声明

> **当前状态：**VCJob 用户声明优先评估[平铺执行单元及其 `members` 的写法](vcjob-topology-members-api.md)。本文的 `spec.members + spec.groups` 和后续 `spec.podGroupHierarchy`、`spec.replicaLayout` 均是历史候选。

> 状态：历史 VCJob 用户 API 候选，2026 年 11 月 11 日，未实现。PodGroup 的底层层级入口仍按已确定的 `spec.subGroupPolicy[].parent` 设计；VCJob 控制器负责从这里的 `members` 树编译出 PodGroup 的 `parent`。VCJob 本轮只声明组层级、组内拓扑边界及 Gang 门槛，不增加组间亲和或反亲和 API。

> **后续收敛：**当前建议改为[单字段 `spec.podGroupHierarchy`](vcjob-podgroup-hierarchy-api.md)：保持 `members` 语义，但把根成员和命名子组定义都收进这一个 JobSpec 字段，并把泛化的 `groups` 改名为 `subGroupTemplates`。下文的 `spec.members + spec.groups` 只作为历史候选。

## 设计判断

在 VCJob 用户层，`Job → FSDP → EP → worker` 是一棵**组合树**。如果组到组使用 `parent`、组到 Task 使用 `taskMembers`，两条边需要反向阅读。建议两条边都用同一个 `members[]`：Job 根和每个命名组都列出自己的直接成员；成员可以是子组或现有 Task。组的重复次数与组实例的最低就绪数属于“父容器包含多少个子组”这条边；Task 的每组 Pod 数也属于成员边。组定义只保存该组每个实例自身的拓扑和 Gang 属性。

这与 [JobSet 的调度组引用角色](https://jobset.sigs.k8s.io/docs/workload-aware-scheduling/declarative_scheduling/)及 [Grove 分层组需求中的成员引用示意](https://github.com/ai-dynamo/grove/issues/756)采用相似的用户视角；后者仍是提案，不是可以直接照搬的稳定 API。保留现有 `spec.tasks[]` 作为 Pod 模板、生命周期、插件与状态入口，不把 Task 模板复制进树中。

## 字段草案

以下只列新字段及与新模式相关的既有字段；名称仍可在代码实现前调整。

```go
type JobSpec struct {
    Members []GroupMemberSpec `json:"members,omitempty"` // Job 根的直接成员
    Groups  []JobGroupSpec   `json:"groups,omitempty"`  // 命名组定义表
    Tasks   []TaskSpec       `json:"tasks,omitempty"`   // 现有 Task 模板和生命周期
    // 现有 minAvailable、networkTopology、queue 等字段保留。
}

type JobGroupSpec struct {
    Name            string               `json:"name"`
    Members         []GroupMemberSpec    `json:"members"`
    MinAvailable    *int32               `json:"minAvailable,omitempty"`
    NetworkTopology *NetworkTopologySpec `json:"networkTopology,omitempty"`
}

type GroupMemberSpec struct {
    GroupRef          string `json:"groupRef,omitempty"`          // 与 taskRef 恰好填写其一
    TaskRef           string `json:"taskRef,omitempty"`
    Replicas          int32  `json:"replicas"`                    // 每个父实例中的子组数或 Task Pod 数
    MinReadyInstances *int32 `json:"minReadyInstances,omitempty"` // 仅 groupRef 可填
}
```

`spec.members[]` 是 Job 根的直接成员；它不是额外的根组对象。`groups[].members[]` 与根使用**同一种**成员类型和相同的 `replicas` 语义。`groupRef` 指向 `groups[].name`；`taskRef` 指向 `tasks[].name`。每个成员条目恰好选择一种引用，引用的名称需要在相应定义表中存在。`groups[]` 不再有 `parent` 或 `replicas`，`tasks[]` 不再有 `group` 或 `taskMembers`：**同一条组合边只有一处声明**。

对 `groupRef`，`replicas` 是每个直接父实例中的组实例数，`minReadyInstances` 是这些组实例中至少有多少个达到本组 `minAvailable`；省略时默认等于 `replicas`。对 `taskRef`，`replicas` 是每个直接父实例中的该 Task Pod 数，不能填写 `minReadyInstances`。因此同一个字段在两种成员上都回答“每个父实例直接包含多少个这个成员的实例”，没有把组副本数放在节点上、Task 副本数放在边上的不对称。

`groups[].minAvailable` 是**每个该组实例**至少需要多少个后代 Pod，对应 PodGroup 的 `subGroupSize`。根 `spec.minAvailable` 仍是整个 Job 的 Pod 门槛。建议新模式按树**自底向上**计算未填写的门槛：直接 Task 成员贡献其 `replicas`，直接子组成员贡献 `minReadyInstances × 子组 minAvailable`。显式门槛可以更高或更低，但仍必须可满足，并且不能被其他层的默认值意外覆盖。若没有显式弹性门槛，所有 `minReadyInstances` 默认等于目标副本数，结果仍是全员 Gang；若用户只降低某层 `minReadyInstances`，其祖先的默认门槛随之递归降低。新模式未填写的 `tasks[].minAvailable` 不应再隐式补成该 Task 全部副本数，否则会覆盖局部组的弹性语义。旧 Job 的默认化保持不变。

## 万卡训练任务示例

10 个 FSDP、每个 FSDP 16 个 EP、每个 EP 8 个 worker Pod、每个 Pod 8 GPU，共 `10×16×8×8 = 10,240 GPU`。以下是**建议 API 示例，当前 Volcano 还不能直接接收**；tier 名须匹配实际 HyperNode 配置。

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
  members:
    - groupRef: fsdp
      replicas: 10
  groups:
    - name: fsdp
      networkTopology:
        mode: hard
        highestTierName: fsdp-domain
      members:
        - groupRef: ep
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

控制器推导 `worker.replicas=10×16×8=1280`；根、FSDP、EP 的默认 Pod 门槛分别为 1280、128、8。要增加第四层 `TP`，只需将 EP 的成员改成 `{groupRef: tp, replicas: 4}`，增加 `groups[tp].members: [{taskRef: worker, replicas: 2}]`；Pod 总数仍为 1280。拓扑层级不要求与 `groups[]` 的 YAML 排列顺序一致。

若每个 EP 还需一个不请求 GPU 的 helper Pod，在 EP 的 `members` 再添加 `{taskRef: helper, replicas: 1}`，并在 `tasks[]` 定义 helper 模板；控制器推导 helper 总数为 160。若要求所有 Pod 同时启动，根 `minAvailable` 应为 1440，EP 每实例默认 `minAvailable` 为 9，FSDP 每实例为 144。GPU 数量与 Pod Gang 门槛分别计算。

根直属 launcher 也使用同一规则：在 `spec.members` 加 `{taskRef: launcher, replicas: 1}`，在 `tasks[]` 定义它的模板。这样根和中间组都能同时包含 Task 与子组，无需对“未引用 Task 默认属于根”再设一条隐式规则。

## 树校验与稳定身份

第一版把这个成员图限制为**一棵以 Job 为根的树**：每个 `groups[]` 定义恰好被根或另一个组引用一次，每个 `tasks[]` 定义恰好被根或某个组引用一次；不允许未使用定义、重复引用、环、无成员组或一个条目同时设置 `groupRef` 和 `taskRef`。组名和 Task 名分别唯一；二者可同名，因为引用字段已区分类型。所有成员的 `replicas>0`，展开后的 Task 总数与 Pod 总数需防溢出和规模上限。初版不把重复 `groupRef` 解释为模板复用，否则同一组定义会产生多父 DAG，必须先重新设计组实例路径与边上的拓扑语义。

Pod 的组路径由命名组链及各成员副本索引生成；多个 Task 在同一组下使用同一个组实例索引。例如第 `k` 个 EP 中的 worker 索引是 `8k` 至 `8k+7`，helper 索引是 `k`，它们带相同的 FSDP/EP 组路径标签。组路径不依赖 `members[]` 或 `groups[]` 的 YAML 顺序；重试、控制器重启、同名 Pod 重建后保持不变。现有 Pod 名、Task 名、Task 全局索引、状态与插件仍按原 TaskSpec 工作。活跃 Pod 存在时，成员引用、每条边的 `replicas`、组名和祖先关系不可随意修改，以免旧 Pod 的路径漂移。

新模式的 `tasks[].replicas` 是**推导出的整个 Task 总 Pod 数**：用户省略或填写零时由 webhook 补齐；若写入正数，必须等于从根到该 Task 成员的 `replicas` 连乘结果。这样现有控制器和插件仍能读取 `TaskSpec.Replicas`，但用户声明的唯一副本来源是 `members[]`。现有 `int32` 无法区分显式零与省略；新模式初版不支持“成员已声明但零 Pod”。Task 的 `dependsOn` 仍按 Task 角色工作，不自动变成同一个 EP 实例内的依赖。

## 到 PodGroup 的编译

控制器先遍历根 `spec.members`，构建每个组定义的唯一父引用，再按组路径生成稳定 Pod 标签和 PodGroup 策略。PodGroup 的 API **仍用已确定的 `subGroupPolicy[].parent`**：VCJob 的 `members` 是用户组合树，PodGroup 的 `parent` 是调度策略树，两者是编译前后的不同视图，不需要在两个 CRD 中使用同样的 JSON 方向。

| VCJob 用户字段 | PodGroup 编译结果 |
| --- | --- |
| 根 `spec.minAvailable`、`spec.networkTopology` | 根 `minMember`、`networkTopology` |
| 根成员 `{groupRef: fsdp, replicas: 10, minReadyInstances: 10}` | `fsdp` 策略 `parent: ""`、`minSubGroups: 10`、稳定 FSDP 实例标签 |
| `fsdp.members` 中 `{groupRef: ep, replicas: 16, minReadyInstances: 16}` | `ep` 策略 `parent: fsdp`、`minSubGroups: 16`、稳定 FSDP/EP 路径标签 |
| `groups[].minAvailable` | 本策略 `subGroupSize`，以每个该组实例的后代 Pod 数计 |
| `ep.members` 中 `{taskRef: worker, replicas: 8}` | 生成每个 EP 实例 8 个 worker Pod，并写入整个祖先路径标签；PodGroup 不存 Pod 模板 |

`minReadyInstances` 即使用户省略，也先按对应 `replicas` 默认化后再编译。根或内部组可以直接包含 Task Pod；这些 Pod 仅匹配其真实祖先策略，不伪装成兄弟子组。调度器对旧一层 PodGroup 和新多层 PodGroup 仍使用统一的组树放置算法；VCJob 的 `members` 只影响控制器如何产生它的输入。

## 旧 `partitionPolicy` 的收编

现有 `tasks[].partitionPolicy` 继续受支持，已创建 Job 不改写，旧 Pod 名和 `partition-id` 标签不变。控制器可以把旧声明在内部视为一层成员树，再编译到同一个调度内核；对用户导出新清单时，概念映射如下：

```yaml
# 等价的一层新声明示意；Pod 模板及其他现有字段省略
spec:
  minAvailable: 640
  members:
    - groupRef: worker-partition
      replicas: 160
      minReadyInstances: 80
  groups:
    - name: worker-partition
      minAvailable: 8
      networkTopology:
        mode: hard
        highestTierName: ep-domain
      members:
        - taskRef: worker
          replicas: 8
  tasks:
    - name: worker
      replicas: 1280
      minAvailable: 640
```

这里旧 `totalPartitions=160` 对应根成员的 `replicas`，`partitionSize=8` 对应组内 Task 成员的 `replicas`，旧 `minPartitions=80` 对应根成员的 `minReadyInstances`，旧每 partition 的网络拓扑与组 `minAvailable=8` 保留。旧 `minPartitions` 为零时，转换工具必须显式写 `minReadyInstances: 0` 并保留旧 Job/Task 的默认 Gang 门槛；不能把零误当成新模式的“省略后默认全部”。旧全局 `minPartitions` 升级成多层后的每父实例门槛仍有歧义，不能自动除以新父组数。

第一版规定同一个新 Job 不混用 `spec.members` 与旧 `tasks[].partitionPolicy`。旧模式无需用户迁移；需要改成多层树时，转换工具产生新清单供用户核对，不原地重写运行中 Job。

## 实施范围与选择理由

新模式需要更新 Batch Job API、CRD、生成代码、准入和默认化；控制器增加成员树校验、从树推导 Task 总副本数、稳定组路径标签和 PodGroup `parent` 编译。调度器仍只面对 PodGroup 的组树，不增加一套 VCJob 专用算法。相比上一版 `groups[].parent + taskMembers`，额外的控制器工作主要是从 `groupRef` 反向建立唯一父关系，复杂度随组与成员数线性增长；它不改变万卡任务每轮调度的主要复杂度。

代价是多一个根 `spec.members` 列表，且所有 Task 模板在新模式下都要被引用一次。收益是根、FSDP、EP、四级及更深层都用相同的成员规则；组副本数、最低就绪组数和 Task 每组 Pod 数都紧挨着其父容器。建议在 VCJob 用户 API 采用这一种统一写法，把 PodGroup 的 `parent` 保留为内部调度策略表示。
