package com.xiaohe.vpn

import android.content.Context
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import com.xiaohe.engine.Engine_
import com.xiaohe.engine.LogSink
import com.xiaohe.engine.Protector
import com.xiaohe.engine.RegionProbeSink
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.util.concurrent.atomic.AtomicBoolean

/**
 * 进程内唯一的引擎持有者 —— 桌面版会话模型的替代品。
 *
 * 桌面版把「现在连没连、出口是谁」写进 state.json，靠 state.json + health-owner
 * 的 pid 租约在 GUI / guard / watchdog / disconnect 之间协调。Android 只有一个进程，
 * 这些全是多余的：一个单例 + 一个 StateFlow 就够，UI 直接收集它。
 *
 * 三个 gomobile 的现实约束（都踩过，别改回去）：
 *  1. Go 的方法被绑到 `Engine_`（带下划线的实现类）上，`Engine` 只是放常量的抽象类。
 *  2. 快照走 JSON：gobind 会**静默跳过**参数或返回值是结构体（按值）的方法，
 *     `Status() Snapshot` 因此在 Java 侧根本不存在。用平台自带的 org.json 解析。
 *  3. 回调类接口（LogSink / Protector）必须是 Go 侧导出的 interface，Kotlin 实现。
 */
object EngineBridge {

    /**
     * 内存里保留多少行日志。界面只显示最近 40 行，但「复制 / 导出」拿的是这一份
     * 完整缓冲 —— 排查问题时前面那几十行往往才是关键，截断等于把证据丢了。
     */
    /**
     * 界面上保留多少行日志。
     *
     * 从 5000 降到 300（审计 2026-11-25 §3.2）：这**不是**为了少占内存，而是因为
     * 每次发布都要把整个列表复制一遍，300 行是 5000 行的 1/16。界面只显示最近
     * 40 行，300 行足够看上下文；**完整日志在文件里**（VpnLog 逐行 flush），
     * 分享/导出走文件（见 [logsText]），一行不少。
     */
    private const val LOG_KEEP = 250

    /**
     * 日志行合并发布的间隔。
     *
     * 120ms 是「人眼看不出延迟」和「一次连接里几十行只触发一次重组」的折中：
     * 8 次/秒的状态更新对 Compose 完全无压力，而旧实现是每行一次。
     */
    private const val LOG_FLUSH_MS = 120L
    private const val LOG_REFRESH_THROTTLE_MS = 1000L

    @Volatile
    private var engine: Engine_? = null
    private val engineLock = Any()
    @Volatile
    private var lastLogRefreshAt = 0L

    /**
     * 日志环形缓冲：**唯一**的日志真相源。
     *
     * 以前每次发布都做 `logs + batch` 再 `takeLast`：两次全量复制。现在写入是
     * O(1) 的 addLast/removeFirst，发布时只 `toList()` 快照一次。
     */
    private val logRing = ArrayDeque<String>(LOG_KEEP + 64)
    /**
     * 0.2.250：与 [logRing] 一一对应的稳定行号（只增不减）。
     *
     * 日志面板的 LazyColumn 以前用位置当 key：新行插到最前面时所有行的 key 都变，
     * 每来一批日志整列都当新条目。给每行一个单调 id，key 才稳定。
     */
    private val logIdRing = ArrayDeque<Long>(LOG_KEEP + 64)
    private var nextLogId = 0L
    private val logRingLock = Any()
    private var logFlushScheduled = false
    private val logScope = CoroutineScope(SupervisorJob() + Dispatchers.Default)

    /** 进程级 Application Context，只给日志落盘用（不要拿它做别的事）。 */
    @Volatile
    private var appCtx: Context? = null

    private val _state = MutableStateFlow(VpnState())
    val state: StateFlow<VpnState> = _state.asStateFlow()

    fun engineOrCreate(context: Context): Engine_ {
        // 0.2.238：双检 + 串行化。原来只有一次无锁判断，界面与服务线程同时
        // 首启会各建一个 Engine_（同一个 dialogues 目录、两份 JNI 回调），
        // 后赋值的覆盖前者，先建的那个再也收不到 cancel —— 表现为停不下来的
        // 握手和重复日志。初始化只跑一次，锁住的代价可以忽略。
        engine?.let { return it }
        synchronized(engineLock) {
            engine?.let { return it }
            return createEngineLocked(context)
        }
    }

    /** 只在持 [engineLock] 时调用。 */
    private fun createEngineLocked(context: Context): Engine_ {
        val appCtx = context.applicationContext
        this.appCtx = appCtx
        // 落盘日志 + 崩溃兜底必须在引擎产出第一行日志之前装好：引擎一构造就会
        // 开始写 conn/session 日志，晚一步就丢掉开头（而开头往往才是关键）。
        VpnLog.file(appCtx)
        CrashGuard.install(appCtx)
        // 上次运行留下的日志灌回环形缓冲（**在装 LogSink 之前**，否则这一瞬间
        // 进来的行会被随后的初始化覆盖掉）。
        seedLogs(appCtx)
        val dir = File(context.filesDir, "engine").apply { mkdirs() }
        // 首次启动铺入随包的 Psiphon 种子数据（服务器列表 + datastore）。
        // 没有它，赛风每次冷启动都要经 WARP 下载 ~320KB 的 remote server list，
        // 慢上游上就是 1–2 分钟、还经常 EOF 重试 —— 电脑版一直带着这份数据，
        // 所以它秒开。
        seedPsiphonData(appCtx, dir)
        val e = Engine_(dir.absolutePath)
        // 不再内置 WARP 账号：每台设备首次连接时自己注册（引擎侧持缓存，
        // 14 天过期或连续失败会自动重新注册）。内置账号等于把所有装了同一个
        // APK 的设备绑在同一身份上，既容易被风控也没有隐私可言。
        val builtIn = false
        // 官方 Psiphon 客户端配置（assets/psiphon/client.config）。进程内跑
        // psiphon-tunnel-core 的唯一前提：SponsorId、服务器列表 URL 与签名公钥
        // 都在里面，缺了它会报「零个可用服务器」。DNS 一并给它，让它在系统 VPN
        // 已经建立的情况下仍有可用的解析器。
        val saved = SettingsStore.load(context)
        e.setRules(saved.rulePolicy, saved.ruleText)
        readAsset(context, "psiphon/client.config")?.let { cfg ->
            val dns = saved.dnsList().joinToString(",")
            e.setPsiphonConfig(cfg, dns)
        } ?: note("[ui] 缺少 assets/psiphon/client.config，Psiphon 出口将不可用")

        // 地区测速的逐条回调：引擎每测完一个国家就调一次，界面可以边测边显示。
        e.setRegionProbeSink(object : RegionProbeSink {
            override fun onRegionProbe(
                region: String,
                ms: Long,
                bps: Long,
                ok: Boolean,
                err: String,
            ) {
                regionProbeListener?.invoke(region, ms, bps, ok, err)
            }
        })

        e.setLogSink(object : LogSink {
            override fun onLog(line: String) {
                VpnLog.append(appCtx, line)
                publishLog(line)
            }
        })
        engine = e
        // 订阅模式「已测节点缓存」的定时自动更新：App 进程内每 30 分钟检查一次，
        // 缓存过期且空闲时后台重新拉订阅 + 真实测速并写回缓存。
        ensureSubCacheUpdater(appCtx)
        // 日志与行号必须同一把锁内一起取（长度要对齐，UI 按 id 做 key）。
        val ring = synchronized(logRingLock) { logRing.toList() to logIdRing.toList() }
        _state.update {
            it.copy(
                version = e.versionString(),
                mtu = e.mtu().toInt(),
                accountBuiltIn = builtIn,
                // 历史日志已在 seedLogs 里灌进环形缓冲：崩溃/被杀之后重开，能看的就是
                // 这份。只有用户点「清空日志」才会删文件（见 clearLogs），代码里没有
                // 任何自动清理路径 —— 这是明确要求。
                logs = ring.first,
                logIds = ring.second,
            )
        }
        return e
    }

    fun peek(): Engine_? = engine

