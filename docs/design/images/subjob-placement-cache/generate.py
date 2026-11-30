#!/usr/bin/env python3
"""Generate five technical 16:9 SVGs for the SubJob placement-cache talk."""

from pathlib import Path
from xml.sax.saxutils import escape

OUT = Path(__file__).resolve().parent
FONT = "Arial, PingFang SC, Noto Sans CJK SC, Helvetica Neue, sans-serif"
MONO = "Menlo, Consolas, SFMono-Regular, monospace"
INK = "#1F2933"
MUTED = "#53616B"
RULE = "#C5CDD2"
SOFT = "#F5F7F8"
BLUE = "#245F86"
BLUE_BG = "#F0F5F8"
ORANGE = "#E95420"
ORANGE_BG = "#FFF3ED"
GREEN = "#226D4D"
GREEN_BG = "#F0F7F3"
RED = "#A64338"
RED_BG = "#FCF2F0"


class Slide:
    def __init__(self, title, subtitle, desc, number):
        self.parts = [
            '<svg xmlns="http://www.w3.org/2000/svg" width="1920" height="1080" '
            f'viewBox="0 0 1920 1080" role="img" aria-label="{escape(title)}">',
            f'<title>{escape(title)}</title><desc>{escape(desc)}</desc>',
            '<defs><marker id="arr" markerWidth="9" markerHeight="9" refX="8" '
            'refY="4.5" orient="auto" markerUnits="strokeWidth">'
            f'<path d="M0 0 L9 4.5 L0 9" fill="none" stroke="{MUTED}" '
            'stroke-width="1.4"/></marker></defs>',
            '<rect width="1920" height="1080" fill="#FFFFFF"/>',
        ]
        self.rect(68, 48, 7, 68, ORANGE)
        self.text(98, 91, title, 43, 700)
        self.text(98, 134, subtitle, 21, 400, MUTED)
        self.line(68, 158, 1852, 158, RULE, 1.5)
        self.line(68, 1016, 1852, 1016, RULE, 1.5)
        self.text(68, 1048, "Volcano v1.16.0  /  SubJob Placement Cache  /  Phase 1 设计", 17, 400, MUTED)
        self.text(1852, 1048, f"{number:02d} / 05", 18, 400, MUTED, "end")

    def raw(self, value):
        self.parts.append(value)

    def rect(self, x, y, w, h, fill="white", stroke=None, sw=1.4, rx=0):
        border = f' stroke="{stroke}" stroke-width="{sw}"' if stroke else ""
        self.raw(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" '
                 f'rx="{rx}" fill="{fill}"{border}/>')

    def text(self, x, y, value, size=23, weight=400, color=INK,
             anchor="start", mono=False):
        font = MONO if mono else FONT
        self.raw(f'<text x="{x}" y="{y}" fill="{color}" text-anchor="{anchor}" '
                 f'font-family="{font}" font-size="{size}" font-weight="{weight}">'
                 f'{escape(str(value))}</text>')

    def line(self, x1, y1, x2, y2, color=RULE, sw=1.8, arrow=False, dash=None):
        ending = ' marker-end="url(#arr)"' if arrow else ""
        dotted = f' stroke-dasharray="{dash}"' if dash else ""
        self.raw(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" '
                 f'stroke="{color}" stroke-width="{sw}"{ending}{dotted}/>')

    def path(self, d, color=RULE, sw=1.8, arrow=False, dash=None):
        ending = ' marker-end="url(#arr)"' if arrow else ""
        dotted = f' stroke-dasharray="{dash}"' if dash else ""
        self.raw(f'<path d="{d}" fill="none" stroke="{color}" '
                 f'stroke-width="{sw}"{ending}{dotted}/>')

    def section(self, x, y, value, color=ORANGE):
        self.rect(x, y - 23, 5, 30, color)
        self.text(x + 17, y, value, 24, 700)

    def box(self, x, y, w, h, title, detail=None, border=RULE, fill="white",
            title_color=INK, title_size=25, detail_size=20):
        self.rect(x, y, w, h, fill, border)
        self.text(x + 18, y + 40, title, title_size, 700, title_color)
        if detail:
            self.text(x + 18, y + 76, detail, detail_size, 400, MUTED)

    def save(self, name):
        self.raw("</svg>")
        (OUT / name).write_text("\n".join(self.parts) + "\n", encoding="utf-8")


