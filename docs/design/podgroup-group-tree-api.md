# PodGroup 如何承载多级组树与组间拓扑关系

> 状态：**PodGroup 层级 API 方案已确定，尚未实现**，2026 年 11 月 11 日。唯一新增的层级结构字段是 `spec.subGroupPolicy[].parent`；本文保留显式 `spec.subGroups[]` 和固定 `parentGroup` 的历史对照，但它们不进入本次 PodGroup API。子组间亲和/反亲和规则仍需独立设计；当前已实现的 `spec.topologyAffinity.podGroupAntiAffinity` 保持原样。VCJob 用户入口优先评估[`spec.workloadTopology[]` 与 `members` 的写法](vcjob-topology-members-api.md)：保留旧 `partitionPolicy`，新声明只表达层级、Gang 和组内 `networkTopology`，不透传亲和/反亲和；早期方案见[历史两方案对照](hierarchical-topology-two-track-plan.md)。调度改动见[概要设计](hierarchical-subgroup-scheduler-overview.md)，关系语义见[组间拓扑关系设计](hierarchical-group-topology-affinity.md)，竞品对照见[竞品比较](podgroup-parent-competitor-comparison.md)。

## 设计结论

推荐方案中，**PodGroup 本身是组树的根，`subGroupPolicy` 的每条策略定义一种 SubGroup 层，`parent` 指向父策略的 `name`**。省略 `parent` 表示直接隶属 PodGroup。每层的实际 SubGroup 实例由 Pod 的稳定标签值生成；无需为 170 个 FSDP/EP 实例创建 170 个 CRD 条目。现有 PodGroup 的 `queue`、`priorityClassName`、`minResources`、`minMember`、`networkTopology` 和 `topologyAffinity.podGroupAntiAffinity` 继续作为整个 PodGroup 的根级语义。完整示例见下文“推荐方案”，调度侧改动见[调度器概要设计](hierarchical-subgroup-scheduler-overview.md)。

当前 [PodGroupSpec](../../staging/src/volcano.sh/apis/pkg/apis/scheduling/v1beta1/types.go)只有一层 `subGroupPolicy`：`SubGroupPolicySpec` 按 selector 与 `matchLabelKeys` 动态生成平铺实例，调度器内部称为 `SubJobInfo`。加 `parent` 后，策略仍是定义，**不是实例**；一个 Pod 同时属于叶子实例和全部祖先实例。PodGroup 的现有跨组反亲和保留；新增的子组间关系在每个父实例内求值，不能把不同 FSDP 下的 EP 混成一组。

## 已确定的字段契约

现有 API 中没有单独的 `SubGroup` 类型，用户所说的“在 subgroup 上加字段”具体落点是 `SubGroupPolicySpec`。版本化和内部 Go 类型都增加同名可选字符串字段，JSON 名称固定为 `parent`，不增加另一个 PodGroup 入口。下面的 protobuf 编号按当前 `v1beta1` 类型已有字段之后追加，实际提交代码时需同步生成：

```go
type SubGroupPolicySpec struct {
    // 现有 name、labelSelector、matchLabelKeys、subGroupSize、minSubGroups、networkTopology 保持原有字段名。
    Parent string `json:"parent,omitempty" protobuf:"bytes,8,opt,name=parent"`
}
```

`parent` 的值引用同一个 PodGroup 内父策略的 `name`；空值表示该策略的实例直接属于 PodGroup。它是**策略定义的引用**，不是 FSDP/EP 等具体实例 ID。实际父实例由 Pod 上该策略及其祖先策略的稳定 `matchLabelKeys` 值前缀确定，因此定义顺序不影响树的身份。`parent` 可以连续引用任意有限层；API 不增加 `grandParent`、`level3`、`parentGroup` 或 `spec.subGroups[]`。