    /**
     * Psiphon 可用出口地区（ISO-2，已排序）。
     *
     * 来源是 Psiphon 自己上报的 `AvailableEgressRegions`，引擎把它落盘在
     * `filesDir/engine/psiphon-regions.json`；一次都没连过时返回内置兜底表。
     * 列表里没有的国家就是它这次不去的 —— 选了会直接失败，所以选择器只能列这些。
     */
    fun psiphonRegions(context: Context): List<String> = try {
        val arr = JSONArray(engineOrCreate(context).psiphonRegionsJSON())
        buildList { for (i in 0 until arr.length()) add(arr.getString(i)) }
    } catch (t: Throwable) {
        note("[ui] 读取 Psiphon 地区表失败: ${t.message}")
        emptyList()
    }

    /**
     * 通过 **WARP 前置**重新获取 Psiphon 可用出口地区，成功后落盘缓存。
     *
     * 阻塞（通常 10–40 秒：要起一条 WARP 上游再启动 Psiphon），必须在 IO 线程调用。
     * 返回最新的地区列表；失败时返回上次缓存，不让界面变空。
     */
    data class PsiphonRefreshUi(
        val regions: List<String>,
        val ok: Boolean,
        val error: String = "",
    )

    fun refreshPsiphonRegions(context: Context): List<String> =
        refreshPsiphonRegionsWithStatus(context).regions

    fun refreshPsiphonRegionsWithStatus(context: Context): PsiphonRefreshUi {
        val raw = try {
            // 订阅模式下前置必须是订阅节点（不建 WARP）—— 用户要求过三次。
            val subMode = runCatching { SettingsStore.load(context).isSubscription }.getOrDefault(false)
            engineOrCreate(context).refreshPsiphonRegions(subMode)
        } catch (t: Throwable) {
            val msg = t.message ?: "未知异常"
            note("[ui] 更新 Psiphon 地区失败：$msg")
            return PsiphonRefreshUi(psiphonRegions(context), ok = false, error = msg)
        }
        return try {
            val o = JSONObject(raw)
            val arr = o.optJSONArray("regions")
            val out = ArrayList<String>(arr?.length() ?: 0)
            if (arr != null) {
                for (i in 0 until arr.length()) {
                    val s = arr.optString(i)
                    if (s.isNotEmpty()) out.add(s)
                }
            }
            if (o.optBoolean("ok", false)) {
                note("[ui] Psiphon 地区列表已更新：${out.size} 个")
                PsiphonRefreshUi(out, ok = true)
            } else {
                val errMsg = o.optString("error", "未知原因")
                note(
                    "[ui] 更新 Psiphon 地区失败：$errMsg" +
                        if (out.isEmpty()) "" else "（显示上次的 ${out.size} 个）"
                )
                val list = if (out.isEmpty()) psiphonRegions(context) else out
                PsiphonRefreshUi(list, ok = false, error = errMsg)
            }
        } catch (t: Exception) {
            PsiphonRefreshUi(psiphonRegions(context), ok = false, error = t.message ?: "解析响应失败")
        }
    }

    /**
     * 告诉引擎「第二跳出口自己量到多少」。
     *
     * 自检（[selfcheck]）在有出口时要用它当基线：真机上 WARP 前置 10 MB/s、
     * JP 出口节点只有 263 KB/s，拿前置去比隧道会把「出口节点慢」误判成
     * 「本机转发慢、换节点无效」—— 结论正好反了。
     *
     * 失败不抛：这只是诊断改进，绝不能影响连接。
     */
    fun setEgressSpeed(context: Context, bps: Long) {
        runCatching { engineOrCreate(context).setEgressSpeed(bps) }
    }

    /**
     * 经「本地 SOCKS（经 WARP + 出口）」量一次出口下载吞吐，返回 B/s（0 = 没测出来）。
     *
     * 为什么不让 App 自己拨（0.2.192）：真机 0.2.191 里出口测速 4 条流成片
     * `测速流中断：failed to connect to speed.cloudflare.com/198.19.0.8 ... after 5000ms`
     * —— 宿主栈把域名解析成**内核 fake-ip**，这个地址没人应答，只有 1 条流活下来，
     * 量到的是单流吞吐，于是 selfcheck 把好节点判成 `egress_limited`。
     * 走 SOCKS 时域名由内核自己解析，不会出现假地址。
     *
     * 失败不抛：测速只是诊断与排序依据，绝不能影响已建立的连接。
     */
    fun measureEgressViaLocalSocks(context: Context): Long =
        runCatching { engineOrCreate(context).measureEgressViaLocalSocks() }.getOrDefault(0L)

    /** 立即把分流规则同步到 Go 引擎（供仅代理 / 订阅模式使用）。 */
    fun syncRules(context: Context, policy: String, ruleText: String) {
        runCatching { engineOrCreate(context).setRules(policy, ruleText) }
    }

    /**
     * 地区测速的逐条结果回调（在引擎的后台线程上调用，界面要自己切主线程）。
     * 设置页在开始测速前装上、结束后清掉。
     */
    @Volatile
    var regionProbeListener: ((String, Long, Long, Boolean, String) -> Unit)? = null

    /** 一个赛风地区的实测结果（延迟 + 速度）。 */
    data class PsiphonProbeUi(val ms: Long, val bps: Long, val ok: Boolean, val error: String = "")

    /**
     * 逐个国家实测赛风**延迟**（只测延迟不测下载）。**阻塞**。
     *
     * 前置跟随当前模式：订阅模式走订阅节点（不建 WARP），否则走 WARP。
     * 之前这个入口没有 subMode，订阅模式下测延迟会偷偷建 WARP —— 与
     * 「订阅模式只能走订阅节点」直接冲突。
     */
    fun probePsiphonRegions(context: Context, regions: List<String>): Map<String, PsiphonProbeUi> {
        if (regions.isEmpty()) return emptyMap()
        val subMode = SettingsStore.load(context).isSubscription
        val raw = try {
            engineOrCreate(context).probePsiphonRegions(regions.joinToString(","), subMode)
        } catch (t: Throwable) {
            note("[ui] 地区测速失败：${t.message}")
            return emptyMap()
        }
        val out = try {
            val o = JSONObject(raw)
            val arr = o.optJSONArray("results") ?: return emptyMap()
            val m = LinkedHashMap<String, PsiphonProbeUi>(arr.length())
            for (i in 0 until arr.length()) {
                val r = arr.optJSONObject(i) ?: continue
                val region = r.optString("region")
                if (region.isEmpty()) continue
                m[region] = PsiphonProbeUi(
                    ms = r.optLong("ms", 0),
                    bps = r.optLong("bps", 0),
                    ok = r.optBoolean("ok", false),
                    error = r.optString("error"),
                )
            }
            m
        } catch (_: Exception) {
            emptyMap()
        }
        // 结果落盘：重进设置页 / 重启 App 之后仍然显示，不用重测。
        //
        // 用户反馈「测完之后结果被清空」—— 根因是结果只存在 Composable 的
        // remember 里，页面一重建（切模式、开连接、旋屏）就归零，看起来像
        // 「白测了」。测一次要一两分钟，不能这么丢。
        saveRegionProbes(context, out)
        return out
    }

    /** 赛风地区延迟结果的落盘文件（与地区列表同目录）。 */
    private fun regionProbesFile(context: Context) =
        File(File(context.filesDir, "engine").apply { mkdirs() }, "psiphon-region-delays.json")

    /** saveRegionProbes 只在拿到非空结果时覆盖，不会把已有结果清成空。 */
    private fun saveRegionProbes(context: Context, probes: Map<String, PsiphonProbeUi>) {
        if (probes.isEmpty()) return
        runCatching {
            val o = JSONObject()
            for ((cc, p) in probes) {
                o.put(cc, JSONObject().apply {
                    put("ms", p.ms)
                    put("ok", p.ok)
                    if (p.error.isNotEmpty()) put("error", p.error)
                })
            }
            regionProbesFile(context).writeText(o.toString())
        }
    }

    /** 读回上次的地区延迟结果（没有就给空表）。 */
    fun loadRegionProbes(context: Context): Map<String, PsiphonProbeUi> = runCatching {
        val f = regionProbesFile(context)
        if (!f.isFile) return emptyMap()
        val o = JSONObject(f.readText())
        val m = LinkedHashMap<String, PsiphonProbeUi>()
        for (cc in o.keys()) {
            val r = o.optJSONObject(cc) ?: continue
            m[cc] = PsiphonProbeUi(
                ms = r.optLong("ms", 0),
                bps = 0,
                ok = r.optBoolean("ok", false),
                error = r.optString("error"),
            )
        }
        m
    }.getOrDefault(emptyMap())

