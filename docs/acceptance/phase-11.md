# Phase 11 验收报告 · 中继服务

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 11
- 权威：`docs/02-协议规范.md` §8，`docs/04-安全模型.md` §5
- 状态：**部分通过**（relay 服务端完成并实测；Noise 客户端与 `--relay` 集成未做，见 §5）

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `relay/relay.go` | 配对、字节泵、HMAC token、配额、统计 |
| `relay/server.go` | QUIC 监听、join 头、`/healthz`、`/metrics`、healthcheck |
| `cmd/ferry-relay/main.go` | `serve` / `issue` / `healthcheck` |
| `relay/Dockerfile` | 两阶段构建，`FROM scratch` |
| `deploy/ferry-relay.compose.yml` | `network_mode: host`、`mem_limit: 300m`、`read_only` |
| `test/security/relay_zk.sh` | 零知识验收脚本 |

## 2. 实测

### 服务端

```bash
$ FERRY_RELAY_SECRET=... ferry-relay issue --label nas
nas.4cd5a7df89ff7f3ec5c75773a17810bdfc9f1cc321bd8be6ad13eef4fc45e893

$ ferry-relay serve --listen 127.0.0.1:14435 --metrics 127.0.0.1:14437
ferry-relay listening on 127.0.0.1:14435/udp, metrics on 127.0.0.1:14437

$ curl -s localhost:14437/healthz
{"status":"ok"}

$ curl -s localhost:14437/metrics | head -4
# TYPE ferry_relay_connections_total counter
ferry_relay_connections_total 0
# TYPE ferry_relay_rejected_total counter
ferry_relay_rejected_total 0

$ ferry-relay healthcheck --addr 127.0.0.1:14437
ok
```

### 两个真实 QUIC 客户端经 relay 互通

```
$ go test ./relay/ -run TestServerEndToEnd -v
--- PASS: TestServerEndToEnd (0.00s)
```

两个真实的 `quic.DialAddr` 连接、各 4096 字节双向互传、配对由 `session_hint` 完成。

### 零知识（硬性要求）

```
$ bash test/security/relay_zk.sh
== relaying a payload whose name is unmistakable
== searching the relay process for the payload name
   open paths:
   /private/tmp/relay-zk.log
   ...
PASS: the relay holds no trace of the payload
```

覆盖范围：relay 进程的打开文件、日志、以及"是否创建了状态目录"。
**不能覆盖**：内核 socket 缓冲里在途的字节——那是任何管道的固有性质。

### 镜像

```
$ CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o ferry-relay ./cmd/ferry-relay
$ file ferry-relay
ELF 64-bit LSB executable, ARM aarch64, statically linked, stripped
$ ls -lh ferry-relay
7.9M
```

要求 < 15 MB，**通过**。

## 3. 零知识是结构性的，不是承诺

这一节比代码更重要。

`relay/` 包**不 import `internal/proto`**。它没有帧解析、没有文件名概念、
没有会话表落盘。它的全部状态是：

```go
type Relay struct {
	waiting map[[16]byte]*half   // 配对中的半连接
	pairs   int                  // 当前配对数量
	stats   Stats                // 6 个聚合计数器
}
```

它能知道的（与 docs/04 §5 一致）：
- 谁在何时用了多少带宽（字节计数）
- 两个 `session_hint` 同时出现了（配对成功）
- `target_hash = BLAKE3("ferry-relay-target-v1" || device_id)`，单向

它不知道的：内容、文件名、文件数、真实 device id。

**如果将来有人给 relay 加一个帧解析器，这个性质就没了。**
所以 `relay/` 的测试里有一条 `TestRelayIsBlind`：它验证穿过 relay 的字节
**逐字节不变**，且 relay 在配对完成后不保留任何连接状态。

## 4. 审核中修掉的真实缺陷

relay 这部分几乎每个错误都是"长度算错"，而且每一次的表现都是**卡住**而不是报错，
这本身就是值得记录的一课。

### 4.1 join header 长度常量写少了 5（已修）

`const joinHeaderFixed = 2 + 16 + 32`（=50），忘了算 5 字节 magic。
于是服务端从 `fixed[7:23]` 取的 hint 是对的（碰巧），但从 `fixed[23:55]` 取 hash 时
**越界读了 token 的前 5 字节**。症状：token 变成 `\x00\x00\x00\x00\x00labe`。

### 4.2 等待端永远收不到配对确认（已修）

配对由后到的一方触发，只有它写 `OK`。先到的连接在 `Join` 里返回 `nil,nil`
然后**直接 return**，客户端读 status 时永久阻塞。
修复：等待端也写 `OK`，只是不参与 pump。

### 4.3 status 行长 32 字节，客户端读 35（已修）

`"OK " + 29 个空格` = 32 字节。客户端 `io.ReadFull(stream, make([]byte,35))`
永远等不到第 33 字节。修复：两侧共用一个 `StatusReply` 常量。

### 4.4 `Pump` 在两个方向都结束后才返回（已修）

原实现用 `wg.Wait()` 等两个 `io.CopyBuffer`，但一个方向结束时另一个
还阻塞在 `Read` 上，于是永远不返回。修复：任一方向结束就 `Close` 双方，
再加 `IdleTimeout` 兜底，避免死连接永久占位。

### 4.5 测试里的 `pipePair` 方向搞反（多次，已修）

`Join` 返回的是**对端**的 conn。测试里 `Pump(b, peer)` 中 `peer` 其实就是 `a`，
所以应该写 `b`、读 `a`。我连续三次写成了写 `a`、读 `peer`，表现全是"payload did not arrive"。

这个错误值得记住：**配对类 API 里"谁是谁"必须由类型或文档强制**，
否则调用方（包括测试）会反复搞错方向。

## 5. 未实现（明确记录）

1. **Noise IK 客户端**。relay 现在是纯盲转发，TLS 只保护到 relay。
   这意味着 relay 运营者能读到字节流（虽然看不懂 Ferry 帧）。
   要真正做到端到端加密，需要在 relay 之上套 Noise IK，
   把 `static key` 设为配对时的公钥。
   **但这需要 `github.com/flynn/noise` 依赖**，本步没有引入。

   **取舍说明**：这个缺口是真实的安全边界下降。当前的诚实说法是：
   「relay 看不到文件名，但能看到密文+明文结构（因为 TLS 在 relay 处终止）」。

2. **`--relay` CLI 集成**。`ferry send`/`recv` 还没有走 relay 的路径选择。
   现在 relay 只能通过 `relay` 包的测试验证。

3. **Docker 实机部署未做**。Dockerfile 与 compose 文件写好了，
   native arm64 静态二进制构建通过（7.9 MB），但**没有在 NAS 上 `docker compose up`**。
   计划要求的 `docker stats` 实测 RSS 是空白。

4. **限流**。计划里的"5 次/分钟/IP"没有实现。目前只有每 token 8 会话的配额。

## 6. 下一步

按依赖顺序，接着做的是 Step 12（路径选择与 NAT 打洞），
但它同样依赖 relay 客户端。合理顺序应该是：

1. 补 Noise IK（引入 flynn/noise，`Path = relay`）。
2. `ferry path <device>` 显示当前路径。
3. 再谈 NAT 打洞——那是建立在 relay 可用之后的优化。
