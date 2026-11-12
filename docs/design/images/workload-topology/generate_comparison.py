#!/usr/bin/env python3
"""生成 kube-scheduler / KAI-Scheduler / Volcano 的中文对比 SVG。"""

from generate import (
    Figure, ORANGE, ORANGE_DARK, ORANGE_LIGHT, BLUE, BLUE_DARK,
    BLUE_LIGHT, GREEN, GREEN_LIGHT, INK, MUTED, BORDER, LINE,
)


def save(f, name):
    f.save(name, "竞品现状以 Kubernetes v1.37 与 KAI 官方文档为准；Volcano 为设计草案",
           "volcano.sh / 竞品对比")


def architecture():
    f = Figure(1500, 780, "三种多级拓扑方案：声明与运行时边界",
               "蓝色：kube-scheduler；绿色：KAI-Scheduler；橙色：拟议 Volcano API", 9)
    cols = [
        (55, BLUE_LIGHT, BLUE, BLUE_DARK, "kube-scheduler v1.37", [
            ("业务工作负载 / 控制器", "JobSet 等上层控制器提供副本数"),
            ("Workload 模板树", "递归模板，只定义调度策略"),
            ("CPG / PG 运行时树", "每个组实例独立对象；Pod 指向叶 PG"),
        ]),
        (535, GREEN_LIGHT, GREEN, GREEN, "KAI-Scheduler", [
            ("训练工作负载 / 显式 PG", "Pod Grouper 或外部控制器建组"),
            ("一个 PodGroup", "subGroups[].parent 连接实例树"),
            ("Topology CR + Pod 标签", "物理标签层级；Pod 指向叶 SubGroup"),
        ]),
        (1015, ORANGE_LIGHT, ORANGE, ORANGE_DARK, "Volcano 目标方案", [
            ("VCJob workloadTopology[]", "members + replicas 描述逻辑定义树"),
            ("Job Controller 转换", "展开 Pod 数与稳定实例路径"),
            ("一个 PG + HyperNode", "策略定义复用；运行时按标签归组"),
        ]),
    ]
    for x, fill, stroke, dark, heading, cards in cols:
        f.rect(x, 130, 430, 530, "#FFFFFF", stroke, 18, 2)
        f.rect(x, 130, 430, 58, fill, fill, 18, 0)
        f.text(x + 22, 168, heading, 22, dark, 700)
        for i, (title, description) in enumerate(cards):
            y = 214 + 143 * i
            f.rect(x + 24, y, 382, 103, fill, stroke, 12)
            f.text(x + 43, y + 38, title, 18, dark, 700)
            f.text(x + 43, y + 72, description, 15, INK)
            if i < 2:
                f.path(f"M{x+215} {y+103} V{y+133}", stroke, 2.4, True)
    f.rect(55, 685, 1390, 45, "#F8FAFC", BORDER, 10)
    f.text(77, 715, "共同点：逻辑组树约束 + 物理拓扑域选择 + 分层 Gang；差异在用户副本表达与运行时组实例的物化方式。", 17, INK)
    save(f, "09-competitor-architecture.svg")


def kube_tree():
    f = Figure(1500, 835, "Kubernetes：静态 Workload 模板 → 运行时对象树",
               "示意 2 × 2 × 2 小型训练；模板声明调度要求，业务控制器创建全部组实例和 Pod", 10)
    f.rect(55, 130, 610, 615, BLUE_LIGHT, BLUE, 18, 2)
    f.text(84, 172, "Workload · 静态模板", 23, BLUE_DARK, 700)
    f.card(95, 210, 530, 94, "training · CompositePodGroupTemplate", ["minGroupCount: 2 · 参数面"], "k8s", 17)
    f.card(140, 355, 485, 94, "fsdp · CompositePodGroupTemplate", ["minGroupCount: 2 · 超节点"], "k8s", 17)
    f.card(185, 500, 440, 94, "ep · PodGroupTemplate", ["minCount: 2 · 机框"], "k8s", 17)
    f.path("M360 304 V345", BLUE, 2.5, True)
    f.path("M380 449 V490", BLUE, 2.5, True)
    f.text(95, 652, "模板项：1 根 + 1 FSDP + 1 EP", 17, BLUE_DARK, 700)
    f.text(95, 687, "没有 replicas；实例数量由业务控制器决定", 16, INK)
    f.path("M665 435 H745", LINE, 3, True)
    f.text(705, 413, "实例化", 15, MUTED, 700, "middle")
    f.rect(750, 130, 695, 615, "#FFFFFF", BLUE, 18, 2)
    f.text(780, 172, "运行时 · 对象与 Pod", 23, BLUE_DARK, 700)
    f.card(795, 205, 605, 83, "training-root · CPG × 1", ["参数面 · 直接子组至少 2"], "k8s", 17)
    for idx, x in enumerate((795, 1100)):
        f.card(x, 350, 280, 96, f"fsdp-{idx} · CPG", ["超节点 · 子组至少 2", "共 2 个 FSDP 实例"], "k8s", 16)
        f.path(f"M{1095 if idx == 0 else 1100} 288 L{x+140} 340", BLUE, 2.2, True)
    for idx, x in enumerate((795, 965, 1135, 1305)):
        f.card(x, 515, 135, 94, f"EP {idx}", ["PG · 机框", "2 Pod"], "k8s", 15)
        parent_x = 935 if idx < 2 else 1240
        f.path(f"M{parent_x} 446 L{x+67} 505", BLUE, 2.1, True)
    f.text(795, 665, "1 根 CPG + 2 FSDP CPG + 4 EP PG + 8 Pod", 16, BLUE_DARK, 700)
    f.text(795, 697, "Pod.spec.schedulingGroup.podGroupName 指向叶 PG", 15, INK)
    save(f, "10-kube-workload-tree.svg")