带 `parent` 的对象按以下规则准入与调度：策略名非空且唯一；父引用存在、不可自指或成环；子策略的 `matchLabelKeys` 必须以父策略的完整键序列为**严格有序前缀**，每层至少增加一个键；实际匹配子策略的 Pod 必须同时匹配全部祖先 selector，并具有全部祖先键值。一个 Pod 只能形成一条有效祖先链；缺键、互不为祖先的多重匹配应报告归组错误，不得默默回退到默认子组。为避免运行中改变已绑定 Pod 的身份，有活跃 Pod 时不允许修改策略的 `name`、`parent`、分组键或 selector；如需迁移，应创建新的 PodGroup/Job。

**输入归一化规则**按 PodGroup 是否使用 `parent` 选择：完全不含 `parent` 的旧对象沿用当前列表首匹配、默认组、单层 `subGroupSize` 与全策略族 `minSubGroups` 语义，并规范成一层组树；使用 `parent` 的新对象按祖先链构建多层实例树，直接属于 PodGroup 的策略仍按根作用域统计 `minSubGroups`，子策略的 `minSubGroups` 按**每个实际父实例**统计完整直接孩子，`subGroupSize` 统计该实例的后代 Pod。**归一化之后，旧/新对象调用同一套组树 Gang、拓扑求值、放置、事务回滚和抢占算法，不存在两套调度入口。**旧对象不因默认化被写入空 `parent` 或其他新字段。若新对象含多个根策略，同一个 Pod 命中互不为祖先的分支则视为歧义，不能沿用旧首匹配顺序。

这个决策只冻结**层级表达**。PodGroup 间既有反亲和保持不变；子组间软/硬亲和与反亲和的字段名称、term 形状及父实例作用域另按[关系设计](hierarchical-group-topology-affinity.md)评审，不能把 `parent` 当作隐含的亲和或反亲和。API 字段应与 webhook、CRD schema、控制器标签生成及调度器树形归组**一起发布**，避免出现 API 接受 `parent` 而调度器仍按平铺方式放置的中间状态。

| 现有 `subGroupPolicy` | 当前语义 | 对照候选 `subGroups` 中的对应能力 |
| --- | --- | --- |
| `name` | 策略族名，VCJob 通常填 Task 名 | SubGroup 定义名；PodSet 名仍保存 Task/角色名，不能直接把旧 `name` 当作 EP 实例名 |
| `labelSelector` + `matchLabelKeys` | 按 Pod 标签值动态发现实际实例 | `parent` + `replicas` 定义预期实例，Pod 用稳定 `subgroup-path` 归属 |
| `subGroupSize` | 每个实际实例的 Pod Gang 门槛 | 相应 SubGroup 的 `gang.minMember` |
| `minSubGroups` | 此策略族至少几个实例满足调度条件 | 父组按子组定义名统计的完整孩子门槛；与根级 Pod 数门槛分开 |
| `networkTopology` | 每个实际实例的聚合边界 | 相应 SubGroup 的 `networkTopology` |

## 对照候选：显式 SubGroup 定义

下面是未选用的显式定义候选，用于说明它与推荐方案在预先声明实例数、成员槽位上的差异。它通常由 VCJob 控制器生成。`podGroupAntiAffinity` 已是现有字段，`subGroups` 与组内关系字段为提案；以下字段、Pod 路径注解和转换规则**不是推荐方案的必需字段**。物理 tier 名只是示例，集群必须提供对应 HyperNode 层级。

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: training-10240-pg
  labels:
    training-pool: large
spec:
  queue: train
  minMember: 1280
  networkTopology:
    mode: hard
    highestTierName: training-domain
  topologyAffinity:
    podGroupAntiAffinity:
      preferred:
        - podGroupSelector:
            matchLabels:
              training-pool: large
          topologyTierName: training-domain
          weight: 50
    subGroupAntiAffinity:
      required:
        - subGroupRefs:
            - fsdp
          topologyTierName: fsdp-domain
  subGroups:
    - name: fsdp
      replicas: 10
      gang:
        minMember: 128
      networkTopology:
        mode: hard
        highestTierName: fsdp-domain
      topologyAffinity:
        subGroupAntiAffinity:
          preferred:
            - subGroupRefs:
                - ep
              topologyTierName: ep-domain
              weight: 80
    - name: ep
      parent: fsdp
      replicas: 16
      gang:
        minMember: 8
      networkTopology:
        mode: hard
        highestTierName: ep-domain
      podSets:
        - name: worker
          replicas: 8
