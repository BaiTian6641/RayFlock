# RayFlock — 20 小时多代理并行冲刺施工总图

> **仓库**：`git@github.com:BaiTian6641/RayFlock.git`（本地独立目录 `/Users/tianrui6641/Projects/RayFlock`）  
> **执行模型**：**Antigravity Orchestrator** + **Official Codex (`gpt-6.3-astra` / `xhigh`–`max`)** + **并行编码子代理（Git Worktree 严格隔离）**  
> **前置环境提示**：本机已安装 Blender `5.3.1`、Node/npm、Python 3、Git、Homebrew；Wave 0 开工前先确认 Go `1.24+` 已就绪（若未安装则执行 `brew install go`）。

---

## 1. 并行施工总 DAG（0h → 20h）

```mermaid
flowchart LR
    M0["M0 (0–1.5h)<br/>核心技术实证原型<br/>E01–E12 + Blackwell 探针包"]
    W0["Wave 0 (1.5–3.0h)<br/>冻结契约与脚手架<br/>protocol + contracts + SQL + go.mod"]

    subgraph W1["Wave 1 (3.0–9.0h) · 6 路完全并行（独立 Git Worktree）"]
        SA["Stream A<br/>SQLite WAL + Auth + mDNS"]
        SB["Stream B<br/>Zstd CAS + 断点续传 + CoW 沙盒"]
        SC["Stream C (Codex xhigh)<br/>异构调度器 + Sample Ledger + Session"]
        SD["Stream D<br/>Worker 监督 + Companion + Mock"]
        SE["Stream E (Codex xhigh · GPL)<br/>4.2–5.3 适配 + OIIO/Replay + Warm"]
        SF["Stream F<br/>RayFlock Monitor (Vite/TS/WS)"]
    end

    G1["Gate 1 串行合入 (9.0–9.5h)<br/>go test -race ./internal/..."]

    subgraph W2["Wave 2 (9.5–14.5h) · 5 路完全并行（独立 Git Worktree）"]
        SG["Stream G<br/>Manager HTTP/WS + TLS + go:embed"]
        SH["Stream H<br/>rayflock CLI + Worker Tray + SDK"]
        SI["Stream I (Codex xhigh · GPL)<br/>RayFlock for Blender Extension"]
        SK["Stream K (GPL)<br/>9 类资产闭包 + Smart Unpack"]
        SJ["Stream J<br/>Deploy (Win/Mac/Linux/Docker) + Docs"]
    end

    G2["Gate 2 联调合入 (14.5–15.0h)<br/>单二进制 + Extension validate"]

    subgraph W3["Wave 3 (15.0–18.0h) · 3 路并行加固与验收"]
        SL["Stream L (Codex xhigh)<br/>混沌测试 C1–C6 + Go Fuzzers"]
        SM["Stream M<br/>真实 Blender 5.3.1 黄金回归"]
        SN["Stream N<br/>安全渗透 + UI E2E + Lint/VulnCheck"]
    end

    W4["Wave 4 (18.0–20.0h)<br/>5 平台交叉编译 + CI/Release +<br/>Codex (gpt-6.3-astra xhigh) 终审 + v0.1.0-rc1"]

    M0 --> W0
    W0 --> SA & SB & SC & SD & SE & SF
    SA & SB & SC & SD & SE & SF --> G1
    G1 --> SG & SH & SI & SK & SJ
    SG & SH & SI & SK & SJ --> G2
    G2 --> SL & SM & SN
    SL & SM & SN --> W4
```

---

## 2. 多代理算力分工与并发安全纪律

1. **Antigravity Orchestrator（主控/集成）**：负责 M0 实证、Wave 0 契约冻结、Git Worktree 创建与回收、Gate 1/2/3 串行合入与冲突仲裁、本地 Blender 5.3.1 真实黄金回归执行与最终打包。
2. **Official Codex (`gpt-6.3-astra` / `xhigh`–`max`)**：
   - 在**独立 Git Worktree** 中并行承接最高技术密度模块：Stream C（调度器 + Sample Ledger + Warm Session）、Stream E（Blender 4.2–5.3 适配 + OIIO/ReplayEngine Finalizer + Warm Daemon）、Stream I（RayFlock Blender Extension + Live View）、Stream L（混沌测试 C1–C6）；
   - 在 Wave 4 执行全仓库只读深度安全与架构二审（`codex_ask` / `codex_start_task` `read-only`）。
   - **串行工作区安全红线**：同一个 worktree 路径内严禁 Antigravity 与 Codex 并发写入；等待 `codex_task_status` 终态后再审计 `changed_files` 与合入。
