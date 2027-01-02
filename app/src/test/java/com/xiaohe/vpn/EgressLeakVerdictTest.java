package com.xiaohe.vpn;

/** 纯 JVM 行为测试：出口泄漏的定性（0.2.248）。 */
public final class EgressLeakVerdictTest {

    private static void require(boolean ok, String message) {
        if (!ok) throw new AssertionError(message);
    }

    private static void eq(String got, String want, String message) {
        require(want.equals(got), message + "：实际 " + got + "，应为 " + want);
    }

    public static void main(String[] args) {
        // 1) 真机那例：warp=off，出口 14.241.241.129 (VN)，直连 IP 不同 → GeoIP 漂移。
        eq(EgressLeakVerdict.classify(true, "14.241.241.129", "113.108.1.2"),
                EgressLeakVerdict.GEOIP_DRIFT,
                "warp=off 且出口 != 直连，应判中继 GeoIP 漂移（跳过节点，不断熔）");

        // 2) warp=off 但出口就是本机直连 IP → 真直连泄漏，必须断熔。
        eq(EgressLeakVerdict.classify(true, "113.108.1.2", "113.108.1.2"),
                EgressLeakVerdict.TRUE_LEAK,
                "出口 == 直连，应判真直连泄漏");

        // 3) warp=on（真回退到前置 WARP）不管直连不直连，一律真泄漏。
        eq(EgressLeakVerdict.classify(false, "14.241.241.129", "113.108.1.2"),
                EgressLeakVerdict.TRUE_LEAK,
                "warp=on 应判真泄漏");

        // 4) 没量到直连 IP / 出口 IP 为空：无证据不放过。
        eq(EgressLeakVerdict.classify(true, "14.241.241.129", ""),
                EgressLeakVerdict.TRUE_LEAK,
                "没有直连 IP 时应按真泄漏处理");
        eq(EgressLeakVerdict.classify(true, "14.241.241.129", null),
                EgressLeakVerdict.TRUE_LEAK,
                "直连 IP 为 null 时应按真泄漏处理");
        eq(EgressLeakVerdict.classify(true, "", "113.108.1.2"),
                EgressLeakVerdict.TRUE_LEAK,
                "没有出口 IP 时应按真泄漏处理");

        System.out.println("EgressLeakVerdictTest OK");
    }
}