def kai_tree():
    f = Figure(1500, 835, "KAI：一个 PodGroup 内的实例树与独立 Topology 树",
               "逻辑实例用 subGroups[].parent 连接；Topology CRD 指定物理节点标签的先后层级", 11)
    f.rect(55, 130, 800, 615, GREEN_LIGHT, GREEN, 18, 2)
    f.text(83, 173, "PodGroup · 逻辑实例树", 23, GREEN, 700)
    f.card(105, 218, 700, 87, "train-2x2 · 根", ["minSubGroup: 2 · required: 参数面"], "success", 17)
    f.card(105, 355, 320, 92, "fsdp-0", ["minSubGroup: 2 · 超节点"], "success", 17)
    f.card(485, 355, 320, 92, "fsdp-1", ["minSubGroup: 2 · 超节点"], "success", 17)
    f.path("M455 305 L265 345", GREEN, 2.4, True)
    f.path("M455 305 L645 345", GREEN, 2.4, True)
    for idx, x in enumerate((105, 275, 485, 655)):
        f.card(x, 515, 150, 92, f"ep-{idx%2}", ["minMember: 2", "required: 机框"], "success", 15)
        f.path(f"M{265 if idx < 2 else 645} 447 L{x+75} 505", GREEN, 2.2, True)
    f.text(105, 667, "Pod 仅标注叶子：kai.scheduler/subgroup-name", 16, GREEN, 700)
    f.text(105, 699, "本例：2 个 FSDP + 4 个 EP = 6 条 SubGroup", 16, INK)
    f.rect(895, 130, 550, 615, "#FFFFFF", GREEN, 18, 2)
    f.text(923, 173, "Topology CR · 物理标签树", 23, GREEN, 700)
    levels = [
        ("example.com/parameter-plane", "训练根选一个参数面"),
        ("example.com/supernode", "各 FSDP 在所属参数面内选超节点"),
        ("example.com/chassis", "各 EP 在所属超节点内选机框"),
        ("kubernetes.io/hostname", "最终映射到节点与 Pod"),
    ]
    for idx, (name, detail) in enumerate(levels):
        y = 225 + idx * 122
        f.card(940, y, 460, 85, name, [detail], "success", 16)
        if idx < 3:
            f.path(f"M1170 {y+85} V{y+112}", GREEN, 2.3, True)
    save(f, "11-kai-subgroup-tree.svg")


def scale():
    f = Figure(1500, 820, "10,240 GPU：三种方案的声明和展开规模",
               "每 Pod 8 GPU；10 个 FSDP × 每组 16 个 EP × 每组 8 Pod = 1,280 Pod", 12)
    data = [
        (55, BLUE_LIGHT, BLUE, BLUE_DARK, "kube-scheduler v1.37", [
            ("静态声明", "1 根 + 1 FSDP + 1 EP 模板"),
            ("运行时实例", "1 根 CPG + 10 CPG + 160 PG"),
            ("Pod", "1,280；需业务控制器生成"),
        ]),
        (535, GREEN_LIGHT, GREEN, GREEN, "KAI-Scheduler 显式树", [
            ("静态/运行时 PG", "一个 PG 内写 170 条 SubGroup"),
            ("实例父引用", "10 条 FSDP + 160 条 EP"),
            ("Pod", "1,280；各 Pod 指向叶 SubGroup"),
        ]),
        (1015, ORANGE_LIGHT, ORANGE, ORANGE_DARK, "Volcano 目标方案", [
            ("用户 VCJob", "3 个单元定义 + 1 个 Task 模板"),
            ("调度 PG", "2 个单元策略 + 1 个 Task 叶策略"),
            ("Pod", "1,280；稳定标签携带实例路径"),
        ]),
    ]
    for x, fill, stroke, dark, title, entries in data:
        f.rect(x, 135, 430, 505, "#FFFFFF", stroke, 17, 2)
        f.rect(x, 135, 430, 62, fill, fill, 17, 0)
        f.text(x+21, 175, title, 19, dark, 700)
        for i, (heading, detail) in enumerate(entries):
            y = 225 + i*128
            f.rect(x+22, y, 386, 100, fill, stroke, 11)
            f.text(x+39, y+35, heading, 17, dark, 700)
            f.text(x+39, y+70, detail, 14, INK)
    f.rect(55, 677, 1390, 77, "#F8FAFC", BORDER, 12)
    f.text(82, 710, "数量少不等于调度更快。三者都要处理 1,280 个 Pod，并受候选域数量、资源紧张程度与回溯策略影响。", 16, INK)
    f.text(82, 739, "Kubernetes CPG / 多级 TAS 为 Alpha；Volcano 是未实现方案；公开资料无可直接套用的万卡性能结论。", 15, MUTED)
    save(f, "12-scale-comparison.svg")


def principle_summary():
    from generate_technical_summary import generate
    generate()


if __name__ == "__main__":
    architecture()
    kube_tree()
    kai_tree()
    scale()
    principle_summary()
