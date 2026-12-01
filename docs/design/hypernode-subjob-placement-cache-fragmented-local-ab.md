# 碎片化节点下的 SubJob 放置缓存本地 A/B 结果（2026-12-01）

## 测试输入与计时口径

沿用 [2100 节点本地 A/B](hypernode-subjob-placement-cache-2100-local-ab.md) 的 Kind/KWOK 集群、基于 Volcano v1.16.0 的同一开发版调度器镜像、actions/plugins、HyperNode、Queue 和运行参数；每轮仅切换 `subjobPlacementCacheEnable` 并重启调度器。这是**开发实现的开关对照**，不是未修改的 v1.16.0 与开发版对照，也未覆盖真实 NPU 设备插件。

2100 个 Ready KWOK 节点各有 8 张标量 NPU。每个完整八节点一层域的前四个节点由直绑背景 Pod 分别占用 7、6、4、2 张卡，形成 `[1, 2, 4, 6, 8, 8, 8, 8]` 的空闲卡数。1052 个背景 Pod 共占用 4997 张卡，剩余 11803 张。每轮提交一个 Hard 三层根域 VCJob；每四个 Pod 是一个 Hard 二层域 SubJob，Job `minAvailable` 等于 Pod 总数。每种场景均有 500 个 SubJob、2000 个 Pod：

| 场景 | Pod 请求 | Job 总请求 |
| --- | --- | ---: |
| 同构 1 卡 | 2000 × 1 NPU | 2000 NPU |
| 同构 2 卡 | 2000 × 2 NPU | 4000 NPU |
| 同构 4 卡 | 2000 × 4 NPU | 8000 NPU |
| 单 Job 混合 | 672 × 1、664 × 2、664 × 4 NPU；分别组成 168、166、166 个 SubJob | 4656 NPU |

**静态容量口径：** 本轮使用 [`benchmark/config/kwok-running-pods.yaml`](../../benchmark/config/kwok-running-pods.yaml) 启动 KWOK，保留 node-initialize、pod-ready、pod-delete Stage，移除会使 Job Pod 自动完成的 pod-complete Stage。四份 profile 同时设置长时间运行的容器命令。仅设置 `sleep` 不足以约束 KWOK 的模拟生命周期；先前使用默认 Stage 的十轮数据中出现 Succeeded Pod，资源可能在测量期间释放，因此**不纳入下表或加速结论**。下表九轮快照中，2000 个 Job Pod 均已绑定且只处于 Pending/Running，无 Succeeded/Failed；Pending 是 KWOK 状态更新尚未完成，仍已设置 `spec.nodeName`。

终点是 2000 个 Pod 的 `spec.nodeName` 全部非空。“提交到全部绑定”是端到端墙钟时间；“全部创建后到全部绑定”仍包含 API、控制器等耗时，且创建和调度重叠。`allocate` 是运行前后 `volcano_action_scheduling_latency_milliseconds_sum{action="allocate"}` 的差值，可能包含少量空周期。每轮先清除上一轮 Job/Pod，背景 Pod 保持不变。按用户要求，本轮停止后续重复压测；最后一轮混合缓存开启重测被中断，不纳入结果。

## 已完成结果

| 场景 | 缓存 | 提交到全部绑定 | 全部创建后到全部绑定 | allocate 累计耗时 | 绑定/拓扑/容量核验 |
| --- | --- | ---: | ---: | ---: | --- |
| 1 卡 | 关 | 171.650 s | 133.377 s | 123.739 s | 通过 |
| 1 卡 | 开 | 45.595 s | 7.332 s | 2.146 s | 通过 |
| 2 卡 | 关 | 189.478 s | 143.636 s | 126.382 s | 通过 |
| 2 卡 | 开 | 49.219 s | 10.873 s | 2.729 s | 通过 |
| 4 卡 | 关 | 132.236 s | 93.341 s | 83.528 s | 通过 |
| 4 卡 | 开 | 51.710 s | 12.670 s | 3.428 s | 通过 |
| 混合第 1 轮 | 关 | 194.888 s | 156.220 s | 149.591 s | 通过 |
| 混合第 1 轮 | 开 | 157.619 s | 118.757 s | 108.024 s | 通过 |
| 混合关闭重测 | 关 | 167.220 s | 128.289 s | 122.446 s | 通过 |

同构 1/2/4 卡的单次 A/B 中，端到端分别缩短 **73.4%、74.0%、60.9%**，缓存开启后均低于 1 分钟；allocate 累计耗时分别缩短 **98.3%、97.8%、95.9%**。三次开启组各建 1 个同构类、命中 499 次、`winner_retry_failed` 为 0。Pod 创建约需 38–46 秒，构成端到端时间的明显下限。每种卡数仅有一组 A/B，这些百分比是当前本地测量，不是 P95 或商用 SLA。

**历史测量说明：**下表来自域级降级、每次试放前清理 FitErrors 和刷新失败事务化之前的实现；这些修正已进入代码，但混合卡数大规模 A/B 尚未重测。下文关于根域禁用与失败记录串扰的叙述仅解释当时的测量，不描述当前代码行为。

混合场景完成了一次开启、两次关闭：开启 157.619 秒，关闭 194.888/167.220 秒。与第一轮关闭相比缩短 19.1%，但重复次数不足，且第二次关闭与开启仅相差 9.601 秒，因此**不能认定存在稳定收益，更未达到 1 分钟**。开启组建 3 个同构类、成功命中 35 次；之后触发一次 `winner_retry_failed`，当前 Job 的唯一根域缓存被禁用，后续大量 SubJob 回到原路径（原路径域试放累计 95967 次）。

