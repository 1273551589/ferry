# 跨 NAT 打洞 · 验收

- 日期：2026-11-30 15:30-15:55
- 目的：补上 phase-12 §6 记录的缺口——「打洞状态机写好但没接进流程」

## 结果

**打洞 → QUIC 走打洞 socket → 传完文件，SHA-256 一致。**

```
$ ferry recv --punch 192.168.3.159:15401 --peer-addr 192.168.3.159:15400
punch: our public address is 112.0.58.29:27500
punch: probing 192.168.3.159:15400
punch: peer answered from 192.168.3.159:15400 after 1.601s
received 4194304 bytes from AyanamiMacBook-Pro.local in 70ms

$ ferry send p2.bin --punch 192.168.3.159:15401 --punch-bind 192.168.3.159:15400
direct path is up (rtt 34ms, our mapping 112.0.58.29:27508)
sent 4194304 bytes in 57ms (70.1 MiB/s)

$ shasum -a 256 两端 → 一致
```

STUN 拿到了真实公网映射（`112.0.58.29:27500` / `:27508`），
打洞交换了探测包，QUIC 握手在**同一个 socket** 上完成，4 MiB 用 57ms。

## 四个缺陷，前三个的报错都指向错误的方向

### 1. 接收端从不发包，打洞必然失败

第一版只实现了发起端：发送端发探测包，接收端只是等 QUIC。

**NAT 的基本规则是出站包创建映射**，一个只等的端点永远不可达。

症状却是错的方向：`E_TIMEOUT: hole punching failed; the peer is probably behind a symmetric NAT`。
**两边在同一个局域网里，根本没有 NAT。**

修：加 `--peer-addr`，接收端也主动探测。

### 2. 收到回包就停发，对端还没开始发

`HolePunch` 一收到回包就 `close(stop)` 返回。但如果对端是后来才开始的
（它要先看到我们的包才知道该往哪发），这时它的 NAT 上还没有我们的映射。

实测日志：

```
接收端：punch: peer answered from 192.168.3.159:15400 after 2.005s   ← 它成功了
发送端：E_TIMEOUT                                                      ← 它超时了
```

一侧成功、另一侧超时——这个不对称本身就是线索。

修：收到回包后继续发 `punchLinger = 600ms`。

### 3. 后台发送协程没有 join

`HolePunch` 用 `close(stop)` 通知 ticker 协程退出，但**从不等待它真的退出**。
协程可能正卡在 `WriteToUDP` 里，等函数返回、QUIC 开始握手时，16 字节的探测包
还在源源不断地插进握手流里。quic-go 解析失败就丢弃，握手超时。

修：`sync.WaitGroup` + `stopSending()` 统一停止并等待。

### 4. 【真正的主因】接收端的 QUIC listener 必须先启动

这一条花了最久。前三条修完后仍然超时，而**同样的操作在干净 socket 上完全正常**。

定位方法：写三个最小测试对撞——
| 测试 | 结果 |
|---|---|
| 两个全新 socket 直接跑 QUIC | ✅ 通过 |
| 发包/收包/set deadline 之后跑 QUIC | ✅ 通过 |
| 完整打洞后跑 QUIC | ❌ 超时 |

分界点就在「打洞」上。再加一个 `started` channel 让 listener 启动完成后才打洞：

```go
started := make(chan struct{})
go func() { QuicOverAcceptStarted(ctx, conn, cfg, started) ... }()
<-started        // 等 listener 真的在读
HolePunch(...)   // 再打洞
```

**立刻通过。** 根因：探测包在 quic-go 的读循环启动前到达，就是没人消费的数据报；
握手超时又设得短，于是连接失败，看起来像打洞没成功。

为此新增 `QuicOverAcceptStarted`，把「listener 已就绪」变成一个可等待的信号。

## 现在的诚实边界

| 项 | 状态 |
|---|---|
| 单向打洞（对称探测） | ✅ 实测通过 |
| 打洞后在同一 socket 上跑 QUIC | ✅ 实测通过 |
| STUN 学习真实公网映射 | ✅ `112.0.58.29:27508` |
| **对称型 NAT** | ❌ 打洞必失败，回落 relay |
| **hairpin NAT**（自己连自己的公网地址） | ❌ 多数家用路由器不支持，报超时 |
| **两端地址交换** | ⚠️ 目前靠人工传 `--punch` / `--peer-addr`，没有自动信令 |
| 跨真实 NAT 的两台机器 | ⚠️ 未验证（测试都在同一 LAN） |

最后一项是最重要的诚实说明：**打洞代码路径已验证，但真正跨两个不同 NAT 的场景
需要一台不在本网段的机器**。这次验证的是「打洞 → QUIC」这条链路能通，
不是「穿透了某个具体的 NAT」。

## 信令缺口

`internal/transport/signal.go` 定义了双方交换地址的报文格式（有测试），
但**还没接进 relay 流程**。现在要人工把两边的地址抄给对方。

自动化的样子应该是：relay 配对成功后，两端通过加密通道互换 STUN 地址，
同时打洞，成功了就切换到直连、把 relay 连接降级为备用。

这是下一步，不是已完成的部分。
