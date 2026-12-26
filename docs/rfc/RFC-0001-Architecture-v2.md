# RFC-0001 v2.0：RayFlock — 面向 Blender 生态的商用级开源异构联合渲染与实时视窗平台架构规范

> **正式项目名**：**RayFlock**（仓库 `git@github.com:BaiTian6641/RayFlock.git` · Go 模块 `github.com/BaiTian6641/RayFlock` · CLI `rayflock` · mDNS `_rayflock._tcp.local.`）  
> **联合评审来源**：`Official Codex (gpt-6.3-astra / max)` × `Gemini Neon (XHigh)` × `2× Gemini Carbon (High)` 四路源码级与系统级交叉审定  
> **对标商用标杆**：KeyShot Network Rendering（Worker Tray / 7×24 时间表 / Studio Sets） · Autodesk 生态（Arnold RenderView / Backburner / Flow 领域模型） · SOLIDWORKS Visualize Boost（双角色即插即用与渐进交互）  
> **目标真实硬件基线**：Apple Silicon Mac（主力创作） · **NVIDIA RTX PRO 4000 Blackwell SFF**（`sm_120`，24 GB GDDR7 ECC，70W SFF，OptiX + CUDA + Vulkan 1.4） · **Mac Studio**（Apple Silicon Metal / MetalRT 统一内存） · 多系统高性能笔记本（Win / macOS / Linux）  
> **开源协议双边界**：Go 控制面 / Worker 监督进程 / Local Companion / CLI / 协议 / Web Monitor / Python 客户端 SDK 采用 **Apache-2.0**；`blender/` 下 Blender Extension 插件及全部直接导入 `bpy` 的运行时/合并/实时脚本采用 **GPL-3.0-or-later**

---

## 1. 架构总览：四平面解耦 + Local Companion

RayFlock 将整套系统拆分为 **四个生命周期、延迟要求和资源租约彼此隔离的执行平面**，并引入本地极轻 Go **Local Companion**（严格遵循 Blender 官方 *Python Threads are Not Supported* 安全准则，彻底消除 Blender 进程内长驻网络线程与 Cycles 并发崩溃的风险）：

```mermaid
flowchart TB
    subgraph LocalStation["主力创作端（唯一可编辑权威源）"]
        EXT["RayFlock for Blender (4.2–5.3 Extension · GPL-3.0)<br/>保留原生 Cycles/EEVEE 面板<br/>Dock Live View + 可选 POST_VIEW 叠加"]
        COMP["RayFlock Local Companion (Go 单二进制 · Apache-2.0)<br/>本地 IPC / CAS 哈希与分块上传 / 帧解码"]
        CLI["rayflock CLI & Python SDK (Apache-2.0)<br/>批处理 / CI / AI Agent 自动化渲染"]
    end

    subgraph ControlPlane["控制平面（RayFlock Manager · Go 单二进制）"]
        API["HTTP/2 REST + WebSocket (TLS / mDNS / Tailscale)"]
        SCHED["异构调度器<br/>算力画像 / 显存准入 / 3-Strike 隔离<br/>Fencing Token 租约 / 7×24 时间表"]
        DB[("SQLite WAL<br/>双连接池 write=1 + read=N")]
        CAS[("CAS 只读资产池<br/>Zstd 流式 + 断点续传 + 引用锁 GC<br/>可选共享盘路径映射")]
        WEB["RayFlock Monitor (go:embed SPA)"]
    end

    subgraph ExecPlanes["三大独立执行平面（跨平台 RayFlock Worker 节点池）"]
        LIVE["Plane 1 · RayFlock Live Worker<br/>常驻 Warm Blender + 增量 RPC<br/>亚秒级交互与静止渐进收敛"]
        BATCH["Plane 2 · Batch Worker<br/>动画动态抢帧 / Cycles 采样区间切片<br/>EEVEE 架构亲和渲染"]
        FIN["Plane 3 · Finalizer Worker<br/>OIIO 32-bit EXR Pass 感知合并<br/>统一 OIDN + ReplayEngine 原生合成/AgX"]
    end

    EXT <-->|"本地 UDS/NamedPipe + bpy.app.timers"| COMP
    COMP <-->|"控制流 + CAS 增量"| API
    COMP <-->|"低延迟 Diff RPC + RFVF 二进制渐进帧"| LIVE
    CLI <--> API
    WEB <--> API
    API <--> SCHED & CAS
    SCHED <--> DB
    SCHED --> LIVE & BATCH & FIN
    CAS <--> LIVE & BATCH & FIN
    BATCH -->|"不可变 EXR 贡献 + 采样账本"| FIN
    FIN -->|"原子成品 Artifact"| API
```