```

这份 PodGroup 只含 **2 个 SubGroup 定义**，调度会话展开成 1 个 PodGroup 根、10 个 FSDP SubGroup、160 个 EP SubGroup。`podSets[].name: worker` 是一个符号化的成员集合名，不是 Pod 模板，也不是另一个 CRD；每个 EP 实例预期有 8 个 `worker` Pod。组成员数可以由 `10 × 16 × 8` 验证，Pod 的资源请求仍以实际 Pod 对象为准。`spec.minMember: 1280` 负责根级全员 Gang；每个 FSDP 的 `gang.minMember: 128` 和每个 EP 的 `gang.minMember: 8` 负责局部完整性。根级若需「至少 N 个完整子组」，应在根级增加明确的按子组定义名选择的门槛，而不能把现有 `minMember` 误解为子组数。

### 每个字段的归属

| PodGroup 字段 | 定义的范围 | 与现有字段的关系 |
| --- | --- | --- |
| `spec.minMember` | 根级 Pod 就绪门槛 | 保留；目标 VCJob 根组的 `gang.minAvailable` 转换到这里 |
| `spec.networkTopology` | 整个 PodGroup 的聚合边界 | 保留；目标 VCJob 根组的 `networkTopology` 转换到这里 |
| `spec.topologyAffinity.podGroupAntiAffinity` | 当前 PodGroup 对其他 PodGroup 的硬/软反亲和 | **已存在**，保持 selector、tier、weight 及单向规则语义 |
| `spec.subGroups[]` | PodGroup 下的 SubGroup 定义模板 | **新增**；`name` 在本 PodGroup 内唯一，`parent` 省略表示直接子组 |
| `subGroups[].replicas` | 每个父实例下有多少个该定义的子组实例 | **新增**；`fsdp: 10`、`ep: 16` 只写一次 |
| `spec.podSets[]` / `subGroups[].podSets[]` | 根或该子组下的直接 Pod 成员集合及相对 Pod 数 | **新增**；由 Pod 注解给出具体实例和槽位 |
| `subGroups[].networkTopology` | 该子组实例全部后代的聚合边界 | **新增**；与祖先硬约束求交 |
| 根或子组的 `topologyAffinity.subGroupAffinity/subGroupAntiAffinity` | 当前父实例的直接子组间在指定 tier 的硬/软关系 | **新增**；`subGroupRefs` 只选直接孩子，不跨父实例 |
| `subGroups[].gang` | 局部 Pod/完整直接子组门槛 | **可扩展**；根级 Pod 数仍由 `spec.minMember` 管 |

PodGroup 已是根，不再额外创建名为 `training` 的根 SubGroup；VCJob 控制器把根值提升到 `spec.networkTopology` 和 `spec.minMember`，把根的直接子组关系放到顶层 `spec.topologyAffinity.subGroup*`。`minResources` 保持整个 PodGroup 的根级资源条件，不能简单复用作每个 FSDP 的资源下界。

每个 SubGroup 定义只有一个 `parent`，`replicas` 为正数；定义之间必须无环且都能从 PodGroup 根到达。一个定义在每个父实例下重复展开，最终实例由**完整路径**区分。`subGroupRefs` 只能指向当前父定义的直接孩子，选中同名孩子时比较该父实例下展开的全部兄弟实例。根和非根均可有直接 `podSets`，同一 Pod 只能落在一个槽位。需要让直接 Pod 参与「子组之间」的关系时，应把该 PodSet 包成一个 SubGroup；不能把 PodSet 名字直接填入 `subGroupRefs`。

对应的 Go API 可按下面的轮廓定义；这里省略既有 PodGroup 字段、校验标记和序列化生成代码，名称仍属提案：

```go
type PodGroupSpec struct {
    SubGroups []SubGroupSpec `json:"subGroups,omitempty"`
    PodSets   []PodSetSpec   `json:"podSets,omitempty"`
}