def workload_and_gradients():
    s = Slide(
        "场景：1250 个训练组共享搜索范围，但不共享最终落点",
        "一个 VCJob / PodGroup；每组 4 Pod × 8 NPU；Hard tier=2 是上限，不是固定落在二层",
        "展示逻辑训练组、6000 节点 HyperNode 层级，以及 Volcano 的一层优先梯度。",
        1,
    )
    s.section(82, 217, "业务对象")
    s.section(685, 217, "物理 HyperNode 树", BLUE)
    s.box(82, 246, 502, 112, "VCJob / PodGroup", "Job: Hard tier ≤ 3；合计 5000 Pod", ORANGE, ORANGE_BG, ORANGE, 27)
    s.line(333, 359, 333, 402, MUTED, 2, True)
    for y, label in [(420, "SubJob[0]"), (530, "SubJob[1]"), (640, "SubJob[1249]")]:
        s.box(82, y, 502, 88, label, "4 Pod × 8 NPU；Hard tier ≤ 2", RULE, "white", INK, 24, 19)
    s.line(333, 509, 333, 528, MUTED, 1.5, dash="4 4")
    s.line(333, 619, 333, 638, MUTED, 1.5, dash="4 4")
    s.rect(82, 766, 502, 113, SOFT)
    s.text(103, 805, "可复用输入", 23, 700, ORANGE)
    s.text(103, 840, "同一模板、拓扑策略与插件可观察字段", 19)

    s.box(685, 246, 1151, 100, "L3 × 1  /  Job 级候选根域", "所有 L2 都在这一范围内；不是 SubJob 的最终落点", BLUE, BLUE_BG, BLUE, 27)
    s.path("M1260 347 V383 H850 V411", MUTED, 1.8, True)
    s.path("M1260 383 V411", MUTED, 1.8, True)
    s.path("M1260 383 H1670 V411", MUTED, 1.8, True)
    for x, label, detail in [(685, "L2[0]", "8 个 L1 / 64 Node"),
                             (1095, "L2[1]", "8 个 L1 / 64 Node"),
                             (1505, "L2[93]", "6 个 L1 / 48 Node")]:
        s.box(x, 421, 330, 112, label, detail, BLUE, "white", BLUE, 25)
    s.text(1055, 489, "···", 27, 700, MUTED, "middle")
    s.text(1465, 489, "···", 27, 700, MUTED, "middle")
    s.path("M850 534 V566", MUTED, 1.8, True)
    s.path("M1260 534 V566", MUTED, 1.8, True)
    s.path("M1670 534 V566", MUTED, 1.8, True)
    for x, label in [(685, "L1[0]  ·  8 Node"), (1095, "L1[8]  ·  8 Node"), (1505, "L1[749]  ·  8 Node")]:
        s.box(x, 576, 330, 86, label, None, RULE, SOFT, INK, 23)
    s.text(685, 713, "全局共 750 个 L1 / 6000 Node；每组只需 4 个整卡节点，初始时一个 L1 即可容纳。", 21, 700)
    s.line(685, 740, 1836, 740, RULE, 1.4)
    s.text(685, 786, "G1  tier 1", 25, 700, GREEN)
    s.text(888, 786, "最多 750 个一层候选域；在首个有解梯度内评分选优", 22)
    s.line(739, 801, 739, 831, MUTED, 1.8, True)
    s.text(685, 872, "G2  tier 2", 25, 700, MUTED)
    s.text(888, 872, "只有 G1 无解时才访问二层梯度（94 个域）", 22, 400, MUTED)
    s.rect(82, 926, 1754, 64, ORANGE_BG)
    s.text(105, 969, "本优化复用根域内的候选域判断；并不把 1250 个 SubJob 固定到同一个 L1 或 L2。", 24, 700, ORANGE)
    s.save("01-training-scenario.svg")


