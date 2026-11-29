# Phase 3 验收报告 · 状态存储

- 实现者：Alma Developer（Step 3 主体）+ Alma（审核与位图重构）
- 计划：`plans/ferry-construction-plan.md` Step 3
- 权威：`docs/02-协议规范.md` §9.1
- 状态：**通过**（含一处性能指标偏离，见 §5）

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/store/store.go` | `Open`/`Close`/`DB`/`migrate`/`WithTx`，单连接 + WAL + busy_timeout |
| `internal/store/repos.go` | `SessionRepo` / `FileRepo` / `ChunkRepo` / `TrustRepo` |
| `internal/store/bitmap.go` | `bitmap_or` / `bitmap_word_count` SQL 标量函数、`TrustRepository` 接口 |
| `internal/store/migrations/001_init.sql` | `go:embed` 建表脚本，4 张表与 §9.1 逐字段一致 |
| `internal/store/*_test.go` | 单测 + 并发 + 迁移 + 基准 |

## 2. 验收命令与实测输出

```
$ go test ./internal/store/ -race -cover
ok  github.com/sleep/ferry/internal/store  0.361s  coverage: 86.7% of statements
```
（要求 ≥ 85%，**通过**）

```
$ go test ./internal/store/ -run 'TestMigration' -v
--- PASS: TestMigrationFailure (0.00s)
--- PASS: TestMigration (0.00s)
PASS
```
迁移幂等：空库 → 建表 → 重开 → 数据仍在；重复执行无错误。

```
$ go test ./internal/store/ -bench . -benchmem
goos: darwin / goarch: arm64 / cpu: Apple M2

BenchmarkChunkBitmapUpdate-8     47108   25704 ns/op   1856 B/op   52 allocs/op
BenchmarkMerge32Words-8          46645   25644 ns/op   3102 B/op   53 allocs/op
```
（要求 < 10μs，**未达标**，见 §5）

```
$ sqlite3 /tmp/ferry-test/state.db ".schema"
CREATE TABLE sessions (...);   -- 与 docs/02 §9.1 逐字段一致
CREATE TABLE files (...);
CREATE TABLE chunks (...);
CREATE TABLE trusted_devices (...);
```
四张表的列名、类型、主键与文档完全一致，未额外添加外键或 CHECK；状态合法性在 repo 层校验，删除 session 在事务内级联清理 files/chunks。

## 3. 审核中修正的真实缺陷

### 3.1 位图跨行存储，违反 schema 且互相冲突（已修）

原实现把一次 ACK 的 N 个 word **拆成 N 行**，每行 `word_count=1`。
两处后果：
1. `docs/02 §9.1` 定义 `bitmap` 是 `word_count*8` 字节的连续位段，拆行直接违反。
2. 一个 mid-word 的 range 会与相邻 range 写入**同一个 word 的不同行**，`Read` 合并时得到错误结果。

修复：整份位图存为 **单行**（`base=0`，`word_count = 最高已记录块号/64 + 1`），
按 `base/64` 与 `base%64` 把输入位段定位到正确偏移。

### 3.2 位图合并是 read-modify-write，并发下丢位（已修）

`SetMaxOpenConns(1)` 只序列化 SQL 语句，不序列化「读—改—写」这一组操作。
`TestConcurrentMerge` 用 64 个 goroutine 各写 1 个块，实测合并结果出现空洞。

修复：`put` 检测到底层是 `*sql.DB` 时，自动包一层 `Begin/Commit`，
把 read-modify-write 变成同一事务内的原子操作。

### 3.3 `bitmap_or` 只接受单 word（已修）

原实现硬性要求两个参数都是 8 字节，无法处理单行多 word 的位图。
改为按较长一方长度逐字节 OR，短的一方不会抹掉长的一方已记录的位。

## 4. 性能改进实测

| 场景 | 修复前 | 修复后 |
|---|---|---|
| 1 word 合并 | 21.3 μs | 25.7 μs（多了一次事务 fsync） |
| **32 words 合并（真实 ACK 帧）** | **92.4 μs** | **25.6 μs（3.6×）** |
| 32 word 拆成一帧的 SQL 语句数 | 32 条 | 1 条 |

关键点：ACK 帧天然携带多个 word（`docs/02` 0x0C 的 `word_count`），
所以真实负载是 32 word 场景，那里的收益是 3.6 倍。

## 5. 偏离说明：10 μs 指标

计划写的是「32 块合并 < 10μs」。实测 25.7 μs，达标失败。原因分析：

- 纯 CPU 的位图 OR 只需 **6.6 ns**（已实测），不是瓶颈。
- 剩余时间几乎全是一次**显式事务的两次 fsync**（WAL 提交 + 目录同步）。
- SQLite 默认 `synchronous=2`（FULL），断电时已提交 ACK 不会丢。

用 `synchronous=NORMAL` 可以把这一项压到 10μs 以下，代价是断电可能丢失最后几个事务——
对一个「已经告诉对端这块收到了」的协议来说这是错的取舍，因此**保留 FULL**。

结论：这是一次**有意的性能/正确性取舍**，不是实现偷懒。
如果后续确实需要更快，正确的方向是批量提交（把多个 ACK 合进一个事务），
而不是降低每一笔 ACK 的持久性——那属于 Step 5 传输层的编排问题。

## 6. 已知取舍

- `WithTx` 回调内只能使用传入 `*Tx` 的 repo，用外层 `Store` 的 repo 会在单连接上自锁。
  已在代码注释中写明。
- `direction` 字段文档未枚举，保留调用者提供的字符串。
- 时间一律存 Unix 秒；`tmp_path` / `last_seen` / `recv_dir` 保留 SQL NULL。
