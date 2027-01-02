package com.xiaohe.vpn

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.content.pm.ServiceInfo
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import androidx.core.app.NotificationCompat
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONObject

/**
 * 常驻服务：系统 VPN 与会话的主人。
 *
 * 桌面版把「守护」做成 detach 的子进程（health.go 的 spawnHealthGuard 再 spawn
 * 自己）。Android 上 os.Executable() 指向 apk 内部不可执行的路径，那套方案必须
 * 整体丢掉 —— 换成「前台 Service 持有 Engine + VpnService 建 tun」。
 *
 * 这一版的核心变化：**连接 = 真的建立系统 VPN**。之前只有进程内的 gVisor 隧道，
 * 系统 VPN 根本没起来，手机上其它应用一个字节都不走它 —— 界面显示「已连接」而
 * 状态栏没有 VPN 钥匙，就是那个状态。现在顺序是：
 *
 *   装 socket protector → VpnService.Builder.establish() → 把 fd 交给引擎
 *   → 引擎用 OS tun 做数据面 → 隧道内验证出口
 *
 * 任何一步失败都直接报错收摊，绝不留下「显示已连接但没路由」的假成功。
 */
class WarpVpnService : VpnService() {

    companion object {
        const val ACTION_CONNECT = "com.xiaohe.vpn.action.CONNECT"
        const val EXTRA_CLICK_STARTED = "clickStartedElapsedMs"
        const val ACTION_DISCONNECT = "com.xiaohe.vpn.action.DISCONNECT"
        /** 已连接时换协议：不退出前台服务，只把引擎会话换成新协议重连。 */
        const val ACTION_SWITCH_PROTO = "com.xiaohe.vpn.action.SWITCH_PROTO"
        const val EXTRA_PROTO = "proto"
        const val EXTRA_ENDPOINT = "endpoint"
        const val EXTRA_PSIPHON = "psiphon"
        const val EXTRA_OPENVPN = "openvpn"
        /** 0.2.228：本地会话失效复位后的首次恢复尝试（失败不占 3 节点名额）。 */
        const val EXTRA_LOCAL_RECOVERY = "localRecovery"
        /** 0.2.236：自动换节点重建时一次性指定首选节点。 */
        const val EXTRA_PREFER_NODE = "preferOpenVpnNodeId"
        /** 0.2.236：这次重建由后台自动换点触发，跳过启动期的 1.5 倍自动择优。 */
        const val EXTRA_AUTO_SPEED_SWITCH = "autoSpeedSwitch"

        private const val NOTIF_ID = 1001
        private const val CHANNEL_ID = "vpn-state"

        /** 隧道里用的设备地址（Cloudflare WARP 会给设备一个 172.16.0.2/32）。 */
        private const val TUN_ADDR_V4 = "172.16.0.2"
        private const val TUN_ADDR_V6 = "fd00:1:fd00:1:fd00:1:fd00:1"

        /**
         * IPv6 要求接口 MTU 至少 1280（内核 IPV6_MIN_MTU）。
         *
         * 在更小的 MTU 上 `ip addr add <v6>` 直接 EINVAL，Android 侧就是
         * `Vpn.jniSetAddresses: Cannot set address`，而且整个 establish 一起失败。
         * OpenVPN 出口（1160）与 MASQUE 走 v6 传输时（1160）都低于这条线 ——
         * 2026-11-24 真机日志里每次连接第一次 establish 必失败、白建一次 tun，
         * 根因就是它（不是「上一个接口残留了同一个地址」）。
         */
        private const val IPV6_MIN_MTU = 1280

        /**
         * Psiphon packet tunnel 的 MTU（tunnel-core 的 DEFAULT_MTU）。
         *
         * Psiphon 会往 tun 写最多 1500 字节的包，而内核会按接口 MTU 丢弃过大的包 ——
         * 接口 MTU 设 1280 时表现为「连上了、小请求通、稍微一大就断」。所以走
         * Psiphon 出口时，系统 tun 必须用它的 MTU；基础隧道在 netstack 里，
         * 不受这个值影响。
         */
        private const val PSIPHON_TUN_MTU = 1500
        /**
         * MASQUE（CONNECT-IP）的系统 tun MTU，按**传输地址族**分开。
         *
         * 每个 IP 包封装成一个 QUIC DATAGRAM：内层包 + contextID + DATAGRAM 帧头 +
         * QUIC 头 + UDP + IP。路径 MTU 决定了上限：
         *
         *   v4 路径 MTU 1500 → tun 1300，封装后约 1368，留 130 字节余量；
         *   v6 路径 MTU 1280 → tun 1160，封装后约 1228，留 50 字节余量。
         *
         * 以前一律 1200（按 v6 的最坏情况取），白白丢掉 8% 载荷 —— 在「一个包
         * 一次 syscall + 一次加密」的链路上，包数少 8% 就是实打实的 8%。Aether
         * （Rust + quiche）对应的取值是 1200…1350，同一量级。
         *
         * 引擎侧 masqueMTU() 的上限是同一组数（masqueMaxTunMTU / masqueMaxTunMTUV6），
         * 两边必须一致：内核按 Builder 的 MTU 切包，引擎按自己的 MTU 封装。
         */
        private const val MASQUE_TUN_MTU_V4 = 1300
        private const val MASQUE_TUN_MTU_V6 = 1160

        /** 当前设置下 MASQUE 该用哪个 tun MTU（v6 传输要留出 1280 的路径 MTU）。 */
        private fun masqueTunMtu(s: AppSettings): Int =
            if (s.ipv6) MASQUE_TUN_MTU_V6 else MASQUE_TUN_MTU_V4

        /**
         * WARP-in-WARP 的系统 tun MTU。
         *
         * 嵌套之后内层的每个 IP 包还要再套一层封装（`engine/warp/nest.go` 的
         * `nestedOverhead`），而外层 netstack 的 MTU 就是用户设置的那个值
         * （默认 1280）—— 内层的密文包一旦超过 1280，就被外层整包丢掉。
         *
         * 80 = 20 外层 IP + 8 外层 UDP + 16 WG 头 + 16 标签 + ≤15 载荷填充 + 余量。
         * **不能取 60**：那漏了 WG 的载荷填充（补齐到 16 的倍数），
         * 内层 1220 补到 1232 后加 60 就是 1292，照样超。
         *
         * **必须与引擎算出来的一致**：`newWGTunnel` 里 `mtu = tunMTU - nestedOverhead`。
         *
         * 真机（xhwarp-log-20261202-172949）：外层 wg 已上线、内层 13 个端点
         * 全部「握手成功、数据面不通」。握手包只有 ~150 字节能过，TLS 证书包是
         * 满尺寸，全被外层丢掉 —— 同一条链路在桌面 netstack 模式下是通的
         * （实测 10.7s 连上、出口 104.28.245.204），差别只有这一格 MTU。
         */
        private const val WWARP_NESTED_OVERHEAD = 80

        /**
         * OpenVPN 出口的系统 tun MTU。
         *
         * 服务端 tun-mtu 通常是 1500，但经 WARP 时外层 netstack MTU 只有 1280
         * （MSS 1240），一个内层包要再套 OpenVPN 头（长度 2 + opcode 1 + HMAC 20
         * + IV 16 + CBC 填充 ≤16 ≈ 55），所以内层最多 ~1185。
         *
         * 原来用 1400，每个包都被外层拆成 1240+160 两段 —— 包量和加密次数接近翻倍。
         * 现在取 1160，1 个包正好 1 个外层段。直连模式下这也是个稳妥值。
         */
        private const val OPENVPN_TUN_MTU = 1160

        /**
         * OpenVPN 出口时系统 tun 上用的**本机地址**（不是节点下发的那个）。
         *
         * 192.0.2.0/24 是 RFC 5737 的 TEST-NET-1（保留给文档），任何真实网络都不会
         * 分配，所以永远不会和物理网卡/运营商网段冲突。节点下发的 10.211.x.x 在
         * 引擎的包泵里做一对一替换（出去换源、回来换目的），对节点完全透明。
         *
         * 必须与 `engine/warp/openvpn.go` 的 `openVPNLocalSurrogate` 一致。
         */
        private const val OPENVPN_TUN_LOCAL = "192.0.2.111"

        /**
         * 订阅出口时系统 tun 的地址。
         *
         * 现在 tun 由**我们自己的 gVisor 栈**读写（tun2socks），本地地址就是它
         * 认的 172.16.0.2 —— 与普通 WARP 模式一致。mihomo 不再碰 tun
         * （它自带的 tun 在非 root Android 上必然失败）。
         */
        private const val SUB_TUN_V4 = "198.18.0.1"

        /**
         * 订阅模式的 tun MTU。
         *
         * 必须与 `subout.BuildConfig` 渲染给内核的 `tun.mtu` 一致（那里固定 1280）。
         * 两处都是「订阅链路能安全承载的最大 IP 包」：系统 tun → mihomo 出站 →
         * 节点传输（vless+ws+tls 等）→ 物理网卡，每层都有自己的包头余量。
         *
         * 只给订阅模式用：普通 WARP 模式的 MTU 由用户在设置里选（默认也是 1280），
         * 那是另一条链路（netstack 自己封装）。0.2.92 之前这里走 `s.mtu`，用户
         * 改过 MTU 设置就会与内核不一致 —— 内核按自己的值切包、接口按另一个值
         * 收，超过接口值的整包丢弃，表现为「小请求正常、下载/上传失败」。
         */
        private const val SUB_TUN_MTU = 1280

        /**
         * WARP 模式 + OpenVPN 原生出站时，交给 mihomo 的 tun 地址。
         *
         * 必须等于 `subout.BuildConfig` 写死的 `tun.inet4-address`（198.18.0.1/30）：
         * mihomo 不读 fd 上的地址，gVisor 收到「发往非自己地址」的包会直接丢弃。
         * 所以这里和订阅模式用同一套口径，只是「前置」从订阅节点换成了 WARP netstack。
         */
        private const val OPENVPN_WARP_TUN_V4 = SUB_TUN_V4

        /**
         * WARP + OpenVPN 原生出站的**出口前置** SOCKS 监听地址。
         *
         * 引擎（`connectNativeOpenVPNWARPMode`）会在它上面开一个本地 SOCKS5，
         * mihomo 的 `warp-bridge` 出站指向它 —— 所有节点与出口都经 WARP netstack
         * 拨出。端口写 0 让内核选空闲端口，避免上一个监听没收回时 bind 失败。
         *
         * 引擎侧的判据是 `tunFD > 0 && socksListen != ""`：写成 "" 会直接退回
         * 自研包泵（0.2.95 及之前就是这样，日志里 0 次原生出站）。
         */
        private const val OPENVPN_WARP_BRIDGE_LISTEN = "127.0.0.1:0"

        /** 看门狗多久看一次快照。 */
        private const val WATCHDOG_TICK_MS = 5_000L
        /** 自动重连的统计窗口与上限：5 分钟内最多 3 次。 */
        private const val RECOVER_WINDOW_MS = 5 * 60_000L
        private const val RECOVER_MAX = 3

        /**
         * 「停内核」最长等多久，超时就强制关 tun fd。
         *
         * mihomo 的 Shutdown 要等所有连接的协程收尾。订阅节点多、连接多时实测能
         * 拖到几十秒（日志停在 `Mihomo shutting down`），而系统 VPN 的 0.0.0.0/0
         * 路由在 fd 关闭前一直有效 —— 这段时间整机断网，表现就是用户说的
         * 「显示未连接，但上不了网，只能杀进程」。
         *
         * 2 秒足够正常收尾（内核对已断开的连接是立即返回的），只在真的卡住时兜底。
         */
        private const val KERNEL_STOP_WATCHDOG_MS = 2_000L

        /**
         * 一次连接最多交多少个候选给引擎。
         *
         * 引擎单轮只试 5 个，但会跳过 10 分钟内失败过的节点，所以给足 24 个才能覆盖
         * 「同国同类全挂 → 同国其他类 → 别的国家」这条阶梯，而不至于卡在同一批。
         */
        private const val OPENVPN_CANDIDATE_CAP = 24

        /**
         * 一次点击最多试几个节点（每个节点一次 connect、一次 establish）。
         *
         * 原来是「一次 connect 里引擎连试 5 个」，真机日志显示进程总是在同一次连接
         * 的第 3~5 次建立系统 VPN 之后直接消失（0.2.4 第 5 次、0.2.5 第 4 次/第 3 次）。
         * 改成一次只建一次系统 VPN，并把单次点击的上限压到 3，先把「反复 establish」
         * 这个变量摘掉；失败记忆还在（引擎侧 10 分钟），下次点击自然会换别的节点。
         */
        private const val OPENVPN_MAX_TRIES = 3

        /**
         * 本地会话失效（旧 socket 已关闭 / 网络不可达）后的自动重建重试上限（0.2.226）。
         *
         * 这种失败不算节点的账、也不消耗 3 节点名额；但必须封顶，避免系统没有网络时
         * 无限重建。超过上限就回到正常节点失败路径（消耗名额），最终仍会走到
         * OPENVPN_MAX_TRIES 并干净退出。
         */
        private const val LOCAL_FAILURE_MAX_RETRIES = 2

        /**
         * 已连接后本地失效重建前等待网络稳定的时间（0.2.227）。
         *
         * 断网恢复过渡期里物理网络刚回来、WARP 前置/中继还处于半通状态；立刻批量
         * 预热中继会把一批本来能用的节点判超时。等 2.5s 再开始重建。
         */
        private const val LOCAL_RECOVER_SETTLE_MS = 2_500L

        /**
         * 一次交给引擎多少个**同国**候选（0.2.212）。
         *
         * 引擎只把前 `1 + nativeEgressAltCount`（=3）个渲染成出口组，但它在渲染
         * **之前**会按失败记忆重排（`freshOpenVPNIDs`：10 分钟内失败过的垫到最后）。
         * 这条重排只有在「候选数 > 名额数」时才有意义 —— 原来是 3 = 3，重排等于没排。
         *
         * 真机 0.2.211（本轮日志）的代价写得很清楚：固定 US家宽01 加同国 6 个备选，
         * 三次点击的出口组**完全是同一批 3 个中继**（76.121.66.199-1212、
         * 89.187.173.169-1194、89.187.173.174-1194），它们都在失败记忆里 →
         * 每轮 11s×3 短窗 + 17s mixed-port 复核 = 45s/70s 全灭，189.8s 一无所获；
         * 而同一批里 20 分钟前刚跑通过的 64.201.104.213-1448 一次都没再被试过。
         *
         * 给满 8 个之后：引擎每轮渲染的 3 个名额都是**没失败过的**，三次点击最多
         * 覆盖 7 个不同中继，而不是同一批重放。
         *
         * 0.2.230：引擎把并行预热宽度提到 8（`1 + nativeEgressAltCount`），所以这里
         * 跟着提到 10 —— 必须仍然严格大于名额数（8），否则失败记忆的重排又排不动。
         *
         * 0.2.232：引擎并行预热宽度 8 → 16，这里跟着提到 18（仍严格大于名额数 16）。
         */
        private const val OPENVPN_GROUP_CAP = 18

        /**
         * 出口测速要下载的字节数 —— 与电脑版 `openvpnSpeedProbeBytes` 一致（512 KiB）。
         *
         * 电脑版的注释写得很清楚：通用验证那档 128 KiB 会被 TCP 慢启动主导，
         * 分不出「真的快」和「只是没卡住」。同一个下载顺带喂速度排序。
         */
        private const val OPENVPN_SPEED_PROBE_BYTES = 1024 * 1024

        /**
         * 出口测速的预热窗口：首字节之后这段时间的字节不计入吞吐。
         *
         * 跨境链路 TCP 慢启动约 1–2 个 RTT，200ms RTT 下前 500ms 只能跑出真实
         * 能力的一小部分。引擎自检（warp.measureSystemTunnelBps）用的是
         * "600ms 预热 + 1200ms 采样"，两边口径必须一致，否则同一个节点会量出
         * 442 KB/s 和 2381 KB/s 两个数（真机 2026-12-09 09:0x）。
         */
        private const val OPENVPN_SPEED_WARMUP_MS = 600L

        /**
         * 测速的整体预算。超过就按「已经收到的字节 ÷ 实际耗时」算 ——
         * 100 KB/s 的节点跑完 512 KiB 要 5s，而 14 KB/s 的要 36s：不能为了
         * 量准一个慢节点让用户干等半分钟，8s 内拿到的量已经够分档。
         */
        private const val OPENVPN_SPEED_PROBE_BUDGET_MS = 8_000L

        /**
         * 测速并发流数。
         *
         * 单流在 200ms RTT 的跨境线路上被慢启动压到几十 KB/s，读数只有真实能力的
         * 一小部分 —— 于是「自动选最快」实际是在按错误读数挑节点。4 条并发能在一
         * 两秒内打满带宽，代价是 4 × 512 KiB 的流量。
         */
        private const val SPEED_PROBE_STREAMS = 4

        /**
         * 速度地板：低于它换下一个中继。
         *
         * 与 [NodeSpeedStore.MIN_BPS] 是**同一个数**，必须同源：排序里的「快/慢」
         * 分档和这里「要不要换掉」讲的是同一件事，两边一旦不同就会出现
         * 「排序认为它慢、连接时却保留」这种自相矛盾的行为（0.2.9 就是这样）。
         *
         * 100 KB/s（约 0.8 Mbps）：真机实测 VPN Gate 家宽多在 50–100 KB/s，
         * 低于它的基本就是「连上了但页面在爬」。
         */
        private const val OPENVPN_MIN_BPS = NodeSpeedStore.MIN_BPS

        /**
         * 「极慢」阈值：低于它的节点等于不可用（连网页都打不开）。
         *
         * 真机 2026-12-09 10:1x（0.2.127）：OpenVPN 出口量到 **16 KB/s**，
         * 紧接着自检 `tunnel=n/a verdict=tunnel_unreachable` —— 隧道里连测速端点
         * 都连不上。而当时的逻辑是「没有实测更快的候选 → 保持当前连接（慢总比连不上强）」，
         * 于是用户被留在一个 16 KB/s 的死节点上。慢到这种程度，换才是对的。
         */
        private const val OPENVPN_DEAD_BPS = 32L * 1024

        /**
         * 等一次连接出结果的上限。
         *
         * 以前是 6 分钟，而且超时后「交给看门狗继续观察」—— 引擎卡在
         * Psiphon 单例 / 上游验证时，界面就整整 6 分钟停在「连接中」，用户看到
         * 的就是「卡死了」：按钮没反应、日志不动、系统 VPN 图标还亮着。
         * 0.2.60 一度压到 100 秒，结果赛风「两轮上游各 60s + 建隧道」还没
         * 跑完就被强制收尾，用户看到的是「为什么停止，还有很多没完成」。
         * 现在给 200 秒：赛风引擎侧总预算 150s、单轮建隧道窗口最多 60s，加一点
         * 收敛余量；订阅出口 150s 也在范围内。「不卡死」靠每 10 秒进度日志 +
         * 点断开随时取消，而不是靠掐短预算。
         * 到点才断开引擎并由 connectLoop 走失败收尾，tun 与前台服务一起收掉。
         */
        private const val CONNECT_OUTCOME_TIMEOUT_MS = 200_000L
    }

    private var tunFd = -1

    /**
     * 系统 tun 的唯一持有者。
     *
     * 2026-11-03 之前是 `pfd.detachFd()` 把裸 fd 交给 Go，由 Go 关；真机上换点几次
     * 之后稳定 SIGABRT：
     *
     *   fdsan: failed to exchange ownership of file descriptor: fd 193 is owned by
     *   unique_fd 0x..., was expected to be unowned
     *
     * 也就是同一个 fd 被两边各记了一份所有权。现在反过来：**ParcelFileDescriptor
     * 自己持有、自己关闭**（[closeTun]），引擎只借用读写、绝不 close（见
     * engine/warp/pktfile_android.go）。Java 层 catch 不到 native abort，所以这
     * 类问题只能从所有权上根治，不能靠 try/catch。
     */
    private var tunPfd: ParcelFileDescriptor? = null

    /**
     * 保护 [tunPfd] / [tunFd] 的读写。
     *
     * 建 tun 的路径有两条：主线程（普通连接）和 Go 的连接 goroutine
     * （Psiphon/OpenVPN 的 TunProvider 回调）；关 tun 的路径也有多条
     * （断开、失败收尾、看门狗重连、取消）。以前两边都能同时读写这两个字段：
     * 同一个 PFD 被 close 两次就是 fdsan 的
     * `failed to exchange ownership of file descriptor ... was expected to be unowned`，
     * Java 层 catch 不到、直接 SIGABRT。加锁后「取走 pfd」是原子的，只有一个
     * 线程能拿到非 null 的引用去 close。
     */
    private val tunLock = Any()

    /**
     * 清理用的进程级作用域：**不随服务 onDestroy 取消**。
     *
     * mihomo 的 Shutdown 会等上百个节点的连接收尾，在主线程等就是 ANR/闪退
     * （真机 2026-11-14：点断开后日志停在 `Mihomo shutting down`，进程直接没了）。
     * 所以断开/失败路径把「停内核 → 关 fd」放这里跑，顺序仍然是先停内核再关 fd
     * （sing-tun 对着已关闭的 fd 读写会刷一串 "use of closed file"）。
     */
    private val cleanupScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    /**
     * 出口泄漏的**持续**监控（0.2.138）。
     *
     * 0.2.135 只在连接流程里查了一次 `egressLeak`，而它是**异步**写进快照的
     * （markNativeEgressReady 里查完出口信息才写）—— 查的那一刻通常还是空，
     * 于是「节点是日本、出口是中国电信」的连接照样活下来。
     * 真机 2026-12-11 08:2x 就是这样：`出口 IP 已补全：116.18.91.65 (CN) Chinanet`，
     * 界面显示「已连接 · JP家宽26」。
     *
     * 现在改成订阅状态流：一旦非空，立刻断开。
     */
    private var leakWatchJob: Job? = null

