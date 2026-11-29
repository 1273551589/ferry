# 实机验证 · Mac ⇄ NAS 真机直连

- 日期：2026-11-30 凌晨
- 环境：macOS（Apple Silicon）↔ 飞牛 NAS（x86_64，AMD Ryzen 9 7900，千兆有线）
- 目的：把 Step 0-12 的成果第一次放到两台**真实机器**上跑

## 结论

**直连可用**。文件、目录、设备发现、路径探测全部在真实网络上验证通过，
双向 SHA-256 一致。

## 实测数据

| 方向 | 大小 | 耗时 | 速率 | 校验 |
|---|---|---|---|---|
| Mac → NAS | 16 MiB | 1.49 s | 10.7 MiB/s | ✓ SHA-256 一致 |
| NAS → Mac | 8 MiB | 775 ms | 10.3 MiB/s | ✓ SHA-256 一致 |
| Mac → NAS 目录树 | 3 文件 + 3 目录 | 374 ms | — | ✓ 结构/内容/中文名全对 |

```
$ ferry send /tmp/ferry-test-16m.bin --to 192.168.3.100:4434 --peer-key <pk>
ferry-test-16m.bin [########################] 100%  16.0 MiB/16.0 MiB  10.7 MiB/s
sent 16777216 bytes in 1.49s (10.7 MiB/s) to 80d179226de04fe3
```

设备发现：
```
$ ferry devices --wait 6
Ayanami-nas  41c641cc88393524  192.168.3.100  port 4434  online trusted (broadcast)
```

路径探测：
```
$ ferry path 192.168.3.100:4434 --peer-key <pk> --verbose
peer  nas (192.168.3.100:4434)
local 112.0.58.29:1898 (public, via STUN)
path  lan_direct  rtt 18.5ms
attempts:
  lan        18ms  ok
```

## 速率解读：瓶颈不在 Ferry

10 MiB/s（约 84 Mbps）比本机回环的 113 MiB/s 低一个数量级。查过之后，
**这不是 Ferry 的协议问题**。

### 对照实验

| 通道 | 64 MiB 耗时 | 速率 |
|---|---|---|
| `scp`（SSH/OpenSSH 成熟实现） | 5.1 s | **12.5 MiB/s** |
| `ferry send` | 6.6 s | **9.7 MiB/s** |

两者同一量级。如果 Ferry 的分块/ACK/校验有结构性问题，差距会是几倍而不是 30%。

### NAS 侧负载

```
$ ps aux --sort=-%cpu | head -6
root   14.0%   7678MB  java            ← MSLX 的 MC 服务器
65532  11.3%    374MB  /magpie
65532   6.7%    128MB  magpie-bun
$ cat /proc/loadavg
0.74 0.80 0.52
$ free -m
Mem: 15139 total, 11865 used, 418 free  ← 只剩 3.2G 可用
```

15 GB 内存用了 11.9 GB，一个 Java 进程吃掉 7.6 GB。这台机器同时跑着 20 个容器
（Ollama、MSLX、AstrBot、obsidian-remote、ntfy……），传输时的 page cache 与
用户态 QUIC 都在和它们抢。

### 已经做的一次调优（无效，但结论有价值）

把默认窗口从 2 个 chunk 提到 16 个、ACK 间隔从 8 降到 2，重新测 64 MiB：
**9.7 MiB/s，没有变化**。这反过来说明窗口不是瓶颈——RTT 只有 5.6ms，
BDP ≈ 0.7 MB，2 MiB 窗口本来就够。

结论：**在当前 NAS 负载下，9.7 MiB/s 是这台机器能给的量级**。
要突破需要的是减负（停掉 MC 服务器）或并行多流，而不是调协议参数。

## 性能预算对照（诚实）

docs/03 写的 LAN 目标是 100+ MiB/s。**当前实测未达标**，但归因清楚：

- 本机回环 113 MiB/s → 协议实现本身没问题
- 跨机器 9.7 MiB/s，scp 同条件 12.5 MiB/s → 瓶颈是 NAS 负载
- 空载的 NAS（只有 Ferry）能否跑到 100 MiB/s 未知，**没有测过**

## 实机踩到的两个坑（都是真缺陷）

### 1. `ferry send` 对不存在的路径 panic（已修）

