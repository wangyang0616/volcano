# 昇腾故障快恢开发前验证记录

[公共设计](../../multi-vendor-fault-recovery.md) · [26.2.1 接口和时序](../../multi-vendor-fault-recovery-mindcluster-26.2.1.md) · [联合验收](../../multi-vendor-fault-recovery-acceptance.md)

2026-12-17，在 macOS arm64、Go 1.26.3、Python 3.14 上执行。MindCluster 使用 [v26.2.1](https://gitcode.com/Ascend/mind-cluster/tree/v26.2.1) 的 `9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb`。Volcano 实验使用本仓库 `72f73da86`，`svc.go` 与详设上游 `ad94316f0` 内容相同。未修改生产代码，未连接用户集群，无昇腾卡、CANN、HCCL 或真实 MindIO 运行库。

**只跑设计模型。** 在 Volcano 仓库根目录执行下列命令。只需 Python 3，不需要外部源码、集群或设备。当前共 15 项，覆盖事件顺序、目标身份、计时、预算和重放。它们没有运行真实恢复控制器。要运行当前实现，请使用[控制面和 Kind 自验证入口](../../multi-vendor-fault-recovery-acceptance.md#社区无卡自验证)。

```sh
(cd docs/design/experiments/fault-recovery && python3 -B -m unittest model_test recovery_test)
```

## 开工判断

| 检视项 | 实验结论 | 仍需的证据 |
| --- | --- | --- |
| 不用定制调度器时 TaskD 能否续训 | **进程控制可独立触发，NPU 续训待证。** 原版 Manager 插件产生重启消息，原版 Agent 方法驱动替身回调，从同一检查点启动两个 CPU 子进程。已复现 TaskD 自主处理与文件通知重叠时的重复触发 | E02、E07–E09、E12。普通分配、目录同步、替代 Agent 入组、rank 正确、HCCL 重建、实际优化器步都须通过 |
| 无 Ascend Operator 时 ClusterD 能否工作 | **设备输入和 VCJob 监听可独立工作，缺 CRD 有错误。** AC 的 LIST 返回 404，VCJob 缓存同步，设备输入和分片写出可用 | E01、E05。完整进程冷启、选主、PodGroup、周期聚合、真实故障清除、重启重列、探针及报错频率尚待确认 |
| 多组件共用重置配置 | **可由 Kubernetes 强制单写。** 独立真实 API Server 拒绝越权、拒绝宽权限 SA 和旧版本覆盖。协议写入与节点落盘分开 | E03、R04。真实清单、凭据、owner UID、回收、文件权限、原厂竞争模式与运行时消费还要验证 |
| 训练进度要改多少脚本 | **不要求改动。** 只读现有日志、指标和产物，CPU 实验用独立夹具检查产物 | E10–E13。证据不足时无法证明续训，控制器不等待步数 |

**开发建议**　原版 TaskD 管理进程。Volcano 只按普通重调度语义更新原生 reset，不引入容器内补偿逻辑。先验证原版组合是否能可靠同步和续训，重点覆盖 E07、E08、E15 和 E16。

## 1. TaskD 原版插件和 CPU 进程

[探针](./taskd_test.go.txt)直接调用 [Predicate 和 Handle](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L186)，取出真实消息。构造两个 Agent，初始剩余次数 8，未打开 FaultRecover。只将 reset 固定路径重定向到临时目录。

| 输入 | 实际 Exit 接收者数 | 实际 Restart 接收者数 | 判读 |
| --- | --- | --- | --- |
| 初始 0，随后截断的 JSON | 0 | 0 | 解析失败的日志是负例预期，不证明文件更新原子 |
| 0 变 1 | 0 | 2 | 消息携带余量 7 |
| 同一实例再读 1 | 0 | 0 | 进程内可去重 |
| 新建插件实例再读同一份 1 | 0 | 2 | 旧计数不能跨 Manager 生命周期防重 |
| Agent0 上报故障 | 0 | 0 | Pod 插件不选中，未测其他插件 |
| Agent1 上报故障 | 1 | 1 | 退出 Agent1，重启 Agent0 |
| 故障处理收尾前写 1，收尾后再读 | 0 | 0 | 收尾读取当前计数作为基线，增量被吸收 |
| 故障处理收尾后才写 1 | 0 | 2 | 继上一次自主重启之后再次选中 |

[进程实验](./model_test.py)读取上表“0 变 1”的真实消息，使用 AST 单独载入 [PtAgent.restart_workers](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/python/framework/agent/pt_agent/pt_agent.py#L143) 方法体。用本地进程替代 torch 回调，验证先停再启。两个独立进程读取 `{step=1150, weight=1.0}`，分别执行一次标量 SGD，原子改名输出 `{step=1151, weight=1.4}`。观察者按启动时指定的输入和专属目录绑定本轮，缺成员、重复成员、错父摘要、旧轮、步数不一致或未推进均被拒绝。这里的父摘要由夹具指定，不能独立证明任意应用真正加载了 C。未运行分布式归约、TaskD 网络栈、实际 torchrun、HCCL 或 MindIO。产物检查仅用于实验。生产控制器不采集这些步数，实际加载和全组提交仍需独立验收。

**为什么一次写入不能保证进程只重启一次**　[收尾分支](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L106) 和 [检查文件](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/taskd/taskd/go/framework_backend/manager/plugins/pod/pod_rescheduling.go#L339) 使用进程内计数。只有文件版本、控制器幂等键或一段安静时间都挡不住两个来源分别触发。自主处理的支持范围必须按故障类型验证，特别是整机消失、Agent 已死而无 rank 上报的情形。这组实验解释原版 TaskD 行为。Volcano 只负责按条件写入一次通知，不按进程重启次数或静默时长追加动作。

## 2. 无 Operator 的 ClusterD 和设备同步

[客户端注入](./clients.go.txt)仅给原版包设置测试 client。[探针](./cluster_test.go.txt)按[原版异步启动关系](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/main.go#L89)保留独立 informer，给 AC 注入持续 404，再启动 VC 并观察 CM。实际收到 `/apis/mindxdl.gitee.com/v1/ascendjobs` 请求。AC 的 [WaitForCacheSync](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/informer.go#L846) 在观察期间未返回，[VCJob](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/informer.go#L899) 同步且收到了 train 的 Add。

一次复跑在首条 A3 输入等待超时。原版 [InitCMInformer](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/clusterd/pkg/interface/kube/informer.go#L513) 异步启动，模拟客户端无法按资源版本补发初始 LIST 与 WATCH 之间的变更。测试改为等待模拟 ConfigMap WATCH 注册，随后完整回放通过，单独重复三轮也通过，每轮覆盖两种前缀共 26 个输入。这是测试前提，不能据此推断真实集群是否丢事件。

用 client-go fake 提交带真实校验值的节点 CM。在不同模拟节点分别回放 A3 的 `huawei.com/Ascend910` 与 A5 的 `huawei.com/npu` 两套键和设备前缀。下表 13 个输入在两组均通过，检查了汇总时间、设备名、不健康清单、故障码和分级。原版 CM informer、ParseDeviceInfoCM、DeviceInfoCollector、DeviceCenter.Process、QueryDeviceInfoToReport、AdvanceFaultMapToOriginalFaultMap、GetSafeData 和 updateDeviceInfoCm 逐次执行。实际调用了设备中心处理器，按输入事件同步驱动，未启动全量进程、周期线程、选主或真实插件。

| 节点输入时间（模拟秒） | 注入内容 | 汇总 UpdateTime | 汇总内容 |
| --- | --- | --- | --- |
| 100、400 | 同一故障，仅时间变化 | 100、100 | 保留故障 |
| 401、701、1001 | 一次清除后保持健康 | 401、401、401 | 三次均为 `-Fault="[]"`，`-Unhealthy` 为空 |
| 1002 | 同码复发，带新的故障时间 | 1002 | 再次出现故障 |
| 1003、1303 | 健康列表恢复，故意保留旧的故障数组 | 1003、1003 | `-Unhealthy` 已空，`-Fault` 仍有旧码 |
| 1304、1305、1605 | 清空后注入 `200001002`，级别 `NotHandleFault`，仅更新时间再报 | 1304、1305、1305 | 码在 `-Fault` 内，`-Unhealthy` 为空 |
| 1606、1607 | 再清空，改为 `SeparateNPU` 并在节点输入中同时标记卡 1 不健康 | 1606、1607 | 同一故障码可见，`-Unhealthy` 含卡 1 |

[发布包默认分级](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/build/faultCode.json#L15)和[可选改级示例](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/docs/zh/scheduling/04_usage/04_fault_detection_and_diagnosis/03_configuration/05_task_hang_detection.md#L61)用于构造这两种输入。这里只证明 ClusterD 对给定节点 CM 的汇总行为。探针没有触发真实卡死、运行设备检测器或证明改级本身会生成何种卡清单。

**结果解释**　26.2.1 的业务去重忽略纯时间变化。可以确认源时间长期不变并不必然代表上报中断。1003、1303 两次注入验证了源端冲突可传到汇总，不能据此认定现场一定是 Device Plugin 或 ClusterD 的缺陷。一份比原故障更新且各字段一致的清除报告可关闭去重区间。仅凭 `-Unhealthy` 为空无法判断清除。上表验证的是汇总行为，已提交的恢复动作无需等待清除。详设第 3 节列出源码与现场定位步骤。

[Device Plugin 探针](./device_test.go.txt)直接调用 [checkPod](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/cur_node_informer.go#L67) 和 [ResourceEventHandler](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/kubeclient/kubeclient.go#L399)。仅有 AscendReal 不匹配，分别新增 `huawei.com/Ascend910` 或 `huawei.com/npu` 注解均使对应过滤器从 false 变 true，入队一次 Add，匹配后普通 Pod 更新不入队。通过过滤后的 CM 仅更改资源版本也入队一次 Update。未执行 [设备包落盘](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendtolerance.go#L384)，目录存在性、截断重读与权限仍是 E07 前提。没有据此要求伪造选卡注解。

### 双平台设备编号验证

[设备编号探针](./product_test.go.txt)给 v26.2.1 原版函数提供逻辑 2 对应物理 5、逻辑 5 对应物理 2 的合成映射。A3、A5 的[资源前缀](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascend910.go#L78)分别为 `Ascend910`、`npu`。[配置编号转换](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L927)的输入均为 2，A3 返回 2，A5 返回 5。

另一项 A5 测试用原版 `assemblePhyDevices` 构造物理 2 的名称 `npu-2`，将此名称直接注入 [getDeviceListIP](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-device-plugin/pkg/device/ascendcommon.go#L938) 的设备列表。结果键为 5、设备 IP 为空。输入无映射的 7 返回错误，日志中的错误为预期负例。实验用替身返回 A5 型号，未接入真实驱动、kubelet 和容器。它证明配置生成时输入编号的含义会改变结果，不能证明生产链路必然把物理名当作逻辑名。E02 必须采集原始分配、可见 ID、物理设备及本轮 Pod 配置交叉核对。

## 3. 真实 API Server 的权限与并发实验

[权限脚本](./apiserver_test.py)在回环随机端口启动从源码构建的 kube-apiserver v1.36.1 和 etcd 3.6.8，使用临时证书、独立 kubeconfig、真实 RBAC 与 ValidatingAdmissionPolicy。以模拟身份发请求。临时进程结束后回收数据。

| 请求 | 实测 |
| --- | --- |
| Volcano 身份以原生格式创建，按资源版本一次更新 `reset.json`、`checkCode` 和 `volcano.sh/recovery-action` | 成功，读回 `RetryTime=1`、详设中的 SHA-256 和 `job-u/7/1` |
| 设备插件、ClusterD 只读身份及训练身份 PATCH、DELETE | 全部拒绝。设备身份 GET 成功，训练身份 GET 拒绝 |
| 与 Volcano 具有相同命名空间权限的另一身份，尝试创建、修改、删除保留前缀 CM | 创建为服务端 dry-run，三种操作均被准入拒绝。非保留名称可正常创建 |
| 忽略成功响应，重放旧 resourceVersion 的 PUT，再按相同动作键调和，最后换成新动作键 | 旧 PUT 返回 Conflict，同动作不再 PUT，resourceVersion 不变。两个独立动作的计数序列为 `0 → 1 → 1 → 2` |
| 带旧 UID 删除 A，创建同名 B 后重放原请求 | API Server 返回 Conflict，B 的 UID 保持不变。此处用临时 ConfigMap 验证 DeleteOptions 的 UID 前置条件 |

这里验证的是 Kubernetes API 的身份与并发保护，丢响应通过忽略第一次成功返回模拟。真实 VCJob 状态提交、Pod 与 PodGroup 删除路径、跨对象竞态、属主核验、去标签绕过、权限撤销和 GC 仍待集成测试。脚本未部署原厂 SA 或生产准入规则。CM 更新与文件消费是两次不同的确认。

## 4. Volcano 网络插件和控制器模型

[svc 探针](./svc_test.go.txt)用 fake client 调用本仓库插件的 OnJobAdd 两次、OnPodCreate 和 OnJobDelete。默认创建无头 Service，未就绪地址发布为 false，NetworkPolicy 数为 1。开启发布后为 true 和 1，另加禁用网络策略参数后为 true 和 0。hostname 与 subdomain 分别为 demo-worker-0 和 demo。删除钩子会删除 Service 及受管网络策略。另运行 Kubernetes v0.36.1 的 TestPodToEndpoint 和 TestReconcile1EndpointSlicePublishNotReadyAddresses，通过。仍需在真实集群验证 DNS、CNI 和端口。

同一探针的 `TestReviewAscendDependencies` 仅向默认化模型传入插件 map。单插件和显式加一个或两个依赖共四种写法，重复合并后结果一致。两种回调顺序下，真实 `svc` 与 `hcclrank` 插件都正确生成主机名、子域和 rank，只有一套共享资源。另测未启用昇腾、其他框架已补的依赖、自定义参数、显式 false 和单横线选项，均保留原值。这里只验证合并和回调，未运行拟议 webhook、业务参数校验或真实 MPI 训练。

[Job 控制器探针](./job_test.go.txt)直接调用当前分支的 `createJobPod`、`addPod`、`updatePod` 和内存工作队列。没有修改这些函数。

| 输入 | 实际结果 | 对设计的影响 |
| --- | --- | --- |
| 将同一 worker-3 在 Job 版本 7、重试计数 0 和 1 时各构造一次 | 名称相同，属主与版本不变，`volcano.sh/job-retry-count` 分别为 0 和 1 | 复用创建计数识别补位，保留的健康副本不要求同一计数 |
| 初次 Add 一个已经 Failed 的 Pod | 队列事件为 PodPending | 重启后不可只等新 PodFailed 事件 |
| Add 一个 Running Pod，再更新为 Failed | 先 PodPending，后 PodFailed，均携带源 Pod UID | 两个入口需要按同一当前实例去重 |

另在该探针中注册仅模拟 `MINDX_TASK_ID` 注入的测试回调，与真实 `svc`、`hcclrank` 一起经过 `pluginOnPodCreate`。初建、补位、整组重建均使用同一 Job UID，同名重提改用新值。重复执行身份回调只保留一项，同名冲突、重复和未知引用被拒绝。模板和 Pod 亲和性保持不变，四次创建均保留 `volcano.sh/template-uid=demo-worker`。未实现正式插件或运行拟议的恢复分支。I13 和 P08 仍须验证真实换主、并发和重复交付。

[控制器模型](./model_test.py)的四个测试仅执行拟议规则，覆盖信号正反序、同轮、错 UID、普通重启提交后迟报、取消、硬件延迟期清除、提交后迟到的清除、持续告警、清除后复发及删除前置条件。不能替代未来 Volcano 集成测试。实际 [syncJob](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L535) 会识别失同步注解并进入[删除分支](https://github.com/volcano-sh/volcano/blob/ad94316f0c420614c3e0108453148d271d79407e/pkg/controllers/job/job_controller_actions.go#L615)，因此恢复中不写该注解。

### 节点禁调与解除

[调度探针](./predicates_test.go.txt)使用当前分支默认的 Volcano predicates，在独立会话中构造同名节点的不同状态快照，调用真实 `PrePredicateFn`、`PredicateForAllocateAction` 和抢占、回收共用的 `PredicateForPreemptAction`。保留标准模板标识，不添加恢复专用调度条件。八个场景均通过，两条过滤路径结果一致。

| 节点快照与 Pod 条件 | 过滤结果 |
| --- | --- |
| 仅 Ready=False 还没有对应污点，或仅有自定义 HardwareFault Condition | 两种场景均可入选 |
| not-ready、unreachable 或自定义故障的 NoSchedule 污点，Pod 没有匹配容忍 | 三种场景均拒绝 |
| 对自定义故障污点显式配置匹配容忍 | 可入选 |
| 显式 cordon，Pod 无相应容忍 | 拒绝 |
| 恢复 Ready，无污点、无 cordon | 可入选 |

[NodeInfo](../../../../pkg/scheduler/api/node_info.go#L352) 不直接根据 Condition 排除节点。现有 [NodeUnschedulable](../../../../pkg/scheduler/plugins/predicates/predicates.go#L545) 与 [TaintToleration](../../../../pkg/scheduler/plugins/predicates/predicates.go#L578) 检查实际禁调约束。该实验没有运行真实节点生命周期控制器、NPD、调度队列唤醒或绑定，未验证跨组件更新时差。P09–P11 仍需集成验证。

### v10 当前动作与重复投递

[当前动作模型](./recovery_test.py)的 11 个测试均通过。模拟同一 Job 的条件更新、原生通知防重和无需通知的第二家厂商。未运行实际的快恢控制器或训练 Pod。

| 重放输入 | 检查点 |
| --- | --- |
| 同一来源重复、多目标与旧资源版本提交 | 只保留两个不同目标，扣一次 |
| 同卡替换，单向事件源不发清除 | Pod 和 Job 两条路径均可结束，分配身份不符不能完成。F1 迟报或同标识改时间无效。B 分配后独立发生的 F2 可再次提交 |
| 本次分配违反有效隔离约束 | 尚未通知时暂缓，已通知时不重发。解除真实冲突后复用 B，最终只递增一次 |
| 同名替换、响应丢失、动作已结束后再发旧事件 | 新 UID 不被旧请求删掉，reset 不双增。新 Pod 独立失败仍可再提交 |
| 执行中出现第二个故障目标 | 不并发新增局部动作。只有 Failure 获授权才扩大一次，升级后不再持有局部目标和时限，旧动作不能继续写 |
| 等待资源及超时边界 | 无授权时不存起点，继续原调度。获授权时保留提交时刻，到期可升级，旧 Pod 已消失也能判断时间。缺失必要的起始时间时不升级、不扣账 |
| 预算不足、只剩最后一次和 rank 0 | 不越过剩余预算或扩大权限。跳过局部直达整组只扣一次 |
| 只支持 Job 的组合 | 仅记录范围和旧组 UID，无局部目标、起点或通知对象。原 PodGroup 未替换不能完成，整组更换后版本和预算各加一次 |
| 不区分 0 号的对等副本 | 可仅替换 0 号。另测补位失败后转 Job，旧动作不能完成新一轮。不依赖昇腾字段或 reset |

模型把身份、能否局部替换、调度、通知及失败事实作为输入。条件更新以顺序调用模拟。真实故障时间归属、控制器换主和跨对象竞态仍需 I、R、E 组集成验证。进程内部防重由 TaskD 负责。当前测试直接给定这些输入，未实现第二家厂商插件、故障源解析或准入注册。

### 原生重调度的范围选择

[复现入口](./run.py)从发布提交提取 7 个原始 Go 函数及其常量，在临时模块中编译。[测试夹具](./selection_test.go.txt)仅提供必要的结构、空日志和普通拓扑。输入为已判定故障的 8 个 NPU 成员，各自独占节点，进程级恢复关闭。分别调用 [主成员判定](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L301)、[升级计数](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L427)和[逐个选择](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/job.go#L409)，记录若此刻执行删除会选中的逻辑序号。9 个子用例全部通过。

| 设置 | 已标记故障的序号 | 升级函数调用次数 | 实际入选 | 计数与删除标记 |
| --- | --- | --- | --- | --- |
| Job | 3 | 0 | 0–7 | 未调用升级 |
| Pod | 3 | 0 | 3 | 未调用升级 |
| Pod | 3、6 | 0 | 3、6 | 未调用升级 |
| Pod，无额外角色标签 | 0 | 0 | 0–7 | 未调用升级 |
| Pod，上限为 pod | 0 | 0 | 0 | 未调用升级 |
| Pod，0 号带 `training.kubeflow.org/replica-type=worker` | 0 | 0 | 0 | 未调用升级 |
| Pod | 3 | 11 | 3 | 11，已执行标记保留 |
| Pod | 3 | 12 | 0–7 | 12，清除已执行标记 |
| Pod，上限为 pod | 3 | 12 | 3 | 0，已执行标记保留 |

实验直接设置 `ReScheduleLimit` 和故障集合，未运行准入、故障归属、调度循环、真实删除或 TaskD。尤其不能由第 5、6 行断言替换 0 号后可续训。只有仍在[故障缓存处理分支](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/internal/rescheduling/reschedule.go#L351)、旧 Pod 删除完成且尚未达到 `minAvailable` 等条件持续成立，计数才有机会促成后续升级。[常量 12](https://gitcode.com/Ascend/mind-cluster/blob/9f1e8da40f4c77b6f6ed50fc48d5f86cbc1485eb/component/ascend-for-volcano/common/util/constants.go#L249) 的单位是符合条件的调度会话，无法换算成固定秒数。

## 5. 复现

在 Volcano 仓库根目录执行。完整的 `run.py` 实验要求已校验的干净 MindCluster 发布源码、Go 与 Python 3，首次可能下载 Go 模块。权限实验另需 openssl、kubectl 及两个本地可执行文件，路径由参数指定。仅在开发机运行实验，勿使用生产凭据。

```sh
probe=docs/design/experiments/fault-recovery
python3 "$probe/run.py" /path/to/mind-cluster
python3 "$probe/apiserver_test.py" /path/to/directory-containing-kube-apiserver-and-etcd
python3 "$probe/model_test.py"
python3 "$probe/recovery_test.py"
```

第一条执行原生范围选择、Volcano svc、Job 控制器函数、调度过滤、四个 MindCluster 包和 CPU 进程实验，包含4 项信号模型和 11 项当前动作示例。最后两条可在没有外部源码时单跑规则模型。范围选择使用上述临时模块，其余 Go 实验使用临时 overlay 添加测试并隐藏被测 MindCluster 包自带的测试文件，避免测试初始化和二进制打桩干扰。macOS 上 DCMI 的 C 枚举类型无法直接编译。仅设备编号测试在临时 overlay 中将两个未使用的多 Die 策略方法改为调用即失败，未修改被测编号函数或原版工作树。模块文件在临时目录中更新，保留原模块的相对路径规则。请使用 Python 默认模式，以保留断言。

补充复现 EndpointSlice 测试。临时 modfile 保留本仓库的版本替换。

```sh
tmp=$(mktemp -d)
cp go.mod "$tmp/kube.mod"
cp go.sum "$tmp/kube.sum"
go test -mod=mod -modfile="$tmp/kube.mod" -count=1 -run 'Test(Reconcile1EndpointSlicePublishNotReadyAddresses|PodToEndpoint)$' k8s.io/endpointslice
```

**环境限制**　直接运行原有测试时，ClusterD 部分测试在 gomonkey 初始化阶段失败，完整设备包受 Darwin 下 DCMI 的 CGO 枚举类型限制。kind 节点因虚拟机 inotify 资源不足未启动，两个临时集群均已清理。权限改用独立真实控制面验证。没有执行 kubelet 设备分配、真实网络或节点隔离，也没有从模拟时钟推算产品性能。