    /** 0.2.248：出口泄漏定性为「中继 GeoIP 漂移」后的跳过节点 / 重建任务。 */
    private var leakSwitchJob: Job? = null

    /**
     * 0.2.236 已连接后的周期性自动换点。
     *
     * 与连接协程分开：连接成功后 connectLoop 已经返回，不能把连接 Job 一直挂着，
     * 否则看门狗会认为「连接还在跑」而无法处理出口健康告警。这个任务只负责测速
     * 与决策，真正切换仍调用 startConnect/现有重建流程。
     */
    private var autoSpeedJob: Job? = null
    private var autoSpeedSwitchJob: Job? = null
    private var autoSpeedGeneration = -1L
    /** 0.2.240：连接后测速/按速选点的后台协程（可被新连接或断开取消）。 */
    private var postConnectSpeedJob: Job? = null
    /** 0.2.241：本地凭据已有时与建 tun 并行的预注册任务（connect 前会 join）。 */
    private var pendingPrepareJob: Job? = null
    /** 0.2.240：一次连接周期内按速换点的次数与择优记忆（用户点击时清零）。 */
    private var speedAssessSwitches = 0
    private var speedAssessBestBps = 0L
    private var speedAssessBestNodeId = ""
    private var speedAssessReverted = false
    /** 正在测速/探测候选时，看门狗先不抢着重连（最多等本轮测速结束）。 */
    @Volatile
    private var autoSpeedProbeActive = false

    /**
     * 本次会话是否已经因「出口回退」熔断过（0.2.164）。
     *
     * 0.2.163 真机日志里同一条回退把收尾跑了两遍：
     *
     *	[vpn] 出口校验失败，已断熔（持续监控）：出口 IP … 与节点 … 不一致
     *	[vpn] 出口回退（…）：为避免暴露真实出口，已断开连接；关闭系统 VPN
     *	[vpn] 出口校验失败，已断熔（持续监控）：出口 IP … 与节点 … 不一致   ← 又来一次
     *	[vpn] 出口回退（…）：为避免暴露真实出口，已断开连接；关闭系统 VPN
     *	[engine] Disconnect: session: 状态 stopping 不能转到 stopping
     *	[engine] 状态收敛失败: session: 状态 idle 不能转到 idle
     *
     * 两个入口都会碰它：连上时同步查一次（`egressLeak`），持续监控再收一次
     * 状态流。而 teardown 是异步的：第一遍还在收尾时 state 仍是 connected，
     * 第二遍于是又跑了一次收尾 —— 状态机就打出那两句「不能转到」。
     *
     * 幂等收尾本身没错，错的是重复触发；这里用一个只置不清的闩锁挡住，
     * 下一次连接开始时（[allowTunEstablish] 之前）由 startLeakWatch 复位。
     */
    private val egressFused = java.util.concurrent.atomic.AtomicBoolean(false)

    /**
     * 收尾是否已经开始。
     *
     * [onRevoke] 和 [onDestroy] 在系统撤销授权时**都会**被调用，真机日志里
     * `[app] 正常退出…` 每次成对出现两遍。重复跑一遍 disconnect/closeTun 本身
     * 无害（都幂等），但会重复写「正常退出」标记 —— 那是 CrashGuard 判断
     * 上次是否正常结束的唯一依据，不该被写两次。
     */
    private var shuttingDown = false

    /**
     * 关闭系统 tun（幂等）。只有这里关 —— 引擎侧一律不关。
     *
     * [sync] = true：建新 tun 之前调用，必须等旧 fd 真正关掉（否则旧接口还占着
     * 地址，新的 establish 会 `Cannot set address`）。换 tun 频率低，可以等。
     * [sync] = false：断开/失败/取消路径，主线程不能等内核 Shutdown（ANR）。
     */
    private fun closeTun(sync: Boolean = false) {
        val engine = EngineBridge.peek()
        val p = synchronized(tunLock) {
            val cur = tunPfd
            tunPfd = null
            tunFd = -1
            cur
        } ?: return
        val stopKernel = {
            engine?.let { e ->
                runCatching { e.stopSubExit() }
                // 会话状态也要收回去，否则断开后首页还显示「已连接」。
                runCatching { e.markSubExitStopped() }
            }
        }
        if (sync) {
            stopKernel()
            runCatching { p.close() }
        } else {
            cleanupScope.launch {
                // 顺序仍然是「先停内核、再关 fd」（sing-tun 对着已关闭的 fd 读会刷
                // 一串 "use of closed file"），但**绝不能让 fd 等停内核等到天荒地老**。
                //
                // 真机现场（2026-11-29，用户报「点断开/连接失败后显示未连接，但上
                // 不了网，只能杀进程」）：mihomo 的 Shutdown 要等上百条订阅节点连接
                // 收尾，日志停在 `Mihomo shutting down` 之后几十秒都收不完；而
                // p.close() 排在它后面 —— fd 一直没关，系统 VPN 的 0.0.0.0/0 路由
                // 还在，包全被塞进这个没有读者的 tun，整机断网。
                //
                // 看门狗兜底：超过 KERNEL_STOP_WATCHDOG_MS 还没停完就强制关 fd。
                // 正常情况（内核几毫秒就放手）它根本不会触发，所以平时没有日志噪音。
                val watchdog = launch {
                    delay(KERNEL_STOP_WATCHDOG_MS)
                    EngineBridge.note(
                        "[vpn] 停内核超过 ${KERNEL_STOP_WATCHDOG_MS}ms 仍未完成，" +
                            "强制关闭 tun fd（否则系统 VPN 残留会让整机断网）"
                    )
                    // close() 幂等：这里关掉后下面那次就是空操作。
                    runCatching { p.close() }
                }
                try {
                    stopKernel()
                } finally {
                    watchdog.cancel()
                    runCatching { p.close() }
                }
            }
        }
    }

    /**
     * 本次进程里第几次为 OpenVPN 出口 establish。
     *
     * 2026-11-01 真机就是死在这里：日志停在「第 5 次建立系统 VPN 成功」之后、
     * 出口验证之前，进程直接没了。次数要写进日志才能看出「是不是反复 establish
     * 把进程搞死的」—— 同一次连接里每换一个节点就会重新 establish 一次。
     */
    private var tunEstablishCount = 0

    /** 自动重连用的协程作用域（随服务销毁回收）。 */
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private var watchdog: Job? = null

    /**
     * 当前这一轮「拨号 + 出口测速/换点」的协程。
     *
     * 必须单独持有句柄：`e.connect()` 是异步的（Engine.Connect 起 goroutine 就
     * 返回），所以连接流程本身是个长任务；用户点断开或看门狗重连时，要把上一轮
     * 还在等结果的协程取消掉，否则它会接着把刚断开的东西又连回去。
     */
    private var connectJob: Job? = null

    /**
     * 订阅出口那一轮（与 [connectJob] 指向同一个 Job，单独持有便于串行等待）。
     *
     * `startSubExit` 是 gomobile 的阻塞调用，取消协程停不下来。两轮并发会各起
     * 一个 mihomo 抢同一个 tun（真机日志：fd 217 与 fd 211 两个 Tun adapter
     * 同时存在，DoH 全部超时）。所以新一轮必须等旧一轮真正返回。
     */
    private var subExitJob: Job? = null

    /**
     * 本轮连接的「代数」。每次 [startConnect] 都 +1；断开、热切换、看门狗重连也会
     * 主动 +1 让上一轮失效。
     *
     * 必须有这个：Psiphon / OpenVPN 是「上游就绪后由 Go 回调建系统 VPN」的两段式，
     * 用户点断开时 Go 那条 goroutine 还在跑。旧代码只打印「连接已取消」就 return，
     * 结果回调随后照样 establish()，tun fd 和状态栏 VPN 图标全留下来（真机日志
     * 2026-11-14：`连接已取消` 之后紧跟 `系统 VPN 已启用 tun fd=225`）。
     * 用代数区分「这一轮的收尾」和「新一轮已经开始」，避免旧协程把新连接杀掉。
     */
    @Volatile
    private var connectGeneration = 0L

    /**
     * 是否允许 Go 侧的 TunProvider 回调建系统 VPN。
     *
     * 取消/失败/断开后必须置 false：回调发生在别的线程，光取消协程拦不住它。
     * 这也是 fd 反复 establish、fdsan SIGABRT 的温床。
     */
    @Volatile
    private var allowTunEstablish = false

    /**
     * 「连接前预注册账号」那一轮协程。
     *
     * 它跑在 connectJob 之前（账号必须先于建 tun 注册），所以不能只取消
     * connectJob：连点两次时两个 prepareAccounts 会并发打注册接口，后一个
     * startConnect 又会覆盖前一个的代数。必须单独持有并取消。
     */
    private var prepareJob: Job? = null

    /** 让上一轮连接立即失效（取消协程、禁止再建 tun），用于断开/热切换/重连前。 */
    private fun invalidateConnect(cancelJob: Boolean = true) {
        connectGeneration++
        allowTunEstablish = false
        // 0.2.248：泄漏监控与「跳过漂移节点重建」都属于上一轮会话，必须一起停。
        // 真机 0.2.247 在**没有重建 tun** 的情况下连打三次一模一样的断熔（同一节点
        // 同一出口 IP）—— 就是旧 collector 还活着、在新会话里继续按旧 egressLeak
        // 下结论。原先 stopLeakWatch() 全仓库 0 处调用。
        stopLeakWatch()
        leakSwitchJob?.cancel()
        leakSwitchJob = null
        prepareJob?.cancel()
        prepareJob = null
        autoSpeedJob?.cancel()
        autoSpeedJob = null
        autoSpeedGeneration = -1L
        autoSpeedSwitchJob?.cancel()
        autoSpeedSwitchJob = null
        postConnectSpeedJob?.cancel()
        postConnectSpeedJob = null
        pendingPrepareJob?.cancel()
        pendingPrepareJob = null
        if (cancelJob) {
            connectJob?.cancel()
            connectJob = null
        }
    }

    private fun ConnectClickTiming?.finishClick(success: Boolean = false, cancelled: Boolean = false) {
        this?.finish(android.os.SystemClock.elapsedRealtime(), success, cancelled)?.let { EngineBridge.note(it) }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // 只有「进程里还没有引擎」才可能是全新进程（例如系统重新拉起前台服务）：
        // 这种情况补一条启动标记，否则闪退后重开只剩断掉的日志，看不出边界。
        if (EngineBridge.peek() == null) CrashGuard.markStart(this, "Service")
        when (intent?.action) {
            ACTION_DISCONNECT -> {
                shutdown()
                return START_NOT_STICKY
            }
            ACTION_CONNECT -> {
                val now = android.os.SystemClock.elapsedRealtime()
                val started = intent.getLongExtra(EXTRA_CLICK_STARTED, now).takeIf { it in 1L..now } ?: now
                val click = ConnectClickTiming(started)
                startForegroundSafely(getString(R.string.notif_connecting))
                startWatchdog()
                // **复位「正在收尾」标记**（0.2.100）。
                //
                // shuttingDown 是一次性的：shutdown() 里置 true，之后**再也不会清**。
                // 正常路径下服务会被 stopSelf() 销毁、下次是全新实例，所以看不出问题。
                // 但 stopSelf() 不保证立刻销毁：如果紧接着又来一条
                // startForegroundService（用户点完断开马上又点连接，或者系统把服务
                // 重新拉起），Android 会**复用同一个实例** —— 此时 shuttingDown 仍是
                // true，用户之后点断开时 shutdown() 在第一行就 return，
                // 表现就是「点断开完全没反应」，连点几次之后只能杀进程。
                // 真机反馈（2026-12-02）：「点击连接进行断开，没有任何反应，
                // 多次点击之后软件就闪退，像卡死了一样」。
                if (shuttingDown) {
                    shuttingDown = false
                    EngineBridge.note("[vpn] 上一次收尾未完成，已复位（本次重新连接）")
                }
                // 连点两次会进来两条 ACTION_CONNECT：先让上一轮失效，否则两个
                // prepareAccounts/connect 协程会同时跑，抢同一个 tun / 状态机。
                invalidateConnect()
                if (!intent.getBooleanExtra(EXTRA_AUTO_SPEED_SWITCH, false)) {
                    // 0.2.240：新的用户点击重置连接后按速换点的计数与择优记忆。
                    speedAssessSwitches = 0
                    speedAssessBestBps = 0L
                    speedAssessBestNodeId = ""
                    speedAssessReverted = false
                }
                val settings = SettingsStore.load(this)
                val proto = intent.getStringExtra(EXTRA_PROTO) ?: settings.proto
                // 账号必须在建 tun **之前**注册好：系统 VPN 一建立，DNS 查询就被
                // 路由进还没通的隧道，注册域名会解析失败（真机日志里 MASQUE 就卡
                // 在这一步：lookup api.cloudflareclient.com: no such host）。
                prepareJob = scope.launch {
                    if (settings.isSubscription) {
                        click.prepared(android.os.SystemClock.elapsedRealtime())
                        startConnect(intent, click)
                        return@launch
                    }
                    if (hasLocalAccountCredentials(proto)) {
                        // 0.2.241（审计 P1）：已有有效本地凭据时，预注册（本地读取 +
                        // 加载前置专用账号）与建 tun 并行，不再先串行等它完成
                        // （真机首连冷启 预注册 1369ms）。预注册完成前 connectLoop 不会
                        // 发 e.connect（见 connectLoop 开头的 join）。
                        pendingPrepareJob = scope.launch(Dispatchers.IO) {
                            val ok = EngineBridge.prepareAccounts(this@WarpVpnService, proto)
                            if (!ok) EngineBridge.note("[vpn] 后台预注册失败（连接时由引擎再试）")
                        }
                        click.prepared(android.os.SystemClock.elapsedRealtime())
                        startConnect(intent, click)
                        return@launch
                    }
                    val ready = withContext(Dispatchers.IO) {
                        EngineBridge.prepareAccounts(this@WarpVpnService, proto)
                    }
                    if (!ready) {
                        click.finishClick()
                        teardownAfterFailure("账号预注册失败，本次连接结束，不换节点重复注册")
                        return@launch
                    }
                    click.prepared(android.os.SystemClock.elapsedRealtime())
                    startConnect(intent, click)
                }.also { preparation ->
                    preparation.invokeOnCompletion { cause ->
                        if (cause != null) click.finishClick(cancelled = cause is kotlinx.coroutines.CancellationException)
                    }
                }
                return START_NOT_STICKY
            }
            ACTION_SWITCH_PROTO -> {
                // 热切换：服务不退出、通知不重建，只换引擎里那条隧道。
                startForegroundSafely(getString(R.string.notif_connecting))
                // 与 ACTION_CONNECT 同一件事：收尾标记必须复位，否则下一次
                // 「点断开」会被 shutdown() 的第一行吃掉（见那边的说明）。
                shuttingDown = false
                switchProto(intent)
                return START_NOT_STICKY
            }
            else -> {
                // 没有任何指令就进来了（例如系统重建服务）：绝不擅自建立 VPN。
                // 建 VPN 必须是用户点出来的动作，这也是 START_NOT_STICKY 的理由。
                EngineBridge.note("[vpn] 收到空指令，未做任何事")
                return START_NOT_STICKY
            }
        }
    }

    /**
     * 协议热切换。
     *
     * 安卓没有「换一条隧道但系统 VPN 不动」的接口 —— 协议变了就必须重建 tun
     * （MASQUE 用 1300 的 MTU、Psiphon 用 1500、其它用设置里的值）。所以这里的
     * 「热」是指：**服务不退出、通知不重建、用户不用先点断开**，只把引擎里的
     * 会话换掉，再用新协议连一次。整个过程约 1–3 秒。
     */
    private fun switchProto(intent: Intent) {
        val e = EngineBridge.peek()
        if (e == null) {
            scope.launch { startConnect(intent) }
            return
        }
        val target = intent.getStringExtra(EXTRA_PROTO) ?: SettingsStore.load(this).proto
        EngineBridge.note("[vpn] 协议热切换 → $target")
        invalidateConnect()
        runCatching { e.disconnect() }
        runCatching { e.setVPNState(false) }
        EngineBridge.refresh(e)
        scope.launch {
            // 等状态机回到 idle（最多 3 秒）；startConnect 内部还有一次 awaitIdle 兜底。
            val deadline = System.currentTimeMillis() + 3000
            while (System.currentTimeMillis() < deadline) {
                EngineBridge.refresh(e)
                val st = EngineBridge.state.value.state
                if (st == "idle" || st == "error") break
                delay(100)
            }
            startConnect(intent)
        }
    }

    // 仅真实点击携带 click；热切换及看门狗重建不能冒充下一次点击。
    //
    // 0.2.241（审计 P0）：建 tun（establishTun）+ e.set*() + refresh 原来在主线程
    // 同步跑（真机 退出重连 建tun等 1986ms）。整段移到 IO；调用方只保留
    // startForegroundSafely()（在 onStartCommand / switchProto 里）。
    private suspend fun startConnect(intent: Intent?, click: ConnectClickTiming? = null) {
        withContext(Dispatchers.IO) { startConnectBlocking(intent, click) }
    }