    /**
     * 首次启动就把本机 WARP 账号注册好（注册之后才缓存，下一次直接读缓存）。
     *
     * 只在本地确实没有账号时才联网；已有账号立即返回。有日志可看，
     * 界面上不会出现「悄悄注册」或「悄悄卡住」。
     */
    fun prepareAccountsOnFirstLaunch(context: Context, proto: String) {
        val dir = java.io.File(context.filesDir, "engine")
        val needWarp = !java.io.File(dir, "account.json").isFile
        val needMasque = proto.startsWith("masque") && !java.io.File(dir, "masque.json").isFile
        if (!needWarp && !needMasque) return
        note(
            "[ui] 首次启动：正在注册本机 WARP 账号" +
                (if (needMasque) "（含 MASQUE 设备）" else "") + "，注册后缓存在本机…"
        )
        prepareAccounts(context, proto)
    }

    /**
     * 装上 socket 排除器。必须在建立系统 VPN **之前**装好：VPN 一起来，
     * 隧道自己发往 Cloudflare 的 UDP 就会先被自己的 VPN 抓走，
     * 表现是「VPN 钥匙出来了、界面显示已连接、网页打不开」。
     */
    /**
     * 装上「用 OpenVPN 服务器下发的参数建 tun」的回调。
     *
     * 这是 OpenVPN 出口与 Psiphon 出口最大的结构差异：Psiphon 自带 packet tunnel，
     * 可以先把 tun 建好再连；OpenVPN 必须**先握手**拿到 ifconfig（10.x.x.x/24），
     * 再用那个地址建 tun —— 否则服务端回程包发不到我们这里，表现为连上但打不开。
     * 所以建 tun 的时机在连接过程中间，只能由引擎回调过来。
     */
    /**
     * 安装 / 清除「建系统 VPN」回调。
     *
     * provider = null 表示**显式清除**：原生 OpenVPN 出口（0.2.92）不需要这个
     * 回调（它的出站在 mihomo 内部自己有 ipStack，不向系统要网卡）。不清掉的话，
     * 上一轮（老路径或 Psiphon）留下的回调还挂着 —— 一旦哪条路径误触发，就会去
     * establish 一个谁都不读的 tun，系统 VPN 图标挂着、网络却是死的。
     *
     * gomobile 生成的 TunProvider 是普通 Java 接口，传 null 是合法的。
     */
    fun installTunProvider(context: Context, provider: com.xiaohe.engine.TunProvider?) {
        engineOrCreate(context).setTunProvider(provider)
    }

    fun installProtector(context: Context, vpn: android.net.VpnService) {
        val e = engineOrCreate(context)
        // gomobile 把 Go 的 int 绑成 Java 的 long，所以这里签名是 Long。
        e.setProtector(object : Protector {
            override fun protect(fd: Long): Boolean = vpn.protect(fd.toInt())
        })
    }

    /**
     * 大陆路由表缓存状态，一句给设置页看的话。
     *
     * 这份表是**运行时拉取**的（engine/cnroutes.go）：装完 App 第一次连上才去抓，
     * 之后每 7 天刷一次。所以「未下载」是正常状态，不是错误。
     */
    fun cnRoutesText(context: Context): String = try {
        val o = JSONObject(engineOrCreate(context).cnRoutesInfoJSON())
        val n = o.optInt("count", 0)
        if (n <= 0) {
            "未下载（连上后自动拉取）"
        } else {
            val ms = o.optLong("fetched", 0L)
            val when_ = if (ms > 0) {
                java.text.SimpleDateFormat("MM-dd HH:mm", java.util.Locale.getDefault())
                    .format(java.util.Date(ms))
            } else {
                "未知时间"
            }
            val stale = if (o.optBoolean("stale", true)) "已过期" else "较新"
            "$n 条 · $stale · $when_"
        }
    } catch (t: Throwable) {
        "读取失败：${t.message}"
    }

    /** 立即拉一次大陆路由表（阻塞，调用方要放在后台线程）。 */
    fun refreshCNRoutes(context: Context): String = try {
        engineOrCreate(context).refreshCNRoutes()
    } catch (t: Throwable) {
        "刷新失败：${t.message}"
    }

    // ------------------------------------------------------------------
    // OpenVPN 出口（VPN Gate 节点池）
    // ------------------------------------------------------------------

    /**
     * 节点列表。数据来自引擎落盘的 `filesDir/engine/vpn-gate-nodes.json`，
     * 字段对齐 Go 侧 warp.VPNGateNode（配置原文不在里面，连接时按 id 取）。
     */
    fun vpnGateNodes(context: Context): List<VpnGateNode> = try {
        val o = JSONObject(engineOrCreate(context).vpnGateNodesJSON())
        val arr = o.optJSONArray("nodes") ?: JSONArray()
        // 实测速度记忆在 Kotlin 侧（见 NodeSpeedStore）：引擎那份节点 JSON 里没有
        // 这个字段，读的时候按 id 贴上去 —— 排序与界面看到的是同一份数据。
        val speeds = NodeSpeedStore.snapshot(context)
        // 探测结果按**当前模式**读：WARP 与订阅是两条不同链路，同一节点的吞吐
        // 差一个数量级，混读会让列表显示另一条链路的速度（见 NodeProbeStore.keyOf）。
        val subMode = runCatching { SettingsStore.load(context).isSubscription }.getOrDefault(false)
        val probes = NodeProbeStore.snapshot(context, subMode)
        buildList {
            for (i in 0 until arr.length()) {
                val n = arr.optJSONObject(i) ?: continue
                add(
                    VpnGateNode(
                        id = n.optString("id"),
                        host = n.optString("host"),
                        ip = n.optString("ip"),
                        port = n.optInt("port"),
                        proto = n.optString("proto"),
                        cc = n.optString("cc"),
                        country = n.optString("country"),
                        operator = n.optString("operator"),
                        pingMs = n.optInt("pingMS"),
                        speedBps = n.optInt("speedBps"),
                        latencyMs = n.optInt("latencyMS"),
                        cls = n.optString("class", "unknown"),
                        classSource = n.optString("classSource"),
                        shared = n.optBoolean("shared"),
                        isp = n.optString("isp"),
                        asn = n.optString("as"),
                        measuredBps = speeds[n.optString("id")] ?: 0L,
                        handshakeMs = probes[n.optString("id")]?.ms ?: 0,
                        handshakeOk = probes[n.optString("id")]?.ok ?: false,
                        probeBps = probes[n.optString("id")]?.bps ?: 0L,
                        hasProbe = probes.containsKey(n.optString("id")),
                        probeKind = probes[n.optString("id")]?.kind ?: "",
                    )
                )
            }
        }
    } catch (t: Throwable) {
        note("[ui] 读取 VPN Gate 节点失败: ${t.message}")
        emptyList()
    }

    fun vpnGateFetchedAt(context: Context): Long = try {
        JSONObject(engineOrCreate(context).vpnGateNodesJSON()).optLong("fetchedAt", 0L)
    } catch (_: Throwable) {
        0L
    }

    /** 抓一轮节点（阻塞；调用方要放在 IO 线程）。 */
    fun refreshVPNGateNodes(context: Context): String = try {
        // 订阅模式下经订阅节点抓（不建 WARP）。
        val subMode = runCatching { SettingsStore.load(context).isSubscription }.getOrDefault(false)
        val msg = engineOrCreate(context).refreshVPNGateNodes(subMode)
        // 刷新成功 = 上一轮的延迟/速度结论全部作废（0.2.100）。
        //
        // 这些记录按**节点 id** 存盘，而刷新出来的往往还是同一批节点（id 由
        // ip:port 组成），不清的话旧的延迟/速度会被原样贴回列表 —— 用户看到的
        // 是「刷新了，但每个国家还是上一轮的延迟」，排序也仍按旧数据。
        // 真机反馈（2026-12-02）：两种模式、两种出口都复现。
        if (msg.startsWith("已刷新")) {
            val probes = runCatching { NodeProbeStore.clear(context, subMode) }.getOrDefault(0)
            val speeds = runCatching { NodeSpeedStore.clear(context) }.getOrDefault(0)
            note("[ui] 列表已更新：清空上一轮延迟 $probes 条、速度 $speeds 条（排序回到默认）")
        }
        msg
    } catch (t: Throwable) {
        "刷新失败：${t.message}"
    }