### 核心承诺边界
- **本地工程权威性**：本地项目永远是**唯一可编辑权威源**，远端节点仅保存受控、不可变、按容量自动回收的任务快照与只读缓存。
- **分级保真模型**：
  - `PREVIEW`：交互预览态，允许低分辨率、快速降噪与 Display SDR 压缩流；
  - `VISUAL`：跨硬件视觉回归通过（如 Blackwell OptiX + Mac Studio Metal 联合静帧，满足双阶黄金验证门禁）；
  - `STRICT`：锁定同构建系列、同图形后端与已认证设备组（正式动画镜头、EEVEE 连续镜头默认级别）；
  - `REFERENCE`：固定单设备、驱动与构建（疑难场景与基准回归）。
- **优雅透明降级**：提交前预检（Pre-Flight Gate）自动识别不兼容特性（如严格 Cryptomatte、OSL on Metal、4.2 LTS on Blackwell），给出清晰原因并一键自动切换至安全执行路径，绝不静默丢 Pass 或输出坏图。

---

## 2. 中强实时视窗联动（RayFlock Live）

### 2.1 双级远端交互后端
| 交互等级 | 实现机制 | 适用范围与目标延迟 | 交付阶段 |
| :--- | :--- | :--- | :---: |
| **Interactive Standard（V1 必交付）** | 常驻 `Warm Blender Daemon`（`use_persistent_data = True`，GPU 场景与纹理常驻显存）+ 白名单声明式增量 RPC + `CompositorNodeViewer` 内存零落盘读帧（`Viewer Node.pixels.foreach_get`，约 1.2 ms） | 覆盖 Blender 4.2–5.3 全版本及无显示器 Worker；已预热交互首帧目标 **P50 ≤ 500 ms，P95 ≤ 1.2 s** | **V1** |
| **Interactive Accelerated（V1.5 增强）** | 独立有图形会话 Worker 的持续 Rendered Session 或版本绑定 Cycles Display Driver Bridge | 持续高频推拉运镜与快速调灯，代表场景目标 **5–15 FPS** | **V1.5** |

### 2.2 四路本地编辑捕获 & 白名单增量协议
客户端由四路协同捕获本地变更：`depsgraph_update_post` + `bpy.msgbus` + `frame_change_post` + `bpy.app.timers`（`RegionView3D` 视口矩阵抽样）。
- **Follow Camera & Follow Viewport 1:1 投影同步**：Blender 3D 视口 `space.lens` 采用 **72 mm 虚拟传感器宽度**（相机对象默认 36 mm），同步透视/正交视口时设置 `sensor_width = 72.0` 或直接从 `rv3d.window_matrix[0][0]` / `[1][1]` 反解精确 FoV。
- **四级变更失效路由（严禁通过 RPC 执行任意 Python）**：
  - `HOT`（合并最新绝对值）：相机位姿/焦距、灯光能量/颜色/尺寸、Shader 节点数值输入、World 强度/旋转、静态刚体变换；
  - `WARM`：已缓存动画切帧、骨骼/Shape Key 变形、切换至已缓存 CAS 贴图；
  - `RESYNC`（后台 CAS 增量快照 + 脏 ID `user_remap` 热替换或无黑屏双阶段切换）：拓扑/修改器改动、Shader 连线增删、新增贴图/UDIM/HDRI、Geometry Nodes 结构变更；
  - `RESTART`：切换后端、Blender 版本或 `$OCIO` 配置。

### 2.3 防抖、单调 Revision 抢占与双模式显示
- 每条补丁携带严格单调递增的 `epoch` + `rev: uint64`；任何 `frame.rev < latest_rev` 的过期帧在 Manager 与 Companion 侧直接丢弃。
- **默认主模式 · 原生停靠式 `Image Editor` Live View**：`float_buffer=True, use_view_as_render=True, alpha_mode='PREMUL'`，复用 Blender 原生 **AgX / ACES 2.0 / `$OCIO`** 显示变换，完全保留原生 3D 建模与选点体验。
- **可选沉浸模式 · `SpaceView3D` `POST_VIEW` GPU 叠加**：基于 `gpu.types.GPUTexture` + `gpu.shader.from_builtin('IMAGE')`（5.0+ 已移除 `bgl`）在 `'POST_VIEW'` 阶段绘制，确保 Blender 3D Gizmo（`WM_gizmomap_draw`）叠加在远端光追画面之上。

---

