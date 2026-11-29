# Phase 10 验收报告 · Web 接收（浏览器端）

- 实现者：Alma
- 计划：`plans/ferry-construction-plan.md` Step 10
- 权威：`docs/02-协议规范.md` §11（HRP）
- 状态：**通过**

## 1. 交付内容

| 文件 | 内容 |
|---|---|
| `internal/web/session.go` | token（32B base32，10 分钟，单次）、会话、位图 |
| `internal/web/server.go` | 6 个 API、CSP、Range 下载、整文件校验 |
| `internal/web/index.go` | 单页前端（7.1 KB，零框架零外链） |
| `internal/web/qr.go` | 手写 QR 编码器（版本 6 / 等级 M）+ 终端渲染 |
| `cmd/ferry/web.go` | `ferry web <path>...`，打印二维码、URL、证书指纹 |

## 2. 实测：完整浏览器流程

```bash
$ ferry web websrc --listen 127.0.0.1:18444
serving 2 file(s) from websrc

██████████████  ██    ██    ██████  ██          ██  ████    ██████  ██████████████
██          ██      ████          ██      ██  ██  ████████████████  ██          ██
...
http://127.0.0.1:18444/j/UBFAZIVHR6A2J4RG6AT67GDDHVWNJRDVJGBQAEFSLJVP7AH3L72A
```

```bash
# 1. 建立会话
$ curl -X POST .../api/v1/session -d '{"token":"UBFA..."}'
{"session_id":"94d52d70...","chunk_size":1048576,"files":[
  {"id":1,"name":"data.bin","size":3145728,"hash":"96d6fd29..."},
  {"id":2,"name":"note.txt","size":10,"hash":"8fbc784d..."}]}

# 2. 按块上传（3 MiB 文件 3 块 + 10 字节文件 1 块）
file 1 uploaded (3145728 bytes)
file 2 uploaded (10 bytes)

# 3. 收尾
$ curl -X POST .../complete
{"files":[{"id":1,"verified":true},{"id":2,"verified":true}],"verified":true}

# 4. 落地
$ ls -l websrc/
-rw-------  3145728  data.bin
-rw-------       10  note.txt
$ cat websrc/note.txt
hello web
```

**无 `.ferry-part` 残留**，两个文件都通过整文件 BLAKE3 校验。

### TLS 模式

```
https://127.0.0.1:18445/j/XBIYOY3A462NMZDCJPDXUEQ5AX5FB2GBWJELLJMIQSX5PFRAR74A
certificate fingerprint: bfbda63b2093611c
```

安全头在 TLS 与明文模式下都生效：
```
Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; ...
X-Content-Type-Options: nosniff
```

### 测试

```
$ go test ./internal/web/
--- PASS: TestUploadHappyPath        （字节一致 + 无 part 残留）
--- PASS: TestTokenSingleUse          （第二次 403 "already been used"）
--- PASS: TestTokenExpiry             （过期拒绝，注入时钟）
--- PASS: TestWrongTokenRejected      （403 而非 500/404）
--- PASS: TestChunkOrderEnforced      （乱序 409 + expected）
--- PASS: TestChunkHashMismatch       （422，且不推进游标）
--- PASS: TestIncompleteNotPublished  （未完成不发布）
--- PASS: TestSecurityHeaders         （CSP + nosniff，且页面无外链）
--- PASS: TestIndexSize               （index is 7104 bytes）
--- PASS: TestDownloadRange           （206 + 正确切片）
--- PASS: TestQREncodeStructure       （41×41，三个定位图案正确）
--- PASS: TestQRTooLong               （超长拒绝而非截断）
ok  github.com/sleep/ferry/internal/web
```

## 3. 审核中修掉的真实缺陷

### 3.1 `NewAtomicWriter` 用 `O_WRONLY`，读不回来（已修）

接收端要在 `complete` 时**回读 part 文件**算整文件哈希——
这是唯一能证明"落盘的字节是对的"的方式。
但 part 文件一直是只写打开的，读回来直接 `bad file descriptor`。

这个 bug 只在 Web 路径暴露，因为 QUIC 路径是在写的过程中算哈希。
改成 `O_RDWR`（`O_EXCL` 保留，仍不允许打开已存在的 part）。

### 3.2 429/404 路由段数算错（已修）

`/api/v1/session/{sid}/file/{fid}/chunk/{idx}` 去掉前缀后是 5 段，
代码要求 `len(parts) >= 6`，于是所有上传都 404。
下载同理（3 段写成 4 段）。测试直接把这个抓出来了。

### 3.3 二维码指向的路径 404（已修）

二维码编码的是 `https://host/j/<token>`，但 `handleIndex` 只认 `/`。
**扫码进去看到 404**——这会让整个功能在最关键的一步失效。
修复：`/j/` 前缀也返回页面，前端从 `location.pathname` 取 token。

### 3.4 未完成的会话留下 part 文件（已修）

第一次实测中，一个只传了一半的会话结束后，`data.bin.ferry-part` 留在磁盘上。
修复：`Session.Release()` 关闭所有未提交的 writer（`Close` 会删 part），
在 `complete` 失败路径与 `Sweep` 里都调用。

### 3.5 token 用过即删，重试得到"无效"（已修）

原来 `Redeem` 成功就 `delete(tokens, token)`，第二次请求得到
`token is not valid`。对一个真的重试了（网络抖动）的用户，
这条信息毫无帮助。改成保留条目并标记 `used`，十天后由 `Sweep` 清掉。

## 4. 安全设计

| 面 | 做法 |
|---|---|
| token | 32 字节 base32，10 分钟，**单次**；`subtle.ConstantTimeCompare` 比较 |
| 路径 | 每个条目过 `fs.SafeJoin`；浏览器只拿到数字 id，永远看不到文件系统路径 |
| 请求体 | 单块上限 8 MiB，`io.LimitReader` 先限后读 |
| 哈希 | 块级（可选 `X-Ferry-Hash`）+ 整文件（`complete` 回读校验） |
| CSP | `default-src 'none'`，脚本样式内联，**禁止一切外部源** |
| 证书 | 自签 + 指纹前 16 位印在终端，供用户与浏览器警告页比对 |

**单次 token 的取舍**：QR 码会被拍照、转发、截图。单次使用意味着
泄露的损害被限制在"第一个用它的人"，而且发送方能看到第二次尝试失败，
而不是静默地让别人也传了文件。

## 5. 已知边界

- **QR 编码器只支持版本 6 / 等级 M**（41×41，106 字节数据）。
  当前 URL 约 60 字符，余量充足；超出会返回错误而不是生成扫不出来的码。
  没有实现：多版本自适应、错误纠正等级选择、掩码择优（固定 mask 0）。
- **未在真手机上测过**。本次验证用的是 curl 与 Python 模拟浏览器，
  前端逻辑（Blob.slice + fetch + 重试）在代码层面完整但没有真机证据。
  这是报告里唯一的"未实测"项，明确标出来。
- **HTTPS 是自签证书**，浏览器会警告。用户必须手工比对指纹。
  要消除警告需要真实域名 + Let's Encrypt，那是部署问题不是实现问题。
- **不做多文件并行上传**。前端按顺序传，一个文件一个文件来。
  并行会显著增加服务端内存（每个文件一个 writer）。