    /**
     * 停止正在跑的节点测速 / 刷新节点。
     *
     * Go 侧是阻塞的 gomobile 调用，光 cancel 协程停不下来；这个方法会取消
     * 引擎里那条任务的 context，让它尽快返回（已测结果仍然保留）。
     */
    fun cancelLongTask(context: Context) {
        try {
            engineOrCreate(context).cancelLongTask()
        } catch (t: Throwable) {
            note("[ui] 停止节点任务失败：${t.message}")
        }
    }

    /**
     * 引擎里是否还有「刷新节点 / 握手测速」这类长任务在跑。
     *
     * 界面不能只信自己的 [probing] 状态：那个状态随弹窗重组会丢，用户重新打开
     * 节点面板再点一次，引擎会回「已有任务在进行」，而旧界面照样把进度清零并
     * 写一行「本轮 0/N 个已测」—— 看起来像测速一直失败。
     */
    fun longTaskRunning(context: Context): Boolean = try {
        engineOrCreate(context).longTaskRunning()
    } catch (t: Throwable) {
        false
    }

    /**
     * 订阅出口连上后重新查一次出口 IP / 属地 / 运营商（首页「重新获取」用）。
     * 引擎侧是异步任务，这里不阻塞 UI。
     */
    fun refreshSubExitInfo(context: Context) {
        // 0.2.238：这条路径是同步阻塞的（经内核混合端口查出口，最多重试 3 次 ≈ 6s）。
        // 原来是按钮点击直接在主线程调，改成后台协程，界面点一下立刻返回。
        cacheScope.launch(Dispatchers.IO) {
            try {
                engineOrCreate(context).refreshSubExitInfo()
            } catch (t: Throwable) {
                note("[ui] 出口信息重试失败：${t.message}")
            }
        }
    }

    // ---------------- 订阅出口：已测节点缓存 ----------------
    //
    // 用户要求：每次连接只用「测试过、缓存好的」节点（点击即连），缓存由客户端
    // 定时自动更新。引擎侧负责存/取/刷新，这里负责定时触发与给设置页显示状态。

    private val _subCache = MutableStateFlow("")
    val subCache: StateFlow<String> = _subCache.asStateFlow()
    private val _cacheRefreshing = MutableStateFlow(false)
    val cacheRefreshing: StateFlow<Boolean> = _cacheRefreshing.asStateFlow()

    /** 进程级作用域：App 活着就跑，不依赖某个 Activity 的生命周期。 */
    private val cacheScope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val cacheUpdaterStarted = AtomicBoolean(false)

    /** 每 30 分钟检查一次；缓存超过 1 小时且当前空闲就自动刷新。 */
    private fun ensureSubCacheUpdater(context: Context) {
        if (!cacheUpdaterStarted.compareAndSet(false, true)) return
        val app = context.applicationContext
        // 先同步发布一次（纯文件读取）：设置页一打开就有缓存状态可看。
        refreshSubCacheStatus(app)
        cacheScope.launch {
            while (isActive) {
                runCatching { refreshSubNodeCacheIfStale(app) }
                delay(30 * 60_000L)
            }
        }
    }

    /** 切换订阅源后重新读一次缓存状态。 */
    fun refreshSubCacheStatus(context: Context) {
        runCatching {
            val s = SettingsStore.load(context)
            publishSubCache(engineOrCreate(context).subNodeCacheInfo(s.subSources))
        }
    }

    /** 订阅模式可手选的节点列表（JSON 数组 [{"name":..,"subName":..,"bps":..}]）。 */
    /**
     * 订阅源变了（删除 / 编辑）：让引擎丢掉已解析的节点与延迟表（0.2.100）。
     *
     * 节点列表（[subNodeList]）读的是引擎里那份「最近一次 prepare 的产物」，
     * 只改设置它不知道 —— 被删掉的订阅的节点会继续显示、还能被选中。
     * 磁盘上的节点缓存不用动：它按订阅 URL 串的 sha1 存，源变了 key 就变了。
     */
    fun clearSubNodes(context: Context) {
        runCatching { engineOrCreate(context).clearSubNodes() }
            .onFailure { note("[ui] 清空订阅节点失败：${it.message}") }
    }

    fun subNodeList(context: Context): String = runCatching {
        engineOrCreate(context).subNodeList()
    }.getOrDefault("[]")

    /**
     * 节点页「测延迟」：对订阅里全部节点做一次并发延迟测试（mihomo 内核并发）。
     * 返回 {"ok":true,"nodes":[{name,delayMs,ok}]}。BLOCKING，后台线程跑。
     */
    fun testSubNodeDelays(context: Context): String = runCatching {
        val s = SettingsStore.load(context)
        engineOrCreate(context).testSubNodeDelays(s.subSources, activeInterfaceName(context))
    }.getOrElse { """{"ok":false,"error":"${it.message}"}""" }

    /**
     * 手动拉一次订阅（未连接时直连、已连接时带 protect），刷新节点列表。
     * 添加/编辑订阅后调用；BLOCKING，后台线程跑。
     *
     * **一定要全量**（[prepareSubNodesFull]）：这条路的产物是给界面展示、
     * 测延迟、手选节点用的，缓存里只有最快的 5 个，拿它当清单会让用户
     * 看到「订阅里只有 5 个节点」。
     */
    suspend fun prepareSubNodesNow(context: Context): String = withContext(Dispatchers.IO) {
        runCatching {
            val s = SettingsStore.load(context)
            engineOrCreate(context).prepareSubNodesFull(s.subSources)
        }.getOrElse { """{"ok":false,"error":"${it.message}"}""" }
    }

    /**
     * 点连接前的准备：有已测节点缓存就直接用，不再访问订阅地址。
     *
     * 与 [prepareSubNodesNow] 的区别只在「要不要全量清单」：连接只需要几个
     * 能用的节点，而拉订阅 + 解析 100 多条 + 解析几十个域名要几十秒 ——
     * 用户对比 FlClash「点进去就能看到节点」提出的正是这个差距。
     * BLOCKING，后台线程跑。
     */
    suspend fun prepareSubNodesForConnect(context: Context): String = withContext(Dispatchers.IO) {
        runCatching {
            val s = SettingsStore.load(context)
            engineOrCreate(context).prepareSubNodes(s.subSources)
        }.getOrElse { """{"ok":false,"error":"${it.message}"}""" }
    }

