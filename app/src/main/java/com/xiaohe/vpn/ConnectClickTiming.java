package com.xiaohe.vpn;

/** 每次点击独占一个实例。输入统一使用 elapsedRealtime 毫秒，不随墙钟校时跳变。 */
final class ConnectClickTiming {
    private final long startedAt;
    private long connectedAt = -1;
    private long preparedAt = -1;
    private long dialAt = -1;
    private long pickedAt = -1;
    private long refreshMs;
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

    /** 账号预注册完成（0.2.240：连接外围分项计时）。 */
    synchronized void prepared(long now) {
        if (preparedAt < 0) preparedAt = now;
    }

    /** 建好 tun、开始拨号（引擎 connect）的时刻。 */
    synchronized void dialing(long now) {
        if (dialAt < 0) dialAt = now;
    }

    /**
     * 节点选好、马上要发引擎 connect 的时刻（0.2.242：拆节点准备 / 引擎连接）。
     * 0.2.243：只记第一次 —— 多轮重试时不能被后一轮覆盖，否则整轮失败时间会被
     * 算成「节点准备」（#4 的 R1 12s 就曾被算在 R2 的节点准备里）。
     */
    synchronized void picked(long now) {
        if (pickedAt < 0) pickedAt = now;
    }

    /** 本轮自动抓节点（列表为空时刷新）花的时间，可累加（0.2.243）。 */
    synchronized void nodesRefreshed(long ms) {
        if (ms > 0) refreshMs += ms;
    }

    // 测速后可能还会换节点，不能在第一次 connected 就报最终成功。
    // 若最终保留此节点，结束点按它真正连上的时刻算，另列含测速的决策耗时。
    synchronized String finish(long now, boolean success, boolean cancelled) {
        if (finished) return null;
        finished = true;
        boolean ok = success && connectedAt >= 0;
        String result = ok ? "成功" : cancelled ? "取消" : "失败";
        long elapsed = Math.max(0, (ok ? connectedAt : now) - startedAt);
        StringBuilder sb = new StringBuilder();
        sb.append("[耗时] 单次点击连接结束（").append(result)
                .append("，尝试 ").append(rounds).append(" 轮）累计 ").append(elapsed).append("ms");
        if (ok && now > connectedAt) {
            sb.append("（含末轮测速决策 ").append(now - startedAt).append("ms）");
        }
        // 0.2.240：补连接外围分项计时 —— 预注册、建 tun、拨号到连上。
        if (preparedAt >= 0) {
            sb.append("，预注册 ").append(preparedAt - startedAt).append("ms");
        }
        if (preparedAt >= 0 && dialAt >= 0) {
            sb.append("，建tun等 ").append(dialAt - preparedAt).append("ms");
        }
        if (dialAt >= 0 && pickedAt >= 0) {
            sb.append("，节点准备 ").append(pickedAt - dialAt).append("ms");
        }
        if (refreshMs > 0) {
            sb.append("，其中刷新节点 ").append(refreshMs).append("ms");
        }
        if (pickedAt >= 0 && connectedAt >= 0) {
            sb.append("，引擎连接 ").append(connectedAt - pickedAt).append("ms");
        }
        return sb.toString();
    }
}
