package com.xiaohe.vpn;

/**
 * 已连接后自动换更快节点的纯策略（不依赖 Android，便于行为测试）。
 *
 * 规则：
 *  - 只在用户选定的国家内换；当前节点、候选节点都必须属于该国家；
 *  - 当前节点低于 200 KB/s：同国候选只要更快就立即换，不等倍数/确认次数；
 *  - 正常速度：候选必须达到当前的 2 倍，并且同一对（当前, 候选）连续两次
 *    测速都成立才换；
 *  - 任一次测速无效、候选换人、当前节点换人或不满足条件，都打断连续确认。
 */
final class AutoSpeedSwitchPolicy {
    /** 后台测速周期：5 分钟。 */
    public static final long CHECK_INTERVAL_MS = 5L * 60_000L;
    /** 当前节点低于该速度时直接换（200 KB/s，与日志口径一致）。 */
    public static final long SLOW_BPS = 200L * 1024L;
    /** 正常速度下候选至少要比当前快 2 倍。 */
    public static final int FASTER_RATIO = 2;
    /** 同一对节点连续成立的次数。 */
    public static final int CONFIRMATIONS = 2;

    public enum Action {
        HOLD,
        SWITCH_SLOW,
        SWITCH_FASTER,
    }

    public static final class Decision {
        public final Action action;
        public final int confirmations;
        public final double ratio;
        public final String reason;

        public Decision(Action action, int confirmations, double ratio, String reason) {
            this.action = action;
            this.confirmations = confirmations;
            this.ratio = ratio;
            this.reason = reason;
        }
    }

    private String pendingPair = "";
    private int confirmations;

    public synchronized Decision sample(
            String selectedCountry,
            String currentId,
            String currentCc,
            long currentBps,
            String candidateId,
            String candidateCc,
            long candidateBps) {
        double ratio = currentBps > 0 && candidateBps > 0
                ? ((double) candidateBps) / (double) currentBps
                : 0.0;
        if (!sameCountry(selectedCountry, currentCc) || !sameCountry(selectedCountry, candidateCc)) {
            reset();
            return hold(ratio, "候选不在所选国家，禁止跨区切换");
        }
        if (currentId == null || candidateId == null
                || currentId.isEmpty() || candidateId.isEmpty() || currentId.equals(candidateId)) {
            reset();
            return hold(ratio, "当前节点与候选节点无效");
        }
        if (currentBps <= 0 || candidateBps <= 0) {
            reset();
            return hold(ratio, "测速无效（当前或候选为 0），保持");
        }
        if (currentBps < SLOW_BPS) {
            reset();
            if (candidateBps > currentBps) {
                return new Decision(Action.SWITCH_SLOW, 1, ratio,
                        "当前低于 200 KB/s，同国候选更快，不等倍数直接换");
            }
            return hold(ratio, "当前低于 200 KB/s，但同国候选没有更快，保持");
        }
        if (candidateBps >= currentBps * FASTER_RATIO) {
            String pair = currentId + "\n" + candidateId;
            if (pair.equals(pendingPair)) {
                confirmations++;
            } else {
                pendingPair = pair;
                confirmations = 1;
            }
            if (confirmations >= CONFIRMATIONS) {
                int done = confirmations;
                reset();
                return new Decision(Action.SWITCH_FASTER, done, ratio,
                        "同国候选连续 2 次测速 ≥ 当前 2 倍，切换");
            }
            return new Decision(Action.HOLD, confirmations, ratio,
                    "候选快 2 倍，首次确认 " + confirmations + "/" + CONFIRMATIONS + "，保持");
        }
        reset();
        return hold(ratio, "候选未达当前 2 倍，保持");
    }

    public synchronized void reset() {
        pendingPair = "";
        confirmations = 0;
    }

    private static Decision hold(double ratio, String reason) {
        return new Decision(Action.HOLD, 0, ratio, reason);
    }

    private static boolean sameCountry(String selected, String cc) {
        return selected != null && !selected.isEmpty() && cc != null && !cc.isEmpty()
                && selected.equalsIgnoreCase(cc);
    }
}
