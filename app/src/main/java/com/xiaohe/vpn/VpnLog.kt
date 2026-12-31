package com.xiaohe.vpn

import android.content.Context
import java.io.BufferedWriter
import java.io.File
import java.io.FileOutputStream
import java.io.OutputStreamWriter
import java.io.PrintWriter
import java.io.RandomAccessFile
import java.io.StringWriter
import java.util.ArrayDeque

/**
 * 日志落盘 + 崩溃记录。
 *
 * 为什么必须有：**闪退之后内存里的日志随进程一起消失**。2026-11-01 真机测试里
 * OpenVPN 出口第 5 次 establish 之后进程直接没了，界面上什么都看不到 ——
 * 而日志面板原来只活在 `EngineBridge._state`（内存 StateFlow）里。
 *
 * 规则（用户明确要求）：
 *  - 每写一行就落盘（flush），崩溃时最后一行也留得住；
 *  - **自动清理一律不做**：退出、重启、重连都不删；只有界面上点「清空日志」才删；
 *  - 位置固定：`filesDir/logs/vpn.log`（重装 App 才会消失）；
 *  - 未捕获的 Java/Kotlin 异常额外写一份 `crash.log`，带完整堆栈。
 *
 * 注意：这里是**日志**，任何 IO 失败都必须自己吞掉 —— 不能让写日志把主流程带崩。
 */
object VpnLog {

    private const val DIR = "logs"
    private const val NAME = "vpn.log"
    private const val CRASH_NAME = "crash.log"
    private const val MAX_LOG_BYTES = 512L * 1024L
    private const val TRIM_KEEP_BYTES = 256L * 1024L
    private const val TRIM_CHECK_EVERY = 200

    /** logcat 镜像用的 tag；抓日志：`adb logcat -s XEHN:I`。 */
    private const val LOGCAT_TAG = "XEHN"

    /**
     * 洪泛闸门（0.2.107 卡死/日志被刷掉的真凶）。
     *
     * 实测（0.2.106 真机，会话末尾 22 秒）：日志里 **106912 行**都是
     * `[mihomo] ... write ICMPv4 echo request ...`，约 5000 行/秒。
     * 每一行都要走一次 `Log.i`（binder 到 logd）+ 一次文件 `flush()`，
     * 而且两件事都在同一把 [lock] 里串行。后果有两个，用户都能直接看到：
     *
     *  1) logd 环形缓冲被 1.4 MB/s 灌满，**连接开始阶段的日志全被挤掉** ——
     *     出去一抓只有最后 20 秒，等于没有现场；
     *  2) 主线程只要调一次 `note()`（要抢同一把锁、等一次 Log.i），
     *     logd 一堵主线程就跟着堵 —— 这是「界面卡住不动但日志还在跑」的温床。
     *
     * 规则：**同一类消息（数字抹平后）每秒最多 [DUP_MAX_PER_SEC] 条，
     * 全部日志每秒最多 [RATE_MAX_PER_SEC] 条**；被丢掉的行合并成一行
     * 「省略 N 行」补进去。这样每一条**内容不同**的日志都留得住，
     * 只有纯重复行被折叠。
     */
    private const val RATE_WINDOW_MS = 1000L
    private const val RATE_MAX_PER_SEC = 200
    private const val DUP_MAX_PER_SEC = 3

    /**
     * logcat 单条消息有长度上限（约 4 KB），超了会被静默截断。
     * 我们的日志单行一般几十字节，只有崩溃堆栈会超，那种按块切开。
     */
    private const val LOG_CHUNK = 3000

    /** 每丢掉这么多行 mihomo 明细，打一行汇总。 */
    private const val MIHOMO_SUMMARY_EVERY = 200

    /** 外部镜像的批量落盘间隔（毫秒）。 */
    private const val EXT_FLUSH_MS = 400L

    /** 外部镜像队列上限：超过就丢，绝不让内存跟着涨。 */
    private const val EXT_QUEUE_MAX = 4000

