#!/usr/bin/env python3
"""生成 KubeCon 技术图风格的多级拓扑调度原理图。"""

from html import escape
from pathlib import Path


OUT = Path(__file__).parent / "13-principle-summary.svg"
W, H = 1920, 1080
INK = "#222222"
GRAY = "#666666"
GRID = "#C9CDD1"
BLUE = "#0066B3"
GREEN = "#298043"
ORANGE = "#E95420"
GOLD = "#D4AA35"
FONT = "Arial, PingFang SC, Noto Sans CJK SC, Helvetica Neue, sans-serif"


class Slide:
    def __init__(self):
        self.items = [
            f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" '
            f'viewBox="0 0 {W} {H}" role="img" '
            'aria-label="多级训练拓扑调度技术原理">',
            '<defs><marker id="arrow" markerWidth="8" markerHeight="8" refX="7" '
            'refY="4" orient="auto" markerUnits="strokeWidth">'
            f'<path d="M0,0 L8,4 L0,8" fill="none" stroke="{GRAY}" stroke-width="1.4"/>'
            '</marker></defs>',
            '<rect width="1920" height="1080" fill="white"/>',
        ]

    def text(self, x, y, value, size=18, color=INK, weight=400, anchor="start"):
        self.items.append(
            f'<text x="{x}" y="{y}" fill="{color}" text-anchor="{anchor}" '
            f'font-family="{FONT}" font-size="{size}" font-weight="{weight}">'
            f'{escape(str(value))}</text>'
        )

    def line(self, x1, y1, x2, y2, color=GRID, width=1.4, arrow=False, dash=None):
        marker = ' marker-end="url(#arrow)"' if arrow else ""
        dashes = f' stroke-dasharray="{dash}"' if dash else ""
        self.items.append(
            f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" '
            f'stroke="{color}" stroke-width="{width}"{marker}{dashes}/>'
        )

    def node(self, x, y, w, h, label, detail, color):
        self.items.append(
            f'<rect x="{x}" y="{y}" width="{w}" height="{h}" '
            f'fill="white" stroke="{color}" stroke-width="1.6"/>'
        )
        self.text(x + 12, y + 24, label, 17, INK, 700)
        self.text(x + 12, y + 45, detail, 13, GRAY)

    def write(self):
        self.items.append("</svg>")
        OUT.write_text("\n".join(self.items) + "\n", encoding="utf-8")


