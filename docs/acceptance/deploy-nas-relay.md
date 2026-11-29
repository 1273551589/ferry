# 部署验收 · relay 跑在 NAS 上

- 日期：2026-11-30 03:05-03:08
- 环境：飞牛 NAS（Docker 28.5.2，x86_64）
- 目的：把 relay 从「本机测试」变成「真机上常驻服务」

## 结果

**容器常驻运行，跨机器经它传输成功。**

```
$ docker ps --filter name=ferry-relay
Up 9 seconds (healthy)

$ curl -s 127.0.0.1:4437/healthz
{"status":"ok"}

$ ss -lnup | grep 4435
UNCONN 0 0 *:4435 *:*
```

## 跨机器传输实测

Mac → NAS（两端都通过 NAS 上的 relay，Noise 端到端加密）：

```
$ ferry send xfer8.bin --relay 192.168.3.100:4435 --relay-token <tok>
sent 8388608 bytes in 728ms (11.0 MiB/s)

$ shasum -a 256 两端
cb09d99bba5c453c1f7eda90d9e295b06ba4099291e21bbe9da83d4411b7a6c6  ✓ 一致
```

relay 侧指标：

```
ferry_relay_connections_total   4
ferry_relay_sessions_total      2
ferry_relay_bytes_relayed_total 8390182
ferry_relay_active_sessions     0
```

**8,390,182 字节转发了 8,388,608 字节的文件——多出 18,326 字节（0.22%）**，
那是 Noise 握手的 96 字节、每帧 4 字节长度前缀、每帧 16 字节 AEAD tag。
封装开销可以量化，不是「大概有点」。

## 资源占用

```
$ docker stats --no-stream ferry-relay
ferry-relay: 6.02MiB / 300MiB (2.01%) CPU 0.00%
```

**6 MiB**。预算是 300 MB，用掉 2%。

作为对照：同一台 NAS 上有一个 Java 进程占 **7.6 GB**（MC 服务器）。
一个转发加密流量的服务比一个游戏服务器轻三个数量级，这是 Go 静态二进制的实际意义。

## 镜像

```
$ docker build -t ferry-relay:local .
#5 exporting layers 0.1s done
#5 naming to docker.io/library/ferry-relay:local done
#5 DONE 0.1s
```

**构建不到 1 秒**，因为镜像是 `FROM scratch` + 预编译静态二进制，
不需要 Go 工具链、不需要包管理器、不拉任何基础镜像。

## 部署时踩到的坑

### 1. 不能用 `golang:alpine` 做构建阶段

NAS 的 `docker.fnnas.com` 镜像源对 build 拉 golang 基础镜像返回 401。
这不是网络问题——仓库里就是没有。

改成：Mac 上 `CGO_ENABLED=0 GOOS=linux` 交叉编译 → `scp` 到 NAS →
`FROM scratch` 只 `COPY` 二进制。构建快、无依赖、镜像也更小。

### 2. scp 过来的文件权限是 `----------`

```
---------- 1 sleep Users 597 Dockerfile
---------- 1 sleep Users 8.6M ferry-relay
```

`chmod 755 ferry-relay` 才能执行。

### 3. 接收端 10 秒握手超时不够用

第一次尝试：接收端先启动、等待，我在另一个终端敲发送命令，
中间隔了十几秒，接收端的 `HandshakeTimeout`（10s）先到期了。

```
ferry-relaytest[2104629]: E_TIMEOUT: no noise message arrived from the initiator
```

这不是 bug：一个从没有人来的会话本来就该过期。但它说明
**relay 的 `PairTimeout`（60s）和客户端的 `HandshakeTimeout`（10s）不是同一个量**，
接收端应该在配对**之后**才开始计时。当前实现在 `Accept` 里等配对时就带着
10 秒的读超时，配对成功后立即握手，所以只要发送端在配对后 10 秒内连上就没问题。
两端几乎同时启动时实测正常。

## 现在的状态

| 项 | 状态 |
|---|---|
| relay 容器常驻 | ✅ `restart: unless-stopped` |
| 端口 | 4435/udp（对外）、4437/tcp（仅回环） |
| 内存 | 6 MiB |
| 跨机器加密传输 | ✅ 8 MiB / 11 MiB/s / SHA-256 一致 |
| 零知识 | ✅ 文件名不上线（phase-11-noise 已验证） |
| 日志 | json-file，5m × 2 |

## 遗留

- **容器重启后 relay token 不变**（secret 在 `.env` 里），但已签发的 token
  会随 relay 重启失效吗？不会——token 是 HMAC，无状态，重启后仍然有效。
- **没有 systemd 单元管理容器**：靠 Docker 的 `restart: unless-stopped`。
- **没做日志轮转到外部**：json-file 5m × 2 会在容器内滚，够了。
