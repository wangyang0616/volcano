# 多级任务组的拓扑亲和与反亲和 API 设计

> 状态：**PodGroup 关系 API 设计提案**，2026 年 11 月 11 日。PodGroup 的层级结构已确定为 `spec.subGroupPolicy[].parent`，但本文的子组间软/硬亲和、反亲和字段尚未冻结或实现。当前仓库已实现 PodGroup 级 `spec.topologyAffinity.podGroupAntiAffinity` 的 `required/preferred`；[现有 PodGroup 设计文档](group-topology-affinity.md)中的 `subGroupAffinity`、`subGroupAntiAffinity` 仍为未落地提案。**当前 VCJob 方案是 `spec.workloadTopology[]`，只表达层级、Gang 和组内网络拓扑，不增加或透传亲和/反亲和字段**，见[主设计文档](vcjob-topology-members-api.md)。下文带 `spec.workload.groups + taskTemplates`、`spec.topologyAffinity`、固定父 partition 的 VCJob YAML 均是早期候选，不是实施建议。本文与[两种历史方案对照](hierarchical-topology-two-track-plan.md)、[已定 PodGroup 字段契约](podgroup-group-tree-api.md)一起阅读。

## 先区分四种不同的调度意图

| 意图 | 示例 | 对象与约束 |
| --- | --- | --- |
| 组内聚合 | 一个 EP 的 8 个 Pod 放在同一个 EP 域 | 组自身的 `networkTopology`，约束其全部后代 |
| 子组间亲和 | 同一实例的 Prefill 与 Decode 组处于同一个 supernode | 同一父组下选定子组之间的拓扑关系 |
| 子组间反亲和 | 同一 FSDP 下的 16 个 EP 尽量分散到不同 rack | 同一父组下选定子组之间的拓扑关系 |
| PodGroup 间反亲和 | 两个训练 Job 放在不同训练域 | 现有 PodGroup 的 `topologyAffinity.podGroupAntiAffinity` |

`networkTopology.mode: soft` 表示放松**单个组的聚合边界**；`topologyAffinity.*AntiAffinity.preferred` 表示**多个组之间**尽量分开。二者不能互相替代。Pod 模板中的 Kubernetes `podAffinity/podAntiAffinity` 继续处理 Pod 级关系，不承担 EP/FSDP 组实例间的事务式调度。

## 现有实现与对齐原则

当前 [PodGroup API](../../staging/src/volcano.sh/apis/pkg/apis/scheduling/v1beta1/types.go) 的 `TopologyAffinitySpec` 仅含 `PodGroupAntiAffinity`，其 term 具有 `podGroupSelector`、可选 `namespaceSelector`、`topologyTierName`/`topologyTier`、可选 `weight`。`required` 为硬约束，`preferred` 为软评分；`weight` 在 preferred 中取 1～100。调度器的 [`group-topology-affinity` 插件](../../pkg/scheduler/plugins/group-topology-affinity/group_topology_affinity.go)已实现跨 PodGroup 的候选过滤和评分。现有 [VCJob API](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go)没有 `topologyAffinity` 字段，[Job 控制器](../../pkg/controllers/job/job_controller_actions.go)生成 PodGroup 时也未设置该字段；因此不能假设给 VCJob 直接写 PodGroup 反亲和即可被传递。

建议保持现有 PodGroup 字段和语义不变，并在 VCJob 顶层新增可选的 `spec.topologyAffinity.podGroupAntiAffinity`，按字段值映射到其生成的 PodGroup。VCJob API 可定义自己的 term 类型，由控制器显式转换，不必让 Batch API 直接依赖 Scheduling API 的版本化 Go 类型。Job 的 `metadata.labels` 已在创建 PodGroup 时复制，更新时还要明确同步或禁止改变参与 selector 的标签，避免选中结果与 VCJob 不一致。现有 PodGroup 反亲和是**发起方单向规则**：若要两份工作负载始终相互隔离，应让两方都声明匹配规则。相反，本文的**同一父组内部关系**是编译后的成对约束，作为该父组的整体放置条件；不因子组试放顺序而变成单向。

## 目标方案 A：把子组关系声明在共同父组