    private val lock = Any()
    private var writer: BufferedWriter? = null
    // 外部镜像（见 externalFile 的注释）：ADB shell 能读，内部目录不能。
    private var extCached: File? = null
    /**
     * 外部镜像的异步队列（0.2.131）。
     *
     * 原来是**同步写 + 每行 flush**：mihomo 高峰能打到 200 行/秒，等于每秒两百次
     * fsync 到模拟存储，而 `note()` 会被界面/服务线程调用 —— 真机表现就是
     * 「点了没反应、刷不了节点」（2026-12-10 用户报障）。现在调用方只入队，
     * 由单独线程每 [EXT_FLUSH_MS] 批量落一次盘，主线程永远不碰 sdcard。
     */
    private val extQueue = ArrayDeque<String>()
    private var extFlushScheduled = false
    private val extExec = java.util.concurrent.Executors.newSingleThreadScheduledExecutor { r ->
        Thread(r, "xehn-log-mirror").apply { isDaemon = true }
    }

    /**
     * 主线程写日志的异步队列（0.2.238）。
     *
     * [append] 会抢 [lock] 并逐行 flush 到磁盘；界面点击回调在主线程调 note()，
     * 一遇到别的线程正持有锁（引擎日志洪水期）就跟着卡。这里入队到单独一条
     * 线程按顺序写：行序不变，主线程只做一次入队。
     */
    private val asyncExec = java.util.concurrent.Executors.newSingleThreadExecutor { r ->
        Thread(r, "xehn-log-write").apply { isDaemon = true }
    }
    private var cachedFile: File? = null
    private var cachedDir: File? = null
    private var writesSinceCheck = 0
    // 被过滤掉的 mihomo 明细计数（在 lock 里访问）。
    private var droppedMihomo = 0

    // ---- 洪泛闸门的窗口状态（全部在 lock 里访问）----
    private var winStart = 0L
    private var winKept = 0
    private var winDropped = 0
    private val dupCount = HashMap<String, Int>()

    /** 日志文件（给界面显示路径用）。 */
    fun file(ctx: Context): File {
        val app = ctx.applicationContext
        val d = cachedDir ?: File(app.filesDir, DIR).apply { mkdirs() }.also { cachedDir = it }
        return cachedFile ?: File(d, NAME).also { cachedFile = it }
    }

    /**
     * 外部镜像文件：`/sdcard/Android/data/com.xiaohe.vpn/files/logs/xehn.log`。
     *
     * 为什么要多写一份（0.2.121）：
     *
     *  - 内部 `filesDir` 在这台真机上**任何外部工具都读不到**：无 root、包也不是
     *    debuggable（R8 需要关掉 debuggable），`run-as` 直接拒绝；
     *  - logcat 能读，但是环形缓冲 —— 一晚上就滚没了（实测 400 行、几分钟就轮完）；
     *  - 而 `/sdcard/Android/data/<包名>/` 是 ADB shell（uid 2000）**可以**读的。
     *
     * 于是排查不再需要「用户点分享日志 → 复制给我」这一轮：`adb shell cat` 或
     * Shizuku 直接取。写失败（无存储权限、目录不可写）时静默降级，不影响主日志。
     */
    fun externalFile(ctx: Context): File? {
        val app = ctx.applicationContext
        val dir = try {
            app.getExternalFilesDir("logs") ?: return null
        } catch (_: Throwable) {
            return null
        }
        if (!dir.isDirectory && !dir.mkdirs()) return null
        return extCached ?: File(dir, NAME).also { extCached = it }
    }

    /** 崩溃堆栈单独一份，方便只看崩溃。 */
    fun crashFile(ctx: Context): File = File(file(ctx).parentFile ?: ctx.filesDir, CRASH_NAME)

    /** 追加一行并立刻 flush。线程安全（Go 的多个 goroutine 会同时写）。 */
    fun append(ctx: Context, line: String) = appendInternal(ctx, line, urgent = false)

    /** 异步追加（主线程调用时用）：入队到单线程写，行序与调用顺序一致。 */
    fun appendAsync(ctx: Context, line: String) {
        try {
            asyncExec.execute {
                try {
                    append(ctx, line)
                } catch (_: Throwable) {
                }
            }
        } catch (_: Throwable) {
            append(ctx, line)
        }
    }

