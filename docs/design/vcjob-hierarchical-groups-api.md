# VCJob 多级训练组 API：保留 Task，增加命名组树

> **当前状态：**VCJob 用户声明优先评估[平铺执行单元及其 `members` 的写法](vcjob-topology-members-api.md)。本文的 `groups`、`parent`、`tasks[].group` 等 VCJob 字段仅供历史方案对照。

> 状态：历史 VCJob 用户 API 候选，2026 年 11 月 11 日，未实现。PodGroup 层级入口已确定为 `spec.subGroupPolicy[].parent`；本文据此重新设计 VCJob 用户入口。**VCJob 本轮只暴露组层级、组内网络拓扑边界及 Gang 门槛，不增加组间亲和/反亲和字段**；这些关系能力继续由 PodGroup API 独立设计。此前提出的 `spec.workload.groups + taskTemplates` 见[历史方案](hierarchical-workload-topology-api.md)，本文改为沿用现有 `spec.tasks[]`，以免再建立一份 Task 模板和生命周期 API。

> 后续的[业界对比与多模板绑定评估](vcjob-group-task-binding-industry-comparison.md)建议把本文的 `tasks[].group` 调整为 `groups[].taskMembers[]`。下文仍保留原方案供字段、兼容和控制器编译逻辑对照；**两种绑定入口是备选，不应同时作为最终 API**。

> **后续结论：**VCJob 用户声明进一步改为[统一 `members` 方案](vcjob-unified-members-api.md)：Job 根和各组都用 `members[]` 引用子组或现有 Task，副本数与最低就绪组数放在成员边上。本文的 `groups[].parent`、`groups[].replicas` 和 `tasks[].group` 均保留为历史候选，不再作为当前建议；PodGroup 的 `subGroupPolicy[].parent` 决策不变。

> **当前入口：**上述两个并列字段又收敛为[单字段 `spec.podGroupHierarchy`](vcjob-podgroup-hierarchy-api.md)；本文件继续保留为早期 API 取舍记录。

## 设计判断

VCJob 的 `Task` 是 Pod 模板、角色、副本数、重试、生命周期和依赖的承载者；FSDP、EP 等组是同一批 Pod 的**调度与通信边界**。两者不应合并成同一种对象。PodGroup 本身是 Job 的根，不要求用户再声明一个根组。

建议在现有 `JobSpec` 增加 `groups[]`，在现有 `TaskSpec` 增加可选 `group` 归属。`groups[]` 是按 `name` 引用 `parent` 的**组定义表**，不是逐实例列表；`replicas` 表示每个父实例下创建多少个该组实例。`TaskSpec.group` 指明该 Task 的 Pod 属于哪种组，每个该组实例创建几个该 Task 的 Pod。这样既能表示 `Job → FSDP → EP → worker Pod`，也能在同一个 EP 放多个 Task 角色，或让 launcher 直接属于 Job 根。

```text
VCJob：Job 根 + groups[] 组定义 + tasks[] Pod 来源
          │  控制器编译、生成稳定实例标签
          ▼
PodGroup：根字段 + subGroupPolicy[]，用 parent 连接策略定义
          │  调度器规范化
          ▼
GroupTree：无 parent 是一层，有 parent 是多层；共用同一调度内核
```

不在 `TaskSpec.partitionPolicy` 上递归叠加 `parentPartition`，也不把 `spec.tasks[]` 重命名为 `taskTemplates[]`。`partitionPolicy` 保留为旧的一层分组入口，控制器按原行为生成 PodGroup；无论旧入口还是新入口，调度器最终使用同一组树内核。新 Job 仍使用现有 Task Pod 模板、Pod 名称、Task 角色、任务插件、生命周期和状态计数。

## 建议字段

以下只列**新增**字段；名称是本轮 VCJob 建议，尚非已发布 API。`NetworkTopologySpec` 复用现有 Job/partition 的类型。VCJob 不定义 `topologyAffinity`、`siblingAffinity` 或 `siblingAntiAffinity`；关系规则仅属于 PodGroup API 的直接使用场景，VCJob 本轮不提供透传入口。

```go
type JobSpec struct {
    Groups []GroupSpec `json:"groups,omitempty"`
    // 现有 minAvailable、networkTopology、tasks、queue 等字段保留。
}

type GroupSpec struct {
    Name              string               `json:"name"`
    Parent            string               `json:"parent,omitempty"`
    Replicas          int32                `json:"replicas"`
    MinAvailable      *int32               `json:"minAvailable,omitempty"`
    MinReadyInstances *int32               `json:"minReadyInstances,omitempty"`
    NetworkTopology   *NetworkTopologySpec `json:"networkTopology,omitempty"`
}

type TaskSpec struct {
    Group *TaskGroupSpec `json:"group,omitempty"`
    // 现有 name、replicas、minAvailable、template、policies、dependsOn 等字段保留。
}

type TaskGroupSpec struct {
    Name             string `json:"name"`
    ReplicasPerGroup int32  `json:"replicasPerGroup"`
}
```

