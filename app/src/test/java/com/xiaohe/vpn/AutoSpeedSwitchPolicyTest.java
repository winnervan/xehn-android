package com.xiaohe.vpn;

/** 纯 JVM 行为测试：用确定的 bps/节点回放自动换点策略。 */
public final class AutoSpeedSwitchPolicyTest {
    private static final long KB = 1024L;

    private static void require(boolean ok, String message) {
        if (!ok) throw new AssertionError(message);
    }

    private static void requireHold(AutoSpeedSwitchPolicy.Decision d, String why) {
        require(d.action == AutoSpeedSwitchPolicy.Action.HOLD, why + "：应为 HOLD，实际 " + d.action);
    }

    public static void main(String[] args) {
        require(AutoSpeedSwitchPolicy.CHECK_INTERVAL_MS == 5L * 60_000L, "测速周期必须 5 分钟");
        require(AutoSpeedSwitchPolicy.SLOW_BPS == 200L * 1024L, "慢节点阈值必须 200 KB/s");
        require(AutoSpeedSwitchPolicy.FASTER_RATIO == 2, "更快倍数必须 2");
        require(AutoSpeedSwitchPolicy.CONFIRMATIONS == 2, "必须连续 2 次确认");

        AutoSpeedSwitchPolicy p = new AutoSpeedSwitchPolicy();

        // 跨国家：即使候选快 10 倍且叫两次，也不能换。
        AutoSpeedSwitchPolicy.Decision d = p.sample("JP", "jp-a", "JP", 500 * KB, "kr-b", "KR", 5000 * KB);
        requireHold(d, "跨国家候选必须拒绝");
        d = p.sample("JP", "jp-a", "JP", 500 * KB, "kr-b", "KR", 5000 * KB);
        requireHold(d, "跨国家连续两次也必须拒绝");
        require(d.reason.contains("所选国家"), d.reason);

        // 当前国家与所选国家不一致也不能换。
        d = p.sample("JP", "kr-a", "KR", 500 * KB, "jp-b", "JP", 5000 * KB);
        requireHold(d, "当前节点不在所选国家时拒绝");

        // 不到 2 倍：不确认，不切换。
        p.reset();
        long cur = 1000 * KB;
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 1999 * KB);
        requireHold(d, "1999/1000 未达 2 倍");
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 1999 * KB);
        requireHold(d, "未达 2 倍连续两次仍不切");
        require(d.confirmations == 0, "未达 2 倍不应累计确认");

        // 2 倍（含正好 2 倍）：第一次确认，第二次才切。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 2000 * KB);
        requireHold(d, "2 倍第一次只确认");
        require(d.confirmations == 1, "首次确认应为 1");
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 2000 * KB);
        require(d.action == AutoSpeedSwitchPolicy.Action.SWITCH_FASTER,
                "连续两次 2 倍才切换，实际 " + d.action);
        require(d.reason.contains("连续 2 次") && d.reason.contains("2 倍"), d.reason);

        // 中途换候选：重新从 1 次开始，不能把两次凑在一起。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 2000 * KB);
        require(d.confirmations == 1, "A 候选首次确认");
        d = p.sample("JP", "jp-a", "JP", cur, "jp-c", "JP", 3000 * KB);
        requireHold(d, "换候选后不能立刻切换");
        require(d.confirmations == 1, "换候选后确认次数重新从 1 开始");
        d = p.sample("JP", "jp-a", "JP", cur, "jp-c", "JP", 3000 * KB);
        require(d.action == AutoSpeedSwitchPolicy.Action.SWITCH_FASTER, "同一候选第二次才切");

        // 当前节点换了：也重新确认。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 2000 * KB);
        require(d.confirmations == 1, "当前 A 首次确认");
        d = p.sample("JP", "jp-x", "JP", cur, "jp-b", "JP", 2000 * KB);
        requireHold(d, "当前节点换了不能立刻切换");
        require(d.confirmations == 1, "换当前节点后确认次数重新从 1 开始");
        d = p.sample("JP", "jp-x", "JP", cur, "jp-b", "JP", 2000 * KB);
        require(d.action == AutoSpeedSwitchPolicy.Action.SWITCH_FASTER, "新当前节点第二次才切");

        // 低于 200 KB/s：候选只要更快就立即换，不需要 2 倍和两次确认。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", 150 * KB, "jp-b", "JP", 160 * KB);
        require(d.action == AutoSpeedSwitchPolicy.Action.SWITCH_SLOW,
                "低于 200 KB/s 且候选更快应直接换，实际 " + d.action);
        require(d.reason.contains("200 KB/s"), d.reason);

        // 低于 200 KB/s 但候选更慢：不换。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", 150 * KB, "jp-b", "JP", 100 * KB);
        requireHold(d, "低于 200 KB/s 但候选更慢不能换");

        // 正好 200 KB/s 不算慢，仍要 2 倍且连续两次。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", 200 * KB, "jp-b", "JP", 400 * KB);
        requireHold(d, "正好 200 KB/s 仍走 2 倍确认");
        require(d.confirmations == 1, "200 KB/s 首次确认应为 1");
        d = p.sample("JP", "jp-a", "JP", 200 * KB, "jp-b", "JP", 400 * KB);
        require(d.action == AutoSpeedSwitchPolicy.Action.SWITCH_FASTER, "200 KB/s 连续两次才切");

        // 测速无效会打断确认（0 不能当作一次成立）。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 2000 * KB);
        require(d.confirmations == 1, "先拿到一次确认");
        d = p.sample("JP", "jp-a", "JP", 0, "jp-b", "JP", 2000 * KB);
        requireHold(d, "当前 0 不能切换");
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 0);
        requireHold(d, "候选 0 不能切换");
        d = p.sample("JP", "jp-a", "JP", cur, "jp-b", "JP", 2000 * KB);
        requireHold(d, "无效测速后必须重新确认");
        require(d.confirmations == 1, "无效测速后确认从 1 重新开始");

        // 同一个节点不比较。
        p.reset();
        d = p.sample("JP", "jp-a", "JP", 100 * KB, "jp-a", "JP", 1000 * KB);
        requireHold(d, "同一个节点不能切换");

        System.out.println("AutoSpeedSwitchPolicyTest OK");
    }
}
