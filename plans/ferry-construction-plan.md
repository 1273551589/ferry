# Ferry 施工计划

> 目标：从空仓库到 v1 可发布。**Step 0-14 共 15 步，每步可冷启动执行。**
> 每个步骤都自包含：一个新会话的 AI 只读本文件对应步骤 + 引用的 docs，就能开工。

---

## 0. 执行总则（每个步骤都要遵守）

### 0.1 硬约束

1. **禁止空洞实现**。没有空函数体、没有 `// TODO`、没有未注册的路由、没有返回假数据的 stub。做不到就明确返回错误，不能装成功。
2. **每步必须有测试**。单测覆盖率达标（见 05 文档 §1），且 `go test ./...` 全绿才能算完成。
3. **每步必须有可运行的验收命令**。写进 `docs/acceptance/phase-N.md`，别人能复制执行。
4. **协议与文档冲突时**，先改文档并升版本，再改代码。不许"代码是对的，文档过时了"。
5. **提交粒度**：一个步骤可以多个 commit，但最后统一 squash 或保留有意义的序列。commit message 格式 `<type>(<scope>): <subject>`。
6. **不引入新依赖不加说明**。任何新依赖要在 `docs/03-架构与选型.md` 补一行 ADR。

### 0.2 每步产出的固定结构

```
docs/acceptance/phase-N.md   ← 验收报告（实现者填）
internal/<pkg>/              ← 代码
internal/<pkg>/*_test.go     ← 测试
```

### 0.3 模型档位

| 标记 | 含义 |
|---|---|
| 🧠 **strongest** | 协议设计、并发正确性、安全边界。用最强模型。 |
| ⚙️ **default** | 常规实现。 |

---

## 1. 依赖图

```
Step 0  骨架/CI/配置/日志
   │
   ├──────────────────────────┬───────────────────┐
   ▼                          ▼                   ▼
Step 1  proto 编解码       Step 2 identity      Step 3 store
   │                       + safepath(fs)      (sqlite)
   │                          │                   │
   └────────────┬─────────────┴───────────────────┘
                ▼
        Step 4  QUIC 传输 + 握手
                │
                ▼
        Step 5  core 调度器 + 单文件传输（localhost 通）
                │
                ├─────────────────┬──────────────────┐
                ▼                 ▼                  ▼
        Step 6  续传/崩溃恢复  Step 7 目录/多文件   Step 8 发现
                │                 │                  │
                └────────┬────────┴──────────────────┘
                         ▼
                 Step 9  CLI 打磨（JSON/退出码/进度）
                         │
                         ├──────────────────┐
                         ▼                  ▼
                 Step 10 Web 接收      Step 11 relay + Noise
                         │                  │
                         └────────┬─────────┘
                                  ▼
                          Step 12 NAT/路径选择
                                  │
                                  ▼
                          Step 13 移动端 + 托盘
                                  │
                                  ▼
                          Step 14 加固与发布
```

**可并行的批次**：
- 批 A：Step 1 / 2 / 3（三个互不依赖的包）
- 批 B：Step 6 / 7 / 8（都依赖 Step 5，彼此不冲突文件）
- 批 C：Step 10 / 11（一个走 HTTP，一个走 relay）

---

## ⚙️ Step 0 · 仓库骨架与地基

**依赖**：无
**模型**：⚙️ default
**产出**：能编译、能跑、有 CI 的地基，但每个组件都真实可用（不是 stub）

### 上下文简报

项目是 Ferry，跨设备文件快传工具。技术栈 Go 1.21+，详见 `docs/01-需求规格.md` §4 与 `docs/03-架构与选型.md`。
本步只搭地基：目录结构、配置加载、日志、错误体系、CI。**不要写任何传输逻辑。**

### 任务

1. `go mod init github.com/<owner>/ferry`，Go 版本 1.21（`go 1.21`）。
2. 建 `docs/03-架构与选型.md` §2 里的目录骨架（空目录用 `.gitkeep`）。
3. `internal/config`：TOML 加载 + 环境变量覆盖 + 命令行覆盖，三级优先级。字段见 03 §7。
   - 用 `github.com/BurntSushi/toml`
   - 每个字段有默认值；`config.Load()` 返回已验证的结构体
4. `internal/errs`：错误类型 `Error{Code uint16, Msg string, Retryable bool, Wrap error}`，实现 `error`/`Unwrap`。预定义 02 §10 全部错误码常量。
5. `internal/logx`：基于 `log/slog` 的封装。`text` 与 `json` 两种 handler。**Redact** 中间件：任何 key 匹配 `token|key|secret|password` 的值替换为 `***`。
6. `cmd/ferry`：只有 `version` 和 `config` 两个子命令。
   - `ferry version --json` 输出 `{version, commit, buildTime, goVersion, os, arch}`
   - `ferry config path|show|validate`
7. `Makefile` 或 `Taskfile`：`build` `test` `lint` `bench` `release`。
8. `.github/workflows/ci.yml`：`go build` + `go test -race ./...` + `golangci-lint` + `govulncheck`。
9. `docs/acceptance/phase-0.md`：验收报告模板先写出来，手填。

### 验收

```bash
go build ./...                      # 成功
go test -race ./...                 # 全绿
go vet ./...                        # 无输出
golangci-lint run                   # 无输出
govulncheck ./...                   # 无高危
./ferry version --json | jq .       # 合法 JSON
./ferry config validate             # exit 0
FERRY_LOG_LEVEL=debug ./ferry config show   # 环境变量生效
```

### 退出标准

- [ ] 全部验收命令通过
- [ ] `ferry` 二进制 < 8MB（还没引依赖）
- [ ] CI 配置文件语法正确（本地 `act` 或推一次验证）
- [ ] `docs/acceptance/phase-0.md` 填完并签字

### 回滚

删掉仓库，无副作用。

---

## 🧠 Step 1 · 协议编解码（proto 包）

**依赖**：Step 0
**模型**：🧠 strongest（协议是地基，编解码错一个字节，后面全废）
**产出**：`internal/proto` 完整实现 + 黄金测试向量

### 上下文简报