    private fun startConnectBlocking(intent: Intent?, click: ConnectClickTiming? = null) {
        val e = EngineBridge.engineOrCreate(this)
        val s = SettingsStore.load(this)
        // 本轮代数：所有异步收尾（取消、异常、订阅出口）都要带上它，
        // 只有「还是当前这一轮」才有权关 tun / 停服务。
        val generation = ++connectGeneration
        allowTunEstablish = true
        autoSpeedJob?.cancel()
        autoSpeedJob = null
        autoSpeedGeneration = -1L
        val preferNodeId = intent?.getStringExtra(EXTRA_PREFER_NODE)?.trim().orEmpty()
        val autoSpeedSwitch = intent?.getBooleanExtra(EXTRA_AUTO_SPEED_SWITCH, false) == true
        // 正在跑节点测速 / 刷新节点时先停掉：它们会临时把引擎的全局 tunFD 清 0
        // 再恢复，与本轮建链并发就会互相覆盖（表现：握手成功但数据面不通）。
        runCatching { e.cancelLongTask() }

        // 坑：getBooleanExtra 返回的是**非空** Boolean —— intent 没带这个 extra 时
        // 它给的是默认值 false，`?: s.psiphon` 这两条分支永远不会走到 Elvis 后面，
        // 结果就是「Psiphon 出口」开关开了也一直是 false（开关看起来完全无效）。
        // 必须用 hasExtra 区分「intent 没带」（退回本地设置）与「intent 明确说是
        // false」（用户刚关掉）。proto 用 getStringExtra 是可空的，本没这个坑，
        // 但保持同一种写法，免得以后再踩。
        val proto = if (intent?.hasExtra(EXTRA_PROTO) == true) {
            intent.getStringExtra(EXTRA_PROTO) ?: s.proto
        } else {
            s.proto
        }
        val psiphon = if (intent?.hasExtra(EXTRA_PSIPHON) == true) {
            intent.getBooleanExtra(EXTRA_PSIPHON, false)
        } else {
            s.psiphon
        }
        val openvpn = if (intent?.hasExtra(EXTRA_OPENVPN) == true) {
            intent.getBooleanExtra(EXTRA_OPENVPN, false)
        } else {
            s.openvpn
        }
        EngineBridge.note(
            "[vpn] 本次连接：协议=$proto，Psiphon 出口=$psiphon，OpenVPN 出口=$openvpn"
        )

        // 1) 先装 socket 排除器，必须在 establish 之前：系统 VPN 一建立，
        //    隧道自己发往 Cloudflare 的 UDP 就会被自己的 VPN 抓回去，
        //    握手包出不去，表现是「已连接但打不开网页」。
        //    OpenVPN 模式同样需要：它的外层连接跑在 WARP netstack 里，
        //    那些 socket 必须在系统 VPN 建起来之前就被排除。
        EngineBridge.installProtector(this, this)

        if (s.isProxyMode) {
            // 2) 仅代理：**不建系统 VPN**。tun fd 传 0，引擎退成 netstack，并把
            //    本地 SOCKS5 开在设置里的地址上（0.0.0.0 = 允许局域网访问）。
            e.setTunFD(0)
            e.setVPNState(false)
            e.setTimeout(s.timeoutSec.toLong())
            e.setSocksListen(s.proxyListenAddr())
            EngineBridge.note("[vpn] 代理模式：监听 ${s.proxyListenAddr()}，不建立系统 VPN")
            EngineBridge.refresh(e)
        } else if (s.isSubscription && psiphon) {
            // 2) 订阅模式 + 赛风：mihomo 接管系统 tun（BypassCN / fake-ip / 去 QUIC / 多节点管理），
            //    Psiphon 作为本地多隧道 SOCKS5 池（TunnelPoolSize=3, SSHChannelWindowSize=128）挂在出口，
            //    与电脑版同一结构。
            val fd = establishTunForMihomo(s, proto)
            if (fd < 0) {
                click.finishClick()
                EngineBridge.note("[vpn] 系统 VPN 建立失败（未授权或被系统拒绝），已中止连接")
                e.setVPNState(false)
                EngineBridge.refresh(e)
                stopForegroundCompat()
                stopSelf()
                return
            }
            e.setTunFD(fd.toLong())
            e.setVPNState(true)
            e.setTimeout(s.timeoutSec.toLong())
            e.setSocksListen("")
            EngineBridge.installTunProvider(this, null)
            EngineBridge.note(
                "[vpn] 订阅模式 + 赛风：mihomo 接管 tun（fd=$fd），赛风多隧道 SOCKS 池出站"
            )
            EngineBridge.refresh(e)
        } else if (s.isSubscription && openvpn) {
            // 2) 订阅模式 + OpenVPN（0.2.92 起走 mihomo 原生 openvpn 出站）：
            //    **tun 由内核接管，所以必须在这里提前建**。
            //
            //    老路径（自研包泵）不能提前建，因为 OpenVPN 是路由式隧道：服务端
            //    按它 PUSH_REPLY 下发的 ifconfig 地址（10.x.x.x/24）回程，用别的
            //    地址建 tun 会让回程包死在服务端路由里。地址只有握手之后才知道，
            //    所以老路径要等 TunProvider 回调再建。
            //
            //    原生出站把这件事收进内核了：它自己 newIPStack(push.Prefixes, mtu)
            //    在进程内实现服务端下发的地址，**完全不依赖系统 tun 的 ifconfig**。
            //    系统 tun 只是「把 App 的包喂给 mihomo」的入口，地址用订阅模式的
            //    198.18.0.1/30 即可 —— 与纯节点订阅模式完全一样。
            //    这样也免掉了「先握手、再要求系统建 tun」这一轮往返。
            val fd = establishTun(s, false, proto, forMihomo = true)
            if (fd < 0) {
                click.finishClick()
                EngineBridge.note("[vpn] 系统 VPN 建立失败（未授权或被系统拒绝），已中止连接")
                e.setVPNState(false)
                EngineBridge.refresh(e)
                stopForegroundCompat()
                stopSelf()
                return
            }
            e.setTunFD(fd.toLong())
            e.setVPNState(true)
            e.setTimeout(s.timeoutSec.toLong())
            e.setSocksListen("")
            // OpenVPN 出站不需要 TunProvider：它不向系统要网卡。显式清掉，
            // 避免上一轮（老路径或赛风）留下的回调被误用。
            EngineBridge.installTunProvider(this, null)
            EngineBridge.note(
                "[vpn] 订阅模式 + OpenVPN：mihomo 原生出站接管 tun（fd=$fd），" +
                    "出口自带握手/保活/自动重连"
            )
            EngineBridge.refresh(e)
        } else if (psiphon) {
            // 2) Psiphon 出口：同样**不提前建 tun**。
            //
            // 以前这里是提前 establish 的，结果上游 WARP 的 UDP 在「系统 VPN 刚
            // 建立」的窗口里被丢：真机日志 14 个端点全是「握手成功、数据面不通」，
            // 同一时刻 OpenVPN 出口用同一条 awg 上游却是通的 —— 差别只有建 tun 的
            // 时机。现在改成上游就绪后由 psiphonTunProvider 回调建 tun。
            e.setTunFD(0)
            e.setVPNState(false)
            e.setTimeout(s.timeoutSec.toLong())
            // 本地代理 / 局域网共享：Psiphon 自己的 SOCKS 只绑回环，引擎会在
            // 出口就绪后另开一个面向用户的监听（链式经 Psiphon）。以前这里是
            // 直接写 ""，等于在 Psiphon 出口下彻底关掉了这个功能。
            e.setSocksListen(if (s.localProxy || s.proxyLan) s.proxyListenAddr() else "")
            EngineBridge.installTunProvider(this, psiphonTunProvider)
            EngineBridge.note("[vpn] Psiphon 出口：先建上游，就绪后再建系统 VPN")
            EngineBridge.refresh(e)
        } else if (openvpn && !s.isSubscription) {
            // 2) WARP 模式 + OpenVPN 出口（0.2.96 起与订阅模式一样走 mihomo 原生出站）。
            //
            //    **这里以前是 setTunFD(0)：那是自研包泵时代的前提。**
            //    老路径不能提前建 tun，因为 OpenVPN 是路由式隧道：服务端按
            //    PUSH_REPLY 下发的 ifconfig 地址（10.x.x.x/24）回程，用 WARP 的
            //    172.16.0.2 建 tun 会让回程包死在服务端路由里。
            //
            //    原生出站把这件事收进内核了（它自己 newIPStack(push.Prefixes, mtu)
            //    在进程内实现服务端下发的地址，完全不依赖系统 tun 的 ifconfig），
            //    系统 tun 只是「把 App 的包喂给 mihomo」的入口。
            //
            //    但 0.2.93 只改了引擎侧，这里仍是 setTunFD(0) → 引擎拿不到 fd，
            //    `connectOpenVPN` 的 `tunFD > 0 && socksListen != ""` 判据不成立，
            //    于是**永远退回自研包泵**。真机日志（2026-12-01 003553）的证据：
            //    9 次「数据面地址替换：tun 192.0.2.111 ↔ 节点 10.211.1.x」、
            //    0 次「原生出站」。用户反复反馈的「OpenVPN 出口速度很慢」
            //    （实测 339 / 333 / 745 / 245 / 83 / 281 / 290 / 256 KB/s，
            //    几乎全在 0.1–0.3 MB/s）就是自研包泵 + gVisor 外层单流的结果。
            //
            //    tun 地址必须用 **198.18.0.1/30**（与订阅模式同一套）：
            //    mihomo 的 tun 入站写死 inet4-address 198.18.0.1/30（见
            //    subout/config.go），用 172.16.0.2 会被 gVisor 静默丢弃。
            val fd = establishTun(s, false, proto, forMihomo = true)
            if (fd < 0) {
                click.finishClick()
                EngineBridge.note("[vpn] 系统 VPN 建立失败（未授权或被系统拒绝），已中止连接")
                e.setVPNState(false)
                EngineBridge.refresh(e)
                stopForegroundCompat()
                stopSelf()
                return
            }
            e.setTunFD(fd.toLong())
            e.setVPNState(true)
            e.setTimeout(s.timeoutSec.toLong())
            // **SOCKS 监听地址在这里是出口的前置**：引擎会在它上面开一个本地
            // SOCKS5，mihomo 的 socks5 出站（warp-bridge）指向它，所有节点与出口
            // 都经 WARP netstack 拨出。写 "" 会让原生分支直接不成立。
            //
            // 用回环 + 端口 0（内核选空闲端口）：这个监听只给 warp-bridge 用，
            // 不该暴露给用户；用户要的「本地代理/局域网共享」另有一条路。
            e.setSocksListen(OPENVPN_WARP_BRIDGE_LISTEN)
            EngineBridge.installTunProvider(this, null)
            EngineBridge.note(
                "[vpn] WARP 模式 + OpenVPN：mihomo 原生出站接管 tun（fd=$fd，" +
                    "地址 $OPENVPN_WARP_TUN_V4/30），前置 SOCKS 在 $OPENVPN_WARP_BRIDGE_LISTEN"
            )
            EngineBridge.refresh(e)
        } else if (openvpn) {
            // 2) 兜底：既不是订阅也不是「WARP + OpenVPN」时仍走老路（自研包泵）。
            //
            //    这一支理论上不可达（上面两支已覆盖 openvpn 的全部组合），
            //    保留它是因为 `s.isSubscription` 与 UI 的出口开关在极端情况下
            //    可能短暂不一致；宁可退回能用的老路，也不要直接连不上。
            e.setTunFD(0)
            e.setVPNState(false)
            e.setTimeout(s.timeoutSec.toLong())
            e.setSocksListen(if (s.localProxy || s.proxyLan) s.proxyListenAddr() else "")
            EngineBridge.installTunProvider(this, openvpnTunProvider)
            EngineBridge.note("[vpn] OpenVPN 出口（老路径）：先握手拿地址，再建系统 VPN")
            EngineBridge.refresh(e)
        } else {
            // 2) 建系统 VPN。失败就明确报错，不进入连接流程。
            val fd = establishTun(s, psiphon, proto)
            if (fd < 0) {
                click.finishClick()
                EngineBridge.note("[vpn] 系统 VPN 建立失败（未授权或被系统拒绝），已中止连接")
                e.setVPNState(false)
                EngineBridge.refresh(e)
                stopForegroundCompat()
                stopSelf()
                return
            }
            // tunFd 已在 establishTun 里随 pfd 一起交接，这里不要再写一次。
            e.setTunFD(fd.toLong())
            e.setVPNState(true)
            e.setTimeout(s.timeoutSec.toLong())
            // VPN 模式默认不开本地端口（整个系统已经走隧道）；但用户想要
            // 「局域网共享」——让同一 Wi-Fi 的电脑借这条隧道 —— 就需要一个监听在
            // 局域网上的 SOCKS5 入口，所以这里按设置决定。
            val socks = if (s.localProxy || s.proxyLan) s.proxyListenAddr() else ""
            e.setSocksListen(socks)
            if (socks.isNotEmpty()) {
                EngineBridge.note("[vpn] 本地代理已开启：$socks（局域网共享入口）")
            }
            EngineBridge.note(
                "[vpn] 系统 VPN 已启用（tun fd=$fd, MTU=${tunMtuFor(proto, psiphon, s)}）"
            )
            EngineBridge.refresh(e)
        }

        // 分流规则必须在订阅模式与普通连接启动前都下发（此前放在 isSubscription return 之后，
        // 导致订阅模式始终拿不到 rulePolicy / ruleText）。
        e.setPsiphonRegion(s.exitRegion)
        e.setRules(s.rulePolicy, s.ruleText)

        // 2.5) 订阅模式：tun 已经建好，交给内嵌 mihomo 接管，不再走 connectLoop。
        //
        //     数据路径（0.2.68 起与电脑版一致，**不经 WARP 直连**）：
        //       系统 tun → mihomo → 订阅节点（mihomo 绑物理网卡直连）
        //
        //     拉订阅此刻才做：引擎的订阅请求都带 VpnService.protect（不会被自己
        //     的 tun 抓走），节点域名的 DNS 解析也走 protect（直连 1.1.1.1）。
        if (s.isSubscription) {
            // 出口（赛风 / OpenVPN）在订阅模式下照样可用：tun 由出口自己建，
            // mihomo 只当「节点前置」的 SOCKS 载体（见上面的建 VPN 分支）。
            val subEgress = when {
                psiphon -> "psiphon"
                openvpn -> "openvpn"
                else -> ""
            }
            connectJob?.cancel()
            // 先取消上一轮订阅的 Go ctx（让它尽快从阻塞调用里返回），
            // 再在新协程里 join 旧一轮。两轮并发会起两个 mihomo 抢同一个 tun。
            runCatching { e.stopSubExit() }
            val prevSubExit = subExitJob
            EngineBridge.note(
                "[subout] 订阅模式：${SubSources.parse(s.subSources).size} 个订阅源" +
                    (if (subEgress.isNotEmpty()) " + ${if (psiphon) "赛风" else "OpenVPN"} 出口" else "") +
                    (if (!s.subNodeAuto && s.subSelectedNode.isNotBlank()) "，手选节点 ${s.subSelectedNode}" else "，自动选最快")
            )
            val job = scope.launch {
                if (prevSubExit != null && prevSubExit.isActive) {
                    EngineBridge.note("[subout] 等上一轮订阅收尾…")
                    prevSubExit.join()
                }
                try {
                    // 立刻转「连接中」：拉订阅 + 启内核要十几秒，这段必须有状态反馈。
                    click?.beginRound()
                    runCatching { e.markSubExitConnecting() }
                    EngineBridge.refresh(e)
                    val iface = activeInterfaceName()
                    if (iface.isNotEmpty()) {
                        EngineBridge.note("[subout] 物理网卡 = $iface（内核直连节点绑它，避免被自己的 VPN 抓走）")
                    }
                    // 拉订阅 + 端到端验证可能要一分钟以上，全程静默
                    // 会被当成「卡死了」：每 10 秒报一次进度。
                    val progressJob = scope.launch {
                        var waited = 0
                        while (isActive) {
                            delay(10_000)
                            waited += 10
                            EngineBridge.note("[subout] 订阅模式连接中…已等待 ${waited}s（点断开可取消）")
                        }
                    }
                    val r = try {
                        withContext(Dispatchers.IO) {
                            // 第一步：准备节点。**有已测节点缓存就直接用**，不拉订阅
                            // （2026-11-28 用户：订阅导入/连接用很久，FlClash 几乎瞬间）。
                            // 引擎侧的 prepareSubNodes 会在命中缓存时直接返回本地已解析
                            // 好的完整配置（server 已是 IP），跳过「HTTP + YAML + 域名解析」。
                            val prep = runCatching { e.prepareSubNodes(s.subSources) }
                                .getOrElse { """{"ok":false,"error":"${it.message}"}""" }
                            val po = runCatching { JSONObject(prep) }.getOrNull()
                            if (po == null || !po.optBoolean("ok", false)) {
                                return@withContext "订阅模式失败：" +
                                    (po?.optString("error")?.ifBlank { null } ?: prep)
                            }
                            EngineBridge.note("[subout] ${po.optString("summary", "订阅就绪")}")
                            // 第二步：用解析好的节点启动 mihomo（直连）。
                            // 纯节点：mihomo 接管已有的 tun；带出口：mihomo 只当 SOCKS
                            // 前置（tun 由 Psiphon / OpenVPN 就绪后自己建）。
                            // tun fd 的副本由**引擎侧** dup（engine/tunfd_*.go）：
                            // mihomo 的 sing-tun 会在 Stop() 时 close 这个 fd，而
                            // 原始 fd 带 fdsan owner tag（ParcelFileDescriptor），
                            // 两边各关一次就是 2026-11-25 那次 SIGABRT。
                            // dup 必须用裸 syscall（Go 的 syscall.Dup）：dup 出来的
                            // 新号没有 owner tag，内核关它不会污染 fd 号复用。
                            // **OpenVPN 出口也把 tun 交给内核**（0.2.93 修正）。
                            //
                            // 以前这里是 `if (subEgress.isEmpty()) tunFd else 0L`，
                            // 把出口模式下的 tun 丢掉了 —— 那一刻的设计是「tun 由
                            // 出口自己建，mihomo 只当 SOCKS 前置」，也就是我们自己的
                            // 包泵那条老路：系统 tun ← 自研包泵 ← ovpn.Client ← 本地
                            // SOCKS ← mihomo ← 节点。
                            //
                            // 原生 openvpn 出站之后这条路就错了：出口是 mihomo 的
                            // 一个出站，它必须在同一个内核里、由内核的 tun 入站接流量。
                            // 传 0 会让内核不建 tun 入站，用户流量进不了 mihomo，
                            // 等于「换了原生出站却没人往它里面送包」。
                            //
                            // 原生出站带自己的 ipStack（newIPStack(push.Prefixes)），
                            // 不需要系统 tun 上有服务器下发的地址，所以这里直接给 fd 即可。
                            val subTun = tunFd.toLong()
                            val pickNode = if (s.subNodeAuto) "" else s.subSelectedNode
                            // **OpenVPN 出口必须先选节点**（2026-11-28 真机根因）。
                            //
                            // 订阅模式这条路是「一次性 return」，不经过 connectLoop ——
                            // 而 setOpenVPNExit 只写在 connectLoop 里。于是引擎的
                            // openvpnIDs 永远是空的，startSubMode 走到出口叠加时必定报
                            // 「OpenVPN 出口失败: 没有选择 OpenVPN 节点」。
                            //
                            // 日志铁证：同一次会话里用户刚测完 27 个节点、13 个能握手，
                            // 紧接着三次连接全是这一句。节点和网络都没问题，是我们根本没
                            // 把选中的节点交给引擎。
                            if (subEgress == "openvpn") {
                                // 注意：这里是 withContext 的 lambda，`this` 是 CoroutineScope，
                                // 不是 Context —— 必须写 this@WarpVpnService，否则编译不过。
                                // 节点列表只读一次盘：vpnGateNodes 要解析本地 JSON，重复调用纯浪费。
                                val ovNodes = EngineBridge.vpnGateNodes(this@WarpVpnService)
                                val ovIds = OpenVpnNodePicker.pick(this@WarpVpnService, s, ovNodes)
                                if (ovIds.isEmpty()) {
                                    return@withContext "订阅模式失败：没有可用的 OpenVPN 节点" +
                                        "（节点列表为空、地区无节点或选中节点已失效），" +
                                        "请到设置 → OpenVPN 出口里刷新或重选"
                                }
                                // 一个节点一次 establish：给引擎的候选按顺序排，
                                // 由引擎在同一个前置里换节点重试（见 connectOpenVPNWithUnderlay）。
                                val ordered = ovIds.take(OPENVPN_CANDIDATE_CAP)
                                val head = ordered.first()
                                val headLabel = OpenVpnNodePicker.slotLabel(ovNodes, head)
                                                        e.setOpenVPNExit(
                                    ordered.joinToString(",") { it.id },
                                    headLabel,
                                    head.cc,
                                )
                                EngineBridge.note(
                                    "[subout] OpenVPN 出口：候选 ${ordered.size} 个，第一个 " +
                                        "$headLabel（${head.country} ${head.ip}:${head.port}）"
                                )
                            } else {
                                // 非 OpenVPN 出口必须显式清空，否则上一轮选的节点会留着。
                                                        e.setOpenVPNExit("", "", "")
                            }
                            e.startSubMode(subTun, iface, pickNode, subEgress)
                        }
                    } finally {
                        progressJob.cancel()
                    }
                    EngineBridge.note("[subout] $r")
                    if (generation != connectGeneration) {
                        // 用户已断开/重连：这一轮的结论作废，绝不碰新会话的 tun。
                        EngineBridge.note("[subout] 本轮已被取消，丢弃订阅模式结果")
                        return@launch
                    }
                    if (!r.startsWith("订阅模式已启动")) {
                        click.finishClick()
                        runCatching { e.stopSubExit() }
                        runCatching { e.markSubExitStopped() }
                        allowTunEstablish = false
                        closeTun()
                        e.setVPNState(false)
                        EngineBridge.refresh(e)
                        stopForegroundCompat()
                        stopSelf()
                        return@launch
                    }
                    // 数据面由 mihomo 接管，不经过 Engine.connect，所以要显式把会话
                    // 置成「已连接」—— 否则首页一直停在「未连接」，看起来像按钮没反应。
                    runCatching { e.markSubExitConnected("") }
                    e.setVPNState(true)
                    EngineBridge.refresh(e)
                    if (EngineBridge.state.value.isConnected) click?.connected(android.os.SystemClock.elapsedRealtime())
                } catch (t: Throwable) {
                    EngineBridge.note("[subout] 订阅模式异常：${t.javaClass.simpleName}: ${t.message}")
                    if (generation != connectGeneration) {
                        // 断开/重连导致的 JobCancellationException 不是故障：别把
                        // 新一轮刚建好的 tun 和内核一起关掉。
                        EngineBridge.note("[subout] 本轮已被取消，不做清理（避免误伤新连接）")
                        return@launch
                    }
                    allowTunEstablish = false
                    runCatching { e.stopSubExit() }
                    runCatching { e.markSubExitStopped() }
                    closeTun()
                    e.setVPNState(false)
                    EngineBridge.refresh(e)
                    // 失败同样要收掉前台服务：否则系统 VPN 图标/通知会一直挂着。
                    updateNotification()
                    stopForegroundCompat()
                    stopSelf()
                }
                updateNotification()
            }
            subExitJob = job
            connectJob = job
            job.reportClick(click, generation)
            return
        }

        val endpointExtra = intent?.getStringExtra(EXTRA_ENDPOINT) ?: ""
        // 0.2.228：看门狗因本地会话失效重建通道时带上的标记，首次恢复尝试失败
        // 不占 3 节点名额（见 connectLoop 的 recoveryFreePending）。
        val localRecovery = intent?.getBooleanExtra(EXTRA_LOCAL_RECOVERY, false) == true

        // 3) 选出口节点 + 4) 拨号 + 5) 出口测速，放进协程里。
        //
        //    为什么必须是协程：`e.connect()` 是**异步**的（Engine.Connect 只起
        //    goroutine 就返回 nil），所以原来这里 `try { e.connect() } catch {}`
        //    永远走不到第二轮 —— 那三档「自动换下一批」其实从来没生效过。
        //    现在改成「发起 → 等结果 → 按结果决定」，顺便把「节点通了但太慢」
        //    也当成一种可轮换的结果（见 connectLoop）。
        connectJob?.cancel()
        // **必须显式给 IO**（0.2.106 卡顿修复）。
        //
        // scope 是 `SupervisorJob() + Dispatchers.Main.immediate`，以前这里没写
        // dispatcher，于是整条连接流水线都跑在主线程上：
        //   · `EngineBridge.vpnGateNodes()` 读盘 + 解析 98 个节点的 JSON；
        //   · 每 200ms 一次 `EngineBridge.refresh()`（JNI + JSON）；
        //   · 换中继/预热时一连串 JNI 调用。
        // 与此同时 Go 侧正在扫端点、握 OpenVPN，几个核都吃满 —— 主线程连一帧
        // 都画不完，系统判定输入超时：
        //   ANR「Waited 5001ms for FocusEvent(hasFocus=true)」，native 栈是
        //   ViewRootImpl.draw → ThreadedRenderer.draw → DrawFrameTask::drawFrame
        //   （等渲染线程返回）。UI 状态走 StateFlow，换成 IO 不影响任何界面更新。
        click?.dialing(android.os.SystemClock.elapsedRealtime())
        connectJob = scope.launch(Dispatchers.IO) {
            // 必须在协程里接住所有异常：gomobile 的 Java 代理在状态机拒绝时抛
            // `go.Universe$proxyerror: session: 状态 connecting 不能转到 connecting`，
            // 这是 RuntimeException，漏出去会带走整个进程（真机日志里有一整条）。
            try {
                connectLoop(
                    e, s, proto, endpointExtra, psiphon, openvpn, generation, localRecovery,
                    click, preferNodeId, autoSpeedSwitch,
                )
            } catch (c: kotlinx.coroutines.CancellationException) {
                throw c
            } catch (t: Throwable) {
                EngineBridge.note("[vpn] 连接流程异常：${t.javaClass.simpleName}: ${t.message}")
                if (generation != connectGeneration) {
                    EngineBridge.note("[vpn] 本轮已被取消，异常收尾跳过（避免误伤新连接）")
                    return@launch
                }
                // 状态机可能停在 connecting：拉回 idle，别让下一次点击也连不上。
                allowTunEstablish = false
                runCatching {
                    e.disconnect()
                    e.setVPNState(false)
                }
                EngineBridge.refresh(e)
                // 异常路径同样要把 tun 关掉，否则系统 VPN 会一直挂着。
                closeTun()
                stopForegroundCompat()
                stopSelf()
            }
            updateNotification()
        }.also { it.reportClick(click, generation) }
    }