组自身的 `networkTopology` 回答“该组在哪里聚合”，父组的 `topologyAffinity` 回答“它的直接子组之间怎样相处”。这是关系的自然作用域：同一组定义在不同父实例下复用时，规则分别作用于每个父实例，不会把 `fsdp-0/ep-0` 与 `fsdp-1/ep-0` 错误地当成同一批兄弟。建议的结构如下；字段名仍需 API 评审：

```yaml
metadata:
  labels:
    training-pool: large
spec:
  topologyAffinity:                 # VCJob -> 生成的 PodGroup；字段为提案
    podGroupAntiAffinity:
      preferred:
        - podGroupSelector:
            matchLabels:
              training-pool: large
          topologyTierName: training-domain
          weight: 50
  workload:
    root: training
    groups:
      - name: training
        networkTopology:
          mode: hard
          highestTierName: training-domain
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
                topologyTierName: fsdp-domain
      - name: fsdp
        networkTopology:
          mode: hard
          highestTierName: fsdp-domain
        members:
          - groupRef: ep
            replicas: 16
        topologyAffinity:
          childGroupAntiAffinity:
            preferred:
              - groupRefs:
                  - ep
                topologyTierName: ep-domain
                weight: 80
      - name: ep
        networkTopology:
          mode: hard
          highestTierName: ep-domain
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

这里每个 FSDP 的 16 个 EP **尽量**占用不同 `ep-domain`，资源不够时允许同域；10 个 FSDP **必须**占用不同 `fsdp-domain`。为了满足后者，选中的 `training-domain` 至少要包含 10 个可承载完整 FSDP 的 `fsdp-domain`；物理上不满足时，Job 保持 Pending，硬约束不会自动降级。`training-pool` 是示例 PodGroup 标签，用户需给 VCJob 的 `metadata.labels` 设置相同标签并确保有多个训练域，否则顶层软规则没有可比较的同类工作负载。完整 Pod 模板和 10×16×8 展开语义见[两种方案对照](hierarchical-topology-two-track-plan.md)。

关系 term 的提议语义：

| 字段 | 语义 |
| --- | --- |
| `groupRefs` | 只选择当前父组 `members[].groupRef` 指向的直接子组实例；不跨父实例，也不选直接 `taskRef` Pod |
| `topologyTierName` / `topologyTier` | 二选一，指定对比用的 HyperNode 层级，与现有 PodGroup 反亲和 term 一致 |
| `required` | 硬条件；不满足时整个候选父域试放失败并回滚 |
| `preferred`、`weight` | 软条件和 1～100 的权重；参与候选解排序，不会放宽任何硬条件 |
| `childGroupAffinity` | 所有选中子组的后代 Pod 必须位于**同一个**对比层级域；preferred 时优先同域 |
| `childGroupAntiAffinity` | 默认选中子组实例**两两**不共享对比层级域；preferred 时尽量减少同域冲突 |
| `pairing: crossRefs` | 可选扩展，仅限制不同 `groupRef` 的实例之间；同一 ref 的实例可共享域。默认 `all`，避免依据 `groupRefs` 数量隐式切换语义 |

如果未来需要仅匹配同序号实例（例如 `prefill-3` 与 `decode-3` 亲和），应增加明确的成员配对键或路径规则；不能把列表顺序或 Pod rank 偷偷作为默认配对方式。第一版的组关系只选择**直接子组实例**。若业务要把 EP 跨所有 FSDP 反亲和，应先分析父层树结构与可行域，再设计显式的祖先作用域，不能把“同一个 `ep` 组定义”误解释成全 Job 的 160 个 EP 同一规则。

对于异构子组，`childGroupAffinity` 和 `childGroupAntiAffinity` 可以组合。例如同一实例下 Prefill 与 Decode 必须处于一个 supernode，但同类 Prefill shard 要分散到不同 rack：

```yaml
groups:
  - name: instance
    members:
      - groupRef: prefill
        replicas: 4
      - groupRef: decode
        replicas: 2
    topologyAffinity:
      childGroupAffinity:
        required:
          - groupRefs:
              - prefill
              - decode
            topologyTierName: supernode
      childGroupAntiAffinity:
        required:
          - groupRefs:
              - prefill
            topologyTierName: rack
          - groupRefs:
              - decode
            topologyTierName: rack