def original_hot_path():
    s = Slide(
        "瓶颈：全域计算放在每个 SubJob 的内层循环",
        "从 allocateForJob 到 allocateForSubJob 的实际调用关系；标色部分在下一组重新执行",
        "展示 Volcano v1.16.0 逐组计算梯度、资源过滤、域内试放和评分的嵌套循环。",
        2,
    )
    s.section(83, 218, "v1.16.0 的控制路径")
    s.rect(83, 248, 1102, 638, "white", RULE)
    code = [
        (288, "allocateForJob(job, root = L3)", INK, 0),
        (343, "for candidateRoot in jobGradients:", BLUE, 1),
        (398, "for subJob in jobWorksheet:                 # S = 1250", ORANGE, 2),
        (453, "gradients = HyperNodeGradientForSubJobFn(...)  # G1 → G2", INK, 3),
        (508, "gradients = FilterGradientsByMinResource(...) ", INK, 3),
        (563, "for gradient in gradients:", INK, 3),
        (618, "for hyperNode in gradient:             # D_g 个域", RED, 4),
        (673, "stmt = allocateResourcesForTasks(4 pods, hyperNode)", RED, 5),
        (728, "SaveOperations(stmt); stmt.Discard()", RED, 5),
        (783, "best = PrioritizeHyperNodes(successfulDomains)", INK, 4),
        (838, "RecoverOperations(best)", GREEN, 4),
    ]
    s.rect(106, 372, 1055, 486, ORANGE_BG)
    s.rect(106, 588, 1055, 164, RED_BG)
    s.rect(107, 372, 7, 486, ORANGE)
    s.rect(114, 588, 7, 164, RED)
    for y, value, color, indent in code:
        s.text(135 + indent * 26, y, value, 21, 400, color, mono=True)
    s.text(94, 923, "注意：先试放每个候选域，再对试放成功域评分；不是只执行一次 Filter/Score。", 21, 400, MUTED)

    s.section(1245, 218, "成本放大点", RED)
    s.rect(1245, 248, 591, 192, RED_BG, RED)
    s.text(1271, 296, "S × D_g 次域级工作", 28, 700, RED)
    s.text(1271, 337, "S：同构 SubJob 数；D_g：当前梯度候选域数", 20)
    s.text(1271, 379, "本场景初始 G1 可有大量可行 L1 域", 21)
    s.rect(1245, 464, 591, 167, SOFT, RULE)
    s.text(1271, 509, "每个域的热路径", 25, 700)
    s.text(1271, 551, "4 Pod 的 Predicate / NodeOrder / Reserve", 20)
    s.text(1271, 590, "Allocate → Discard 触发 NTA 状态更新", 20)
    s.rect(1245, 655, 591, 231, BLUE_BG, BLUE)
    s.text(1271, 704, "量级示意，不是耗时预测", 24, 700, BLUE)
    s.text(1271, 749, "若每组均访问 750 个域：", 21)
    s.text(1271, 798, "1250 × 750 ≈ 94 万次", 31, 700, BLUE)
    s.text(1271, 842, "实际候选域数与试放次数必须埋点", 20, 400, MUTED)
    s.rect(83, 952, 1753, 42, SOFT)
    s.text(103, 981, "性能优化对象：重复的梯度 / 资源扫描 / 非胜出域试放 / 评分，以及试放回调的全域查找。", 19, 700)
    s.save("02-before-after.svg")


