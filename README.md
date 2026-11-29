# Ferry · 渡口

> 在你的所有设备之间传文件，像复制粘贴一样简单。
> 局域网直连，出门自动走 NAS 中继，零配置、端到端加密。

Ferry 是一个跨设备快传系统：Mac ⇄ NAS ⇄ Windows ⇄ Android ⇄ 任意浏览器。
不是同步盘，只做一件事——**把一批文件，可靠地、可续地、加密地送到另一台机器上**。

## 现在能用了

单文件传输已经完整可用，实测数据：

```bash
# 一端
$ ferry recv --listen 127.0.0.1:4434 --into ~/Downloads

# 另一端
$ ferry send ./video.mkv --to 192.168.3.100:4434 --peer-key <对方公钥>
16777216 / 16777216 bytes (100%)
sent 16777216 bytes in 180ms (88.6 MiB/s)
```

| 场景 | 实测 |
|---|---|
| 16 MiB 单文件（本机 QUIC 回环） | 180 ms · **88.6 MiB/s** |
| 64 MiB 单文件 | 562 ms · **113.8 MiB/s** |
| 中断后续传（64 MiB 传了 15 MiB 被杀） | 从 23% 继续，SHA-256 一致 |
| 嵌套目录 `/a/b/c/` | 自动创建，`.ferry-part` 无残留 |
| 路径穿越 `../../../tmp/x` | 拒绝，零字节落盘 |

## 快速开始

```bash
# 1. 各自看一眼身份
$ ferry whoami
device id:   02bf8f92d6e73a09
public key:  b52a9018...

# 2. 互相登记（两端都执行一次，id 与 pk 必须来自对方上一步的输出）
$ ferry trust 0f2e909da49edffd c89cd679... --as nas

# 3. 传
$ ferry recv --into ~/Downloads
$ ferry send ./file.bin --to <对方IP>:4434 --peer-key <对方公钥>
```

`ferry trust` 会校验 `device id == BLAKE3(public key)[:8]`，填错直接报错。
配对是**手动**的——两个人在屏幕前核对公钥，比任何自动发现都可靠。

## 已完成 / 未完成

**完成**（Step 0-6，226 个测试，`go test ./... -race` 全绿）

| 模块 | 内容 |
|---|---|
| `internal/proto` | 20 种帧编解码 · fuzz 776 万次无 crash · 99.8% 覆盖 |
| `internal/identity` | Ed25519 身份、6 位配对码、信任库接口 |
| `internal/fs` | 路径穿越防御（20 例全对）、`os.Root` 钉住的原子落盘、稀疏文件 |
| `internal/store` | SQLite 四表 · 单行位图 · 事务化合并（修掉并发丢位） |
| `internal/transport` | QUIC + **证书钉扎**（不用 CA）+ 握手状态机 · 真实 UDP |
| `internal/core` | 调度器、流控、取消、真实字节校验 |
| 续传 | `RESUME_STATE` 交换、断链保留 part、取消丢弃 part |

**未完成**

- 目录与多文件（Step 7）
- 设备发现 mDNS（Step 8）
- Web 浏览器接收端（Step 10）
- 中继 + Noise（Step 11）
- NAT 打洞（Step 12）
- 移动端与托盘（Step 13）
- CLI 的 `--json` 已有，但进度条之外的可观测性还很少

## 文档索引

| 文档 | 内容 |
|---|---|
| [01 需求规格](docs/01-需求规格.md) | 6 个核心场景、FR/NFR 编号表、验收标准、非目标 |
| [02 协议规范](docs/02-协议规范.md) | FSP v1：帧格式、20 种帧、状态机、续传、中继、错误码 |
| [03 架构与选型](docs/03-架构与选型.md) | 组件划分、**10 条 ADR**、部署拓扑、性能预算 |
| [04 安全模型](docs/04-安全模型.md) | 威胁模型、配对、攻击面、中继零知识的诚实边界 |
| [05 测试与验收](docs/05-测试与验收.md) | 6 层测试、需求→测试映射、路径穿越 20 例 |
| [施工计划](plans/ferry-construction-plan.md) | Step 0-14，每步自包含 |

验收报告：`docs/acceptance/` — 每个模块一份，含真实命令输出，
以及**审核中发现的真实缺陷**（不是「实现完成」四个字）。

## 一句话技术栈

Go 1.27 · QUIC(quic-go) · BLAKE3 · Ed25519 · pure-Go SQLite(modernc) ·
`os.Root` + `Renameat` 落盘 · 单静态二进制

## 三个关键设计决定

1. **无账号，设备即身份** —— Ed25519 密钥 + 6 位码配对，没有注册登录。
   TLS 不用 CA，只钉扎对方公钥：信任来自你亲手登记的那一把。
2. **中继只转发密文** —— 跨网走自己 NAS 上的 relay，它看不到文件名和内容。
3. **一切可中断** —— 每块 BLAKE3 校验 + 位图 ACK，断网/`kill -9` 后接着传。
   这是为 NAS 那块会偶发卡死 5.5 秒的 r8125 网卡准备的。

## 两条诚实的技术边界

**哈希不能验证前缀。** manifest 只有整文件哈希，所以续传**不可能**证明
盘上已有字节是对的。Ferry 的做法是承认这一点：续传只省带宽，
`FILE_END` 的整文件哈希才是唯一的发布条件。篡改过的 part 会被挡住，
而不是被「大概是同一份文件」放行。详见 ADR-010。

**路径安全在接收方。** 编解码层只拒绝结构非法（空、控制字符），
`..` 和绝对路径由接收方的 `SafeJoin` 用自己的根目录判定。
让发送方替接收方做决定，只会得到一个看不懂的 `E_FRAME`。详见 ADR-009。