`groups[].parent` 省略时，其实例直接隶属 Job 根；非根组引用同 Job 的另一个组定义。`groups[].replicas` 是**每个父实例**的子组数，根的父实例只有一个。`groups[].minAvailable` 是**每个本组实例**需要的后代 Pod 数，对应 PodGroup 的 `subGroupSize`；`groups[].minReadyInstances` 是**每个直接父实例**下至少需要多少个本策略的完整实例，对应 PodGroup 的 `minSubGroups`，不是 Job 总子组数。建议新组模式下两项默认值分别为本组每实例的预期后代 Pod 数、`groups[].replicas`，即默认全员完整；部分 Gang 需显式降低相关层的门槛。`replicas` 与 `minReadyInstances` 应可独立设置，避免把“计划创建多少组”误当成“至少多少组就绪”。

`tasks[].group.name` 指向组定义，可以指叶子，也可以指有子组的内部组；一个 Task 直接属于一种组定义。`replicasPerGroup` 是每个该组实例的该 Task Pod 数，同一组可绑定多个 Task。未设置 `tasks[].group` 的 Task 直接属于 Job 根。`TaskSpec` 原有 `replicas` 仍表示**整个 Task 的 Pod 总数**：对分组 Task，控制器计算 `replicas = replicasPerGroup × 沿 parent 链全部 groups[].replicas 的乘积`；原字段为零时填入计算值，若为正则必须与计算值相等。分组 Task 显式写零与省略无法由现有 `int32` 类型区分，均按“由组树推导”处理；不支持“声明分组但故意创建零 Pod”。这避免修改既有 `TaskSpec.Replicas` 的 Go 类型，又让 Job 状态、插件和 Pod 命名继续看到总副本数。

根级 `spec.minAvailable`、`spec.networkTopology` 继续映射 PodGroup 根的 `minMember`、`networkTopology`；若根 `minAvailable` 省略或为零，先从组树推导各 Task 总副本数，再沿用现有“默认所有 Pod”的意图。新组模式下，**未填写的 `tasks[].minAvailable` 不再隐式产生一个额外的 Task 级 Gang 门槛**；仅显式设置才写入 PodGroup `minTaskMember`。否则即使用户把 FSDP/EP 的门槛降低，现有 Task 默认 `minAvailable=replicas` 仍会把整个 Job 锁成全员 Gang。旧无组 Job 的 Task 默认化保持现状。这是新组模式的条件语义，需要在准入、文档和升级测试中明确。

`spec.networkTopology` 和 `groups[].networkTopology` 分别约束 Job 根及每个组实例的**后代 Pod 聚合范围**；它们不是组与组之间的亲和/反亲和规则。VCJob 侧不增加关系字段，控制器也不从 `groups[].parent` 推导隐含的兄弟组分散或同域要求。PodGroup 的关系 API 与 VCJob 本轮的组树声明相互独立。

## 万卡训练任务示例

下面是**建议 API 示例，当前代码尚不能直接接收**。1,280 个 worker Pod、每 Pod 8 GPU；每 EP 8 Pod/64 GPU，每 FSDP 16 EP/1,024 GPU，共 10 个 FSDP/10,240 GPU。示例只要求各级组自身位于指定的网络拓扑边界内，**不要求不同 FSDP 或 EP 占据不同物理域**；tier 名须与实际 HyperNode 配置一致。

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
  groups:
    - name: fsdp
      replicas: 10                           # Job 根下 10 个 FSDP
      networkTopology:
        mode: hard
        highestTierName: fsdp-domain
    - name: ep
      parent: fsdp
      replicas: 16                           # 每个 FSDP 下 16 个 EP
      networkTopology:
        mode: hard
        highestTierName: ep-domain
  tasks:
    - name: worker
      group: # 每个 EP 下 8 个 worker Pod
        name: ep
        replicasPerGroup: 8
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

默认化后 `tasks[worker].replicas=10×16×8=1280`，FSDP 的 `minAvailable=128`、`minReadyInstances=10`，EP 的 `minAvailable=8`、`minReadyInstances=16`。Job 根的 `minAvailable=1280` 实现整任务全员 Gang；每层门槛独立存在。若要弹性启动，例如每个 FSDP 只需 15 个完整 EP，需同时审视根 `minAvailable`、FSDP 的 `minAvailable`、EP 的 `minReadyInstances` 和显式 Task 门槛，不能只改其中一个数。

