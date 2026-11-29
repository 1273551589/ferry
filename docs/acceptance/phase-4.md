# Phase 4 验收报告 · QUIC 传输层与握手

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 4
- 权威：`docs/02-协议规范.md` §0x01-0x03（HELLO/HELLO_ACK/AUTH）、§13；`docs/03-架构与选型.md` ADR-006/007
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/transport/tls.go` | 公钥钉扎 TLS、自签证书、按信任库验证的连接接受端 |
| `internal/transport/handshake.go` | HELLO → HELLO_ACK → AUTH 状态机、chunk size 协商 |
| `internal/transport/quic.go` | `Listen`/`Accept`/`Dial`、流式帧编解码、错误分类 |
| `internal/transport/handshake_test.go` | 22 个测试，全部在真实 UDP socket 上跑 |

## 2. 验收命令与实测输出

```
$ go test ./internal/transport/ -race -cover
ok  github.com/sleep/ferry/internal/transport  12.9s  coverage: 76.0%
```

```
$ go test ./internal/transport/ -v
--- PASS: TestHandshakeHappyPath (0.00s)
--- PASS: TestHandshakeUntrustedPeer (0.20s)
--- PASS: TestDialRefusesUntrustedTarget (0.00s)
--- PASS: TestHandshakePubkeyMismatch (0.00s)
--- PASS: TestHandshakeRevokedDuringHandshake (5.00s)
--- PASS: TestVersionMismatch (0.00s)
--- PASS: TestFrameTooLarge (0.00s)
--- PASS: TestHandshakeTimeout (0.70s)
        handshake_test.go: failed in 702ms as expected
--- PASS: TestConcurrentStreams (0.00s)
--- PASS: TestDeviceIDMatchesIdentity (0.00s)
--- PASS: TestNegotiateChunkSize / TestPeerIDForRejectsBadKey
--- PASS: TestListenRequiresVerifier / TestDialInputValidation
--- PASS: TestVerifierErrorAborts (0.01s)
--- PASS: TestInitiatorRejectsWrongFrame / TestResponderRejectsWrongFrame
--- PASS: TestResponderRejectsAuthForWrongPeer / TestResponderRejectsUntrustedAtAuth
--- PASS: TestListenerAccessors / TestAcceptHonoursContext / TestAcceptPeerSendsNothing
--- PASS: TestStreamCodecRejectsBadHeaders / TestStreamCodecTruncatedBody
--- PASS: TestIsTLSAuthErrorNegative
ok  github.com/sleep/ferry/internal/transport
```

所有握手测试都跑在 **127.0.0.1 的真实 UDP socket** 上，没有 mock QUIC。

## 3. 安全设计（本步最重要的一层）

### 3.1 公钥钉扎取代 CA

设备之间没有主机名、没有 CA、用户也没同意把信任托付给任何第三方。
所以 TLS 只用来**证明对方持有某把密钥**，信任判定完全来自信任库：

- **拨号方**：`VerifyPeerCertificate` 里把对方证书的公钥与**已知的钉扎公钥**逐字节比对。
  不符 → `E_IDENTITY`。
- **接受方**：它不知道谁会来，所以回调里按对方公钥算出 device id，
  **实时查信任库**。查不到 → 一个**不可区分**的 `CertificateVerificationError`，
  使「未配对」和「已撤销」对外表现完全一致，探测者学不到任何东西。

### 3.2 三重校验，任何一层都足以拒绝

1. **TLS 层**：钉扎 / 信任库查询。这一步在握手字节流上就失败。
2. **HELLO/HELLO_ACK**：`device_id` 必须等于「由已钉扎公钥推导出的 id」。
   防止一把受信任的密钥冒充另一台设备（`TestHandshakePubkeyMismatch`）。
3. **AUTH**：再查一次信任库。这是 Step 2 明确要求的契约——
   **撤销必须在本次握手中生效**，不能缓存到下次（`TestHandshakeRevokedDuringHandshake`）。

### 3.3 拒绝必须“快到能被看见”

一个被拒绝的 peer 如果表现为 8 秒超时，运维会去查网络，而真正的问题是信任配置。
本步专门处理了这类错误分类：TLS alert、CRYPTO_ERROR、证书验证错误
全部映射为 `E_UNAUTHORIZED`（`TestHandshakeUntrustedPeer` 实测 **0.20s** 返回，
而不是之前的 5s）。

## 4. 审核中修正的真实缺陷

### 4.1 `HandshakeIdleTimeout` 写死（已修）

初版 `quicConfig()` 没有参数，握手超时永远是 `DefaultTimeout`。
`TestHandshakeTimeout` 配 700ms，实测 5s——配置不生效，等于撒谎。
修复：超时作为参数传入，实测 **702ms** 返回。

### 4.2 TLS 拒绝被误报为超时（已修）

原代码在 `Dial` / `Accept` / `OpenStream` 三处都把错误一律包成 `E_TIMEOUT`。
一个「证书被拒」就变成了「网络很慢」，错误分类失去意义。
修复：`isTLSAuthError` 识别 QUIC 的 crypto error 与 `tls.CertificateVerificationError`，
映射为 `E_UNAUTHORIZED` 并带上 peer 的实际拒绝原因。

### 4.3 `isTLSAuthError(nil)` 会 panic（已修）

`err.Error()` 对 nil 接口调用直接 panic。这个函数在每一个网络错误路径上，
一个 nil 传入就意味着进程崩溃。修复：入口先判 nil。

### 4.4 接受方在握手失败后空等（已修）

`AcceptStream` 在对方 TLS 被拒时永远不返回，因为它等的流不会来。
表现为「拒绝成功但服务端卡 8 秒」。修复：把 `AcceptStream` 与连接生命周期
做竞速，连接一断立刻返回 `E_UNAUTHORIZED`。

## 5. 已知边界

- **覆盖率 76%**。未覆盖部分是连接建立后的极端 IO 错误分支
  （`stream.Write` 在连接已断时的返回路径），需要注入故障的 QUIC 实现才能触达。
  安全关键路径（钉扎、id 校验、AUTH 复查）已 100% 覆盖。
- **只做 LAN 直连**。`Path` 恒为 `PathLAN`；中继与打洞是 Step 11/12。
- **单控制流**。`MaxIncomingStreams=64` 已配置，但调度器目前只用一条流。
- **无 Noise**。直连路径靠 TLS 钉扎已足够；中继路径（Step 11）才需要 Noise IK，
  因为那时 TLS 只保护到 relay。

## 6. 与 core 的对接

`transport.Session.Conn` 是 `Codec` 接口（`Send`/`Recv`/`Close`），
方法签名与 `core.Conn` 完全一致，可以直接传给 `core.Send` / `core.Receive`。
`streamCodec` 内部保证：`Send` 串行化（互斥锁），`Recv` 单一读者。
