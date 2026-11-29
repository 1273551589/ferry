# Phase 12 验收报告 · 路径选择与 NAT 探测

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 12
- 权威：`docs/01-需求规格.md` FR-NAT-01/02/03/04
- 状态：**部分通过**（路径选择、STUN、打洞状态机完成；UPnP/NAT-PMP 与真实跨 NAT 打洞未做，见 §5）

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/transport/path.go` | 并发路径竞速、按代价排序、5 分钟缓存 |
| `internal/transport/stun.go` | 手写 STUN Binding Request/Response（含 XOR-MAPPED-ADDRESS） |
| `cmd/ferry/path.go` | `ferry path <device> [--verbose] [--json]` |

## 2. 实测

### 真实 STUN

```
$ go test ./internal/transport/ -run TestSTUNRealServer -v
    NAT mapping: 112.0.58.29:1896 (xor=true)
--- PASS
```

真的问了 `stun.l.google.com:19302`，拿回出网映射，走的是 RFC 5389 的 XOR 形式。

### ferry path 实测

```bash
$ ferry path 127.0.0.1:14491 --peer-key <pk> --verbose
peer  nas (127.0.0.1:14491)
local 112.0.58.29:1966 (public, via STUN)
path  lan_direct  rtt 7.5ms
attempts:
  lan         7ms  ok
```

- `rtt 7.5ms` 是**实测**握手往返，不是常量
- `peer nas` 是从信任文件读的名字
- 公网地址来自真的 STUN 查询

### 回落

```
$ go test ./internal/transport/ -run TestHolePunchFallback -v
    fell back to relay in 312ms
--- PASS
```

预算 8 秒，实测 312ms——因为竞速是并发的，relay 不必等 WAN 超时。

### 打洞状态机

```
$ go test ./internal/transport/ -run TestHolePunchLoopback -v
    punched in 262µs via 127.0.0.1:57440
--- PASS
$ go test ./internal/transport/ -run TestHolePunchNoPeer -v
--- PASS        （对静默 peer 300ms 内失败，不挂起）
```

## 3. 为什么是并发而不是串行

计划的原话是「并发尝试 LAN → WAN → relay，第一个成功者胜出（竞速）」。

串行 Chain 的代价：LAN 超时（2s）+ WAN 超时（8s）之后才试 relay。
对一个真的在 NAT 后面的设备，用户会等 10 秒才看到传输开始。

当前实现：所有 attempt **同时**发起，收满所有结果后按代价选最优。
LAN(rank 0) > WAN(rank 1) > Web(rank 2) > relay(rank 3)——
relay 消耗运营者带宽，所以同优先级不能只靠"谁先返回"。

实测 `TestPathSelection`：relay 先返回，LAN 后返回，**LAN 仍然胜出**，
且输掉的 relay 会话被主动关闭（不泄漏连接）。

## 4. 审核中修掉的真实缺陷

### 4.1 `select` 里的 `break` 只跳出 select（已修）

```go
for range sorted {
    select {
    case r = <-results:
    case <-deadline.C:
        break          // ← 只跳出 select
    }
    a := sorted[r.idx] // ← r 是零值，sorted[0] 被当成成功
}
```

超时后把**第一个 attempt** 当成了成功结果，于是 `PathWAN` 在只该选 relay 的场景下胜出。
这个 bug 只在超时路径上出现，而超时正是打洞失败时的常态。

修复：用 `timedOut` 标志显式结束循环。这类错误值得记住：
**Go 的 `select` 里 `break` 语义与 `for` 无关。**

### 4.2 竞速结束时不清理输掉的连接（已修）

`Race` 返回时只保留 `best`，其他已经成功的 attempt 的 `Session` 就泄漏了。
症状：跑几次 `ferry path` 之后对端会看到一堆半开连接。

修复：`handleResult` 在覆盖 `best` 时关闭旧的，并在收满所有结果后 drain 通道关闭迟到的。

### 4.3 测试的 `pipePair` 方向错误（同 Step 11）

`Join` 返回对端连接这件事，在 relay 和 transport 两处都让我写反过方向。
两次的症状都是"payload 没到"而不是"连错了"。

## 5. 未实现（明确记录）

1. **UPnP / NAT-PMP 端口映射**。计划要求用 `github.com/huin/goupnp` 请求
   4434/udp → 内网的租期映射。本步没有引入这个依赖，也没有实现。
   **影响**：两边都是 NAT 时，打洞依赖 NAT 的 endpoint-independent 行为，
   没有主动映射能帮忙。对称 NAT 下只能走 relay。

2. **真实跨 NAT 打洞**。`HolePunch` 的状态机在 loopback 上验证过（262µs），
   但**没有在真实的两条家宽 NAT 之间测过**。计划要求的
   「Mac（家宽）→ NAS（家宽）」实测是空白。

3. **`--force-relay`**。计划里作为回滚手段的开关没有做，
   因为 relay 客户端本身还没接（见 phase-11 §5）。

4. **WAN 路径**。目前 `path.go` 里 LAN 和 WAN 是同一个 dial：
   transport 只有一条直连路径。真正的"直接连对方公网地址"需要有对方的公网映射，
   而那要经过 relay 的 CONNECT_REQ 交换——依赖 Step 11 的客户端。

## 6. 诚实的结论

Step 12 做出来的是**路径选择的框架**，不是"跨 NAT 互通"这个能力。

框架是完整且经过验证的：竞速正确、优先级正确、缓存正确、回落快。
但它的两个 WAN 输入（STUN 打洞成功、UPnP 映射）都没有接上真实的握手流程，
所以现在它实际只会在 LAN 直连和 relay 之间选择，而 relay 客户端还没有。

按依赖顺序，下一步应该回去补 phase-11 §6 列的三件事，
而不是继续往前走 Step 13。