    private fun Job.reportClick(click: ConnectClickTiming?, generation: Long) {
        if (click == null) return
        invokeOnCompletion { cause ->
            click.finishClick(
                success = cause == null && generation == connectGeneration && EngineBridge.state.value.isConnected,
                cancelled = cause is kotlinx.coroutines.CancellationException,
            )
        }
    }

    /**
     * 拨号 +（OpenVPN 出口）测速与换点。
     *
     * 这一段的规则整份来自电脑版（`connect.go` 的 openvpnSpeedProbe* /
     * openvpnMinBps / openvpnSpeedRetries，`vpngate.go` 的实测速度记忆）：
     *
     *  1. 连上之后**真下载一次**（512 KiB，最多 8s）量出口吞吐 —— 出口 IP 对了
     *     不代表能用：电脑版实测 VPN Gate 上存在「握手成功、控制通道正常、
     *     14 KB/s」的节点，旧门槛（≈11 KB/s）拦不住，用户看到的是「连上了、
     *     每个网页都在爬」；
     *  2. 低于地板就换下一个中继：只要还有没试过的同档或更好候选（优先同国、
     *     不降级），一直换到次数上限（[OPENVPN_MAX_TRIES]）；次数到顶或候选全试完
     *     才保持连接（慢总比没有强）；若上一个节点明显更好，退回它（只退一次）；
     *  3. 用户**钉死的节点不因速度换掉** —— 那是用户的选择，只报告速度；
     *  4. 每次实测都写进 [NodeSpeedStore]，下次排序「实测快的优先、慢的垫底」。
     *
     * 换点粒度是「一个节点一次 connect」：每次只把 1 个节点 id 交给引擎，
     * 所以一次连接只 establish 一次系统 VPN（见 [OPENVPN_MAX_TRIES]）。
     *
     * 为什么在 Kotlin 侧而不是引擎里：tun 是 VpnService 建的，换点必然要重新
     * establish()，只能在 Java 侧做；而「等结果」需要的是 Engine 的状态。
     */
    /**
     * 「用户取消 / 连接已作废」的统一收尾。
     *
     * 以前这里只打印一行「连接已取消」就 return，是本轮最要命的 bug：Psiphon /
     * OpenVPN 的系统 VPN 是 Go 回调在连接中途建的，取消发生时它常常已经建好，
     * 没人关 tun、没人停前台服务 —— 用户看到的就是「连失败了，VPN 图标还亮着」。
     * 现在取消与失败走同一条清理路径；只有「本轮仍是当前连接」才有权清理，
     * 防止断开后立刻重连时旧协程把新 tun 一起关掉。
     */
    private fun cleanupCancelled(generation: Long) {
        EngineBridge.note("[vpn] 连接已取消")
        if (generation != connectGeneration) {
            EngineBridge.note("[vpn] 新一轮连接已开始，只丢弃本轮结果，不动系统 VPN")
            return
        }
        allowTunEstablish = false
        EngineBridge.peek()?.let { e ->
            runCatching { e.setVPNState(false) }
            EngineBridge.refresh(e)
        }
        // Go 回调可能已经把 tun 建出来：这里统一收掉（幂等）。
        closeTun()
        updateNotification()
        stopForegroundCompat()
        stopSelf()
        EngineBridge.note("[vpn] 已关闭系统 VPN（取消/失败不留残留）")
    }

    private suspend fun connectLoop(
        e: com.xiaohe.engine.Engine_,
        s: AppSettings,
        proto: String,
        endpointExtra: String,
        psiphon: Boolean,
        openvpn: Boolean,
        generation: Long,
        localRecovery: Boolean,
        click: ConnectClickTiming?,
        preferNodeId: String = "",
        autoSpeedSwitch: Boolean = false,
    ) {
        // 0.2.241：本地凭据已有时预注册与建 tun 并行；发 connect 前等它完成。
        //
        // 0.2.247：这一等待落在「节点准备」（click.dialing → click.picked）区间里。
        // 真机 0.2.246 #1「节点准备 2247ms」而「预注册 3001ms」早已单独记过 ——
        // 对不上账的那一截就是这里；超过 200ms 单独打一行，便于核对：
        // 节点准备 ≈ joinMs + 节点准备分项（取节点/选点/写出口）。
        val joinStartNs = System.nanoTime()
        pendingPrepareJob?.join()
        val joinMs = (System.nanoTime() - joinStartNs) / 1_000_000
        pendingPrepareJob = null
        if (joinMs > 200) {
            EngineBridge.note(
                "[vpn] 节点准备：等待预热完成 ${joinMs}ms（pendingPrepareJob.join，计入节点准备）"
            )
        }
        if (!openvpn) {
            // 关的时候必须显式清空，否则上一次选中的节点会留在引擎里，下一次
            // 「关着 OpenVPN」的连接仍然走节点（最难查的那种残留）。
                e.setOpenVPNExit("", "", "")
            click?.picked(android.os.SystemClock.elapsedRealtime())
            if (!connectSafely(e, proto, endpointExtra, psiphon, s)) {
                teardownAfterFailure("引擎拒绝这次连接（状态未就绪）")
                return
            }
            // 这条路（psiphon / masque / wwarp / wg / awg）的系统 VPN 是**连接前**
            // 就建好的（见 startConnect 的第 2 步），所以失败时也必须在这里收掉：
            // 引擎只会把状态打成 error，它碰不到 tun fd（fd 归 ParcelFileDescriptor），
            // 不收的表现就是「界面显示连接失败，系统 VPN 图标却一直亮着」。
            val state = awaitConnectOutcome(e, click)
            if (state == "connected") return
            if (state == "idle" || state == "stopping") {
                cleanupCancelled(generation)
                return
            }
            teardownAfterFailure("连接失败（引擎状态 $state）")
            return
        }

        val pinnedId = s.openvpnNodeId
        // 本次点击里已经试过的节点（握手失败的、太慢的）。
        // 一次点击不再把一堆节点塞给引擎，而是「一次只试一个」：引擎拿到几个
        // 候选就会在一次 connect 里连续 establish 几次系统 VPN，而真机日志显示
        // 进程总是在同一次连接的第 3~5 次 establish 之后直接消失。
        val tried = LinkedHashSet<String>()
        var attempts = 0
        /** 因速度被指定换过去的节点（见下面 faster 的判定）。 */
        var preferId: String? = preferNodeId.takeIf { it.isNotEmpty() }
        // 0.2.240：连接后的测速/按速选点记账已移到 assessPostConnectSpeed；
        // 这里不再需要 autoPick/bestBps/revertedOnce/fastSwitchDone 这几个局部状态。
        /** 节点列表为空时自动抓取，一次连接内只补一次。 */
        var autoRefreshedNodes = false
        /** tun 收尾竞态只重试一次，避免真的反复失败时无限循环。 */
        var tunRaceRetried = false
        /** 账号重置后的一次免名额重试（0.2.226）；一次点击只给一次。 */
        var resetRetryUsed = false
        /** 本地会话失效后的重建重试次数（0.2.226）。 */
        var localRetries = 0
        /** 0.2.228：本地失效恢复过渡期的首次恢复尝试，失败不占节点名额（只免一次）。 */
        var recoveryFreePending = localRecovery
        /**
         * 本轮的系统 tun 是不是**我们自己的、交给 mihomo 的那一张**（0.2.153）。
         *
         * WARP 模式 + OpenVPN（原生出口）在 startConnect 里就 establish 了一张 tun，
         * 地址固定 198.18.0.1/30，引擎只通过 `setTunFD` 认识这个号；换中继**不需要**
         * 换 tun。而老的自研包泵路径 tunFD 是 0，tun 由 TunProvider 在握手后按服务端
         * 下发的地址重建。
         *
         * 两种路径对「这一次失败了」的收尾完全相反：原生要**留着**，老路要**关掉**。
         * 以前这里不分类、一律 closeTun(sync=true) —— 于是原生路径关掉之后没有任何人
         * 重建，接下来每一次重试都是拿已关闭的号去 dup：
         *
         *   [engine] 连接失败: 系统 tun 已失效（bad file descriptor）
         *
         * 真机 2026-12-11 21:2x（0.2.152）：第 2、3 个候选全部 2.5–12.6s 就死在这里，
         * 三个候选中真正跑完的只有第一个。
         */
        val mihomoOwnsTun = synchronized(tunLock) { tunPfd != null }

        while (true) {
            // 0.2.244（审计 P1-b）：首连「节点准备 2107ms」而 refreshMs 为 0 ——
            // 说明没走自动抓取分支。这里分三段量：取节点 / 选点 / 写出口，
            // 只在超过 200ms 时打一行，免得每轮连接都刷。
            val prepStartNs = System.nanoTime()
            var refreshMs = 0L
            var nodes = EngineBridge.vpnGateNodes(this)
            // 列表为空时**自动抓一次**，而不是直接甩一句「没有可用的节点」（0.2.127）。
            //
            // 真机 2026-12-09 09:4x：用户切换到 OpenVPN 出口后点连接，两次都是
            // 「没有可用的 OpenVPN 节点（节点列表为空…）」，而紧接着的手动刷新
            // 抓回了 98 个。列表为空是**还没抓过**（或上次抓取失败），
            // 这种情况下点连接就该自己补上，不该让用户猜要不要先刷新。
            if (nodes.isEmpty() && !autoRefreshedNodes) {
                autoRefreshedNodes = true
                EngineBridge.note("[vpn] 节点列表为空，先自动抓取一次（不用手动刷新）…")
                val refreshStartNs = System.nanoTime()
                val msg = withContext(Dispatchers.IO) {
                    EngineBridge.refreshVPNGateNodes(this@WarpVpnService)
                }
                // 0.2.243（审计 P0）：单独记下刷新节点耗时 —— 「节点准备 12168ms」
                // 里既有这一项也可能有上一轮失败，分开才能对上账。
                refreshMs = (System.nanoTime() - refreshStartNs) / 1_000_000
                click?.nodesRefreshed(refreshMs)
                EngineBridge.note("[vpn] 自动抓取：$msg")
                nodes = EngineBridge.vpnGateNodes(this)
            }
            val fetchMs = (System.nanoTime() - prepStartNs) / 1_000_000
            val measured = nodes.count { it.measuredBps > 0 }
            if (measured > 0) {
                EngineBridge.note(
                    "[vpn] 中继速度记忆：$measured 个有实测记录，排序已按实测速度优先"
                )
            }
            val pickStartNs = System.nanoTime()
            val ranked = OpenVpnNodePicker.pick(this, s, nodes)
            val pickMs = (System.nanoTime() - pickStartNs) / 1_000_000
            if (ranked.isEmpty()) {
                        e.setOpenVPNExit("", "", "")
                // 报「为什么空」，而不是把四种原因揉成一句话（0.2.127）。
                // 真机日志里那句「节点列表为空、地区无节点或选中节点已失效」，
                // 用户看不出到底该刷新、换国家、还是重选节点。
                val why = when {
                    nodes.isEmpty() -> "节点列表为空：自动抓取也失败了，请在列表页点「刷新」看具体报错"
                    s.openvpnNodeId.isNotEmpty() && nodes.none { it.id == s.openvpnNodeId } ->
                        "固定节点已不在列表里（列表刷新过），请重新选一个节点或改回自动"
                    s.openvpnCountry.isNotEmpty() &&
                        nodes.none { n -> n.cc.equals(s.openvpnCountry, ignoreCase = true) } ->
                        "当前列表里没有地区 ${s.openvpnCountry} 的节点（共 ${nodes.size} 个，" +
                        "国家：${nodes.map { it.cc }.distinct().sorted().take(8).joinToString(" ")}）"
                    else -> "该地区的节点都在 ${NodeProbeStore.DEAD_SKIP_MS / 60_000} 分钟内测出过握手失败，换一个国家或稍后再试" +
                        "（共 ${nodes.size} 个节点）"
                }
                teardownAfterFailure("没有可用的 OpenVPN 节点：$why")
                return
            }
            // preferId 是「因速度被判定该换过去」的那个节点：它已经排在候选里，
            // 但如果按「第一个没试过的」挑，会挑到排在前面的未知节点 —— 那是在赌。
            val first = preferId
                ?.let { id -> ranked.firstOrNull { it.id == id } }
                ?.also { preferId = null }
                ?: ranked.firstOrNull { it.id !in tried }
            if (first == null) {
                teardownAfterFailure(
                    if (pinnedId.isNotEmpty()) {
                        "固定节点连接失败，本次不再自动换别的节点（你可以换一个固定节点或改回自动）"
                    } else {
                        "本次试过的 ${tried.size} 个节点都失败了，停止重试（失败的节点 10 分钟内不再尝试）"
                    }
                )
                return
            }
            if (attempts >= OPENVPN_MAX_TRIES) {
                teardownAfterFailure(
                    "本次已试 $attempts 个节点都没成功，先停在这里" +
                        "（每次点击最多试 $OPENVPN_MAX_TRIES 个，避免反复建系统 VPN 把进程搞死）"
                )
                return
            }
            attempts++
            tried.add(first.id)
            EngineBridge.note(
                "[vpn] 本次第 $attempts/$OPENVPN_MAX_TRIES 个，候选共 ${ranked.size} 个：" +
                    "${OpenVpnNodePicker.slotLabel(nodes, first)}" +
                    "（${first.country} ${first.ip}:${first.port}，${first.classLabel}" +
                    (if (first.shared) "·共享" else "") + "，" +
                    (if (first.hasMeasuredLatency) "${first.latencyMs}ms" else "未测") + "，" +
                    "自报 ${if (first.speedBps > 0) "${first.speedBps / 1024} KB/s" else "未知"}，" +
                    "实测 ${first.measuredText}）"
            )
            // 给引擎**同国的一批**候选，而不是只给 1 个（0.2.99 → 0.2.212 扩到 8 个）。
            //
            // 老路径「一次只给 1 个」是因为它每换一个节点就要重新 establish 一次
            // 系统 VPN，真机上第 3~5 次之后进程直接消失（见上面 tried 的注释）。
            // 原生出口不是这样：一次 establish、一个内核，换中继只是把出口组切到
            // 配置里已经渲染好的 openvpn-exit~1/~2，不动 tun、不重建配置。
            //
            // 真机依据（xhwarp-log-20261202-123307）：固定节点 GB 只有 1 个候选，
            // 它握手超时后整次连接直接失败 —— 用户看到的就是「延迟排名第一的
            // 节点连不上」。同国候选有 3 个的话，引擎会自己换。
            //
            // 0.2.212 扩到 [OPENVPN_GROUP_CAP]：3 个名额 + 3 个候选 = 引擎的失败
            // 记忆重排永远排不动（见该常量的注释）。同时**跳过本次已试过的节点**
            // （tried），否则第 2、3 次点击只是把同一组换了个「首选」标签。
            //
            // 只取同国：用户的地区选择不能被静默越过（跨国会换掉出口国家）。
            val group = buildList {
                add(first)
                for (n in ranked) {
                    if (size >= OPENVPN_GROUP_CAP) break
                    if (n.id == first.id) continue
                    if (n.id in tried) continue
                    // 统一按 ISO 国家码（cc）匹配同国备选，避免 RiseupVPN 等源把城市/区域名
                    // 填进 country 导致整组备选被误过滤掉。
                    val same = if (first.cc.isNotBlank()) {
                        n.cc.equals(first.cc, ignoreCase = true)
                    } else {
                        n.country == first.country
                    }
                    if (!same) continue
                    add(n)
                }
            }
            val exitStartNs = System.nanoTime()
            e.setOpenVPNExit(group.joinToString(",") { it.id }, OpenVpnNodePicker.slotLabel(nodes, first), first.cc)
            val exitMs = (System.nanoTime() - exitStartNs) / 1_000_000
            val prepMs = (System.nanoTime() - prepStartNs) / 1_000_000
            if (prepMs > 200) {
                EngineBridge.note(
                    "[vpn] 节点准备分项（共 ${prepMs}ms）：取节点 ${fetchMs}ms，选点 ${pickMs}ms，" +
                        "写出口 ${exitMs}ms" +
                        (if (refreshMs > 0) "，其中刷新节点 ${refreshMs}ms" else "")
                )
            }
            click?.picked(android.os.SystemClock.elapsedRealtime())
            if (!connectSafely(e, proto, endpointExtra, psiphon, s)) {
                EngineBridge.note("[vpn] 引擎拒绝这次连接（状态未就绪），稍后重试")
                awaitIdle(e)
                continue
            }

            val state = awaitConnectOutcome(e, click)
            if (state != "connected") {
                // 自动恢复/热切换不经过预注册。注册已在 Go 内重试，换出口不会改善它。
                if (state == "error" && EngineBridge.state.value.registrationFailed) {
                    click.finishClick()
                    teardownAfterFailure("账号注册失败，本次连接结束，不换节点重复注册")
                    return
                }
                // 「系统 tun 已失效（bad file descriptor）」是**我们自己的收尾竞态**，
                // 不是节点的结论（0.132 真机：换第 2、3 个节点时都 3 秒就报这个，
                // 于是白白烧掉两个候选）。这种情况不消耗候选，等 400ms 让上一轮
                // mihomo / fd 收干净，再用同一个节点重试一次。
                val msg = EngineBridge.state.value.message
                if (msg.contains("tun 已失效") && !tunRaceRetried) {
                    tunRaceRetried = true
                    EngineBridge.note("[vpn] 这次失败是本机 tun 收尾竞态（不是节点问题），等 400ms 用同一节点重试")
                    EngineBridge.peek()?.let { runCatching { it.setVPNState(false) } }
                    closeTun(sync = true)
                    // **必须重建**（0.2.153）：原生出口的 tun 是我们自己交给 mihomo 的，
                    // 关掉之后没有任何人再建它；不重建就只是拿同一个已关闭的号再失败一次。
                    if (mihomoOwnsTun && !reestablishMihomoTun(e, s, proto)) return
                    awaitIdle(e)
                    delay(400)
                    tried.remove(first.id)
                    attempts--
                    preferId = first.id
                    continue
                }
                if (state == "idle" || state == "stopping") {
                    // 用户点了断开（或看门狗/系统撤销）：不要跟用户抢，
                    // 但必须把这一轮可能已经 establish 的系统 VPN 收掉。
                    cleanupCancelled(generation)
                    return
                }
                val snap = EngineBridge.state.value
                // 0.2.226：账号重置现在会真正清掉旧凭据（b.accountJSON + 凭据文件）。
                // 给这次失败一次新的连接尝试：退回本次名额、清掉本轮已试集合，让新
                // 账号可以重新试同一批候选。只给一次，防止无限循环。
                var freeRetry = false
                if (snap.accountReset && !resetRetryUsed) {
                    resetRetryUsed = true
                    freeRetry = true
                    attempts = (attempts - 1).coerceAtLeast(0)
                    tried.clear()
                    preferId = null
                    EngineBridge.note("[vpn] WARP 账号已重置，允许一次新的连接尝试")
                }
                // 0.2.228：断网恢复过渡期的首次恢复尝试失败不占 3 节点名额。
                //
                // 0.2.241（审计 P1）：只在确有本地会话失效或前置异常时才消费这份免额。
                // 真机第 3 次点击前置 164ms 完全健康、候选 12208ms 全灭，却被标成
                // 「恢复过渡期」白免一次名额 —— 那是节点的结论，不是过渡态。
                val frontAbnormal = snap.localSessionFailure || msg.contains("前置")
                if (recoveryFreePending && frontAbnormal) {
                    recoveryFreePending = false
                    if (!freeRetry) attempts = (attempts - 1).coerceAtLeast(0)
                    freeRetry = true
                    EngineBridge.note("[vpn] 本地失效恢复过渡期：首次恢复尝试失败不占节点名额")
                }
                // 0.2.241（审计 P1）：前置健康、整批候选全灭 → 下一次直接试 TCP 候选，
                // 别让下一轮又从头赌一批 UDP（引擎同时已写入 TCP 优先标记）。
                if (!freeRetry && preferId == null && !frontAbnormal && isAllCandidatesDead(msg)) {
                    val tcpNext = ranked.firstOrNull {
                        it.id !in tried && it.id != first.id &&
                            it.proto.startsWith("tcp", ignoreCase = true)
                    }
                    if (tcpNext != null) {
                        preferId = tcpNext.id
                        EngineBridge.note(
                            "[vpn] 候选整批没通过且前置健康：下次直接试 TCP 候选 " +
                                OpenVpnNodePicker.slotLabel(nodes, tcpNext)
                        )
                    }
                }
                // 0.2.226：本地会话/socket 失效（旧 socket 已关闭 / 网络不可达）
                // 不是节点的结论：先彻底收掉旧 tun/内核再重建，且不消耗节点名额。
                // 只给有限次，避免无网络时无限重建。
                if (snap.localSessionFailure && localRetries < LOCAL_FAILURE_MAX_RETRIES) {
                    localRetries++
                    if (!freeRetry) attempts = (attempts - 1).coerceAtLeast(0)
                    EngineBridge.note(
                        "[vpn] 本地会话失效，重建系统 VPN 后重试" +
                            "（第 $localRetries/$LOCAL_FAILURE_MAX_RETRIES 次）"
                    )
                    EngineBridge.peek()?.let { runCatching { it.setVPNState(false) } }
                    closeTun(sync = true)
                    if (mihomoOwnsTun && !reestablishMihomoTun(e, s, proto)) return
                    awaitIdle(e)
                    delay(400)
                    tried.remove(first.id)
                    preferId = first.id
                    continue
                }
                EngineBridge.note("[vpn] 这个节点没连上，换下一个…")
                // 上一次可能已经 establish 过（握手成功、随后掉线）：先把 tun 关掉，
                // 再让下一次的 TunProvider 用新地址重新建，别让旧 tun 挂着。
                EngineBridge.peek()?.let { runCatching { it.setVPNState(false) } }
                val haveTun = synchronized(tunLock) { tunPfd != null }
                if (mihomoOwnsTun) {
                    if (!haveTun) {
                        // 极端情况（别处已经关掉）：补建一张，否则下一次重试必挂。
                        if (!reestablishMihomoTun(e, s, proto)) return
                        continue
                    }
                    // 原生出口（0.2.153）：**不能关**。
                    //
                    // 这张 tun 只是「把 App 的包喂给 mihomo」的入口，地址固定
                    // 198.18.0.1/30，换中继完全不需要换它；而关掉之后没有任何人
                    // 重建（这一支的 TunProvider 是 null），引擎手里的号就变成
                    // 悬空引用 —— 下一次重试必定 `系统 tun 已失效（bad file
                    // descriptor）`。真机 0.2.152：第 2、3 个候选全部 2.5–12.6s
                    // 死在这里，三个候选里只有第一个真的被跑完。
                    EngineBridge.note("[vpn] 保留系统 VPN（原生出口换中继不需要重建 tun）")
                } else {
                    // 老路径（自研包泵）：tun 是 TunProvider 在握手后按服务端下发的
                    // 地址建的，必须关掉让下一个节点重建 —— 否则旧接口占着地址，
                    // 下一次 establish 会 `Cannot set address`。
                    // 马上要建新 tun：必须同步等旧 fd 关掉，否则地址会被旧接口占住。
                    closeTun(sync = true)
                }
                continue
            }

            // 连上了，但**是哪个节点通的**要认准：引擎没把节点 id 报给上层
            // （那是 aar 的接口，改它要重打 gomobile），所以用出口 IP 反查 ——
            // VPN Gate 的出口就是节点自己的公网 IP，命中率很高。
            val exitIp = EngineBridge.state.value.exitIp
            val node = nodes.firstOrNull { it.ip == exitIp } ?: first
            // 出口 IP 对不上任何节点 = 疑似回退（0.2.134）。
            //
            // 真机 2026-12-11：节点是 jp-118.240.250.95，而出口信息查回来是
            // 116.18.91.65 (CN) · Chinanet —— 说明这条链路上实际出去的地址
            // 不是那个日本家宽。这种时候「速度 6.6 MB/s」也不可信（可能是
            // WARP 前置甚至本机直连）。必须显式告警，不能让用户以为在走家宽。
            // 引擎主动降级时**不要**再喊「疑似回退」（0.2.207）。
            //
            // 住宅出口起不来时引擎会降级成纯 WARP（见 Connect 里的降级分支），
            // 那条路已经写明「只有 WARP」并给了 ExitFallback 标记、首页也会告警。
            // 这里再报一次「疑似回退」只是把同一件事说两遍，还会让用户以为
            // 出现了不可解释的异常 —— 而它其实是设计好的、有记录的降级。
            val fallbackReason = EngineBridge.state.value.exitFallback
            if (exitIp.isNotEmpty() && nodes.none { it.ip == exitIp } && fallbackReason.isEmpty()) {
                EngineBridge.note(
                    "[vpn] 警告：出口 IP $exitIp 不在本机节点列表里" +
                        "（尝试的是 ${OpenVpnNodePicker.slotLabel(nodes, first)}）——" +
                        "疑似回退到 WARP/直连，这条连接上不要做敏感操作"
                )
            }
            if (node.id != first.id) {
                EngineBridge.note(
                    "[vpn] 实际出口 $exitIp 对应节点 ${OpenVpnNodePicker.slotLabel(nodes, node)}" +
                        "（尝试的是 ${OpenVpnNodePicker.slotLabel(nodes, first)}）"
                )
            }

            // 出口线路等级提示（0.2.129）：机房/共享出口容易被服务判成代理，
            // 而绝大多数用户分不清「家宽」和「机房」标签的差别 —— 连上了就说一句。
            if (classRankOf(node) > 0) {
                EngineBridge.note(
                    "[vpn] 注意：当前出口是${node.classLabel}" +
                        (if (node.shared) "·共享" else "") +
                        "，部分服务可能判成代理/机房 IP；要家宽请在节点列表里选带「家宽」的"
                )
            }

            // 启动泄漏监控：连上之后持续盯着快照里的 egressLeak（0.2.138）。
            startLeakWatch(generation, first.id)
            ensureAutoSpeedWatch(generation)

            // **出口校验失败 → 断熔**（0.2.135，同步那一次仍然保留）。
            //
            // 真机 2026-12-11：节点 jp-118.240.250.95，但出口信息查回
            // 116.18.91.65 (CN) Chinanet —— 也就是这条链上真正出去的地址不是
            // 那个日本家宽（回退到 WARP 或直连）。在「要家宽 IP 躲风控」这个
            // 用途里，这比慢严重得多：顶着家宽的名字、实际是中国电信，用户
            // 毫不知情地去登录/下单。所以这里不做「提示后继续」，直接断开。
            val leak = EngineBridge.state.value.egressLeak
            if (leak.isNotEmpty() && egressFused.compareAndSet(false, true)) {
                // 0.2.248：与持续监控走同一定性入口（warp=off + 出口 ≠ 直连 IP =
                // 中继 GeoIP 漂移 → 跳过该节点换下一个；其余仍断熔）。放到 cleanupScope
                // 是因为定性要量一次直连 IP，不能卡在连接协程里。
                cleanupScope.launch { handleEgressLeak(generation, first.id, leak, exitIp) }
                return
            }

            // 0.2.240（审计 P1）：连接后的出口测速与按速选点挪到独立可取消的
            // 后台协程 —— 原来在这里同步 measureExitBps()，成功轮仅测速就再占
            // connectLoop ≈4.7s（真机 19841/22244ms）。计费网络会跳过测速。
            startPostConnectSpeedAssess(
                e = e,
                first = first,
                node = node,
                nodes = nodes,
                ranked = ranked,
                pinnedId = pinnedId,
                autoPick = pinnedId.isEmpty() && s.openvpnCountry.isNotEmpty(),
                fastSwitchDone = autoSpeedSwitch,
                attempts = attempts,
                triedBefore = tried.toSet(),
                generation = generation,
            )
            return
        }
    }

