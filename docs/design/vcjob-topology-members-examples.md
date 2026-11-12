# VCJob 多级任务拓扑：场景 YAML 与 PodGroup 转换实例

> 本文是[主设计文档](vcjob-topology-members-api.md)的示例附录。所有新增字段和生成的多级 PodGroup 均为目标设计，当前仓库尚未实现；`partitionPolicy` 场景为现有能力。文中 `example.com/*`、镜像和物理 tier 名均为示意。

## 场景索引

| 场景 | 重点 |
| --- | --- |
| 单模板单级 | 最小声明与软拓扑 |
| 10,240 GPU 三层预训练 | FSDP / EP / Pod、逐层硬拓扑与 Gang |
| 四层逻辑拓扑 | 在 EP 下增加 TP |
| 混合模板 EP | 同一单元内组合 worker / helper |
| 后训练多角色 | 重复 cell 与根级公共服务 |
| 部分 Gang | 8/10 FSDP 的弹性门槛 |
| 旧 partitionPolicy | 兼容路径及单层归一化 |
| 参数服务器 | worker、PS、chief 混合角色 |

## 场景一：单模板、单级软拓扑

四个 worker Pod 组成一个 Job；只希望尽量靠近，没有硬物理域边界。根 + Pod 是最小的用户声明；Task 叶是控制器为局部门槛生成的调度细节。

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: single-worker
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      gang:
        minAvailable: 4
      networkTopology:
        mode: soft
      members:
        - name: worker
          type: task
          replicas: 4
          minAvailable: 4
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/trainer:latest"
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: single-worker-pg
  namespace: train
spec:
  queue: train
  minMember: 4
  networkTopology:
    mode: soft
  subGroupPolicy:
    - name: t.worker
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/task-spec
      subGroupSize: 4
      minSubGroups: 1
```

展开结果：1 个 Task 模板，4 个 Pod；PodGroup 根下 1 个 `t.worker` 实例。`t.worker` 没有独立网络约束，沿用根的软偏好。

## 场景二：10,240 GPU 的 FSDP／EP 三层预训练

每个 worker Pod 请求 8 GPU；8 Pod = 64 GPU 的 EP，16 EP = 1,024 GPU 的 FSDP，10 FSDP = 10,240 GPU。逻辑组作用域是 `training → fsdp → ep`，Pod 是叶；默认或显式的全员 Gang 都要求 1,280 Pod 完整就绪。此场景只有一个 Task 模板，EP/FSDP 是通信和放置单元，不是另两种 Pod 模板。

![万卡训练的 FSDP、EP、worker 逻辑树及四层 TP 扩展数量](images/workload-topology/02-logical-tree.svg)

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: pretrain-10240
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      gang:
        minAvailable: 1280
      networkTopology:
        mode: hard
        highestTierName: parameter-plane
      members:
        - name: fsdp
          type: unit
          replicas: 10
          minAvailable: 10
    - name: fsdp
      gang:
        minAvailable: 128
      networkTopology:
        mode: hard
        highestTierName: supernode
      members:
        - name: ep
          type: unit
          replicas: 16
          minAvailable: 16
    - name: ep
      gang:
        minAvailable: 8
      networkTopology:
        mode: hard
        highestTierName: chassis
      members:
        - name: worker
          type: task
          replicas: 8
          minAvailable: 8
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/trainer:latest"
              resources:
                requests:
                  nvidia.com/gpu: 8
                limits:
                  nvidia.com/gpu: 8
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: pretrain-10240-pg
  namespace: train
spec:
  queue: train
  minMember: 1280
  networkTopology:
    mode: hard
    highestTierName: parameter-plane
  subGroupPolicy:
    - name: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/fsdp-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
      subGroupSize: 128
      minSubGroups: 10
      networkTopology:
        mode: hard
        highestTierName: supernode
    - name: u.ep
      parent: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/ep-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 8
      minSubGroups: 16
      networkTopology:
        mode: hard
        highestTierName: chassis
    - name: t.worker
      parent: u.ep
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/task-spec
      subGroupSize: 8
      minSubGroups: 1
```