type SubGroupSpec struct {
    Name             string                        `json:"name"`
    Parent           string                        `json:"parent,omitempty"`
    Replicas         int32                         `json:"replicas"`
    PodSets          []PodSetSpec                  `json:"podSets,omitempty"`
    NetworkTopology  *NetworkTopologySpec          `json:"networkTopology,omitempty"`
    TopologyAffinity *SubGroupTopologyAffinitySpec `json:"topologyAffinity,omitempty"`
    Gang             *SubGroupGangSpec             `json:"gang,omitempty"`
}

type PodSetSpec struct {
    Name     string `json:"name"`
    Replicas int32  `json:"replicas"`
}

type SubGroupTopologyAffinitySpec struct {
    SubGroupAffinity     *SubGroupRelationPolicy `json:"subGroupAffinity,omitempty"`
    SubGroupAntiAffinity *SubGroupRelationPolicy `json:"subGroupAntiAffinity,omitempty"`
}
```

顶层现有 `TopologyAffinitySpec` 增加 `SubGroupAffinity`、`SubGroupAntiAffinity` 两项，用于 PodGroup 的直接孩子；非根 `SubGroupTopologyAffinitySpec` 使用相同关系结构管理自己的直接孩子。`SubGroupRelationPolicy` 承载 `required/preferred` term，term 内含 `subGroupRefs`、`topologyTierName`/`topologyTier`、可选 `weight`，反亲和 term 还可选 `pairing: crossRefs`；`SubGroupGangSpec` 至少预留 `minMember` 与按子组定义名统计的完整孩子门槛。PodGroup 间规则仍使用现有 `podGroupSelector`，子组间规则使用 `subGroupRefs`，两者不共用选择器或作用域。

CRD Schema 可把 `subGroups[]` 声明为以 `name` 为键的 map-list，保证定义唯一性；`podSets[]` 也按 `name` 唯一。Pod 顺序与训练 rank 由各级稳定的实例序号和 PodSet 成员序号决定，不依赖 `subGroups[]` 列表顺序；`subGroupRefs` 作为不重复的集合校验。父引用、环、展开规模、期望 Pod 总数及 term 冲突仍需 webhook 做跨字段校验，不能只依赖单字段 OpenAPI 规则。

### 显式定义候选中 Pod 怎样加入 SubGroup

现有 PodGroup 归属注解 `scheduling.k8s.io/group-name` 保留。对新 `subGroups`，建议再要求三个**提议注解**，由 VCJob 控制器写入；直接创建 Pod 的上层控制器也可写入：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: worker-0
  annotations:
    scheduling.k8s.io/group-name: training-10240-pg
    volcano.sh/subgroup-path: fsdp[0]/ep[0]
    volcano.sh/pod-set: worker
    volcano.sh/member-index: "0"
spec:
  schedulerName: volcano
  containers:
    - name: trainer
      image: example.com/trainer:latest
      resources:
        requests:
          nvidia.com/gpu: 8
        limits:
          nvidia.com/gpu: 8
```

路径语法固定为 `subGroupName[零起始序号]/...`，相对于所属 PodGroup；直接属于根的 Pod 使用 `subgroup-path: "."`。例如第二个 FSDP 下第三个 EP 的第一个 Pod 写 `fsdp[1]/ep[2]`、`pod-set: worker`、`member-index: "0"`。四元组 `(PodGroup UID, subgroup-path, pod-set, member-index)` 唯一确定一个成员槽位；同一槽位的重复活跃 Pod 应被拒绝或使该 Job 暂停调度，并给出明确事件，不能任取一个。完整路径放在 annotation，避免长路径作为 label 值时的长度限制。Pod 名称与路径可以独立，但重试时这些注解必须稳定。PodGroup 规则只负责调度归属，不替代 VCJob 的 Pod 模板与生命周期控制。