    /**
     * 0.2.240（审计 P1）：连接后的出口测速/按速选点放进独立可取消的后台协程。
     *
     * 只在本轮连接仍有效时运行；新的连接/断开/换点会取消它。计费网络（移动数据）
     * 上不做测速、也不按测速换点（省流量）。
     */
    private fun startPostConnectSpeedAssess(
        e: com.xiaohe.engine.Engine_,
        first: VpnGateNode,
        node: VpnGateNode,
        nodes: List<VpnGateNode>,
        ranked: List<VpnGateNode>,
        pinnedId: String,
        autoPick: Boolean,
        fastSwitchDone: Boolean,
        attempts: Int,
        triedBefore: Set<String>,
        generation: Long,
    ) {
        postConnectSpeedJob?.cancel()
        postConnectSpeedJob = scope.launch {
            try {
                assessPostConnectSpeed(
                    e, first, node, nodes, ranked, pinnedId, autoPick, fastSwitchDone,
                    attempts, triedBefore, generation,
                )
            } catch (c: kotlinx.coroutines.CancellationException) {
                throw c
            } catch (t: Throwable) {
                EngineBridge.note("[vpn] 出口测速决策异常：${t.javaClass.simpleName}: ${t.message}")
            }
        }
    }

    /** 本地是否已有可用的 WARP 凭据（与 EngineBridge.prepareAccountsOnFirstLaunch 同口径）。 */
    private fun hasLocalAccountCredentials(proto: String): Boolean {
        val dir = java.io.File(filesDir, "engine")
        if (!java.io.File(dir, "account.json").isFile) return false
        if (proto.startsWith("masque") && !java.io.File(dir, "masque.json").isFile) return false
        if (proto == "wwarp" && !java.io.File(dir, "outer.json").isFile) return false
        return true
    }

    /** 引擎报「整批候选没通过」的文案判据（前置健康时用它切 TCP 候选）。 */
    private fun isAllCandidatesDead(msg: String): Boolean =
        msg.contains("候选握手总预算") ||
            msg.contains("都没能开始转发") ||
            msg.contains("没能在预算内通过握手")

    /** 计费网络（移动数据）上跳过连接后的测速。 */
    private fun isMeteredNetwork(): Boolean {
        val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager ?: return false
        return try {
            cm.isActiveNetworkMetered
        } catch (_: Throwable) {
            false
        }
    }

    /** 按速换点走既有重建流程；一次连接周期内最多换 OPENVPN_MAX_TRIES 次。 */
    private fun requestAssessSwitch(generation: Long, nodeId: String, nodeLabel: String, reason: String) {
        if (generation != connectGeneration) return
        if (speedAssessSwitches >= OPENVPN_MAX_TRIES) {
            EngineBridge.note("[vpn] 按速换点已达 $OPENVPN_MAX_TRIES 次上限，保持当前连接")
            return
        }
        speedAssessSwitches++
        scheduleAutoSpeedSwitch(generation, nodeId, nodeLabel, reason)
    }

    /**
     * 连上之后的测速与是否换点。原来的逻辑在 connectLoop 里同步跑（测速 4.7s
     * 会一直占着连接协程）；这里搬到后台协程，判据和已定参数保持不变。
     */
    private suspend fun assessPostConnectSpeed(
        e: com.xiaohe.engine.Engine_,
        first: VpnGateNode,
        node: VpnGateNode,
        nodes: List<VpnGateNode>,
        ranked: List<VpnGateNode>,
        pinnedId: String,
        autoPick: Boolean,
        fastSwitchDone: Boolean,
        attempts: Int,
        triedBefore: Set<String>,
        generation: Long,
    ) {
        if (generation != connectGeneration) return
        if (isMeteredNetwork()) {
            EngineBridge.note("[vpn] 当前是计费网络，跳过连接后的出口测速与按速换点（省流量）")
            return
        }
        var bps = measureExitBps()
        if (bps < OPENVPN_DEAD_BPS) {
            delay(1500)
            val again = measureExitBps()
            if (again > bps) bps = again
        }
        if (generation != connectGeneration || !EngineBridge.state.value.isConnected) return
        if (bps <= 0) {
            val st = EngineBridge.state.value
            val why = when {
                st.selfcheck == "tunnel_unreachable" ->
                    "隧道没在转发，不是速度问题（出口停收包时引擎会自动切到备选中继）"
                st.selfcheck.isNotEmpty() -> "自检结论 ${st.selfcheck}"
                else -> "DNS 或测速端点不可达（端口不重测，本轮不换点）"
            }
            EngineBridge.note("[vpn] 出口测速没拿到数据：$why")
            return
        }
        val speedSt = EngineBridge.state.value
        val relayId = speedSt.exitRelayNodeId
        val relayExitIp = speedSt.exitIp
        val byRelay = if (relayId.isNotEmpty()) nodes.firstOrNull { it.id == relayId } else null
        val sameIp = nodes.filter { it.ip.isNotEmpty() && it.ip == relayExitIp && relayExitIp.isNotEmpty() }
        val actual = byRelay ?: sameIp.firstOrNull { it.id == node.id } ?: sameIp.firstOrNull()
        EngineBridge.setEgressSpeed(this, bps)
        val speedText = NodeSpeedStore.text(bps)
        if (actual == null) {
            val shown = OpenVpnNodePicker.slotLabel(nodes, node) + " · " + node.ip + ":" + node.port
            EngineBridge.note("[vpn] 出口实测速度 $speedText（$shown）：确认不了实际中继，本次不记入节点实测")
        } else {
            val shown = OpenVpnNodePicker.slotLabel(nodes, actual) + " · " + actual.ip + ":" + actual.port
            if (actual.id == node.id) {
                NodeSpeedStore.remember(this, node.id, bps)
                EngineBridge.note("[vpn] 出口实测速度 $speedText（$shown）")
            } else {
                NodeSpeedStore.remember(this, actual.id, bps)
                EngineBridge.note(
                    "[vpn] 出口实测速度 $speedText（$shown）：备选中继跑赢了预热，" +
                        "读数记给它，不记给点选的 ${OpenVpnNodePicker.slotLabel(nodes, node)}"
                )
            }
        }
        val tried = triedBefore + node.id
        if (bps > speedAssessBestBps) {
            speedAssessBestBps = bps
            speedAssessBestNodeId = node.id
        }
        if (bps < OPENVPN_DEAD_BPS && pinnedId.isEmpty()) {
            val next = ranked.firstOrNull {
                it.id !in tried && it.id != node.id && classRankOf(it) <= classRankOf(node)
            }
            if (next != null && attempts < OPENVPN_MAX_TRIES) {
                EngineBridge.note(
                    "[vpn] 出口几乎不可用（${NodeSpeedStore.text(bps)}，" +
                        "低于 ${OPENVPN_DEAD_BPS / 1024} KB/s 的死节点线），" +
                        "换下一个候选 ${OpenVpnNodePicker.slotLabel(nodes, next)}…"
                )
                requestAssessSwitch(
                    generation, next.id, OpenVpnNodePicker.slotLabel(nodes, next),
                    "出口几乎不可用（${NodeSpeedStore.text(bps)}），换下一个候选",
                )
                return
            }
            EngineBridge.note(
                "[vpn] 出口几乎不可用（${NodeSpeedStore.text(bps)}），但没有别的候选了，" +
                    "保留当前连接并提示换国家"
            )
            return
        }
        if (bps >= OPENVPN_MIN_BPS) {
            val better = if (autoPick && !fastSwitchDone && attempts < OPENVPN_MAX_TRIES) {
                ranked.filter {
                    it.id !in tried && it.id != node.id &&
                        it.measuredBps > bps * 3 / 2 &&
                        classRankOf(it) <= classRankOf(node)
                }.maxByOrNull { it.measuredBps }
            } else {
                null
            }
            if (better == null) return
            EngineBridge.note(
                "[vpn] 当前 ${NodeSpeedStore.text(bps)} 已够用，但还有实测更快的 " +
                    "${OpenVpnNodePicker.slotLabel(nodes, better)}（${better.measuredText}），换过去…"
            )
            requestAssessSwitch(
                generation, better.id, OpenVpnNodePicker.slotLabel(nodes, better),
                "当前 ${NodeSpeedStore.text(bps)} 已够用，但还有实测更快的候选",
            )
            return
        }
        if (pinnedId.isNotEmpty() && node.id == pinnedId) {
            EngineBridge.note("[vpn] 当前是手动钉死的节点，速度偏慢也保留（只记录速度）")
            return
        }
        fun sameCountry(n: VpnGateNode): Boolean =
            if (node.cc.isNotBlank()) n.cc.equals(node.cc, ignoreCase = true) else n.country == node.country
        if (!speedAssessReverted && speedAssessBestNodeId.isNotEmpty() &&
            speedAssessBestNodeId != node.id && speedAssessBestBps >= bps * 3 / 2
        ) {
            speedAssessReverted = true
            EngineBridge.note(
                "[vpn] 自动择优：当前 ${NodeSpeedStore.text(bps)} 不如上一个 " +
                    "${NodeSpeedStore.text(speedAssessBestBps)}，退回上一个节点（只退一次）"
            )
            requestAssessSwitch(
                generation, speedAssessBestNodeId,
                OpenVpnNodePicker.slotLabel(nodes, nodes.firstOrNull { it.id == speedAssessBestNodeId } ?: node),
                "退回上一个更快的节点",
            )
            return
        }
        val untried = ranked.filter {
            it.id !in tried && it.id != node.id && classRankOf(it) <= classRankOf(node)
        }
        if (attempts >= OPENVPN_MAX_TRIES || untried.isEmpty()) {
            EngineBridge.note(
                "[vpn] 出口偏慢（${NodeSpeedStore.text(bps)}，低于 ${OPENVPN_MIN_BPS / 1024} KB/s），" +
                    if (attempts >= OPENVPN_MAX_TRIES)
                        "本次已试满 $OPENVPN_MAX_TRIES 个节点，保持当前连接（慢总比连不上强）"
                    else "没有同档或更好的候选了，保持当前连接（慢总比连不上强）"
            )
            return
        }
        val faster = untried.filter { it.measuredBps > bps * 3 / 2 }.maxByOrNull { it.measuredBps }
        val fasterSameCountry = untried
            .filter { it.measuredBps > bps * 3 / 2 && sameCountry(it) }
            .maxByOrNull { it.measuredBps }
        val untested = untried.firstOrNull { it.measuredBps <= 0 && sameCountry(it) }
        val next = fasterSameCountry ?: faster ?: untested
            ?: untried.firstOrNull { sameCountry(it) }
            ?: untried.firstOrNull()
        if (next == null) {
            EngineBridge.note(
                "[vpn] 出口偏慢（${NodeSpeedStore.text(bps)}，低于 ${OPENVPN_MIN_BPS / 1024} KB/s），" +
                    "没有同档或更好的候选了，保持当前连接（慢总比连不上强）"
            )
            return
        }
        if (next.measuredBps > bps * 3 / 2) {
            EngineBridge.note(
                "[vpn] 出口速度过慢（低于 ${OPENVPN_MIN_BPS / 1024} KB/s），" +
                    "换到实测更快的 ${OpenVpnNodePicker.slotLabel(nodes, next)}（${next.measuredText}）…"
            )
        } else if (next.measuredBps <= 0) {
            EngineBridge.note(
                "[vpn] 出口偏慢（${NodeSpeedStore.text(bps)}，低于 ${OPENVPN_MIN_BPS / 1024} KB/s），" +
                    "试下一个未测候选 ${OpenVpnNodePicker.slotLabel(nodes, next)}…"
            )
        } else {
            EngineBridge.note(
                "[vpn] 出口偏慢（${NodeSpeedStore.text(bps)}，低于 ${OPENVPN_MIN_BPS / 1024} KB/s），" +
                    "换下一个候选 ${OpenVpnNodePicker.slotLabel(nodes, next)}（${next.measuredText}）…"
            )
        }
        requestAssessSwitch(
            generation, next.id, OpenVpnNodePicker.slotLabel(nodes, next),
            "出口偏慢（${NodeSpeedStore.text(bps)}），换下一个候选",
        )
    }

    private data class AutoSpeedSample(
        val action: AutoSpeedSwitchPolicy.Action,
        val note: String,
        val reason: String = "",
        val candidateId: String = "",
        val candidateLabel: String = "",
    )

    private fun knownSpeedBps(n: VpnGateNode): Long =
        if (n.probeBps > 0) n.probeBps else n.measuredBps

    private fun autoSpeedNodeLabel(nodes: List<VpnGateNode>, n: VpnGateNode): String =
        OpenVpnNodePicker.slotLabel(nodes, n) + " · ${n.ip}:${n.port}"

    /**
     * 0.2.236 已连接后每 5 分钟后台测速：
     *  - 当前节点：走真实出口测速（measureExitBps）；
     *  - 同国候选池最快节点：只在当前原生 OpenVPN 预热组里、同属所选国家的
     *    候选中按已有测速记忆选最快一个，直接经该出口代理测速（不二次握手）；
     *  - 只把同一国家内的结果交给 AutoSpeedSwitchPolicy 判定。
     */
    private suspend fun collectAutoSpeedSample(
        s: AppSettings,
        policy: AutoSpeedSwitchPolicy,
    ): AutoSpeedSample {
        val st = EngineBridge.state.value
        val nodes = EngineBridge.vpnGateNodes(this)
        val current = nodes.firstOrNull { it.id == st.exitRelayNodeId }
            ?: st.exitIp.takeIf { it.isNotEmpty() }?.let { ip ->
                nodes.firstOrNull { it.ip == ip }
            }
        if (current == null) {
            policy.reset()
            return AutoSpeedSample(
                AutoSpeedSwitchPolicy.Action.HOLD,
                "后台测速跳过：认不出当前出口节点（exit=${st.exitRelayNodeId}/${st.exitIp}）",
            )
        }
        val selected = s.openvpnCountry
        if (!current.cc.equals(selected, ignoreCase = true)) {
            policy.reset()
            return AutoSpeedSample(
                AutoSpeedSwitchPolicy.Action.HOLD,
                "后台测速跳过：当前节点 ${current.cc} 不在所选国家 $selected（不跨区）",
            )
        }
        val ranked = OpenVpnNodePicker.pick(this, s, nodes)
        val nativeGroup = EngineBridge.nativeOpenVPNExitNodeIds(this).toSet()
        val candidates = ranked.filter { n ->
            n.id != current.id &&
                n.id in nativeGroup &&
                n.cc.equals(selected, ignoreCase = true) &&
                classRankOf(n) <= classRankOf(current)
        }
        if (candidates.isEmpty()) {
            policy.reset()
            return AutoSpeedSample(
                AutoSpeedSwitchPolicy.Action.HOLD,
                "后台测速：所选国家 $selected 的当前预热组里没有其它同国候选，保持当前连接",
            )
        }
        val candidate = candidates.filter { knownSpeedBps(it) > 0 }
            .maxByOrNull { knownSpeedBps(it) }
            ?: candidates.first()
        val currentLabel = autoSpeedNodeLabel(nodes, current)
        val candidateLabel = autoSpeedNodeLabel(nodes, candidate)

        val currentBps = measureExitBps()
        if (currentBps <= 0) {
            policy.reset()
            return AutoSpeedSample(
                AutoSpeedSwitchPolicy.Action.HOLD,
                "后台测速：当前 $currentLabel 测不到速度，本轮不切换",
            )
        }
        // 候选都在当前原生预热组里，直接经内核出口代理测速（不二次握手）。
        val native = EngineBridge.measureNativeOpenVPNExitSpeed(this, candidate.id)
        if (!native.managed || !native.ok || native.bps <= 0) {
            policy.reset()
            return AutoSpeedSample(
                AutoSpeedSwitchPolicy.Action.HOLD,
                "后台测速：当前 $currentLabel ${NodeSpeedStore.text(currentBps)}，" +
                    "同国候选 $candidateLabel 经已预热出口测不出速度" +
                    "（${native.error.ifEmpty { "测速无数据" }}），本轮不切换",
            )
        }
        val candidateBps = native.bps
        val decision = policy.sample(
            selected, current.id, current.cc, currentBps,
            candidate.id, candidate.cc, candidateBps,
        )
        val ratio = String.format(java.util.Locale.US, "%.1f", decision.ratio)
        val note = "后台测速：当前 $currentLabel ${NodeSpeedStore.text(currentBps)}，" +
            "同国候选 $candidateLabel ${NodeSpeedStore.text(candidateBps)}" +
            "（候选/当前 ${ratio} 倍）；${decision.reason}"
        val reason = when (decision.action) {
            AutoSpeedSwitchPolicy.Action.SWITCH_SLOW ->
                "当前低于 200 KB/s，同国候选更快，不等倍数直接换"
            AutoSpeedSwitchPolicy.Action.SWITCH_FASTER ->
                "同国候选连续 2 次测速 ≥ 当前 2 倍"
            else -> ""
        }
        return AutoSpeedSample(decision.action, note, reason, candidate.id, candidateLabel)
    }