3. **并行编码子代理（`Gemini Neon` / `Gemini Carbon`）**：在各自独立 worktree 中并行推进 Stream A / B / D / F / G / H / J / K / M / N，严禁越界修改冻结契约与 `go.mod`。

---

## 3. 逐阶段交付物与硬门禁

### Phase M0（0.0h – 1.5h）：核心风险前置实证
在 `scripts/m0/` 跑通 5 项本地实证并记录结果至 `docs/m0-verification.md`：
- **E03/E04**：本机 Blender 5.3.1 `use_sample_subset` 不等长切片（`32 + 96 spp`）→ `OpenImageIO` 加权合并 vs. 单机 `128 spp` 误差实测；
- **E06/E07**：常驻 `blender -b` + `use_persistent_data=True` + `CompositorNodeViewer` 抽帧延迟实测；
- **E08/E09**：`ReplayEngine`（`RenderResult.load_from_file()`）在 5.3.1 `scene.compositor_effects` + Glare + AgX 下的实证（若遇边界限制即刻定型 `CompositorNodeImage` 默认路径，绝不阻塞后续）；
- **E11**：`save_as_mainfile(copy=True, relative_remap=False)` + UDIM + Linked `.blend` DAG 重写验证；
- **E10**：打包独立的 `scripts/m0/blackwell_probe.py` 供用户在 Windows RTX PRO 4000 Blackwell SFF 节点一键运行自检。

### Wave 0（1.5h – 3.0h）：契约冻结与双许可证建基
- 写入 `LICENSES/Apache-2.0.txt`、`LICENSES/GPL-3.0-or-later.txt`、`blender/LICENSE`；
- 初始化 `go.mod`（`github.com/BaiTian6641/RayFlock`）并预锁全部纯 Go 依赖（`modernc.org/sqlite`、`coder/websocket`、`klauspost/compress/zstd`、`grandcat/zeroconf`、`spf13/cobra`、`golang.org/x/sys`、`go-nvml`）；
- 落地冻结包 `internal/protocol/`、`internal/contracts/`、`internal/store/migrations/001_init.sql`、`internal/testutil/`、`docs/openapi.yaml`、`Makefile`；
- **Exit Gate**：`go build ./... && go test -race ./internal/protocol/...` 全绿，打 `wave0-frozen` 标签。

### Wave 1（3.0h – 9.0h）→ Gate 1（9.0h – 9.5h）
- 6 条独立 Worktree 并行实现：`A (store/auth/discovery)`、`B (cas)`、`C (scheduler/session)`、`D (worker/companion/mock)`、`E (blender runtime/adapters/finalizer/live · GPL)`、`F (web Monitor)`；
- **Gate 1**：串行合入 `main`，`go test -race ./internal/...` 全绿（含 64 协程 WAL 并发压测）、`npm run build` 成功、`pytest` 与本机 Blender 5.3.1 烟测通过。

### Wave 2（9.5h – 14.5h）→ Gate 2（14.5h – 15.0h）
- 5 条独立 Worktree 并行实现：`G (manager HTTP/WS/TLS/embed/doctor)`、`H (cmd/rayflock + tray + sdk/python)`、`I (blender/extension · GPL)`、`K (blender/asset_tracer · GPL)`、`J (deploy + docs)`；
- **Gate 2**：串行合入 `main`，产出单二进制 `rayflock` 与官方插件包 `rayflock_blender_extension.zip`，`blender --command extension validate` 通过，本地 `rayflock up` + Mock/Metal Worker 端到端跑通。

### Wave 3（15.0h – 18.0h）：3 路并行混沌/黄金/安全验收
- **L**：`internal/chaos`（C1–C6 全部故障注入 + 3 个 Go Fuzzer）全绿；
- **M**：`tests/golden/` 真实 Blender 5.3.1 4 套黄金场景（Gate 4A `SSIM ≥ 0.9999 / PSNR ≥ 60 dB`、Gate 4B `SSIM ≥ 0.985 / PSNR ≥ 34 dB / |Δμ| < 0.005`、Alpha 三底色零异常）；
- **N**：`--disable-autoexec` 渗透、路径穿越、僵尸进程清理、Web UI E2E、`golangci-lint` + `govulncheck` 清零。

### Wave 4（18.0h – 20.0h）：Codex 终审、5 平台交叉编译与开源发布包
- 委派 `Official Codex (gpt-6.3-astra / xhigh, read-only)` 全仓库架构与安全终审，修复全部 P0/P1；
- 配置 `.github/workflows/ci.yml` 与 `release.yml`，执行 `CGO_ENABLED=0` 5 平台交叉编译（`darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64`）+ Extension `.zip` + `SHA256SUMS`；
- 整理干净规范的提交历史与发布说明（是否 `git push` 严格按用户指令执行）。
