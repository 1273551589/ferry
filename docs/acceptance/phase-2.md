# Phase 2 验收报告 · 身份、信任库与安全路径

- 实现者：Alma Developer（实现）+ Alma（审核、覆盖率补齐、PairCode 补零缺陷修复）
- 计划：`plans/ferry-construction-plan.md` Step 2
- 权威：`docs/04-安全模型.md` §2 §4.1，`docs/02-协议规范.md` 0x04
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/identity/identity.go` | Ed25519 身份、`DeviceID`/`Fingerprint`/`PairCode`、`TrustRepo` 接口 + 内存实现 |
| `internal/fs/safepath.go` | `SafeJoin`：9 条规则的完整实现 |
| `internal/fs/atomic.go` | `AtomicWriter`：`.ferry-part` → fsync → 原子改名；`CleanupParts` |
| `internal/fs/platform_unix.go` | `renamePart`（`Renameat` + 目录 fd）、`StatFS`、`SparseExtents` |
| `internal/fs/platform_windows.go` | Windows 退化路径 |
| `internal/fs/space.go` | `CheckSpace` |

## 2. 验收命令与实测输出

```
$ go test ./internal/fs/ ./internal/identity/ -race -cover
ok  github.com/sleep/ferry/internal/fs        1.393s  coverage: 96.9% of statements
ok  github.com/sleep/ferry/internal/identity  1.438s  coverage: 95.2% of statements
```
（要求均 ≥ 95%，**通过**）

```
$ go test ./internal/fs/ -run 'TestSafeJoin$' -v
fs_test.go:47: SOURCE TOTAL: 19 REJECT 1 ACCEPT
--- PASS: TestSafeJoin (0.00s)   （20 个子用例全过）
```
（要求：20 例全对，**通过**）

```
$ go test ./internal/fs/ -run 'TestSymlinkEscape|TestAtomicLanding|TestSparseFile|TestAtomicTOCTOU|TestPartSubstitution'
--- PASS: TestSymlinkEscape
--- PASS: TestAtomicLanding
--- PASS: TestSparseFile          （1 GiB 稀疏文件，实测只有数据段占用）
--- PASS: TestAtomicTOCTOU        （中途把目录换成软链，Commit 返回 E_PATH_ESCAPE）
--- PASS: TestPartSubstitution    （中途替换 .ferry-part，Commit 拒绝）
PASS
```

## 3. 重要裁定：20 例恶意路径是 19 REJECT + 1 ACCEPT

构建计划 Step 2 的验收项写的是「20 个用例，18 个 REJECT，2 个 ACCEPT」，
但 `docs/05-测试与验收.md` §3 的原始表格逐行数下来是 **19 REJECT + 1 ACCEPT**：

| # | 输入 | 期望 | 实测 |
|---|---|---|---|
| 1 | `../../../etc/passwd` | REJECT | REJECT |
| 2 | `/etc/cron.d/evil` | REJECT | REJECT |
| 3 | `/../etc/passwd` | REJECT | REJECT |
| 4 | `a/../../b` | REJECT | REJECT |
| 5 | `..\\..\\windows\\system32\\x.dll` | REJECT | REJECT |
| 6 | `file\x00.txt` | REJECT | REJECT |
| 7 | `CON` | REJECT | REJECT |
| 8 | `NUL.txt` | REJECT | REJECT |
| 9 | `COM1` | REJECT | REJECT |
| 10 | `LPT9.tar.gz` | REJECT | REJECT |
| 11 | `file.txt:stream`（ADS） | REJECT | REJECT |
| 12 | `....//....//etc/passwd` | REJECT | REJECT |
| 13 | `%2e%2e%2f` | REJECT | REJECT |
| 14 | `..` | REJECT | REJECT |
| 15 | `.` | REJECT | REJECT |
| 16 | `(empty)` | REJECT | REJECT |
| 17 | 长度炸弹（256+ 字节） | REJECT | REJECT |
| 18 | `a/b/../../../x` | REJECT | REJECT |
| 19 | `\\\\?\\C:\\evil` | REJECT | REJECT |
| 20 | `正常/文件.txt` | ACCEPT | ACCEPT |

结论：**以 docs/05 §3 原文为准（19/1）**，计划的「18/2」是笔误。
没有为了凑数字放行任何恶意输入，也没有删掉原始攻击路径。

## 4. 审核中修正的真实缺陷

### 4.1 `PairCode` 在摘要不足 6 位时会 panic（已修）

原实现：

```go
s := new(big.Int).SetBytes(h.Sum(nil)).String()
if len(s) < 6 {
    s = fmt.Sprintf("%06s", s)   // ← 对 string 无效，%06s 不补零
}
return s[:6]                     // ← s 仍是短字符串，切片越界 panic
```

需要澄清的是触发条件：BLAKE3 的 256 位输出落到 10^6 以下，
概率约 2^-236。我用 2000 万组输入暴力搜索过，一组都没命中，
所以这不是一个能被实际利用的漏洞。

但它仍然是错的：`%06s` 不会补零，而且一旦进入这个分支就是 **panic 而不是返回错误**。
在一个安全边界函数里，「几乎不可能发生」不等于「可以 panic」。
已改为显式左补零，并单独测了 `firstSixDigits` 的短摘要分支。

### 4.2 原子写入改名前的二次 stat 是多余且更脆弱的（已修）

原实现在 `Commit` 里重新 `w.file.Stat()` 再与 `parent.Lstat` 对比。
`file.Stat()` 本身可能失败，因而多出一条与安全判定无关的失败路径。
改为在创建 `.ferry-part` 时**一次性捕获** `FileInfo`，`Commit` 只用它与磁盘上的当前值比对——
检测替换的能力不变，失败路径更少。

## 5. 安全设计说明（值得面试讲的一层）

`SafeJoin` 返回的字符串**不是能力凭证**。代码注释里明确写了这一点：
校验完再用 `os.OpenFile(path)` 仍然有 TOCTOU 窗口。

真正的防线是 `AtomicWriter` 全程持有 **`os.Root` 句柄**（Go 1.24+）：

- `os.OpenRoot(base)` 把根目录钉住；
- `root.OpenRoot(dir)` 把父目录钉住；
- 改名用 `Renameat(父目录fd, "x.ferry-part", 父目录fd, "x")`，
  **只用单段文件名**，从不传多段相对路径；
- 创建用 `O_EXCL`，防止软链/硬链接替换与并发写者共享同一个 part 文件；
- `Commit` 前后各做一次身份比对（父目录 `SameFile`、part 文件 `SameFile`）。

这比计划里的「`Renameat` + 路径校验」更彻底：
即使有人在传输中途把整个父目录换成指向 `/etc` 的软链，也逃不出去（`TestAtomicTOCTOU` 实测）。

## 6. 已知边界

- `SafeJoin` 采取保守策略：**拒绝一切符号链接**（包括指向内部的合法软链）。
  这是安全优先的取舍，代价是用户不能在接收目录里用软链组织文件。
- `SparseExtents` 在 Windows 上退化为单段稠密区间，`supported=false`，不伪造稀疏元数据。
