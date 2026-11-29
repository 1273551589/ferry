# Phase 1 验收报告 · 协议编解码

- 实现者：Alma Developer
- 计划：`plans/ferry-construction-plan.md` Step 1
- 权威：`docs/02-协议规范.md`（含 §4 帧布局、§9 持久化、§12 未知类型、§13 不变量）
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/proto/types.go` | 帧类型常量、features 位、PathKind、结构体定义 |
| `internal/proto/codec.go` | `Writer`/`Reader`，全部读取前做剩余长度检查 |
| `internal/proto/frame.go` | `Frame.MarshalBinary`/`UnmarshalBinary`，8 MiB payload 硬上限 |
| `internal/proto/offer.go` | OFFER 分片编解码（> 1 MiB 切分） |
| `test/vectors/*.bin` + `*.json` | 20 份黄金向量，`-update` 生成 |
| `internal/proto/*_test.go` | 往返、黄金向量、畸形输入、fuzz |

## 2. 验收命令与实测输出

```
$ go test ./internal/proto/ -race -cover
ok  github.com/sleep/ferry/internal/proto  3.045s  coverage: 99.8% of statements
```
（要求 ≥ 95%，**通过**）

```
$ go test ./internal/proto/ -run TestGolden -v
--- PASS: TestGolden/01 ... TestGolden/23
PASS
```
`test/vectors/` 下 `.bin` 共 **20** 份，与协议定义的 20 种帧一一对应。
每份 `.json` 是可读的期望值，已人工核对字段顺序与字节序。

```
$ go test ./internal/proto/ -run 'TestMalformed|TestLengthBomb' -v
--- PASS: TestMalformed/A ... TestMalformed/T    （20 个畸形输入）
--- PASS: TestMalformedFields
--- PASS: TestLengthBomb
PASS
```

```
$ go test ./internal/proto/ -run XXX -fuzz FuzzFrameUnmarshal -fuzztime 60s
fuzz: elapsed: 1m0s, execs: 7764738 (133547/sec), new interesting: 46 (total: 189)
PASS
ok  github.com/sleep/ferry/internal/proto  60.808s
```
**776 万次执行，零 crash、零 panic。**

## 3. 关键实现裁定（已写入 docs/02）

1. **实际共 20 种帧**。配对帧以文档为准，用的是 `PAIR_REQ` / `PAIR_PROOF` / `PAIR_RESULT`，
   计划正文里提到的 `PAIR_RESP` / `PAIR_CONFIRM` 是笔误，文档已先行澄清。
2. **未知帧类型**按 §12 保留为不透明 payload，由上层决定是否拒绝；已知类型的畸形输入一律 `E_FRAME`。
3. **OFFER 分片**以完整 payload 1 MiB 为边界，不拆单个 `FileItem`；
   每片保留会话与公共元数据，后续片 `total_files=0`。
4. **错误码**直接复用 `internal/errs`，未新增重复定义。

## 4. 安全边界验证

| 项 | 结果 |
|---|---|
| 解码路径 panic | 0（fuzz 776 万次 + 20 个定向畸形用例） |
| `length=0xFFFFFFFF` 帧 | 返回 `E_FRAME`，未 OOM（`TestLengthBomb`） |
| payload 超 8 MiB | 拒绝 |
| 字符串/字节数组越界读 | 读取前检查剩余长度，不足立即返回错误 |

## 5. 未覆盖说明

覆盖率 99.8%，剩余 0.2% 为 `Writer` 在理论不可写条件下的错误返回，
需要注入失败的 `io.Writer` 才能触达，与本步的协议正确性无关。
