package com.xiaohe.vpn

import android.content.Intent
import android.graphics.drawable.Icon
import android.os.Build
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch

/**
 * 快速设置磁贴（Android 7.0+ / API 26+）：通知栏下拉 → 长按磁贴 → 添加「Xehn VPN」。
 *
 * 点击行为：
 *  - 已连接 / 连接中 → 断开（ACTION_DISCONNECT）
 *  - 未连接 → 发起连接（ACTION_CONNECT）
 *
 * 磁贴状态映射：
 *  - STATE_ACTIVE: 已连接（高亮）
 *  - 连接中：没有对应常量，用 STATE_INACTIVE + 文案
 *  - STATE_INACTIVE: 未连接（灰色）
 *
 * 设计约束：
 *  - TileService 由 SystemUI 绑定到 App 进程，不是独立的系统进程；
 *  - 它可以在前台启动 WarpVpnService（用户刚点了磁贴 = 可见交互）；
 *  - 如果系统 VPN 授权还没给，连接会静默失败（日志里有记录），
 *    用户下次从 App 里正常连接时会弹授权弹窗。
 *  - 所有连接逻辑仍在 WarpVpnService 里，磁贴只是快捷入口。
 */
class VpnQuickTileService : TileService() {

    /**
     * 0.2.250：磁贴状态刷新改用协程轮询。
     *
     * 原来只 postDelayed 800ms 与 3s 两拍 —— 真机连接常见 5–8s，慢于 3s 的连接
     * 磁贴会一直显示「未连接 / 连接中」。现在按真实状态轮询到稳定为止，
     * onStopListening / onDestroy 取消。
     */
    private val tileScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private var pollJob: Job? = null

    override fun onStartListening() {
        super.onStartListening()
        updateTile()
    }

    override fun onStopListening() {
        super.onStopListening()
        pollJob?.cancel()
        pollJob = null
    }

    override fun onDestroy() {
        tileScope.cancel()
        super.onDestroy()
    }

    /**
     * 点击回调。
     *
     * 只有 `onClick()`：`TileService` 从 API 24 起就是这个方法名，SDK 35 里也没有
     * `onTileClick` 这个成员 —— 之前按名字猜的那次直接编译失败
     * （`'onTileClick' overrides nothing`），这一版以编译器为准改回来。
     */
    override fun onClick() {
        handleClick()
    }

    private fun handleClick() {
        val startedAt = android.os.SystemClock.elapsedRealtime()
        val s = EngineBridge.state.value
        val action = if (s.isConnected || s.isBusy) {
            WarpVpnService.ACTION_DISCONNECT
        } else {
            WarpVpnService.ACTION_CONNECT
        }
        val intent = Intent(this, WarpVpnService::class.java).apply {
            this.action = action
            if (action == WarpVpnService.ACTION_CONNECT) {
                putExtra(WarpVpnService.EXTRA_CLICK_STARTED, startedAt)
                val settings = SettingsStore.load(this@VpnQuickTileService)
                putExtra(WarpVpnService.EXTRA_PROTO, settings.proto)
                putExtra(WarpVpnService.EXTRA_PSIPHON, settings.psiphon)
                putExtra(WarpVpnService.EXTRA_OPENVPN, settings.openvpn)
            }
        }
        try {
            if (action == WarpVpnService.ACTION_CONNECT && Build.VERSION.SDK_INT >= 26) {
                startForegroundService(intent)
            } else {
                startService(intent)
            }
        } catch (t: Throwable) {
            EngineBridge.note("[tile] 启动服务失败：${t.message}")
            if (action == WarpVpnService.ACTION_CONNECT) {
                ConnectClickTiming(startedAt).finish(android.os.SystemClock.elapsedRealtime(), false, false)
                    ?.let { EngineBridge.note(it) }
            }
        }
        // 连接/断开是异步的：按真实状态轮询到稳定（最多 15s），不再固定两拍。
        pollTileUntilSettled(wantConnected = action == WarpVpnService.ACTION_CONNECT)
    }

    /**
     * 轮询磁贴状态直到本轮动作落定（0.2.250）。
     *
     * 连接动作等 connected；断开动作等既非 connected 也非 busy。15s 兜底，
     * 面板收起（onStopListening）或服务销毁时取消。
     */
    private fun pollTileUntilSettled(wantConnected: Boolean) {
        pollJob?.cancel()
        pollJob = tileScope.launch {
            val deadline = System.currentTimeMillis() + 15_000
            while (isActive && System.currentTimeMillis() < deadline) {
                updateTile()
                val st = EngineBridge.state.value
                if (wantConnected) {
                    if (st.isConnected) break
                } else if (!st.isConnected && !st.isBusy) {
                    break
                }
                delay(400)
            }
            updateTile()
        }
    }

    private fun updateTile() {
        val tile = qsTile ?: return
        val s = EngineBridge.state.value
        when {
            s.isConnected -> {
                tile.state = Tile.STATE_ACTIVE
                tile.label = getString(R.string.app_name)
                tile.contentDescription = getString(R.string.tile_connected)
            }
            s.isBusy -> {
                // Tile 只有 UNAVAILABLE / INACTIVE / ACTIVE 三个状态，没有「连接中」；
                // 用 INACTIVE + 文案表达，避免再引用不存在的常量。
                tile.state = Tile.STATE_INACTIVE
                tile.label = getString(R.string.app_name)
                tile.contentDescription = getString(R.string.tile_connecting)
            }
            else -> {
                tile.state = Tile.STATE_INACTIVE
                tile.label = getString(R.string.app_name)
                tile.contentDescription = getString(R.string.tile_disconnected)
            }
        }
        tile.icon = Icon.createWithResource(this, R.drawable.ic_vpn_notification)
        tile.updateTile()
    }
}