`docs/02-协议规范.md` 是唯一权威。本步只实现**字节编解码**，不涉及网络、不涉及状态机。
核心是：帧头 `type(1) + length(4, BE)` + payload；payload 内各结构按 §4 编解码。
字符串用 `u16 长度前缀 + UTF-8`，整数大端序。所有解码路径必须有边界检查。

**关键要求**：解码**不允许 panic**，任何畸形输入返回 `errs.E_FRAME`。这是安全边界。

### 任务

1. 实现 `proto.Writer` / `proto.Reader`：带边界检查的字节读写器。
   - `ReadString(max uint16)`、`ReadBytes(max uint32)`、`ReadUvarint` 等
   - 所有读取前检查剩余长度，不足立即返回错误
2. 实现 §4 全部帧结构体（HELLO, HELLO_ACK, AUTH, PAIR_*, OFFER, ACCEPT, REJECT, FILE_BEGIN, FILE_END, CHUNK, ACK, CANCEL, DONE, RESUME_STATE, PING, PONG, ERROR, STATS）。
3. `Frame` 类型：`MarshalBinary()` / `UnmarshalBinary()`，payload 上限 8 MiB 硬检查。
4. `OFFER` 分片编解码（§4 0x10 的紧凑编码，> 1MiB 切分）。
5. `ACK` 位图编解码（`base` + `word_count` + `[]uint64`）。
6. 常量表：帧类型、features 位、错误码、PathKind。
7. **黄金向量**：`test/vectors/*.bin` + `*.json`。20 种帧各一份。用 `-update` flag 生成，生成后人工 review。
8. **Fuzz 测试**：`FuzzFrameUnmarshal`，跑 1 小时无 panic（CI 夜间跑 10 分钟）。
9. 单测覆盖率 ≥ 95%。

### 验收

```bash
go test ./internal/proto/ -race -cover          # ≥ 95%
go test ./internal/proto/ -run TestGolden       # 黄金向量全过
go test ./internal/proto/ -fuzz FuzzFrameUnmarshal -fuzztime 60s   # 无 crash
```

额外验证（手工）：
```bash
# 构造一个 length=0xFFFFFFFF 的帧，断言返回 E_FRAME 而不是 OOM
go test ./internal/proto/ -run TestLengthBomb
```

### 退出标准

- [ ] 覆盖率 ≥ 95%
- [ ] 20 种帧黄金向量齐备，人工 review 过 diff
- [ ] fuzz 60s 无 panic
- [ ] 构造的 20 个畸形输入全部返回错误而非 panic（写成 `TestMalformed`）

### 回滚

无。协议层被后续依赖，改它成本高——所以这一步要**做对**，宁可慢。

---

## 🧠 Step 2 · 身份、信任库与安全路径

**依赖**：Step 0
**模型**：🧠 strongest（安全边界，错了就是漏洞）
**产出**：`internal/identity` + `internal/fs`

### 上下文简报

两件事：设备身份/配对密钥，和"绝不写出目标目录"的路径安全。
`docs/04-安全模型.md` §2 §3 §4.1 是权威。**§4.1 的 20 个恶意路径是硬性验收**。

### 任务

**A. identity**

1. Ed25519 密钥生成/加载/保存，`~/.local/share/ferry/identity.key`，0600，33 字节（`[ver][seed]`）。
2. `DeviceID()` = `hex(BLAKE3(pk)[0:8])`，`Fingerprint()` = `hex(BLAKE3(pk))`。
3. 配对码推导 `PairCode(pkA, pkB, nonceA, nonceB) string`（6 位数字），按 02 §4 0x04 的公式。
4. 信任库：`TrustedDevice{DeviceID, PK, Name, PairedAt, LastSeen, AutoAccept, RecvDir}`，存 SQLite（用 Step 3 的 store；本步先写接口 + 内存实现，Step 3 接 DB）。
5. `Trust/Revoke/IsTrusted` 操作，Revoke 立即生效（检查在每次 AUTH 时做，不缓存）。

**B. fs（安全路径）**

6. `SafeJoin(base, rel string) (string, error)`：按 04 §4.1 的 9 条规则实现。
7. Windows 保留名表、ADS 检测、NUL/控制字符检测、反斜杠归一。
8. `AtomicWriter`：写 `<path>.ferry-part` → `fsync` → `Rename`。Rename 用目录 fd 相对操作（`unix.Renameat`，macOS/Linux；Windows 退化为路径校验 + `MoveFileEx`）。
9. `StatFS` 空间预检。
10. 稀疏文件支持：`SEEK_DATA`/`SEEK_HOLE` 探测（Linux/macOS），Windows 退化（记 ADR）。
11. `.ferry-part` 遗留清理（启动时扫描，> 24h 删除）。

### 验收

```bash
go test ./internal/identity/ ./internal/fs/ -race -cover    # 均 ≥ 95%

# 硬性安全验收（必须有，缺一不可）
go test ./internal/fs/ -run TestSafeJoin -v
# 必须看到：20 个用例，18 个 REJECT，2 个 ACCEPT，全对

go test ./internal/fs/ -run TestSymlinkEscape       # 软链逃逸被拒
go test ./internal/fs/ -run TestAtomicLanding       # 无半成品正式文件名
go test ./internal/fs/ -run TestSparseFile
```

手工验证：
```bash
# 用真实文件系统验证 renameat 方案
mkdir -p /tmp/ft/base && ln -s /etc /tmp/ft/base/link
# manifest 里写 link/passwd，断言被拒
```

### 退出标准

- [ ] `internal/fs` 覆盖率 ≥ 95%，`SafeJoin` 100%
- [ ] 20 例恶意路径全对
- [ ] 软链逃逸、TOCTOU 模拟均被拒
- [ ] 私钥文件权限确为 0600（`TestKeyPerm`）
- [ ] 日志中不出现私钥（grep 测试）

### 回滚

无（后续强依赖）。

---

## ⚙️ Step 3 · 状态存储（store 包）

**依赖**：Step 0
**模型**：⚙️ default
**产出**：`internal/store`，SQLite 实现

### 上下文简报

`docs/02-协议规范.md` §9.1 定义了 4 张表。用 `modernc.org/sqlite`（pure Go，无 CGO）。
本步是纯 CRUD + 事务，无业务逻辑。要求：并发安全（`-race` 通过）、可测试（用临时文件 DB）。

