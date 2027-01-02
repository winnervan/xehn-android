package com.xiaohe.vpn;

/**
 * 出口校验失败的定性（0.2.248，纯 JVM，便于行为测试）。
 *
 * 背景：真机 0.2.247 连续三次打出一模一样的断熔：
 *   [vpn] 出口校验失败，已断熔（持续监控）：出口 IP 14.241.241.129 (VN)
 *         与节点 183.101.245.95 (KR) 不是同一个国家（warp=off：…）
 * 而 warp=off 已经说明流量没有走前置 WARP —— 剩下的两种可能必须分开：
 *
 *   ① **真直连泄漏**：流量根本没进隧道，从本机物理网卡直接出去
 *      → 出口 IP == 本机直连 IP → 必须立刻断熔；
 *   ② **中继 GeoIP 漂移**：流量确实走了中继，只是中继自己的出口 IP 与节点
 *      标注的国家对不上（VPN Gate 列表的国家标注不是实时校准的）
 *      → 出口 IP != 直连 IP → 不该断死，跳过这个节点换下一个即可。
 *
 * warp=on（真回退到前置 WARP）与拿不到直连 IP 的情况一律按真泄漏处理：
 * 没有证据时不放过。判定本身（国家不符）仍由引擎负责，这里只选处置方式。
 */
final class EgressLeakVerdict {

    /** 真泄漏（含 WARP 回退、或没有直连 IP 可对照）：必须断熔。 */
    static final String TRUE_LEAK = "true-leak";
    /** 中继自己的出口 IP 与节点国家标注不一致：跳过该节点，不断熔。 */
    static final String GEOIP_DRIFT = "geoip-drift";

    private EgressLeakVerdict() {
    }

    /**
     * @param warpOff  泄漏原因里是否写着 warp=off
     * @param exitIp   这次查到的出口 IP（trace 的 ip=）
     * @param directIp 本机物理出口 IP（绕过隧道量的；空 = 没量到）
     * @return {@link #TRUE_LEAK} 或 {@link #GEOIP_DRIFT}
     */
    static String classify(boolean warpOff, String exitIp, String directIp) {
        if (!warpOff) {
            return TRUE_LEAK;
        }
        // 少了任何一边就没法对照：无证据不放过。
        if (exitIp == null || exitIp.isEmpty() || directIp == null || directIp.isEmpty()) {
            return TRUE_LEAK;
        }
        return exitIp.equals(directIp) ? TRUE_LEAK : GEOIP_DRIFT;
    }
}
