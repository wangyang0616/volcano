# VCJob 多模板与多级组绑定：业界对比及 API 建议

> **当前状态：**VCJob 用户声明优先评估[平铺执行单元及其 `members` 的写法](vcjob-topology-members-api.md)。本文保留竞品分析和早期字段方案作设计对照。

> 状态：设计评估，2026 年 11 月 11 日。本文分析如何把现有 `spec.tasks[]` 的多个 Pod 模板映射到 FSDP、EP 等重复的组实例；示例中的 VCJob 新字段尚未实现。PodGroup 层级仍按已确定的 `spec.subGroupPolicy[].parent` 设计。VCJob 本轮不增加组间亲和或反亲和字段。

> **后续结论：**在继续比较组层级与 Task 绑定的方向后，当前建议改为[Job 根和各组统一使用 `members[]`](vcjob-unified-members-api.md)，用同一种成员类型引用子组或 Task。本文的 `parent + taskMembers` 推荐仅保留为对照，不再是最终建议；PodGroup 底层 `parent` 不变。

> **当前入口：**统一成员语义又收敛进[单字段 `spec.podGroupHierarchy`](vcjob-podgroup-hierarchy-api.md)，内部以 `members` 和 `subGroupTemplates` 声明；本文件是业界对比与历史候选分析。

## 问题边界

现有 VCJob 的一个 `TaskSpec` 同时承载 Pod 模板、Task 名、总副本数、Task 生命周期及状态；现有 `partitionPolicy` 只把**一个 Task** 分成等大的单层 partition。新需求中，`groups[ep]` 是一个会重复出现 160 次的组**定义**，并不直接说明哪些 Task 模板进入每个 EP。尤其当每个 EP 同时包含 `worker` 与 `helper` 两种 Pod 模板时，必须明确两件事：

1. 两种 Task **共同引用哪一个组定义**，并按什么索引进入同一个 EP **实例**。
2. 每个 EP 实例分别有几个 `worker`、几个 `helper`；由此如何得出每个 Task 的总 `replicas`，以及 EP/FSDP 的 Gang 门槛。

仅给 `groups[].parent` 增加层级关系并不能回答这些问题。现有 `TaskSpec` 和 `partitionPolicy` 的字段见 [batch/v1alpha1 Job API](../../staging/src/volcano.sh/apis/pkg/apis/batch/v1alpha1/job.go)。

## 相关业界做法