def architecture():
    s = Slide(
        "架构：按同构类保存候选域索引，按资源变化增量维护",
        "作用域限定为一个 Job × 候选根域 × Session；缓存不是可重放的 Pod→Node 放置结果",
        "subJobPlacementCache 保存同构类、梯度、域记录和分数桶；资源变化通过节点到全部所属域反向索引传播。",
        3,
    )
    s.section(80, 218, "所有权与准入")
    s.section(660, 218, "缓存内部结构", GREEN)
    s.section(1355, 218, "真实执行", BLUE)
    s.rect(80, 246, 510, 578, "white", RULE)
    s.text(105, 291, "allocateForJob", 28, 700, ORANGE)
    s.text(105, 333, "当前候选根域：L3", 22)
    s.line(105, 357, 565, 357, RULE, 1.3)
    s.text(105, 404, "subJobPlacementKey", 27, 700)
    s.text(105, 445, "K / M / 拓扑策略", 21, 400, MUTED, mono=True)
    s.text(105, 480, "拓扑策略、Pod 约束与资源模板", 20)
    s.text(105, 515, "TaskOrder 输入；插件按 Session 准入", 20)
    s.line(105, 545, 565, 545, RULE, 1.3)
    s.text(105, 591, "本组先检查", 25, 700)
    s.text(105, 632, "Queue / Gang / JobReady", 21)
    s.text(105, 668, "nomination 由当前组优先处理", 21)
    s.text(105, 704, "插件契约不满足 → 原路径", 21, 400, RED)
    s.rect(105, 749, 458, 54, ORANGE_BG)
    s.text(123, 785, "根域间隔离；Session 结束即丢弃", 19, 700, ORANGE)

    s.rect(660, 246, 625, 578, GREEN_BG, GREEN)
    s.box(681, 267, 583, 80, "subJobPlacementCache", "classes[key]；hyperNodeVersions[HN]", GREEN, "white", GREEN, 25, 19)
    s.line(973, 349, 973, 374, MUTED, 1.8, True)
    s.box(681, 384, 583, 80, "subJobPlacementClassCache", "原顺序 gradients[]；只建已访问梯度", GREEN, "white", GREEN, 25, 19)
    s.line(973, 466, 973, 491, MUTED, 1.8, True)
    s.box(681, 501, 583, 80, "subJobGradientCache", "hyperNodeNames[] + hyperNodeScoreBuckets", GREEN, "white", GREEN, 25, 19)
    s.line(973, 583, 973, 608, MUTED, 1.8, True)
    s.rect(681, 618, 583, 174, "white", GREEN)
    s.text(701, 661, "hyperNodePlacementCacheEntry[HN]", 25, 700, GREEN)
    s.text(701, 703, "resourceFit / status / baseScore", 19, 400, INK, mono=True)
    s.text(701, 741, "version：过滤 / 状态 / 分数同一快照", 19, 400, INK, mono=True)
    s.text(701, 773, "版本不一致：先重算，再读取", 18, 700, MUTED)

    s.rect(1355, 246, 480, 578, "white", RULE)
    s.text(1380, 291, "allocateForSubJob", 28, 700, BLUE)
    s.text(1380, 335, "只验证高分 Unknown 域", 21)
    s.text(1380, 373, "胜出域对当前 Pod 真试放", 21)
    s.line(1380, 405, 1810, 405, RULE, 1.3)
    s.text(1380, 453, "Statement", 26, 700)
    s.text(1380, 492, "Save / Discard / Recover", 20, 400, MUTED)
    s.text(1380, 529, "外层 JobReady 后 Commit", 20, 400, MUTED)
    s.line(1380, 560, 1810, 560, RULE, 1.3)
    s.text(1380, 610, "历史候选真试放失败", 22, 700, RED)
    s.text(1380, 648, "→ 当前根域禁用缓存并回退", 21, 400, RED)
    s.text(1380, 710, "不复用 Pod→Node 绑定", 20)
    s.text(1380, 747, "不复用设备 Reserve 结果", 20)
    s.text(1380, 784, "NTA BaseScore 按域精确更新", 20)
    s.line(591, 535, 647, 535, MUTED, 2, True)
    s.line(1286, 535, 1342, 535, MUTED, 2, True)

    s.section(80, 870, "状态失效路径", GREEN)
    s.rect(80, 895, 1755, 96, SOFT)
    for x, label in [(103, "RecoverOperations"), (480, "changed nodes"),
                     (836, "node → 全部所属 HN"), (1287, "dirty / version++"),
                     (1614, "下组重算")]:
        s.text(x, 950, label, 20, 700, INK, mono=True)
    for x1, x2 in [(314, 460), (673, 815), (1134, 1267), (1510, 1595)]:
        s.line(x1, 944, x2, 944, MUTED, 1.7, True)
    s.save("03-scheduler-architecture.svg")


def exact_search():
    s = Slide(
        "命中路径：乐观复用历史成功，胜出域必须真试放",
        "保留梯度顺序与最高分选择；历史成功只是候选，不能替代本组最终试放",
        "展示 ReusableFit、Unknown、ReusableNoFit 的不同可信边界及失败回退。",
        4,
    )
    s.section(80, 218, "控制条件")
    s.rect(80, 246, 490, 574, "white", RULE)
    items = [
        (291, "1", "同构类键相同", "Pod 约束、插件输入可复用"),
        (399, "2", "刷新 dirty 域", "Status/Score 版本与域版本相等"),
        (507, "3", "按原顺序访问梯度", "G1 无解才看 G2"),
        (615, "4", "按分数降序访问桶", "历史成功域可跳过非胜出试放"),
        (723, "5", "当前 Pod 真试放", "胜出域仍走 Statement"),
    ]
    for y, n, title, detail in items:
        s.rect(103, y - 31, 42, 42, BLUE_BG, BLUE)
        s.text(124, y - 3, n, 20, 700, BLUE, "middle")
        s.text(166, y - 6, title, 23, 700)
        s.text(166, y + 24, detail, 18, 400, MUTED)

    s.section(628, 218, "示例：已进入首个有解梯度 G1", GREEN)
    s.rect(628, 246, 1207, 574, "white", RULE)
    s.rect(655, 276, 1153, 58, SOFT)
    s.text(679, 313, "score", 20, 700, MUTED, mono=True)
    s.text(820, 313, "当前域状态", 20, 700, MUTED)
    s.text(1395, 313, "本组需要做什么", 20, 700, MUTED)
    rows = [
        (334, "98", "HN-A  ReusableFit", "历史成功候选；若选中仍真试放", GREEN, GREEN_BG),
        (426, "98", "HN-B  Unknown", "当前 Pod 完整试放，纳入同分集合", ORANGE, ORANGE_BG),
        (518, "97", "HN-C  ReusableFit", "若 98 分有解，本桶不访问", MUTED, SOFT),
        (610, "96", "HN-D  ReusableNoFit", "严格证明不可行，才可排除", MUTED, SOFT),
    ]
    for y, score, domain, action, color, fill in rows:
        s.rect(655, y, 1153, 80, fill, RULE, 1)
        s.text(679, y + 51, score, 28, 700, color, mono=True)
        s.text(820, y + 49, domain, 23, 700, color)
        s.text(1395, y + 49, action, 19)
    s.line(779, 276, 779, 690, RULE, 1.2)
    s.line(1368, 276, 1368, 690, RULE, 1.2)
    s.text(657, 746, "HN-B 成功后与 HN-A 同分抽签；选中 HN-A 时仍须对本组真试放。", 22, 700)
    s.text(657, 786, "若 98 分无成功域，才访问 97 分桶；分数不量化，也不设置只看前 N 域的预算。", 20, 400, MUTED)

    s.rect(80, 856, 1755, 135, GREEN_BG, GREEN)
    s.text(104, 901, "正确性边界与回退", 25, 700, GREEN)
    s.text(104, 941, "首个有解梯度  →  最高分候选域  →  当前 Pod 真试放；失败后当前 Job / 根域缓存失效。", 23, 700)
    s.text(104, 974, "本组重走原 allocateForSubJob；其他根域缓存可用；同分随机分布可能与原路径不同。", 19, 400, MUTED)
    s.save("04-correctness-and-invalidation.svg")


