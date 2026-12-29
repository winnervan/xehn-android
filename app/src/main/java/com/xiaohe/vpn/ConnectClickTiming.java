package com.xiaohe.vpn;

/** 每次点击独占一个实例。输入统一使用 elapsedRealtime 毫秒，不随墙钟校时跳变。 */
final class ConnectClickTiming {
    private final long startedAt;
    private long connectedAt = -1;
    private int rounds;
    private boolean finished;

    ConnectClickTiming(long startedAt) {
        this.startedAt = startedAt;
    }

    synchronized void beginRound() {
        rounds++;
        connectedAt = -1;
    }

    synchronized void connected(long now) {
        connectedAt = now;
    }

    // 测速后可能还会换节点，不能在第一次 connected 就报最终成功。
    // 若最终保留此节点，结束点按它真正连上的时刻算，另列含测速的决策耗时。
    synchronized String finish(long now, boolean success, boolean cancelled) {
        if (finished) return null;
        finished = true;
        boolean ok = success && connectedAt >= 0;
        String result = ok ? "成功" : cancelled ? "取消" : "失败";
        long elapsed = Math.max(0, (ok ? connectedAt : now) - startedAt);
        return "[耗时] 单次点击连接结束（" + result + "，尝试 " + rounds + " 轮）累计 " + elapsed + "ms"
                + (ok && now > connectedAt ? "（含末轮测速决策 " + (now - startedAt) + "ms）" : "");
    }
}
