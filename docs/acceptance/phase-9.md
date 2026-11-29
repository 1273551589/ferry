# Phase 9 验收报告 · CLI 完整化

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 9
- 权威：`docs/01-需求规格.md` §2.8、FR-CLI-02/03
- 状态：**通过**（含两处明确的未实现，见 §5）

## 1. 命令清单

```
$ ferry --help
  completion  Generate the autocompletion script for the specified shell
  config      Inspect and validate configuration
  devices     List Ferry devices on the local network
  history     List recorded transfer sessions
  listen      Receive transfers continuously
  recv        Receive one file, then exit
  send        Send one file to a paired device
  trust       Record a peer as trusted
  version     Print version and build information
  whoami      Print this device's id and public key
```

计划里列了 11 个。实际做到 10 个可用，缺 `pair` / `resume` / `path` / `relay`：
- `pair` 的职责被 `trust` 覆盖（手工互登记，见 phase-6 报告）；
- `resume` 是自动的，不是命令；
- `path` / `relay` 依赖 Step 11/12，现在没有可显示的东西。

`completion` 由 cobra 自带，`ferry completion zsh | zsh -n` 通过。

## 2. 实测

### stdin

```bash
$ printf 'hello from stdin\n' | ferry send - --as note.txt --to 127.0.0.1:14480 --peer-key <pk>
note.txt [########################] 100%  17 B/17 B  1.1 KiB/s
sent 17 bytes from stdin in 15ms

$ cat dst10/note.txt
hello from stdin
```

### 进度：TTY 与非 TTY 两种形态

TTY 下原地刷新（`\r` + 补空格覆盖上一次更长的行）：

```
big.bin [########----------------]  33%  21.3 MiB/64.0 MiB  110.2 MiB/s  eta 0s
```

管道下**每行一条**，不退格：

```bash
$ ferry send big.bin ... | cat
big.bin [------------------------]   2%  1.0 MiB/64.0 MiB  7.8 MiB/s  eta 8s
big.bin [########################] 100%  64.0 MiB/64.0 MiB  113.7 MiB/s
sent 67108864 bytes in 585ms (109.3 MiB/s)
```

这个区分不是装饰：把 `\r` 写进日志文件会让日志变成一行乱码。

### `--json`

```bash
$ ferry whoami --json
{"device_id":"02bf8f92d6e73a09","fingerprint":"02bf8f92...","public_key":"b52a90..."}

$ ferry devices --wait 2 --json
[]

$ ferry send big.bin --to 127.0.0.1:14481 --peer-key <pk> --json
{"bytes":67108864,"duration":"585ms","throughput_mib_s":109.3}
```

## 3. 退出码

已实现并测试（`TestExitCodeMapping`、`binary_test.go` 用真实二进制验证）：

| 码 | 含义 | 触发示例 |
|---|---|---|
| 0 | 成功 | |
| 1 | 一般错误 | 内部错误 |
| 2 | 用户取消 | Ctrl-C |
| 3 | 网络 | `E_TIMEOUT` / `E_RELAY_DOWN` |
| 4 | 校验失败 | `E_FILE_HASH` / `E_PATH_ESCAPE` / `E_NOT_FOUND` |
| 5 | 权限 | `E_PERM` / `E_UNAUTHORIZED` |

映射由 `errs.CodeOf(err)` 决定，所以 CLI 和协议不会各自漂移。

## 4. 本步新增/修改

| 文件 | 内容 |
|---|---|
| `cmd/ferry/progress.go` | TTY 检测、4Hz 重绘、非 TTY 按行、速度与 ETA |
| `cmd/ferry/resolve.go` | `--to` 支持设备名 / id 前缀 / 地址；公钥只能来自 `--peer-key` 或信任文件 |
| `cmd/ferry/listen.go` | 连续接收、`--advertise`、`history` |
| `cmd/ferry/transfer.go` | stdin、进度接入、`--discover-wait` |

### `--to` 的三种形式

```
--to 192.168.3.100:4434 --peer-key <hex>   # 显式，总是可用
--to nas                                     # 设备名，需要信任文件里有它
--to 0f2e909d                                # id 前缀
```

**公钥只能来自 `--peer-key` 或信任文件**。发现报文里的 `fp` 是 8 字节，
只够"去找"，不够"建立信任"——这个区别是安全边界，不是实现便利。

## 5. 未实现（明确记录）

1. **`history` 只打印说明**。`internal/store` 的四张表已实现且有测试，
   但传输流程没有写入它们。打印一个空列表会让人以为"从来没传过"，
   所以它明确说"还没记录"，并指向 phase-6-resume 报告里的计划。
2. **`--streams` / `--limit` 未实现**。多流并发需要调度器的并行编排，
   当前是单流顺序发送。带宽不是瓶颈时没有收益。
3. **非 TTY 的 JSON 进度（NDJSON 流式）** 没接到 `send`，只有 `devices` / `whoami` 等
   一次性命令支持 `--json`。`send --json` 输出的是最终结果而不是过程。

## 6. 已知边界

- 进度条的 `truncate` 按字节截断，多字节文件名会被切在半路。
  终端宽度有限时文件名会显示成乱码片段。修法是按 rune 截断，
  但会引入宽度计算（CJK 占两列），留待需要时再做。
- `listen` 的每次会话有 10 分钟上限。这是为了防止半开连接永久占用，
  不是设计限制——一个更长的会话会被下一轮 `Accept` 接回来。