Pod 数尚未创建齐全时，组树已知道**预期**成员槽位，但不知道缺失 Pod 的资源请求；不得凭空把缺失 Pod 算作 Ready。全员 Gang 算例中，`minMember: 1280` 会等待全部成员出现并可试放。若控制器想提前为缺失 Pod 做资源预筛，可显式提供可信的模板资源摘要，不能从 `podSets[].name` 猜测。

### 显式定义候选中 VCJob 到 PodGroup 的规范化转换

| VCJob 目标 API | 生成的 PodGroup / Pod |
| --- | --- |
| `spec.workload.groups[root].gang.minAvailable: 1280` | `PodGroup.spec.minMember: 1280` |
| 根组 `networkTopology` | `PodGroup.spec.networkTopology` |
| `spec.topologyAffinity.podGroupAntiAffinity` | `PodGroup.spec.topologyAffinity.podGroupAntiAffinity`；PodGroup 标签与 Job 标签保持一致 |
| 根组的 `childGroup*` 关系 | `PodGroup.spec.topologyAffinity.subGroup*`；选择根下的直接 SubGroup |
| 非根 `groups[]` 与 `members[].groupRef` | 归一化成 `PodGroup.spec.subGroups[]` 的 `name`、`parent`、`replicas`；同一组定义若被不同父组复用，应复制成不同的 SubGroup 定义名 |
| 非根组的 `childGroup*` 关系 | 放到对应父 `subGroups[].topologyAffinity.subGroup*`，只影响该父实例的直接孩子 |
| `members[].taskRef: worker` | 放到所属组的 `podSets[]`；Pod 模板留在 VCJob，不复制到 PodGroup |
| VCJob 展开的组路径、任务模板名、模板内序号 | 三个 Pod 归属注解 `subgroup-path`、`pod-set`、`member-index` |

这个转换是**从用户工作负载 API 到调度 API**，不是 Kubernetes CRD 版本 conversion webhook；旧 `spec.tasks` 与旧 `subGroupPolicy` 保持原有外部声明和归组语义，进入调度器后仍规范成同一个组树模型。旧 Pod 的 `volcano.sh/task-spec`、`volcano.sh/task-index`、`volcano.sh/partition-id` 不改，新增注解只给使用显式定义候选的 Pod。控制器生成的 PodGroup 应带 Job OwnerReference；PodGroup 的身份、队列和现有 Root placement 注解保持原逻辑。

调度器内部同时接收两种输入并统一为组树：旧 `subGroupPolicy` 生成一个**虚拟策略族节点**，其每组 `matchLabelKeys` 值生成一个实际 SubGroup 实例；没有匹配策略的 Pod 继续归入现有默认组。虚拟策略族承载旧 `minSubGroups`，实际实例承载旧 `subGroupSize` 和 `networkTopology`。这是一种**运行时语义适配**，不会自动改写已存 PodGroup，也不能假装旧策略具备固定 `replicas`：任意字符串标签值的实例数量可能在 Pod 创建前未知。能确定 `totalPartitions` 与稳定数字 ID 的旧 VCJob，可由迁移工具另行生成显式 `subGroups` 和路径注解；迁移前后必须对比 Gang、拓扑和缺失 Pod 的行为。

## 推荐方案：`subGroupPolicy + parent`，可支持任意有限深度

`parent` 指向**父策略名**；子策略的 `matchLabelKeys` 以前者的键序列为前缀，就能用现有标签归组接口表达多级 SubGroup，不需要新增 `spec.subGroups[]`。对本算例，Pod 需要同时带稳定的 `volcano.sh/fsdp-id` 和 `volcano.sh/ep-id` 标签：