| 项目 | 模板与组的连接方式 | 多模板同组 | 对我们的启示与边界 |
| --- | --- | --- | --- |
| [JobSet 声明式调度](https://jobset.sigs.k8s.io/docs/workload-aware-scheduling/declarative_scheduling/) | `spec.replicatedJobs[]` 定义角色、Job 模板与副本；`spec.scheduling.replicatedJobs[].targetReplicatedJobs` 在**调度组一侧**引用一个或多个角色名。控制器据此生成 PodGroup；其示例将 `launcher`、`worker` 放入同一个 PodGroup。 | 支持把**多个完整角色**放入一个共享 PodGroup。 | 组侧列出模板名清楚易读，模板仍由原工作负载持有。但其文档也明确：当前 alpha 的顶层共享组与各角色独立组互斥，尚未实现父子 PodGroup 组合；`targetReplicatedJobs` 不能直接表达“每个 EP 实例各取 8 个 worker、1 个 helper”的多级交错。此处只借鉴**组侧引用角色**的 API 形式，不声称功能等价。 |
| [Grove PodCliqueScalingGroup](https://github.com/ai-dynamo/grove/blob/main/docs/api-reference/operator-api.md) | `cliques[]` 定义不同角色的 Pod 模板；`podCliqueScalingGroups[].cliqueNames` 在**组合组一侧**列出成员角色；组副本数乘以每个角色的每组副本数，形成角色总量。 | 支持多个角色按固定比例作为同一组合单元重复。 | 与“每 EP 含 worker×8、helper×1”最接近：成员清单和组的重复次数放在一起。但现有 PCSG 只能引用 PodClique，不能嵌套另一个 PCSG。其[开放的分层组需求](https://github.com/ai-dynamo/grove/issues/756)在动机示例中使用 `componentGroups[].members[] {componentName, replicasPerGroup}`，并指出把父子层拆成两个顶级对象会让拓扑约束分别求解，不能保证同域；这是**需求提案中的示意写法**，不是已交付 API。 |
| [Kueue PodSet Group](https://kueue.sigs.k8s.io/docs/concepts/topology_aware_scheduling/) | 在多个 Pod 模板上设置相同的 `kueue.x-k8s.io/podset-group-name`，将多个 PodSet 作为同一拓扑域适配单元。一个 PodSet 也可按 slice 大小切分，并用多层 slice 约束。 | 支持多模板同域；模板侧以名称声明。 | 证明“模板侧写组名”易于接入现有 Pod 模板。但同名 PodSet Group 主要解决共同拓扑域适配；多层 slice 约束作用于一个 PodSet，不提供任意深度的命名组树，也不自动把两个 PodSet 的第 *i* 个 slice 配对为同一个 EP。 |
| [KAI-Scheduler 的 JobSet Pod Grouper](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/developer/pod-grouper.md) 与[分段放置](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/topology/segments.md) | 对 JobSet，控制器读取已有 `replicatedjob-name`、`job-index` 标签，自动生成“角色父组→副本叶组”；分段放置则在角色的 PodTemplate 上声明 segment 大小，按副本索引确定叶组。 | 自动从已有角色、索引派生身份；分段主要面向单角色。 | **稳定的实例身份应由工作负载控制器按角色索引生成**，用户不应手写 160 个 EP。现有 JobSet 分组的叶组按一个 replicatedJob 的一个副本建立，分段按一个角色切片；它们没有现成的“多个角色的第 *i* 段自动组成一个共同 EP”通用声明。 |
| [Koordinator GangGroup 网络拓扑方案](https://github.com/koordinator-sh/koordinator/blob/main/docs/proposals/scheduling/20250611-networktopology-aware-scheduling.md) | 多个 PodGroup 通过 GangGroup 关联，Pod 用标签指明自己的 PodGroup。 | 可跨角色协同 Gang。 | 可借鉴调度域与工作负载角色解耦，但其显式关联多个 PodGroup 的方式不直接给出 VCJob 的“每父组重复若干子组、每子组按比例包含多模板”声明。 |

这些系统并没有一个已经稳定交付、可以直接照搬到 VCJob 的“任意深度组树 + 每个叶组可包含多 Task 模板”的完整 API。比较接近的共同思路是：**Pod 模板仍保持独立，组用名称引用模板；控制器负责按副本索引生成确定的组实例身份。**

## 组层级用 `parent` 还是 `members`

这两个字段容易被当成同一条边的两种写法，需要先区分关系：`fsdp → ep` 是**组与组的父子关系**，`ep → worker` 是**组与 Task 模板的成员关系**。前者要求每个非根组恰好一个父组，后者允许一个组含多个不同 Task。当前建议分别用 `groups[].parent` 和 `groups[].taskMembers[]` 表达；`taskMembers` 的名字刻意表明它不再列子组。

如果改为一个泛化的 `members[]`，大致会变成：

```yaml
groups:
  - name: fsdp
    replicas: 10
    members:
      - groupRef: ep
  - name: ep
    replicas: 16
    members:
      - taskRef: worker
        replicasPerGroup: 8
      - taskRef: helper
        replicasPerGroup: 1
```

这种写法在父组处能直接看见子组，但每个 `members[]` 条目必须在 `groupRef` 与 `taskRef` 间做互斥校验；还需检查同一个子组没有被两个父组引用，否则用户声明的是 DAG 而非预期的树。父组、叶组与 Task 的引用都要解析后才能确定根及各 Task 的路径。两种写法都能表达任意深度，也都需要检测环；泛化 `members` **没有增加当前训练场景的表达能力**。

| 维度 | `parent + taskMembers` | 泛化 `members` |
| --- | --- | --- |
| 找到某组的父组及其每父实例副本数 | 在该组定义中直接看到 | 需要扫描其他组的 `members`；副本数仍在该组定义 |
| 找到某组的直接子组 | 扫描 `parent` 引用或由控制器建索引 | 在该组的 `members` 中直接看到 |
| 同一 EP 的多个 Task 模板 | `ep.taskMembers` 一处列全 | `ep.members` 一处列全 |
| 保证单父树 | 每个组至多一个 `parent`，字段结构天然保证 | 需跨所有组检查 `groupRef` 唯一 |
| 编译为 PodGroup `subGroupPolicy[].parent` | 直接映射 | 先反向构建父引用再映射 |
| 后续需要同一个组定义复用到多个父组 | 需引入独立的组模板/实例概念 | `members` 表面可重复引用，但立即变成 DAG，还需补充实例身份和边上的副本数语义 |

还有一种把子组对象直接嵌在 `members[]` 里的递归 YAML，确实最像可视化树；但那会引入递归的 GroupSpec，并让组定义的唯一名称、局部更新、默认化及 CRD schema 生成更复杂。当前已决定保留顶层 `spec.tasks[]`，因此也无法靠嵌套把所有 Pod 模板一并放进树里。它不是本轮更合适的折中。

因此，**VCJob 的组层级继续用 `parent`，组包含哪些 Task 用明确的 `taskMembers`**，是当前约束下更小且更稳定的契约。它并不是同一关系的正反两份声明：`parent` 只连组定义，`taskMembers` 只连现有 Task。控制器把两类边组装成一棵含 Pod 叶子的树；用户不能同时为同一条组关系填写 `parent` 和 `members.groupRef`。若将来明确要把同一组模板挂到多个父组，再独立设计“组模板 + 组实例引用”，不把重复 `groupRef` 偷偷解释为树。

## 三种 VCJob 写法比较

以下为简化示例：每个 EP 有 8 个 `worker` Pod 和 1 个 `helper` Pod；`groups[ep]` 在每个 FSDP 下重复 16 次。

### A：Task 侧声明归属，当前草案

```yaml
groups:
  - name: fsdp
    replicas: 10
  - name: ep
    parent: fsdp
    replicas: 16
tasks:
  - name: worker
    group:
      name: ep
      replicasPerGroup: 8
    template:
      spec:
        containers:
          - name: trainer
            image: example.com/train:v1
  - name: helper
    group:
      name: ep
      replicasPerGroup: 1
    template:
      spec:
        containers:
          - name: helper
            image: example.com/helper:v1
```

优点是 Task 与它的每组副本数相邻，改造现有 `TaskSpec` 较少；也与 Kueue 的模板侧组名相似。缺点是查看一个 EP 的全部成员必须扫描所有 Task，容易把 `group.name` 误解为一个具体 EP 实例；未来若一个 Task 需在不同类型的组中复用，单值 `tasks[].group` 无法表达。多个 Task 进入同一个 EP 实例还依赖控制器约定“各 Task 的组索引按相同组树对齐”，API 上不够显眼。

### B：组侧列出 Task 成员，建议采用

```yaml
groups:
  - name: fsdp
    replicas: 10
  - name: ep
    parent: fsdp
    replicas: 16
    taskMembers:
      - taskRef: worker
        replicasPerGroup: 8
      - taskRef: helper
        replicasPerGroup: 1
tasks:
  - name: worker
    template:
      spec:
        containers:
          - name: trainer
            image: example.com/train:v1
  - name: helper
    template:
      spec:
        containers:
          - name: helper
            image: example.com/helper:v1
```

`taskMembers` 只列出**直接属于本组实例**的 Task；子组由各自 `parent` 表达，不在父组里重复列子组名。于是 `ep` 定义一次就能读出“每个 EP 含 8 worker、1 helper”；两个 Task 的相同 FSDP/EP 索引由控制器映射到同一个实例。`tasks[]` 仍是 VCJob 原有的模板与生命周期入口，没有新建 `taskTemplates`。与 JobSet 的 `targetReplicatedJobs`、Grove 的 `cliqueNames` 相比，这里增加 `replicasPerGroup` 是因为 VCJob 需要从**一个总 Task 副本集合**中切出每个重复组的份额。

代价是组定义与 Task 模板分开，简单单模板任务多写一个引用；控制器和准入还要解析引用并检查唯一性。A、B 两案都需要先从组成员计算 `tasks[].replicas`，再交给现有 Job 控制器。组侧引用本身也**不能自动**安全支持“同一个 Task 同时被两个组定义引用”：那会让 Task 全局索引、Pod 命名、重试及状态归属需要额外的稳定区间或成员别名。第一版建议一个 Task 至多出现在一个 `taskMembers` 列表中；若确实要跨不同分支复用相同 Pod 模板，先使用两个不同 Task 名。以后若需真正复用，再定义稳定的成员实例身份，而不是悄悄放开重复引用。

### C：在组内直接嵌入 Task 模板

```yaml
groups:
  - name: ep
    parent: fsdp
    replicas: 16
    tasks:
      - name: worker
        replicasPerGroup: 8
        template:
          spec:
            containers:
              - name: trainer
                image: example.com/train:v1
```

看起来最像一棵完整树，但它使原有顶层 `spec.tasks[]` 与组内 `tasks[]` 成为两套 Task 定义位置：Task 依赖、插件、状态、重试、Pod 命名都必须识别嵌套路径。若一个模板被两个组使用，还会复制模板或再引入模板引用。与“保留现有 Task 行为、仅增加调度组定义”的演进目标不合，当前不推荐。

| 评价项 | A：Task 侧归属 | B：组侧 `taskMembers` | C：组内嵌入 Task |
| --- | --- | --- | --- |
| 查看一个组的完整成员 | 扫描所有 Task | 在组定义处直接看到 | 在组定义处直接看到 |
| 多模板同一个重复组实例 | 可实现，实例对齐规则需解释 | 可实现，成员关系最明确 | 可实现 |
| 与现有 `spec.tasks[]`、生命周期兼容 | 好 | 好；需组成员引用校验 | 差；出现两套 Task 位置 |
| Task 总副本数的来源 | `replicasPerGroup × 组链乘积` | `replicasPerGroup × 组链乘积` | 同左，但 Task 状态路径变化 |
| 转换旧 `partitionPolicy` | 生成组定义并写 Task 归属 | 生成组定义及一个 `taskMembers` | 迁移 Task 定义位置 |
| 多级扩展 | 增加组 `parent`，Task 绑定叶/内部组 | 增加组 `parent`，成员可挂任意层 | 递归 Task/组 API，更复杂 |
| 主要风险 | 组成员分散、未来 Task 多重归属受限 | 引用解析、总副本默认化、未来多重归属需显式设计 | 生命周期和兼容成本大 |

## 建议的用户契约

**建议将当前草案中的 `tasks[].group` 改为 `groups[].taskMembers[]`，保留 `groups[].parent` 与现有顶层 `spec.tasks[]`。** 这只是绑定方向的调整，PodGroup 仍只新增 `subGroupPolicy[].parent`，调度器继续运行同一组树算法；VCJob 控制器负责把用户声明编译成 PodGroup 策略与稳定的 Pod 组路径标签。

1. `groups[].replicas` 是**每个父组实例**中的本组实例数；`taskMembers[].replicasPerGroup` 是**每个本组实例**中该 Task 的 Pod 数。`taskRef` 必须指向一个现有且显式声明的 `tasks[].name`，一个 Task 初版只能有一个组成员引用；一个组允许多个 Task 成员。
2. 被组引用的 Task，用户可省略 `tasks[].replicas`；webhook 从 `replicasPerGroup × 本组及祖先的 replicas 乘积` 推导总数并写入现有字段。用户若显式填写正数，必须与推导总数相同。未被任何组引用的 Task 直接属于 Job 根，沿用现有 `tasks[].replicas` 语义。
3. 同组的多个 Task 按**同一个组实例路径**对齐，但各自保有原有的 Task 全局索引、Pod 名称、Task 状态及生命周期。用户不手写 `ep[7]` 等实例，也不依赖 `groups[]` 的 YAML 顺序确定身份。稳定路径由组名、父子关系及 Task 索引确定；组结构和每层副本数在活跃 Pod 存在时不可随意修改。
4. `groups[].minAvailable` 默认按每个本组实例的**全部后代 Pod**计算；`groups[].minReadyInstances` 按每个直接父组实例计算。若一个 EP 有 8 worker 加 1 helper，则 EP 默认 `minAvailable=9`，FSDP 默认 `minAvailable=16×9=144`。新组模式下，未填写 `tasks[].minAvailable` 不应再隐式产生 Task 级全员门槛；只有显式填写才生成该门槛，否则会覆盖用户为局部组配置的弹性门槛。旧 Job 的默认化保持原行为。
5. `tasks[].partitionPolicy` 保留为旧的一层入口，旧 Job 不改写。创建新 Job 时，其概念映射是：`totalPartitions → groups[].replicas`、`partitionSize → taskMembers[].replicasPerGroup`、`minPartitions → groups[].minReadyInstances`、Task 名 → `taskRef`。旧 `minPartitions: 0` 与新模式的默认门槛不同，转换时必须显式保留零值及原 Job/Task 的 Gang 门槛；旧一层与新组树仍统一进入调度算法。

### 万卡任务的精简示意

下例为 10 个 FSDP、每个 FSDP 16 个 EP、每个 EP 8 个 worker Pod、每个 Pod 8 GPU，总计 `10×16×8×8=10,240 GPU`。只展示组/Task 的连接，完整 `networkTopology` 和 Pod 模板沿用[VCJob 多级组草案](vcjob-hierarchical-groups-api.md)中的例子。这里的 `taskMembers` 是本文建议字段，**不是当前 Volcano 已实现字段**。

```yaml
spec:
  minAvailable: 1280
  groups:
    - name: fsdp
      replicas: 10
      networkTopology:
        mode: hard
        highestTierName: fsdp-domain
    - name: ep
      parent: fsdp
      replicas: 16
      networkTopology:
        mode: hard
        highestTierName: ep-domain
      taskMembers:
        - taskRef: worker
          replicasPerGroup: 8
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

若每个 EP 还要一个无 GPU 的 `helper` Pod，只需在 `ep.taskMembers` 再加入 `{taskRef: helper, replicasPerGroup: 1}`，并在顶层 `tasks[]` 定义 `helper` 模板。控制器推导 `worker.replicas=1280`、`helper.replicas=160`；若需要全部 Pod 同时启动，Job 根 `minAvailable` 也要从 1280 改成 1440。这个例子说明：**GPU 数量由各 Task 的 Pod 资源请求算，Gang 门槛按 Pod 数算**，二者不能混用。

## 仍需在实现设计中明确的点

- 新组模式下，Task `replicas=0` 与省略无法由当前 `int32` 字段区分；初版统一视为“从成员推导”，不支持被组引用却故意创建零个 Pod。若未来需要零副本弹性伸缩，要单独补充契约。
- 一个组可以有直接 Task 成员和子组；组的默认 `minAvailable` 需统计两者的 Pod 总数。父子组的 `minReadyInstances` 与 Task 层 `minAvailable` 同时存在时，准入与调度需检查门槛不会相互矛盾。
- 当前文档只改变 VCJob 的**用户声明与控制器编译**，不把 VCJob 拓扑策略扩展为组间亲和/反亲和；那些能力仍由 PodGroup API 设计。
