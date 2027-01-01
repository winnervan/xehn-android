package com.xiaohe.vpn

import android.content.Context
import android.net.IpPrefix
import android.net.VpnService.Builder
import android.os.Build
import java.io.File
import java.net.InetAddress

/**
 * 系统 VPN 策略构建器：分流路由、DNS 防泄漏、分应用、排除自身。
 *
 * 从 WarpVpnService 中抽出（Phase 2 重构）。
 *
 * 职责：给定 [AppSettings] + [Builder]，下发正确的路由/DNS/分应用/排除规则。
 * 所有方法都是**幂等**的：同一个 Builder 重复调不会出错（Builder 内部是累加的）。
 *
 * 调用方（WarpVpnService 的 establishTun / establishOpenVpnTun）仍然控制
 * 调用的**顺序**和**失败处理**（vpnStep），本类只管「下发什么」。
 */
object VpnPolicyBuilder {

    // ------------------------------------------------------------------
    // 常量（从 WarpVpnService.companion 搬过来）
    // ------------------------------------------------------------------

    /**
     * 已知会被 leak 测试判成「DNS 泄露」的国内公共解析器。
     *
     * 不按网段判断（大陆网段表可能还没下载、而且会误伤用户自己搭的解析器），
     * 只列这些「一定会把查询落到国内」的公共地址。用户如果确实想用它们，把
     * 设置里的「DNS 防泄漏」关掉即可 —— 那时候列表原样下发。
     */
    val LEAKY_RESOLVERS = setOf(
        "223.5.5.5", "223.6.6.6",           // 阿里
        "114.114.114.114", "114.114.115.115", // 114DNS
        "119.29.29.29", "182.254.116.116", "182.254.116.117", // DNSPod
        "180.76.76.76",                    // 百度
        "1.2.4.8", "210.2.4.8",            // 世纪互联/CNNIC
        "117.50.10.10", "117.50.11.11",    // 下一代
        "52.80.66.66", "101.226.4.6", "123.125.81.6", // 电信/联通/百度
        "180.184.1.1", "180.184.2.2",      // 字节
        "218.30.118.6", "202.96.128.86", "202.96.134.133", // 各地电信
    )

    // ------------------------------------------------------------------
    // 路由策略
    // ------------------------------------------------------------------

