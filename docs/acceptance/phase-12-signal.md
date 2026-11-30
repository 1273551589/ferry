# 自动信令：relay 升直连 · 验收

- 日期：2026-11-30 15:50-16:20
- 目的：补上 `phase-12-punch.md` 里「地址交换靠人工抄 IP」的缺口

## 结果

两端经 relay 连上后，**自动**交换打洞地址、自动尝试直连、失败就留在 relay。
传输不受影响。

```
$ ferry send u8.bin --to <id> --relay 192.168.3.100:4435 --relay-token <tok>
using relay path (end-to-end encrypted, hint b1c79ff1549a9656d6af3333ffbf3346)
staying on the relay (E_TIMEOUT: hole punching failed; the peer is probably behind a symmetric NAT)
sent 8388608 bytes in 2.073s (3.9 MiB/s)
```

**这次升级失败，传输照常完成，SHA-256 一致**——这才是重点。
两端在同一台机器上，各自 STUN 拿到的是公网地址，连自己的公网地址需要
hairpin NAT，家用路由器普遍不支持。失败是正确结果，降级是正确行为。

直连成功的路径由单元测试覆盖（`TestUpgradeToDirect`，600ms 一轮）。

## 设计

```
两端 relay 配对上
      ↓
各自 [bind socket → STUN 学映射]
      ↓
在加密 relay 通道上互发 PathHint 帧（0x1A）
      ↓
responder: 先启动 QUIC listener，等到真在读 → 再打洞
initiator:          打洞 → 在同一个 socket 上跑 QUIC
      ↓
成功 → 换 Session 为直连，关掉 relay 连接
失败 → 继续用 relay，只打一行日志
```

用 relay 传信令是唯一可行的做法：**两端在直连建立之前，没有别的共同通道**。
信令走 Noise 加密，relay 看到的 `PathHint` 是密文。

顺序不是随意的：responder **必须**先让 listener 在跑再打洞。
`phase-12-punch.md` 里那个 80 分钟的坑就是这个，这里原样继承。

## 三个缺陷

### 1. `readPathHint` 根本没有超时

```go
deadline := time.Now().Add(timeout)
for {
    if time.Until(deadline) <= 0 { return ... }
    f, err := relay.Recv()   // 阻塞，永不返回
}
```

`Recv` 是阻塞的，循环里的 deadline 检查**永远轮不到**。
后果不是失败，是**挂死整个测试二进制**直到包级超时才被杀。

修：`Recv` 放进 goroutine，用 `select` + `ctx.Done()` 强制超时。
现在 4 秒放弃。

### 2. `PathHint` 读写布局不一致

写：`version, flag, port(2), [ip(4)]`
读：`version, flag, 只在 flag==1 时读 port`

flag==0 时读者少消费 2 字节，`finish()` 报 `E_FRAME: malformed frame`。

**这个错误由 `TestPathHintWithoutAddress` 立刻抓到**——写一个「STUN 失败」的
round-trip 测试，比写十个成功路径的测试有用。

### 3. 【真正的主因】`quic.Transport` 没释放，第三次升级必挂

诊断测试跑三轮同样操作：

```
round 0: init err=<nil> after 614ms     ✅
round 1: init err=<nil> after 604ms     ✅
round 2: init err=<nil> after 1m8.198s  ❌
```

**前两轮成功、第三轮失败**——这是资源泄漏的典型形状。

根因：`UpgradeToDirect` 成功后返回 `Session`，`Close` 只调 `qc.CloseWithError`，
**`quic.Transport` 的读循环和 socket 都还活着**。三个泄漏的 Transport 互相干扰。

修：`Session.Close` 里连 `tr.Close()` 一起关。

修完整套测试从 **100 秒降到 25 秒**——这个数字本身就是证据。

## 现在的诚实边界

| 项 | 状态 |
|---|---|
| relay 上自动交换地址 | ✅ |
| 自动尝试直连、失败留 relay | ✅ 实测 |
| 直连成功后传输可用 | ✅ 单元测试，600ms |
| 信令端到端加密 | ✅ 走 Noise 通道 |
| **跨两个真实 NAT** | ⚠️ 仍未验证 |
| hairpin NAT | ❌ 家用路由器不支持，实测失败并正确降级 |
| 多候选地址（v4+v6） | ❌ 只发一个 v4 地址，`PathHint.Version` 留了扩展位 |

`PathHint` 有 `Version` 字段是刻意的：将来要发多个候选地址（v4、v6、不同网卡）
时，可以靠版本号区分，而不是让旧版本误解析成 v4。