四级或更深只需继续添加组定义，例如 `tp` 写 `parent: ep`、`replicas: 4`，并把 worker 绑定到 `tp`、`replicasPerGroup: 2`；Pod 总数仍为 `10×16×4×2=1280`。Task 模板不因增加层级而复制。

## Pod 成员身份及 PodGroup 编译

控制器按 Task 的稳定全局索引和从根到该 Task 所属组的副本数，计算完整组路径。例如 worker 的全局索引 `i∈[0,1279]`，`fsdpIndex = floor(i/(16×8))`，`epIndex = floor(i/8) mod 16`，EP 内索引为 `i mod 8`。`i=0` 属于 `fsdp[0]/ep[0]`，`i=135` 属于 `fsdp[1]/ep[0]`。每次重试、控制器重启及同名 Pod 重建都必须得到相同路径；同名 EP 索引在不同 FSDP 下由完整路径区分。多个 Task 绑定同一组定义时，各 Task 使用自己的 `replicasPerGroup` 计算索引，但相同组实例编号对应同一父子路径。现有 Pod 名称、`volcano.sh/task-spec`、`volcano.sh/task-index` 与训练 rank 来源不改。

为每条组链生成调度器保留的稳定 Pod 标签键和值：worker Pod 同时带 FSDP 实例 ID 与 EP 实例 ID，直接绑定 FSDP 的 Pod 只带 FSDP 键，根直属 Pod 不带组实例键。标签键应由组定义名确定并符合 Kubernetes 标签键长度限制，碰撞在准入时拒绝；不要仅按 `groups[]` 的列表下标生成键，否则重排 YAML 会改变旧 Pod 身份。用户 Pod 模板不得覆盖这些保留键。具体生成键名属于控制器实现契约；下表用可读的 `volcano.sh/group-fsdp-id`、`volcano.sh/group-ep-id` 示意。

| VCJob 输入 | 生成的 PodGroup 策略 |
| --- | --- |
| Job `minAvailable: 1280`、根 `networkTopology` | `spec.minMember: 1280`、`spec.networkTopology` |
| `groups[fsdp]` | `name: fsdp`、`parent: ""`、`matchLabelKeys: [volcano.sh/group-fsdp-id]`、`subGroupSize: 128`、`minSubGroups: 10`、FSDP 网络拓扑 |
| `groups[ep]` | `name: ep`、`parent: fsdp`、`matchLabelKeys: [volcano.sh/group-fsdp-id, volcano.sh/group-ep-id]`、`subGroupSize: 8`、`minSubGroups: 16`、EP 网络拓扑 |
| `tasks[worker].group` | 控制器生成 1,280 个带完整祖先标签的现有 Task Pod；**PodGroup 不保存 Pod 模板** |

各 PodGroup 策略的 `labelSelector` 可使用自身实例键的 `Exists` 条件：FSDP 选择带 FSDP 键的所有后代 Pod，EP 选择带 EP 键的所有后代 Pod；`matchLabelKeys` 是从根到本层的严格有序前缀。这样一个 EP Pod 同时匹配祖先策略和本层策略，调度器按新组树归一化为唯一直属 EP 实例及其 FSDP 祖先。根直属 Pod 未命中这些策略，直接属于根。若有多个根组定义，生成的键与选择器必须保证不会错误命中另一条非祖先分支。

## `partitionPolicy` 与新组 API 的关系

现有 `tasks[].partitionPolicy` **继续受支持，不改字段名、不强制迁移、不原地改写已存 Job**。它的定位是“一个 Task 的等大一层组”的旧声明方式：该 Task 的全部 Pod 按 `partitionSize` 切成 `totalPartitions` 个 partition，控制器仍生成一条以 Task 名为 `name`、以 `volcano.sh/partition-id` 为分组键的 PodGroup `subGroupPolicy`。新 `spec.groups[]` 则是通用的多层组定义入口；二者最终都进入调度器的同一 `GroupTree` 内核，不形成两套放置算法。

概念上，一个旧 `partitionPolicy` 可规范化为 Job 根下的一个组定义及一个 Task 绑定；映射如下，但**不会向用户已存的 Job 自动写入 `groups[]` 或 `tasks[].group`**：