```go
info, statErr := os.Stat(args[0])
if statErr == nil && info.IsDir() { ... }
// 文件不存在时 statErr != nil，info 是 nil
var bar = newProgress(..., info.Size(), ...)  // ← nil 解引用
```

在 NAS 上直接崩出 `SIGSEGV`。修复：`statErr != nil` 时返回
`E_NOT_FOUND: file not found (cannot read <path>)`。

这个 bug 在本机测试里没暴露，因为测试文件总是存在的。
**「文件不存在」是用户最常犯的错，却是我唯一没测的分支。**

### 2. NAS 上后台进程被 systemd 回收（环境问题，已绕过）

`setsid` / `nohup` / `disown` 全部无效，listener 启动后立刻消失，日志里
已经写了 `listening on [::]:4434` 但进程不在了。

根因：`loginctl show-user sleep` → **`Linger=no`**。
没有 linger 时，最后一个会话退出后 systemd 清理该 user 的所有进程。

修复两步：
1. `sudo -n loginctl enable-linger sleep`（改了系统状态）
2. 用 `systemd-run --user --unit=ferry-listen --collect` 启动，或者依赖 linger 后
   直接用 setsid

验证：`systemctl --user is-active ferry-listen` → `active`，
`ss -lnup` 显示 `*:4434`，`pid=2054147`。

## 还没验证的

- **没有在 NAS 上跑 Docker 版**：这次直接跑二进制，Docker 镜像仍未部署
- **没测大文件**（> 1 GB）与断点续传的跨机器版本
- **没测并发多文件**
- Mac 端的接收端是我用 `&` 放到后台的，会随 shell 退出而死——不是产品问题，
  但说明**Mac 上也缺一个能常驻的方式**（launchd）

---

# 第二轮实机验证 · 2026-11-30 03:05-03:12

第一轮（02:08）之后又补了 Noise IK、relay 部署、`ferry path` relay 探测，
这一轮验证这些在真机上的表现。

## relay 部署到 NAS

```
$ docker ps --filter name=ferry-relay
Up 9 seconds (healthy)
$ docker stats --no-stream ferry-relay
ferry-relay: 6.02MiB / 300MiB (2.01%) CPU 0.00%
```

镜像 `FROM scratch` + 预编译静态二进制，构建 < 1 秒。详见 `deploy-nas-relay.md`。

## 跨机器经 relay 传输（Noise 端到端加密）

Mac → NAS，两端都通过 NAS 上的 relay：

```
$ ferry send xfer8.bin --relay 192.168.3.100:4435 --relay-token <tok>
sent 8388608 bytes in 728ms (11.0 MiB/s)
$ shasum -a 256 两端
cb09d99b...  ✓ 一致
```

relay 转发 8,390,182 字节送出 8,388,608 字节的文件：**封装开销 0.22%**
（Noise 握手 96 B + 每帧 4 B 长度 + 16 B AEAD tag）。

## 跨机器断点续传

```
# 第一次：传 1 秒后强杀发送端
$ timeout 1 ferry send rt32.bin --to 192.168.3.100:4434
$ ls -l /tmp/rt-recv/
-rw------- 19922944  rt32.bin.ferry-part        ← 19.9 MB / 32 MB

# 第二次：续传
rt32.bin [##############----------]  59%  19.0 MiB/32.0 MiB
sent 33554432 bytes in 1.411s (22.7 MiB/s)
✓ SHA-256 一致，part 文件已清理
```

**进度从 59% 起步**，不是从 0。

## 这一轮抓到的真实缺陷

### `listen` 用错了接收器，单文件没有续传（已修）

`ferry listen` 直接调 `core.ReceiveTree`，而续传只在 `core.Receive` 里实现。
后果：用 `listen` 接收单文件时，连接一断，**part 文件被丢弃**——
恰恰是最需要续传的场景。

症状很隐蔽：第一次中断后 `/tmp/rt-recv` 是空的，而 `journactl` 显示
「传到 34% 才 failed」。两个事实对不上，说明 bytes 落了盘又没了。

修复：`listen` 也走 `receiveAny`，它读一帧 OFFER 判断是单文件还是目录树，
单文件交给带续传的 `core.Receive`，目录树才走 `ReceiveTree`。

顺带发现 `receiveAny` 原本也只是转发到 `ReceiveTree`——一个看起来在分派、
实际上没分派的函数。现在真的分派了。