### 任务

1. Schema 建表 + 迁移版本表（`schema_version`）。
2. `SessionRepo`：`Create/Get/Update/List/Delete`，状态机字段 `active|suspended|done|cancelled`。
3. `FileRepo`：按 session 列出、批量 upsert、状态更新。
4. `ChunkRepo`：位图读/写/合并（`OR` 语义，重复 ACK 幂等）。
5. `TrustRepo`：Step 2 定义的信任库落地到这里。
6. 事务封装：`store.WithTx(func(tx) error) error`。
7. 并发：`sql.DB` 设 `SetMaxOpenConns(1)`（SQLite 写串行）+ WAL 模式。
8. 迁移：`store/migrations/001_init.sql`，走 `go:embed`。
9. 基准：`BenchmarkChunkBitmapUpdate`（高频路径，目标是 1 MiB 块下不成为瓶颈）。

### 验收

```bash
go test ./internal/store/ -race -cover           # ≥ 85%
go test ./internal/store/ -bench . -benchmem     # 位图更新 < 10μs
go test ./internal/store/ -run TestMigration     # 空库→建表→重启→数据还在
```

手工：
```bash
# 用 sqlite3 CLI 打开 state.db，确认表结构与 docs 一致
sqlite3 /tmp/ferry-test/state.db ".schema"
```

### 退出标准

- [ ] `-race` 通过
- [ ] 位图 32 块合并 < 10μs
- [ ] 迁移幂等（跑两次不出错）
- [ ] 表结构与 02 §9.1 逐字段一致

### 回滚

无（后续依赖）。

---

## 🧠 Step 4 · QUIC 传输层与握手

**依赖**：Step 1（proto）、Step 2（identity）
**模型**：🧠 strongest（QUIC 流管理 + TLS 公钥固定，容易埋坑）
**产出**：`internal/transport`，两进程能握手并互换一帧

### 上下文简报

用 `github.com/quic-go/quic-go`。直连路径：`ferry listen` 监听 4434/udp，`ferry send` 连接。
TLS 用 `tls.Config{Certificates: 自签, ClientAuth: RequireAnyClientCert, VerifyPeerCertificate: 校验公钥固定}`。
**不做中继**（Step 11 才做），本步只做直连。

接口先在本包内定义，Step 5 再抽到 core —— 抽的时候用接口，不要让 transport 反向依赖 core。

### 任务

1. 自签证书：从 Ed25519 身份密钥派生 X.509 证书（自签、CN=device_id、有效期 10 年）。
   - 不用 CA，靠 `VerifyPeerCertificate` 校验对端证书公钥 == HELLO 里声称的公钥。
2. `quic.Listener`：监听、Accept、每个连接起一个 goroutine 处理控制流。
3. `quic.Dial`：连接 + TLS 握手 + 超时控制（5s 连接，10s 握手）。
4. 控制帧读写：`SendControl/RecvControl`，用 `bufio` 包一层减少 syscall。
5. 数据流：`OpenDataStream`（单向）、`AcceptDataStream`。每条流读写 CHUNK 帧。
6. 连接配置：
   - `InitialStreamReceiveWindow: 8 MiB`
   - `MaxStreamReceiveWindow: 16 MiB`
   - `InitialConnectionReceiveWindow: 64 MiB`
   - `MaxIdleTimeout: 30s`，`KeepAlivePeriod: 10s`
   - 显式设置 `SO_RCVBUF/SO_SNDBUF` 为 4MB（对高吞吐必需，用 `quic-go` 的 `SyscallConn`）
7. 握手流程：HELLO / HELLO_ACK / AUTH，双方校验 `device_id` 与证书公钥一致。
8. 心跳：PING/PONG，30s 无 PONG 判定死亡。
9. 优雅关闭：`CloseWithError` 带错误码。
10. `Path()` 返回 `lan_direct`（本步只有这一种）。

### 验收

```bash
go test ./internal/transport/ -race -cover

# 端到端：两个真实进程
./ferry listen --log-level debug &
./ferry debug-handshake --to 127.0.0.1:4434    # 临时调试命令，Step 9 集成进 CLI 后删除
# 期望：输出 "peer=xxx path=lan_direct rtt=0.4ms"
```

压力：
```bash
go test ./internal/transport/ -run TestConcurrentStreams -count 20
# 开 32 条流同时发数据，无死锁、无泄漏
```

### 退出标准

- [ ] 两进程握手成功，日志显示 `peer=<id>` 与证书指纹匹配
- [ ] 32 并发流无死锁（`-race` + 超时检测）
- [ ] 公钥不匹配时拒绝（`TestBadCertificate`）
- [ ] 30s 心跳超时正确触发（用 `TestKeepalive`，可缩短到 2s）
- [ ] goroutine 数在连接关闭后回到基线（`TestNoGoroutineLeak`）

### 回滚

无。

---

## 🧠 Step 5 · 核心调度器与单文件传输

**依赖**：Step 4
**模型**：🧠 strongest（并发正确性 + 内存预算）
**产出**：`internal/core` 完整实现；localhost 上传完一个 1GB 文件

### 上下文简报

这是整个项目最核心的一步。`docs/02-协议规范.md` §5（状态机）、§6（流控）、§9（持久化）全部要落地。
`docs/03-架构与选型.md` §5 给了接口和调度器骨架。
**硬性约束**：常驻内存 ≤ 120MB，在途块 ≤ 32，所以不可能把整个文件读进内存。

### 任务

1. `core.Transport` 接口定义（从 Step 4 抽出，放在 core 包，transport 实现）。
2. `Session` 状态机：发送方 §5.1、接收方 §5.2，用显式枚举 + 转换表（非法转换返回 `E_PROTO`）。
3. `Chunker`：流式读文件 → `io.Reader` 切 1 MiB → 算 BLAKE3 → 产出 `Chunk`。
   - 用 `sync.Pool` 复用 1MiB buffer（避免 GC 压力）
   - 池大小 = `maxInflight` = 32
4. `Verifier`：块 hash 校验、整文件 hash 校验。BLAKE3 用 `lukechampine/blake3`（多线程）。
5. `Scheduler`：
   - 取块：优先同文件连续块
   - 在途管理：`semaphore` 限制 32
   - ACK 处理：更新位图，释放名额
   - 数据流池：复用 QUIC 流，不每块开新流