    /**
     * 自动换点只在「OpenVPN 出口 + 非订阅 + 非代理」模式下才有意义（0.2.238）。
     * 少了模式判断，订阅/代理连接上也会起 5 分钟测速任务去换一条并不存在的
     * OpenVPN 出口；固定节点是用户点名、未选国家没有「同国」范围，同样不换。
     */
    private fun autoSpeedAllowed(s: AppSettings): Boolean =
        s.openvpn && !s.isSubscription && !s.isProxyMode &&
            s.openvpnNodeId.isEmpty() && s.openvpnCountry.isNotEmpty()

    /** 启动（或复用）这一轮连接的 5 分钟后台测速任务。 */
    private fun ensureAutoSpeedWatch(generation: Long) {
        if (autoSpeedJob?.isActive == true && autoSpeedGeneration == generation) return
        autoSpeedJob?.cancel()
        autoSpeedJob = null
        autoSpeedGeneration = generation
        autoSpeedJob = scope.launch {
            val policy = AutoSpeedSwitchPolicy()
            // 读设置是磁盘 IO，不能压在 Main.immediate 上（0.2.238）。
            val initial = withContext(Dispatchers.IO) { SettingsStore.load(this@WarpVpnService) }
            // 固定节点/未选国家/非 OpenVPN 模式：后台任务起点就拒绝启动。
            if (!autoSpeedAllowed(initial)) return@launch
            while (isActive) {
                delay(AutoSpeedSwitchPolicy.CHECK_INTERVAL_MS)
                if (generation != connectGeneration) {
                    policy.reset()
                    continue
                }
                val s = withContext(Dispatchers.IO) { SettingsStore.load(this@WarpVpnService) }
                if (!autoSpeedAllowed(s)) {
                    policy.reset()
                    continue
                }
                if (!EngineBridge.state.value.isConnected ||
                    connectJob?.isActive == true ||
                    autoSpeedSwitchJob?.isActive == true ||
                    autoSpeedProbeActive
                ) {
                    policy.reset()
                    continue
                }
                if (EngineBridge.longTaskRunning(this@WarpVpnService)) {
                    EngineBridge.note("[vpn] 自动测速：已有刷新/测速任务在进行，本轮跳过")
                    policy.reset()
                    continue
                }
                autoSpeedProbeActive = true
                try {
                    val sample = withContext(Dispatchers.IO) {
                        collectAutoSpeedSample(s, policy)
                    }
                    if (sample.note.isNotEmpty()) EngineBridge.note("[vpn] ${sample.note}")
                    if (sample.action != AutoSpeedSwitchPolicy.Action.HOLD &&
                        sample.candidateId.isNotEmpty()
                    ) {
                        autoSpeedProbeActive = false
                        scheduleAutoSpeedSwitch(
                            generation, sample.candidateId, sample.candidateLabel, sample.reason,
                        )
                        return@launch
                    }
                } catch (c: kotlinx.coroutines.CancellationException) {
                    throw c
                } catch (t: Throwable) {
                    policy.reset()
                    EngineBridge.note(
                        "[vpn] 自动测速异常：${t.javaClass.simpleName}: ${t.message}",
                    )
                } finally {
                    autoSpeedProbeActive = false
                }
            }
        }
    }

    /**
     * 自动换点仍走「断开 → 关 tun → 等 600ms → startConnect 重建」，
     * 与看门狗/本地恢复同一条流程；首选节点通过 EXTRA_PREFER_NODE 一次性传入，
     * 不伪造用户点击计时。
     */
    private fun scheduleAutoSpeedSwitch(
        generation: Long,
        nodeId: String,
        nodeLabel: String,
        reason: String,
    ) {
        if (autoSpeedSwitchJob?.isActive == true) return
        val e = EngineBridge.peek() ?: return
        autoSpeedJob?.cancel()
        autoSpeedJob = null
        autoSpeedSwitchJob = scope.launch {
            if (generation != connectGeneration || !EngineBridge.state.value.isConnected) {
                return@launch
            }
            EngineBridge.note("[vpn] 自动换节点：$reason；使用现有重建流程切到 $nodeLabel")
            // 0.2.238：e.disconnect() / setVPNState() / refresh() 与 closeTun()
            // 都是同步阻塞调用（JNI、内核停收尾、可能等 fd 关闭）。scope 是
            // Main.immediate，放在这里会卡住主线程，重则 ANR —— 整段挪到 IO。
            withContext(Dispatchers.IO) {
                runCatching {
                    e.disconnect()
                    e.setVPNState(false)
                    EngineBridge.refresh(e)
                }
                closeTun()
            }
            delay(600)
            if (generation != connectGeneration) return@launch
            val s = withContext(Dispatchers.IO) { SettingsStore.load(this@WarpVpnService) }
            val intent = Intent(this@WarpVpnService, WarpVpnService::class.java).apply {
                action = ACTION_CONNECT
                putExtra(EXTRA_PROTO, s.proto)
                putExtra(EXTRA_PSIPHON, s.psiphon)
                putExtra(EXTRA_OPENVPN, s.openvpn)
                putExtra(EXTRA_PREFER_NODE, nodeId)
                putExtra(EXTRA_AUTO_SPEED_SWITCH, true)
            }
            runCatching { startConnect(intent) }.onFailure { t ->
                EngineBridge.note("[vpn] 自动换节点重建失败：${t.javaClass.simpleName}: ${t.message}")
            }
        }
    }

    /**
     * 连上后持续监听出口泄漏（0.2.138 / 0.2.248）。
     *
     * 0.2.248：加两件事 ——
     *  ① 带上本轮 [generation] 与节点 id：代数变了就绝不下结论（旧 collector 残留在
     *     新一轮会话里会连打一模一样的断熔，真机 0.2.247 就是三次）；
     *  ② 判定先交给 [handleEgressLeak] 定性，不再一律断熔。
     */
    private fun startLeakWatch(generation: Long, nodeId: String) {
        // 新会话开始盯泄漏：上一次的熔断闩锁必须复位，否则这一轮真回退也断不掉。
        egressFused.set(false)
        leakWatchJob?.cancel()
        leakWatchJob = cleanupScope.launch {
            try {
                EngineBridge.state.collect { st ->
                    // 0.2.248：只认本轮会话。代数变了（断开 / 重连 / 被系统换代）之后
                    // 即使没被 cancel，也不能再拿上一轮的 egressLeak 下结论。
                    if (generation != connectGeneration) return@collect
                    if (st.state == "connected" && st.egressLeak.isNotEmpty() &&
                        egressFused.compareAndSet(false, true)
                    ) {
                        handleEgressLeak(generation, nodeId, st.egressLeak, st.exitIp)
                    }
                }
            } catch (_: Throwable) {
            }
        }
    }

    /**
     * 出口校验失败的处置（0.2.248）：先定性，再决定「断熔」还是「跳过节点换下一个」。
     *
     * 只有「warp=off 且量到了直连 IP 且出口 IP 与它不同」才算**中继 GeoIP 漂移**
     * —— 流量确实走了中继，只是节点标注的国家与出口 GeoIP 不一致（VPN Gate 的
     * 国家标注不是实时校准的）。这种情况不该把整条连接断死（0.2.247 真机连打三次
     * 一模一样的断熔，warp=off 已证明不是 WARP 回退），记死这个节点换下一个。
     * 其余（warp=on / 出口 IP == 直连 IP / 没量到直连 IP）一律按真泄漏断熔。
     */
    private suspend fun handleEgressLeak(
        generation: Long,
        nodeId: String,
        leak: String,
        exitIp: String,
    ) {
        // 0.2.248：定性前先确认还是本轮会话 —— 测直连 IP 要时间，这期间用户可能已经
        // 断开 / 重连，那道断熔不能落到新连接上。
        if (generation != connectGeneration) return
        val warpOff = leak.contains("warp=off")
        val direct = if (warpOff) withContext(Dispatchers.IO) { probeDirectEgressIp() } else ""
        if (generation != connectGeneration) return
        if (EgressLeakVerdict.classify(warpOff, exitIp, direct) == EgressLeakVerdict.GEOIP_DRIFT) {
            EngineBridge.note(
                "[vpn] 出口泄漏定性：warp=off，出口 IP $exitIp ≠ 直连 IP $direct → " +
                    "中继 GeoIP 漂移，跳过节点 $nodeId 换下一个（不断熔）"
            )
            skipNodeAndReconnect(generation, nodeId)
            return
        }
        if (warpOff) {
            EngineBridge.note(
                "[vpn] 出口泄漏定性：warp=off，出口 IP ${exitIp.ifEmpty { "?" }}，" +
                    "直连 IP ${direct.ifEmpty { "没测到" }}" +
                    (if (direct.isNotEmpty() && exitIp == direct) "（出口 == 直连 → 真直连泄漏）"
                    else "（无证据不放过，按真泄漏处理）")
            )
        }
        EngineBridge.note("[vpn] 出口校验失败，已断熔：$leak")
        teardownAfterFailure("出口回退（$leak）：为避免暴露真实出口，已断开连接")
    }

    /**
     * 量一次「本机直连出口 IP」（绕过本 VPN，0.2.248）。
     *
     * 用来区分真直连泄漏与中继 GeoIP 漂移。必须用 VpnService.protect 把 socket
     * 排除出隧道，而且在 **connect 之前**调 —— 否则量到的是隧道出口 IP（自己验证
     * 自己）。目标固定 1.1.1.1 的 trace（字面 IP，不依赖 DNS）。返回 "" = 没量到。
     */
    private fun probeDirectEgressIp(timeoutMs: Int = 1500): String = runCatching {
        val host = "1.1.1.1"
        val raw = java.net.Socket()
        try {
            if (!protect(raw)) return@runCatching ""
            raw.connect(java.net.InetSocketAddress(host, 443), timeoutMs)
            raw.soTimeout = timeoutMs
            val factory = javax.net.ssl.SSLContext.getDefault().socketFactory
            val ssl = factory.createSocket(raw, host, 443, true) as javax.net.ssl.SSLSocket
            ssl.use { s ->
                s.soTimeout = timeoutMs
                val req = "GET /cdn-cgi/trace HTTP/1.1\r\nHost: 1.1.1.1\r\n" +
                    "User-Agent: xehn-direct-probe\r\nConnection: close\r\n\r\n"
                s.outputStream.write(req.toByteArray(Charsets.US_ASCII))
                s.outputStream.flush()
                val body = s.inputStream.bufferedReader().use { it.readText() }
                Regex("""(?m)^ip=([0-9a-fA-F:.]+)""").find(body)?.groupValues?.get(1).orEmpty()
            }
        } finally {
            runCatching { raw.close() }
        }
    }.getOrDefault("")

    /**
     * 0.2.248：中继 GeoIP 漂移 → 记死这个节点并换下一个（不断熔）。
     *
     * 复用「自动换节点」那条重建流程（断开 → 关 tun → 等 600ms → startConnect），
     * 区别是不指定首选节点，并把这个节点写进失败记忆（NodeProbeStore，10 分钟内
     * picker 直接跳过它）。订阅模式没有「换 VPN Gate 节点」这条路，仍按原逻辑断开。
     */
    private fun skipNodeAndReconnect(generation: Long, nodeId: String) {
        if (leakSwitchJob?.isActive == true) return
        leakSwitchJob = cleanupScope.launch {
            if (generation != connectGeneration) return@launch
            val s = withContext(Dispatchers.IO) { SettingsStore.load(this@WarpVpnService) }
            if (s.isSubscription) {
                EngineBridge.note("[vpn] 订阅模式没有可换的 VPN Gate 节点，仍按出口回退断开")
                teardownAfterFailure("出口回退（中继 GeoIP 漂移）：为避免暴露真实出口，已断开连接")
                return@launch
            }
            withContext(Dispatchers.IO) {
                NodeProbeStore.rememberAll(
                    this@WarpVpnService, s.isSubscription,
                    listOf(
                        nodeId to NodeProbeStore.Probe(
                            0, false, 0, System.currentTimeMillis(), "geoip-drift",
                        )
                    ),
                )
            }
            withContext(Dispatchers.IO) {
                EngineBridge.peek()?.let { e ->
                    runCatching {
                        e.disconnect()
                        e.setVPNState(false)
                        EngineBridge.refresh(e)
                    }
                }
                closeTun()
            }
            delay(600)
            if (generation != connectGeneration) return@launch
            val cur = withContext(Dispatchers.IO) { SettingsStore.load(this@WarpVpnService) }
            val intent = Intent(this@WarpVpnService, WarpVpnService::class.java).apply {
                action = ACTION_CONNECT
                putExtra(EXTRA_PROTO, cur.proto)
                putExtra(EXTRA_PSIPHON, cur.psiphon)
                putExtra(EXTRA_OPENVPN, cur.openvpn)
                putExtra(EXTRA_AUTO_SPEED_SWITCH, true)
            }
            runCatching { startConnect(intent) }.onFailure { t ->
                EngineBridge.note("[vpn] 漂移节点跳过后的重建失败：${t.javaClass.simpleName}: ${t.message}")
            }
        }
    }

    private fun stopLeakWatch() {
        leakWatchJob?.cancel()
        leakWatchJob = null
    }

    /**
     * 为 mihomo 重建系统 tun，并把新号回填给引擎（0.2.153）。
     *
     * 只在「原生出口 + 手里这张 tun 已经不可用」时用。引擎侧的 `setTunFD` 一直记着
     * 那个号，关掉 tun 之后必须换一个新号，否则每次重试都是 dup 一个已关闭的 fd：
     * `系统 tun 已失效（bad file descriptor）`。
     *
     * 返回 false 表示重建失败，调用方应直接收尾（不留残留）。
     */
    private fun reestablishMihomoTun(
        e: com.xiaohe.engine.Engine_,
        s: AppSettings,
        proto: String,
    ): Boolean {
        val fd = establishTun(s, false, proto, forMihomo = true)
        if (fd < 0) {
            teardownAfterFailure("重建系统 VPN 失败")
            return false
        }
        e.setTunFD(fd.toLong())
        e.setVPNState(true)
        EngineBridge.refresh(e)
        EngineBridge.note("[vpn] 系统 VPN 已重建（tun fd=$fd），用同一个中继重试")
        return true
    }

    /**
     * 调 `e.connect()` 并接住状态机异常。
     *
     * 引擎的状态机只允许 idle/error → connecting；上一次的 connecting 还没收尾时
     * 再调一次会抛 `go.Universe$proxyerror: session: 状态 connecting 不能转到
     * connecting`。这在 gomobile 里是个 RuntimeException，以前从 Main 作用域
     * 一路冒出去 = main 线程未捕获异常 = 直接闪退（真机日志里有一整条这种）。
     *
     * 顺带把 MTU 按协议统一下发：MASQUE 必须用 1200，和 VpnService.Builder 同值。
     */
    private suspend fun connectSafely(
        e: com.xiaohe.engine.Engine_,
        proto: String,
        endpointExtra: String,
        psiphon: Boolean,
        s: AppSettings,
    ): Boolean {
        if (EngineBridge.state.value.state == "connecting") {
            EngineBridge.note("[vpn] 引擎还在上一轮连接里，先等它收尾…")
            awaitIdle(e)
        }
        val mtu = when {
            psiphon -> PSIPHON_TUN_MTU
            proto.startsWith("masque") -> masqueTunMtu(s)
            // wwarp：传给引擎的是**外层** MTU，引擎自己减 nestedOverhead 得内层。
            else -> s.mtu
        }
        return try {
            e.connect(proto, endpointExtra, psiphon, s.ipv6, mtu.toLong())
            true
        } catch (t: Throwable) {
            EngineBridge.note("[vpn] connect 被引擎拒绝：${t.javaClass.simpleName}: ${t.message}")
            false
        }
    }

    /**
     * 等引擎给出这一轮的结果：connected / error / idle 之一。
     *
     * 为什么轮询而不是回调：引擎没有「连接完成」的挂起 API（gomobile 侧只有
     * `connect()` + `statusJSON()`），而状态机本身是权威的 —— 轮询 200ms 对
     * 一次十几秒的连接无所谓，也不会因为漏掉一条日志而永远卡住。
     */
    private suspend fun awaitConnectOutcome(e: com.xiaohe.engine.Engine_, click: ConnectClickTiming?): String {
        click?.beginRound()
        val started = System.currentTimeMillis()
        val deadline = started + CONNECT_OUTCOME_TIMEOUT_MS
        var lastNoteAt = started
        while (System.currentTimeMillis() < deadline) {
            EngineBridge.refresh(e)
            val st = EngineBridge.state.value.state
            if (st == "connected") click?.connected(android.os.SystemClock.elapsedRealtime())
            if (st != "connecting" && st != "stopping") return st
            // 每 10 秒报一次进度：赛风建上游可能要一分钟，全程静默会让人
            // 以为 App 死了，也分不清「还在等」和「真卡住」。
            val now = System.currentTimeMillis()
            if (now - lastNoteAt >= 10_000L) {
                lastNoteAt = now
                EngineBridge.note("[vpn] 连接中…已等待 ${(now - started) / 1000}s（点断开可随时取消）")
            }
            delay(200)
        }
        EngineBridge.refresh(e)
        EngineBridge.note(
            "[vpn] 连接 ${CONNECT_OUTCOME_TIMEOUT_MS / 1000}s 仍无结果，强制收尾" +
                "（不再挂着系统 VPN 继续等）"
        )
        // 取消 Go 侧的拨号 ctx：否则后台 goroutine 还在抢 tun / 本地端口，
        // 下一次连接会被它污染。放 IO 线程：backend.Close() 可能要等
        // Psiphon / 包泵退出，别把主线程卡住。
        withContext(Dispatchers.IO) { runCatching { e.disconnect() } }
        return "timeout"
    }

    /** 等引擎回到 idle/error，才能开始下一次 connect（状态机不允许从 stopping 直接连）。 */
    private suspend fun awaitIdle(e: com.xiaohe.engine.Engine_) {
        val deadline = System.currentTimeMillis() + 10_000
        while (System.currentTimeMillis() < deadline) {
            EngineBridge.refresh(e)
            val st = EngineBridge.state.value.state
            if (st == "idle" || st == "error") return
            delay(100)
        }
    }

    /**
     * 经系统 VPN 下载一小段数据，返回实测出口吞吐（bps）。0 = 测不出来。
     *
     * 走的是普通 `HttpURLConnection`：OpenVPN 出口下整个系统都在 tun 里，所以
     * 这个请求本来就从节点出去，不需要（也不能）指定代理。电脑版是经 mihomo 的
     * mixed 端口下同一个 URL（`speed.cloudflare.com/__down`）。
     *
     * 关键点是**不追求下满**：预算到点就按已收到的字节算速度。慢节点（14 KB/s）
     * 下满 512 KiB 要 36 秒，等它下完等于把「换点」本身变成卡顿。
     */
    private suspend fun measureExitBps(): Long = withContext(Dispatchers.IO) {
        // **先问引擎（0.2.192）**：经本地 SOCKS（经 WARP + 出口）量一次。
        //
        // 真机 0.2.191 里这一段的 4 条流成片：
        //   测速流中断：failed to connect to speed.cloudflare.com/198.19.0.8
        //               (port 443) from /198.18.0.1 (port 54012) after 5000ms
        // 198.19.0.8 是**内核 fake-ip**：宿主栈把域名解析成假地址后没人应答，只有
        // 1–2 条流活下来，量到的是单流吞吐，于是 selfcheck 拿偏低的 egress 基线
        // 判成 `verdict=egress_limited`（egress=759KB/s）。引擎这条路让内核自己
        // 解析域名，不会出现假地址，量到的就是「出口节点 → Cloudflare」那一段。
        val viaEngine = EngineBridge.measureEgressViaLocalSocks(this@WarpVpnService)
        if (viaEngine > 0) return@withContext viaEngine
        val startNs = System.nanoTime()
        val total = java.util.concurrent.atomic.AtomicLong(0)
        // 稳态窗口：第一条流拿到首字节之后的 [OPENVPN_SPEED_WARMUP_MS] 才开始计数。
        //
        // 为什么（0.2.125，真机 2026-12-09 09:0x）：
        //   出口测速 442 KB/s，而 8 秒后引擎自检（同一条隧道、4 流稳态窗口）
        //   量到 2381 KB/s。差 5 倍不是链路变了，是口径不同 ——
        //   这里 4 条流各自新建 TCP+TLS，跨境 200ms RTT 下光握手就吃掉 2s 多，
        //   再加上慢启动，8 秒预算里前一半都在"建立"，算出来的当然偏低。
        //   偏低的读数会直接喂给「自动选最快出口」和自检判据，所以必须对齐。
        val firstByteNs = java.util.concurrent.atomic.AtomicLong(0)
        val warmNs = java.util.concurrent.atomic.AtomicLong(0)
        val warmupNs = OPENVPN_SPEED_WARMUP_MS * 1_000_000L

        // **必须并发多流**。单流 TCP 在跨境线路上被慢启动 + 丢包恢复拖死：
        // 200ms RTT 下 8 秒里往往只跑到几十 KB/s，而节点实际能给几百 KB/s。
        // 真机上「自动」就是被这个偏低的读数带着一路换点/选错节点，用户看到的
        // 是「明明能跑却只有 0.x 兆」。4 条并发能在一两秒内把带宽打满，读数才
        // 是节点真实能力，也才对得起「选最快的那个」这个要求。
        val jobs = (0 until SPEED_PROBE_STREAMS).map {
            launch(Dispatchers.IO) {
                var got = 0L
                try {
                    val conn = URL(
                        "https://speed.cloudflare.com/__down?bytes=" + OPENVPN_SPEED_PROBE_BYTES
                    ).openConnection() as HttpURLConnection
                    conn.connectTimeout = 5_000
                    conn.readTimeout = 4_000
                    conn.inputStream.use { ins ->
                        val buf = ByteArray(32 * 1024)
                        while (got < OPENVPN_SPEED_PROBE_BYTES) {
                            val n = ins.read(buf)
                            if (n <= 0) break
                            got += n
                            val now = System.nanoTime()
                            if (firstByteNs.compareAndSet(0L, now)) {
                                warmNs.compareAndSet(0L, now + warmupNs)
                            }
                            // 预热期内的字节只用来判断「通了没有」，不进吞吐
                            val w = warmNs.get()
                            if (w != 0L && now >= w) total.addAndGet(n.toLong())
                            if (elapsedMs(startNs) >= OPENVPN_SPEED_PROBE_BUDGET_MS) break
                        }
                    }
                } catch (t: Throwable) {
                    // 中途超时/断流都可能已经收到一部分：照样按实收字节算，
                    // 「有一点点但很慢」正是要判成慢的那种情况。
                    if (got <= 0) {
                        EngineBridge.note("[vpn] 测速流中断：${t.message ?: t.toString()}")
                    }
                }
            }
        }
        jobs.forEach { runCatching { it.join() } }

        val endNs = System.nanoTime()
        val steadyMs = warmNs.get().let { w -> if (w == 0L) 0L else (endNs - w) / 1_000_000 }
        val got = total.get()
        // 稳态窗口太短（例如整段都在预热期就结束了）→ 退回「总字节 ÷ 总耗时」，
        // 至少给一个能分档的数，而不是 0。
        if (steadyMs >= 300L) {
            if (got <= 0) 0L else got * 1000 / steadyMs
        } else {
            val ms = elapsedMs(startNs)
            if (got <= 0 || ms < 50) 0L else got * 1000 / ms
        }
    }