    /**
     * 不走闸门、一定落盘（崩溃/退出标记用）。
     *
     * 崩溃现场只有一次，被限流丢掉就永远没了，所以这条路必须绕过闸门。
     */
    fun appendUrgent(ctx: Context, line: String) = appendInternal(ctx, line, urgent = true)

    /**
     * 这条是不是「mihomo 逐连接明细」。
     *
     * 真机（0.2.122，一次连接 5 分钟）：721 行里 608 行是 `[tunnel]`，其中绝大多数是
     * mihomo 的 DNS 缓存命中 / 规则命中 / 经国外出口拨国内 IP 的 `context deadline
     * exceeded`。这些东西在排查「慢在哪一层」时**完全没用**，却把真正有用的
     * `[selfcheck]`、`[probe]`、`[vpn]` 行挤到看不见，还触发限流（一秒丢 35 行）。
     *
     * 所以默认丢掉，只留一行汇总：「已省略 N 行 mihomo 明细」。要现场时把
     * `filesDir/mihomo-verbose` 这个文件建出来（或调用 setMihomoVerbose）即可全部保留。
     */
    private fun isMihomoDetail(line: String): Boolean {
        if (!line.contains("[mihomo]")) return false
        if (line.startsWith("[log]")) return false
        // 保留「连接失败/错误」里有信息量的那几类，只丢纯流水。
        return line.contains("[DNS]") ||
            line.contains("[Rule]") ||
            line.contains("[Metadata PreHandle]") ||
            (line.contains("[TCP]") && line.contains("context deadline exceeded")) ||
            (line.contains("[UDP]") && line.contains("context deadline exceeded")) ||
            // 0.2.225：无 IPv6 环境下 ipv6.icanhazip.com 的 dns resolve failed 是
            // 预期探针失败，不是链路故障；默认折叠，mihomoVerbose 打开仍可看。
            (line.contains("dns resolve failed") && line.contains("couldn't find ip")) ||
            (line.contains("ipv6.") && line.contains("couldn't find ip")) ||
            // 凭据被拒的逐条 mihomo 行不刷主日志；引擎侧仍有 AUTH_FAILED 分桶与摘要。
            line.contains("openvpn authentication failed: AUTH_FAILED")
    }

    /**
     * 是否保留 mihomo 逐连接明细（默认关）。
     *
     * 字段必须是 private：Kotlin 会给 `var mihomoVerbose` 生成 `setMihomoVerbose(Z)V`，
     * 和下面那个同名方法撞 JVM 签名（CI 报 Platform declaration clash）。
     */
    @Volatile
    private var mihomoVerbose: Boolean = false

    fun setMihomoVerbose(on: Boolean) {
        mihomoVerbose = on
    }

    /**
     * 这几类行**必须留下**，不许被限流 / mihomo 明细过滤吞掉（0.2.156）。
     *
     * 真机教训：0.2.155 专门加了「谁在整份替换内核配置」那条日志（带 文件:行号），
     * 结果它正好落在 mihomo 握手流水里 —— 那一秒限流丢掉 15 行，唯一能指出凶手的
     * 一行就这么没了，白等一版。诊断行存在的唯一意义就是「一定会被看见」，
     * 所以它们和崩溃标记一样走免限流通道。
     */
    private fun mustKeep(line: String): Boolean =
        // 注意：内核自己的日志会被包一层 `[mihomo] `（subout 的 log pump 统一加前缀），
        // 所以这里必须用 contains 而不是 startsWith —— 否则「免限流」根本命中不了，
        // 等于什么都没改。
        // 0.2.180 起把 `[front]` 也加进来：这一版的判据就是「重握手之后有没有应答销账」，
        // 而它恰恰在**坏会话**（连续 try 2…19，一次 [front] 一行）里最需要被看见 ——
        // 旧白名单里没有它，那种轮次上手写二十来行正好撞进「同类 3 行/秒」，
        // 等于把判据本身喂给了限流（0.2.161 给 `[出口]` 加白名单是同一个教训）。
        line.contains("[内核]") || line.startsWith("[selfcheck]") ||
            line.contains("[出口]") || line.contains("[front]")

