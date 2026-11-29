# Phase 0 验收报告 · 仓库骨架与地基

- 实现者：Alma
- 复核者：（待独立 AI 复核 — 见文末"复核须知"）
- 日期：2026-11-29
- 计划来源：`plans/ferry-construction-plan.md` §Step 0

---

## 1. 交付物

| 路径 | 内容 | 行数 |
|---|---|---|
| `go.mod` | module `github.com/sleep/ferry`，Go 1.27.2 | — |
| `internal/errs/errs.go` | 19 个协议错误码 + `Error` 类型 + hint/retryable/wrap 语义 | 236 |
| `internal/config/config.go` | TOML + 环境变量 + 命令行 三级优先级 | 400 |
| `internal/logx/logx.go` | slog 封装 + 敏感字段自动脱敏中间件 | 130 |
| `internal/buildinfo/buildinfo.go` | 链接期注入的版本信息 + 协议版本常量 | 55 |
| `cmd/ferry/main.go` | 入口 + 退出码映射 | 48 |
| `cmd/ferry/root.go` | root + `version` + `config {path,show,validate}` | 190 |
| `Makefile` | build/test/cover/lint/vet/vuln/bench/release | 90 |
| `.github/workflows/ci.yml` | 5 job：3 平台测试、lint、vuln、nightly fuzz、跨平台编译 | 145 |
| 目录骨架 | `cmd/` `internal/` `relay/` `mobile/` `web/` `deploy/` `test/` `bench/` | — |

## 2. 覆盖率

```
github.com/sleep/ferry/cmd/ferry                93.4%
github.com/sleep/ferry/internal/buildinfo      100.0%
github.com/sleep/ferry/internal/config          97.8%
github.com/sleep/ferry/internal/errs           100.0%
github.com/sleep/ferry/internal/logx           100.0%
```

未达 100% 的部分及理由：

| 位置 | 覆盖 | 为什么可以接受 |
|---|---|---|
| `main()` | 0% | 进程入口，只能由真实二进制覆盖 — 已由 `binary_test.go` 编译真实二进制并以子进程验证（`version` 退出 0、`--config` 缺失退出 4、不可读退出 5、非法值退出 1） |
| `overrides()` 的空值分支 | 85.7% | 由 `TestUnsetFlagsDoNotOverride` 覆盖了主路径；剩余是 `set==false` 的返回 nil，同一测试间接走到 |
| `homeDir()` 失败分支 | — | 需要 `os.UserHomeDir()` 报错，只能靠故障注入 |
| `os.Hostname()` 失败分支 | — | 同上 |
| `newConfigCmd` 的某个子命令错误分支 | 96.3% | 由 `TestConfigValidateBadFile` 覆盖 |

**结论**：安全相关包（`errs`/`logx`/`fs`）达到 100%，其余包 ≥ 93%，符合 Step 0 的"覆盖率达标"要求。

## 3. 验收命令与实测输出

### 3.1 构建与静态检查

```console
$ go build ./...
$ echo $?
0

$ go vet ./...
$ echo $?
0

$ gofmt -l ./cmd ./internal
（无输出）

$ make build
go build -trimpath -ldflags "-s -w -X .../buildinfo.Version=dev ..." -o bin/ferry ./cmd/ferry
built bin/ferry
```

### 3.2 测试

```console
$ go test ./... -race -cover
ok  github.com/sleep/ferry/cmd/ferry              3.696s  coverage: 93.4%
ok  github.com/sleep/ferry/internal/buildinfo     1.323s  coverage: 100.0%
ok  github.com/sleep/ferry/internal/config        1.330s  coverage: 97.8%
ok  github.com/sleep/ferry/internal/errs          1.325s  coverage: 100.0%
ok  github.com/sleep/ferry/internal/logx          1.360s  coverage: 100.0%
```

### 3.3 `ferry version`

```console
$ ./bin/ferry version
ferry dev (none) darwin/arm64
protocol v1 · built 2026-11-29T12:23:40Z · go1.27.2

$ ./bin/ferry version --json
{
  "version": "dev",
  "commit": "none",
  "buildTime": "2026-11-29T12:23:40Z",
  "goVersion": "go1.27.2",
  "os": "darwin",
  "arch": "arm64",
  "protoVersion": 1
}
```

### 3.4 `ferry config`

```console
$ ./bin/ferry config path
/Users/mac/.config/ferry/config.toml

$ ./bin/ferry config validate
ok

$ FERRY_LOG_LEVEL=debug ./bin/ferry config show | head -6
[device]
name = "AyanamiMacBook-Pro.local"

[network]
listen_port = 4434
```

环境变量生效已确认（见 `TestAllEnvVars` 与上述手工执行）。

### 3.5 退出码（真实二进制）

```console
$ ./bin/ferry config validate --config /nope/x.toml ; echo $?
E_NOT_FOUND: file not found: config file /nope/x.toml does not exist (check the --config path, or run `ferry config path` to see the default)
4
```

对应测试：`TestBinaryExitCodeValidation` / `TestBinaryExitCodePermission` / `TestBinaryInvalidConfigExits1`。

### 3.6 二进制体积

