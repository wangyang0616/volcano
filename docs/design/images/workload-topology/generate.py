#!/usr/bin/env python3
"""生成 VCJob 多级任务拓扑设计文档中的 SVG 技术图。"""

from html import escape
from pathlib import Path


OUT = Path(__file__).parent
ORANGE = "#F15A24"
ORANGE_DARK = "#B93812"
ORANGE_LIGHT = "#FFF1E9"
BLUE = "#326CE5"
BLUE_DARK = "#1E429F"
BLUE_LIGHT = "#EEF5FF"
INK = "#1F2937"
MUTED = "#64748B"
LINE = "#94A3B8"
BORDER = "#CBD5E1"
PALE = "#F8FAFC"
GREEN = "#15803D"
GREEN_LIGHT = "#ECFDF3"


class Figure:
    def __init__(self, width, height, title, subtitle, number):
        self.width = width
        self.height = height
        self.parts = [
            f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {width} {height}" '
            f'width="{width}" height="{height}" role="img" aria-label="{escape(title)}">',
            '<defs><marker id="arrow" markerWidth="9" markerHeight="9" refX="8" '
            'refY="4.5" orient="auto"><path d="M0,0 L9,4.5 L0,9 Z" fill="#64748B"/></marker>'
            '<marker id="arrow-orange" markerWidth="9" markerHeight="9" refX="8" '
            'refY="4.5" orient="auto"><path d="M0,0 L9,4.5 L0,9 Z" fill="#F15A24"/></marker>'
            '<marker id="arrow-blue" markerWidth="9" markerHeight="9" refX="8" '
            'refY="4.5" orient="auto"><path d="M0,0 L9,4.5 L0,9 Z" fill="#326CE5"/></marker>'
            '<marker id="arrow-green" markerWidth="9" markerHeight="9" refX="8" '
            'refY="4.5" orient="auto"><path d="M0,0 L9,4.5 L0,9 Z" fill="#15803D"/></marker>'
            '</defs>',
            f'<rect x="0" y="0" width="{width}" height="{height}" fill="#FFFFFF"/>',
            f'<rect x="0" y="0" width="{width}" height="8" fill="{ORANGE}"/>',
            f'<text x="54" y="55" fill="{INK}" font-size="27" font-weight="700" '
            f'font-family="Helvetica Neue, PingFang SC, Noto Sans CJK SC, Arial, sans-serif">{escape(title)}</text>',
            f'<text x="54" y="84" fill="{MUTED}" font-size="15" '
            f'font-family="Helvetica Neue, PingFang SC, Noto Sans CJK SC, Arial, sans-serif">{escape(subtitle)}</text>',
            f'<text x="{width - 54}" y="55" text-anchor="end" fill="{ORANGE_DARK}" '
            f'font-size="14" font-weight="700" font-family="Arial, sans-serif">VOLCANO / K8S  ·  {number:02d}</text>',
            f'<line x1="54" y1="101" x2="{width - 54}" y2="101" stroke="{BORDER}"/>',
        ]

    def add(self, markup):
        self.parts.append(markup)

    def rect(self, x, y, w, h, fill=PALE, stroke=BORDER, radius=12, sw=1.5, dash=None):
        dashed = f' stroke-dasharray="{dash}"' if dash else ""
        self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{radius}" '
                 f'fill="{fill}" stroke="{stroke}" stroke-width="{sw}"{dashed}/>')

    def text(self, x, y, value, size=16, color=INK, weight=400, anchor="start"):
        self.add(f'<text x="{x}" y="{y}" text-anchor="{anchor}" fill="{color}" '
                 f'font-size="{size}" font-weight="{weight}" '
                 f'font-family="Helvetica Neue, PingFang SC, Noto Sans CJK SC, Arial, sans-serif">'
                 f'{escape(str(value))}</text>')

    def lines(self, x, y, values, size=15, gap=24, color=INK, weight=400, anchor="start"):
        for index, value in enumerate(values):
            self.text(x, y + index * gap, value, size, color, weight, anchor)

    def path(self, d, color=LINE, width=2, arrow=False, dash=None):
        marker = ' marker-end="url(#arrow)"' if arrow else ""
        if arrow and color == ORANGE:
            marker = ' marker-end="url(#arrow-orange)"'
        if arrow and color == BLUE:
            marker = ' marker-end="url(#arrow-blue)"'
        if arrow and color == GREEN:
            marker = ' marker-end="url(#arrow-green)"'
        dashed = f' stroke-dasharray="{dash}"' if dash else ""
        self.add(f'<path d="{d}" fill="none" stroke="{color}" stroke-width="{width}" '
                 f'stroke-linecap="round" stroke-linejoin="round"{dashed}{marker}/>')

    def card(self, x, y, w, h, title, detail, kind="neutral", title_size=18):
        styles = {
            "volcano": (ORANGE_LIGHT, ORANGE, ORANGE_DARK),
            "k8s": (BLUE_LIGHT, BLUE, BLUE_DARK),
            "neutral": (PALE, BORDER, INK),
            "success": (GREEN_LIGHT, GREEN, GREEN),
        }
        fill, stroke, title_color = styles[kind]
        self.rect(x, y, w, h, fill, stroke)
        self.text(x + 18, y + 31, title, title_size, title_color, 700)
        self.lines(x + 18, y + 57, detail if isinstance(detail, list) else [detail], 14, 21, MUTED)

    def pill(self, x, y, w, label, kind="volcano"):
        fill, text_color = (ORANGE_LIGHT, ORANGE_DARK) if kind == "volcano" else (BLUE_LIGHT, BLUE_DARK)
        self.rect(x, y, w, 29, fill, fill, 14, 0)
        self.text(x + w / 2, y + 20, label, 13, text_color, 700, "middle")

    def save(self, name, footer_left="设计目标 · 当前多级能力尚未实现", footer_right="volcano.sh / workloadTopology"):
        self.rect(54, self.height - 43, self.width - 108, 27, "#FFFFFF", "#FFFFFF", 0, 0)
        self.text(54, self.height - 24, footer_left, 12, MUTED)
        self.text(self.width - 54, self.height - 24, footer_right, 12, MUTED, 400, "end")
        self.add("</svg>")
        (OUT / name).write_text("\n".join(self.parts) + "\n", encoding="utf-8")


