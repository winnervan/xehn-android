# 0.2.130 · 「家宽」标签必须来自证据，猜不出来就写未分类

## 起因

0.2.129 把「家宽优先」变成了硬约束（自动择优不得把家宽换成机房）。但复查引擎的
分类逻辑时发现：这个约束建在流沙上。

```go
func heuristicClass(asnStr, blob string) string {
    if hardDCASN[parseASN(asnStr)] || containsAny(blob, dcKeywords) {
        return "datacenter"
    }
    return "residential"      // ← 认不出来就当住宅
}
```

- 硬机房 ASN 表只有 19 个，其他 IDC 一律漏网；
- 真机日志（2026-12-09 09:4x）写明：`节点分类补证只完成 0 个`（ip-api 超时）、
  `ipwho.is 没有响应` → **98 个节点里 82 个靠这条规则被判成家宽**；
- 那批里就有连不上的（JP家宽15）和 16 KB/s 的（JP家宽04）。

于是「家宽优先 + 不降级」会把这些节点稳稳留在出口上 —— 比原来按速度选还糟。

## 改法

`heuristicClass` 改成三档，**只有证据才下结论**：

| 条件 | 结论 |
|---|---|
| 云厂商 ASN（19 个）/ 机房关键词 | `datacenter`（负面证据够硬） |
| **新增** 住宅 ASN 白名单（KT/SKB/LGU+/NTT/KDDI/SoftBank/Comcast/Charter/DT/Orange…）或住宅品牌命中 | `residential` |
| 两者都没有 | **`unknown`**（不再猜） |

配套：

- 分类来源落进 `ClassSource`：`ipapi` / `ipwho` / `heur` / `heur-none`；
- 界面标签区分：`家宽` / **`家宽·推断`** / `机房` / `未分类`；
- 排序上「家宽·推断」按 **未知** 处理（`classRankOf`），只有 ip-api / ipwho 直接
  判定的家宽才拿到最高优先级；
- 收尾日志从「二分，不留未分类」改成：
  `分类兜底：证据判家宽 N · 判机房 M · 无证据保持未分类 K（不猜）`；
- 外部源全挂时多一个文本证据：VPN Gate 自带的 `Operator` 字段也参与匹配。

## 测试

`engine/warp/vpngate_class_test.go`（已并入 CI 硬门禁）：

- 云厂商 ASN → 机房；机房关键词 → 机房；
- 住宅 ASN / 住宅品牌 → 家宽；
- **无任何证据 → unknown**（这条是本次的核心）；
- 云厂商 ASN 与住宅品牌同时命中 → 机房（负面证据优先）。

## 代价

外部 API 全挂的那一轮，「家宽」会变少甚至一个都没有，界面上一堆 `未分类`。
这是刻意的：**不确定比错标好** —— 错标会让 App 长期用一条风控分高的线路，
而用户根本看不出来。