    /**
     * 按「规则模式」决定加哪些路由。
     *
     *   global     → 0.0.0.0/0（全部进隧道）
     *   bypass-cn  → 0.0.0.0/0 减去大陆网段（CN 直连）
     *   blacklist  → 只加规则里写 proxy 的网段（其余直连）
     *
     * 大陆网段是运行时拉取的（engine/cnroutes.go），拉取发生在**连上之后**，
     * 所以这里可能还没数据 —— 那就按全局处理并写一行日志，不装作生效了。
     */
    fun applyRoutePolicy(ctx: Context, b: Builder, s: AppSettings, forMihomo: Boolean = false) {
        // 订阅模式与 forMihomo（WARP+OpenVPN 原生出站）都由内嵌 mihomo 接管系统 tun
        // 并执行 BypassCN / 自定义规则；系统 VPN 必须把流量全部导进 tun，
        // 避免域名规则或 CN 分流绕过内核。
        //
        // 0.2.246（真机实测）：forMihomo 之前漏判 → bypass-cn 落到系统 VPN 侧，
        // 对 cn-cidrs.txt 的数千个网段循环 b.excludeRoute()，netd 提交路由表慢
        // 12–27 倍（0.2.245 三截日志：路由 89–180ms、建接口 413–922ms；
        // 0.2.244 一度 3.1s）。内核侧由 startNativeWARPOpenVPNKernel 传
        // RulePolicy/RuleText/CNCIDRs/CNDomains 负责规则本身，这里只留一条默认路由。
        if (s.isSubscription || forMihomo) {
            b.addRoute("0.0.0.0", 0)
            EngineBridge.note(
                "[vpn] 分流=${s.rulePolicy}：由内置内核统一按域名与网段执行（系统 VPN 只导 0.0.0.0/0）"
            )
            return
        }
        when (s.rulePolicy) {
            "bypass-cn" -> {
                val cn = loadCNRoutes(ctx)
                if (cn.isEmpty()) {
                    EngineBridge.note(
                        "[vpn] 分流=绕过大陆，但大陆路由表还没下载，本次按全局处理（连上后会自动拉取）"
                    )
                    b.addRoute("0.0.0.0", 0)
                    return
                }
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                    b.addRoute("0.0.0.0", 0)
                    var excluded = 0
                    for ((net, len) in cn) {
                        runCatching {
                            b.excludeRoute(
                                IpPrefix(InetAddress.getByAddress(CidrUtils.intToBytes(net)), len)
                            )
                        }.onSuccess { excluded++ }
                    }
                    EngineBridge.note("[vpn] 分流=绕过大陆：全局 + 排除 $excluded 个大陆网段")
                } else {
                    // API 24–32 没有 excludeRoute，只能加「CN 之外」的补集前缀。
                    val gaps = CidrUtils.complementV4(cn)
                    for ((net, len) in gaps) b.addRoute(CidrUtils.intToIp(net), len)
                    EngineBridge.note(
                        "[vpn] 分流=绕过大陆：${gaps.size} 条补集路由（API<33 无 excludeRoute）"
                    )
                }
            }
            "blacklist" -> {
                val proxied = CidrUtils.parseProxyCIDRs(s.ruleText)
                if (proxied.isEmpty()) {
                    EngineBridge.note("[vpn] 分流=黑名单，但规则里没有 proxy 网段：本次不抓任何流量")
                } else {
                    for ((addr, len) in proxied) b.addRoute(addr, len)
                    EngineBridge.note("[vpn] 分流=黑名单：只抓 ${proxied.size} 个网段")
                }
            }
            else -> {
                // 全局：默认全走隧道，但规则里写 direct 的**网段**要挖掉。
                // VPN 模式看不到域名，所以只有 IP/CIDR 形式的 direct 能在这里生效。
                val direct = CidrUtils.parseDirectCIDRs(s.ruleText).mapNotNull { (cidr, len) ->
                    CidrUtils.ipToInt(cidr)?.let { it to len }
                }
                if (direct.isEmpty()) {
                    b.addRoute("0.0.0.0", 0)
                } else if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                    b.addRoute("0.0.0.0", 0)
                    var excluded = 0
                    for ((net, len) in direct) {
                        runCatching {
                            b.excludeRoute(IpPrefix(InetAddress.getByAddress(CidrUtils.intToBytes(net)), len))
                        }.onSuccess { excluded++ }
                    }
                    EngineBridge.note("[vpn] 分流=全局：排除 $excluded 条 direct 网段")
                } else {
                    // API 24–32 没有 excludeRoute：改成「0/0 减去 direct」的补集。
                    val gaps = CidrUtils.complementV4(direct)
                    for ((net, len) in gaps) b.addRoute(CidrUtils.intToIp(net), len)
                    EngineBridge.note(
                        "[vpn] 分流=全局：挖掉 ${direct.size} 条 direct 网段，${gaps.size} 条补集路由"
                    )
                }
            }
        }
    }

    // ------------------------------------------------------------------
    // DNS 防泄漏
    // ------------------------------------------------------------------

    /**
     * DNS 防泄漏：决定这次下发哪些解析器，并把它们钉进隧道。
     *
     * 为什么需要（用户实测：VPN 模式连上后 ipleak 报 DNS 泄露）：
     *  - 默认列表里有 **223.5.5.5（阿里 DNS）**，查询哪怕走了隧道，落地解析器也是
     *    国内的，测试站点直接判泄露；
     *  - 「绕过大陆」分流会把 CN 网段从 tun 里排除，223.5.5.5 正好在 CN 里 ——
     *    查询根本不进隧道，从物理网卡直发，这是**真泄露**，不是显示问题；
     *  - 「黑名单」分流只抓规则里写 proxy 的网段，默认路由不加，DNS 一样直连。
     *
     * 所以防泄漏做三件事：
     *  1. 剔除已知的国内公共解析器（出口侧解析器优先：服务器 push 的 > 用户列表 > 1.1.1.1）；
     *  2. 给每个解析器加一条 /32（/128）主机路由，任何分流策略下都进隧道；
     *  3. 永不下发空列表 —— 空列表时系统会退回物理网络的 DNS，那等于没开 VPN。
     *
     * 返回实际下发的列表（调用方可用于日志）。
     */
    fun applyDnsGuard(b: Builder, s: AppSettings, pushed: List<String>): List<String> {
        if (s.dnsOff && !s.dnsGuard) {
            EngineBridge.note("[dns] 未下发 DNS（用户关闭，且防泄漏也关着）")
            return emptyList()
        }

        // 0.2.67 实测修复：以前开了防泄漏、节点又 push 了私有解析器（如
        // 10.211.254.254）时，**只下发这一个**。公共 VPN Gate 节点经常不提供 DNS
        // 服务，于是 speedtest 能跑 20 Mbps（测速用已解析的地址），网页却全部
        // 卡在域名解析超时 —— 用户看到的就是「网速没问题、很多网页打不开/加载慢」。
        //
        // 现在多个解析器一起下发：用户设置（默认 1.1.1.1）优先、公共兜底
        // 8.8.8.8、节点私有解析器放最后（同国，leak 判定友好）。Android 的
        // resolver 会在某个解析器超时后自动切到下一个，并把失败的排到后面。
        // 注意**不要**退回物理网络 DNS：墙内递归解析污染比慢更糟。
        val pushedClean = pushed.filter { it !in LEAKY_RESOLVERS }
        val userDns = s.dnsList().filter { it !in LEAKY_RESOLVERS }
        val dns = (userDns + listOf("1.1.1.1", "8.8.8.8") + pushedClean)
            .distinct()
            .ifEmpty { listOf("1.1.1.1") }
        val source = if (pushedClean.isEmpty()) "用户设置+公共兜底" else "用户设置+公共兜底+节点下发"
        val dropped = (pushed + s.dnsList()).filter { it in LEAKY_RESOLVERS }.distinct()
        var added = 0
        for (addr in dns) {
            if (runCatching { b.addDnsServer(addr) }.isSuccess) added++
        }
        // 解析器地址一律加 /32（/128）主机路由，**不管 dnsGuard 开没开**。
        //
        // 这是功能正确性，不是隐私选项（审计 2026-11-25 §2.2）：黑名单模式下
        // VpnService 只抓规则里写 proxy 的网段，公网解析器（1.1.1.1 / 8.8.8.8）
        // 根本不在里面 —— 查询从物理网卡出去，墙内必被丢弃，表现就是「VPN 图标
        // 亮着、域名全解析不出来」。以前这条路由只在 dnsGuard=true 时补，
        // 关掉防泄漏等于把 DNS 打死。
        var routed = 0
        for (addr in dns) {
            // 只处理 IP 字面量：对主机名调 getByName 会触发一次真实解析，
            // 而这里正在配 DNS —— 递归解析、还会把日志卡住。
            val ip = CidrUtils.ipLiteral(addr) ?: continue
            val literal = ip.hostAddress ?: continue
            val bits = if (ip.address.size == 4) 32 else 128
            if (runCatching { b.addRoute(literal, bits) }.isSuccess) routed++
        }
        if (s.dnsGuard) {
            EngineBridge.note(
                "[dns] 防泄漏：下发 ${dns.joinToString(",")}（来源：$source，" +
                    "$routed 条主机路由强制走隧道）" +
                    if (dropped.isEmpty()) "" else "，已剔除国内解析器 ${dropped.joinToString("/")}"
            )
        } else {
            EngineBridge.note(
                "[dns] 下发 ${dns.joinToString(",")}（来源：$source，防泄漏已关闭；" +
                    "解析器仍走隧道：$routed 条主机路由）"
            )
        }
        if (added < dns.size) {
            EngineBridge.note("[dns] 有 ${dns.size - added} 个解析器格式无效，系统将忽略它们")
        }
        return dns
    }

    // ------------------------------------------------------------------
    // 分应用
    // ------------------------------------------------------------------

    /**
     * 分应用：直接用 VpnService 的原生白/黑名单，等价于电脑版「分应用」三档，
     * 而且内核层生效，没有 mihomo 规则匹配的开销。
     *
     * [selfPkg] 是本服务的包名（[android.app.Service.packageName]），
     * 分应用列表里不应包含自身。
     */
    fun applySplit(b: Builder, s: AppSettings, selfPkg: String?) {
        val apps = s.splitAppList().filter { it != selfPkg }
        if (s.splitMode == "off" || apps.isEmpty()) return
        var applied = 0
        for (pkg in apps) {
            val ok = runCatching {
                when (s.splitMode) {
                    "proxy" -> b.addAllowedApplication(pkg)
                    "direct" -> b.addDisallowedApplication(pkg)
                }
            }.isSuccess
            if (ok) applied++
        }
        if (applied == 0) {
            // 全部包名都无效时，加白名单一个都没成功 = 变成「全部应用走 VPN」，
            // 与用户选的意图相反，必须说出来。
            EngineBridge.note("[vpn] 分应用列表里没有一个有效的包名，本次按全局模式处理")
        } else {
            EngineBridge.note("[vpn] 分应用已生效：$applied 个应用（模式 ${s.splitMode}）")
        }
    }

    /**
     * 把自己（[selfPkg]）排除出 VPN。
     *
     * 数据面内核（mihomo / OpenVPN 包泵 / Psiphon）都跑在**本进程**里，它们的
     * 出站 socket 必须直连：不排除的话会被自己的 tun 抓走 —— mihomo 连节点变成
     * 「客户端 → tun → mihomo → tun → …」的死循环，表现就是「节点测得出延迟、
     * 一连就完全不通」（2026-11-21 真机）。
     *
     * mihomo 官方没有 Android 的 protect 钩子，`interface-name` 走
     * SO_BINDTODEVICE 在非 root 上又是 EPERM，所以 VpnService 这一条是唯一解法。
     * 分应用「仅代理所选」模式自身本来就不在 allowed 列表里，无需处理。
     *
     * 只在订阅模式（进程内 mihomo 内核）排除自身（见原注释 2026-11-24 根因）。
     */
    fun excludeSelf(b: Builder, s: AppSettings, selfPkg: String?) {
        if (s.splitMode == "proxy") return
        // **只在订阅模式（进程内 mihomo 内核）排除自身。**
        //
        // 2026-11-24 真机日志的根因就在这里：0.2.74 把 excludeSelf 一路用到了
        // WARP / Psiphon / OpenVPN 三条路径上，而那三条路径的每一条出站 socket
        // 都在创建时 protect 过了（warp/bind.go 的 protectControl、masque 的
        // ListenConfig.Control、Psiphon 的 BindToDevice），排除自身没有任何收益，
        // 却把「宿主栈 = 隧道」这个前提推翻了：
        //
        //   [tunnel] 出口验证未通过（3 轮：Get "https://1.1.1.1/cdn-cgi/trace": context deadline exceeded）
        //
        // 出口验证是「宿主栈的一次普通 HTTPS」。进程被排除后它走物理网卡直连，
        // 墙内 1.1.1.1 直连必超时 → **每个节点**（含用户钉死的固定节点）都被判成
        // 「没有真正转发流量」。同一个排除还把这两件事一起弄坏了：
        //   · 首页延迟探测（ProbeLatency）没进隧道，健康守护误判「出口不可达」；
        //   · 本地代理 / 局域网共享是「宿主栈 dial → 系统路由进 tun」，排除后
        //     变成直连（既不是节点出口，也是泄露）。
        //
        // 订阅模式必须排除：mihomo 没有 VpnService.protect 钩子，interface-name
        // 走 SO_BINDTODEVICE 在非 root 上又是 EPERM，不排除就连订阅节点的 socket
        // 都被自己的 tun 抓回去（0.2.74 的真机现场：测延迟的内核没 tun 能通，
        // 正式内核有 tun 就全死）。
        if (!s.isSubscription) {
            EngineBridge.note(
                "[vpn] 进程留在隧道内（不在排除名单里）：出口验证 / 延迟探测 / 局域网共享都靠这条路；" +
                    "隧道自己的 socket 已在创建时 protect"
            )
            return
        }
        if (selfPkg == null) return
        runCatching { b.addDisallowedApplication(selfPkg) }
            .onFailure { EngineBridge.note("[vpn] 排除自身包名失败（内核出站可能回环）：${it.message}") }
    }

    // ------------------------------------------------------------------
    // 大陆路由表
    // ------------------------------------------------------------------

    /**
     * 读引擎落盘的大陆路由表（filesDir/engine/cn-cidrs.txt），返回 (网络号, 前缀长)。
     * 文件不存在或解析失败返回空列表。
     */
    fun loadCNRoutes(ctx: Context): List<Pair<Int, Int>> {
        val f = File(File(ctx.filesDir, "engine"), "cn-cidrs.txt")
        if (!f.isFile) return emptyList()
        return runCatching {
            f.readLines().mapNotNull { line ->
                val t = line.trim()
                if (t.isEmpty() || t.startsWith("#")) return@mapNotNull null
                val slash = t.indexOf('/')
                if (slash <= 0) return@mapNotNull null
                val net = CidrUtils.ipToInt(t.substring(0, slash)) ?: return@mapNotNull null
                val len = t.substring(slash + 1).toIntOrNull() ?: return@mapNotNull null
                if (len !in 0..32) return@mapNotNull null
                net to len
            }
        }.getOrDefault(emptyList())
    }
}