def overview():
    f = Figure(1440, 680, "多级任务拓扑的技术边界", "VCJob 声明逻辑结构；控制器生成 PodGroup 与 Pod；调度器在 HyperNode 树上放置", 1)
    f.pill(55, 120, 248, "用户工作负载 · VCJob")
    f.pill(410, 120, 263, "Volcano 控制面")
    f.pill(780, 120, 278, "Volcano Scheduler")
    f.pill(1155, 120, 223, "Kubernetes 集群", "k8s")
    f.card(55, 180, 248, 170, "workloadTopology[]", ["members · replicas", "gang · networkTopology", "tasks[] Pod 模板"], "volcano")
    f.card(410, 180, 263, 170, "Job Controller", ["编译成员树与目标数量", "生成稳定实例标签", "创建 PodGroup + Pod"], "volcano")
    f.card(780, 180, 278, 170, "统一 GroupTree", ["旧输入 / 新输入归一化", "逐层 Gang 与网络域检查", "递归试放和回滚"], "volcano")
    f.card(1155, 180, 223, 170, "HyperNode + Node", ["物理网络域树", "资源与 Pod Predicate", "最终 Pod 绑定"], "k8s")
    for x1, x2 in [(303, 410), (673, 780), (1058, 1155)]:
        f.path(f"M{x1} 265 H{x2 - 12}", ORANGE if x1 < 780 else BLUE, 2.5, True)
    f.rect(65, 410, 1300, 170, "#FFFFFF", BORDER)
    f.text(90, 447, "对象职责", 20, INK, 700)
    f.card(90, 465, 290, 88, "VCJob", ["目标副本数与用户语义"], "volcano", 16)
    f.card(405, 465, 290, 88, "PodGroup", ["最低 Gang / 拓扑约束"], "volcano", 16)
    f.card(720, 465, 290, 88, "Pod 标签", ["实例路径与直属成员"], "neutral", 16)
    f.card(1035, 465, 305, 88, "HyperNode", ["真实物理域与节点资源"], "k8s", 16)
    f.save("01-overview.svg")


