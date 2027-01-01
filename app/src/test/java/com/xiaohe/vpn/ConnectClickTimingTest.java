package com.xiaohe.vpn;

/** 用确定的单调时钟值回放，不需要 Android SDK。 */
public final class ConnectClickTimingTest {
    private static void require(boolean ok, String message) {
        if (!ok) throw new AssertionError(message);
    }

    public static void main(String[] args) {
        ConnectClickTiming click = new ConnectClickTiming(1000);
        click.beginRound(); // 首轮超时
        click.beginRound();
        click.connected(25955);
        String success = click.finish(30000, true, false);
        require(success.contains("成功，尝试 2 轮") && success.contains("累计 24955ms") &&
                success.contains("决策 29000ms"), success);
        require(click.finish(31000, false, true) == null, "重复收尾");

        ConnectClickTiming retry = new ConnectClickTiming(800);
        retry.beginRound();
        retry.connected(2000); // 已连但自动择优决定再换出口
        retry.beginRound();
        retry.connected(7000);
        String last = retry.finish(8000, true, false);
        require(last.contains("累计 6200ms"), last);

        ConnectClickTiming fail = new ConnectClickTiming(100);
        for (int i = 0; i < 3; i++) fail.beginRound();
        String failure = fail.finish(25100, false, false);
        require(failure.contains("失败，尝试 3 轮") && failure.contains("累计 25000ms"), failure);
        ConnectClickTiming prep = new ConnectClickTiming(500);
        require(prep.finish(10500, false, false).contains("失败，尝试 0 轮）累计 10000ms"), "预注册失败");
        ConnectClickTiming cancelled = new ConnectClickTiming(200);
        require(cancelled.finish(220, false, true).contains("取消"), "取消不应记成失败");

        // 0.2.240：连接外围分项计时（预注册 / 建tun / 拨号到连上）。
        ConnectClickTiming phases = new ConnectClickTiming(1000);
        phases.beginRound();
        phases.prepared(1800);
        phases.dialing(4200);
        phases.picked(4700);
        phases.connected(15100);
        String detail = phases.finish(15200, true, false);
        require(detail.contains("预注册 800ms"), detail);
        require(detail.contains("建tun等 2400ms"), detail);
        // 0.2.242：拆成「节点准备」与「引擎连接」两段。
        require(detail.contains("节点准备 500ms"), detail);
        require(detail.contains("引擎连接 10400ms"), detail);
        require(detail.contains("累计 14100ms"), detail);

        // 0.2.243：picked 只记第一次（多轮重试不被 R2 覆盖），并单列刷新节点耗时。
        ConnectClickTiming retryPick = new ConnectClickTiming(1000);
        retryPick.beginRound();
        retryPick.dialing(2000);
        retryPick.picked(2200);
        retryPick.nodesRefreshed(1500);
        retryPick.picked(9000);
        retryPick.connected(12000);
        String rp = retryPick.finish(12100, true, false);
        require(rp.contains("节点准备 200ms"), rp);
        require(rp.contains("刷新节点 1500ms"), rp);
        require(rp.contains("引擎连接 9800ms"), rp);
    }
}