6. 接收方 `Receiver`：
   - 预检空间
   - `SafeJoin` 校验路径
   - `AtomicWriter` 写 `.ferry-part`
   - 每 32 块或 100ms ACK
   - `FILE_END` 后整文件校验 → fsync → rename
7. OFFER/ACCEPT 单文件路径（多文件 Step 7）。
8. `DONE` 前的最终确认：所有文件 rename 完成才发。
9. 失败清理：任何错误路径必须删掉 `.ferry-part`（除非是"可续"的中断）。
10. 内存预算测试：`TestMemoryBudget` 用 `runtime.ReadMemStats` 断言峰值。

### 验收

```bash
go test ./internal/core/ -race -cover    # ≥ 85%

# 真实传输 1GB
dd if=/dev/urandom of=/tmp/test-1gb.bin bs=1m count=1024
./ferry listen --recv-dir /tmp/recv &
./ferry send /tmp/test-1gb.bin --to localhost
# 期望：成功，接收端 /tmp/recv 有同名文件，blake3sum 一致

# 内存
go test ./internal/core/ -run TestMemoryBudget -v
# 期望：峰值 < 120MB
```

对比：
```bash
# 顺序 vs 4 流
./ferry send /tmp/test-1gb.bin --to localhost --streams 1
./ferry send /tmp/test-1gb.bin --to localhost --streams 4
# 期望：后者 ≥ 1.5×
```

### 退出标准

- [ ] 1GB 文件 localhost 传输成功，hash 一致
- [ ] 峰值 RSS ≤ 120MB（`TestMemoryBudget`）
- [ ] 4 流 ≥ 1.5× 单流
- [ ] 所有错误路径都清理了 `.ferry-part`（`TestCleanupOnError`）
- [ ] 状态机非法转换被拒（`TestInvalidTransition`，覆盖所有边）
- [ ] `-race` 零警告，`-count 5` 稳定

### 回滚

无（后续全依赖）。

---

## ⚙️ Step 6 · 断点续传与崩溃恢复

**依赖**：Step 5
**模型**：⚙️ default
**产出**：kill -9 后能续传，50 次随机 kill 无数据损坏

### 上下文简报

`docs/02-协议规范.md` §5.3（重连）、§9（持久化）、§9.3（fsync 取舍）是权威。
跳过的原则：**只重传未 ACK 的块**，哪怕重传几个已落盘的（因为不 fsync）也不能少传。

### 任务

1. 会话持久化：每收到 ACK 就更新 `chunks` 表位图（批量，不每条一事务）。
2. 启动时恢复：`store` 里 `state='active'|'suspended'` 的会话 → 尝试续传。
3. `RESUME_STATE` 帧的构造与解析（02 §4 0x19）。
4. 重连逻辑：指数退避 1/2/4/8/16/30s，30s 后换路径（本步只有直连，所以是重试同路径）；总 10 分钟。
5. `ferry resume` 命令：列出可续会话，用户选择续传。
6. 接收方重启恢复：`.ferry-part` 已存在 → 用 `stat` 得到大小 → 但**不能信文件大小**（可能有洞），要从 DB 的位图恢复。
   - 关键：如果 DB 位图说 100 块完成，但文件只有 50 MiB，说明后 50 块没 fsync → 位图要截断到 `size/chunk_size`。
7. 幂等：重复 ACK 不重复写盘。

### 验收

```bash
go test ./internal/core/ -run TestResume -race

# 混沌：随机 kill 50 次
./test/chaos/kill50.sh
# 期望：每次 resume 后 hash 一致，累计重传字节 < 每次文件大小的 10%
```

手工：
```bash
# 传输中 Ctrl-C，然后 resume
./ferry send /tmp/test-1gb.bin --to localhost
# Ctrl-C at ~50%
./ferry resume
# 期望：进度从 ~50% 继续，不从头
```

### 退出标准

- [ ] 50 次 kill 后 resume 全部 hash 正确
- [ ] 重传量 < 10%（证明位图真的有效）
- [ ] 接收方重启后能续
- [ ] DB 位图与实际文件大小不一致时能正确处理（`TestBitmapTruncate`）

### 回滚

无。

---

## ⚙️ Step 7 · 目录、多文件与冲突策略

**依赖**：Step 5
**模型**：⚙️ default
**产出**：3000 文件目录树完整传完；四种冲突策略；稀疏/软链处理

### 上下文简报

`docs/01-需求规格.md` FR-XFER-01/08/09/10/11 是权威。
关键点：manifest 可能很大（3000 文件 ≈ 200KB），要分片（02 §4 0x10）。
小文件要优化：100 个 10KB 文件不应开 100 条流（02 §6.3）。

### 任务

1. 目录遍历：`filepath.WalkDir`，收集 `[]FileItem`，计算总大小。
2. 软链策略：默认跟随，`--no-follow` 跳过并告警。**检测循环**（用 dev+inode 集合）。
3. 空目录：作为 0 字节的 item，`mode` 带 `os.ModeDir` 位。
4. manifest 分片：> 1 MiB 切分，`session_id` 相同，`total_files` 只在首片。
5. 小文件优化：≤ chunk_size 的文件合并到同一条数据流顺序发（§6.3）。
6. 冲突策略：`rename`（`name (1).ext`）/ `overwrite` / `skip` / `fail`。
   - rename 的序号要在接收方算（发送方不知道目标目录状态）
7. Unix 权限位恢复（`chmod`），Windows 忽略但记录。
8. Unicode：macOS 的 NFD vs Linux 的 NFC。接收方落地时保持原样，但查重名时归一化比较。
9. 稀疏文件：发送方探测洞，`CHUNK` 里标记全零块（用一个 bit），接收方用 `Seek` 跳过 → 保持稀疏。
   - 简化方案（v1 可选）：全零块直接 truncate 到该位置，效果等价且更简单。

### 验收