    private fun appendInternal(ctx: Context, line: String, urgent: Boolean) {
        // 诊断行与崩溃标记同级：免限流、免明细过滤（见 mustKeep）。
        // 0.2.237：四类要落盘的关键行也必须免限流 —— 尤其「自动换节点」
        // 只有一行，被洪泛闸门顺带丢掉就等于没有记录。
        val persist = urgent || FileLogPolicy.keepInFile(line)
        val keep = persist || mustKeep(line)
        if (!keep && !mihomoVerbose && isMihomoDetail(line)) {
            synchronized(lock) {
                droppedMihomo++
                if (droppedMihomo >= MIHOMO_SUMMARY_EVERY) {
                    val n = droppedMihomo
                    droppedMihomo = 0
                    writeLineLocked(
                        ctx,
                        "[log] 已省略 $n 行 mihomo 明细（DNS/规则/超时连接）",
                        persist = false,
                    )
                }
            }
            return
        }
        // 0.2.237 日志降级：文件只留四类（自动换节点 / 连接失败 / 账号重置 /
        // 连接结束分项），其余行仍进 logcat 和界面环形缓冲，但不再写文件。
        // persist 已在上面算好；urgent（崩溃、退出/启动证据）同样直接落盘。
        synchronized(lock) {
            var summary: String? = null
            if (!keep) {
                val now = android.os.SystemClock.elapsedRealtime()
                if (winStart == 0L) winStart = now
                if (now - winStart >= RATE_WINDOW_MS) {
                    if (winDropped > 0) {
                        summary = "[log] 上一秒省略 $winDropped 行（限流：同类 " +
                            "$DUP_MAX_PER_SEC 行/秒、总量 $RATE_MAX_PER_SEC 行/秒）"
                    }
                    winStart = now
                    winKept = 0
                    winDropped = 0
                    dupCount.clear()
                }
                val key = fingerprint(line)
                val seen = (dupCount[key] ?: 0) + 1
                if (seen > DUP_MAX_PER_SEC || winKept >= RATE_MAX_PER_SEC) {
                    winDropped++
                    return
                }
                dupCount[key] = seen
                winKept++
            }
            summary?.let { writeLineLocked(ctx, it, persist = false) }
            writeLineLocked(ctx, line, persist)
        }
    }

    /**
     * 一次「镜像 logcat +（按需）写文件 + flush」，必须在 [lock] 里调用。
     *
     * [persist] 为 false 时只镜像 logcat：正常测速/DNS 明细等不落文件，
     * 需要现场时仍可用 `adb logcat -s XEHN:I` 抓取（0.2.237 日志降级）。
     */
    private fun writeLineLocked(ctx: Context, line: String, persist: Boolean) {
        // 先镜像到 logcat：这台机器上 adb 读不到应用私有目录
        // （设备无 root、release 包不是 debuggable，`run-as` 直接拒绝），
        // logcat 是**唯一**能让调试者直接抓取日志的通道。
        // 放在写文件之前：即使后面文件 IO 失败，logcat 里也已经有了。
        mirrorToLogcat(line)
        if (!persist) return
        try {
            if (++writesSinceCheck >= TRIM_CHECK_EVERY) {
                writesSinceCheck = 0
                trimIfTooLargeLocked(ctx)
            }
            val w = writer ?: openLocked(ctx)
            w.write(line)
            w.newLine()
            w.flush()
        } catch (_: Throwable) {
            // 写日志失败不能影响连接本身；关掉句柄等下次重开。
            closeLocked()
        }
        // 外部镜像：只入队，不在这里做 IO（见 extQueue 的注释）。
        if (extQueue.size >= EXT_QUEUE_MAX) {
            extQueue.clear()
            extQueue.addLast("[log] 外部镜像跟不上，丢弃了中间一部分（主日志不受影响）")
        }
        extQueue.addLast(line)
        if (!extFlushScheduled) {
            extFlushScheduled = true
            scheduleExtFlush(ctx)
        }
    }

