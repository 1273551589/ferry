# Phase 8 验收报告 · 设备发现

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 8
- 权威：`docs/02-协议规范.md` §7.1（mDNS）、§7.2（UDP 广播）
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/discovery/broadcast.go` | §7.2 探测/应答、`Broadcaster`（探测端）、`ListenResponder`（应答端） |
| `internal/discovery/mdns.go` | 手写 DNS 报文：PTR/SRV/TXT/A 编解码、压缩指针解析 |
| `internal/discovery/registry.go` | 按 device id 合并、mDNS 地址优先、存活判定 |
| `internal/discovery/socket_unix.go` | `SO_REUSEADDR` / `SO_BROADCAST` / `SO_REUSEPORT` |
| `cmd/ferry` | `ferry devices [--wait N] [--json]`，`recv` 自动应答探测 |

## 2. 实测：真机两进程互相发现

```bash
$ ferry recv --listen 0.0.0.0:14478 --into ~/dst &
$ ferry devices --wait 5
AyanamiMacBook-Pro.local  0f2e909da49edffd  192.168.3.148  port 14478  online trusted (broadcast)
```

`trusted` 是从信任文件读出来的，不是从公告里相信的。

跨设备探针（用 python 模拟另一台机器）：
```
255.255.255.255 -> reply from ('192.168.3.148', 14467) 57 bytes
192.168.3.255   -> reply from ('192.168.3.148', 14467) 57 bytes
```

```
$ go test ./internal/discovery/ -v
--- PASS: TestBroadcastDiscoveryRealSockets (0.08s)
        replied with peer-b:4435 in 39 bytes
--- PASS: TestBroadcastProbeReceivesDevice (0.04s)
        probe discovered peer-c at 192.168.3.148:4440
--- PASS: TestDiscoveryLatency (0.19s)
        answered in 190ms (reply jitter is up to 200ms)
--- PASS: TestMDNSRoundTrip / TestMDNSParserRejectsLoops
--- PASS: TestRegistryMergesByID / TestRegistryKeepsBestAddress / TestLiveness
ok  github.com/sleep/ferry/internal/discovery
```

**190 毫秒**发现，远低于 2 秒预算。

## 3. 审核中修掉的真实缺陷

### 3.1 DNS 记录头写成了 10 字节（已修）

`addPTR` / `addSRV` / `addTXT` 都用了 `[10]byte` 写 `type(2) + class(2) + ttl(4)`，
多出的 2 字节被当场填成 0，于是 rdata 长度字段跑到错误的位置。
自测的 `TestMDNSRoundTrip` 一跑就报 `E_FRAME`。
修复：头部固定 8 字节，rdata 长度单独回填。

### 3.2 探测报文用精确匹配（已修）

`bytes.Equal(pkt, BroadQuest)` 只接受恰好 7 字节的探测，
但协议规定探测可以带 device id（我们自己的 `Probe()` 就带 8 字节）。
结果：**自己发的探测，别的设备一个都收不到**。
修复：改成前缀匹配。

### 3.3 探测方和应答方抢同一个端口（已修，架构问题）

原实现让每个进程都 bind `4436/udp` 并同时收发。两个 Ferry 进程在同一台机器上时，
`SO_REUSEPORT` 会把数据包**分流**给其中一个而不是各收一份——
于是 `ferry devices` 发出去的探测被 `ferry recv` 收走了，自己永远收不到应答。

这个问题在单进程测试里完全看不出来，因为单进程既发也收。

修复：拆成两个角色。
- **应答端** `ListenResponder(4436)`：绑定众所周知的端口，回答探测。
- **探测端** `ListenBroadcast(target)`：绑定**临时端口**，把探测发到 4436。
  应答会回到探测端的临时端口，不需要抢端口。

这样一台机器上跑几个 Ferry 都不会互相干扰。

### 3.4 `255.255.255.255` 在某些栈上收不到（已修）

macOS 上只发 `255.255.255.255` 时探测会静默丢弃。
修复：同时发**子网定向广播**（`192.168.3.255` 之类），从各网卡的掩码算出来。
两种都发，重复的应答按 device id 去重，代价可以忽略。

## 4. 设计说明：两套机制为什么都要

某些企业 AP 屏蔽组播，允许广播；另一些反过来。两个都试，谁通用谁。
合并按 **device id**（由公钥推导，稳定），地址优先取 mDNS 的——
广播应答里的源地址在有 NAT 的家庭网络里不一定是回程可达的地址。

## 5. 已知边界

- **mDNS 没有完整实现**。只做 PTR/SRV/TXT/A 的查询与应答，不做：
  - AAAA（IPv6）
  - 已知答案抑制（known-answer suppression）
  - 主动 goodbye 包（设备下线时不发 TTL=0）
  这三项都不影响发现，只影响网络上的礼数。手写 DNS 的取舍是：可审计 > 完整。
- **`ferry devices` 在本机多进程时仍可能漏掉同机进程**（mDNS 组播的 SO_REUSEPORT
  分流特性）。跨机器没有这个问题。
- **不做中继名册**（§7.3），跨网发现属于 Step 11/12。