展开结果：10 个 `u.fsdp`、160 个 `u.ep`、160 个 `t.worker` 实例，合计 1,280 个 worker Pod。一个示意 Pod 标签为 `{volcano.sh/task-spec: worker, volcano.sh/fsdp-id: "03", volcano.sh/ep-id: "07"}`；它属于完整路径 `training / fsdp(03) / ep(07) / worker`，不会与 `fsdp(04) / ep(07)` 混淆。EP、FSDP、根各自选择满足其硬上限且相互包含的 HyperNode 域。

![逻辑 FSDP 和 EP 实例映射到相互包含的 HyperNode 物理域](images/workload-topology/04-hypernode-placement.svg)

## 场景三：在 EP 下增加 TP，形成四层逻辑拓扑

保持场景二的 1,280 Pod 和 10,240 GPU，只把每个 EP 的 8 个 Pod 进一步分成 4 个 TP，每 TP 有 2 个 Pod；新增的只是一个单元定义和一条 `parent` 策略。TP 是额外的**逻辑层**，不增加物理层：它继承 EP 的机框约束。按每节点 8 GPU、每 Pod 8 GPU 的假设，两个 TP Pod 不能被硬性要求在同一节点。

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: pretrain-10240-tp
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      networkTopology:
        mode: hard
        highestTierName: parameter-plane
      members:
        - name: fsdp
          type: unit
          replicas: 10
    - name: fsdp
      networkTopology:
        mode: hard
        highestTierName: supernode
      members:
        - name: ep
          type: unit
          replicas: 16
    - name: ep
      networkTopology:
        mode: hard
        highestTierName: chassis
      members:
        - name: tp
          type: unit
          replicas: 4
    - name: tp
      members:
        - name: worker
          type: task
          replicas: 2
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/trainer:latest"
              resources:
                requests:
                  nvidia.com/gpu: 8
                limits:
                  nvidia.com/gpu: 8
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: pretrain-10240-tp-pg
  namespace: train
spec:
  queue: train
  minMember: 1280
  networkTopology:
    mode: hard
    highestTierName: parameter-plane
  subGroupPolicy:
    - name: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/fsdp-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
      subGroupSize: 128
      minSubGroups: 10
      networkTopology:
        mode: hard
        highestTierName: supernode
    - name: u.ep
      parent: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/ep-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 8
      minSubGroups: 16
      networkTopology:
        mode: hard
        highestTierName: chassis
    - name: u.tp
      parent: u.ep
      labelSelector:
        matchExpressions:
          - key: volcano.sh/tp-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/tp-id
      subGroupSize: 2
      minSubGroups: 4
    - name: t.worker
      parent: u.tp
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/tp-id
        - volcano.sh/task-spec
      subGroupSize: 2
      minSubGroups: 1
```

展开结果：10 FSDP、160 EP、640 TP、640 Task 叶实例、1,280 Pod。所有 `minAvailable` 省略，控制器递归推导出 `1280/128/8/2` 的有效 Gang Pod 门槛；逻辑四层不要求 HyperNode 恰好四层，但示例中的 tier 名必须实际存在且硬约束可同时满足。

## 场景四：一个 EP 内组合两种 Task 模板

这是检验 API 表达力的**构造示例**，不意味着主流预训练的 EP 都有 helper。每个 EP 有 8 个 8-GPU worker Pod 和 1 个不请求 GPU 的 helper Pod；10×16 个 EP 产生 1,280 个 worker、160 个 helper，共 1,440 Pod 和 10,240 GPU。helper 与 worker 必须归入**同一个 EP 实例**，不能按 Task 名各自选一个域。

![每个 EP 中的 worker 与 helper Pod 共享实例路径并满足各自局部 Gang 门槛](images/workload-topology/05-mixed-tasks.svg)

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: pretrain-mixed-ep
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      gang:
        minAvailable: 1440
      networkTopology:
        mode: hard
        highestTierName: parameter-plane
      members:
        - name: fsdp
          type: unit
          replicas: 10
          minAvailable: 10
    - name: fsdp
      gang:
        minAvailable: 144
      networkTopology:
        mode: hard
        highestTierName: supernode
      members:
        - name: ep
          type: unit
          replicas: 16
          minAvailable: 16
    - name: ep
      gang:
        minAvailable: 9
      networkTopology:
        mode: hard
        highestTierName: chassis
      members:
        - name: worker
          type: task
          replicas: 8
          minAvailable: 8
        - name: helper
          type: task
          replicas: 1
          minAvailable: 1
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/trainer:latest"
              resources:
                requests:
                  nvidia.com/gpu: 8
                limits:
                  nvidia.com/gpu: 8
    - name: helper
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: helper
              image: "example.com/helper:latest"
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: pretrain-mixed-ep-pg
  namespace: train
spec:
  queue: train
  minMember: 1440
  networkTopology:
    mode: hard
    highestTierName: parameter-plane
  subGroupPolicy:
    - name: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/fsdp-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
      subGroupSize: 144
      minSubGroups: 10
      networkTopology:
        mode: hard
        highestTierName: supernode
    - name: u.ep
      parent: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/ep-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 9
      minSubGroups: 16
      networkTopology:
        mode: hard
        highestTierName: chassis
    - name: t.worker
      parent: u.ep
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/task-spec
      subGroupSize: 8
      minSubGroups: 1
    - name: t.helper
      parent: u.ep
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: helper
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/task-spec
      subGroupSize: 1
      minSubGroups: 1
```

