package com.xiaohe.vpn;

/** 纯 JVM 行为测试：日志降级后只有四类关键行写文件。 */
public final class FileLogPolicyTest {

    private static void require(boolean ok, String message) {
        if (!ok) throw new AssertionError(message);
    }

    private static void keep(String line, FileLogPolicy.Category want) {
        require(FileLogPolicy.keepInFile(line), "应落盘：" + line);
        FileLogPolicy.Category got = FileLogPolicy.classify(line);
        require(got == want, "分类应为 " + want + "，实际 " + got + "：" + line);
    }

    private static void drop(String line) {
        require(!FileLogPolicy.keepInFile(line), "不应落盘：" + line);
        require(FileLogPolicy.classify(line) == FileLogPolicy.Category.NONE,
                "未知分类应为 NONE：" + line);
    }

    public static void main(String[] args) {
        // 1) 自动换节点：切换行与重建失败行都必须落盘（用户点名要求）。
        keep("[vpn] 自动换节点：当前低于 200 KB/s，同国候选更快，不等倍数直接换；" +
                "使用现有重建流程切到 jp-1", FileLogPolicy.Category.AUTO_SWITCH);
        keep("[vpn] 自动换节点重建失败：IllegalStateException: boom",
                FileLogPolicy.Category.AUTO_SWITCH);

        // 2) 连接失败：引擎失败行、App 失败收尾行。
        keep("[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发",
                FileLogPolicy.Category.CONNECT_FAILURE);
        keep("[vpn] 连接失败（引擎状态 error）；关闭系统 VPN（失败不留残留）",
                FileLogPolicy.Category.CONNECT_FAILURE);
        keep("[vpn] 系统 VPN 建立失败（未授权或被系统拒绝），已中止连接",
                FileLogPolicy.Category.CONNECT_FAILURE);
        keep("[vpn] 没有可用的 OpenVPN 节点：该地区的节点都在 30 分钟内测出过握手失败",
                FileLogPolicy.Category.CONNECT_FAILURE);
        keep("[vpn] 连接流程异常：IllegalStateException: boom",
                FileLogPolicy.Category.CONNECT_FAILURE);

        // 3) 账号重置：引擎与 App 两侧文案都保留。
        keep("WARP 账号已重置（清除旧设备凭据），下次连接将重新注册",
                FileLogPolicy.Category.ACCOUNT_RESET);
        keep("[vpn] WARP 账号已重置，允许一次新的连接尝试",
                FileLogPolicy.Category.ACCOUNT_RESET);

        // 4) 连接结束分项：六项分项、合计、整轮结论、单次点击累计耗时。
        keep("[耗时] 分项 账号准备 120ms", FileLogPolicy.Category.CONNECT_END);
        keep("[耗时] 分项合计 1000ms（= 连接结束耗时 1000ms）",
                FileLogPolicy.Category.CONNECT_END);
        keep("[diag] 连接结束（成功=true） 耗时=8.5s（8500ms）",
                FileLogPolicy.Category.CONNECT_END);
        keep("[耗时] 单次点击连接结束（成功，尝试 1 轮）累计 8500ms",
                FileLogPolicy.Category.CONNECT_END);

        // 5) 连接关键摘要：端点命中、前置交接探测、摘除端点、mixed-port 复核（0.2.240）。
        keep("[tunnel] 端点命中缓存 8.6.112.31:2408：跳过 netstack 预验，直连 mihomo 单次握手探测",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[tunnel] 前置交接后数据面已通：155 ms（第 1/3 次）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[tunnel] [front] 前置重握手 12 次（阈值 9，会话累计）：这条会话已失效，摘掉端点 8.6.112.31:2408",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[tunnel] mixed-port 复核通过：中继 jp-1.2.3.4 其实在转发（delay 接口误判）",
                FileLogPolicy.Category.CONNECT_TRACE);
        // 0.2.243：探测汇总 / establishTun 耗时 / 节点列表为空。
        keep("[tunnel] 前置交接探测：总用时 2498ms（就绪等待 2000ms，探测 1 次，窗口 2500ms）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[vpn] establishTun 耗时 542ms（fd=215，MTU=1160，forMihomo=true）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[vpn] 节点列表为空，先自动抓取一次（不用手动刷新）…",
                FileLogPolicy.Category.CONNECT_TRACE);
        // 0.2.244：前置心跳（含放行判定）、前置就绪轮询明细、旧 tun 回收等待、节点准备分项。
        keep("[front] 前置心跳 3：170 ms（内核自报重握手 0 次）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("前置心跳探测成功（warp-base 可过数据）：直接放行，不再等剩余探测",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("前置就绪（warp-base 可过数据，1731ms，轮询 3 次，单次预算 700ms，前 2 次未成：Timeout）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[vpn] 最后一组前等旧 tun 接口回收 400ms（第 2/2 组 MTU 1160，不配 v6）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("[vpn] 节点准备分项（共 2107ms）：取节点 18ms，选点 2050ms，写出口 39ms",
                FileLogPolicy.Category.CONNECT_TRACE);
        // 0.2.247：节点准备里的「等待预热完成」（pendingPrepareJob.join）。
        keep("[vpn] 节点准备：等待预热完成 2247ms（pendingPrepareJob.join，计入节点准备）",
                FileLogPolicy.Category.CONNECT_TRACE);
        // 0.2.248：候选预热并行数 / 候选握手总预算用尽摘要。
        keep("OpenVPN 出口：候选预热并行数 5（并发上限 5，候选 24 个，上限 24）",
                FileLogPolicy.Category.CONNECT_TRACE);
        keep("OpenVPN 出口：候选握手总预算 13s 用尽（没有候选在窗口内通过）：" +
                "本轮候选 24 个，已并行 24 路，预热通过 0 个，失败 24 个：kr-1.2.3.4-443: Timeout —— " +
                "本轮直接失败、换下一轮（不再等满单个候选窗口）",
                FileLogPolicy.Category.CONNECT_TRACE);

        // 正常测速（含跳过/无候选）不落盘。
        drop("后台测速：当前 jp-a 1.0 MB/s，同国候选 jp-b 3.0 MB/s（候选/当前 3.0 倍）；" +
                "同国候选连续 2 次测速 ≥ 当前 2 倍，切换");
        drop("后台测速跳过：认不出当前出口节点（exit=jp-a/1.2.3.4）");
        drop("[vpn] 出口实测速度 3.0 MB/s（jp-b）：已记录");
        drop("[probe] 握手测试 1/37：us-1 握手成功 2970ms");

        // DNS / mihomo 明细不落盘（它们仍进 logcat 与界面缓冲）。
        drop("[mihomo] [DNS] android.apis.google.com --> [198.19.0.10] A from udp://1.1.1.1:53");
        drop("[mihomo] [TCP] dial 订阅出口 198.18.0.1:49560 --> 142.250.x.x:443");
        drop("[log] 已省略 200 行 mihomo 明细（DNS/规则/超时连接）");

        // 「清理旧连接失败」只是收尾提示，不能误判成连接失败。
        drop("[subout] 清理旧连接失败（不影响新连接）：context canceled");

        // 其它流水不落盘。
        drop("[tunnel] OpenVPN 出口：候选预热中…");
        drop("[ui] 列表已更新：清空上一轮延迟 3 条、速度 2 条（排序回到默认）");
        drop("");
        drop(null);

        System.out.println("FileLogPolicyTest OK");
    }
}