```bash
go test ./internal/core/ -run TestSendTree -race

# 3000 文件
./test/fixtures/gen_tree.sh /tmp/tree 3000
./ferry send /tmp/tree --to localhost
# 期望：完成，diff -r 无差异，文件数/大小/mtime 一致

# 冲突四策略
./ferry send /tmp/a.txt --to localhost --conflict rename    # → a (1).txt
./ferry send /tmp/a.txt --to localhost --conflict overwrite # 覆盖
./ferry send /tmp/a.txt --to localhost --conflict skip      # 跳过
./ferry send /tmp/a.txt --to localhost --conflict fail      # 报错 exit 4

# 稀疏
truncate -s 1G /tmp/sparse.bin && dd if=/dev/zero of=/tmp/sparse.bin bs=1 seek=512M count=1 conv=notrunc
./ferry send /tmp/sparse.bin --to localhost
du -h /tmp/recv/sparse.bin   # 期望 < 10MB
```

### 退出标准

- [ ] 3000 文件 `diff -r` 无差异
- [ ] 四种冲突策略行为正确
- [ ] 软链循环不死循环（`TestSymlinkLoop`，2s 超时）
- [ ] 稀疏文件占用 < 10MB
- [ ] NFD/NFC 不产生重名
- [ ] manifest > 1MiB 时正确分片（`TestManifestSplit`）

### 回滚

无。

---

## ⚙️ Step 8 · 设备发现

**依赖**：Step 4
**模型**：⚙️ default
**产出**：`ferry devices` 2 秒内列出同网设备；mDNS 被封时广播兜底

### 上下文简报

`docs/02-协议规范.md` §7 是权威。两套机制都要实现。
mDNS 用 `github.com/hashicorp/mdns`（简单）或 `github.com/grandcat/zeroconf`（更活跃）。
UDP 广播是自定义的（§7.2）。

### 任务

1. mDNS 注册：`_ferry._udp.local`，TXT 记录按 §7.1。
2. mDNS 浏览：发现 → 解析 SRV/TXT/A → 得到 `DiscoveredDevice{ID, Name, Addr, Port, Features, FingerprintPrefix}`。
3. UDP 广播：监听 4436/udp，探测 `FERRY?1`，应答 `FERRY!1` + 载荷（§7.2 格式）。
   - 加 0-200ms 随机延迟防应答风暴
   - 启动时探测一次，之后每 30s
4. 合并去重：mDNS 与广播发现的同一设备按 `device_id` 合并，优先 mDNS 的地址。
5. 存活检测：30s 未刷新 → 标记离线；5s 后重新出现 → 恢复。
6. `ferry devices [--json]` 输出：`id, name, addr, port, platform, trusted, last_seen, features, path_hint`。
7. 信任状态从 Step 2 的信任库读。

### 验收

```bash
go test ./internal/discovery/ -race -cover

# 两进程互相发现
./ferry listen &
./ferry devices
# 期望：2s 内列出本机 listener（localhost 也能发现）

# 跨机器（真机）
# Mac 与 NAS 各跑 listener，Mac 上 ferry devices 应看到 NAS
```

兜底：
```bash
# 在 macOS 上用 pfctl 阻断 5353/udp，验证广播兜底
./ferry devices
# 期望：仍能发现，日志显示 "mdns unavailable, using broadcast"
```

### 退出标准

- [ ] 冷启动 2s 内发现（`TestDiscoveryLatency` 断言 < 2s）
- [ ] 阻断 mDNS 后广播兜底有效
- [ ] 离线 30s 后消失（`TestLiveness`）
- [ ] `--json` 输出字段完整

### 回滚

无。

---

## ⚙️ Step 9 · CLI 完整化

**依赖**：Step 5, 6, 7, 8
**模型**：⚙️ default
**产出**：11 个子命令全部可用，`--json` 全覆盖，退出码语义化，进度条好看

### 上下文简报

这是用户直接接触的部分。`docs/01-需求规格.md` §2.8 是权威。
用 `github.com/spf13/cobra`。进度用 ANSI 手写（不引 bubbletea）。

### 任务

1. 子命令：`send` `recv` `listen` `devices` `pair` `resume` `history` `path` `relay` `version` `config`。
2. 全局 flags：`--json` `--log-level` `--config` `--name`。
3. `send`：
   - 参数支持文件、目录、glob、`-`（stdin）
   - `--to <device>`（名字或 ID 前缀匹配）
   - `--conflict` `--streams` `--limit` `--no-follow`
4. `listen`：前台模式（带 TUI 进度）+ 后台模式（`--daemon`，写 PID 文件）。
5. 进度：TTY 下原地刷新 4Hz，显示当前文件、总进度、速度、ETA。非 TTY 每 1s 一行。
6. `--json`：所有命令输出机器可读，含 `send` 的流式进度（NDJSON）。
7. 退出码：按 FR-CLI-03 映射（0/1/2/3/4/5）。
8. shell 补全：cobra 内建，`ferry completion bash|zsh|fish`。
9. 交互确认：`recv` 弹确认时显示发送方、文件数、大小、目标路径。`--yes` 跳过。
10. 错误文案：每条错误包含"发生了什么 + 怎么办"。人工评审全部。

### 验收

```bash
go test ./cmd/... -race

# 全命令 JSON
for c in send recv listen devices pair resume history path relay version config; do
  ./ferry $c --help >/dev/null || echo "FAIL $c"
done

# 退出码
./ferry send /nonexistent --to x; echo $?      # 4 (校验失败)
./ferry send /tmp/a.txt --to x  # 用户取消 → 2

# 补全
./ferry completion zsh | zsh -n    # 语法正确

# JSON schema 校验
./ferry devices --json | jq -e 'has("devices")'
```

### 退出标准

- [ ] 11 命令 + `--help` 全可用，示例可复制执行
- [ ] `--json` 输出过 schema 校验
- [ ] 退出码按规范
- [ ] 进度条在 80 列终端不换行错乱
- [ ] 所有错误文案含"怎么办"（人工评审记录）

### 回滚

无。

---

## ⚙️ Step 10 · Web 接收（浏览器端）

**依赖**：Step 9（需要 `send` 命令集成 QR 流程）
**模型**：⚙️ default
**产出**：手机扫码在浏览器里收文件，断点续传可用

### 上下文简报