展开结果：10 FSDP、160 EP、160 个 worker 叶实例、160 个 helper 叶实例。示意的 worker 与 helper 只要都有 `fsdp-id: "03"`、`ep-id: "07"`，就属于同一个 EP；Task 标签分别为 `worker` 与 `helper`，从而在同一个 EP 内执行 8+1 的局部角色门槛。

## 场景五：后训练混合角色与根级公共服务

这个例子是**用户选定的静态部署形状**，不代表 PPO/GRPO 的标准比例。每个训练单元由 8 个 policy Pod 和 4 个 rollout Pod 组成，共 4 个单元；2 个 reward Pod 直接属于 Job 根，不复制到每个单元。根有 50 Pod，单元有 12 Pod。角色名也不隐含同节点或共享 GPU；只有该单元写出的网络约束要求组内聚合。

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: posttrain-cells
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      gang:
        minAvailable: 50
      networkTopology:
        mode: hard
        highestTierName: parameter-plane
      members:
        - name: cell
          type: unit
          replicas: 4
          minAvailable: 4
        - name: reward
          type: task
          replicas: 2
          minAvailable: 2
    - name: cell
      gang:
        minAvailable: 12
      networkTopology:
        mode: hard
        highestTierName: cell-domain
      members:
        - name: policy
          type: task
          replicas: 8
          minAvailable: 8
        - name: rollout
          type: task
          replicas: 4
          minAvailable: 4
  tasks:
    - name: policy
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: policy
              image: "example.com/policy:latest"
    - name: rollout
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: rollout
              image: "example.com/rollout:latest"
    - name: reward
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: reward
              image: "example.com/reward:latest"
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: posttrain-cells-pg
  namespace: train
spec:
  queue: train
  minMember: 50
  networkTopology:
    mode: hard
    highestTierName: parameter-plane
  subGroupPolicy:
    - name: u.cell
      labelSelector:
        matchExpressions:
          - key: volcano.sh/cell-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/cell-id
      subGroupSize: 12
      minSubGroups: 4
      networkTopology:
        mode: hard
        highestTierName: cell-domain
    - name: t.policy
      parent: u.cell
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: policy
      matchLabelKeys:
        - volcano.sh/cell-id
        - volcano.sh/task-spec
      subGroupSize: 8
      minSubGroups: 1
    - name: t.rollout
      parent: u.cell
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: rollout
      matchLabelKeys:
        - volcano.sh/cell-id
        - volcano.sh/task-spec
      subGroupSize: 4
      minSubGroups: 1
    - name: t.reward
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: reward
      matchLabelKeys:
        - volcano.sh/task-spec
      subGroupSize: 2
      minSubGroups: 1