    /** 安排一次批量落盘（延迟 [EXT_FLUSH_MS]）。调用方可以持锁。 */
    private fun scheduleExtFlush(ctx: Context) {
        try {
            extExec.schedule({ flushExternal(ctx) }, EXT_FLUSH_MS, java.util.concurrent.TimeUnit.MILLISECONDS)
        } catch (_: Throwable) {
            extFlushScheduled = false
        }
    }

    /**
     * 把排队的行批量写进外部文件。**在镜像线程上跑**，不持锁做 IO。
     *
     * 每次重新 open(O_APPEND) 而不是长持一个 writer：这样即使别的进程
     * （或用户自己 `adb shell` 覆盖/删除）动过这个文件，也不会写成半截。
     */
    private fun flushExternal(ctx: Context) {
        val batch: List<String>
        synchronized(lock) {
            extFlushScheduled = false
            if (extQueue.isEmpty()) return
            batch = ArrayList(extQueue)
            extQueue.clear()
        }
        try {
            val f = externalFile(ctx) ?: return
            if (f.isFile && f.length() > MAX_LOG_BYTES) {
                runCatching { f.writeText("") } // 外部这份只做「最近一段」，超限重来
            }
            java.io.FileOutputStream(f, true).bufferedWriter().use { w ->
                for (l in batch) {
                    w.write(l)
                    w.newLine()
                }
            }
        } catch (_: Throwable) {
            // 外部镜像失败（机型禁止、盘满）绝不能影响主日志。
        } finally {
            // 落盘期间又来了新行：续排一次，别把它们晾在队列里。
            var again = false
            synchronized(lock) {
                if (extQueue.isNotEmpty() && !extFlushScheduled) {
                    extFlushScheduled = true
                    again = true
                }
            }
            if (again) scheduleExtFlush(ctx)
        }
    }

    /**
     * 判断「这是不是同一类消息」：把数字抹平、只取前 64 个字符。
     *
     * 目的只是把 `... id 35675 seq 1` / `... id 35676 seq 1` 这种逐包换数字的
     * 行归成一类；不同内容的日志仍然各有各的 key，不会被互相挤掉。
     */
    private fun fingerprint(line: String): String {
        if (line.length <= 48) return line
        val sb = StringBuilder(72)
        var digitRun = 0
        for (c in line) {
            if (c.isDigit()) {
                if (digitRun == 0) sb.append('#')
                digitRun++
            } else {
                digitRun = 0
                sb.append(c)
            }
            if (sb.length >= 64) break
        }
        return sb.toString()
    }

    /**
     * 把一行日志同时写进 logcat（`adb logcat -s XEHN:I` 就能抓到）。
     *
     * 为什么需要：设备没有 root、release 包不是 debuggable，`run-as` 报
     * "package not debuggable"，`/data/data/<pkg>/files/logs/vpn.log` 读不到 ——
     * 而用户每次都要手工点「分享日志」再把文件导出来，来回一轮就是几分钟。
     * 镜像到 logcat 之后调试者可以直接 `adb logcat` 落盘、按时间对齐。
     *
     * 边界：logcat 只是**旁路**，文件仍然是权威来源（行序、全量都在那里）。
     * 这里任何失败都吞掉，绝不能因为打日志把连接带崩。
     */
    private fun mirrorToLogcat(line: String) {
        try {
            if (line.length <= LOG_CHUNK) {
                android.util.Log.i(LOGCAT_TAG, line)
            } else {
                // 超长按块切：logcat 单条上限约 4 KB，超了会被截断而不是报错。
                var i = 0
                while (i < line.length) {
                    val end = (i + LOG_CHUNK).coerceAtMost(line.length)
                    android.util.Log.i(LOGCAT_TAG, line.substring(i, end))
                    i = end
                }
            }
        } catch (_: Throwable) {
        }
    }

    /** 读末尾若干行（进程启动时把历史灌回界面）。 */
    fun readLast(ctx: Context, maxLines: Int): List<String> {
        synchronized(lock) {
            val f = file(ctx)
            if (!f.isFile || maxLines <= 0) return emptyList()
            val ring = ArrayDeque<String>(maxLines)
            return try {
                f.bufferedReader(Charsets.UTF_8).useLines { seq ->
                    for (line in seq) {
                        if (ring.size >= maxLines) ring.removeFirst()
                        ring.addLast(line)
                    }
                }
                ring.toList()
            } catch (_: Throwable) {
                emptyList()
            }
        }
    }

