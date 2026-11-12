# VCJob 多级训练拓扑技术图

> 这些图对应[主设计文档](vcjob-topology-members-api.md)。图中的多级能力均为目标设计，尚未实现。SVG 源文件可缩放；前八张图运行 [`generate.py`](images/workload-topology/generate.py) 更新，汇总技术图运行 [`generate_technical_summary.py`](images/workload-topology/generate_technical_summary.py) 更新。

## 汇总技术原理图

![训练逻辑组树、PlaceTree 放置过程与 HyperNode 物理域树](images/workload-topology/13-principle-summary.svg)

图按训练用户声明、调度组和物理域的对象关系展开。橙色标识 Volcano 逻辑组，蓝色标识物理 HyperNode；顶部对照 kube-scheduler 与 KAI-Scheduler 的对象组织方式。

## 1. 技术边界

![VCJob、控制器、PodGroup、调度器和 HyperNode 的技术边界](images/workload-topology/01-overview.svg)

VCJob 定义目标实例和 Pod 模板，控制器生成 PodGroup 与 Pod 路径标签，调度器使用 HyperNode 物理树放置。

## 2. 万卡训练的逻辑层级与数量

![10,240 GPU 训练的 FSDP、EP、worker 逻辑树和 TP 扩展](images/workload-topology/02-logical-tree.svg)

10 FSDP × 每 FSDP 16 EP × 每 EP 8 worker Pod × 每 Pod 8 GPU = 10,240 GPU；插入 TP 后总 Pod 数不变。

## 3. VCJob 到 PodGroup 的逐层映射

![VCJob 用户单元、PodGroup 策略及 Pod 标签映射](images/workload-topology/03-api-mapping.svg)

PodGroup 保存最低门槛和约束；`replicas` 仍由 VCJob 保存。一个策略定义可以展开为很多实际实例。

## 4. 逻辑树映射到 HyperNode 物理树

![FSDP 和 EP 实例选择包含关系正确的 HyperNode 域](images/workload-topology/04-hypernode-placement.svg)

物理层级从小到大是节点 → 机框 → 超节点 → 参数面；图从参数面向节点展开。父子实例选域有包含关系；不同兄弟实例是否分散，需要独立的组间反亲和规则。

## 5. 同一单元内的多 Task

![EP 内 worker 与 helper 共享实例路径并满足局部角色门槛](images/workload-topology/05-mixed-tasks.svg)

一个 EP 包含 8 个 worker 与 1 个 helper；两个 Task 模板共享 `fsdp-id/ep-id`，分别有自己的叶策略。

## 6. 统一组树调度流程

![旧新输入归一化、递归选域、Gang 检查和事务回滚](images/workload-topology/06-scheduler-flow.svg)

旧与新 PodGroup 仅在归组方式上不同；后续 Gang、拓扑、Predicate、回滚和抢占都调用同一内核。

## 7. 平滑演进路径

![旧 partitionPolicy 和新 workloadTopology 汇入同一 PlaceTree](images/workload-topology/07-compatibility.svg)

旧对象和 Pod 标签不原地改写；旧一层树与新多层树进入统一调度模型。

## 8. 目标副本数与部分 Gang

![10 个目标 FSDP 与 8 个完整 FSDP 启动门槛](images/workload-topology/08-partial-gang.svg)

创建目标仍为 1,280 Pod；至少 8 个完整 FSDP、1,024 Pod 才满足启动门槛。