```

展开结果：4 个 cell、4 个 policy 叶实例、4 个 rollout 叶实例、1 个根级 reward 叶实例；`policy=32`、`rollout=16`、`reward=2`。reward Pod 没有 `cell-id`，只受根的物理约束；policy 与 rollout Pod 携带相同的 `cell-id` 时共同受该 cell 的物理约束。若要为 policy 与 rollout 分别再设置更小的物理边界，应在 `workloadTopology[]` 增加两个下级单元，由 `cell.members[]` 分别引用，而不是把 cell 的一个 `networkTopology` 误当作某个 Task 专属规则。

## 场景六：8/10 FSDP 的部分 Gang 与弹性训练

仍然创建 10 FSDP、每个 16 EP、每 EP 8 worker 的**目标规模**，但最少 8 个完整 FSDP 就可启动。目标仍是 1,280 Pod、10,240 GPU；启动门槛是 1,024 Pod、8,192 GPU。只有训练框架支持对应的弹性 world size 时才应使用此配置；调度器降低门槛不会自动让固定 world size 程序可运行。

图中高亮的前 8 个 FSDP 仅是一次试放的示例，调度器可选择任意 8 个满足约束的完整 FSDP。

![10 个目标 FSDP 中至少 8 个完整实例满足启动门槛](images/workload-topology/08-partial-gang.svg)

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: elastic-pretrain
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      gang:
        minAvailable: 1024
      networkTopology:
        mode: hard
        highestTierName: parameter-plane
      members:
        - name: fsdp
          type: unit
          replicas: 10
          minAvailable: 8
    - name: fsdp
      gang:
        minAvailable: 128
      networkTopology:
        mode: hard
        highestTierName: supernode
      members:
        - name: ep
          type: unit
          replicas: 16
          minAvailable: 16
    - name: ep
      gang:
        minAvailable: 8
      networkTopology:
        mode: hard
        highestTierName: chassis
      members:
        - name: worker
          type: task
          replicas: 8
          minAvailable: 8
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/elastic-trainer:latest"
              resources:
                requests:
                  nvidia.com/gpu: 8
                limits:
                  nvidia.com/gpu: 8
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: elastic-pretrain-pg
  namespace: train
spec:
  queue: train
  minMember: 1024
  networkTopology:
    mode: hard
    highestTierName: parameter-plane
  subGroupPolicy:
    - name: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/fsdp-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
      subGroupSize: 128
      minSubGroups: 8
      networkTopology:
        mode: hard
        highestTierName: supernode
    - name: u.ep
      parent: u.fsdp
      labelSelector:
        matchExpressions:
          - key: volcano.sh/ep-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
      subGroupSize: 8
      minSubGroups: 16
      networkTopology:
        mode: hard
        highestTierName: chassis
    - name: t.worker
      parent: u.ep
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/fsdp-id
        - volcano.sh/ep-id
        - volcano.sh/task-spec
      subGroupSize: 8
      minSubGroups: 1
```

该 PodGroup 与场景二的关键差异只有根 `minMember: 1024` 和 `u.fsdp.minSubGroups: 8`。调度必须选择至少 8 个**完整** FSDP，而不能拿 10 个各只有部分 EP 的 FSDP 凑够 1,024 Pod；其余两组仍是目标副本的一部分，可在资源具备时继续调度。

## 场景七：现有 `partitionPolicy` 的兼容输入

这是**当前已有字段**的旧模式示例：16 个 worker Pod 分成 4 个 partition，每组 4 Pod，至少 2 个完整 partition 就绪。它不使用 `workloadTopology`，也不应把 `minPartitions: 2` 误解释成目标 partition 数。控制器生成的旧 PodGroup 不写 `parent`，经旧语义归一化后仍进入统一组树调度内核。

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: legacy-partitions
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  minAvailable: 8
  tasks:
    - name: worker
      replicas: 16
      minAvailable: 8
      partitionPolicy:
        totalPartitions: 4
        partitionSize: 4
        minPartitions: 2
        networkTopology:
          mode: hard
          highestTierName: chassis
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: trainer
              image: "example.com/trainer:latest"
```

**当前字段生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: legacy-partitions-pg
  namespace: train
spec:
  queue: train
  minMember: 8
  minTaskMember:
    worker: 8
  subGroupPolicy:
    - name: worker
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/partition-id
      subGroupSize: 4
      minSubGroups: 2
      networkTopology:
        mode: hard
        highestTierName: chassis
```

旧 Job 的 `minPartitions=0`、Task/Job `minAvailable` 默认化、旧 Pod 的 `volcano.sh/partition-id` 与已有实例身份都要保持原义。仅新创建的 Job 才能选择 `workloadTopology`；不原地改写运行中的 Job 或 Pod，也不把旧 `minTaskMember` 平均分配到每个新式单元实例。

## 场景八：参数服务器式训练的多角色组合