    /**
     * 当前物理网卡名（wlan0 / rmnet_data0 …），与 WarpVpnService 的实现同逻辑。
     * 缓存刷新在服务未运行时也要能拿到：临时内核直连测速必须绑物理网卡。
     */
    fun activeInterfaceName(context: Context): String = runCatching {
        val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            ?: return@runCatching ""
        val physical = cm.allNetworks
            .mapNotNull { n ->
                val caps = cm.getNetworkCapabilities(n) ?: return@mapNotNull null
                if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) return@mapNotNull null
                if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return@mapNotNull null
                val score = when {
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> 2
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> 1
                    else -> 0
                }
                cm.getLinkProperties(n)?.interfaceName?.takeIf { it.isNotBlank() }?.let { it to score }
            }
            .maxByOrNull { it.second }
            ?.first
        physical ?: cm.getLinkProperties(cm.activeNetwork ?: return@runCatching "")?.interfaceName.orEmpty()
    }.getOrDefault("")

    private fun publishSubCache(raw: String) {
        val o = runCatching { JSONObject(raw.ifBlank { "{}" }) }.getOrNull() ?: return
        val count = o.optInt("count", 0)
        val saved = o.optString("savedAt", "")
        val stale = o.optBoolean("stale", true)
        _subCache.value = if (count == 0) {
            "尚无已测节点缓存 · 首次连接后自动生成"
        } else {
            "$count 个已测节点 · $saved 更新" + if (stale) "（待自动更新）" else ""
        }
    }

    private suspend fun cacheInfo(context: Context, s: AppSettings): String = withContext(Dispatchers.IO) {
        runCatching {
            engineOrCreate(context).subNodeCacheInfo(s.subSources)
        }.getOrDefault("")
    }

    private suspend fun refreshSubNodeCacheIfStale(context: Context) {
        val s = SettingsStore.load(context)
        if (!s.isSubscription) return
        // 连接中/已连接时不动缓存：刷新要临时占用内核（直连测速）。
        if (state.value.isBusy || state.value.isConnected) return
        val raw = cacheInfo(context, s)
        publishSubCache(raw)
        if (!JSONObject(raw.ifBlank { "{}" }).optBoolean("stale", true)) return
        _cacheRefreshing.value = true
        try {
            val r = withContext(Dispatchers.IO) {
                runCatching {
                    engineOrCreate(context).refreshSubNodeCache(s.subSources, activeInterfaceName(context))
                }.getOrDefault("""{"ok":false,"error":"调用失败"}""")
            }
            val o = JSONObject(r)
            note(
                if (o.optBoolean("ok")) {
                    "[ui] 订阅节点缓存已自动更新：${o.optInt("count")} 个已测节点"
                } else {
                    "[ui] 订阅节点缓存自动更新跳过：${o.optString("error")}"
                }
            )
            publishSubCache(cacheInfo(context, s))
        } finally {
            _cacheRefreshing.value = false
        }
    }

    /** 设置页「立即更新节点缓存」：手动触发，后台执行不阻塞 UI。 */
    fun refreshSubNodeCacheNow(context: Context) {
        if (_cacheRefreshing.value) return
        if (state.value.isBusy || state.value.isConnected) {
            note("[ui] 请先断开连接，再更新节点缓存")
            return
        }
        val app = context.applicationContext
        _cacheRefreshing.value = true
        cacheScope.launch {
            try {
                val s = SettingsStore.load(app)
                val r = withContext(Dispatchers.IO) {
                    runCatching {
                        engineOrCreate(app).refreshSubNodeCache(s.subSources, activeInterfaceName(app))
                    }.getOrDefault("""{"ok":false,"error":"调用失败"}""")
                }
                val o = JSONObject(r)
                note(
                    if (o.optBoolean("ok")) {
                        "[ui] 节点缓存已更新：${o.optInt("count")} 个已测节点"
                    } else {
                        "[ui] 节点缓存更新失败：${o.optString("error")}"
                    }
                )
                publishSubCache(cacheInfo(app, s))
            } finally {
                _cacheRefreshing.value = false
            }
        }
    }

    /**
     * 一条「真实 OpenVPN 握手 + 真下载」测试结果。
     *
     * [bps] 是握手后经该节点实测的吞吐（0 = 握手成功但测不出，界面写「速度未测」）。
     * 只测握手看不出「能握手但只有几 KB/s」的节点，而那正是最该筛掉的。
     */
    data class NodeProbeResult(
        val id: String,
        val ms: Int,
        val ok: Boolean,
        val error: String,
        val bps: Long = 0,
        val upstream: Boolean = false,
        /** 失败性质（引擎 probe_kind.go）：no-reply / auth / retransmit / underlay / other。 */
        val kind: String = "",
    )

    /** 已预热原生 OpenVPN 出口的直接测速结果（不经二次握手）。 */
    data class NativeExitSpeedResult(
        val ok: Boolean,
        val managed: Boolean,
        val bps: Long,
        val error: String = "",
    )

    /** 当前原生 OpenVPN 预热组里的节点 ID（按 openvpn-exit / ~N 顺序）。 */
    fun nativeOpenVPNExitNodeIds(context: Context): List<String> {
        val raw = try {
            engineOrCreate(context).nativeOpenVPNExitNodeIDs()
        } catch (t: Throwable) {
            note("[ui] 原生出口列表调用失败：${t.message}")
            return emptyList()
        }
        return try {
            val arr = JSONObject(raw).optJSONArray("ids") ?: return emptyList()
            val out = ArrayList<String>(arr.length())
            for (i in 0 until arr.length()) {
                val id = arr.optString(i)
                if (id.isNotEmpty()) out.add(id)
            }
            out
        } catch (t: Throwable) {
            note("[ui] 原生出口列表解析失败：${t.message}")
            emptyList()
        }
    }

    /**
     * 测当前原生 OpenVPN 预热组里某个出口的吞吐。managed=false 表示该节点
     * 不在当前预热组，调用方回退到普通握手测速；managed=true 时不再回退，
     * 避免对正在用的备选中继做二次握手。
     */
    fun measureNativeOpenVPNExitSpeed(context: Context, nodeId: String): NativeExitSpeedResult {
        val raw = try {
            engineOrCreate(context).measureNativeOpenVPNExitSpeed(nodeId)
        } catch (t: Throwable) {
            note("[ui] 原生出口测速调用失败：${t.message}")
            return NativeExitSpeedResult(ok = false, managed = false, bps = 0, error = t.message ?: "调用失败")
        }
        return try {
            val o = JSONObject(raw)
            NativeExitSpeedResult(
                ok = o.optBoolean("ok", false),
                managed = o.optBoolean("managed", false),
                bps = o.optLong("bps", 0),
                error = o.optString("error"),
            )
        } catch (t: Throwable) {
            note("[ui] 原生出口测速结果解析失败：${t.message}")
            NativeExitSpeedResult(ok = false, managed = false, bps = 0, error = "结果解析失败")
        }
    }

    /**
     * 对给定节点做**真实 OpenVPN 握手**测试并把结果落盘（阻塞，几秒到两三分钟）。
     *
     * 为什么要专门测：列表里显示的延迟是 api 域名的 TCP 连接时间，跟这个节点
     * 能不能握手、握手多久无关。2026-11-01 真机：显示 193~214ms 的三个美国节点
     * 全部连不上，而 JP/KR 节点多的国家能连上 —— 只有真握手能分辨。
     *
     * 必须在 IO 线程调用；引擎侧并发 6，单个节点最多 10 秒（100 个最坏约 3 分钟）。
     */
    fun testOpenVpnNodes(context: Context, ids: List<String>): List<NodeProbeResult>? {
        if (ids.isEmpty()) return emptyList()
        // 订阅模式下握手测速也经订阅节点前置，与用户随后连接走的链路一致。
        // 提到函数级：下面写探测结果时要用它决定存到哪条链路的键下。
        val subMode = runCatching { SettingsStore.load(context).isSubscription }.getOrDefault(false)
        val raw = try {
            engineOrCreate(context).testOpenVPNNodes(ids.joinToString(","), subMode)
        } catch (t: Throwable) {
            note("[ui] 握手测速调用失败：${t.message}")
            return emptyList()
        }
        val out = ArrayList<NodeProbeResult>(ids.size)
        var stopped = false
        try {
            val o = JSONObject(raw)
            if (!o.optBoolean("ok", false)) {
                note("[ui] 握手测速失败：${o.optString("error", "未知原因")}")
                return emptyList()
            }
            // 引擎预检把名单全摘了（当前出口在用）：不是失败，界面要能区分，
            // 不能再渲染成「引擎忙或调用失败」（2026-12-27 真机发现）。
            if (o.optBoolean("skipped", false)) {
                // 0.2.238：提示里显示**实际在用**的出口（引擎回传的成功胜出节点），
                // 不再让用户以为是用的是点选的首选。
                val exit = o.optString("exit").trim()
                if (exit.isNotEmpty()) {
                    note("[ui] 当前出口在用（$exit），本轮测速已跳过（先断开或换一个出口再测）")
                } else {
                    note("[ui] 当前出口在用，本轮测速已跳过（先断开或换一个出口再测）")
                }
                return null
            }
            stopped = o.optBoolean("stopped", false)
            val arr = o.optJSONArray("results") ?: JSONArray()
            for (i in 0 until arr.length()) {
                val r = arr.optJSONObject(i) ?: continue
                out.add(
                    NodeProbeResult(
                        id = r.optString("id"),
                        ms = r.optInt("ms", 0),
                        ok = r.optBoolean("ok", false),
                        error = r.optString("error"),
                        bps = r.optLong("bps", 0),
                        upstream = r.optBoolean("upstream", false),
                        kind = r.optString("kind"),
                    )
                )
            }
        } catch (t: Throwable) {
            note("[ui] 握手测速结果解析失败：${t.message}")
            return emptyList()
        }
        val now = System.currentTimeMillis()
        // 外层/前置链路未就绪（如订阅前置未开 UDP）属于环境未判定，不能记成节点死亡并拉黑 30 分钟。
        val toPersist = out.filter { it.ok || !it.upstream }
        NodeProbeStore.rememberAll(
            context,
            subMode,
            toPersist.map { it.id to NodeProbeStore.Probe(it.ms, it.ok, it.bps, now, it.kind) },
        )
        val ok = out.count { it.ok }
        // 「能握手」和「测到速度」分开报：用户要的是「速度 · 延迟」，
        // 只有握手没有速度的节点在界面上属于失败态，日志里也要能一眼看出来。
        val withSpeed = out.count { it.ok && it.bps > 0 }
        note(
            "[ui] 握手 + 测速完成：${out.size}/${ids.size} 个节点已测，$ok 个能握手、" +
                "$withSpeed 个测到速度" +
                if (stopped) {
                    "（本轮被停止，${ids.size - out.size} 个未测，保留原有结果）"
                } else {
                    "（结果已用于排序）"
                }
        )
        return out
    }

    /**
     * 选择出口候选节点（按尝试顺序，逗号分隔的 ID）。
     *
     * 传多个而不是一个：VPN Gate 实测只有约四成节点能完成握手，只试一个会把
     * 网络质量的随机性直接甩给用户。ids 为空表示关闭该出口。
     */
    fun setOpenVPNExit(context: Context, ids: List<String>, label: String, country: String) {
        engineOrCreate(context).setOpenVPNExit(ids.joinToString(","), label, country)
    }


    /** UI 侧记录一行日志，与引擎日志同一条流（同样落盘）。 */
    fun note(line: String) {
        appCtx?.let {
            // 「正常退出」是下次启动判断崩溃的唯一依据，被限流丢掉就永远误判。
            if (line.contains(CrashGuard.SHUTDOWN_MARK)) {
                VpnLog.appendUrgent(it, line)
            } else if (android.os.Looper.myLooper() == android.os.Looper.getMainLooper()) {
                // 0.2.238：主线程不碰磁盘 —— 入队由后台单线程按顺序写。
                VpnLog.appendAsync(it, line)
            } else {
                VpnLog.append(it, line)
            }
        }
        publishLog(line)
    }

    /**
     * 把磁盘上的日志尾部灌进环形缓冲（进程启动时调一次）。
     *
     * 已经写过日志（logRing 非空）就跳过：重复调用不会重复灌，也不会把新行冲掉。
     */
    private fun seedLogs(ctx: Context) {
        val recent = runCatching { VpnLog.readLast(ctx, LOG_KEEP) }.getOrDefault(emptyList())
        val pair = synchronized(logRingLock) {
            if (logRing.isEmpty()) {
                logRing.addAll(recent)
                // 灌回来的历史行也要有稳定 id（与 logRing 对齐）。
                repeat(recent.size) { logIdRing.addLast(nextLogId++) }
            }
            logRing.toList() to logIdRing.toList()
        }
        _state.update { it.copy(logs = pair.first, logIds = pair.second) }
    }

    /**
     * 日志行**合并发布**到界面状态。
     *
     * 为什么不能一行一次（2026-11-24 的 ANR：`Input dispatching timed out ...
     * Waited 5000ms for MotionEvent(action=DOWN)`）：
     * 一次扫描/握手会连着吐几十行（每个候选端点一行、每个节点一行），而每行原先都要做
     *   1. 复制一次最多 [LOG_KEEP] 行的列表；
     *   2. 重新解析一次 statusJSON（JNI 进 Go + JSON 反序列化）；
     *   3. 让所有读 `state.logs` 的界面重组一次 —— 设置页有几处
     *      `logs.lastOrNull { it.contains(...) }`，每行都会把整圈日志重扫一遍。
     *
     * 现在按 [LOG_FLUSH_MS] 合并：界面最多晚 120ms，**行数一行不丢**（落盘仍是
     * 逐行同步写，见 VpnLog.append，导出也读那个文件）。
     */
    private fun publishLog(line: String) {
        val needSchedule = synchronized(logRingLock) {
            logRing.addLast(line)
            logIdRing.addLast(nextLogId++)
            while (logRing.size > LOG_KEEP) {
                logRing.removeFirst()
                logIdRing.removeFirst()
            }
            if (logFlushScheduled) {
                false
            } else {
                logFlushScheduled = true
                true
            }
        }
        if (!needSchedule) return
        // Dispatchers.Default：日志行可能从 Go 的任意 goroutine 进来，不能落回主线程。
        logScope.launch {
            delay(LOG_FLUSH_MS)
            // 只快照一次（旧实现是「整表复制 + takeLast 再复制」，两倍开销）。
            val pair = synchronized(logRingLock) {
                logFlushScheduled = false
                logRing.toList() to logIdRing.toList()
            }
            _state.update { it.copy(logs = pair.first, logIds = pair.second) }
            val now = System.currentTimeMillis()
            if (now - lastLogRefreshAt >= LOG_REFRESH_THROTTLE_MS) {
                lastLogRefreshAt = now
                engine?.let { refresh(it) }
            }
        }
    }

    /**
     * 清空日志：面板 + 磁盘文件一起删。
     *
     * 这是**唯一**会删日志的入口（用户手点）。退出 App、断开重连、重新启动进程
     * 都不删 —— 闪退后重开还能看到上一条连接到底走到哪一步。
     */
    fun clearLogs() {
        appCtx?.let { VpnLog.clear(it) }
        // 环形缓冲也要清：不然清空之后 120ms 内那几行又会「复活」，
        // 用户看到的就是「点了清空还留着一截」。
        synchronized(logRingLock) {
            logRing.clear()
            logIdRing.clear()
        }
        _state.update { it.copy(logs = emptyList(), logIds = emptyList()) }
        appCtx?.let { VpnLog.append(it, "[ui] 日志已手动清空") }
    }

    /** 日志文件路径：出错时让用户直接把这个文件发出来。 */
    fun logPath(context: Context): String = VpnLog.file(context).absolutePath

    /**
     * 导出日志（分享用）：**从文件读全量**，不是读界面那一小段。
     *
     * 界面只留 [LOG_KEEP] 行（省的是每次发布的复制开销），但排查问题时前面
     * 那几十行往往才是关键 —— VpnLog 是逐行 flush 到磁盘的，一行不丢。
     * 文件读不出来（没权限/刚清空）就退回内存里的那一段，不能返回空。
     */
    fun logsText(): String {
        val fromFile = appCtx?.let { runCatching { VpnLog.readAll(it) }.getOrDefault("") }.orEmpty()
        if (fromFile.isNotBlank()) return fromFile
        return synchronized(logRingLock) { logRing.toList() }.joinToString("\n")
    }

    /** 上次 statusJSON 的原文：一模一样就不必再 merge（省一次重组）。可能从任意线程刷新。 */
    @Volatile
    private var lastStatusJSON = ""

    /** 把 Go 侧的快照读进 Compose 状态。连接过程中按秒轮询即可。 */
    fun refresh(from: Engine_? = engine) {
        val e = from ?: return
        val raw = e.statusJSON()
        // 引擎每 2 秒才更新一次采样，而首页按秒轮询：一半的调用拿到的是同一份
        // JSON，merge 出来的对象字段完全相同 —— 照样会把整页重组一次。
        // 内容没变就直接返回（审计 §3.3「2 秒轮询的连锁反应」）。
        if (raw == lastStatusJSON) return
        lastStatusJSON = raw
        _state.update { it.merge(raw) }
    }

    /**
     * 连接前预注册账号（阻塞，必须放 IO 线程）。
     *
     * 必须在 `VpnService.establish()` **之前**调用：VPN 一建立，系统 DNS 查询就被
     * 路由进还没通的隧道，`api.cloudflareclient.com` 会 `no such host`。
     */
    fun prepareAccounts(context: Context, proto: String): Boolean {
        return try {
            val o = JSONObject(engineOrCreate(context).prepareAccounts(proto))
            val ok = o.optBoolean("ok", false)
            if (!ok) note("[ui] 账号预注册失败：${o.optString("error", "未知原因")}")
            ok
        } catch (t: Throwable) {
            note("[ui] 预注册调用失败：${t.message}")
            false
        }
    }

    /**
     * 未连接时首页显示的「本机 IP」= **局域网地址**（如 192.168.5.8）。
     *
     * 以前这里显示公网出口 IP：那个数字和「出口 IP」几乎一样，用户无法用它核对
     * 「我在哪个网里」，也没法据此给同一 Wi-Fi 的设备填局域网共享地址。公网出口
     * 已经有单独一栏，不必在这里重复。
     *
     * 不发网络请求，立刻返回。
     */
    fun refreshLocalIp(context: Context) {
        val lan = LocalNetwork.ipv4(context)
        _state.update {
            it.copy(
                localIp = lan,
                localCountry = "",
            )
        }
    }
}