```yaml
spec:
  minMember: 1280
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
        highestTierName: fsdp-domain
    - name: ep
      parent: fsdp                        # 唯一新增的结构字段
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 8
      minSubGroups: 16                    # 新语义：每个 FSDP 至少 16 个 EP
      networkTopology:
        mode: hard
        highestTierName: ep-domain
```

这是**只新增一个结构字段，不是只改一行代码**。当前调度器按策略列表取第一个匹配项，一个 Pod 只关联一个 `SubJobInfo`（`TaskToSubJob` 是单值），而父、子策略都要匹配同一批 worker Pod。需要在输入归一化时区分旧首匹配与新祖先链，确保每个 Pod 归属一个直属实例并可找到全部祖先；建立 `(PodGroup UID, 策略名, 父实例键, 本实例键)` 的稳定身份；在每个父实例内统计子组的 `minSubGroups`；由统一调度内核逐层计算 Gang、拓扑域、关系规则与事务回滚。**完全不含 `parent` 的旧 PodGroup**先按原先的平铺、首个匹配规则归组，再作为一层树进入同一个调度内核；新组树的根策略虽然自己不写 `parent`，仍参与祖先链。若只写 `parent: fsdp` 而不约束两层实例键，`ep-7` 究竟属于哪个 FSDP 不能确定。

| 比较点 | 现有 `subGroupPolicy` 加 `parent` | 新 `subGroups[]` 显式定义 |
| --- | --- | --- |
| 实例从哪里来 | Pod 的标签组合动态发现；Pod 未出现前通常不知道总数 | `replicas` 先给出预期结构和槽位 |
| Pod 如何归组 | 延续 `labelSelector` 与 `matchLabelKeys`，要求父键是子键前缀 | 使用稳定的 `subgroup-path`、PodSet 和成员序号 |
| 同一 Pod 属于多层 | 必须重写现有单 SubJob 归属模型 | 同样必须建立祖先链，调度核心改动相近 |
| 旧字段语义 | `minSubGroups` 在有 `parent` 时变为**每个父实例**的门槛，需要清楚声明条件语义 | 局部 Gang 可用新字段单独命名，不复用旧字段 |
| 适用场景 | 现有 partition、基于标签的动态分组；可接多级，只要各层实例键稳定 | 创建 Pod 前需要完整树和预期人数，或要显式跨角色成员槽位 |

选择标签定义子组身份后，PodGroup 外部 API 复用 `subGroupPolicy + parent`。显式 `subGroups[]` 并非多级调度的必要条件；若未来确实需要在 Pod 创建前验证完整实例树和槽位，再单独评估实例数/成员数声明。子组间软/硬亲和、反亲和仍需新增父实例作用域的规则；`parent` 自身只表达归属，不表达组间关系。

### 四级及更深的表达

“级”应明确计数：`PodGroup → FSDP → EP → Pod` 是**三级组作用域**（根 + 两层 SubGroup），也是四层节点路径。若要在 EP 之下再加 TP 层，追加一条 `parent: ep` 的策略即可；层数由 `parent` 链决定，API 不需要 `grandParent`、`level3` 等字段。例如把原先每个 64 卡 EP 的 8 个 Pod 进一步划成 4 个 TP，每个 TP 有 2 个 8 卡 Pod：

```yaml
spec:
  minMember: 1280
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
        highestTierName: fsdp-domain
    - name: ep
      parent: fsdp
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 8
      minSubGroups: 16  # 每个 FSDP 实例至少 16 个 EP
      networkTopology:
        mode: hard
        highestTierName: ep-domain
    - name: tp
      parent: ep
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/tp-id
      subGroupSize: 2
      minSubGroups: 4   # 每个 EP 实例至少 4 个 TP
      networkTopology:
        mode: hard
        highestTierName: tp-domain
```

