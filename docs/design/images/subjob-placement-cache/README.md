# SubJob Placement Cache 技术分享图

五张 1920×1080 SVG，按“业务场景 → v1.16.0 热路径 → 数据结构 → 精确选优 → 性能验证”展开。所有图均可在矢量编辑器中修改；运行 `python3 docs/design/images/subjob-placement-cache/generate.py` 可重新生成。

| 图 | 主讲句 | 技术细节 |
| --- | --- | --- |
| [01 训练负载与梯度](01-training-scenario.svg) | 1250 个组共享 L3 搜索范围，各组仍独立选域 | `highestTierAllowed=2` 是上限；v1.16.0 先试一层梯度。一层 8 节点可容纳当前 4 Pod 组时，不会进入二层梯度。 |
| [02 原路径热循环](02-before-after.svg) | 每组把同一批候选域重新过滤、试放和评分 | `allocateForJob` → `allocateForSubJob` → 梯度/资源过滤 → 每域 `allocateResourcesForTasks` → `PrioritizeHyperNodes` → `RecoverOperations`。 |
| [03 缓存架构](03-scheduler-architecture.svg) | 缓存是根域内的增量判断索引，不是 Pod 绑定结果 | `subJobPlacementCache`、`subJobPlacementClassCache`、`subJobGradientCache`、`hyperNodePlacementCacheEntry`、分数桶和 node→全部所属域反向索引。 |
| [04 命中与正确性](04-correctness-and-invalidation.svg) | 用历史成功观测减少非胜出域试放 | 保留梯度与最高分选择；严格证明不可行域；胜出域真试放，失败时按根域回退。 |
| [05 价值与验收](05-value-and-validation.svg) | A、U 远小于 D 时获益；60 秒是待验收问题 | 给出工作量模型、机制边界、商用配置下 A/B 压测指标。 |

讲述时可以按下面的逻辑推进：

1. **先澄清搜索范围。** 三层域是 Job 的候选根域，二层是 SubJob 允许跨越的最高层级。对当前 4 Pod 组，一层域有 8 个整卡节点，初始时就可能提供解；调度器会先在最多 750 个一层候选域中选优。这个数量级解释了重复遍历为何会变贵。
2. **再指向实际循环。** `allocateForJob` 在候选根域中逐组调用 `allocateForSubJob`。后者每组重新生成梯度、过滤资源，对当前梯度的每个域试放当前 Pod，最后只给成功域评分。`1250×750` 是解释放大关系的条件性示意；真实调用次数应从压测指标读取。
3. **说明缓存保存什么。** 一次根域试算创建一个 `subJobPlacementCache`；相同 `subJobPlacementKey` 的后续组共用梯度、历史成功观测、严格不可行结论和分数桶。缓存不保存上组的 `Statement`、节点绑定或设备预留。胜出后，变化节点经反向索引找到全部受影响域，只更新这些域的版本和评分。
4. **解释正确性边界。** 先保持原梯度顺序，再从当前梯度最高分桶查起。`ReusableFit` 是乐观成功候选，可省去非胜出域的完整试放；`Unknown` 若可能胜出就须对本组真试放；`ReusableNoFit` 必须有充分不可行证明。最终选中域须以当前 Pod 真试放，若历史候选失败，则当前 Job 在该根域的缓存本 Session 失效，本组回退原路径；其他根域仍可用。同分抽签分布可能与原路径不同。
5. **最后给出性能判据。** 观察每组访问域、完整试放域、dirty 域、Unknown 域、评分次数和回退率，再看调度器内部耗时与全部 Pod 绑定时延。只有在真实商用插件、相同配置和多轮 A/B 对照下，才能判断 60 秒目标是否成立。

这些图的讲述结构参考 [KubeCon Europe 2025 Volcano 技术分享](https://static.sched.com/hosted_files/kccnceu2025/cc/Kubecon%20EU2025%20Volcano.pdf)中“负载/网络背景 → HyperNode 层级抽象 → 调度过程”的顺序，以及 [Volcano Scheduler 官方架构说明](https://volcano.sh/docs/scheduler/overview/)中的 Action/Plugin 关系。调度循环与性能权衡的表达参考 [Kubernetes Scheduling Framework](https://kubernetes.io/docs/concepts/scheduling-eviction/scheduling-framework/) 和 [Scheduler Performance Tuning](https://kubernetes.io/docs/concepts/scheduling-eviction/scheduler-perf-tuning/)。图形和文字均为本方案重新绘制；v1.16.0 行为以本地源码为准。

内容对应[详细设计](../../hypernode-subjob-placement-result-cache.md)和[社区提案](../../hypernode-subjob-scheduling-cache-proposal.md)。**本缓存仍处于设计阶段**，图中 94 万次域级工作仅是 `1250×750` 的条件性数量级示意，不是 profile 结果或耗时预测；“Pod 创建完成至全部绑定 <60 秒”尚未在 6000 节点商用配置下验证。第二阶段的有界搜索不在本组图中。