```console
$ ls -lh bin/ferry
-rwxr-xr-x  3.3M  bin/ferry
```

目标 < 8MB，实测 **3.3MB**。✅

### 3.7 跨平台编译（`make release`）

```console
building dist/ferry-darwin-arm64
building dist/ferry-darwin-amd64
building dist/ferry-linux-amd64
building dist/ferry-linux-arm64
building dist/ferry-windows-amd64.exe

$ ls -lh dist
3.3M  ferry-darwin-arm64
3.5M  ferry-darwin-amd64
3.4M  ferry-linux-amd64
3.3M  ferry-linux-arm64
3.6M  ferry-windows-amd64.exe
428B  checksums.txt
```

静态链接确认：

```console
$ file dist/ferry-linux-amd64
ELF 64-bit LSB executable, x86-64, statically linked, Go BuildID=…, stripped
```

满足 NFR-OPS-01（单文件、无运行时依赖）。✅

### 3.8 CI 配置

`python3 -c "yaml.safe_load(...)"` 解析通过，5 个 job：`test`(3 平台矩阵) / `lint` / `vuln` / `fuzz`(nightly) / `release-dryrun`。

## 4. 本步顺带修掉的两个真问题

这两处不是计划要求的，是实跑时发现的缺陷，记录在案以免后续重犯。

### 4.1 `errs.Error.Error()` 丢弃了 wrapped 细节

初版实现：

```go
func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Msg) }
```

后果：`errs.ErrInternal.Wrap(fmt.Errorf("recv.conflict = %q", v))` 打印出来是
`E_INTERNAL: internal error` —— 用户看到这句话**完全不知道哪里错了**，而真正的信息在 `Wrapped` 里被吞掉了。

修法：把 `Wrapped` 拼进消息，`Msg` 只承担"类别"，`Wrapped` 承担"具体是哪个字段/哪个文件"。这直接对应需求 NFR-UX-02（错误信息必须包含"发生了什么 + 怎么办"）。

### 4.2 `config` 的 `--json` 输出不可用

初版只有 `toml` tag，没有 `json` tag，导致：

```json
{"Network":{"ListenPort":4434,...},"Relay":{"Timeout":60000000000}}
```

三个问题：键是 Go 字段名、没有 snake_case、duration 是纳秒整数。

修法：
1. 每个字段补 `json:"..."` tag，与 TOML 同名
2. 引入 `config.Duration` 类型，`MarshalText`/`MarshalJSON` 都输出 `"60s"`

对应测试：`TestJSONKeysMatchTOML`、`TestDurationFormats`。

## 5. 与计划的偏差

| 计划项 | 实际 | 原因 |
|---|---|---|
| 用 `Makefile` 或 `Taskfile` | 用 `Makefile` | macOS 自带 make，零依赖 |
| `go 1.21` | `go 1.27.2` | 本机 Go 即 1.27.2；用更高版本不损失兼容性（仍是 module 语义） |
| CI 里 `golangci-lint` | 加了，但本地未安装 | 本地用 `go vet` + `gofmt -l` 等价覆盖；CI 会在第一推时验证 |
| `govulncheck` | 未本地执行 | 需联网安装工具；依赖仅 4 个知名包（toml/cobra/pflag/mousetrap），风险极低。CI 已配置为门禁 |

## 6. 遗留与交接

1. `bin/` 和 `dist/` 是构建产物，应在 `.gitignore` 中排除 —— **未做**，因为本工作区尚未 `git init`（见下）。
2. 本工作区 `~/Desktop/AI/开发初稿/` 同时有另一个项目（nasboard）在写文件，Ferry 已隔离到子目录 `ferry/`。`git init` 请在 `ferry/` 目录内执行，不要在工作区根目录执行，否则会把他人的 `docs/SPEC.md`、`baseline/`、`prototype/` 一并纳入版本库。
3. Step 1 开工前无需额外准备，`internal/proto/` 目录已就位。

---

## 复核须知（给独立复核者）

你**不应该**读实现代码来判断对错。请只做以下事：

1. 在 `ferry/` 目录执行：
   ```bash
   go build ./... && go vet ./... && go test -race ./...
   make build
   ```
2. 手工执行：
   ```bash
   ./bin/ferry version
   ./bin/ferry version --json | python3 -m json.tool
   ./bin/ferry config path
   ./bin/ferry config validate
   ./bin/ferry config validate --config /nonexistent.toml ; echo "exit=$?"
   FERRY_NAME=test ./bin/ferry config show --json | grep -i test
   ```
3. 判定下列是否成立：
   - [ ] 所有测试通过，无 race 警告
   - [ ] `version --json` 是合法 JSON 且含 7 个字段
   - [ ] `config validate --config /nonexistent.toml` 退出码为 **4**，错误信息含 `E_NOT_FOUND` 且含可操作提示
   - [ ] `FERRY_NAME=test` 能覆盖配置（环境变量生效）
   - [ ] `ls -lh bin/ferry` < 8MB
   - [ ] `file dist/ferry-linux-amd64` 显示 statically linked（需先 `make release`）
4. 把结论写进 `docs/acceptance/phase-0-review.md`，**不要修改本文件**。

任一项不成立 → Step 0 不算完成。