此时仍为 `10 × 16 × 4 × 2 = 1280` 个 Pod、10,240 张 GPU。一个 Pod 的三个标签值如 `fsdp-id=3, ep-id=7, tp-id=2`，对应同一条 `PodGroup/fsdp[3]/ep[7]/tp[2]/Pod` 祖先链。这里 `TP` 仅用于演示加层；真实 TP、EP 是否需要独立拓扑约束，应由训练通信模式和物理网络决定。

定义层级不等于声明全部实例：`minSubGroups` 是**最低完整子组数**，不是期望总数，`subGroupSize` 是每个实例的 Pod 门槛，根的 `minMember` 是根级 Pod 门槛。上述全员 Gang 的示例依靠 `minMember: 1280` 和稳定的 Pod 生成数；若需要在 Pod 全部创建前校验“恰好 10 × 16 × 4 个子组”，应另加显式总数/实例约束，不能把 `minSubGroups` 偷换成总数。

### 准入和运行时不变量

1. 策略名唯一、`parent` 必须存在且无环；每条策略最终到达 PodGroup 根。`parent` 是策略定义引用，实例身份至少由 `(PodGroup UID, 策略名, 完整标签值前缀)` 构成，不能只靠策略名或最后一层 ID。
2. 子策略的 `matchLabelKeys` 必须包含父策略的完整有序前缀；Pod 进入子策略时也必须满足父策略 selector，且所有祖先键都有值。一个 Pod 只能形成一条有效叶子路径；缺键、多条互不为祖先的匹配路径、同键不同值均应拒绝或使 Job 明确不可调度，不能静默选择第一条。
3. 完全不含 `parent` 的旧 PodGroup 在输入归一化时保持现有平铺匹配顺序和 `minSubGroups` 全策略族语义；出现 `parent` 的 PodGroup 在输入归一化时构建祖先链。两者之后共用组树调度内核。根策略的 `minSubGroups` 仍在 PodGroup 根作用域计数，子策略的 `minSubGroups` 才按**每个实际父实例**统计完整直接子组。父实例在子 Pod 首次出现时生成，重启后可从稳定标签重建。
4. 每层硬拓扑域必须容纳其全部后代；子域应位于选定父域之内。子组间亲和/反亲和只比较同一父实例的直接孩子，硬关系先过滤，软关系再评分。标签归组与拓扑关系需要在抢占、回收、预选、状态恢复中使用同一套语义。
5. API 结构没有固定的 3/4 级上限，但可运行的深度和实例数必须有限。准入应限制深度、总实例数及展开工作量，并用压测确定默认值；不能把“字段可递归”误说成“调度器对任意规模无限制”。

上述规则适合每层实例可由稳定标签前缀标识的任务。若一个 Pod 需要同时属于两条非祖先分支，或一条策略要在不同父实例下使用不同成员/拓扑规则，单一 `parent` 树不足，应另行设计显式实例映射或分离策略；不能用策略顺序碰运气。

## 历史对照：固定父层 PodGroup 方案（未选用）

以下只保留早期固定 FSDP 父层方案作为对照，**不应按此 YAML 实现 PodGroup API**。它曾建议给现有 `SubGroupPolicySpec` 增加 `totalSubGroups`、`parentGroup` 和同类兄弟关系；现在层级 API 已选 `parent`，VCJob 即使保留固定 `parentPartition` 用户入口，也应由控制器生成 FSDP 与 EP 两条 `subGroupPolicy`，而不是生成 `parentGroup`。此例原先用 `matchLabelKeys: [volcano.sh/partition-id]` 将 Pod 划成 160 个 EP。

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: training-10240-pg
  labels:
    training-pool: large
