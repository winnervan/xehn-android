package com.xiaohe.vpn;

/**
 * 日志文件落盘白名单（0.2.237，纯 JVM，便于行为测试）。
 *
 * 背景：vpn.log 过去几乎记录全部引擎/界面日志，正常后台测速、mihomo DNS
 * 明细、逐候选握手等把真正需要长期留存的现场挤到看不清。降级后：
 *
 *  - **只写四类**关键行到文件：自动换节点、连接失败、账号重置、连接结束分项；
 *  - 正常测速、DNS 明细和其它流水仍进 logcat 与界面内存环形缓冲，只是不落盘；
 *  - 崩溃堆栈、正常退出/启动等证据走 urgent 通道，不受本白名单限制。
 *
 * 「自动换节点」必须落盘：用户点名的排查入口就是导出日志里能直接看到这一行。
 */
final class FileLogPolicy {

    /** 落盘日志的分类，NONE 表示不写文件；0.2.240 新增 CONNECT_TRACE（连接关键少量日志行）。 */
    public enum Category {
        AUTO_SWITCH,
        CONNECT_FAILURE,
        ACCOUNT_RESET,
        CONNECT_END,
        CONNECT_TRACE,
        NONE,
    }

    private FileLogPolicy() {
    }

    public static Category classify(String line) {
        if (line == null || line.isEmpty()) {
            return Category.NONE;
        }
        // 自动换节点：切换行与重建失败行都算（都用于核对换点是否发生、是否成功）。
        if (line.contains("自动换节点")) {
            return Category.AUTO_SWITCH;
        }
        // 账号重置：引擎的「WARP 账号已重置…」与 App 的「允许一次新的连接尝试」。
        if (line.contains("账号已重置") || line.contains("账号重置")) {
            return Category.ACCOUNT_RESET;
        }
        // 连接结束分项：六项 [耗时] 分项/分项合计、[diag] 连接结束、单次点击累计耗时。
        if (line.contains("[耗时] 分项") || line.contains("连接结束")) {
            return Category.CONNECT_END;
        }
        // 0.2.240（审计 P1/P2）：极低频但排障必用的几行单句摘要落盘：
        // 端点命中 / 前置交接探测结果 / 摘除端点 / mixed-port 复核。
        if (isConnectTrace(line)) {
            return Category.CONNECT_TRACE;
        }
        if (isConnectFailure(line)) {
            return Category.CONNECT_FAILURE;
        }
        return Category.NONE;
    }

    /** 这一行是否应该写进日志文件（vpn.log 与外部镜像）。 */
    public static boolean keepInFile(String line) {
        return classify(line) != Category.NONE;
    }

    /** 连接关键摘要行（每轮最多几行，不构成刷屏）。 */
    private static boolean isConnectTrace(String line) {
        return line.contains("端点命中")
                || line.contains("前置交接后数据面")
                || line.contains("前置交接探测")
                || line.contains("摘掉端点")
                || line.contains("摘除端点")
                || line.contains("mixed-port 复核")
                // 0.2.243：建 tun 耗时与「节点列表为空」（自动抓节点）都要能落盘，
                // 否则「建tun等 542/877ms」拆不开是建 TUN 还是刷新节点。
                || line.contains("establishTun 耗时")
                || line.contains("节点列表为空")
                // 0.2.244（审计 P0-a）：交接探测放行那句「前置心跳探测成功…」和每条
                // 前置心跳行原来都被这里滤掉，日志里只有耗时数字、没有判据。
                || line.contains("前置心跳")
                // 0.2.244（审计 P0-b）：「前置就绪」两行是就绪等待能不能对账的唯一落点
                // （成功带轮询次数/单次预算/前几次原因，等满窗口也留下原因）。
                || line.contains("前置就绪")
                // 0.2.244（审计 P1-a）：复连建 tun 慢，先看有没有撞那 400ms 固定等待。
                || line.contains("等旧 tun 接口回收")
                // 0.2.244（审计 P1-b）：「节点准备 2107ms」要能拆到取节点/选点/写出口。
                || line.contains("节点准备分项")
                // 0.2.247：节点准备里那段「等预热完成」（pendingPrepareJob.join）。
                || line.contains("等待预热完成")
                // 0.2.248（真机 P1）：候选预热并行数与预算用尽摘要 —— 首轮耗满 13s
                // 的日志要能看出这一轮起了几路、试了哪些候选、怎么失败的。
                || line.contains("候选预热并行数")
                || line.contains("候选握手总预算");
    }

    private static boolean isConnectFailure(String line) {
        // 「清理旧连接失败」是收尾清理的旁支提示，不是连接失败，不能混进档案。
        if (line.contains("清理旧连接失败")) {
            return false;
        }
        if (line.contains("连接失败") || line.contains("连接流程异常")
                || line.contains("没有可用的 OpenVPN 节点")) {
            return true;
        }
        // App 侧失败收尾的语句（系统 VPN 建立失败、节点试尽、出口校验失败等）
        // 不一定带「连接失败」四个字，但同属连接失败现场。
        return line.startsWith("[vpn]") && line.contains("失败");
    }
}