    private fun elapsedMs(startNs: Long): Long = (System.nanoTime() - startNs) / 1_000_000

    // pickOpenVPNCandidates / nodeSlotLabel 已抽到 OpenVpnNodePicker（Phase 3 重构）。

    /** 建 tun 的一种本机地址组合（见 establishOpenVpnTun 的候选列表）。 */
    private data class TunVariant(val addr: String, val withV6: Boolean, val label: String)

    /** 建 tun 的每一步都带上上下文抛错：日志里能直接看出是哪一步被系统拒绝。 */
    private inline fun vpnStep(what: String, block: () -> Unit) {
        try {
            block()
        } catch (t: Throwable) {
            throw IllegalStateException("$what 被拒绝：${t.message}", t)
        }
    }

    /**
     * 引擎在 OpenVPN 握手完成后回调这里，用服务器下发的参数建系统 VPN。
     *
     * 与普通模式的差别只有三点：地址来自节点（不是 172.16.0.2）、MTU 用隧道 MTU、
     * 路由/DNS 优先用服务器下发的。其余（分流、分应用、阻塞模式）保持一致。
     */
    private fun establishOpenVpnTun(
        address: String,
        prefixLen: Int,
        routesCsv: String,
        dnsCsv: String,
        mtu: Int,
    ): Int {
        val s = SettingsStore.load(this)
        val tunMtu = if (mtu in 576..9000) mtu else OPENVPN_TUN_MTU
        // 服务器 push 的 DNS 在隧道另一头，优先级最高；没有才用用户列表。
        val pushedDns = dnsCsv.split(',', ';').map { it.trim() }.filter { it.isNotEmpty() }

        // 本机 tun **不用**节点下发的地址（节点认它下发的那个，但系统经常拒绝配它：
        // 真机日志里 /32、/24、/16 全被 Vpn.jniSetAddresses 拒绝）。这里改用保留
        // 地址，再由引擎在包泵里做一对一替换（engine/warp/iprewrite.go）。
        //
        // 但**地址不能写死**：0.2.33 用 192.0.2.111/32 也被拒（同样一句
        // Cannot set address），说明撞的是「上一个 tun 接口残留的同一地址」，
        // 而且 v6 地址 fd00::1 每次都一样、最容易撞。所以这里按「越来越不可能撞」
        // 的顺序试几组，每组都换一个地址 + 可选关掉 v6：
        //
        //   ① 192.0.2.111 + v6      —— 正常情况，v6 也抓进来（防泄漏）
        //   ② 192.0.2.111 不带 v6   —— v6 地址残留导致被拒
        //   ③ 192.0.2.<随机> 不带 v6 —— v4 地址残留导致被拒
        //   ④ 198.18.0.<随机> 不带 v6 —— 整个网段都被系统记着
        //
        // 成功的那个地址会回填给引擎（setOpenVPNLocalAddr），包泵按它做替换，
        // 所以走哪一组都不影响连通性。
        // IPv6 有个内核硬约束：接口 MTU 必须 ≥ 1280（IPV6_MIN_MTU）。在
        // mtu < 1280 的接口上 `ip addr add <v6>` 直接 EINVAL，Android 侧看到的
        // 就是 Vpn.jniSetAddresses: **Cannot set address** —— 而且整个 establish
        // 一起失败。OpenVPN 出口的 tun MTU 是 1160，于是**每次连接**都必然
        // 「1/4 带 v6 失败 → 2/4 不带 v6 成功」白建一次 tun（2026-11-24 真机日志
        // 6 次连接 6 次一模一样）。
        //
        // 顺带修掉一个更严重的：旧代码在 s.ipv6=true 时**只给一组**候选（带 v6），
        // 一旦被拒就整次连接失败 —— 开了 IPv6 的 OpenVPN 出口 100% 连不上。
        val v6OK = tunMtu >= IPV6_MIN_MTU
        if (!v6OK) {
            EngineBridge.note(
                "[vpn] tun MTU=$tunMtu < $IPV6_MIN_MTU：本轮不配 v6 地址" +
                    "（内核不允许，硬加会被系统拒绝整次 establish）" +
                    if (s.ipv6) "；注意：设置里开了 IPv6，这条出口下 v6 只能直连或不可用" else ""
            )
        }
        val variants = buildList {
            add(
                TunVariant(
                    OPENVPN_TUN_LOCAL, v6OK,
                    if (v6OK) "保留地址 + v6" else "保留地址（MTU $tunMtu，不配 v6）",
                )
            )
            // 后面几组一律不带 v6：它们的用途是绕开「上一个 tun 接口还残留着
            // 同一个地址」（v6 的 fd00:1:... 每次一样，最容易撞）。
            add(TunVariant(OPENVPN_TUN_LOCAL, false, "保留地址，不带 v6"))
            add(TunVariant("192.0.2.${20 + (Math.random() * 220).toInt()}", false, "换地址，不带 v6"))
            add(TunVariant("198.18.0.${20 + (Math.random() * 220).toInt()}", false, "换网段，不带 v6"))
        }
        var last: Throwable? = null
        for ((i, v) in variants.withIndex()) {
            tunEstablishCount++
            EngineBridge.note(
                "[vpn] 第 $tunEstablishCount 次 establish（${i + 1}/${variants.size} " +
                    "${v.label}：tun=${v.addr}/32，节点下发=$address/$prefixLen, " +
                    "MTU=$tunMtu, 分流=${s.rulePolicy}）…"
            )
            try {
                val b = Builder()
                    .setSession(getString(R.string.app_name))
                    .setMtu(tunMtu)
                    .setBlocking(true)

                // 每一步都带上下文抛：失败时日志能直接看出是「地址被拒」还是
                // 「路由/分应用被拒」，不用再猜。
                vpnStep("addAddress(${v.addr}/32)") { b.addAddress(v.addr, 32) }

                // 路由策略复用同一套三档（全局/绕过大陆/黑名单）。
                vpnStep("路由策略(${s.rulePolicy})") { VpnPolicyBuilder.applyRoutePolicy(this, b, s) }

                // IPv6 只在用户开启时才抓：隧道没有 v6 出口时，抓进来等于黑洞，
                // AAAA 优先的应用（Chrome/Google 系）会先卡到超时再回退 v4。
                if (v.withV6 && s.ipv6) {
                    vpnStep("addAddress($TUN_ADDR_V6)") { b.addAddress(TUN_ADDR_V6, 128) }
                    vpnStep("addRoute(::/0)") { b.addRoute("::", 0) }
                }
                vpnStep("DNS") { VpnPolicyBuilder.applyDnsGuard(b, s, pushedDns) }
                vpnStep("分应用") { VpnPolicyBuilder.applySplit(b, s, packageName) }
                // OpenVPN 包泵也在本进程：不排除自身就会被自己的 tun 抓走。
                vpnStep("排除自身") { VpnPolicyBuilder.excludeSelf(b, s, packageName) }

                // 换点会反复走到这里：先把上一个 tun 关掉，再建新的。fd 的所有权始终在
                // 本类（tunPfd），引擎只借用 —— 否则同一个 fd 号被两边各关一次，就是
                // 真机日志里那个 fdsan SIGABRT。
                closeTun(sync = true)
                val pfd = b.establish()
                if (pfd == null) {
                    last = IllegalStateException("establish 返回 null（VPN 授权可能已被撤销）")
                    continue
                }
                val fd = pfd.fd
                synchronized(tunLock) {
                    tunPfd = pfd
                    tunFd = fd
                }
                EngineBridge.peek()?.let { e ->
                    // 必须回填 tun fd：引擎的延迟探测与出口看门狗（needRecover）只在
                    // tunFD>0 时工作 —— 漏掉这一步会得到「能上网但永远不会自动重连」。
                    e.setTunFD(fd.toLong())
                    // 告诉引擎 tun 上实际用的地址，包泵据此做地址替换。
                    e.setOpenVPNLocalAddr(v.addr)
                    e.setVPNState(true)
                    EngineBridge.refresh(e)
                }
                EngineBridge.note(
                    "[vpn] OpenVPN 系统 VPN 已启用（tun=${v.addr}/32 ← 节点 $address, " +
                        "tun fd=$fd, MTU=$tunMtu${if (v.withV6) "" else "，本轮未抓 v6"}）"
                )
                return fd
            } catch (t: Throwable) {
                last = t
                val cause = t.cause?.message
                EngineBridge.note(
                    "[vpn] establish 失败（${t.javaClass.simpleName}: ${t.message}" +
                        (if (cause.isNullOrBlank()) "" else " / $cause") + "）"
                )
            }
        }
        EngineBridge.note(
            "[vpn] OpenVPN 建 tun 失败（已试 ${variants.size} 种地址组合）：${last?.message}"
        )
        return -1
    }

    /** 引擎的建 tun 回调（在 Go 的连接 goroutine 上调用）。 */
    /**
     * Psiphon 的建 tun 回调：**上游建好之后**才会被调用（见 engine/warp/psiphon.go）。
     *
     * 参数全部忽略 —— Psiphon 的 tun 用自己的固定地址与 1500 的 MTU，传进来的只是
     * 占位值。顺序不能反：提前 establish 会让系统 VPN 立刻接管路由，那条 WARP
     * 上游的 UDP 即使 protect 了也会在建立窗口里被丢（真机日志：14 个端点全部
     * 「握手成功、数据面不通」）。
     */
    private val psiphonTunProvider = object : com.xiaohe.engine.TunProvider {
        override fun establishTun(
            address: String,
            prefixLen: Long,
            routesCSV: String,
            dnsCSV: String,
            mtu: Long,
        ): Long {
            // 取消/断开之后 Go 侧仍可能走到这里：绝不能再建一个没人回收的 tun。
            if (!allowTunEstablish) {
                EngineBridge.note("[vpn] 本轮连接已取消，拒绝再建系统 VPN（避免图标/fd 残留）")
                return -1L
            }
            return try {
                val s = SettingsStore.load(this@WarpVpnService)
                val fd = establishTun(s, psiphon = true, proto = s.proto)
                if (fd > 0) {
                    // tunFd 已在 establishTun 里随 pfd 一起交接（同一把锁），不要重复写。
                    // 必须回填引擎状态：首页那行「系统 VPN 未启用（流量不会走隧道）」
                    // 和出口看门狗（needRecover）读的都是它。Psiphon 分支是「先上游、
                    // 后建 tun」，startConnect 里那段回填根本没机会执行 —— 漏了这一步
                    // 就会出现「能上网、IP 也是赛风，界面却说没启用」。
                    EngineBridge.peek()?.let { e ->
                        runCatching {
                            e.setTunFD(fd.toLong())
                            e.setVPNState(true)
                        }
                        EngineBridge.refresh(e)
                    }
                    EngineBridge.note("[vpn] Psiphon 系统 VPN 已启用（tun fd=$fd）")
                }
                fd.toLong()
            } catch (t: Throwable) {
                EngineBridge.note("[vpn] Psiphon 建 tun 异常：${t.javaClass.simpleName}: ${t.message}")
                -1L
            }
        }
    }

    private val openvpnTunProvider = object : com.xiaohe.engine.TunProvider {
        override fun establishTun(
            address: String,
            prefixLen: Long,
            routesCSV: String,
            dnsCSV: String,
            mtu: Long,
        ): Long {
            if (!allowTunEstablish) {
                EngineBridge.note("[vpn] 本轮连接已取消，拒绝再建系统 VPN（避免图标/fd 残留）")
                return -1L
            }
            return establishOpenVpnTun(
                address,
                prefixLen.toInt(),
                routesCSV,
                dnsCSV,
                mtu.toInt(),
            ).toLong()
        }
    }

    /**
     * 建立系统 VPN，并把 fd 借给引擎读写（**所有权仍在本类**，见 [tunPfd]）。
     *
     * 换点前先 [closeTun]：新 tun 建立时旧的一定要先关掉，否则旧 fd 会一直挂在
     * 系统 VPN 上，几次之后 fd 号被复用，谁关谁都说不清了。
     */
    /**
     * 为 mihomo 的 tun 入站建系统 VPN（订阅模式 / WARP 模式 + OpenVPN 都用它）。
     *
     * 只做一件事：把「MTU 1280 + 地址 198.18.0.1/30」这两个与内核配置强绑定的
     * 参数固定下来，避免调用点各自传错（0.2.95 之前 WARP + OpenVPN 用 172.16.0.2，
     * gVisor 直接丢包）。
     */
    private fun establishTunForMihomo(s: AppSettings, proto: String): Int =
        establishTun(s, false, proto, forMihomo = true)

    /**
     * 系统 tun 该用多大 MTU —— **唯一入口**（0.2.103）。
     *
     * 抽出来是因为以前有两处各算一遍：`establishTun` 里算一次真的用，
     * 建完之后打日志时又算一次。0.2.101 给 wwarp 加了分支，只改了前者，
     * 于是日志里同一张网卡先打 `MTU=1200` 再打 `MTU=1280` —— 排查时
     * 一眼看去像「建了两次 tun、后一次把前一次覆盖了」，白白绕了一圈。
     */
    private fun tunMtuFor(
        proto: String,
        psiphon: Boolean,
        s: AppSettings,
        forMihomo: Boolean = false,
    ): Int = when {
        // mihomo 接管 tun 时也要看出口（0.2.134）。
        //
        // 0.2.133 把 s.openvpn 分支加在 forMihomo **之后**，而 WARP+OpenVPN 正是
        // 走 forMihomo=true 这条路 → 分支永远命中不到，接口 MTU 还是 1280
        // （真机 2026-12-11 日志：`系统 VPN 已启用（tun fd=200, MTU=1280）`，
        // 而 mihomo 那边已经按 1192 起了 —— 两端不一致，大包照样丢）。
        forMihomo -> if (s.openvpn) OPENVPN_TUN_MTU else SUB_TUN_MTU
        // 有 OpenVPN 出口就按出口 MTU 建 tun（0.2.133）。
        //
        // 以前这里落到默认 s.mtu=1280：本机内核按 1280 切 TCP 段（MSS≈1240），
        // 而「WARP 前置 → OpenVPN 家宽节点」这条路只能承载 1192 的载荷 ——
        // 超出的段在双跳封装里被**静默丢弃**（PMTUD 被隧道挡住，不回 ICMP）。
        // 表现就是「小请求正常、大包全丢」：Google Play 的 TLS 握手/证书链、
        // HTTP/2 大帧全卡住，普通网页因为分段小看起来还行
        // （用户 2026-12-11：xehn 连通后 Google Play 无连接，换 v2rayN 正常）。
        //
        // 1160 比 1192 更保守：一个包正好落进一个外层段，不再二次分片
        // （见 OPENVPN_TUN_MTU 的算式）。订阅模式+OpenVPN 时 mihomo 接管 tun，
        // 引擎侧 startNativeWARPOpenVPNKernel 也写同一个上限，两边一致。
        s.openvpn -> OPENVPN_TUN_MTU
        psiphon -> PSIPHON_TUN_MTU
        // MASQUE 的 tun MTU 必须比普通模式小：每个 IP 包会封装成一个 CONNECT-IP
        // DATAGRAM（+ contextID + QUIC + UDP + IP 头），1280 的内层包在外层 v6
        // 路径上直接超限被丢 —— 见 engine/warp/masque.go 的 masqueMaxTunMTU。
        proto.startsWith("masque") -> masqueTunMtu(s)
        // 订阅模式：tun MTU 必须与内核配置里的 tun.mtu 一致。
        // subout.BuildConfig 对订阅模式固定写 1280（出站链路的封装余量按 1280
        // 算），用户改「MTU」设置只影响普通 WARP 模式。两边不一致时内核按自己
        // 的 MTU 切包、而接口按另一个值收 —— 超过那个值的包整包丢弃，
        // 表现为「大请求（下载/上传）失败、小请求正常」。
        s.isSubscription -> SUB_TUN_MTU
        // WARP-in-WARP：内层还要再套一层，接口 MTU 必须减掉嵌套开销。
        // 不减的话握手能过（包小）、数据全丢（包满）—— 见 WWARP_NESTED_OVERHEAD。
        proto == "wwarp" -> (s.mtu - WWARP_NESTED_OVERHEAD).coerceAtLeast(576)
        else -> s.mtu
    }

    /**
     * 建立系统 VPN 并返回 fd。
     *
     * [forMihomo] 为 true 时按「mihomo 原生出站的 tun 入站」建：MTU 与地址都取
     * 订阅模式那套（1280 / 198.18.0.1/30），因为内核的 `tun.inet4-address`
     * 写死了 198.18.0.1/30，地址不一致会被 gVisor 静默丢弃。
     *
     * WARP 模式 + OpenVPN（0.2.96 起）就走这条路：系统的 tun 只是「把 App 的包
     * 喂给 mihomo」的入口，OpenVPN 服务端下发的 ifconfig 由内核自己的 netstack
     * 实现，与这张网卡的地址无关。
     */
    // 0.2.242（审计 P1）：单打一行 establishTun 耗时，用来区分退出重连后那 ~850ms
    // 是花在「系统回收旧 tun / 建新 tun」还是后面的 refresh。
    private fun establishTun(
        s: AppSettings,
        psiphon: Boolean,
        proto: String,
        forMihomo: Boolean = false,
    ): Int {
        val started = System.nanoTime()
        val fd = establishTunRaw(s, psiphon, proto, forMihomo)
        val ms = (System.nanoTime() - started) / 1_000_000
        EngineBridge.note(
            "[vpn] establishTun 耗时 ${ms}ms（fd=$fd，MTU=${tunMtuFor(proto, psiphon, s, forMihomo)}，" +
                "forMihomo=$forMihomo" +
                // 0.2.244（审计 P1-a）：复连 596–930ms vs 首连 19ms，差别只可能在
                // 「落到第几组候选」「最后一组前那 400ms 等待」上，必须写在这一行里。
                (if (lastTunHit.isNotEmpty()) "，$lastTunHit" else "") + "）"
        )
        return fd
    }

    /** 0.2.244：最近一次 establishTunRaw 命中的候选组与耗时（写进上面的耗时行）。 */
    @Volatile
    private var lastTunHit: String = ""

