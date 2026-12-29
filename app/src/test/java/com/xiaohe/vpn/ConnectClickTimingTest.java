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
    }
}