`docs/02-协议规范.md` §11 是权威。前端零框架（ADR-006），用 `embed` 打进二进制。
TLS 自签证书：从身份密钥派生，二维码里带指纹前 16 位供人工核对。

### 任务

1. `internal/web`：HTTPS 服务，端口 8443。
2. API 按 §11：`POST /session`、`PUT .../chunk/{idx}`、`GET .../status`、`GET .../file/{fid}`（Range）、`POST .../complete`。
3. token 生成（32 字节 base32）、10 分钟过期、用一次失效。
4. 自签证书 + 指纹提示页。
5. 前端（`web/` 目录，原生 JS）：
   - 三个状态：等待 / 上传进度 / 完成
   - 分块上传（`fetch` + `Blob.slice`），失败重试 3 次
   - 浏览器端 `GET status` 拿位图，跳过已完成块
   - 移动端适配（viewport、大按钮）
   - 无构建步骤，直接 `<script src>` + `<style>`
6. `ferry send --web`：启动 web 服务，打印 ASCII 二维码（用 `github.com/mdp/qrterminal`）+ PNG（用 `github.com/skip2/go-qrcode`）。
7. 安全：`SafeJoin` 复用、token 校验、请求体大小限制、CSP 头。

### 验收

```bash
go test ./internal/web/ -race -cover

# 起服务
./ferry send /tmp/test-100mb.bin --to web
# 期望：打印二维码 + URL + 证书指纹

# curl 模拟浏览器
SID=$(curl -sk -X POST https://localhost:8443/api/v1/session -d '{"token":"..."}' | jq -r .session_id)
curl -sk -X PUT https://localhost:8443/api/v1/session/$SID/file/1/chunk/0 --data-binary @chunk0
# ...
curl -sk -X POST https://localhost:8443/api/v1/session/$SID/complete
# 期望：verified=true

# 真手机
# 手机扫码，传 100MB，中途锁屏 30s，恢复后继续
```

### 退出标准

- [ ] Chrome/Safari 各跑通 100MB 接收
- [ ] 锁屏 30s 后继续，不重传已完成块
- [ ] 二维码手机可扫（iOS 相机 + 微信扫一扫）
- [ ] 前端产物体积 < 60KB（gzip 前）
- [ ] token 用过即失效（`TestTokenSingleUse`）
- [ ] CSP 头存在（`TestSecurityHeaders`）

### 回滚

无（但可 `--web=false` 关闭功能）。

---

## 🧠 Step 11 · 中继服务与 Noise 端到端

**依赖**：Step 9
**模型**：🧠 strongest（密码学 + 零知识边界）
**产出**：`ferry-relay` 容器跑在 NAS 上；两个 NAT 后设备通过它互通；relay 内存里搜不到明文

### 上下文简报

`docs/02-协议规范.md` §8 + `docs/04-安全模型.md` §5 是权威。
用 `github.com/flynn/noise`（Noise IK）。relay 是独立二进制 + Docker 镜像。
**硬性**：`mem_limit: 300m`，`GOMEMLIMIT: 200MiB`，`network_mode: host`（飞牛上验证过的唯一可靠方案）。

### 任务

**A. relay 服务端（`cmd/ferry-relay`）**

1. QUIC 监听 4435/udp，TLS（自签或 Let's Encrypt）。
2. `CONNECT_REQ`：校验 token（HMAC + 落盘计数 + 5 次/分钟/IP 限流），记录 `target_device_hash`，等待匹配。
3. 配对：两个连接的 `session_hint` 相同 → 桥接双向流转发（`io.Copy`，64KiB 缓冲）。
4. 配额：每 token 8 会话，每会话 50 Mbps（令牌桶）。
5. `/healthz`（HTTP 4437/tcp）、`/metrics`（Prometheus 文本，手写）。
6. 日志：**只记** `time, token_id, bytes, duration`。**不记** IP、device_id、文件名。
7. healthcheck 子命令 `ferry-relay healthcheck`（不依赖 curl）。
8. Dockerfile：`FROM scratch` + 二进制，< 15MB。

**B. Noise 客户端（`internal/transport/relayclient`）**

9. Noise IK 握手：static key = 配对时的公钥。
10. 握手后，把 FSP 帧流交给 Noise 加密通道。
11. 实现 `core.Transport` 接口（Path = `relay`）。
12. 失败处理：relay 不可达 → 明确错误，不静默降级到不安全路径。

**C. 集成**

13. `--relay <url> --token <t>` 配置。
14. `ferry path <device>` 显示当前路径（`lan_direct` / `relay`）+ RTT。

### 验收

```bash
go test ./relay/ ./internal/transport/relayclient/ -race -cover

# 本地跑 relay
./ferry-relay --port 4435 --token devtoken &
curl -s localhost:4437/healthz        # {"status":"ok"}
curl -s localhost:4437/metrics | head

# 两客户端走 relay
./ferry listen --relay localhost:4435 --token devtoken &
./ferry send /tmp/test-1gb.bin --to localhost --force-relay
# 期望：Path=relay，传输成功，hash 一致

# **零知识验证（硬性）**
./test/security/relay_zk.sh
# 内容：传输一个文件名为 SECRET_FILENAME_12345.dat 的文件，
# 同时对 relay 进程做 gcore / 读 /proc/<pid>/maps 的堆，
# grep 该文件名必须无结果
```

Docker：
```bash
cd deploy && docker compose up -d ferry-relay
docker stats --no-stream ferry-relay   # RSS < 300MB
```

NAS 实机：
```bash
# 在真实 NAS 上（注意 proxycommand 坑）
sudo -n docker compose up -d
curl -s http://127.0.0.1:4437/healthz  # 不冲突（Ferry 用 4437，ntfy 在 2586）
```

### 退出标准

- [ ] 两客户端走 relay 传输成功
- [ ] **relay 内存/磁盘无明文文件名**（zk 脚本通过）
- [ ] relay RSS < 300MB（20 并发下）
- [ ] 无 token 连接被断（`TestRelayAuth`）
- [ ] `docker stats` 在 NAS 上实测 < 300MB
- [ ] 端口无冲突（4434/4435/4436/4437 与 23001/2586/8080 均不同）

### 回滚

停容器即可，不影响直连功能。

---

## ⚙️ Step 12 · 路径选择与 NAT 打洞