def logical_tree():
    f = Figure(1440, 750, "万卡训练：逻辑树与副本算式", "三层逻辑单元由平铺的 workloadTopology[] + members 引用组成；四层只增加 TP 定义", 2)
    f.card(55, 135, 275, 95, "training · 根", ["10,240 GPU · 1,280 Pod"], "volcano")
    f.card(150, 275, 275, 95, "FSDP · 10 实例", ["每实例 1,024 GPU · 128 Pod"], "volcano")
    f.card(245, 415, 275, 95, "EP · 每 FSDP 16 实例", ["每实例 64 GPU · 8 Pod"], "volcano")
    f.card(340, 555, 275, 95, "worker · 每 EP 8 Pod", ["每 Pod 请求 8 GPU"], "k8s")
    for x1, y1, x2, y2, label in [(190, 230, 287, 275, "× 10"), (288, 370, 382, 415, "× 16"), (382, 510, 478, 555, "× 8")]:
        f.path(f"M{x1} {y1} L{x2} {y2 - 8}", ORANGE, 2.5, True)
        f.text(x1 + 82, y1 + 12, label, 15, ORANGE_DARK, 700)
    f.rect(685, 135, 690, 255, BLUE_LIGHT, BLUE)
    f.text(715, 178, "数量核算", 21, BLUE_DARK, 700)
    f.lines(715, 219, ["FSDP 实例：10", "EP 实例：10 × 16 = 160", "worker Pod：10 × 16 × 8 = 1,280", "GPU：1,280 × 8 = 10,240"], 19, 40, INK)
    f.rect(685, 420, 690, 230, ORANGE_LIGHT, ORANGE)
    f.text(715, 462, "扩展为四层：在 EP 下插入 TP", 21, ORANGE_DARK, 700)
    f.lines(715, 506, ["EP → TP：replicas = 4", "TP → worker：replicas = 2", "TP 实例：10 × 16 × 4 = 640", "worker Pod 仍为 10 × 16 × 4 × 2 = 1,280"], 17, 34)
    f.save("02-logical-tree.svg")


def mapping():
    f = Figure(1440, 820, "VCJob → PodGroup：同一棵树的两种视图", "用户 API 记录目标数量；调度 API 记录最低可行门槛；Pod 标签连接策略定义与实际实例", 3)
    f.pill(55, 126, 360, "VCJob · 用户语义")
    f.pill(545, 126, 355, "PodGroup · 调度约束")
    f.pill(1030, 126, 355, "Pod · 实例身份", "k8s")
    rows = [
        (175, "training", "gang = 1280 Pod", "PodGroup 根", "minMember = 1280", "所有训练 Pod", "同一 PodGroup"),
        (300, "fsdp", "replicas = 10 · min = 10", "u.fsdp", "size = 128 · minGroups = 10", "fsdp-id", "10 个标签值"),
        (425, "ep", "每 FSDP 16 · min = 16", "u.ep · parent=u.fsdp", "size = 8 · minGroups = 16", "fsdp-id + ep-id", "160 条实例路径"),
        (550, "worker", "每 EP 8 · min = 8", "t.worker · parent=u.ep", "size = 8 · minGroups = 1", "task-spec=worker", "1,280 个 Pod"),
    ]
    for y, left_title, left_sub, middle_title, middle_sub, right_title, right_sub in rows:
        f.card(55, y, 360, 92, left_title, [left_sub], "volcano", 17)
        f.card(545, y, 355, 92, middle_title, [middle_sub], "volcano", 17)
        f.card(1030, y, 355, 92, right_title, [right_sub], "k8s", 17)
        f.path(f"M415 {y + 46} H531", ORANGE, 2.2, True)
        f.path(f"M900 {y + 46} H1016", BLUE, 2.2, True)
    f.rect(55, 685, 1330, 78, PALE, BORDER)
    f.text(76, 716, "策略条目：1 个 FSDP 定义 + 1 个 EP 定义 + 1 个 Task 叶定义", 16, INK, 700)
    f.text(76, 744, "实际实例：10 FSDP + 160 EP + 160 Task 叶；不会生成 330 条 PodGroup CRD 策略", 15, MUTED)
    f.save("03-api-mapping.svg")