```

这里 `prefill`、`decode` 分别还要有组定义和 Task 模板。若两种角色之间也不能共用 rack，再加一项 `groupRefs: [prefill, decode]`、`pairing: crossRefs` 的 rack 反亲和。对于同一对子组，硬亲和的层级必须**严格高于**硬反亲和的层级：supernode 同域、rack 异域可成立；在同一 rack 同域又异域不可成立。更低层级的硬亲和加更高层级的硬反亲和也不可能成立。

### 与现有 PodGroup 和未实现的 SubGroup 草案的关系

推荐组树方案在 PodGroup 现有 `spec.subGroupPolicy[]` 上增加 `parent`，保留已有 `spec.topologyAffinity.podGroupAntiAffinity`。PodGroup 本身是根；每条策略定义一个 SubGroup 类别，实际实例由 Pod 的稳定标签前缀生成。VCJob 中父组的 `childGroup*` 规则转换到 PodGroup 根或对应父策略的 `topologyAffinity.subGroup*`，只比较该父实例的直接孩子。直接创建的 Pod 继续携带现有 PodGroup 归属注解，并带每层稳定实例 ID 标签；不要求完整路径注解或成员槽位注解。不会为每个展开的 EP/FSDP 创建 PodGroup CRD。旧的无 `parent` 平铺策略继续按原规则适配为内部组树。显式 `spec.subGroups[]` 与 Pod 路径注解的对照候选见[PodGroup 具体 API](podgroup-group-tree-api.md)。

现有[PodGroup 拓扑亲和设计稿](group-topology-affinity.md)提过顶层 `subGroupAffinity/subGroupAntiAffinity`，但它们尚未实现。其作用域是整个平铺 PodGroup，`subGroups` 指策略名，并且用列表长度隐式区分“同策略内部”与“跨策略”。在多级树中这样做会把不同 FSDP 下的同名 EP 混在一起。建议新 PodGroup API 采用**父实例作用域 + 明确 `subGroupRefs` + 显式 `pairing`**；VCJob 侧仍使用 `childGroup*` 与 `groupRefs`。若平铺草案后续先落地，再把它规范化为根组关系，并显式保留其原始配对语义。不要同时发布两套含义不同、都叫 SubGroup 反亲和的长期接口。

## 最小方案 B：两层等大 partition 的兄弟关系

在方案 B 的 `partitionPolicy` 和新增 `parentPartition` 上使用相同的 `topologyAffinity.siblingAffinity/siblingAntiAffinity` 结构。每一层的“兄弟”定义固定：EP partition 的兄弟是**同一个 FSDP 父 partition 下**的其他 EP；FSDP 父 partition 的兄弟是**同一个 Task/Job 下**的其他 FSDP。省去 selector、组路径和跨角色匹配。根级跨 PodGroup 反亲和仍通过新增的 VCJob `spec.topologyAffinity.podGroupAntiAffinity` 映射到现有 PodGroup 字段。

```yaml
metadata:
  labels:
    training-pool: large