def generate():
    s = Slide()
    # KubeCon 式标题：白底、短色线、少量说明文字。
    s.items.append(f'<rect x="56" y="43" width="6" height="48" fill="{GOLD}"/>')
    s.text(84, 79, "多级训练拓扑亲和调度：对象映射与放置过程", 36, INK, 700)
    s.text(84, 114, "10 FSDP × 16 EP × 8 Pod × 8 GPU = 10,240 GPU；物理层级：节点 → 机框 → 超节点 → 参数面", 18, GRAY)
    s.line(56, 137, 1864, 137, GRID, 1)

    # 对象映射表。颜色只用于系统标识，不用于整块背景。
    s.text(68, 174, "对象模型", 21, INK, 700)
    columns = [
        (80, BLUE, "kube-scheduler v1.37", [
            ("声明", "Workload 模板树，由业务控制器生成"),
            ("运行时", "1 根 CPG + 10 FSDP CPG + 160 EP PG"),
            ("Pod 归属", "schedulingGroup → 叶 PodGroup"),
        ]),
        (662, GREEN, "KAI-Scheduler", [
            ("声明", "PodGroup.subGroups[] + Topology CR"),
            ("运行时", "1 个 PG，显式列出 170 条 SubGroup"),
            ("Pod 归属", "subgroup-name → 叶 SubGroup"),
        ]),
        (1244, ORANGE, "Volcano（目标方案）", [
            ("声明", "VCJob.workloadTopology[] + members"),
            ("运行时", "1 个 PG，复用 3 条策略定义"),
            ("Pod 归属", "fsdp-id / ep-id → 稳定实例路径"),
        ]),
    ]
    for x, color, name, rows in columns:
        s.items.append(f'<rect x="{x}" y="195" width="42" height="4" fill="{color}"/>')
        s.text(x, 225, name, 20, color, 700)
        for i, (key, value) in enumerate(rows):
            y = 259 + i * 30
            s.text(x, y, key, 15, GRAY, 700)
            s.text(x + 80, y, value, 15, INK)
    s.line(642, 194, 642, 329, GRID)
    s.line(1224, 194, 1224, 329, GRID)
    s.line(56, 342, 1864, 342, GRID, 1)

    s.text(68, 379, "放置过程（以 Volcano 目标调度内核为例）", 22, INK, 700)
    s.text(1850, 379, "两棵树的代表性路径；其余实例省略", 15, GRAY, anchor="end")
    s.line(630, 402, 630, 834, GRID)
    s.line(1290, 402, 1290, 834, GRID)

    # 逻辑树：FSDP[0] 和 EP[0] 的后代展开，旁边以末尾实例示意重复分支。
    s.text(80, 428, "G  训练逻辑组树", 21, ORANGE, 700)
    s.node(225, 450, 220, 54, "training", "全局 Gang：1,280 Pod", ORANGE)
    s.node(95, 550, 210, 54, "FSDP[0]", "128 Pod；共 10 组", ORANGE)
    s.node(365, 550, 210, 54, "FSDP[9]", "其余分支省略", ORANGE)
    s.line(335, 504, 200, 547, GRAY, 1.5, True)
    s.line(335, 504, 470, 547, GRAY, 1.5, True)
    s.text(335, 534, "×10", 14, GRAY, 700, "middle")
    s.node(75, 650, 195, 54, "EP[0]", "8 Pod；每组 16 EP", ORANGE)
    s.node(305, 650, 195, 54, "EP[15]", "其余分支省略", ORANGE)
    s.line(200, 604, 172, 647, GRAY, 1.5, True)
    s.line(200, 604, 402, 647, GRAY, 1.5, True)
    s.text(285, 635, "×16", 14, GRAY, 700, "middle")
    s.node(75, 750, 195, 54, "worker[0]", "Pod：8 GPU", ORANGE)
    s.node(305, 750, 195, 54, "worker[7]", "其余 Pod 省略", ORANGE)
    s.line(172, 704, 172, 747, GRAY, 1.5, True)
    s.line(172, 704, 402, 747, GRAY, 1.5, True)
    s.text(285, 735, "×8", 14, GRAY, 700, "middle")

    # 调度循环：只画真实动作和状态变化，不画装饰性卡片。
    s.text(676, 428, "Volcano Scheduler  /  PlaceTree", 21, INK, 700)
    steps = [
        (468, "1", "Pod 标签 + PG 策略 → GroupTree"),
        (540, "2", "从参数面开始枚举候选域"),
        (612, "3", "递归 Place(FSDP, EP, Pod)"),
        (684, "4", "资源 Filter / 每层 Gang 校验"),
        (756, "5", "可行则提交；失败回滚试放状态"),
    ]
    for i, (y, number, content) in enumerate(steps):
        s.items.append(f'<rect x="676" y="{y}" width="48" height="52" fill="white" stroke="{INK}" stroke-width="1.3"/>')
        s.text(700, y + 34, number, 22, INK, 700, "middle")
        s.items.append(f'<rect x="724" y="{y}" width="500" height="52" fill="white" stroke="{INK}" stroke-width="1.3"/>')
        s.text(744, y + 33, content, 18, INK)
        if i < len(steps) - 1:
            s.line(950, y + 52, 950, y + 69, GRAY, 1.5, True)
    s.line(575, 621, 664, 621, GRAY, 1.7, True)
    s.line(1224, 621, 1310, 621, GRAY, 1.7, True)

    # 物理树：与逻辑树一致，只展开一个代表性超节点/机框分支。
    s.text(1320, 428, "H  HyperNode 物理域树", 21, BLUE, 700)
    s.node(1470, 450, 220, 54, "参数面", "训练根选择的域", BLUE)
    s.node(1330, 550, 210, 54, "超节点[0]", "FSDP 同域", BLUE)
    s.node(1620, 550, 210, 54, "超节点[9]", "其余分支省略", BLUE)
    s.line(1580, 504, 1435, 547, GRAY, 1.5, True)
    s.line(1580, 504, 1725, 547, GRAY, 1.5, True)
    s.node(1315, 650, 195, 54, "机框[0]", "EP 同域", BLUE)
    s.node(1545, 650, 195, 54, "机框[15]", "其余分支省略", BLUE)
    s.line(1435, 604, 1412, 647, GRAY, 1.5, True)
    s.line(1435, 604, 1642, 647, GRAY, 1.5, True)
    s.node(1315, 750, 195, 54, "节点[0]", "1 Pod / 8 GPU", BLUE)
    s.node(1545, 750, 195, 54, "节点[7]", "其余节点省略", BLUE)
    s.line(1412, 704, 1412, 747, GRAY, 1.5, True)
    s.line(1412, 704, 1642, 747, GRAY, 1.5, True)

    s.line(56, 845, 1864, 845, GRID, 1)
    s.text(68, 884, "调度不变量", 20, INK, 700)
    s.text(80, 929, "实例身份", 16, ORANGE, 700)
    s.text(175, 929, "FSDP / EP 路径不能跨父组混并", 17, INK)
    s.text(670, 929, "域包含", 16, BLUE, 700)
    s.text(765, 929, "节点 ⊂ 机框 ⊂ 超节点 ⊂ 参数面", 17, INK)
    s.text(1330, 929, "Gang", 16, GREEN, 700)
    s.text(1400, 929, "各层门槛同时成立", 17, INK)
    s.line(56, 958, 1864, 958, GRID, 1)
    s.text(68, 1003, "注：Kubernetes CPG/TAS 为 v1.37 Alpha；KAI 多级 SubGroup 为已公开能力；Volcano 的 workloadTopology / PlaceTree 是目标设计。", 15, GRAY)
    s.text(1850, 1042, "volcano.sh  ·  多级拓扑调度设计", 13, GRAY, anchor="end")
    s.write()


if __name__ == "__main__":
    generate()
