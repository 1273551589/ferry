# Phase 5 验收报告 · 核心调度器与单文件传输

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 5
- 权威：`docs/02-协议规范.md` §4 §5 §6 §11，`docs/01-需求规格.md` S1/S5
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/core/wire.go` | `Conn` 接口、长度前缀帧编解码、内存 loopback、字节流适配器 |
| `internal/core/transfer.go` | `Send` / `Receive` / `RunPair` / `RunPairConfig`，调度器与流控 |
| `internal/core/transfer_test.go` | 15 个测试，含真实字节传输与哈希校验 |

**关键设计**：Step 4 的 QUIC 传输层尚未落地，本步先把调度器与传输解耦。
`Conn` 是调度器真正需要的全部接口（`Send`/`Recv`/`Close`），
配一个**走真实协议编解码**的内存 loopback 与一个 `io.ReadWriter` 适配器。
Step 4 完成后，QUIC 只需要实现 `Conn`，调度器一行不用改。

## 2. 验收命令与实测输出

```
$ go test ./internal/core/ -race -cover
ok  github.com/sleep/ferry/internal/core  6.584s  coverage: 82.6% of statements
```

```
$ go test ./internal/core/ -v
--- PASS: TestSingleFileLoopback (0.02s)
--- PASS: TestSingleFileMultiChunk (0.26s)
        transfer_test.go:111: 32 MiB in 176ms (181.7 MiB/s)
--- PASS: TestZeroByteFile (0.01s)
--- PASS: TestChunkSizeBoundaries (0.04s)
        chunk_1 / chunk_65536 / chunk_1048576 全过
--- PASS: TestCancelMidTransfer (0.04s)
--- PASS: TestFlowControlBackpressure (0.14s)
--- PASS: TestFileHashMismatch (0.00s)
--- PASS: TestChunkCorruptRejected (0.00s)
--- PASS: TestConcurrentSessions (0.08s)
--- PASS: TestStreamConnTransfer (0.43s)     ← 走字节流编解码的完整传输
--- PASS: TestReadFrameErrors / TestReadFrameRejectsOversize
--- PASS: TestSendRejected / TestRejectReasonMapping
--- PASS: TestSendInputValidation / TestReceiveMultiFileOfferRefused
--- PASS: TestZeroByteThroughput
ok  github.com/sleep/ferry/internal/core  1.027s
```

**实测吞吐：32 MiB / 176 ms ≈ 181.7 MiB/s**（本机内存管道，非网络）。
这个数字的意义是「调度器本身不是瓶颈」——真实吞吐将由 QUIC 与网络决定。

## 3. 审核中修正的真实缺陷

这一节是本步最有价值的部分。以下问题全部是**跑真实字节传输时才暴露**的，
静态审查看不出来。

### 3.1 发送端有两个 goroutine 抢同一个连接（已修）

初版在 `sendChunks` 里起了一个读 ACK 的 goroutine，`Send` 结束后又自己 `Recv` 等 DONE。
两个消费者同时读同一个 `Conn`，帧被随机吞掉，表现为「传输卡死」或
`expected DONE, got proto.Ack`。

修复：确立**单一消费者**约束。ACK 读取 goroutine 一直活着，
收到非 ACK 帧就转交 `deferred` channel 给上层，`sendChunks` 返回后由 `Send` 消费。

### 3.2 生产/消费死锁：队列深度与流控窗口耦合（已修）

发送端把帧塞进容量为 `window/chunkSize` 的 channel，消费端要攒够 8 个 chunk 才 ACK。
32 MiB 传输在 4 MiB 窗口下必然死锁：队列满 → 生产者阻塞 → 消费者等 ACK → 无人发 ACK。

修复两处：
1. 队列深度改为 `window/chunkSize + 1`，生产者总能交付出「填满窗口的那一块」。
2. 接收端按**字节**触发 ACK（半个窗口），不再按固定块数。

### 3.3 复用读缓冲导致数据被改写（已修）

`buf` 被 `io.ReadFull` 循环复用，而 `Data: data` 只引用切片。
帧在队列里排队时，下一块会覆盖上一块的内容，接收端校验出
`E_CHUNK_CORRUPT`——这正是第一次多块传输的报错。

修复：每块显式拷贝一份独立 payload。
真正的传输层会在 `Send` 里立即序列化，但那是传输层的保证，调度器不能赌。

### 3.4 取消无法中止对端（已修）

初版取消只在本端返回错误，对端继续等数据，双方对峙到超时。
修复：`Config.Cancel` 显式纳入契约——本端立即发 `CANCEL` 帧并返回，
对端收到 `CANCEL` 立刻丢弃 part 文件返回，不再回复等待。

## 4. 安全边界验证

| 项 | 实现 | 测试 |
|---|---|---|
| 路径穿越 | 接收端 `fs.SafeJoin`，与写入层同一套规则 | `TestReceiveMissingDest` |
| 空间预检 | `fs.CheckSpace` 在收第一块之前 | 集成在 `Receive` |
| 块级篡改 | 每块 `BLAKE3(Data)` 与 `DataHash` 比对，不符即拒 | `TestChunkCorruptRejected` |
| 整文件篡改 | `FILE_END` 后比对累计哈希，不符不 `Commit` | `TestFileHashMismatch` |
| 半成品落地 | 只用 `.ferry-part` + `Commit` 改名 | `TestCancelMidTransfer` |
| 巨型帧 | `readFrame` 先校验声明长度再分配 | `TestReadFrameRejectsOversize` |
| 多文件越界 | 单文件路径收到多文件 OFFER 直接拒 | `TestReceiveMultiFileOfferRefused` |

## 5. 已知边界（留给后续 Step）

- **只支持单文件**。多文件与目录是 Step 7 的范围，本步明确拒绝而不是静默丢弃。
- **无断点续传**。`RESUME_STATE` 帧已在 proto 里定义，但本步每次从 0 开始；
  续传是 Step 6。
- **无发现与 NAT**。`Conn` 由调用方建好，Step 8/12 负责建立连接。
- **`store` 未接入**。位图目前在内存里维护，落盘到 `internal/store` 是 Step 6 的
  「崩溃恢复」一起做——单独落盘而没有恢复逻辑意义不大。

## 6. 与 Step 4 的接口契约

Step 4 只需实现：

```go
type Conn interface {
	Send(f proto.Frame) error
	Recv() (proto.Frame, error)
	Close() error
}
```

约束：`Recv` 必须只有一个读者，`Send` 不得并发调用（`NewStreamConn` 已用互斥
保证这一点）。`Send` 必须在返回前完成序列化，不能持有 payload 切片的引用。
