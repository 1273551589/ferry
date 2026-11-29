# Phase 7 验收报告 · 目录、多文件与冲突策略

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 7
- 权威：`docs/01-需求规格.md` FR-XFER-01/08/09/10/11，`docs/02-协议规范.md` §4 0x10
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/core/tree.go` | `BuildManifest`（遍历/软链/循环检测/空目录）、`ResolveConflict`、`uniqueName` |
| `internal/core/tree_transfer.go` | `SendTree` / `ReceiveTree`，逐文件确认与失败定位 |
| `internal/core/identity_unix.go` | 目录身份（dev+inode）用于循环检测 |
| `internal/core/identity_windows.go` | Windows 退化实现 |
| `cmd/ferry/transfer.go` | `--conflict`、`--follow-symlinks`、目录自动识别 |

## 2. 实测：真实目录

```bash
$ ferry send tree --to 127.0.0.1:14460 --peer-key <pk>
[1] tree/big.bin (5242880 bytes)
[2] tree/docs/readme.txt (6 bytes)
[3] tree/images/photo.jpg (307200 bytes)
[4] tree/images/sub/pic.txt (7 bytes)
[5] tree/中文名.md (13 bytes)
sent 5 files + 4 dirs, 5550106 bytes in 94ms

$ diff -r tree dst7/tree
✓ 完全一致
```

包含空目录 `empty/`、嵌套三层、5 MB 大文件与中文文件名，全部正确。

## 3. 四种冲突策略（真实 CLI 实测）

| 策略 | 操作 | 结果 |
|---|---|---|
| `rename`（默认） | 目标已有 `a.txt` | 保留 OLD，新文件成 `a (1).txt` |
| `overwrite` | 同上 | `a.txt` 内容变为 NEW |
| `skip` | 同上 | 发送 0 个文件，OLD 不动 |
| `fail` | 同上 | 双方报 `E_PERM: conflict: tree/a.txt already exists` |

`fail` 的错误信息会同时出现在**发送端和接收端**，附带具体路径。
一开始只有接收端知道是哪个文件冲突，发送端只看到 `Application error 0x0`——
这是审核中修掉的。

## 4. 规模验证

```
$ go test ./internal/core/ -run TestSendTreeLarge -v
    3000 files (1312500 bytes) in 17.25s
--- PASS
```

3000 个文件跨 30 个目录，全部传完且抽样字节一致。

⚠️ **17 秒说明小文件开销很大**：每个文件一次完整往返（FILE_BEGIN → chunks →
FILE_END → DONE）。这是本步已知的性能边界，见 §6。

manifest 分片：
```
$ go test ./internal/core/ -run TestManifestSplit -v
    20000 items -> 2 OFFER parts
--- PASS
```

## 5. 审核中修掉的真实缺陷

单文件路径的测试全绿，但接上多文件后暴露了一连串问题。这部分花的时间
比写实现多得多，值得完整记录。

### 5.1 接收端把 FILE_BEGIN 当成未知帧（已修）

发送端在每个文件前发 `FILE_BEGIN`，接收端的 `receiveOne` 只处理 `Chunk` 和
`FileEnd`，于是 `FILE_BEGIN` 被当成「意外帧」直接报错。
表现为第一个文件成功、第二个文件立刻失败。

### 5.2 目录项被当成文件等待 DONE（已修）

发送端为目录项也发了 `FILE_BEGIN`/`FILE_END` 并等待 DONE，
但接收端创建目录不发任何帧（目录没有内容要确认）。
发送端在第一个目录上就永久阻塞。

修复：目录**不参与帧交换**，接收端从 manifest 直接 `MkdirAll`。

### 5.3 整树一个 DONE vs 每文件一个 DONE（已修）

两边的约定不一致：发送端逐个文件等 DONE，接收端只在整棵树结束时发一个。
第一个文件就此卡死。

统一为**逐文件确认**。好处不只是能跑通：
- 失败时能立刻定位是哪个文件；
- 大树的进度可以按文件上报；
- 不需要额外帧类型。

### 5.4 窗口等待在小文件上死锁（已修）

`sendOne` 用窗口判断是否该等 ACK，但 300 KB 的文件在 64 KiB 块下
只产生 5 块，永远填不满 2 MiB 窗口；而接收端在小文件上只在 `FILE_END` 后回 ACK。
两边互相等。修复：只在实际超过窗口时才读 ACK。

### 5.5 父目录没建（已修）

manifest 的第一个条目通常是顶层目录本身，但 `receiveOne` 直接对
`dst/payload/a.txt` 调用 `NewAtomicWriter`，而 `payload/` 还不存在。
`os.Root` 无法打开不存在的父目录，报 `E_PATH_ESCAPE: openat payload`。
修复：写文件前对该文件的父目录 `MkdirAll`。

### 5.6 发送端把接收端的 ERROR 当意外帧（已修）

`fail` 冲突策略下，接收端发 `ERROR` 说明是哪个文件冲突，
但 `SendTree` 在等 `ACCEPT` 时只认 `Accept`/`Reject`，把 `ERROR` 当成协议错误，
用户看到的是 `E_FRAME: malformed frame`。
修复：`ERROR` 转成真实错误码并带上原因。

### 5.7 CLI 关闭连接太快，错误帧没发出去（已修）

接收端返回错误后立刻 `defer sess.CloseNow()`，`ERROR` 帧还在 QUIC 缓冲区里就被切断。
发送端只看到 `Application error 0x0`。修复：错误路径下等 80 ms 再关闭。

## 6. 已知边界

- **小文件慢**。3000 个 400 字节的文件用了 17 秒，约 5.7 ms/文件，几乎全是往返延迟。
  计划里提到的「小文件合并到同一条流」没有实现：它需要一种「多文件共享一块区」的
  帧格式，属于协议扩展。当前实现是正确的，只是不适用于「十万张小图」这种负载。
- **树传输不续传**。单文件路径有 `RESUME_STATE`；目录传输每次从零开始。
  单个文件最大也就几十 MB，重传成本可接受。
- **权限位只恢复 `0o777`**。setuid/setgid/sticky 不传输，Windows 忽略。
- **mtime 只记录不恢复**。manifest 里带了 `MtimeMS`，接收端没有 `chtimes`。
  这是一个容易补的缺口，但会影响「增量同步」的语义，先不做。
- **稀疏文件不特殊处理**。全零块照常写入，`du` 会显示实际占用。