## 3. Cycles 采样区间分布式渲染 & 4.2–5.3 终稿保真

### 3.1 Sample-Range Distributed Rendering（替代朴素 Seed 拆分）
- **Blender 4.4 / 4.5 LTS / 5.0–5.3（主路径）**：所有节点共享完全一致的 `seed`、`samples = N_total` 与固定 `sampling_pattern = 'SOBOL_BURLEY'`（或 `'BLUE_NOISE_PURE'`），每片执行互不重叠半开区间 `[sample_offset, sample_offset + sample_subset_length)`，关闭 `use_adaptive_sampling`、`use_denoising` 与 `use_compositing`，开启 `view_layer.cycles.denoising_store_passes = True` 输出 32-bit Lossless ZIP MultiLayer EXR。
- **Blender 4.2–4.3**：默认安全回退单节点整帧，或显式勾选统计意义独立 Seed 模式并标注差异提示。
- **逻辑切片 vs. 物理 EXR 贡献分离**：Worker 本地通过内置 `OpenImageIO` 预累积多个逻辑子区间，中途仅推送轻量 WebP 渐进预览，再上传粗粒度 FP32 EXR 贡献包；调度器仅在预测净加速 `> 15%–20%` 时自动开启集群静帧。

### 3.2 Pass 感知 `OpenImageIO` 合并器（不盲信 `bpy.ops.cycles.merge_images`）
使用 Blender 预置的 C++ `OpenImageIO` + Manager 权威 `sample_contributions` 账本以 FP64/补偿求和精确归约：
- **预乘线性 `Combined` & `Alpha`**：$C_{p,\text{final}} = \sum w_k C_{p,k},\ \alpha_{\text{final}} = \sum w_k \alpha_k$（严禁先除 Alpha）；
- **`Denoising Albedo.{R,G,B}` & `Denoising Normal.{X,Y,Z}`**：按 $w_k$ 线性加权平均（注意 Normal 通道名为 `.X/.Y/.Z`，严禁重新归一化）；
- **光影/Mist/线性 AOV**：按 $w_k$ 线性加权；**`Depth.Z`**：逐像素 $\min_k Z_k$；**离散 ID/Vector**：最小深度或最大权重片赢者通吃；
- **Cryptomatte**：V1 命中严格需求时自动降级单节点整帧并提示；V1.5 走 `uint32` MurmurHash3 位模式保真重分箱 + Manifest 合并。

### 3.3 4.2 / 5.0–5.2 / 5.3 Compositor 适配与 `ReplayEngine`
- 统一封装三代 Compositor API：`4.2–4.5`（`scene.node_tree` / `CompositorNodeComposite` / `file_slots`）、`5.0–5.2`（`scene.compositing_node_group` / `NodeGroupOutput` / `file_output_items` / Denoise 输入 Socket / Working Color Space）、`5.3+`（**`scene.compositor_effects` Scene Effects Stack**）。
- Finalizer 独立副本优先通过 **`ReplayEngine(bpy.types.RenderEngine)` + `RenderResult.load_from_file()`** 原生回放合并后的 EXR（M0 实测门禁确认边界，备选 `CompositorNodeImage` + `vl.use=False` 注入路径），所有 `File Output` 节点输出重定向至独占沙盒再原子发布；OIDN 支持 `Preserve Scene` / `Unified OIDN` / `Raw Only` 三档策略。

---

## 4. 跨硬件与跨操作系统深度兼容规范

