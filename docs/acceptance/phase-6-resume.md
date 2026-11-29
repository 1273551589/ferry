# Phase 6 验收报告 · 断点续传

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 6（崩溃恢复部分按实际可达范围收缩，见 §6）
- 权威：`docs/02-协议规范.md` §0x19 RESUME_STATE、§11 不变量
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/core/resume.go` | `discoverResume`、`resumeStateFrame`、`readResumeState` |
| `internal/fs/atomic.go` | `OpenAtomicWriter`（续传入口）、`Detach`、`Read`、`Size`、`PartExists` |
| `internal/core/transfer.go` | ACCEPT 后交换 RESUME_STATE，从已有偏移继续 |

## 2. 实测：真机中断 + 续传

```bash
# 第一次：64 MiB，传 0.25 秒后强杀两端
$ ferry send big.bin --to 127.0.0.1:14450 --peer-key <pk> &
$ kill -9 <sender> <receiver>

$ ls -l dst6/
-rw-------  15728640  big.bin.ferry-part      ← 15 MiB 保住了

# 第二次：从 23% 开始，不是从 0
15728640 / 67108864 bytes (23%)
...
67108864 / 67108864 bytes (100%)
sent 67108864 bytes in 562ms (113.8 MiB/s)

$ shasum -a 256 big.bin dst6/big.bin
✓ 一致
```

进度条从 **15728640（23%）** 起步，这就是中断位置。省下 15 MiB 重传，
且 `.ferry-part` 在完成后消失。

```
$ go test ./internal/core/ -run TestResumeHalfway -v
    transfer_test.go:637: part was 9437184 bytes; resumed attempt re-sent
                          40894464 of 50331648 bytes (saved 19%)
```

## 3. 设计决定：可证与不可证

这是本步最需要说清楚的一点。

manifest 里只有**整文件哈希**。哈希不能用来验证前缀——
这是密码学性质，不是实现偷懒。所以 `discoverResume` 能证明的只有：

- ✅ part 是目标目录内的**普通文件**（`fs.OpenAtomicWriter` 拒绝软链/非普通文件）
- ✅ part 长度不超过目标大小
- ✅ part 以**整块**结尾（尾部不满一块的部分丢掉重传）

它**不能**证明字节是对的。因此：

- 续传是**性能优化**，不是信任决定；
- 文件只有在 `FILE_END` 整文件哈希通过后才 `Commit`；
- 哈希不匹配 → 删除 part，**绝不发布**；
- 最坏结果是一次多余的往返，绝不是坏文件。

实测证据：`TestResumeRejectsTamperedPart` 手工构造一个长度正确但中间被改写的
part，续传在 `FILE_END` 被 `E_FILE_HASH` 挡住，目标文件名从未出现。

## 4. 取消 vs 断链：两种失败语义

| 情形 | 行为 | 理由 |
|---|---|---|
| 用户 `Ctrl-C` / `--cancel` | **删除** part | 用户说「不要了」，不是「等会再试」 |
| 连接断开 / 进程被杀 | **保留** part | 已有数据可用，下次接着传 |

`Config.Cancel` 是显式输入，不是猜测。`TestCancelDiscardsPart` 与
`TestResumeHalfway` 分别锁住这两种行为。

## 5. 审核中修掉的真实缺陷

### 5.1 接收端静默失败 → 发送端等到超时（已修）

part 存在但不可续传（长度超了、打不开）时，`NewAtomicWriter` 因 `O_EXCL`
失败，接收端直接 `return err`——**没有通知对端**。
发送端在 `readResumeState` 里阻塞，表现为「传输卡住」而不是「对方拒绝了」。

修复三处：
1. 接收端任何 ACCEPT 之前的失败都发 `ERROR` 帧；
2. 不可续传的 part 先删掉，让独占创建能成功；
3. `readResumeState` 识别 `ERROR` 并转成真实错误码。

### 5.2 `Close()` 只关闭一端，对端永久阻塞（已修）

loopback 的每端各有自己的关闭通道，`Close()` 只影响自己。
一个端关闭后对端仍在 `Recv` 里等，这是**挂起**而不是**断链**。
续传测试第一次踩到就是这个：`RunPairConfig` 永不返回。

修复：两端共享同一个 shutdown 通道。任一方向断开等于连接失败，与真实网线一致。

### 5.3 `NewAtomicWriter` 与续传互斥（已修）

`O_EXCL` 意味着只要存在 part 就一定失败。原代码先创建 writer 再判断续传，
所以续传路径永远是死代码。

修复：先 `discoverResume`，再按结果选择 `OpenAtomicWriter`（已存在，拒绝创建）
或 `NewAtomicWriter`（独占创建）。

### 5.4 续传时运行哈希不含已有字节（已修）

`FILE_END` 比较的是整文件哈希。续传时若只哈希本次收到的块，
必然不匹配，续传就永远不可能成功。修复：`hashExisting` 先把盘上已有字节喂进 hasher。

## 6. 未做：跨重启的会话持久化

计划里 Step 6 还包含「用 SQLite 记录 session 状态、启动时把 `active` 标成 `suspended`」。
本步**没有做**，原因是它单独存在没有价值：

- 位图已在 `internal/store` 里能存，但没有任何代码读它；
- 恢复流程要读取 manifest（文件列表、大小、哈希），而 manifest 现在不落盘；
- 只落盘一个「上次传了一半」的标记，恢复时还是得问对端要 manifest。

真正有价值的是**把 manifest 落盘**，让接收端能主动发起续传而不必等发送端重发 OFFER。
那需要一个新的 `RESUME_REQ` 交互，属于协议扩展。已在 §7 记录为下一步。

现在的能力是**同一会话内的断链续传**，这已经覆盖了最常见的失败：
Wi-Fi 抖动、进程被杀后手动重发。

## 7. 下一步（如果要继续）

1. **manifest 落盘**：`store.FileRepo` 已有表结构，缺写入与读取的调用点。
2. **`RESUME_REQ`**：接收端主动告知 `session_id`，发送端据此重建 OFFER。
3. **位图持久化**：现在位图只在内存与 part 长度里，跨重启只能靠「长度对齐」推断。
   落盘后可以精确到块，而不是「前缀连续」这一保守假设。
4. **过期清理**：`CleanupParts` 已存在（`recv --cleanup-age`），但只清 part，
   不清 store 里的 session 记录——因为记录还没写。