    /** 最后一行（用来判断上次是不是正常退出）。 */
    fun lastLine(ctx: Context): String? = readLast(ctx, 1).lastOrNull()

    /**
     * 整个日志文件（分享/导出用）。
     *
     * 界面只保留最近 [EngineBridge.LOG_KEEP] 行，但排查问题时开头那几十行往往
     * 才是关键 —— 文件是逐行 flush 的全量，导出就该读它。
     * 读失败（没有文件/被清空）返回空串，由调用方兜底，不抛。
     */
    fun readAll(ctx: Context): String = synchronized(lock) {
        // 0.2.238：导出与裁剪（trimIfTooLargeLocked 会 rename 换文件）必须同一把锁，
        // 否则「读长度 → 关句柄/改名 → 再读」中间撞上裁剪，会读到半截或用旧长度
        // 读新文件（BufferUnderflow / 截断）。导出把读到的内容交给界面后再做别的。
        try {
            val f = file(ctx)
            if (!f.isFile) {
                ""
            } else {
                val len = f.length()
                if (len <= MAX_LOG_BYTES) {
                    f.readText()
                } else {
                    RandomAccessFile(f, "r").use { raf ->
                        val start = (len - MAX_LOG_BYTES).coerceAtLeast(0L)
                        raf.seek(start)
                        if (start > 0L) raf.readLine()
                        val rem = (len - raf.filePointer).coerceAtLeast(0L).toInt()
                        val buf = ByteArray(rem)
                        raf.readFully(buf)
                        String(buf, Charsets.UTF_8)
                    }
                }
            }
        } catch (_: Throwable) {
            ""
        }
    }

    /** 只在用户手动清空时调用：关句柄 + 删文件 + 删崩溃记录。 */
    fun clear(ctx: Context) {
        synchronized(lock) {
            closeLocked()
            try {
                file(ctx).delete()
                crashFile(ctx).delete()
            } catch (_: Throwable) {
            }
        }
    }

    /** 崩溃时用：不吞异常本身的输出，只额外落一份带堆栈的记录。 */
    fun appendCrash(ctx: Context, text: String) {
        appendUrgent(ctx, text)
        try {
            crashFile(ctx).appendText(text + "\n")
        } catch (_: Throwable) {
        }
    }

    private fun openLocked(ctx: Context): BufferedWriter {
        trimIfTooLargeLocked(ctx)
        val w = BufferedWriter(
            OutputStreamWriter(FileOutputStream(file(ctx), true), Charsets.UTF_8)
        )
        writer = w
        return w
    }

    private fun trimIfTooLargeLocked(ctx: Context) {
        val f = file(ctx)
        if (!f.isFile || f.length() <= MAX_LOG_BYTES) return
        closeLocked()
        runCatching {
            val len = f.length()
            val start = (len - TRIM_KEEP_BYTES).coerceAtLeast(0L)
            val tailBytes = RandomAccessFile(f, "r").use { raf ->
                raf.seek(start)
                if (start > 0L) raf.readLine()
                val rem = (len - raf.filePointer).coerceAtLeast(0L).toInt()
                ByteArray(rem).also { raf.readFully(it) }
            }
            val tmp = File(f.parentFile, "$NAME.tmp")
            FileOutputStream(tmp, false).use { it.write(tailBytes) }
            if (!tmp.renameTo(f)) {
                f.writeBytes(tailBytes)
                tmp.delete()
            }
        }
    }

    private fun closeLocked() {
        try {
            writer?.close()
        } catch (_: Throwable) {
        }
        writer = null
    }
}

/**
 * 未捕获异常兜底：先把堆栈写进日志文件，再交给系统原来的处理器。
 *
 * 装在 MainActivity 和 WarpVpnService 两处（谁先起来谁装，重复调用无害）：
 * 只装在 Activity 上的话，「只有前台服务在跑」的场景就漏了。
 *
 * 说清楚边界：**这里只能抓 Java/Kotlin 层**。如果是 Go 那侧的原生崩溃
 * （SIGSEGV/abort），这个处理器不会执行 —— 那种情况能留下的证据就是
 * 崩溃前最后一行日志，以及 `adb logcat` 里的 tombstone。
 */