/** 把 StatusJSON 的输出并进当前状态；字段缺失时保留旧值，不把界面打回空白。 */
private fun VpnState.merge(raw: String): VpnState {
    val o = try {
        JSONObject(raw)
    } catch (_: Exception) {
        return this
    }
    val st = o.optString("state", state)
    return copy(
        state = st,
        // 本地 SOCKS 的真实监听地址（引擎填的）。断开后要清掉，
        // 否则界面会一直显示一个早就不存在的端口。
        socks = if (st == "connected" || st == "connecting") o.optString("socks", socks) else "",
        proto = o.optString("proto", proto),
        endpoint = o.optString("endpoint", endpoint),
        exitIp = o.optString("exitIP", exitIp),
        country = o.optString("country", country),
        message = o.optString("message", message),
        uptimeMs = o.optLong("uptimeMS", uptimeMs),
        latencyMs = o.optLong("latencyMS", latencyMs),
        upBps = o.optLong("upBps", upBps),
        downBps = o.optLong("downBps", downBps),
        upTotal = o.optLong("upBytes", upTotal),
        downTotal = o.optLong("downBytes", downTotal),
        vpnUp = o.optBoolean("vpn", vpnUp),
        needRecover = o.optBoolean("needRecover", needRecover),
        egress = o.optString("egress", egress),
        exitOrg = o.optString("exitOrg", exitOrg),
        exitType = o.optString("exitType", exitType),
        exitColo = o.optString("exitColo", exitColo),
        exitInfoState = o.optString("exitInfoState", exitInfoState),
        // 自检结论跟着会话走：断开就清空，否则首页会一直挂着上一次的判断。
        selfcheck = if (st == "connected") o.optString("selfcheck", selfcheck) else "",
        selfcheckDetail = if (st == "connected") o.optString("selfcheckDetail", selfcheckDetail) else "",
        selfUpKBps = if (st == "connected") o.optLong("selfUpKBps", selfUpKBps) else 0L,
        selfTunKBps = if (st == "connected") o.optLong("selfTunKBps", selfTunKBps) else 0L,
        selfEgressKBps = if (st == "connected") o.optLong("selfEgressKBps", selfEgressKBps) else 0L,
        selfEgressKind = if (st == "connected") o.optString("selfEgressKind", selfEgressKind) else "",
        // 泄漏标记只跟当前会话有关：断开就清空。
        egressLeak = if (st == "connected") o.optString("egressLeak", egressLeak) else "",
        exitRelayNodeId = if (st == "connected") o.optString("exitRelayNodeId", "") else "",
        exitFallback = if (st == "connected") o.optString("exitFallback", "") else "",
        // 0.2.226：账号重置 / 本地会话失效只描述「这次失败」，由引擎在每次新连接
        // 开始时清掉；这里原样读回，不在连接成功后强行清空（失败瞬间 App 要读它）。
        accountReset = o.optBoolean("accountReset", false),
        registrationFailed = o.optBoolean("registrationFailed", false),
        accountResetCount = o.optInt("accountResetCount", accountResetCount),
        localSessionFailure = o.optBoolean("localSessionFailure", false),
    )
}