## 第 35 次命中后的失效：已知事实与待定根因

指标为 `class_build=3`、`class_lookup=36`、`cache_hit=35`、`winner_retry=1`、`winner_retry_failed=1`、`cache_disable=1`。因此**不是第 35 次命中失败，而是 35 次成功命中之后的一次缓存查找失败**。失败点是：缓存把首批同类 SubJob 曾成功的域作为候选；当前 SubJob 在选中历史可行域后，仍逐 Pod 执行真实试放；此次真实试放没有形成完整可提交的 Statement。实现依照设计撤销试放、禁用该 Job 当前根域在本 Session 的缓存、再走原始全域路径。静态 Stage 下同样出现这一模式，故不能归因于之前默认 KWOK Stage 造成的 Pod 提前完成。

当前聚合指标没有记录失败域、Pod、谓词、当前余量及此前各候选域的试放结果，**不能给出这一次的唯一根因**。代码检查发现两种需要区分的机制：

1. **真实的可行性变化或贪心放置差异。** 前序 SubJob 会消耗节点资源；触及的域会被标记 dirty，刷新时原有成功状态降为 `Unknown`，其他历史可行域仍是提示而非容量保证。当前 Pod 的谓词、节点评分和随机同分选择也可能与首组不同。在碎片条件下，同一个二层域即使总空闲 NPU 足够，Pod 逐个选择节点时也可能留下不同剩余形状，导致四 Pod 组的一次试放成功、另一次失败。该路径的保护是胜出域真试放和失败后回原路径。
2. **缓存路径中的失败记录串扰风险。** 原路径每次换 HyperNode 前调用 `job.ResetSubJobFitErr(subJob.UID)`；缓存路径的 `Unknown` 域及历史成功域试放之间没有对应清理。前一个失败域写入 `NodesFitErrors` 后，`TaskHasFitErrors` 可能按 TaskRole 跳过后续域中的 Pod，使原本可行的历史域返回空 Statement，并触发 `winner_retry_failed`。这是静态代码可证实的潜在误回退路径，**尚无本次运行的逐域证据，不能断言它就是这一次的触发原因**。该差异只会使缓存更早回退原路径，不等于这轮最终绑定了不满足硬约束的 Pod。

“调度不确定性”也需区分：同分随机、节点顺序和动态评分可导致**落在哪些节点及一次贪心试放是否成功**随运行变化，碎片越多影响越明显；它不应让已提交的绑定绕过资源或 Hard HyperNode 校验。本轮核验的是最终绑定结果的资源、SubJob 拓扑硬约束和全部绑定，不保证逐 Pod 落点一致，也未证明评分全局最优。

## 正确性核验与复现

九轮均保存 Node、背景 Pod、Job Pod 的 API 快照，并用 [`verify-fragmented-placement.py`](../../benchmark/scripts/verify-fragmented-placement.py) 核验：2000/2000 Job Pod 绑定，500/500 个四 Pod SubJob 各在同一个二层 HyperNode；逐节点背景加 Job 的 NPU request 不超过 allocatable，最大占用为 8。1/2/4 卡开启组分别有 321/600/500 个节点承载多个 Job Pod；混合开启组为 583 个，说明测到了同节点多 Pod 放置。不同运行的具体节点选择可不同。

创建同样的 2100 节点 HyperNode 集群后，可生成背景 Pod 并使用 [`benchmark/README.md`](../../benchmark/README.md) 的开关 A/B 流程运行四份 `subjob-hypernode-2100-{1,2,4}npu-fragmented.yaml`、`subjob-hypernode-2100-mixed-npu-fragmented.yaml`。本地资源名为 `huawei.com/Ascend910`；仓库 profile 默认 `example.com/npu`，在本地运行前统一替换。请在启动 KWOK 时加载上述静态 Stage 配置，避免默认 pod-complete 释放测量中的资源。

```bash
kubectl create namespace hypernode-fragment
python3 benchmark/scripts/create-fragmentation-pods.py \
  --nodes 2100 --node-prefix hb-node- --node-width 5 \
  --resource huawei.com/Ascend910 > /tmp/fragmentation-pods.json
kubectl create -f /tmp/fragmentation-pods.json

# 每轮清除上轮 Job/Pod 后执行相同 profile，仅切换调度器缓存开关。
kubectl get nodes -l type=kwok -o json > /tmp/nodes.json
kubectl get pods -n hypernode-fragment -o json > /tmp/background-pods.json
kubectl get pods -n default -l volcano.sh/benchmark=true -o json > /tmp/job-pods.json
python3 benchmark/scripts/verify-fragmented-placement.py \
  --nodes /tmp/nodes.json --background-pods /tmp/background-pods.json \
  --job-pods /tmp/job-pods.json --resource huawei.com/Ascend910 \
  --expected-job-pods 2000 --expected-npu-per-pod 2 \
  --require-active-job-pods
```

混合 profile 核验时，将 `--expected-npu-per-pod 2` 换为 `--task-npu worker-1npu=1 --task-npu worker-2npu=2 --task-npu worker-4npu=4`。本轮结束后已清除测试 Job/Pod 和背景 namespace，调度器恢复缓存开启。尚无 P95、CPU profile、峰值内存、真实 NPU 卡分配与商用插件数据，不应将本地数值直接外推为商用 SLA。缓存路径每次试放前的失败记录清理、域级降级和定向单测已在后续代码中补齐；首次失败域的逐域诊断及修正后的混合卡数大规模性能仍待验证。本次按要求不再追加大规模运行。