def physical_tree():
    f = Figure(1440, 760, "逻辑单元映射到 HyperNode 物理树", "节点 → 机框 → 超节点 → 参数面；图按大域到叶节点展开，兄弟实例默认可共享域", 4)
    f.rect(55, 135, 1330, 555, BLUE_LIGHT, BLUE, 18, 2)
    f.text(80, 172, "参数面 · 训练根候选物理域", 21, BLUE_DARK, 700)
    for x, fsdp in [(90, "fsdp(03)"), (760, "fsdp(04)")]:
        f.rect(x, 210, 580, 380, "#FFFFFF", BLUE, 16, 2)
        f.text(x + 24, 248, fsdp + " · 选择超节点", 19, BLUE_DARK, 700)
        for dx, ep in [(25, "ep(07)"), (300, "ep(08)")]:
            f.rect(x + dx, 295, 250, 205, ORANGE_LIGHT, ORANGE, 14, 2)
            f.text(x + dx + 20, 332, ep + " · 机框", 17, ORANGE_DARK, 700)
            for col in range(4):
                px = x + dx + 21 + col * 53
                f.rect(px, 365, 43, 38, "#FFFFFF", ORANGE, 7, 1.5)
                f.text(px + 21, 390, "节点", 9, ORANGE_DARK, 700, "middle")
                f.rect(px, 416, 43, 38, "#FFFFFF", ORANGE, 7, 1.5)
                f.text(px + 21, 441, "节点", 9, ORANGE_DARK, 700, "middle")
            f.text(x + dx + 22, 482, "8 节点 × 8 GPU = 64 GPU", 13, MUTED)
        f.text(x + 24, 548, "示意两组 EP；实际每 FSDP 有 16 个 EP", 14, MUTED)
    f.rect(90, 617, 1250, 46, "#FFFFFF", BORDER)
    f.text(112, 647, "注：图中两个 FSDP 域分开仅为示意；API 未声明兄弟组反亲和，也不保证它们落在不同域。", 15, INK)
    f.save("04-hypernode-placement.svg")


def mixed_roles():
    f = Figure(1440, 760, "同一个 EP 内的多 Task 局部门槛", "构造示例：每 EP 8 worker + 1 helper；不同 Pod 模板共享同一 EP 路径与网络约束", 5)
    f.card(55, 145, 380, 115, "VCJob：ep.members", ["worker × 8 · minAvailable 8", "helper × 1 · minAvailable 1"], "volcano")
    f.card(530, 145, 380, 115, "PodGroup：u.ep", ["subGroupSize = 9", "parent = u.fsdp"], "volcano")
    f.card(1005, 145, 380, 115, "共同路径", ["fsdp-id = 03", "ep-id = 07"], "k8s")
    f.path("M435 203 H515", ORANGE, 2.4, True)
    f.path("M910 203 H990", BLUE, 2.4, True)
    f.rect(55, 315, 1330, 320, PALE, BORDER)
    f.text(85, 355, "一个 EP 实例：fsdp(03) / ep(07)", 21, INK, 700)
    for i in range(8):
        x = 85 + i * 145
        f.card(x, 405, 126, 106, f"worker {i + 1}", ["8 GPU", "t.worker"], "k8s", 15)
    f.card(85, 535, 126, 70, "helper 1", ["t.helper"], "volcano", 15)
    f.lines(290, 563, ["t.worker：subGroupSize=8 · minSubGroups=1", "t.helper：subGroupSize=1 · minSubGroups=1", "u.ep：9 个后代 Pod，统一受机框硬约束"], 16, 29)
    f.save("05-mixed-tasks.svg")