此例用 4 个 worker 单元，每单元 2 个 worker Pod，再加根级 2 个 parameter server 和 1 个 chief；总计 11 Pod。它展示“角色不同”与“拓扑层级不同”可以同时存在，且 PS/chief 不会错误地复制到每个 worker 单元。具体角色数量仅供 API 演示。

**VCJob：**

```yaml
apiVersion: batch.volcano.sh/v1alpha1
kind: Job
metadata:
  name: parameter-server-train
  namespace: train
spec:
  schedulerName: volcano
  queue: train
  workloadTopology:
    - name: training
      gang:
        minAvailable: 11
      members:
        - name: worker-pair
          type: unit
          replicas: 4
          minAvailable: 4
        - name: ps
          type: task
          replicas: 2
          minAvailable: 2
        - name: chief
          type: task
          replicas: 1
          minAvailable: 1
    - name: worker-pair
      gang:
        minAvailable: 2
      networkTopology:
        mode: hard
        highestTierName: chassis
      members:
        - name: worker
          type: task
          replicas: 2
          minAvailable: 2
  tasks:
    - name: worker
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: worker
              image: "example.com/ps-worker:latest"
    - name: ps
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: ps
              image: "example.com/parameter-server:latest"
    - name: chief
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: chief
              image: "example.com/chief:latest"
```

**生成的 PodGroup：**

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: parameter-server-train-pg
  namespace: train
spec:
  queue: train
  minMember: 11
  subGroupPolicy:
    - name: u.worker-pair
      labelSelector:
        matchExpressions:
          - key: volcano.sh/worker-pair-id
            operator: Exists
      matchLabelKeys:
        - volcano.sh/worker-pair-id
      subGroupSize: 2
      minSubGroups: 4
      networkTopology:
        mode: hard
        highestTierName: chassis
    - name: t.worker
      parent: u.worker-pair
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: worker
      matchLabelKeys:
        - volcano.sh/worker-pair-id
        - volcano.sh/task-spec
      subGroupSize: 2
      minSubGroups: 1
    - name: t.ps
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: ps
      matchLabelKeys:
        - volcano.sh/task-spec
      subGroupSize: 2
      minSubGroups: 1
    - name: t.chief
      labelSelector:
        matchLabels:
          volcano.sh/task-spec: chief
      matchLabelKeys:
        - volcano.sh/task-spec
      subGroupSize: 1
      minSubGroups: 1
```

展开结果：4 个 worker-pair、4 个 worker 叶实例、1 个 PS 叶实例、1 个 chief 叶实例；`worker=8`、`ps=2`、`chief=1`。根没有物理网络边界，只有 worker-pair 的两个 Pod 受同一机框上限约束；PS 和 chief 不受这个子单元的机框约束。

## 示例与计数核对

| 场景 | 目标单元实例 | 目标 Task Pod | 根启动门槛 | 核心差异 |
| --- | --- | --- | ---: | --- |
| 单模板单级 | 根 1 | worker 4 | 4 Pod | 根软网络偏好 |
| 三层万卡 | FSDP 10、EP 160 | worker 1,280 | 1,280 Pod | 10×16×8×8 GPU |
| 四层万卡 | FSDP 10、EP 160、TP 640 | worker 1,280 | 1,280 Pod | 每 EP 4 TP，每 TP 2 Pod |
| 混合模板 EP | FSDP 10、EP 160 | worker 1,280、helper 160 | 1,440 Pod | 每 EP 的 8+1 局部角色门槛 |
| 后训练多角色 | cell 4 | policy 32、rollout 16、reward 2 | 50 Pod | reward 直接属于根 |
| 部分 Gang | FSDP 10、EP 160 | worker 1,280 | 1,024 Pod | 至少 8 个完整 FSDP |
| 旧 partition | partition 4 | worker 16 | 8 Pod | 旧式全局 Task 门槛 |
| 参数服务器 | worker-pair 4 | worker 8、PS 2、chief 1 | 11 Pod | PS/chief 直接属于根 |

这些是**目标实例数**和**最低就绪数**的不同维度。PodGroup 策略条目只有每种单元一条，不会因为 160 个 EP 就生成 160 条 CRD 策略；实际实例来自 Pod 标签。反过来，只有 PodGroup YAML 而没有 VCJob 的 `replicas` 和 Pod 列表，也不能知道预期最终会有 160 个 EP。