/**
 * 一个 VPN Gate 候选节点。
 *
 * [cls] 是家宽/机房/未知（residential / datacenter / unknown）；[shared] 表示
 * ip-api 把它标成共享代理（电脑版实测 6/6 家宽节点都命中 PacketStream，
 * 所以它只做小标，不参与过滤 —— 用户明确要求「能用都保留」）。
 */
data class VpnGateNode(
    val id: String,
    val host: String,
    val ip: String,
    val port: Int,
    val proto: String,
    val cc: String,
    val country: String,
    val operator: String,
    val pingMs: Int,
    val speedBps: Int,
    val latencyMs: Int,
    val cls: String,
    val classSource: String,
    val shared: Boolean,
    val isp: String,
    val asn: String,
    /**
     * 这台设备上一次连上它时实测到的出口吞吐（bps，0 = 没测过）。
     *
     * 来自 [NodeSpeedStore]（6 小时过期）。它**只参与排序**：快 → 未测 → 慢，
     * 不用来决定「能不能用」—— 能用都保留是明确的产品决定。
     */
    val measuredBps: Long = 0L,
    /**
     * **真实 OpenVPN 握手**耗时（ms，0 = 没测过）。来自「测延迟」按钮，
     * 见 [NodeProbeStore]。列表里那个 `pingMs` 只是 TCP 连接时间，不代表能握手。
     */
    val handshakeMs: Int = 0,
    /** 上一次真实握手是否成功（配合 [hasProbe] 使用）。 */
    val handshakeOk: Boolean = false,
    /**
     * **这一次探测**测到的下载速度（bps；0 = 握手成功但没测出速度）。
     *
     * 与 [measuredBps] 的区别：那是「上一次连上它时」的出口速度（6 小时有效），
     * 而 [probeBps] 只代表这次「测延迟」的结果。界面把两者混用会出现
     * 「这次测速失败，却拿着旧速度配新延迟」的行，所以显示优先级是：
     * probeBps → measuredBps。
     */
    val probeBps: Long = 0L,
    /** 是否有过真实握手记录（成功或失败都算）。 */
    val hasProbe: Boolean = false,
    /**
     * 上次探测失败的性质（`no-reply` / `auth` / `retransmit` / `underlay` / 空）。
     * 只在 [hasProbe] 且 [handshakeOk] 为 false 时有意义 —— 界面用它把
     * 「测过、没应声」和「从没测过」分开（以前两种都显示「未测」）。
     */
    val probeKind: String = "",
) {
    /** 实测优先；没有实测时退回自报 ping（界面会用不同颜色标注）。 */
    val displayLatencyMs: Int get() = if (latencyMs > 0) latencyMs else pingMs
    val hasMeasuredLatency: Boolean get() = latencyMs > 0
    /** 实测速度的可读形式（没测过 = "未测"），日志用。 */
    val measuredText: String get() = if (measuredBps > 0) NodeSpeedStore.text(measuredBps) else "未测"
    val classLabel: String get() = when {
        cls == "residential" && classSource.contains("heur") -> "家宽·推断"
        cls == "residential" -> "家宽"
        cls == "datacenter" -> "机房"
        else -> "未分类"
    }
}

/** 节点排序里「真握手」的分档：通 < 没测过 < 失败。 */
private fun probeRankOf(n: VpnGateNode): Int = when {
    !n.hasProbe -> 1
    n.handshakeOk && n.probeBps > 0 -> 0
    n.handshakeOk -> 1
    else -> 2
}

private fun effectiveSpeedOf(n: VpnGateNode): Long =
    if (n.probeBps > 0) n.probeBps else n.measuredBps

/**
 * 出口线路等级：**家宽 0 < 未知 1 < 机房 2**，数值越小越优先。
 *
 * 为什么家宽优先不是「偏好」而是功能需求（用户 2026-12-10 明确）：
 *
 *  - 纯 WARP 的出口是 Cloudflare 边缘，速度快，但**风险系数高**：大量服务把它
 *    判成代理/机房 IP，风控直接拦；而且边缘位置经常不是用户想要的国家；
 *  - 机房（datacenter）节点同样容易被识别成 IDC 段；
 *  - VPN Gate 的家宽节点是别人家的宽带，出口属性最接近真实用户。
 *
 * 所以「自动挑最快」**不得**为了速度把出口从家宽降级成机房 —— 快而不可用没有意义。
 */
internal fun classRankOf(n: VpnGateNode): Int = when {
    // 「启发式判出来的家宽」只算弱证据：引擎现在只在品牌/住宅 ASN 命中时才这么标，
    // 但仍不如 ip-api / ipwho 的直接结论，按「未知」排 —— 宁可慢一点，也别让
    // 一个误标的机房占住出口（0.2.130）。
    n.cls == "residential" && n.classSource.contains("heur") -> 1
    n.cls == "residential" -> 0
    n.cls == "unknown" || n.cls == "degraded" -> 1
    else -> 2
}

