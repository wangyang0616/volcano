# VCJob 故障快恢示例

适用于包含 `JobRecovery` 的 Volcano 分支。默认关闭。示例使用独立实验集群、`train/demo`、三个 worker 和一台备用节点。A3、A5 分开验证。镜像地址、设备资源、存储和账号需要按实际环境配置。

| 目标 | 入口 |
| --- | --- |
| 已有 VCJob 只需要整组重建 | 把[最小策略片段](../../docs/user-guide/how_to_use_job_recovery_zh.md#1-选择恢复方式)合入原作业。`PodFailed → Job` 无需为恢复增加 NPU 申请、网络插件或 TaskD 挂载 |
| 已有初始化容器或日志、监控边车 | 参考[多容器模板](../../docs/user-guide/how_to_use_job_recovery_zh.md#复用现有训练-pod)。局部恢复或设备归属按 NPU 申请识别训练容器，容器顺序不限 |
| 没有 NPU，先验证控制器 | 在仓库根目录执行 `make test-recovery`。按 [CPU 测试手册](../../docs/development/job-recovery-testing-zh.md#1-cpu-环境)继续运行独立控制面或 Kind。无需部署本目录清单 |
| 安装外部组件 | 按[用户手册第 3 节](../../docs/user-guide/how_to_use_job_recovery_zh.md#3-平台管理员准备昇腾侧)获取固定版本的官方清单和镜像，再渲染[两组件补丁](./mindcluster/kustomization.yaml.in) |
| 限制 reset 写入 | [准入策略](./reset-writer.yaml)仅保护 `train/reset-config-demo`。部署前核对控制器和垃圾回收身份 |
| 创建训练作业 | 用[训练补丁](./training/kustomization.yaml.in)和[基础 VCJob](./ascend.yaml)生成清单。按[用户手册第 4 节](../../docs/user-guide/how_to_use_job_recovery_zh.md#4-作业用户提交训练作业)核实训练入口、TaskD、共享检查点和插件 |
| 自定义训练 Task 名称 | 按[改名示例](../../docs/user-guide/how_to_use_job_recovery_zh.md#自定义训练-task-名称)同步更新 0 号 Pod 地址。仅配置 `ascend-recovery` 即可自动匹配角色 |
| A3 使用自定义 Kubernetes 资源名 | 按[资源别名说明](../../docs/user-guide/how_to_use_job_recovery_zh.md#34-可选的-a3-资源别名)配置控制器。作业按实际资源名申请，设备分配注解与故障键沿用 Ascend910 标准 |
| 按分区替换成员 | 使用[分区示例](../../docs/user-guide/how_to_use_job_recovery_zh.md#按分区恢复)将默认清单改为 8 个 worker、每区 2 个 Pod。3 号故障同时替换 2、3 号 |
| 确认真机续训 | 按[昇腾测试手册](../../docs/development/job-recovery-testing-zh.md#2-真实昇腾集群)分项核对编排、分配、文件与训练进度 |

请勿直接对目录执行 `kubectl apply -f`。基础文件包含占位镜像，`.in` 文件需要先渲染。原厂要求 ClusterD 启动前部署 Ascend Operator，本方案省去 Operator 的组合尚待真机验证。

[社区提案](../../docs/design/vcjob-recovery-proposal-zh.md) · [技术架构](../../docs/design/multi-vendor-fault-recovery.md) · [MindCluster 原生与替代关系](../../docs/design/multi-vendor-fault-recovery-mindcluster-26.2.1.md#原生职责与替代关系)
