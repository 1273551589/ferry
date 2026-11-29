# Ferry Relay（NAS 上的中继）

跑在 NAS 上，给两个互相看不见的设备转发**端到端加密**的字节流。

## 现状（2026-11-30 实测部署）

- 容器 `ferry-relay`，`network_mode: host`，`read_only: true`
- 入口：UDP **4435**（relay 流量）、TCP **127.0.0.1:4437**（healthz/metrics，只回环）
- 内存：**6.02 MiB**（mem_limit 300m，GOMEMLIMIT 200MiB）
- 镜像 `ferry-relay:local`，`FROM scratch` + 静态二进制，构建 < 1 秒

## 数据位置

- 部署目录：`/vol2/1000/docker/ferry-relay/`
  - `ferry-relay`（8.6 MB 静态二进制）
  - `Dockerfile`（`FROM scratch`，只 COPY 二进制）
  - `compose.yml`
  - `.env`（`FERRY_RELAY_SECRET`，600 权限）
- 凭据副本：`~/Desktop/AI/nas/ferry-relay/CREDENTIALS.txt`（600）

## 常用命令

```bash
# 状态
sudo -n docker ps --filter name=ferry-relay
curl -s 127.0.0.1:4437/healthz
curl -s 127.0.0.1:4437/metrics

# 签发客户端 token（在 NAS 上，或任何有 secret 的地方）
FERRY_RELAY_SECRET=$(grep SECRET /vol2/1000/docker/ferry-relay/.env|cut -d= -f2) \
  /tmp/ferry-relay issue --label mac

# 调试配对问题（打印两边 session hint）
sudo -n docker compose down
FERRY_RELAY_DEBUG=1 ... up
```

## 实测数据（2026-11-30 03:06）

| 项 | 值 |
|---|---|
| Mac → NAS 经 relay | 8 MiB / 728 ms / **11.0 MiB/s** |
| SHA-256 | 一致 |
| relay 转发字节 | 8,390,182（比文件多 18,326 ≈ **0.22% 封装开销**） |
| 容器内存 | 6.02 MiB |
| 镜像构建 | < 1 秒（无 Go 工具链） |

## 零知识边界（诚实版）

relay **读不到**：内容、文件名、帧类型、真实 device id
relay **能知道**：每帧字节数（长度前缀在密文外）、两个 session_hint 配对了、会话时长

这是流式加密的固有取舍，不是实现疏忽。

## ⚠️ 部署时踩到的坑

1. **不要用 `golang:alpine` 构建**：NAS 的 `docker.fnnas.com` 镜像源对 build 拉
   golang 基础镜像会 401。改成在 Mac 上交叉编译静态二进制、`FROM scratch` 只 COPY，
   构建 < 1 秒且不依赖任何镜像源。
2. **scp 过来的文件权限是 `----------`**：需要手动 `chmod 755 ferry-relay`。
3. **NAS 上后台进程会被 systemd 回收**（`Linger` 已开，但 `setsid` 仍不稳），
   用 `systemd-run --user --unit=xxx --collect` 或直接跑 Docker。
