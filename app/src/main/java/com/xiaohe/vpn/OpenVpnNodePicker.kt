package com.xiaohe.vpn

import android.content.Context

/**
 * OpenVPN（VPN Gate）节点候选选择器。
 *
 * 从 WarpVpnService 抽出（Phase 3 重构）。
 *
 * 职责：给定 [AppSettings] + 节点列表，按「用户选了哪里就只在哪里」的规则
 * 排出候选顺序。排序层次：
 *
 *   家宽 → 未知 → 机房；真握手通（按耗时）→ 没测过 → 握手失败；
 *   实测吞吐档；UDP 优先；最后才用列表里那个 TCP 延迟兜底。
 *
 * 设计原则（与原版一致，不能改）：
 *  - 钉死节点 → 只返回该节点（+ 同国备选）；
 *  - 只钉了国家 → 只返回该国节点，绝不越境；
 *  - 都没钉（自动）→ 所有国家按同一套顺序排；
 *  - **不因为「机房/共享」排除任何节点**：能用都保留，标记只影响顺序与展示。
 */
object OpenVpnNodePicker {

    /** 一次连接最多交多少个候选给引擎（与 WarpVpnService.OPENVPN_CANDIDATE_CAP 同值）。 */
    const val CANDIDATE_CAP = 24

    /**
     * 0.2.239：UDP 候选很多时给 TCP 留的配额（连接困难审计建议）。
     *
     * udpFirst 之后直接 take(24) 会被 UDP 占满；UDP 被限速或拦截时本轮没有
     * TCP 候选可退。留 [TCP_QUOTA] 个名额给排好序的 TCP 节点。
     */
    private const val TCP_QUOTA = 4

    /** 按 TCP 配额截断到 cap：保留排好序的 UDP 优先，但给 TCP 留出名额。 */
    private fun withTcpQuota(ordered: List<VpnGateNode>, cap: Int = CANDIDATE_CAP): List<VpnGateNode> {
        if (ordered.size <= cap) return ordered
        val tcp = ordered.filter { it.proto.startsWith("tcp", ignoreCase = true) }
        if (tcp.isEmpty()) return ordered.take(cap)
        val quota = minOf(tcp.size, TCP_QUOTA)
        val udp = ordered.filter { !it.proto.startsWith("tcp", ignoreCase = true) }
        return udp.take(cap - quota) + tcp.take(quota)
    }