internal val vpnGateNodeOrder: Comparator<VpnGateNode> =
    compareBy<VpnGateNode> { classRankOf(it) }
        .thenBy { probeRankOf(it) }
        .thenBy { NodeSpeedStore.tier(effectiveSpeedOf(it)) }
        .thenByDescending { effectiveSpeedOf(it) }
        .thenBy { if (it.hasProbe && it.handshakeOk) it.handshakeMs else 0 }
        .thenBy { if (it.hasMeasuredLatency) 0 else 1 }
        .thenBy { it.latencyMs.takeIf { l -> l > 0 } ?: it.pingMs }

/**
 * 把随包的 Psiphon 种子数据铺到 `<filesDir>/engine/psiphon/`。
 *
 * 只在 datastore 不存在时铺一次：用户自己下载/更新的列表优先。
 */
private fun seedPsiphonData(context: Context, engineDir: File) {
    val root = File(engineDir, "psiphon")
    val marker = File(root, "ca.psiphon.PsiphonTunnel.tunnel-core/datastore/psiphon.boltdb")
    if (marker.exists()) return
    runCatching {
        copyAssetDir(context, "psiphon/seed", root)
        // 标记「这是随包种子」：引擎发现 datastore 打不开时会清掉它重试，
        // 用户自己跑出来的 datastore 不会被删。
        File(root, ".seeded").writeText("1")
        EngineBridge.note("[ui] 已铺入 Psiphon 预置服务器列表（省掉首次几分钟的下载）")
    }.onFailure {
        EngineBridge.note("[ui] 铺入 Psiphon 预置数据失败（不影响使用）：${it.message}")
    }
}

/** 递归把 assets 下的一个目录/文件复制到 dest。 */
private fun copyAssetDir(context: Context, assetPath: String, dest: File) {
    val children = context.assets.list(assetPath) ?: emptyArray()
    if (children.isEmpty()) {
        dest.parentFile?.mkdirs()
        context.assets.open(assetPath).use { input ->
            dest.outputStream().use { out -> input.copyTo(out) }
        }
        return
    }
    dest.mkdirs()
    for (child in children) {
        copyAssetDir(context, "$assetPath/$child", File(dest, child))
    }
}

/** 从 assets 读一个文本文件；不存在或读失败都返回 null（不抛）。 */
private fun readAsset(context: Context, name: String): String? = try {
    context.assets.open(name).bufferedReader().use { it.readText() }
} catch (_: Exception) {
    null
}

/**
 * 一份可以直接渲染的会话快照，字段名与 Go 侧 engine.Snapshot 的 json tag 一致。
 */
data class VpnState(
    val state: String = "idle",
    val proto: String = "",
    val endpoint: String = "",
    val exitIp: String = "",
    val country: String = "",
    val message: String = "未连接",
    val uptimeMs: Long = 0L,
    val version: String = "",
    val mtu: Int = 1280,
    /** 数据面统计：延迟与上下行速率，来自 tun 设备的字节计数与隧道内探测。 */
    val latencyMs: Long = 0L,
    val upBps: Long = 0L,
    val downBps: Long = 0L,
    /** 本次会话累计流量（tun 设备字节计数）。 */
    val upTotal: Long = 0L,
    val downTotal: Long = 0L,
    /** 系统 VPN 是否真的建立（不是「隧道握手成功」）。 */
    val vpnUp: Boolean = false,
    /** 最终出口种类："" = 基础协议，"psiphon" / "openvpn" / "sub" = 叠了第二跳。 */
    val egress: String = "",
    /** 出口附加信息（订阅出口连上后经节点查询）：运营商/AS、线路类型、边缘节点。 */
    val exitOrg: String = "",
    val exitType: String = "",
    val exitColo: String = "",
    /** pending = 查询中，ok = 已拿到，failed = 三路都没查到（界面不再一直转圈）。 */
    val exitInfoState: String = "",
    /**
     * 引擎判定「这次会话已经死掉」（连续探测失败且完全没数据流动），
     * 等上层断开重连。WarpVpnService 的看门狗读它来触发自动换点重连。
     */
    val needRecover: Boolean = false,
    /** 未连接时显示的本机地址（实测），以及它的归属。 */
    val localIp: String = "",
    val localCountry: String = "",
    /** assets/account.json 是否成功载入（设置页「关于」用它说明要不要联网注册）。 */
    val accountBuiltIn: Boolean = false,
    /**
     * 本地 SOCKS5 的**实际**监听地址（引擎回的，端口可能是系统临时分配的）。
     *
     * 两种模式都有：仅代理模式是唯一入口，VPN 模式是「本地代理 / 局域网共享」
     * 的入口。空串 = 没开或没起来。
     */
    val socks: String = "",
    /**
     * 连上约 15 秒后引擎给的链路结论（[selfcheck]）：
     * ok / forward_slow / upstream_low / tunnel_slow_no_baseline / tunnel_unreachable /
     * egress_limited / both_low。
     * "" = 还没跑完（或尚未连接）。判据见 docs/kb-index.md 那三条。
     * both_low（0.2.222）= 出口与隧道都低于地板：分不清是节点波动还是转发，
     * 界面只提示「先同口径复测」，不指向任何一台机器。
     */
    val selfcheck: String = "",
    /** 结论的一句话说明（引擎给的 hint，直接用，不在界面里重写判据）。 */
    val selfcheckDetail: String = "",
    /** 自检时量到的上游吞吐（KB/s，0 = 没测到）。 */
    val selfUpKBps: Long = 0L,
    /** 自检时量到的系统隧道吞吐（KB/s，0 = 没测到）。 */
    val selfTunKBps: Long = 0L,
    /** 自检时的**出口节点**实测速度（KB/s，0 = 没有出口）。有它就别再显示上游。 */
    val selfEgressKBps: Long = 0L,
    /** 自检时的出口种类（psiphon / openvpn / sub，"" = 没有出口）。 */
    val selfEgressKind: String = "",
    /**
     * 这条连接**实际在转发的那个出口节点**的 ID（空 = 不是原生 OpenVPN 出口 / 还没确认）。
     *
     * OpenVPN 出口的三个候选（openvpn-exit / ~1 / ~2）是并行预热、谁先到用谁，
     * 点选的节点只是「打算用的那台」。测速读数必须记给真正在转发的那台，
     * 否则会给一台没转发过的机器写下读数，并按它排序（0.2.197）。
     */
    val exitRelayNodeId: String = "",
    /**
     * 出口校验失败的原因（空 = 正常）。非空表示「查回来的出口 IP 与本轮节点不一致」，
     * 也就是流量回退到了 WARP 或直连 —— 界面必须告警并断熔（0.2.135）。
     */
    val egressLeak: String = "",
    /**
     * 住宅出口没起来、引擎降级成了纯 WARP（0.2.207，非空 = 发生了降级）。
     *
     * 与 [egressLeak] 的区别：egressLeak 是「出口 IP 对不上节点」（疑似回退，
     * 多半是异常）；这个是引擎**主动**降级并且已经在日志里说清楚了。
     * 两者都要求界面告警，但文案不同：前者是「不要做敏感操作」，
     * 后者是「住宅出口未建立，本次只有 WARP」。
     */
    val exitFallback: String = "",
    /** 这次连接失败触发了本地 WARP 账号重置（0.2.226）。 */
    val accountReset: Boolean = false,
    val registrationFailed: Boolean = false,
    /** 本进程内本地 WARP 账号重置累计次数（0.2.226）。 */
    val accountResetCount: Int = 0,
    /** 这次连接失败属于本地会话/socket 故障，需要复位重建（0.2.226）。 */
    val localSessionFailure: Boolean = false,
    val logs: List<String> = emptyList(),
    /** 0.2.250：与 [logs] 一一对应的稳定行号（LazyColumn key 用，不用于显示）。 */
    val logIds: List<Long> = emptyList(),
) {
    val isConnected: Boolean get() = state == "connected"
    val isBusy: Boolean get() = state == "connecting" || state == "stopping"

    /** 界面显示哪个 IP：连上就是出口，没连就是本机。 */
    val displayIp: String get() = if (isConnected) exitIp else localIp
    val displayCountry: String get() = if (isConnected) country else localCountry
}