| 旧 `TaskSpec.partitionPolicy` | 新组 API 中的等价声明 | 兼容要点 |
| --- | --- | --- |
| `TaskSpec.name` | `groups[].name`，且 Task `group.name` 指向它 | 旧 PodGroup 策略名继续是 Task 名 |
| `totalPartitions: N` | 根组 `groups[].replicas: N` | 旧 partition 只有一层，父组是 Job 根 |
| `partitionSize: P` | `tasks[].group.replicasPerGroup: P`，`groups[].minAvailable: P` | `TaskSpec.replicas=N×P` 仍成立 |
| `minPartitions: M` | `groups[].minReadyInstances: M` | **必须保留零值**；旧零值不是“默认要求全部 N 组” |
| `networkTopology` | `groups[].networkTopology` | 每个实际 partition 的聚合边界不变 |
| 旧 Task/Job `minAvailable` | 新 Job 中显式保持相同 Task/根门槛 | 不能只搬迁 partition 数而丢失原有 Gang 条件 |
| `volcano.sh/partition-id` | 新组实例的稳定 ID | 语义可对应，但新组模式使用控制器生成的组标签；运行中 Pod 不原地改标签 |

例如下面旧 Job 中一个 Task 被切成 160 个 8-Pod partition，至少 80 个完整 partition 可启动。按当前 [mutating webhook](../../pkg/webhooks/admission/jobs/mutate/mutate_job.go) 的规则，未显式写 Task `minAvailable` 时会补成 `80×8=640`，Job `minAvailable` 再默认成 640：

```yaml
# 现有写法；其余 Pod 模板字段省略
spec:
  tasks:
    - name: worker
      replicas: 1280
      partitionPolicy:
        totalPartitions: 160
        partitionSize: 8
        minPartitions: 80
        networkTopology:
          mode: hard
          highestTierName: ep-domain
```

若用户创建**新的** Job，选择以新组 API 写出同一层组，应显式保存这些旧门槛：

```yaml
# 新 Job 的等价一层声明；其余 Pod 模板字段省略
spec:
  minAvailable: 640
  groups:
    - name: worker
      replicas: 160
      minAvailable: 8
      minReadyInstances: 80
      networkTopology:
        mode: hard
        highestTierName: ep-domain
  tasks:
    - name: worker
      replicas: 1280
      minAvailable: 640
      group:
        name: worker
        replicasPerGroup: 8
```

若旧 `minPartitions` 省略或为零，迁移时必须显式写 `minReadyInstances: 0`，并按旧 Task/Job 默认化结果保留其 `minAvailable`；直接省略新字段会采用新组模式的“默认要求全部实例”语义，不能称为无损转换。任务 Pod 的全局 Task 索引仍可按 `floor(index/partitionSize)` 得到相同的组序号，但旧 Pod 使用 `partition-id` 标签，新 Pod 使用组树标签，所以**只对新建 Job 做清单转换**，不迁移运行中对象的身份。可提供离线转换工具输出新清单并核对计算后的 PodGroup；它不属于新的 API 字段。

把旧的一层 EP partition **升级成两层 FSDP→EP** 时，`totalPartitions: 160` 可结合新增的 FSDP `replicas: 10` 表达为 EP `replicas: 16`，`partitionSize: 8` 变为 worker `replicasPerGroup: 8`。但旧 `minPartitions` 是**整个 Task 范围的总数门槛**，新 EP 的 `minReadyInstances` 是**每个 FSDP 父实例的门槛**。全员场景 `minPartitions: 160` 可自然对应 10 个完整 FSDP、每个 16 个完整 EP；如果旧值是 80，可能表示“5 个完整 FSDP × 16 EP”，也可能表示“10 个 FSDP × 每个 8 EP”，二者拓扑及 Gang 语义不同，**转换工具不能擅自把 80 除以 10**。这类迁移必须让用户选择新的每父实例门槛，并重新核对根与 Task 的 `minAvailable`。

| 旧总门槛为 80 EP 时的两种新意图 | FSDP `minReadyInstances` | FSDP 每实例 `minAvailable` | EP `minReadyInstances` | 根和 worker `minAvailable` |
| --- | ---: | ---: | ---: | ---: |
| 至少 5 个完整 FSDP，每个 16 EP | 5 | 128 | 16 | 640 |
| 10 个 FSDP，每个至少 8 EP | 10 | 64 | 8 | 640 |

两行都有 640 个 Pod 的数值下界，但可接受的组实例与物理域组合不同；部分 Gang 的最终行为还要按统一组树算法验证，不能把这两种配置视为等价。

## 兼容、校验及更新规则

