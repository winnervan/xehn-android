package com.xiaohe.vpn

import java.net.InetAddress

/**
 * IPv4 CIDR 纯工具函数：IP 字面量解析、补集路由、CIDR 拆分。
 *
 * 从 WarpVpnService 抽出。这些函数不依赖任何 Android 上下文，
 * 可以直接用 JUnit 测试（不需要 Robolectric）。
 *
 * 原来散落在 WarpVpnService 的 companion / 实例方法里，
 * 抽出来后 `complementV4` / `rangeToCidrs` 可以在单测里验证正确性。
 */
object CidrUtils {

    // ------------------------------------------------------------------
    // IP 字面量
    // ------------------------------------------------------------------

    /** 把 "1.2.3.4" 转成 Int（网络序）。非法格式返回 null。 */
    fun ipToInt(s: String): Int? {
        val parts = s.trim().split('.')
        if (parts.size != 4) return null
        var v = 0
        for (p in parts) {
            val n = p.toIntOrNull() ?: return null
            if (n !in 0..255) return null
            v = (v shl 8) or n
        }
        return v
    }

    /** Int（网络序）→ 4 字节数组。 */
    fun intToBytes(v: Int): ByteArray = byteArrayOf(
        ((v ushr 24) and 0xFF).toByte(),
        ((v ushr 16) and 0xFF).toByte(),
        ((v ushr 8) and 0xFF).toByte(),
        (v and 0xFF).toByte(),
    )

    /** Int（网络序）→ "1.2.3.4"。 */
    fun intToIp(v: Int): String =
        "${(v ushr 24) and 0xFF}.${(v ushr 16) and 0xFF}.${(v ushr 8) and 0xFF}.${v and 0xFF}"

    /** 只把 IP 字面量转成 InetAddress；主机名一律返回 null（避免触发真实 DNS 解析）。 */
    fun ipLiteral(s: String): InetAddress? {
        val v4 = Regex("^\\d{1,3}(\\.\\d{1,3}){3}$")
        if (!v4.matches(s) && !s.contains(':')) return null
        return runCatching { InetAddress.getByName(s) }.getOrNull()
    }

    /** 私有 / 保留地址：代表「解析器就在隧道另一头的那个内网里」。 */
    fun isPrivateIp(s: String): Boolean {
        val ip = ipLiteral(s) ?: return false
        if (ip.isSiteLocalAddress || ip.isLoopbackAddress || ip.isLinkLocalAddress) return true
        val b = ip.address
        // 100.64.0.0/10（运营商级 NAT，很多节点也用它）
        return b.size == 4 && (b[0].toInt() and 0xFF) == 100 && (b[1].toInt() and 0xC0) == 64
    }

    // ------------------------------------------------------------------
    // 规则解析
    // ------------------------------------------------------------------

    /** 规则文本里 `proxy,1.2.3.0/24` 那些网段 —— 黑名单模式要抓的就是它们。 */
    fun parseProxyCIDRs(text: String): List<Pair<String, Int>> = parseCIDRRules(text, "proxy")

    /** 规则文本里 `direct,1.2.3.0/24` 那些网段 —— 全局模式要把它们从隧道里挖掉。 */
    fun parseDirectCIDRs(text: String): List<Pair<String, Int>> = parseCIDRRules(text, "direct")

    /**
     * 解析规则文本中指定 action 的 CIDR 网段。
     * 每行格式：`action,1.2.3.0/24` 或 `action,1.2.3.4`（/32）。
     * `#` 开头是注释，解析失败的行被跳过。
     */
    fun parseCIDRRules(text: String, action: String): List<Pair<String, Int>> = text.lineSequence()
        .map { it.substringBefore('#').trim() }
        .mapNotNull { line ->
            val parts = line.split(',', limit = 2)
            if (parts.size != 2 || !parts[0].trim().equals(action, ignoreCase = true)) {
                return@mapNotNull null
            }
            val target = parts[1].trim()
            val slash = target.indexOf('/')
            if (slash < 0) {
                if (ipToInt(target) == null) return@mapNotNull null
                target to 32
            } else {
                if (slash == 0) return@mapNotNull null
                val len = target.substring(slash + 1).toIntOrNull() ?: return@mapNotNull null
                if (len !in 0..32 || ipToInt(target.substring(0, slash)) == null) return@mapNotNull null
                target.substring(0, slash) to len
            }
        }
        .toList()

    // ------------------------------------------------------------------
    // 补集路由（API < 33 没有 excludeRoute 时用）
    // ------------------------------------------------------------------

    /**
     * 计算 [cn] 网段在 0.0.0.0/0 内的**补集**，拆成最少的 CIDR 前缀。
     *
     * 输入：List<(网络号Int, 前缀长)>；输出：同格式，代表「CN 之外」的网段集合。
     * 用于 VpnService.Builder.addRoute：API 24–32 没有 excludeRoute，
     * 只能把「0/0 减去 CN」的补集逐条 addRoute 进去。
     */
    fun complementV4(cn: List<Pair<Int, Int>>): List<Pair<Int, Int>> {
        val ranges = cn.map { (net, len) ->
            val start = net.toLong() and 0xFFFFFFFFL
            val size = if (len == 0) 0x100000000L else 1L shl (32 - len)
            start to (start + size - 1)
        }.sortedBy { it.first }

        // 先合并重叠/相邻区间：数据源里常有互相包含的段。
        val merged = mutableListOf<Pair<Long, Long>>()
        for (r in ranges) {
            val last = merged.lastOrNull()
            if (last != null && r.first <= last.second + 1) {
                if (r.second > last.second) merged[merged.size - 1] = last.first to r.second
            } else {
                merged.add(r)
            }
        }

        val out = mutableListOf<Pair<Int, Int>>()
        var cursor = 0L
        val end = 0xFFFFFFFFL
        for (r in merged) {
            if (r.first > cursor) out.addAll(rangeToCidrs(cursor, r.first - 1))
            if (r.second + 1 > cursor) cursor = r.second + 1
            if (cursor > end) return out
        }
        if (cursor <= end) out.addAll(rangeToCidrs(cursor, end))
        return out
    }

    /**
     * 把闭区间 [startIn, endIn] 拆成 CIDR 前缀（最少数量）。
     *
     * 每次取「起点对齐且不越过终点」的最大块：
     *  - 找最大的 2^k 使得 startIn 对齐到 2^k 且 startIn + 2^k - 1 ≤ endIn；
     *  - 输出 (startIn, 32-k)，然后 startIn += 2^k，重复直到区间走完。
     */
    fun rangeToCidrs(startIn: Long, endIn: Long): List<Pair<Int, Int>> {
        val out = mutableListOf<Pair<Int, Int>>()
        var start = startIn
        while (start <= endIn) {
            var alignBits = 0
            while (alignBits < 32 && (start and (1L shl alignBits)) == 0L) alignBits++
            var size = 1L shl alignBits
            while (size > endIn - start + 1) size = size shr 1
            var prefix = 32
            var sz = size
            while (sz > 1) {
                sz = sz shr 1
                prefix--
            }
            out.add(start.toInt() to prefix)
            start += size
        }
        return out
    }
}