- **RTX PRO 4000 Blackwell SFF（`sm_120`, 24 GB GDDR7 ECC, 70W, Vulkan 1.4）**：优先认证 **Blender 5.3.1+ / 5.2 LTS / 4.5 LTS**（跳过 5.3.0 的 `#166913`/`#166795` 缺陷，禁原版 4.2 LTS 跑 Blackwell Cycles）；驱动要求 R570+（5.3.1 需 CUDA 13 / R580+）；70W 触发 `SwPowerCap` 标绿为正常包络，仅对 `HwThermalSlowdown` 与 NVML 未纠正 ECC 错误告警；持久化 `OPTIX_CACHE_PATH` + 串行预热互斥锁 + 10 分钟首编超时宽限。
- **Windows 11**：默认以 **User-Session Tray Agent（Session 1+）** 运行支持完整 EEVEE/Vulkan 与 `GetLastInputInfo()` 空闲检测（Session 0 Service 自动屏蔽 EEVEE 仅跑 Cycles）；子进程显式禁用 Win11 **EcoQoS**（`SetProcessInformation`）；`doctor` 检查 WDDM `TdrDelay` 并给出可选调整建议；使用 Win32 Job Object（`KILL_ON_JOB_CLOSE`）清零僵尸进程。
- **macOS Apple Silicon（Mac Studio / MacBook）**：部署为 `Aqua` `LaunchAgent`（`ProcessType=Interactive`，避免 `PRIO_DARWIN_BG` 锁死能效核）；活跃租约时以 `IOPMAssertion(PreventUserIdleSystemSleep)` + `/usr/bin/caffeinate -i -s -w <pid>` 精确防休眠且不锁屏；基于 `recommendedMaxWorkingSetSize` + `host_statistics64` + GCD `MEMORYPRESSURE` 熔断器防 Swap 死亡螺旋；M3/M4 默认开启 `metalrt`；OSL 作业自动排除 Metal 节点；同卷 APFS 纯 Go `unix.Clonefile` 实现 `<5 ms` 零磨损沙盒。
- **Linux & Docker**：`unset DISPLAY WAYLAND_DISPLAY`（禁 `Xvfb`），`VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"` + 启动脚本 `gpu.platform.renderer_get()` 硬门禁（软光栅 `exit 78`）；NVIDIA 容器强制 `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics` + 宿主机 OptiX 缓存卷 + XFS/Btrfs `FICLONE`；`systemd` 保留 `/dev/nvidia*`/`/dev/dri/renderD*`/`/dev/kfd` 并搭配 `nvidia-persistenced`；Worker 实测通过微场景渲染才从 `detected` 晋级 `ready`。

---

## 5. 9 类资产打开前闭包（Pre-Open CAS Closure）
1. 本地安全快照：`save_as_mainfile(copy=True, relative_remap=False, compress=False)` + 提取 `img.is_dirty` 未保存纹理 + 后台子进程可选 **Smart Unpack-to-CAS**；
2. 9 类外部依赖完整闭环：UDIM（展开 `img.tiles`）、图像序列/MovieClip/VSE、OpenVDB 序列、Alembic & USD（使用内置 `pxr.UsdUtils.ComputeAllDependencies`）、Geometry/Simulation Nodes Bake & Mantaflow & PointCache（`blendcache_*` 外置化）、嵌套 Linked `.blend` + Library Overrides（按库 DAG 自底向上重写，保留 `ID.name`）、自定义 `$OCIO` 配置闭包、第三方字体（过滤 `"<builtin>"`）、IES/OSL/音频；
3. Blender 5.2+ `blender_tx/*.tx` 派生纹理缓存路由至 Worker 独立可写缓存目录；全部重写路径采用跨 OS 统一 POSIX `//cas/...` 并预检大小写冲突；全部依赖持久化并 Pin 之后才返回客户端可安全离线状态。

---

## 6. 商用工作流、安全与量化验收门禁
- **Worker Tray（Win/Mac/Linux）**：Idle-Only（动鼠标 `<500 ms` 瞬退 0 罚分重派）、7×24 半小时时间表、逐 GPU UUID 开关、VRAM 桌面预留 + Scout Frame 峰值画像、CPU 线程滑块、Drain 优雅排空、笔记本电池/高温保护；**机主本地策略永远高于 Manager**。
- **Render Sets & 队列**：`Scene × Camera/Marker × ViewLayer` 批量矩阵 + Pre-Flight Gate；Priority `0–100` + 公平调度 + 软抢占 + 3-Strike 单作业节点隔离 + Fencing Token 防僵尸重复计权 + `rayflock doctor` 一键脱敏诊断包。
- **安全与扩展合规**：默认 TLS + 一次性 Join Token + SHA-256 不透明 Bearer Token + `--disable-autoexec`（双锁 Ed25519 授权）+ 纯 Python `py3-none-any.whl` 通用 Extension 跨越 Blender 5.1 Py3.11→3.13 ABI。
- **SLO 验收**：预热交互首帧 `P50 ≤ 500 ms / P95 ≤ 1.2 s`；Gate 4A `SSIM ≥ 0.9999 / PSNR ≥ 60 dB`；Gate 4B `SSIM ≥ 0.985 / PSNR ≥ 34 dB / |Δμ| < 0.005`；混沌 C1–C6 全绿；旧 Revision 覆盖、僵尸进程、重复计权、GPU 静默回退全部为 `0`。

---

*配套冻结工程契约见 [Wave0-Contracts-and-Protocol.md](Wave0-Contracts-and-Protocol.md)；20 小时多代理并行施工图见 [Parallel-Sprint-Plan-20h.md](Parallel-Sprint-Plan-20h.md)。*