object CrashGuard {

    @Volatile
    private var installed = false

    fun install(ctx: Context) {
        if (installed) return
        installed = true
        val app = ctx.applicationContext
        val prev = Thread.getDefaultUncaughtExceptionHandler()
        Thread.setDefaultUncaughtExceptionHandler { t, e ->
            try {
                val sw = StringWriter()
                e.printStackTrace(PrintWriter(sw))
                VpnLog.appendCrash(
                    app,
                    "[crash] 线程 ${t.name} 未捕获异常：${e.javaClass.name}: ${e.message}\n$sw",
                )
            } catch (_: Throwable) {
            }
            if (prev != null) {
                prev.uncaughtException(t, e)
            } else {
                android.os.Process.killProcess(android.os.Process.myPid())
                kotlin.system.exitProcess(10)
            }
        }
    }

    /**
     * 启动标记 + 「上次没正常结束」判定。
     *
     * 闪退是静默的：用户在界面上只能看到「日志回到空白」。所以每次启动时检查
     * 上一份日志里有没有 [SHUTDOWN_MARK]，没有才提示「上次没有正常结束」。
     *
     * 0.2.224：不再只看**最后一行**。`[app] 正常退出` 写在 `shutdown()` 开头，
     * 之后 engine.disconnect 还会追加 `[session] stopping -> idle`，所以正常断开
     * 的最后一行往往不含标记 —— 旧逻辑把每次正常退出都误报成「崩溃或被系统杀掉」。
     * 现在看「上次启动标记之后」的最近若干行，并按 ApplicationExitInfo 区分：
     *   崩溃 / ANR / 低内存 / 用户或系统停止（如 o-stop(40)）。
     */
    fun markStart(ctx: Context, tag: String) {
        val tail = VpnLog.readLast(ctx, SHUTDOWN_TAIL_LINES)
        val last = tail.lastOrNull()
        // 启动标记是下次判断「上次是否正常退出」的锚点，走 urgent 保证落盘
        // （0.2.237 日志降级只保留四类普通行，生命周期证据不能丢）。
        VpnLog.appendUrgent(ctx, "[app] $tag 启动 ${BuildConfig.VERSION_NAME}(${BuildConfig.VERSION_CODE})")
        // 外部镜像的路径写进日志本身：排查时先确认「这个文件到底有没有在长」，
        // 否则会误以为日志丢了（机型禁止写外部目录时就是这种情况）。
        VpnLog.externalFile(ctx)?.let {
            VpnLog.append(ctx, "[log] 外部日志镜像 ${it.absolutePath}（${it.length()} 字节）")
        }
        val exit = lastExitInfo(ctx)
        logLastExit(ctx, exit)
        // 只看「上次启动标记之后」的行：更早会话的 SHUTDOWN_MARK 不能算到这次头上。
        val startIdx = tail.indexOfLast { it.startsWith("[app] ") && it.contains(" 启动 ") }
        val sinceStart = if (startIdx >= 0) tail.subList(startIdx + 1, tail.size) else tail
        val cleanShutdown = sinceStart.any { it.contains(SHUTDOWN_MARK) }
        if (!cleanShutdown && last != null) {
            val what = when (exit?.let { classifyExitReason(it.reason) }) {
                LastExitKind.CRASH -> "崩溃/ANR"
                LastExitKind.LOW_MEMORY -> "被系统回收（内存不足 LMK）"
                LastExitKind.USER_STOP -> "被用户/系统停止（不是崩溃）"
                else -> "退出原因未明"
            }
            VpnLog.appendUrgent(ctx, "[app] 上次进程没有正常结束（$what），最后一行是：$last")
        }
    }

    /** 上次进程退出的粗分类（0.2.224）：只用于决定重启提示，不改变诊断原文。 */
    private enum class LastExitKind { CRASH, LOW_MEMORY, USER_STOP, OTHER }

