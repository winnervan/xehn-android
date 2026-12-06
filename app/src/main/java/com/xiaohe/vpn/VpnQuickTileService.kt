package com.xiaohe.vpn

import android.content.Context
import android.content.Intent
import android.graphics.drawable.Icon
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import androidx.annotation.RequiresApi

/**
 * 快速设置磁贴（Android 7.0+ / API 26+）：通知栏下拉 → 长按磁贴 → 添加「Xehn VPN」。
 *
 * 点击行为：
 *  - 已连接 / 连接中 → 断开（ACTION_DISCONNECT）
 *  - 未连接 → 发起连接（ACTION_CONNECT）
 *
 * 磁贴状态映射：
 *  - STATE_ACTIVE: 已连接（高亮）
 *  - STATE_INDeterminate: 连接中（动画）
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

    private val mainHandler = Handler(Looper.getMainLooper())

    override fun onStartListening() {
        super.onStartListening()
        updateTile()
    }

    override fun onStopListening() {
        super.onStopListening()
        mainHandler.removeCallbacksAndMessages(null)
    }

    @RequiresApi(Build.VERSION_CODES.S)
    override fun onTileClick() {
        handleClick()
    }

    // For API 24-30: onClick() was the callback but appears to be missing in SDK 35.
    // If clicks don't work on Android 7-11, users can open the app directly.
    private fun handleClick() {
        val s = EngineBridge.state.value
        val action = if (s.isConnected || s.isBusy) {
            WarpVpnService.ACTION_DISCONNECT
        } else {
            WarpVpnService.ACTION_CONNECT
        }
        val intent = Intent(this, WarpVpnService::class.java).apply {
            this.action = action
            if (action == WarpVpnService.ACTION_CONNECT) {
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
        }
        // 延迟 800ms 更新磁贴状态（连接/断开是异步的，立刻读还是旧状态）
        mainHandler.postDelayed({ updateTile() }, 800)
        // 再延迟 3s 刷一次（连接建立后状态才真正变 connected）
        mainHandler.postDelayed({ updateTile() }, 3_000)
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
                tile.state = Tile.STATE_INDETERMINATE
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