spec:
  minAvailable: 1280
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
  tasks:
    - name: worker
      replicas: 1280
      partitionPolicy:
        totalPartitions: 160
        partitionSize: 8
        minPartitions: 160
        networkTopology:
          mode: hard
          highestTierName: ep-domain
        topologyAffinity:
          siblingAntiAffinity:
            preferred:
              - topologyTierName: ep-domain
                weight: 80
        parentPartition:
          partitionsPerParent: 16
          networkTopology:
            mode: hard
            highestTierName: fsdp-domain
          topologyAffinity:
            siblingAntiAffinity:
              required:
                - topologyTierName: fsdp-domain
      # 以下为示意 worker Pod 模板，重点展示关系字段。
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: example.com/trainer:latest
```

此写法仍遵循原来的 `partition-id = floor(taskIndex/8)` 和 `parent-id = floor(partition-id/16)`。因为 `partitionPolicy` 只有一个 Task 的等大实例，该 API 不能选出“仅 EP-0、EP-1 互斥”或“worker 与 launcher 的子组互斥”。`siblingAffinity` 对同层全部实例生效；如果父组的硬 `networkTopology` 已保证同域，则同层亲和在相同或更粗层级可能冗余，准入可给提示但不必拒绝。父层和 EP 层的 `sibling*` 关系在转换为目标方案时，分别变成 `training` 与 `fsdp` 父组的 `childGroup*` 关系，`groupRefs` 分别填 `[fsdp]` 与 `[ep]`。

为尽量减小 B 的范围，首版只建议支持同 Task 内、同类兄弟实例、单一比较层级的 required/preferred 关系；跨 Task、按标签选择不同子集、跨 FSDP 的 EP 关系以及不规则分组留给 A。即使如此，B 也必须把关系规则随 Job 传入 PodGroup，不能只在 Job 控制器内使用；PodGroup 的 `subGroupPolicy` 增加 `totalSubGroups`、`parentGroup` 和两层兄弟关系，具体形状见[PodGroup 具体 API](podgroup-group-tree-api.md)。调度器、抢占和重启恢复需要重新看到相同规则。

## 调度语义、冲突处理与性能

对组实例 `g` 和 tier `T`，令 `Domains(g,T)` 为该组当前已占用或本次试放占用的**所有** `T` 层物理域。这里使用集合，不能只用组后代 Pod 的 LCA：组若跨了两个 rack，LCA 是 supernode，却不能据此断言它占满 supernode 下全部 rack。

- 硬反亲和：被比较的每对子组 `a,b` 满足 `Domains(a,T) ∩ Domains(b,T) = ∅`。若候选组还未确定到 `T` 层，调度器需继续细化候选域，不能在更粗父域上直接判定成功。
- 硬亲和：所有被选中的子组后代最终位于**同一个** `T` 层域；已有 Pod 若占据两个不同 `T` 域，新 Pod 的该规则不可再满足，应保持 Pending 并报告冲突，不驱逐运行 Pod。
- 软反亲和：每个候选解按发生同域冲突的子组对数或比例扣分；软亲和按未能同域的子组对数或比例扣分。先规范化到固定分数区间，再应用 `weight`，避免 160 个 EP 的数量使该项评分压倒资源和拓扑插件。软规则只影响候选解排序。
- 硬关系和组内硬 `networkTopology` 同时满足；软关系只能在硬可行解之间排序。PodGroup 级反亲和、父组关系、子组关系的硬条件取交集。

实现上，先为每个父实例编译关系 term 和选中的直接子组实例，再用 `(父组路径, 规则, tier, 域名)` 的占用计数或集合判断冲突，避免每次扫描全部 160 个 EP。候选试放、`Statement` 回滚、Pipeline 预留和预选兑现都必须同时更新或恢复关系状态；会话重建时从实际 Pod `NodeName` 和 HyperNode 祖先索引恢复。当前跨 PodGroup 插件已有真实 Pod 占用域集合的做法可复用，但它的 Job/SubJob 回调不能直接处理任意深度组，需要组级候选过滤与组级评分入口。只给插件增加软评分而不让带 preferred 的 Job 进入 HyperNode 放置路径，也不会产生预期效果。

软规则还要求比较**完整候选计划**：每放一个子组可累计与已放兄弟产生的边际冲突分，最终每一对子组只计一次。只给当前 EP 的局部最优域打分，可能让前面的 EP 占走后面唯一可用域，使整个软目标失效。对规则树可用确定性域排序和有限候选保留；对异构树可用有预算的局部交换或束搜索，但任何时候都只提交已满足全部硬条件的方案。未知 tier 或错误 selector 应在准入能发现时拒绝；运行时发现的**硬**规则错误要关闭候选并报错，**软**规则错误应报告配置问题且不把本来硬可行的 Job 变成 Pending。当前 PodGroup 插件对未知 named tier 的 preferred 项可能返回评分错误，若采用此语义还需同步调整该路径，不能把新树的软规则和旧插件行为视为天然一致。

硬反亲和会改变搜索下界：若同一父组的 16 个 EP 必须占 16 个不同 `ep-domain`，候选 FSDP 域内少于 16 个可承载完整 EP 的子域就可以立即剪枝；但“有 16 个子域”仍不保证 Pod Predicate、GPU 类型和碎片容量可行。对每个子组必定只占一个比较层级域的规则任务，可建立“子组实例 → 可行 HyperNode 域”的二分图，用最大匹配快速筛选硬分散；本例的 10 个同构 FSDP 可先筛 10 个互不相同且各能承载完整 FSDP 的域。匹配给出域安排后，仍要通过 Pod Predicate 和 `Statement` 验证全员 Gang；验证失败时撤销并在当前搜索状态重试其他域，或改走通用搜索，不能把一次动态失败永久缓存成全局不可行。若子组可能同时占多个比较 tier 域，这已是集合装箱而非简单二分匹配，不能套用上述快路。FSDP 与 EP 两层硬分散同时存在时，不能先独立确定全部 EP 再事后检查 FSDP；须在父域候选内联合试放、失败回滚。软反亲和则可接受容量不足时的共享域，但需保证搜索预算耗尽时仍选择**已验证硬可行**的解。

准入至少校验：组引用存在且属于当前父组；层级字段恰好选择名称或数字之一；preferred 权重 1～100，required 不填写权重；硬亲和与硬反亲和的静态同层矛盾；父组硬聚合域**不宽于**子组硬反亲和的比较域、且兄弟数大于 1 时的明显无解配置。`pairing: crossRefs` 至少需要两个不同 `groupRef`；单一 `groupRef` 且只产生一个实例的同类反亲和属于无效或空规则，应给出明确诊断。物理域数量、实际 GPU 可用量和 named tier 是否存在依赖集群当前状态，调度时再作动态判定。规则更新不驱逐已运行 Pod，但后续增量调度必须遵守新规则或明确拒绝修改会改变已运行组身份的字段。

`backfill` 当前不执行组拓扑过滤或评分，因此带**硬**组关系的新任务不能悄悄走该路径。第一版应将受此策略约束的 Pod 导入支持组关系的 `allocate` 路径；若无法覆盖某类 BestEffort Pod，准入或调度事件应明确告知该能力边界。`gangpreempt`、`gangreclaim`、普通抢占/回收和 nomination 也要审计同样的硬关系，不能只在普通 `allocate` 中检查。

## 历史两方案的工作量估算（非本轮范围）

以下数字沿用[原比较](hierarchical-topology-two-track-plan.md)的**历史 A/B 方案和当时更宽的范围**，其中包括“VCJob 透传 PodGroup 反亲和”，不适用于当前仅声明组内网络拓扑的 `workloadTopology` 方案，也不能作为本轮排期。若按当时范围要求组内亲和与反亲和均支持硬/软并覆盖完整调度闭环，粗估新增：A **6～10 人周**，B **5～9 人周**；合计约 A **30～46 人周**、B **15～25 人周**。主要增加在关系规则/准入、组级过滤与评分、占用域/回滚状态、碎片化测试；真实万卡验证与搜索成本仍需原型修正。

迁移时，B 的两个 `sibling*` 规则可机械映射为 A 对应父组的 `childGroup*` 规则；PodGroup 级反亲和字段原样保留。因 B 没有跨 Task、子集选择和任意深度作用域，超出这些规则的 Job 需要用户重新声明。若先实现 B，建议关系 term 的内部结构、域集合计算、评分归一化和事务状态与 A 共用，减少未来重写；这会提高 B 的起步成本，但不会改变 B 的用户 API 限制。

验收反例至少包括：同一个 `training-domain` 下只有 9 个可用 `fsdp-domain` 时 10 个 FSDP 硬反亲和保持 Pending；一个 FSDP 下只有 15 个 `ep-domain`、其中一个能容纳两个完整 EP 时，16 个 EP 的硬反亲和失败而软反亲和可共享该域；已运行一个兄弟组后新兄弟不得占同域；硬亲和 tier 比硬反亲和 tier 更粗的组合可行、同 tier 的组合被拒；两个相邻父实例中的同名 EP 规则互不串扰；PodGroup 级反亲和与子组关系同时生效；抢占试放失败、预选失效、重启恢复后无状态残留。