def value_and_validation():
    s = Slide(
        "性能价值取决于增量规模；60 秒目标需要实测",
        "第一阶段不限制候选数量，也不牺牲最高分选择；收益来自避免未变化域的重复计算",
        "给出原路径和缓存路径的工作量模型、命中条件、观测指标及商用配置验收边界。",
        5,
    )
    s.section(82, 219, "工作量模型")
    s.rect(82, 250, 1754, 260, "white", RULE)
    s.rect(103, 276, 801, 103, RED_BG)
    s.text(128, 319, "原路径", 23, 700, RED)
    s.text(128, 359, "S × [梯度(H) + 过滤(H) + 试放(D,K) + 评分(F)]", 21, 400, INK, mono=True)
    s.rect(927, 276, 887, 103, GREEN_BG)
    s.text(952, 319, "缓存路径", 23, 700, GREEN)
    s.text(952, 359, "建索引(H,D) + Σ [刷新(A) + 验证(U,K) + 胜出试放(K)]", 20, 400, INK, mono=True)
    s.text(106, 423, "S：同构组数；H：根域内全部 HyperNode；D：当前梯度候选域；F：试放成功域。", 19)
    s.text(106, 454, "A：资源变化后需刷新的域；U：可能胜出的 Unknown 域；K：组内 Pod 数。", 19)
    s.text(106, 489, "预期有效条件：A ≪ D 且 U ≪ D；高碎片化或插件状态频繁变化时可退化为原路径。", 20, 700)

    s.section(82, 564, "机制边界", BLUE)
    s.rect(82, 592, 838, 252, "white", RULE)
    s.text(108, 639, "减少可安全复用的工作", 25, 700, BLUE)
    s.text(108, 685, "· 根域/Session/同构类内复用；域状态按版本刷新", 20)
    s.text(108, 726, "· nomination 仅当前组优先走指定位置", 20)
    s.text(108, 767, "· 胜出域仍调用当前 Pod 的插件与 Statement", 20)
    s.text(108, 808, "· 缺乏插件契约或状态恢复失败即回退", 20)

    s.section(974, 564, "验证指标", GREEN)
    s.rect(974, 592, 862, 252, "white", RULE)
    s.text(1000, 639, "A/B：相同负载与商用插件配置", 25, 700, GREEN)
    s.text(1000, 685, "域试放数 / 全域评分数 / dirty 域数 / 回退率", 20)
    s.text(1000, 726, "Session 内缓存命中组数 / CPU profile / 内存峰值", 20)
    s.text(1000, 767, "调度器内部阶段耗时与端到端绑定耗时", 20)
    s.text(1000, 808, "2100、6000 节点各重复多轮并对照原路径", 20)

    s.rect(82, 884, 1754, 108, ORANGE_BG, ORANGE)
    s.text(108, 930, "验收问题：6000 节点、5000 Pod，从 Pod 创建完成到全部绑定能否 < 60 秒？", 26, 700, ORANGE)
    s.text(108, 970, "本图是设计假设与验证计划；SubJob 缓存尚未实现，不能把成本模型或既有反向索引数据当成缓存实测收益。", 19)
    s.save("05-value-and-validation.svg")


if __name__ == "__main__":
    workload_and_gradients()
    original_hot_path()
    architecture()
    exact_search()
    value_and_validation()