    private fun establishTunRaw(
        s: AppSettings,
        psiphon: Boolean,
        proto: String,
        forMihomo: Boolean = false,
    ): Int {
        val mtu = tunMtuFor(proto, psiphon, s, forMihomo)

        // 候选地址（2026-11-11 用户日志：masque / masque-x2 反复
        // `establish 异常: Cannot set address`，而 wg / awg 同一时刻正常）。
        //
        // 根因是**上一个 tun 接口还没被系统回收**时，新接口再配同一个地址会被拒。
        // 每次都一样的是 v6 地址 `fd00:1:...`，所以它最容易撞；v4 的 172.16.0.2
        // **不能换**（引擎的 netstack 设备地址固定是它，换了回程包在内核里没有归属，
        // 等于连上就断），能换的只有「要不要 v6」+「等一会儿再试」。
        // 订阅出口：tun 地址必须和内核期望的一致。
        //
        // mihomo 的 tun 本地地址取自 dns.FakeIPRange（默认 198.18.0.1/16，取 /30），
        // 也就是 **198.18.0.1/30**；而普通模式的 172.16.0.2 是 WARP netstack 的设备
        // 地址。两者不一致时 gvisor 栈不认这个网卡，包会被静默丢弃 ——
        // 现象正是用户报的「已连接、出口 IP 获取中、上下行 0 B/s」。
        // 订阅出口：tun 地址必须等于 mihomo 的 tun 本地地址（dns.FakeIPRange 取 /30
        // → 198.18.0.1/30），否则 gVisor 栈不认这张网卡。
        val tunV4 = if (s.isSubscription || forMihomo) SUB_TUN_V4 else TUN_ADDR_V4
        val tunBits = if (s.isSubscription || forMihomo) 30 else 32
        // 同上（见 establishOpenVpnTun 的说明）：MTU < 1280 的接口不能配 v6 地址。
        // MASQUE 走 v6 传输时 tun MTU 是 1160，旧代码在 s.ipv6=true 下只给一组
        // 候选（带 v6）→ 每次都抛 Cannot set address 且没有任何回退，
        // 正是 docs/pitfalls.md 第 33 节那串「masque 反复 establish 异常」。
        val v6OK = mtu >= IPV6_MIN_MTU
        if (!v6OK && s.ipv6) {
            EngineBridge.note(
                "[vpn] tun MTU=$mtu < $IPV6_MIN_MTU：本轮不配 v6 地址" +
                    "（内核不允许，硬加会被系统拒绝整次 establish）"
            )
        }
        val variants = buildList {
            if (v6OK) {
                add(TunVariant(tunV4, true, if (s.subExit) "订阅出口地址 + v6" else "默认地址 + v6"))
            }
            add(TunVariant(tunV4, false, if (v6OK) "不带 v6" else "MTU $mtu，不配 v6"))
            add(TunVariant(tunV4, false, "不带 v6，等旧接口回收后重试"))
        }
        var last: Throwable? = null
        lastTunHit = ""
        for ((i, v) in variants.withIndex()) {
            // 0.2.244（审计 P1-a）：逐组计时。原来只有整次 establishTun 一个总数，
            // 首连 19ms、复连 596–930ms 的差额落在哪一组、哪一步，日志里没有落点。
            val groupStart = System.nanoTime()
            var sleptMs = 0L
            // 0.2.245：把「本组 Xms」再拆成三截 —— 真机 0.2.244 复连稳定 2.90–3.11s
            // 且都命中第 1 组，先要看清是路由策略（数千次 excludeRoute）还是
            // b.establish() 本身在烧时间，再决定要不要把分流下沉给 mihomo。
            var routeMs = 0L
            var closeMs = 0L
            var estMs = 0L
            if (i == variants.size - 1) {
                // 最后一组先等 400ms：系统回收旧 tun 是异步的，紧接着 establish
                // 就是日志里那串「连续 Cannot set address」的成因。
                val sleepStart = System.nanoTime()
                runCatching { Thread.sleep(400) }
                sleptMs = (System.nanoTime() - sleepStart) / 1_000_000
                EngineBridge.note(
                    "[vpn] 最后一组前等旧 tun 接口回收 ${sleptMs}ms（第 ${i + 1}/${variants.size} 组 ${v.label}）"
                )
            }
            try {
                val b = Builder()
                    .setSession(getString(R.string.app_name))
                    .setMtu(mtu)
                    .setBlocking(true)
                vpnStep("addAddress(${v.addr}/$tunBits)") { b.addAddress(v.addr, tunBits) }

                // 路由策略：VpnService 只有一种表达方式 —— **加了路由的网段才进 tun**，
                // 没加的直接走物理网卡。三种规则模式就是三份路由集合。
                val routeStart = System.nanoTime()
                // 0.2.246：forMihomo 时由内核做分流（规则在 startNativeWARPOpenVPNKernel
                // 里交给 mihomo），系统 VPN 只导 0.0.0.0/0 —— 省掉数千次 excludeRoute。
                vpnStep("路由策略(${s.rulePolicy})") {
                    VpnPolicyBuilder.applyRoutePolicy(this, b, s, forMihomo)
                }
                routeMs = (System.nanoTime() - routeStart) / 1_000_000

                // IPv6 只在**用户真的开了 v6** 时才抓进隧道。
                //
                // 之前为了「防泄漏」在 v6 关闭时也加 ::/0 + v6 地址（fail closed），
                // 但隧道本身没有 v6 出口（WARP/MASQUE 走 v4，mihomo tun 只配了
                // inet4-address）：所有 AAAA 连接进 tun 后直接黑洞。Chrome / Google
                // 系优先 v6，于是先卡到超时才回退 v4 —— 用户看到的就是
                // 「能打开百度（只有 A 记录），打不开谷歌/YouTube」。
                //
                // 取舍：v6 关闭时不抓，v6 连接走物理网卡（属泄漏，但可用）。
                // 要既不泄漏又可用，就把设置里的 IPv6 打开。
                if (v.withV6 && s.ipv6) {
                    vpnStep("addAddress($TUN_ADDR_V6)") { b.addAddress(TUN_ADDR_V6, 128) }
                    vpnStep("addRoute(::/0)") { b.addRoute("::", 0) }
                } else if (v.withV6 && !s.ipv6) {
                    EngineBridge.note("[vpn] IPv6 未开启：不抓 ::/0（避免 AAAA 连接进隧道黑洞，导致网页打不开）")
                }
                vpnStep("DNS") { VpnPolicyBuilder.applyDnsGuard(b, s, emptyList()) }
                vpnStep("分应用") { VpnPolicyBuilder.applySplit(b, s, packageName) }
                // 数据面内核和 App 在同一个进程里：必须把自己排除出 VPN，
                // 否则 mihomo 连节点的 socket 会被自己的 tun 抓走（自己抓自己）。
                vpnStep("排除自身") { VpnPolicyBuilder.excludeSelf(b, s, packageName) }

                // 新的一步之前先把上一个 tun 关掉：fd 只归本类所有。
                val closeStart = System.nanoTime()
                closeTun(sync = true)
                closeMs = (System.nanoTime() - closeStart) / 1_000_000
                val estStart = System.nanoTime()
                val pfd = b.establish()
                estMs = (System.nanoTime() - estStart) / 1_000_000
                if (pfd == null) {
                    EngineBridge.note("[vpn] establish 返回 null（VPN 授权可能已被撤销）")
                    continue
                }
                val fd = pfd.fd
                synchronized(tunLock) {
                    tunPfd = pfd
                    tunFd = fd
                }
                EngineBridge.note(
                    "[vpn] 系统 VPN 已启用（tun fd=$fd, MTU=$mtu" +
                        (if (i > 0) "，第 ${i + 1} 组：${v.label}" else "") + "）"
                )
                lastTunHit = "命中第 ${i + 1}/${variants.size} 组（${v.label}）" +
                    "本组 ${(System.nanoTime() - groupStart) / 1_000_000}ms" +
                    "，路由 ${routeMs}ms，关旧 ${closeMs}ms，建接口 ${estMs}ms" +
                    (if (sleptMs > 0) "，其中等待 ${sleptMs}ms" else "")
                return pfd.fd
            } catch (t: Throwable) {
                last = t
                EngineBridge.note(
                    "[vpn] establish 失败（${i + 1}/${variants.size} ${v.label}）：" +
                        "${t.javaClass.simpleName}: ${t.message}" +
                        "（本组 ${(System.nanoTime() - groupStart) / 1_000_000}ms" +
                        "，路由 ${routeMs}ms，关旧 ${closeMs}ms，建接口 ${estMs}ms" +
                        (if (sleptMs > 0) "，其中等待 ${sleptMs}ms" else "") + "）" +
                        if (i + 1 < variants.size) "，换下一组再试" else ""
                )
            }
        }
        lastTunHit = "${variants.size} 组全部未成，最后一次：${last?.javaClass?.simpleName}: ${last?.message}"
        EngineBridge.note("[vpn] establish 异常: ${last?.message}")
        return -1
    }

    /**
     * 当前**物理网络**的网卡名（wlan0 / rmnet_data0 …）；拿不到返回空串。
     *
     * 不能用 `activeNetwork`：系统 VPN 建起来之后它就是我们自己的 tun（日志里
     * 第二次连接拿到的是 `tun0`），把它交给 mihomo 当 interface-name，内核的
     * 所有出口 socket 会直接写回自己的 tun —— 表现就是「VPN 图标亮着、所有网站
     * 打不开」。所以这里遍历全部网络，**排除 VPN 传输类型**，优先 Wi-Fi、其次蜂窝。
     */
    private fun activeInterfaceName(): String = runCatching {
        val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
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

    /** 当前是否存在可用的物理（非 VPN）网络（0.2.227）。 */
    private fun hasUsablePhysicalNetwork(): Boolean = runCatching {
        val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            ?: return@runCatching false
        cm.allNetworks.any { n ->
            val caps = cm.getNetworkCapabilities(n) ?: return@any false
            caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) &&
                !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
        }
    }.getOrDefault(false)

    /**
     * 出口看门狗：引擎判定「连续探测失败且无数据流动」后会在快照里置 needRecover，
     * 这里负责**断开 → 换端点 → 重连**。
     *
     * 为什么不放在 Go 里：tun 是 VpnService 建的，重连必须重新 establish()。
     *
     * 为什么有次数上限：链路被整体掐断时，无限重连只会耗电、刷日志，界面还一直显示
     * 「在连」—— 用户实测就是这样（39 分钟、0 B、网页打不开）。5 分钟内 3 次还不行
     * 就停手并把原因写清楚。
     */
    private fun startWatchdog() {
        watchdog?.cancel()
        watchdog = scope.launch {
            var attempts = 0
            var windowStart = System.currentTimeMillis()
            var lastRecoverAt = 0L
            var stableTicks = 0
            /** 「tun 已建、连接还在跑」这条解释性日志的限流（0.2.151）。 */
            var lastBusyTunNoteAt = 0L
            while (isActive) {
                // 自适应间隔（Phase 5 电池优化）：
                //  - 有异常（needRecover / 未连接 / tun 残留）：5s（快速响应）
                //  - 稳定运行（已连接、无异常、连续 6 轮无异常）：15s（省唤醒）
                val preSnap = EngineBridge.state.value
                val preHasTun = synchronized(tunLock) { tunPfd != null }
                val urgent = preSnap.needRecover || !preSnap.isConnected || preHasTun
                val tickMs = if (!urgent && stableTicks >= 6) 15_000L else WATCHDOG_TICK_MS
                delay(tickMs)
                val snapshot = EngineBridge.state.value
                // 后台自动测速正在量当前出口/探测候选时，先让这一轮测速收尾。
                // 否则看门狗可能在后台出口测速进行时断开重连，两边
                // 抢同一套引擎长任务/全局 tunFD；最多等一轮测速（十几秒）再恢复。
                if (autoSpeedProbeActive) {
                    stableTicks = 0
                    continue
                }
                // 兜底：会话已经结束（idle/error）但系统 VPN 还挂着 —— 任何遗漏的
                // 失败/取消路径都不能留下「连接失败、状态栏钥匙还亮着」。
                //
                // **但必须排除「本轮连接还在跑」（0.2.151）**。旧注释写的是
                // 「连接建立中的 tun 不会命中（同在主线程，状态会先变 connecting）」——
                // 这句话对订阅模式不成立：订阅模式（含 OpenVPN 出口）的顺序是
                //   ① establish 系统 tun → ② 拉订阅 / 读缓存（prepareSubNodes，可能几十秒）
                //   → ③ 才 e.startSubMode(fd)
                // ②那段里引擎状态**仍然是 idle**，而 tun 已经挂上了。于是 watchdog
                // 每 5 秒就把本轮刚建好的 tun 当成「残留」关掉、还 stopSelf()；
                // 紧接着 startSubMode 拿着已关闭的 fd 去 dup：
                //
                //   [tunnel] 系统 tun 已失效（bad file descriptor）：连接多半已被取消
                //
                // 真机 2026-12-11 的表现正是「每次连接都这样死一次、每次约 3 秒」，
                // 用户看到的是「点了没反应 / 一直连不上」。判据改成「没有任何正在
                // 进行的连接协程」才算残留（connectJob 是连接流水线，subExitJob 是
                // 订阅出口那一轮；订阅模式下两者指向同一个 Job）。
                val busy = connectJob?.isActive == true || subExitJob?.isActive == true ||
                    autoSpeedSwitchJob?.isActive == true
                val hasTun = synchronized(tunLock) { tunPfd != null }
                if (hasTun && busy) {
                    // 说明这张 tun 是本轮刚建的、连接还没走完 —— 不清理，但记一笔，
                    // 免得下次看日志时把「tun 挂着 + idle」又误判成残留。
                    val busyNoteNow = System.currentTimeMillis()
                    if (busyNoteNow - lastBusyTunNoteAt > 30_000L) {
                        lastBusyTunNoteAt = busyNoteNow
                        EngineBridge.note(
                            "[vpn] 系统 VPN 已建好、连接仍在进行中（不当作残留清理）"
                        )
                    }
                }
                if (hasTun && !busy && (snapshot.state == "idle" || snapshot.state == "error")) {
                    stableTicks = 0
                    EngineBridge.note("[vpn] 会话已结束但系统 VPN 仍开启，自动关闭（兜底）")
                    allowTunEstablish = false
                    EngineBridge.peek()?.let { e ->
                        runCatching { e.setVPNState(false) }
                        EngineBridge.refresh(e)
                    }
                    closeTun()
                    stopForegroundCompat()
                    stopSelf()
                    continue
                }
                if (!snapshot.needRecover) { stableTicks++; continue }
                stableTicks = 0
                // 只有「真的已连接、且没有正在进行的连接协程」才允许重连。
                // 旧代码不检查状态，Psiphon 还在建上游 / 订阅出口还在拉订阅时
                // 就会被当成「出口长时间无数据」，每 5 秒叠一轮新连接 —— 真机
                // 日志里 [subout] 与 [tunnel] Psiphon 同时跑、tun fd 被反复换，
                // 最后 fdsan SIGABRT，就是这么来的。
                if (!snapshot.isConnected || connectJob?.isActive == true) continue
                // 健康守护关掉时只记录，不自动断开重连（按流量计费/需要绝对稳定的
                // 场景，重连本身比断流更糟）。
                if (!SettingsStore.load(this@WarpVpnService).healthGuard) {
                    EngineBridge.note("[vpn] 出口异常，但「健康守护」已关闭：只记录，不自动重连")
                    continue
                }
                val now = System.currentTimeMillis()
                // 重连本身要几十秒：needRecover 是粘滞标记，不能每 5 秒又触发一轮。
                if (now - lastRecoverAt < 20_000L) continue
                if (now - windowStart > RECOVER_WINDOW_MS) {
                    windowStart = now
                    attempts = 0
                }
                if (attempts >= RECOVER_MAX) {
                    // 停止重试 = 放弃这条连接：系统 VPN 也必须一起收掉，
                    // 否则留下一个「图标亮着、一个包都不通」的假连接。
                    teardownAfterFailure(
                        "5 分钟内已自动重连 $attempts 次仍不稳定，停止自动重试" +
                            "（建议手动断开后重连，或把协议换成 AmneziaWG）"
                    )
                    break
                }
                attempts++
                stableTicks = 0
                lastRecoverAt = now
                // 0.2.227：已连接阶段也可能收到本地失效判定（旧 socket 已关闭 /
                // 网络不可达）。它和“出口长时间无数据”的恢复路径相同，但日志与
                // 等待策略必须区分，避免用户以为链路自然卡死。
                val localFailure = snapshot.localSessionFailure
                if (localFailure) {
                    EngineBridge.note("[vpn] 本地会话失效（旧 socket/网络不可达），自动重建（第 $attempts 次）")
                } else {
                    EngineBridge.note("[vpn] 出口长时间无数据，自动重连（第 $attempts 次）")
                }
                val s = SettingsStore.load(this@WarpVpnService)
                // 让上一轮立即失效：取消它的协程、禁止 Go 回调再建 tun。
                // 以前只 disconnect 不取消，旧协程还会在 600ms 后把新连接覆盖掉。
                invalidateConnect()
                EngineBridge.peek()?.let { e ->
                    // 先断开：关掉 tun，系统 VPN 会短暂消失；紧接着 establish 新的。
                    // 端点缓存由引擎在 Connect 开头清掉（不再优先试死掉的那个）。
                    e.disconnect()
                    e.setVPNState(false)
                    EngineBridge.refresh(e)
                }
                closeTun()
                delay(600)
                if (localFailure) {
                    // 断网恢复过渡期：先等物理网络可用（最多 60s），再等一会儿让
                    // 网络稳定，避免刚恢复就批量判死中继（0.2.227）。
                    var waited = 0L
                    while (isActive && waited < 60_000L && !hasUsablePhysicalNetwork()) {
                        if (waited == 0L) {
                            EngineBridge.note("[vpn] 当前没有可用物理网络，等待网络恢复后再重建")
                        }
                        delay(500)
                        waited += 500
                    }
                    delay(LOCAL_RECOVER_SETTLE_MS)
                }
                startConnect(
                    Intent(this@WarpVpnService, WarpVpnService::class.java).apply {
                        action = ACTION_CONNECT
                        putExtra(EXTRA_PROTO, s.proto)
                        putExtra(EXTRA_PSIPHON, s.psiphon)
                        putExtra(EXTRA_OPENVPN, s.openvpn)
                        putExtra(EXTRA_LOCAL_RECOVERY, localFailure)
                    }
                )
            }
        }
    }

    /**
     * 连接失败的收尾：断开引擎 → 关 tun（= 系统 VPN 消失）→ 停前台服务。
     *
     * 为什么必须这么做：VPN 模式（psiphon / masque / wwarp / wg / awg）的系统 VPN 是
     * 在 `connect()` **之前**建立的，而引擎只把会话状态打成 `error` —— 它碰不到
     * tun fd（fd 归 Kotlin 的 ParcelFileDescriptor）。不在这里收，用户看到的就是
     * 「连接失败，系统 VPN 却一直连着」，所有流量继续流进一个没人读的 tun。
     *
     * 与 [shutdown] 的区别：这里**不取消** connectJob（调用点就在这个协程里，
     * 取消自己会在下一个挂起点抛 CancellationException），也不写「正常退出」标记。
     */
    private fun teardownAfterFailure(reason: String) {
        EngineBridge.note("[vpn] $reason；关闭系统 VPN（失败不留残留）")
        // 失败之后一律禁止 Go 回调再 establish：这是「失败了图标还在」的最后一环。
        invalidateConnect(cancelJob = false)
        EngineBridge.peek()?.let { engine ->
            runCatching { engine.disconnect() }
            runCatching { engine.setVPNState(false) }
            EngineBridge.refresh(engine)
        }
        closeTun()
        updateNotification()
        stopForegroundCompat()
        stopSelf()
    }

    private fun shutdown() {
        // 幂等：onRevoke（系统撤销 / 起了别的 VPN）和 onDestroy 都会走到这里，
        // 真机日志里 `[app] 正常退出…` 每次都成对打两遍。重复执行本身不算错
        // （disconnect / closeTun 都幂等），但「正常退出」标记是 CrashGuard 判断
        // 上次是否正常结束的依据，重复写会掩盖真正的异常次数，也没必要。
        if (shuttingDown) return
        shuttingDown = true
        // 正常退出的标记：下次启动时 CrashGuard.markStart 靠它区分「上次是自己
        // 停的」还是「上次被崩溃/系统杀掉」。
        EngineBridge.note(CrashGuard.SHUTDOWN_MARK + "（服务停止，OpenVPN establish $tunEstablishCount 次）")
        // 先掐掉还在「等连接结果 / 测速」的那一轮，否则它会在断开之后再
        // 发起一次 connect（表现就是「点了断开又自己连上」）；同时让 Go 侧
        // 的建 tun 回调失效，避免断开之后 tun 又被建出来、VPN 图标不消失。
        invalidateConnect()
        // 0.2.248：invalidateConnect 里已经先 stopLeakWatch() 了；这里再显式写一句，
        // 让「服务停止」这条路不依赖那个调用顺序（漏掉就又会有残留 collector）。
        stopLeakWatch()
        watchdog?.cancel()
        watchdog = null
        EngineBridge.peek()?.let { engine ->
            engine.disconnect()
            engine.setVPNState(false)
            EngineBridge.refresh(engine)
        }
        // 引擎只借用 tun fd，关它是本类的责任：不关的话系统 VPN 会一直挂着。
        closeTun()
        stopForegroundCompat()
        stopSelf()
    }

    /** 用户在系统设置里撤销授权，或启用了别的 VPN：必须收干净。 */
    override fun onRevoke() {
        EngineBridge.note("[vpn] 系统撤销了 VPN 授权，正在断开")
        shutdown()
        super.onRevoke()
    }

    override fun onDestroy() {
        shutdown()
        scope.cancel()
        super.onDestroy()
    }

    // -----------------------------------------------------------------------
    // 通知
    // -----------------------------------------------------------------------

    private fun ensureChannel() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val nm = getSystemService(NotificationManager::class.java) ?: return
        if (nm.getNotificationChannel(CHANNEL_ID) != null) return
        val ch = NotificationChannel(
            CHANNEL_ID,
            getString(R.string.channel_name),
            NotificationManager.IMPORTANCE_LOW,
        )
        ch.setShowBadge(false)
        nm.createNotificationChannel(ch)
    }

    private fun startForegroundSafely(text: String) {
        ensureChannel()
        val notif = buildNotification(text)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            // specialUse 类型：与 manifest 的 foregroundServiceType 必须一致。
            startForeground(NOTIF_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(NOTIF_ID, notif)
        }
    }

    private fun updateNotification() {
        val nm = getSystemService(NotificationManager::class.java) ?: return
        val s = EngineBridge.state.value
        val text = when {
            s.isConnected && s.exitIp.isNotEmpty() -> "${getString(R.string.notif_connected)} · ${s.exitIp}"
            s.isConnected -> getString(R.string.notif_connected)
            s.isBusy -> getString(R.string.notif_connecting)
            else -> getString(R.string.notif_disconnected)
        }
        nm.notify(NOTIF_ID, buildNotification(text))
    }

    private fun stopForegroundCompat() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            stopForeground(STOP_FOREGROUND_REMOVE)
        } else {
            @Suppress("DEPRECATION")
            stopForeground(true)
        }
    }

    private fun buildNotification(text: String): Notification {
        val open = PendingIntent.getActivity(
            this,
            0,
            Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        val disconnect = PendingIntent.getService(
            this,
            1,
            Intent(this, WarpVpnService::class.java).setAction(ACTION_DISCONNECT),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_vpn_notification)
            .setContentTitle(getString(R.string.app_name))
            .setContentText(text)
            .setContentIntent(open)
            .addAction(0, getString(R.string.action_disconnect), disconnect)
            .setOngoing(true)
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .build()
    }
}