**依赖**：Step 11
**模型**：⚙️ default
**产出**：`lan_direct → wan_direct → relay` 自动选择；打洞失败 8s 内回落

### 上下文简报

`docs/01-需求规格.md` FR-NAT-01/02/03/04 是权威。
打洞用 UDP：双方各自向 STUN 拿公网映射，交换候选地址，同时向对方发包。
NAT-PMP/UPnP 用 `github.com/huin/goupnp`。

### 任务

1. 路径探测器：并发尝试 LAN → WAN → relay，第一个成功者胜出（竞速，不串行等待）。
2. NAT-PMP / UPnP-IGD 端口映射：
   - 请求映射 4434/udp → 内网
   - 租期 3600s，定期续
   - 失败则静默跳过（不是所有路由器支持）
3. UDP 打洞：
   - 内建最小 STUN 客户端（`Binding Request`，用 `github.com/pion/stun` 或手写 40 行）
   - 交换候选：通过 relay 的 `CONNECT_REQ` 载荷（在 Noise 之后，安全）
   - 双方同时发包，2s 内收到对方包即成功
   - 8s 超时 → 回落 relay
4. 路径缓存：成功的路径记住 5 分钟，避免每次重新探测。
5. `ferry path <device>`：显示路径、RTT、丢包（用 STATS 帧数据）。

### 验收

```bash
go test ./internal/transport/ -run TestPathSelection -race
go test ./internal/transport/ -run TestHolePunch -race

# 真机：Mac（家宽 NAT）→ NAS（家宽 NAT）
./ferry path nas
# 期望：显示 wan_direct 或 relay，并给出 RTT

# 打洞失败场景（对称 NAT）：断言 8s 内回落 relay
./ferry path nas --verbose
# 日志：尝试 lan(0.1s fail) → wan(8s timeout) → relay(成功)
```

### 退出标准

- [ ] 三路径优先级正确（`TestPathSelection`）
- [ ] 打洞失败 8s 内回落（`TestHolePunchFallback`）
- [ ] 路径缓存 5 分钟内不重复探测（`TestPathCache`）
- [ ] `ferry path` 输出真实 RTT（不是硬编码）

### 回滚

`--force-relay` 可绕过全部打洞逻辑。

---

## ⚙️ Step 13 · 移动端与桌面壳

**依赖**：Step 12
**模型**：⚙️ default
**产出**：Android APK 能收能发；macOS 菜单栏可拖拽

### 上下文简报

`docs/01-需求规格.md` §2.9 是权威。用 `gomobile bind` 把 core 暴露给 Kotlin。
**关键**：gomobile 只绑基本类型和 `[]byte`，所以 API 要设计成：
```go
func StartListener(cfgJSON string) error
func SendFiles(paths []string, target string) (string, error)  // 返回 sessionID
func Events() <-chan string  // JSON 事件流
func Stop() error
```

### 任务

**A. gomobile 绑定层（`mobile/`）**

1. `mobile.Mobile` 结构体：`Start/Stop/SendFiles/Devices/Events`。
2. 事件用 channel 推 JSON（进度、完成、错误）。
3. `gomobile bind -target=android -o ferry.aar ./mobile`。

**B. Android 壳（Kotlin）**

4. `FerryService`（前台服务）：持有 Go listener，通知常驻。
5. `SendActivity`：从分享 Intent 接收 URI → 转成文件路径 → 调 `SendFiles`。
6. 通知：进度条（用 `NotificationCompat.setProgress`）。
7. 存储权限：`MANAGE_EXTERNAL_STORAGE`（Android 11+）或 SAF。
8. 接收目录：`/sdcard/Download/Ferry/`。

**C. macOS 菜单栏（Swift，可选但推荐）**

9. `NSStatusItem` + 拖拽目标。
10. 拖文件到图标 → 弹出设备列表 → 发送。
11. 接收通知（`UNUserNotificationCenter`）。
12. launchd 开机自启（可关）。

### 验收

```bash
# 构建 AAR
cd mobile && gomobile bind -target=android -o ../android/app/libs/ferry.aar ./...
ls -lh ../android/app/libs/ferry.aar    # < 20MB

# APK
cd android && ./gradlew assembleRelease
ls -lh app/build/outputs/apk/release/*.apk

# 真机
adb install -r app-release.apk
# 1. 系统相册分享一张图到 Ferry → 选 Mac → Mac 收到
# 2. Mac 发一个 APK 到手机 → 通知 → 安装
```

macOS：
```bash
# 拖 3 个文件到菜单栏图标，断言 3s 内开始传输
```

### 退出标准

- [ ] AAR 构建成功，体积 < 20MB
- [ ] APK 装真机，S1 场景跑通（收发各一次）
- [ ] 锁屏时能接收（前台服务生效）
- [ ] macOS 拖拽可用
- [ ] 无崩溃（`adb logcat` 10 分钟无 FATAL）

### 回滚

移动端是独立壳，不影响 CLI。可发布 CLI-only 版本。

---

## 🧠 Step 14 · 加固与发布

**依赖**：Step 1-13
**模型**：🧠 strongest（全面验收 + 安全审计）
**产出**：可发布的 v1，全部 NFR 达标，独立复核通过

### 上下文简报

`docs/05-测试与验收.md` 是权威。本步不是"写新功能"，是"证明上面每一步都真的做到了"。
**独立复核是硬性要求**：用户明确说不能信任实现者的自评。

### 任务

1. 跑完整测试矩阵（05 §2 全部）。
2. 跑混沌测试（05 §5，10 个用例）。
3. 跑性能基准（05 §6），输出 Markdown 报告到 `bench/report.md`。
4. 跑长稳 8 小时（05 §7），输出 CSV + 图表（用 gnuplot 或纯文本）。
5. 跑安全测试（04 §7 全清单）。
6. 跨平台构建：
   - `darwin/arm64` + `darwin/amd64` → universal binary（`lipo`）
   - `linux/amd64` + `linux/arm64`
   - `windows/amd64`
   - 全部 `CGO_ENABLED=0`、`-trimpath`、`-ldflags="-s -w"`
