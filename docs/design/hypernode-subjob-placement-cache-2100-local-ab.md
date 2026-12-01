# 2100 节点 SubJob 放置缓存本地 A/B 结果（2026-12-01）

## 测试条件与口径

基于 v1.16.0 的同一开发分支构建调度器镜像 `volcano-hypernode-cache:037fa66aa`，只切换 `subjobPlacementCacheEnable`。本测试**不是**未修改的 v1.16.0 与开发分支的直接对照，也不是商用 NPU 插件验收。

- 环境：本地 Colima 4 vCPU、8 GiB 内存上的 Kind，Kubernetes v1.36.1；调度器单副本、`GOMAXPROCS=4`，无容器 CPU/内存限额，`-v=2`，`schedule-period=1s`，`node-worker-threads=20`，API QPS/Burst 均为 2000。两组沿用同一套 scheduler actions、plugins、HyperNode 和 Queue 配置。
- 拓扑与负载：2100 个 Ready KWOK 节点，每节点 8 个标量 `huawei.com/Ascend910`；263 个一层域、33 个二层域和 1 个三层根域。1 个 VCJob 包含 500 个四 Pod SubJob，共 2000 Pod / 16000 NPU；Job 为三层 Hard，SubJob 为二层 Hard。标量资源只模拟调度请求，不模拟设备插件分配。
- 每次运行前删除上轮 Job 和 Pod，等待全部消失；每次切换配置后重启同一镜像的调度器。KWOK 持续维护节点状态；正式计时前已确认 2100/2100 节点 Ready，且无 `unreachable` 污点。
- “全部绑定”以 2000 个 Pod 的 `spec.nodeName` 非空为准。该集群曾出现绑定后旧的 `PodScheduled=False` 条件未更新，故不以该条件计时。Pod 创建与调度可重叠，“全部创建后到全部绑定”不是纯 scheduler CPU 时间；allocate 指标为本次运行前后 `volcano_action_scheduling_latency_milliseconds_sum{action="allocate"}` 的差值，可能含少量空周期。

| 运行 | 缓存 | 提交到全部绑定 | 全部创建后到全部绑定 | allocate 累计耗时 | 绑定 Pod |
| --- | --- | ---: | ---: | ---: | ---: |
| 1 | 关闭 | 115.106 s | 77.165 s | 68.605 s | 2000/2000 |
| 1 | 开启 | 44.215 s | 5.750 s | 3.286 s | 2000/2000 |
| 2 | 关闭 | 134.670 s | 96.422 s | 91.150 s | 2000/2000 |
| 2 | 开启 | 48.396 s | 9.831 s | 1.853 s | 2000/2000 |

两次配对运行中，提交到全部绑定分别缩短 **61.6%** 和 **64.1%**，均从超过 1 分钟降至 1 分钟内；allocate 累计耗时分别缩短 **95.2%** 和 **98.0%**。两次算术均值分别为 124.888 s → 46.305 s（端到端缩短 62.9%，约 2.70 倍）和 79.878 s → 2.570 s（allocate 缩短 96.8%，约 31.1 倍）。提交到最后一个 Pod 创建耗时四次均约 38 秒，表明端到端收益主要来自调度阶段。

两次开启组均记录到 1 次同构类构建、499 次缓存命中、0 次回退；首组仍走原路径。开启组的 `domain_trial{path="original"}` 均为 263，缓存路径的 `domain_trial` 为 249，`winner_trial` 为 250。缓存命中仍保留胜出域真试放，因此这些计数不应解释为“后续组完全跳过 predicate”。

## 结论边界

本地 2100 节点 / 16000 标量 NPU 场景证明该实现能显著减少重复域计算，并在两次运行中让全部绑定时间低于 1 分钟。样本仅两次，尚无 P95、峰值内存或 CPU profile；本地 4 核虚拟机、KWOK 标量资源与正式商用设备插件不同。6000 节点 / 5000 Pod、真实 NPU 分配、商用插件准入率和更多重复次数仍需单独验证。初次尝试时 KWOK 未运行，节点 `Unknown` 且有 `unreachable` 污点，作业持续重试；该无效尝试未计入上述数据。
