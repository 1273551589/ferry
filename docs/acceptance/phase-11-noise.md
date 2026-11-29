# Phase 11 补充验收 · Noise IK 端到端加密

- 日期：2026-11-30
- 补的是 phase-11 报告 §5 的第 1 项缺口
- 权威：`docs/02-协议规范.md` §8.1（Noise IK）、`docs/04-安全模型.md` §5
- 状态：**通过**

## 1. 为什么这一步重要

phase-11 的 relay 是盲转发：它不解析 Ferry 帧、不知道文件名、不落盘。
但 TLS 在 relay 处终止，所以**运营者能读到字节流**（虽然看不懂帧格式）。
当时的诚实说法是「relay 看不到文件名，但能看到密文结构」。

现在补上 Noise IK 之后，relay 看到的是**真正的密文**：连帧类型都读不到。

## 2. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/transport/relayclient/noise.go` | Noise IK 握手、帧加解密、`Codec` 实现 |
| `internal/transport/relayclient/keys.go` | Ed25519 ⇄ X25519 转换 |
| `internal/transport/relayclient/dial.go` | relay 建连、join 头、SessionHint、TargetHash |
| `internal/transport/relayclient/e2e_test.go` | 真实 relay 上的加密传输 |
| `cmd/ferry` | `send --relay/--relay-token/--force-relay`、`recv --relay` |

## 3. 实测

### 加密传输（CLI，真实 relay）

```
$ ferry recv --relay 127.0.0.1:14438 --relay-token <tok> --peer-key <A>
$ ferry send /tmp/relay-test.bin --to 127.0.0.1:14438 --peer-key <B> \
      --relay 127.0.0.1:14438 --relay-token <tok>
relay-test.bin [########################] 100%  4.0 MiB/4.0 MiB  54.9 MiB/s
sent 4194304 bytes in 73ms (54.9 MiB/s)

$ shasum -a 256 两端
43dcc255f641aa7b91799721ba4d684c15d1a26eabb6081fb94094af9f820384  ✓ 一致
```

### 零知识（relay 看不到文件名）

```
$ go test ./internal/transport/relayclient/ -run TestRelayCannotSeeFilenames -v
    file arrived as "SECRET_PROJECT_NAME_9x7.dat"; the relay saw only ciphertext
--- PASS
```

文件以真实名字落盘，而 relay 的日志与状态里找不到它。

### 冒充者被拒

```
$ go test -run TestRelayRejectsImpostor -v
    both sides refused: E_TIMEOUT (no reply to the noise handshake;
                                     the peer may not hold the pinned key)
--- PASS
```

一个知道 relay token 但没有对方私钥的攻击者，无法完成握手。

### 全套测试

```
$ go test ./internal/transport/relayclient/ -race
ok  github.com/sleep/ferry/internal/transport/relayclient
```

覆盖：握手、1 MiB 单帧、200 帧序列、错误静态键、过期对方公钥、
篡改密文、超限帧、密钥转换、hint 对称性、target hash、端到端传输。

## 4. 审核中修掉的真实缺陷

这一轮全部缺陷的共同点：**症状与原因距离极远**。

### 4.1 握手永远挂起（两个独立原因）

**原因 A**：`staticFromEd25519` 把 Ed25519 的 **seed** 直接当成 X25519 私钥交给
Noise。而 Noise 的 `DH25519` 只做 clamp，不做 SHA-512 展开——传 seed 进去，
它算出的静态公钥就跟 `ed25519ToX25519(pub)` 推出来的不一致，握手必然失败。

**原因 B**：响应方拒绝消息 1 后**直接返回不回复**，发起方在 `readMessage` 上永远等。
这是 Noise IK 的固有行为，不是 bug——但**客户端必须自己加超时**，否则拒绝变成挂起。

现在：标量显式展开（`x25519Keypair`），并且握手读有 `HandshakeTimeout`。

### 4.2 长度前缀 2 字节装不下 1 MiB 帧

```go
if len(ct) > 0xffff { return err }   // 1 MiB 帧必然失败
```

协议允许 8 MiB payload，而我把长度前缀写成 16 位。症状是
`E_FRAME: encrypted frame does not fit a length prefix`。
改成 32 位。这个 bug 会把实际传输上限压到 64 KiB，但因为本机测试都用小块，
直到真传 1 MiB 才暴露。

### 4.3 设备 id 推导错误 → 症状是「对方不在线」

接收端用 `--peer-key` 的**前 8 字节**当 device id，而正确值是
`BLAKE3(public key)[:8]`。两个客户端因此算出**不同的 SessionHint**，
relay 永远配不上对，用户看到的是：

```
E_RELAY_DOWN: relay is unavailable (the relay did not pair us; is the peer online?)
```

一条关于密钥推导的错误，长得像一条关于网络可达性的错误。
定位方式是在 relay 上打印两边的 hint（`FERRY_RELAY_DEBUG=1`）：

```
[dbg] join hint=da2755548a913c8a1ffeb09da3fc14f8 token=dbg2   ← 错
[dbg] join hint=ef343018ac12eddc3d0377e0b79978cf token=dbg2   ← 对
```

已加 `TestDeviceIDDerivation` 锁住这个推导。

### 4.4 relay 等待端提前返回，连接失去所有者

配对成功后，等待端写完 `StatusReply` 就 `return`，而 Pump 在另一个 goroutine 里。
等待端 goroutine 结束时，这个连接只剩 Pump 一侧的引用。虽然 Go 不会因此关闭它，
但让「谁拥有这个会话」在代码里明确消失是隐患。改成等 `conn.Context().Done()`。

## 5. 现在的诚实边界

补上 Noise 之后，relay 路径的保证是：

| 项 | 保证 |
|---|---|
| 内容 | ✅ 端到端加密，relay 无法解密 |
| 文件名 | ✅ 从不上线（只在 Noise 密文里） |
| 帧类型 | ✅ 也加密了（整个 Frame 都在明文层内） |
| 通信量 | ❌ relay 知道每帧的字节数（长度前缀在密文外） |
| 谁在通信 | ❌ relay 知道两个 `session_hint` 同时出现 |
| 时间 | ❌ relay 知道何时开始、持续多久 |
| 真实 device id | ✅ 只收到 `BLAKE3("ferry-relay-target-v1" \|\| id)` |

长度前缀必须留在密文外，否则接收方不知道读多少字节；这是流式加密的固有取舍，
不是实现疏忽。它泄露的是**大小**，不是内容。

## 6. 还没做

- **Docker 部署到 NAS**（phase-11 §5 第 3 项）
- **`ferry path` 显示 relay 路径**：现在 `path.go` 只有 LAN 一个 attempt，
  即使配了 relay 也不会显示。需要把 relay 作为一个 Attempt 加进去。
- **跨 NAT 打洞**（phase-12 §5）
- **真手机测浏览器**