def scheduling():
    f = Figure(1440, 830, "统一组树调度：递归选域与事务回滚", "旧 PodGroup 与带 parent 的新 PodGroup 只在归组时区别处理；后续使用同一 PlaceTree 内核", 6)
    f.card(55, 145, 310, 82, "旧输入", ["首匹配 · 单层策略"], "neutral", 17)
    f.card(55, 250, 310, 82, "新输入", ["parent 链 · 完整键前缀"], "volcano", 17)
    f.card(455, 190, 340, 105, "Normalize → GroupTree", ["根 / 子实例 / 直属 Pod", "祖先路径与局部门槛"], "volcano", 17)
    f.path("M365 186 H430 V233 H440", LINE, 2, True)
    f.path("M365 291 H430 V253 H440", ORANGE, 2, True)
    f.card(895, 190, 425, 105, "PlaceTree(root, HyperNode)", ["统一候选域索引与搜索预算", "savepoint 记录本轮试放状态"], "k8s", 17)
    f.path("M795 243 H880", BLUE, 2.4, True)
    f.card(115, 405, 300, 120, "① 父域筛选", ["容量下界", "已运行 Pod 锁定范围"], "k8s")
    f.card(565, 405, 300, 120, "② 递归放置子实例", ["FSDP → EP → Task 叶", "匹配真实 HyperNode 子域"], "volcano")
    f.card(1015, 405, 300, 120, "③ Gang 与 Pod 检查", ["minMember / minSubGroups", "Predicate · 硬过滤 · 软评分"], "volcano")
    f.path("M1100 295 V363 H265 V390", BLUE, 2.2, True)
    f.path("M415 465 H550", ORANGE, 2.2, True)
    f.path("M865 465 H1000", ORANGE, 2.2, True)
    f.rect(400, 625, 640, 78, GREEN_LIGHT, GREEN)
    f.text(428, 657, "全部满足 → Commit", 19, GREEN, 700)
    f.text(428, 682, "任一步失败 → Rollback 到 savepoint，尝试下一候选域", 15, INK)
    f.path("M1165 525 V665 H1055", GREEN, 2.2, True)
    f.save("06-scheduler-flow.svg")


def compatibility():
    f = Figure(1440, 660, "平滑演进：两种输入，一套放置算法", "旧 partitionPolicy 不改写；新 workloadTopology 生成 parent 策略；归一化后只有一个调度内核", 7)
    f.card(55, 155, 350, 180, "旧 VCJob / PodGroup", ["tasks[].partitionPolicy", "无 parent · minTaskMember", "保留旧 Pod 名与 partition-id"], "neutral")
    f.card(55, 370, 350, 180, "新 VCJob", ["workloadTopology[]", "members + gang + networkTopology", "生成实例路径标签与 parent"], "volcano")
    f.card(535, 160, 335, 170, "旧输入适配", ["首匹配归组", "旧 minSubGroups 全局含义", "构建一层 GroupTree"], "neutral")
    f.card(535, 375, 335, 170, "新输入编译", ["验证唯一根与引用", "按 parent 和标签归组", "构建多层 GroupTree"], "volcano")
    f.card(1010, 270, 360, 175, "统一 PlaceTree", ["逐层 Gang / 网络约束", "候选域与 Pod 试放", "回滚、抢占、状态重建"], "k8s")
    f.path("M405 245 H520", LINE, 2.3, True)
    f.path("M405 460 H520", ORANGE, 2.3, True)
    f.path("M870 245 H945 V348 H995", LINE, 2.3, True)
    f.path("M870 460 H945 V369 H995", ORANGE, 2.3, True)
    f.save("07-compatibility.svg")


def partial_gang():
    f = Figure(1440, 720, "部分 Gang：目标规模与启动门槛分离", "10 个目标 FSDP，每个 128 Pod；示意本轮选中的 8 个，任意 8 个完整实例均可", 8)
    f.pill(55, 130, 310, "目标：10 × 128 = 1,280 Pod")
    f.pill(390, 130, 320, "门槛：8 × 128 = 1,024 Pod", "k8s")
    for i in range(10):
        x = 55 + (i % 5) * 275
        y = 205 + (i // 5) * 150
        selected = i < 8
        f.card(x, y, 250, 105, f"FSDP {i:02d}", ["16 个完整 EP", "128 worker Pod"], "volcano" if selected else "neutral", 17)
        f.pill(x + 151, y + 70, 75, "已选" if selected else "待补", "volcano" if selected else "k8s")
    f.rect(55, 540, 1330, 102, BLUE_LIGHT, BLUE)
    f.text(80, 576, "PodGroup.minMember = 1024  且  u.fsdp.minSubGroups = 8", 19, BLUE_DARK, 700)
    f.text(80, 611, "两项约束必须同时满足；9 个只有 120 Pod 的 FSDP 即使总数超过 1,024，也不能算 8 个完整实例。", 16, INK)
    f.save("08-partial-gang.svg")


if __name__ == "__main__":
    overview()
    logical_tree()
    mapping()
    physical_tree()
    mixed_roles()
    scheduling()
    compatibility()
    partial_gang()