| 输入 | 控制器行为 | 调度器行为 |
| --- | --- | --- |
| 旧 Job，仅 `tasks[]`，可含 `partitionPolicy` | 保留现有 Pod 命名、partition 标签与一层 PodGroup 策略生成 | 旧首匹配语义归一化为一层组树 |
| 新 Job，含 `groups[]` 与 `tasks[].group` | 先展开/默认化总副本数，再生成每层稳定标签和带 `parent` 的 PodGroup 策略 | 多层组树，与旧 Job 共用同一个放置内核 |
| 新 Job 中无 `group` 的 Task | 仍按现有 Task 模板创建 Pod，作为 Job 根直属成员 | 受根 Gang/拓扑约束，不自动归入 EP/FSDP |

第一版规定：有 `groups[]` 的 Job 不同时使用任何 `tasks[].partitionPolicy`，避免一份 Job 中两套组来源、两种默认 Gang 口径和两种 Pod 身份规则相互覆盖；现有仅使用 `partitionPolicy` 的 Job 完全保留。用户想把已有 EP partition 放入 FSDP 父层时，应将该 Task 的旧 `partitionPolicy` 一次性转换为 `groups[ep]` 与 `tasks[worker].group`，再增加 `groups[fsdp]` 和 `ep.parent: fsdp`；不能只给旧 partition 加一个父引用而继续使用旧的全局 `totalPartitions` 语义。`TaskSpec.DependsOn` 仍是 Task 角色之间的依赖，不自动变成“同一个 EP/FSDP 实例内”的依赖。

准入需要检查组名在 `groups[]` 内唯一、Task 名在 `tasks[]` 内唯一（两类名称允许相同）、父引用存在且无环、所有组至少有一个直接或后代 Task、每个 Task 的 `group.name` 可解析、每层 `replicas>0`、`replicasPerGroup>0`、乘积不溢出且展开规模有上限。显式 `tasks[].replicas` 必须等于推导值；`minAvailable` 不得超过每实例 Pod 数，`minReadyInstances` 不得超过每父实例的 `replicas`。物理 tier 不存在等集群动态条件仍在调度时判定。新组 Job 的定义图、绑定、Pod 标签键和已生成路径在有活跃 Pod 后不可原地改变。

初版建议把 `groups[].replicas`、`tasks[].group.replicasPerGroup` 和分组 Task 的总 `replicas` 作为**同一份不可变展开规模**；现有“只改 Task `replicas`”的扩缩容规则只适用于旧模式。原因是改变内层组的副本数会改变全局 Task 索引到组路径的映射，使运行中 Pod 的祖先身份漂移。后续可单独设计保持原路径不变的追加式扩容，不能让现有更新校验误放行。硬网络拓扑约束在有活跃 Pod 时也应先按不可变处理。

## 实施影响与交付边界

1. **API/准入**：更新 Batch v1alpha1 的 `JobSpec`/`TaskSpec`、内部类型与生成代码、CRD schema；`groups[]` 以 `name` 为 map-list 键。修改 Job mutating webhook 的顺序：先编译组树并推导分组 Task `replicas`，再计算 Job 默认 `minAvailable`；新组模式不自动给每个 Task 填满额 `minAvailable`。更新创建/更新校验和规模保护。
2. **控制器**：旧 `partitionPolicy` 继续按现有方式产生一层策略和 `volcano.sh/partition-id`；新 `groups[]` 模式按稳定索引写入整条祖先标签，并编译带 `parent` 的 PodGroup 策略。新模式的 `MinTaskMember` 只包含显式 Task 门槛；`calcPGMinResources` 需按根与组门槛计算安全下界，不能照旧把每个 Task 默认成全员后导致弹性组门槛失效。Job 失败、重试、恢复和状态统计仍沿用现有 Task 对象。
3. **调度器**：不新增 VCJob 专用放置逻辑。控制器产出的 PodGroup 与用户直接创建的 PodGroup 统一进入 [GroupTree 内核](hierarchical-subgroup-scheduler-overview.md)；无 `parent` 是一层树，有 `parent` 是多层树，Gang、拓扑、事务、抢占及状态恢复使用同一算法。
4. **验收**：用 1,280 Pod/160 EP/10 FSDP 验证生成数量、标签前缀、组实例唯一性、PodGroup 映射及重启一致性；覆盖两个 Task 共用 EP、根直属 launcher、旧 `partitionPolicy` 不变、`minPartitions=0` 的无损收编、内层扩容被拒和无可行物理域。对旧 Job 做 Pod 名/标签、Task/Job Gang、PodGroup 策略与调度结果的对照测试。

由于 PodGroup 的 `parent` 和组树调度尚未落地，VCJob 的 `groups[]` 必须与 PodGroup 字段、控制器标签及统一调度内核一起发布；不能先让 API 接受新声明却仍按平铺调度。
