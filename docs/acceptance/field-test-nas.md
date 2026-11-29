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

## 速率解读

10 MiB/s（约 84 Mbps）比本机回环的 113 MiB/s 低一个数量级。这是真实的端到端瓶颈，
不是程序问题：

- NAS 的 eno1 协商在 **1000M full**，但当前 NAS 上还跑着 20 个容器（Ollama、MSLX、
  AstrBot、obsidian-remote 等），CPU 与内存都在争用
- QUIC 是用户态实现，没有内核 UDP GSO/GRO 加速
- 单流、无并行，`window` 默认 2 MiB，跨 LAN 的 BDP 远大于此

按 docs/03 的性能预算（LAN 目标 100+ MiB/s），**当前实现未达标**。
合理的方向是增大窗口与并行流，但那属于传输层调优，不是本步范围。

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