    /**
     * 按 ApplicationExitInfo.reason 分类。
     *
     * 4/5/6 = Java 崩溃 / 原生崩溃 / ANR；3 = 低内存被杀（LMK）；
     * 10/11/13 = 用户/系统停止（真机 0.2.223 的 `o-stop(40)` 落在 13）。
     */
    private fun classifyExitReason(reason: Int): LastExitKind = when (reason) {
        android.app.ApplicationExitInfo.REASON_LOW_MEMORY -> LastExitKind.LOW_MEMORY
        android.app.ApplicationExitInfo.REASON_CRASH,
        android.app.ApplicationExitInfo.REASON_CRASH_NATIVE,
        android.app.ApplicationExitInfo.REASON_ANR -> LastExitKind.CRASH
        android.app.ApplicationExitInfo.REASON_USER_REQUESTED,
        11, // ApplicationExitInfo.REASON_USER_STOPPED
        android.app.ApplicationExitInfo.REASON_OTHER -> LastExitKind.USER_STOP
        else -> LastExitKind.OTHER
    }

    /** 读上一次进程的 ApplicationExitInfo（API 30+；拿不到返回 null）。 */
    private fun lastExitInfo(ctx: Context): android.app.ApplicationExitInfo? {
        if (android.os.Build.VERSION.SDK_INT < 30) return null
        return try {
            val am = ctx.getSystemService(Context.ACTIVITY_SERVICE) as android.app.ActivityManager
            am.getHistoricalProcessExitReasons(ctx.packageName, 0, 5).firstOrNull()
        } catch (_: Throwable) {
            null
        }
    }

    /**
     * 上一次进程到底是怎么没的。
     *
     * 这条比我们自己猜有用得多：Android 11+ 的 `ApplicationExitInfo` 会直接给出
     * 原因 —— 内存不足被 LMK 杀掉 / Java 崩溃 / **原生崩溃（带 tombstone 摘要）** /
     * ANR / 用户强杀。闪退最怕的就是「不知道是哪一种」，有了这个就不用猜。
     */
    private fun logLastExit(ctx: Context, last: android.app.ApplicationExitInfo?) {
        if (last == null) return
        try {
            val reason = when (last.reason) {
                android.app.ApplicationExitInfo.REASON_CRASH -> "Java 崩溃"
                android.app.ApplicationExitInfo.REASON_CRASH_NATIVE -> "原生崩溃（Native）"
                android.app.ApplicationExitInfo.REASON_ANR -> "ANR 无响应"
                android.app.ApplicationExitInfo.REASON_LOW_MEMORY -> "系统内存不足被杀（LMK）"
                android.app.ApplicationExitInfo.REASON_EXIT_SELF -> "自己退出（exit）"
                android.app.ApplicationExitInfo.REASON_USER_REQUESTED -> "用户/系统强制停止"
                else -> "其它（reason=${last.reason}）"
            }
            VpnLog.appendUrgent(
                ctx,
                "[app] 上次退出原因：$reason（${java.util.Date(last.timestamp)}，" +
                    "importance=${last.importance}，desc=${last.description}）",
            )
            // 原生崩溃才可能带 tombstone 摘要：只取前若干行，够看崩在哪个库/函数。
            if (last.reason == android.app.ApplicationExitInfo.REASON_CRASH_NATIVE) {
                val trace = last.traceInputStream
                if (trace != null) {
                    val text = trace.bufferedReader().use { r ->
                        val sb = StringBuilder()
                        val buf = CharArray(4096)
                        while (sb.length < 4000) {
                            val n = r.read(buf)
                            if (n <= 0) break
                            sb.append(buf, 0, n)
                        }
                        sb.toString()
                    }
                    if (text.isNotBlank()) {
                        VpnLog.appendCrash(ctx, "[crash] 上次原生崩溃的 tombstone 摘要：\n$text")
                    }
                }
            }
        } catch (_: Throwable) {
            // 拿不到就算了：这是诊断信息，不能影响启动。
        }
    }

    const val SHUTDOWN_MARK = "[app] 正常退出"

    /** 「上次是否正常退出」要在最近多少行里找标记（0.2.224）。 */
    private const val SHUTDOWN_TAIL_LINES = 40
}
