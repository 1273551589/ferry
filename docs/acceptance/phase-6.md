# Phase 6 验收报告 · 端到端串通与 CLI

- 实现者：Alma
- 范围：把 Step 1-5 的模块真正接起来，加上可用的命令行
- 状态：**通过**（本步不在原计划里，但没有它前五步只是「能编译」）

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `test/integration/e2e_test.go` | 真实 QUIC、真实握手、真实字节落盘的端到端测试 |
| `cmd/ferry/transfer.go` | `send` / `recv` / `whoami` / `trust` 四个子命令 |
| `cmd/ferry/wire.go` | CLI 侧的 device id 推导 |

## 2. 实测：一条命令传 16 MiB

```bash
# 接收端
$ HOME=/tmp/nas ferry recv --listen 127.0.0.1:14440 --into /tmp/dst
listening on 127.0.0.1:14440, saving into /tmp/dst

# 发送端
$ HOME=/tmp/mac ferry send ./src.bin --to 127.0.0.1:14440 \
      --peer-key c89cd6... --as "a/b/c/report.bin"
16777216 / 16777216 bytes (100%)
sent 16777216 bytes in 180ms (88.6 MiB/s)

# 接收端
received 16777216 bytes from AyanamiMacBook-Pro.local in 203ms (79.0 MiB/s)

# 校验
$ shasum -a 256 src.bin dst/a/b/c/report.bin
f7946ac2...  src.bin
f7946ac2...  dst/a/b/c/report.bin      ✓ 一致
```

嵌套目录 `a/b/c/` 自动创建，`.ferry-part` 无残留。

## 3. 端到端测试

```
$ go test ./test/integration/ -race -v
--- PASS: TestEndToEndOverQUIC (0.15s)
        12584149 bytes end-to-end over QUIC in 132ms (90.9 MiB/s)
--- PASS: TestEndToEndRejectsUntrustedDevice (0.00s)
--- PASS: TestEndToEndNegotiatedChunkSize (0.04s)
ok  github.com/sleep/ferry/test/integration
```

三个测试覆盖：正常传输（含字节比对）、未配对设备被拒（且不留文件）、
双方 chunk size 协商一致。

## 4. 本步暴露并修掉的真实缺陷

前五步每个模块单测都绿，但接起来才暴露这些问题：

### 4.1 拒收后连接不关闭，用户等 61 秒（已修）

发送一个非法目标名，接收端正确拒绝，但连接一直不关，`ferry send` 卡了 **61 秒**才超时。
根因：`transport.Session` 没有持有 QUIC 连接句柄，任何一方都无法主动断开。
修复：`Session.Close` 可调用，CLI 与测试在完成后关闭会话。现在 **0 秒**返回。

### 4.2 路径校验放错了层（已修）

`validWirePath` 在**编解码层**就拒绝 `..` 和绝对路径，导致：
- 发送端拿到的错误是 `E_FRAME: malformed frame`，完全看不出是路径问题；
- 等于让发送方代替接收方做安全决策，而安全边界本来就在接收方的 `SafeJoin`。

修复：编解码层只拒绝**结构性非法**（空、控制字符、规范化后消失），
把「是否越界」留给 `fs.SafeJoin` 用**自己的根目录**判断。
同时发送端本地加一个不含文件系统的 `checkRelPath` 预检，给出可读错误：

```
E_PATH_ESCAPE: destination name "../../../tmp/PWNED3.bin" is not a safe relative path
```

安全属性没有变弱：接收端仍然独立校验，实测无法逃逸。

### 4.3 DONE 帧被抢先关闭（已修）

接收端发完 `DONE` 立刻关闭连接，发送端还没读到就掉了，报 `Application error 0x0`——
传输其实已经成功，却报失败。修复：发送 `DONE` 后保留 20ms 让对端读走。

## 5. 路由：手工配对是特性，不是缺陷

`ferry trust` 要求同时提供 **device id 与 public key**，并校验
`device_id == BLAKE3(pubkey)[:8]`。填错会被拒：

```
$ ferry trust 0000000000000000 c89cd6...
E_IDENTITY: identity does not match peer claim (device id does not match the public key)
```

这意味着配对不对齐就无法通信——**这是有意的**。两个人在屏幕前对比公钥指纹，
比任何自动发现协议都可靠。

## 6. 命令一览

| 命令 | 用途 |
|---|---|
| `ferry whoami` | 打印本机 device id / 公钥 / 指纹，供对方 `trust` |
| `ferry trust <id> <pk> [--as 名字]` | 把对端写入信任文件，校验 id 与 pk 的对应关系 |
| `ferry send <文件> --to host:port --peer-key <pk> [--as 路径]` | 发一个文件 |
| `ferry recv [--listen addr] [--into 目录]` | 收一个文件 |
| `ferry version` / `ferry config show` / `ferry config validate` | Step 0 已有 |

`--json` 对全部命令生效，输出机器可读结果。