spec:
  queue: train
  minMember: 1280
  networkTopology:
    mode: hard
    highestTierName: training-domain
  topologyAffinity:
    podGroupAntiAffinity:
      preferred:
        - podGroupSelector:
            matchLabels:
              training-pool: large
          topologyTierName: training-domain
          weight: 50
  subGroupPolicy:
    - name: worker
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/partition-id
      totalSubGroups: 160               # 新增：期望的 EP 数，不等于 minSubGroups
      subGroupSize: 8
      minSubGroups: 160
      networkTopology:
        mode: hard
        highestTierName: ep-domain
      topologyAffinity:                 # 新增：同一 FSDP 内的 EP 兄弟
        siblingAntiAffinity:
          preferred:
            - topologyTierName: ep-domain
              weight: 80
      parentGroup:                      # 新增：每 16 个 EP 一个 FSDP
        subGroupsPerParent: 16
        networkTopology:
          mode: hard
          highestTierName: fsdp-domain
        topologyAffinity:               # 新增：同一 Task 下的 FSDP 兄弟
          siblingAntiAffinity:
            required:
              - topologyTierName: fsdp-domain
```

`totalSubGroups` 明确期望实例数，不能用已有的 `minSubGroups` 代替：后者是**最低就绪数**，不是总数。对 VCJob，控制器从 `partitionPolicy.totalPartitions` 复制；PodGroup 准入检查 `totalSubGroups % subGroupsPerParent == 0`、`minSubGroups <= totalSubGroups` 及使用数字 partition ID 的策略配置。Pod 创建或调度时再检查实际 partition ID 是否在 0～159 范围内、是否重复、每组是否超出 8 个成员；全部成员出现后才能核对 ID 连续性。直接手写 PodGroup 若使用此特例，也必须提供同样的数字 ID 与成员约束；其 `parentGroup` 不能自动适用于现有任意字符串 `matchLabelKeys`。不携带这些新字段的旧 PodGroup 保持原有语义。

这个未选方案的 PodGroup 固定为 `PodGroup → parentGroup(FSDP) → 现有 SubJob(EP)`，无法自然增加第四层；采用 `parent` 后不再需要这条固定父层 API。若 VCJob 侧继续提供更简洁的两层 `parentPartition`，它只是上层便捷声明，转换目标仍是统一的 `subGroupPolicy[].parent`。

## 兼容、校验和状态边界

| 事项 | 已定层级 API 的规则 |
| --- | --- |
| 旧 PodGroup | 所有策略均不设置 `parent` 时，`minMember`、`networkTopology`、`subGroupPolicy` 的首匹配与全局 `minSubGroups`、PodGroup 间反亲和保持现状 |
| 调度入口 | 无 `parent` 归一化为一层树，有 `parent` 归一化为多层树；两者共用一个 Gang/拓扑/放置/抢占内核 |
| 唯一层级入口 | 只增加 `subGroupPolicy[].parent`；不发布 `spec.subGroups[]` 或 `parentGroup` |
| 根字段 | `spec.minMember`、`spec.networkTopology` 是唯一根级 Pod Gang 和拓扑值；PodGroup 就是根，不重复创建根 SubGroup |
| 结构校验 | 对使用 `parent` 的策略检查名称唯一、父引用存在、无环、严格键前缀、深度与实际实例数受保护 |
| Pod 归属 | 标签键值唯一确定实例祖先链；命中子策略却缺少祖先键、或命中互不为祖先的分支，不能静默选择第一条 |
| 更新与恢复 | 已有活跃 Pod 时不原地改变组身份字段；组占用域从实际 Pod 节点与 HyperNode 树重建，不能仅相信旧 LCA |
| Status | 保留 PodGroup 聚合状态；首版不把所有动态组实例写入 `status`，事件和诊断携带组路径、规则、tier 与失败原因 |

实现至少会触及 PodGroup 公共和内部 API、CRD/生成代码、PodGroup/VCJob 准入、Job 控制器、SchedulerCache/Session 的树建模、`allocate`、`gang`、`network-topology-aware`、`group-topology-affinity`、抢占/回收与 nomination。完整的软/硬组间关系还要求带策略的 Pod 不从未检查组关系的 `backfill` 路径绕过。旧/新对象并存期间，对旧 PodGroup 的归组与 Gang 结果做对照测试，再灰度开放 `parent`。