    /**
     * 按设置排出候选节点。
     *
     * @param ctx 用于读 [NodeProbeStore]（需要 SharedPreferences）
     * @param s 当前设置（openvpnNodeId / openvpnCountry / isSubscription）
     * @param nodes 引擎落盘的节点列表
     * @return 按尝试顺序排列的候选列表（空 = 无可用节点）
     */
    fun pick(
        ctx: Context,
        s: AppSettings,
        nodes: List<VpnGateNode>,
    ): List<VpnGateNode> {
        if (nodes.isEmpty()) return emptyList()
        val now = System.currentTimeMillis()
        // 「刚测出握手失败」的节点不进候选：它们的 TCP 端口是开的（所以列表里看着
        // 有延迟），但 OpenVPN 控制通道根本不应答 —— 用户点它等于白等二十秒。
        // 只跳过 10 分钟内的失败，见 NodeProbeStore.DEAD_SKIP_MS。
        //
        // 必须按**当前模式**读（见 NodeProbeStore.keyOf）：WARP 模式下的失败是
        // 「经 WARP 连不上」，不代表订阅模式经前置也连不上，反之亦然。
        val dead = NodeProbeStore.snapshot(ctx, s.isSubscription)
            .filterValues { !it.ok && now - it.at < NodeProbeStore.DEAD_SKIP_MS }
            .keys
        fun usable(n: VpnGateNode) = n.id !in dead

        // 块内顺序用 [vpnGateNodeOrder]（与设置页编号同一套，不能各写一套，
        // 否则用户看到的「JP家宽03」和实际连的节点会对不上）。
        fun sortedOf(pool: List<VpnGateNode>): List<VpnGateNode> = pool.sortedWith(vpnGateNodeOrder)

        // **udp 传输的节点排前面**（0.2.106）。
        //
        // openvpn 走 tcp 传输时是 TCP-over-TCP：应用 TCP 套在 openvpn 里，openvpn
        // 又套在一条 TCP 上（mihomo → SOCKS 桥 → WARP netstack → 节点）。两层 TCP
        // 各自重传、互相等待，真机同一批节点实测：
        //
        //	节点探测（我们的客户端 → WARP → 节点）  JP家宽02 ≈22.5 MB/s
        //	出口（mihomo → SOCKS 桥 → WARP → 节点）  ≈164–268 KB/s（全 tcp 中继）
        //
        // 以前只在「已经选出的 3 个候选」内部重排（引擎侧 udpFirstOrder），而
        // 24 个候选全是 tcp 时那次重排等于没做 —— 真机日志连续三次都是
        // 「3 个 tcp + 0 个 udp」。所以必须在**挑候选这一步**就把 udp 提上来。
        //
        // 只重排、不越界：池子仍然是「同一个国家 / 用户钉的节点」，只是把 udp
        // 的提到同组前面。
        fun udpFirst(pool: List<VpnGateNode>): List<VpnGateNode> {
            val (udp, tcp) = pool.partition { !it.proto.startsWith("tcp", ignoreCase = true) }
            if (udp.isEmpty() || tcp.isEmpty()) return pool
            EngineBridge.note(
                "[vpn] 中继排序：udp 传输优先（tcp 传输是 TCP-over-TCP，" +
                    "实测吞吐只有几十分之一）"
            )
            return udp + tcp
        }

        // 1) 钉死节点：用户点名了，就**只**试它。失败就报错 —— 绝不偷偷换国家。
        //    2026-11-01 用户指定美国却被连到韩国，就是这里原来会把「境外」补在后面。
        if (s.openvpnNodeId.isNotEmpty()) {
            val fixed = nodes.firstOrNull { it.id == s.openvpnNodeId }
            if (fixed == null) {
                EngineBridge.note(
                    "[vpn] 固定节点 ${s.openvpnNodeId} 已不在节点列表里（列表刷新过），请重新选择"
                )
                return emptyList()
            }
            if (!usable(fixed)) {
                EngineBridge.note(
                    "[vpn] 固定节点 ${s.openvpnNodeId} 刚测出「握手失败」，这次不试它" +
                        "（换一个节点，或在出口地区里重新测延迟）"
                )
                return emptyList()
            }
            // **同国家内补备选中继**（0.2.95）。
            //
            // 以前这里直接 `return listOf(fixed)`，于是引擎每次只拿到 1 个候选，
            // 真机日志里固定：
            //    订阅模式：OpenVPN 出口候选 1 个（首选 JP家宽01 + 0 个备选中继）
            // 而「换中继」是靠出口组里预渲染的备选实现的（见
            // engine/egress_native_openvpn_connect.go 的 nativeEgressAltCount），
            // 候选只有 1 个 = 换中继能力实际从未生效，中继一死只能整条重连。
            //
            // 补备选**只限同一个国家**（cc 相等）：用户点名的是「这个节点」，
            // 但同意备用只能落在同国 —— 理由和上面那条 2026-11-01 的教训一致，
            // 绝不能因为「本国的都挂了」就悄悄连到别的国家去。
            // 固定节点的优先级仍然最高：它永远排第一个，引擎先试它。
            val sameCountry = nodes
                .filter {
                    it.id != fixed.id &&
                        it.cc.equals(fixed.cc, ignoreCase = true) &&
                        usable(it)
                }
                .let(::sortedOf)
                .let(::udpFirst)
                .let { withTcpQuota(it, CANDIDATE_CAP - 1) }
            if (sameCountry.isNotEmpty()) {
                EngineBridge.note(
                    "[vpn] 固定节点 ${fixed.id}（${fixed.cc}）同国备选 ${sameCountry.size} 个：" +
                        sameCountry.joinToString("、") { it.id }
                )
            } else {
                EngineBridge.note(
                    "[vpn] 固定节点 ${fixed.id}（${fixed.cc}）同国没有其它可用节点：" +
                        "中继挂了只能整条重连（不会越境到别的国家）"
                )
            }
            return listOf(fixed) + sameCountry
        }

        // 2) 只钉了国家：同样只在该国里挑，越境一律不做。
        if (s.openvpnCountry.isNotEmpty()) {
            val all = nodes.filter { it.cc.equals(s.openvpnCountry, ignoreCase = true) }
            val inCountry = all.filter(::usable)
            if (inCountry.isEmpty()) {
                EngineBridge.note(
                    if (all.isEmpty()) {
                        "[vpn] 出口地区 ${s.openvpnCountry} 当前没有可用节点，请换地区或刷新列表"
                    } else {
                        "[vpn] 出口地区 ${s.openvpnCountry} 的 ${all.size} 个节点都刚测出「握手失败」，" +
                            "建议换地区，或在出口地区里重新测延迟"
                    }
                )
                return emptyList()
            }
            return withTcpQuota(udpFirst(sortedOf(inCountry)))
        }

        // 3) 完全自动：所有国家一起排。
        val usableAll = nodes.filter(::usable)
        if (usableAll.isEmpty()) {
            EngineBridge.note("[vpn] 所有节点都刚测出「握手失败」，建议刷新节点列表或重新测延迟")
            return emptyList()
        }
        return withTcpQuota(udpFirst(sortedOf(usableAll)))
    }

    /**
     * 节点在列表里的编号（JP家宽03）。
     *
     * 必须用 [vpnGateNodeOrder]（和设置页列表同一套排序）：编号是数出来的，
     * 两处排序只要有一点不同，用户看到的编号就不是他实际连的那个节点。
     */
    fun slotLabel(nodes: List<VpnGateNode>, node: VpnGateNode): String {
        val sameClass = nodes
            .filter { it.cc.equals(node.cc, ignoreCase = true) && it.cls == node.cls }
            .sortedWith(vpnGateNodeOrder)
        val idx = sameClass.indexOfFirst { it.id == node.id }
        val tag = when (node.cls) {
            "residential" -> "家宽"
            "datacenter" -> "机房"
            else -> "未知"
        }
        val num = if (idx >= 0) (idx + 1).toString().padStart(2, '0') else "??"
        return node.cc + tag + num
    }
}