7. 发布产物校验：每条平台跑一次 `ferry version` + 一次真实传输。
8. `docs/acceptance/phase-14.md` + **独立 AI 复核报告**。
9. README 从零跑通验证（用一台干净机器或新用户账户）。

### 验收

```bash
# 全测试
go test ./... -race -coverprofile=cover.out
go tool cover -func=cover.out | tail -1    # 总覆盖率 ≥ 80%

# 安全
govulncheck ./...                          # 无高危
go mod verify                              # all modules verified
go test ./internal/proto -fuzz FuzzFrameUnmarshal -fuzztime 1h   # 夜间

# 跨平台
make release
ls dist/                                   # 5 个产物 + checksums.txt

# 静态链接
file dist/ferry-linux-amd64                # statically linked

# 体积
ls -lh dist/*                              # 每个 < 30MB

# 端到端黄金路径
./dist/ferry-macos-universal version --json
./dist/ferry-macos-universal send /tmp/test-1gb.bin --to <real device>
```

### 独立复核（必须）

启动一个**全新会话**的 AI，只给它 `docs/01-*` `docs/05-*` 和 `docs/acceptance/phase-14.md`，让它：
1. 自己跑 §1 的验收命令
2. 自己跑 S1-S6 场景
3. 自己判断是否通过，**不允许参考实现者的结论**
4. 写 `docs/acceptance/independent-review.md`

任何 P0 未过 → 不发布，回到对应 Step 修。

### 退出标准

- [ ] 05 §10 发布检查清单全勾
- [ ] 独立 AI 复核通过
- [ ] S1-S6 手工跑通并留证据（截图/录屏）
- [ ] 三条平台产物都能跑
- [ ] 二进制 < 30MB，静态链接
- [ ] 长稳 8h 无泄漏

### 回滚

发布前的 tag 可以打 `v1.0.0-rc.N`，出问题修了重打，不覆盖。

---

## 2. 工时估算

| Step | 内容 | 人日（AI 辅助） | 难度 |
|---|---|---|---|
| 0 | 骨架/CI/配置 | 0.5 | ★ |
| 1 | proto 编解码 | 1.5 | ★★★ |
| 2 | identity + safepath | 1.5 | ★★★★ |
| 3 | store | 0.5 | ★ |
| 4 | QUIC 传输 | 2 | ★★★★ |
| 5 | core 调度器 | 3 | ★★★★★ |
| 6 | 续传/恢复 | 1.5 | ★★★★ |
| 7 | 目录/多文件 | 1.5 | ★★★ |
| 8 | 发现 | 1 | ★★ |
| 9 | CLI | 1.5 | ★★ |
| 10 | Web | 2 | ★★★ |
| 11 | relay + Noise | 2.5 | ★★★★★ |
| 12 | NAT/打洞 | 1.5 | ★★★★ |
| 13 | 移动端/桌面 | 3 | ★★★★ |
| 14 | 加固/发布 | 2 | ★★★★ |
| **合计** | | **27 人日** | |

**关键路径**：0 → 1/2/3 → 4 → 5 → 6 → 9 → 11 → 14。约 17 天。
**如果只做 P0 最小可用**（跳过 13 移动端和 12 NAT 打洞）：约 21 人日，约 13 天。

---

## 3. 分阶段里程碑

| 里程碑 | 包含 Step | 可演示的能力 |
|---|---|---|
| **M1 骨架** | 0-3 | 无（但地基扎实，测试全绿） |
| **M2 能传** | 4-5 | localhost 传 1GB |
| **M3 好用** | 6-9 | 真机传大文件、能断点续、有进度条 |
| **M4 全场景** | 10-12 | 手机扫码收、跨网走中继、自动选路 |
| **M5 可发布** | 13-14 | APK + 菜单栏 + 全指标达标 |

**建议节奏**：M1 两天 → M2 四天 → M3 四天 → M4 五天 → M5 五天。每完成一个里程碑停下来做一次独立复核，别攒到最后。

---

## 4. 风险与预案

| 风险 | 概率 | 预案 |
|---|---|---|
| quic-go 在飞牛内核上 UDP 吞吐差 | 中 | 先跑 Step 4 的基准，若不达标立即调 `SO_RCVBUF`；仍不行则评估 TCP 降级路径（加 1 步） |
| gomobile 绑定踩坑（大 `[]byte` 跨语言拷贝慢） | 高 | 改成文件路径传参（不传字节），Go 侧自己读文件。这是刻意的 API 设计 |
| 打洞在你家的双层 NAT 下不可行 | 中 | relay 兜底已经是 P0，打洞是 P1。做不成不影响发布 |
| NAS 内存不够跑 relay + ferryd | 中 | relay 300MB + ferryd 400MB，总共 700MB。当前可用 3GB，够。若不够先砍 ferryd |
| 3000 文件目录时 manifest 内存爆 | 低 | 协议已规定分片；实现时用流式构造 |
| 独立复核不通过 | 中 | 预留 Step 14 的 2 天里至少 1 天给返工 |

---

## 5. 变更协议（计划跑起来之后）

计划一旦开始执行，任何偏离都要走这个流程：

| 情况 | 处理 |
|---|---|
| 某步任务拆分不合理 | 在该步内标注 `⚠️ SPLIT`，插入子步骤 N.1 / N.2，不改依赖图 |
| 发现前一步有 bug | 回到那一步修，**Bump 受影响步骤的验收报告**，不跳过 |
| 需求变化 | 先改 `docs/01-*` 并更新 FR 编号，再改计划。**不允许只在代码里改** |
| 协议变化 | 改 `docs/02-*` 并 **升 proto_version**，重生成黄金向量 |
| 某步做不完 | 降级为 P1/P2 并记入 `docs/01-*` §6，不删步骤，标记 `⏸ DEFERRED` |

**审计**：每步的 `docs/acceptance/phase-N.md` 必须记录实际做了什么与计划的偏差。

---

## 6. 现在从哪开始

```bash
# 第一步
cd ~/Desktop/AI/开发初稿
git init && git add -A && git commit -m "docs: 需求、协议、架构、测试、计划"

# 然后执行 Step 0
```

执行 Step 0 时，把本文件 §Step 0 的内容和 `docs/03-架构与选型.md` 一起喂给执行者即可，不需要其他上下文。
