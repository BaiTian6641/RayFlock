<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock 运维与工作室接入指南（简体中文）

本文档说明 RayFlock 在 **Blender 4.2 LTS – 5.3.1+** 下的部署、节点配对、TLS/Tailscale 组网、本地策略控制与故障排查，覆盖 macOS（Apple Silicon Metal）、Linux（NVIDIA OptiX/Vulkan、AMD HIP/Vulkan）与 Windows 11 工作站。

---

## 1. 快速上手（`rayflock up` 或桌面 App）

RayFlock 采用零 CGO 纯 Go 单二进制交付（`rayflock`），内置 **Manager 控制面**、**Worker 执行监督**、**Local Companion 本地伴生代理**、**Worker Tray 托盘**、**CLI** 与嵌入式 **RayFlock Monitor Web 控制台**。macOS（`RayFlock Controller.app` / `RayFlock Worker.app`）与 Windows（`RayFlock-Controller.exe` / `RayFlock-Worker.exe`）提供封装好的桌面托盘应用。

### 1.1 启动工作站

在每台 Worker 上安装 CLI 和 Blender，并解压同一版本的 `rayflock_blender_runtime.tar.gz` 或 `rayflock_blender_runtime.zip`。GPL 运行时、Apache 许可的 CLI 和 Blender 扩展分别打包。源码目录中已有 `blender/`，可通过 `make runtime` 打包。

```bash
tar -xzf rayflock_blender_runtime.tar.gz
rayflock up --data-dir "$HOME/.local/share/rayflock" --blender-scripts-dir "$PWD/blender" --idle-only=false
```

`rayflock up` 在桌面会话默认开启 Idle-Only（120 秒空闲阈值）；单机测试时传入 `--idle-only=false` 可避免操作本机时自动暂停本地 Worker。

打开 `https://127.0.0.1:8443`，在 **Connection & Token** 中输入首次启动时打印的管理员令牌，妥善保管该令牌。**Demo Mode** 默认关闭。手动开启后，所有作业均为本地模拟，退出演示或刷新页面后恢复真实连接。

`up` 同时启动 Manager、SQLite WAL、CAS、本机 Worker、托盘控制界面和 Companion，并通过 mDNS 广播 `_rayflock._tcp.local.`。单独部署 Manager 时运行 `rayflock manager --listen 0.0.0.0:8443 --data-dir /var/lib/rayflock/manager`，CAS 保存在该目录下。

### 1.2 连接 Blender 扩展

在 Blender 的 **编辑 → 偏好设置 → 获取扩展 → 从磁盘安装** 中选择 `rayflock_blender_extension.zip` 并启用 RayFlock。本机运行 `rayflock up` 或 `RayFlock Controller.app` 时，插件会自动发现 `companion.json` 并连接，无需手填地址。如需支持外部链接 `.blend` 库、UDIM、序列贴图、缓存或自定义 `$OCIO` 配置，请在插件偏好设置的 **RayFlock Scripts** 中填入解压后的 `blender/` 绝对路径。如需指定自定义发现文件，可在 **Token or Discovery File** 中选择（文件含本地 IPC 令牌，请勿共享）。

`up` 和 `companion` 默认将此文件写入 Linux 或 macOS 下的 `$XDG_CONFIG_HOME/rayflock/` 或 `~/.config/rayflock/`，Windows 下使用 `%APPDATA%\rayflock\`。可用 `--discovery-file PATH` 修改路径。连接远端 Manager 时，在环境变量 `RAYFLOCK_TOKEN` 中设置客户端令牌，运行 `rayflock companion --manager https://192.168.8.10:8443`。每个发现文件仅供一个 Companion 进程写入。

---

## 2. 节点配对与令牌管理

Manager 数据库保存令牌摘要。`up` 将独立的内置 Worker 和 Companion 客户端凭证保存在 `<data-dir>/internal_creds.json`（0600）中，重启时自动复用。启动时打印的 6 位 PIN 仅供一台外部 Worker 配对，有效期为 30 分钟。

在管理员终端中将 `RAYFLOCK_TOKEN` 设置为管理员令牌。可使用启动时的 PIN，也可运行以下命令按需签发新 PIN 或一次性令牌、列出或吊销令牌。

```bash
export RAYFLOCK_MANAGER=https://192.168.8.10:8443
rayflock token pin --ttl 10m
rayflock token create --role join --subject rtx4000-bw-01 --ttl 30m
rayflock token list
rayflock token revoke "$TOKEN_ID"
```

在 Worker 上将示例中的 `482910` 换成实际 PIN，或用 `--join-token "$RAYFLOCK_JOIN_TOKEN"` 替换 `--pin 482910`。可用 `--tls-fp` 指定从 Manager 终端核实的指纹。后续启动时沿用相同的数据目录、令牌文件和节点 ID。

```bash
export RAYFLOCK_MANAGER=https://192.168.8.10:8443
export RAYFLOCK_DATA_DIR="$HOME/.local/share/rayflock/worker"
export RAYFLOCK_BLENDER_SCRIPTS="$PWD/blender"
rayflock worker join --manager "$RAYFLOCK_MANAGER" --pin 482910 \
  --data-dir "$RAYFLOCK_DATA_DIR" --token-file "$RAYFLOCK_DATA_DIR/worker.token"
rayflock worker --manager "$RAYFLOCK_MANAGER" --data-dir "$RAYFLOCK_DATA_DIR" \
  --token-file "$RAYFLOCK_DATA_DIR/worker.token" --blender-scripts-dir "$RAYFLOCK_BLENDER_SCRIPTS"
```

`worker join` 会将 `rf_wrk_` 凭证连同 Manager 地址、节点 ID、证书指纹和管理员公钥一并写入权限为 0600 的 `worker.token` 后退出。`worker` 首次启动时也可通过 `RAYFLOCK_PIN` 或 `RAYFLOCK_JOIN_TOKEN` 配对，成功后清除一次性密钥。令牌和缓存默认路径为 `<data-dir>/worker.token` 和 `<data-dir>/cache`。切换地址或节点 ID 时需重新执行 `worker join`。已有 Worker 令牌时可使用 `--token` 或 `RAYFLOCK_TOKEN`。省略 `--manager` 并清除 `RAYFLOCK_MANAGER` 后可通过 mDNS 发现 Manager。

客户端配置 Manager 地址和客户端令牌后，可执行 `rayflock render --manifest /path/to/stage/manifest.json` 提交场景。请保留清单同级的 `blobs/` 目录或清单虚拟路径对应的文件。CLI 会在上传前逐项校验文件。

---

## 3. 网络配置、TLS TOFU 与 Tailscale 跨网段部署

### 3.1 首次信任与证书指纹

Manager 默认启用 HTTPS/WSS，自动生成自签名证书。也可通过 `--tls-cert` 和 `--tls-key` 指定证书和私钥，客户端可通过 `--ca-cert` 指定内部 CA。首次连接时请通过可信渠道核对指纹。CLI 会校验指定或自动发现的指纹，并按主机和端口将叶证书的 SHA-256 保存到 `known_managers.json`（0600）。Worker 使用自己的数据目录，其他 CLI 客户端使用 RayFlock 配置目录。遇到 `TOFU fingerprint mismatch` 时，请先与管理员核实。确认是授权换证后，更新对应 `known_managers.json` 条目，并重新执行 `rayflock worker join` 写入新指纹。

### 3.2 Tailscale 跨网段与远程算力接入
mDNS 仅限单一二层局域网广播域。若需接入远程渲染机房或居家高性能工作站，推荐直接走 **Tailscale**：
1. Manager 监听 `0.0.0.0:8443`（可选配 `tailscale cert <host>.tailnet.ts.net`）。
2. 远端 Worker 显式传入 `--manager https://<host>.tailnet.ts.net:8443` 跳过 mDNS。
3. CAS 数据面内置 **Zstd 流式压缩**、**SHA-256 块级去重** 与 **>64 MiB 大资产分块断点续传**，多 GB 级 OpenVDB、Alembic 与 UDIM 贴图跨公网仅传一次，后续迭代只增量同步改动文件。

---

## 4. NVIDIA RTX PRO 4000 Blackwell SFF 节点配置

**NVIDIA RTX PRO 4000 Blackwell SFF**（`sm_120`，24 GB GDDR7 ECC，70 W 半高 TDP，Vulkan 1.4）已完成真机测试。建议使用下列 Blender 和驱动版本；接入脚本会先执行预检（拦截 `<4.4` 与 `5.3.0`），最终准入由 Worker 运行时探针（`blender/adapters/compat.py`，同时拦截 Blackwell 上的 4.4 与 5.0–5.1）决定。

### 硬件与版本要求
| 检查项 | 建议要求 | RayFlock 处理方式 |
| :--- | :--- | :--- |
| **Blender 版本** | **5.3.1+**（推荐）、**5.2 LTS** 或 **4.5 LTS** | 适配器会拦截 Blackwell 上的 **5.3.0**（`#166913`/`#166795`）、**4.2–4.4** 与 **5.0–5.1**。 |
| **NVIDIA 驱动** | Blender 5.3.1（CUDA 13）需 **R580+**；4.5 / 5.2 LTS 最低 **R570+** | 已在 Fedora 44 + Driver `620.85.02` 测试通过；`< R570` 禁用 GPU，`R570–R579` 不接 5.3+ 作业。 |
| **70 W 功耗包络** | `SwPowerCap` 记为正常状态 | 70 W SFF 满载触发 `SwPowerCap` 属正常现象，不报异常；`HwThermalSlowdown` 激活时发出散热告警。 |
| **ECC 显存校验** | `ecc.errors.uncorrected == 0` | 检测到未纠正 ECC 错（`> 0`）后自动隔离该卡（`ecc_fault`）。 |
| **OptiX 缓存目录** | 持久化 `OPTIX_CACHE_PATH` | 首次运行 OptiX 时，内核编译可能需要数分钟（内置串行互斥锁与 10 分钟首编宽限）；保留缓存目录可减少后续编译时间。 |

### 4.1 Windows 11 工作站 1 分钟接入
请在**桌面交互式 PowerShell（Session 1+）**中执行（勿在 Session 0 服务中运行）：

```powershell
# 1. 在 Manager 获取 6 位 PIN 码（或一次性 rf_join_ 令牌）
# 2. 在 Windows 11 Blackwell SFF 工作站一键执行：
.\deploy\windows\blackwell-sff-1min-quickstart.ps1 `
    -ManagerUrl https://192.168.8.10:8443 `
    -Pin 482910 `
    -VramReserveMB 2048 `
    -IdleOnly
```

脚本自动完成以下 5 步：
1. 预检本机 Blender 版本（拦截 `<4.4` 与 `5.3.0`，最终准入由运行时探针判定）。
2. 调用 [`scripts/m0/blackwell_probe.py`](../scripts/m0/blackwell_probe.py) 检查 R580+ 驱动、显存、`SwPowerCap` 与 ECC 计数。
3. 读取当前 WDDM `TdrDelay` 状态用于诊断。
4. 持久化配置用户级 `OPTIX_CACHE_PATH`（`%LOCALAPPDATA%\RayFlock\optix_cache`）。
5. 注册并拉起 **Windows 11 用户会话托盘代理**（`RayFlock-Worker-Tray`）：在 Session 1+ 支持 **Cycles OptiX + EEVEE Vulkan + `GetLastInputInfo()` 空闲即跑**；`rayflock worker` 自动通过 Win32 API 禁用 Win11 **EcoQoS**，并用 Win32 Job Object（`KILL_ON_JOB_CLOSE`）防止残留僵尸 `blender.exe`。

### 4.2 Linux（Fedora 44 / Ubuntu 24.04）工作站 1 分钟接入
与我们在真实 **Fedora 44 + RTX PRO 4000 Blackwell SFF** 节点上的生产验证环境完全一致：

```bash
# 模式一：前台快速验证（推荐首次联调）
./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --pin 482910

# 模式二：生产级 systemd 守护服务（推荐专用 Linux 算力节点）
sudo ./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --join-token "$RAYFLOCK_JOIN_TOKEN" \
    --mode systemd

# 模式三：NVIDIA Docker 容器（内置认证 Blender 5.3.1，零 Xvfb）
./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --join-token "$RAYFLOCK_JOIN_TOKEN" \
    --mode docker
```

脚本会预检 R580+ 驱动（含 Docker 模式）、ECC 错为 0 与 `nvidia-persistenced.service` 状态；在非 Docker 模式下执行 Blender 版本预检并在剥离 `DISPLAY`/`WAYLAND_DISPLAY`、禁用 Mesa 软件 Vulkan（`VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`）的环境下运行 `blackwell_probe.py`（Docker 模式跳过此宿主机 Python 探针），同时检测 XFS/Btrfs `FICLONE` 并持久化 `OPTIX_CACHE_PATH`。

---

## 5. 各平台生产部署手册

### 5.1 Windows 11：交互托盘模式（默认）与 Session 0 服务模式
- **推荐默认（`deploy/windows/install-tray-worker.ps1`）**：以当前桌面登录会话（Session 1+）计划任务自启，支持 **Cycles OptiX 与 EEVEE Vulkan**，检测到键盘或鼠标输入后，Worker 会暂停渲染。若无人值守 Windows 渲染机仍需跑 EEVEE Vulkan，可配合 Sysinternals **Autologon** 自动登录至锁屏桌面会话。
- **可选 Cycles 专用服务（`deploy/windows/install-service-cycles-only.ps1`）**：注册为标准 Windows Session 0 服务，无需登录桌面即可开机运行。由于 Windows Session 0 隔离 WDDM 图形会话，RayFlock 会**自动屏蔽 EEVEE/Vulkan**（`eevee_verified=false`），仅承接 Cycles 作业。
- **WDDM TDR 诊断辅助（`deploy/windows/configure-tdr-delay.ps1`）**：支持 `-ShowStatus` 查看当前值与 `-Revert` 恢复默认。微软明确规定 TDR 注册表修改仅用于驱动测试和调试，遇到显卡重置应先排查驱动或场景负载。

**配对与运行时目录**

Windows 托盘安装程序启动 `rayflock worker --tray-listen 127.0.0.1:18443`。使用 `-BlenderScriptsDir` 指定已解压的运行时目录。部署 Session 0 服务时，先将 NSSM 安装到受保护的目录，将运行时解压到 `C:\Program Files\RayFlock`，再以管理员权限执行以下命令。NSSM 将启动 `worker --cycles-only --idle-only=false`。

```powershell
.\deploy\windows\install-service-cycles-only.ps1 -NssmPath 'C:\Program Files\NSSM\nssm.exe' -ManagerUrl https://192.168.8.10:8443 -Pin 482910 -AcceptCyclesOnlyLimitation
```

### 5.2 macOS Apple Silicon（Mac Studio / MacBook Pro）
通过 **`Aqua` `LaunchAgent`** 部署（严禁使用 `sudo` 安装到 Root LaunchDaemon）：

```bash
./deploy/macos/install-launchagent.sh \
    --manager https://192.168.8.10:8443 \
    --pin 482910 \
    --vram-reserve-mb 4096 \
    --idle-only
```

macOS 专属底层优化：
- **`LimitLoadToSessionType=Aqua`** + **`ProcessType=Interactive`**：保证 Metal / MetalRT 硬件访问与 `ioreg HIDIdleTime` 正常，避免 `launchd` 默认 `PRIO_DARWIN_BG` 将 Blender 锁死在能效小核。
- **按任务周期防休眠**：仅在执行渲染任务期间拉起绑定子进程生命周期的 `/usr/bin/caffeinate -i -s -w <pid>`，任务结束即自动释放，不影响锁屏安全与空闲睡眠。
- **统一内存（UMA）预算与压力保护**：macOS 默认按统一内存总量的 70% 减去 `--vram-reserve-mb` 计算可用预算；`kern.memorystatus_vm_pressure_level` 达到临界值时暂停任务。
- 卸载：`./deploy/macos/uninstall-launchagent.sh`（按需追加 `--purge-cache` / `--purge-config`）。

macOS 安装程序支持 `--blender-scripts-dir`。

### 5.3 Linux（`systemd` 与 NVIDIA Docker）
- **`systemd` 单元**：见 [`deploy/linux/rayflock-manager.service`](../deploy/linux/rayflock-manager.service) 与 [`deploy/linux/rayflock-worker.service`](../deploy/linux/rayflock-worker.service)。Worker 以非特权账号 `rayflock`（附加 `video,render` 组）运行，剥离 `DISPLAY`/`WAYLAND_DISPLAY`，通过 `DeviceAllow` 精确放行 `/dev/nvidia*`、`/dev/dri/renderD*`、`/dev/kfd`，依赖 `nvidia-persistenced.service`，并保留 `MemoryDenyWriteExecute=no` 以兼容 OptiX/CUDA JIT。
- **Docker NVIDIA**：见 [`deploy/linux/Dockerfile.worker-nvidia`](../deploy/linux/Dockerfile.worker-nvidia) 与 [`deploy/linux/docker-compose.yml`](../deploy/linux/docker-compose.yml)。强制配置 `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics`，挂载宿主机 `OPTIX_CACHE_PATH` 持久化卷与 `shm_size: "2gb"`，全程 **零 `Xvfb`**、非 root 用户运行。

Linux systemd 单元使用 `/opt/rayflock/blender`，从 `/etc/rayflock/worker.env` 读取 `RAYFLOCK_MANAGER`。请在启动服务前用服务账号按单元中指定的路径配对。Docker 宿主机上的 Worker 数据目录和 OptiX 缓存目录需允许 UID 10001 写入。将 `RAYFLOCK_MANAGER` 设置为容器可访问的地址，仅在首次启动时设置 `RAYFLOCK_PIN` 或 `RAYFLOCK_JOIN_TOKEN`。重建容器时保留数据卷。

---

## 6. Worker 托盘与本地策略

**工作站机主的本地策略约束 Manager 调度行为。**

| 策略项 | 实际效果 |
| :--- | :--- |
| **空闲即跑（Idle-Only）** | 检测到键盘或鼠标输入后，Worker 会在 **`<500 ms`** 内暂停并礼让当前任务（记为 `USER_YIELD`，0 罚分、不触发 3-Strike），任务重派至其他空闲节点；超过空闲阈值（默认 120 秒）后自动恢复接单。 |
| **7×24 半小时时间表** | 按周一至周日每日 48 个半小时槽位排班，控制工作站参与集群的时间段。 |
| **逐 GPU UUID 开关** | 多卡主机可单独关闭主屏卡（GPU 0）保障本地交互流畅，仅开放副卡参与集群渲染。 |
| **桌面显存预留 + Scout Frame 峰值估算** | 预留桌面显存（如 24 GB Blackwell 预留 `2048 MB`、64 GB Mac Studio 预留 `4096 MB`）。大作业分发前可先跑 1 采样 `SCOUT_FRAME` 估算 `scout_peak_vram_mb`，过滤显存不足的节点。 |
| **CPU 线程上限** | 限制 CPU 渲染及 OpenImageIO / 合成阶段的并发核数（`FIXED` 模式），避免整机卡顿。 |
| **优雅排空（Drain 模式）** | 停止领取新任务，完成当前任务后进入暂停状态（`draining` → `drained`）。 |
| **电池与高温保护** | 笔记本拔电切电池自动暂停；NVIDIA 触发 `HwThermalSlowdown` 高温降频时发出告警。 |

---

## 7. 生产工作流：实时视窗、F12 回传与 Pre-Flight 预检门禁

### 7.1 RayFlock Live 实时视窗（接管 Rendered 预览与渐进分块）
1. 确保场景存在活动相机，在 Blender 3D 视窗 N 面板（`RayFlock` 标签）勾选 **Use RayFlock Cluster**，将视窗着色切换为 **渲染预览（Rendered）**（或点击 **Start RayFlock Live** 在停靠式 Image Editor 中查看）。
2. 插件收集场景依赖（如需完整追踪外部链接库、UDIM、序列、缓存或 `$OCIO`，请配置 **RayFlock Scripts**），并通过 Companion 上传缺失文件，在空闲节点启动常驻显存（`use_persistent_data=True`）的 **Warm Blender Workers**。
3. 旋转视角或调整灯光/物体时，默认以一半分辨率（`0.5×`）和 1 个采样预览。视角停止变化 250 毫秒后，恢复目标分辨率并逐步提高采样数（Cycles 为 `1 → 2 → 4 → ... → N`，EEVEE 为 `min(2, N) → N`），同时用彩色线框与进度条标出每个节点的实时分块。
4. 可在 **编辑 → 偏好设置 → 插件 → RayFlock**（或 N 面板）随时开关 **Cluster Tile Partitioning（集群分块渲染分区）**，并调整网格行列、`progressive_live`、旋转模糊倍率、预览采样数与 EEVEE 过扫描保护带。

### 7.2 原生 F12 / Ctrl+F12 回传、Render Sets 与 Pre-Flight 透明降级
勾选 **Use RayFlock Cluster** 后，按 Blender 原生 `F12`（渲染图像）或 `Ctrl+F12`（渲染动画）可提交 PNG、WebP 或 OpenEXR 作业至集群，进度同步到 Blender 顶部进度条，完成后保存至场景输出目录并加载进 Image Editor。N 面板中的 Render Sets 会按 `Scene × Camera × ViewLayer` 组合提交带标签的独立作业，CLI `--render-set` 调用 Manager 的 `/api/v1/render-sets` 接口。作业派发前由 **Pre-Flight 预检门禁** 检查并输出 `degrade_notes`：
- **命中 Cryptomatte（V1）** → 降级为 `STILL_SINGLE` 单节点整帧渲染。
- **命中 OSL 着色器** → 排除 Apple Silicon Metal 节点。
- **Blender 4.2 / 4.3 节点** → 降级为单节点整帧渲染（4.2/4.3 不支持 `use_sample_subset`）。
- **轻量快速帧（预测集群加速 `≤ 15%`）** → 跳过分布式合并开销，直派单卡。
- **EEVEE 或 `STRICT` 级别** → 按 `affinity_fingerprint` 匹配同类硬件以降低跨厂商画面差异（仅在未指定保真度时 EEVEE 默认 `STRICT`；CLI 与插件默认 `VISUAL`）。

---

## 8. 诊断工具（`rayflock doctor`）与常见故障排查

### 8.1 一键生成脱敏诊断包
下载诊断包前请设置 `RAYFLOCK_MANAGER`，并在 `RAYFLOCK_TOKEN` 中提供具备 `diagnostics:read` 权限的令牌。

```bash
# 运行本机与集群健康自检
rayflock doctor

# 导出可安全附带至 Issue 或工单的脱敏诊断压缩包
rayflock doctor --manager "$RAYFLOCK_MANAGER" --bundle-out rayflock-diag.tar.gz
```
诊断包自动剥离所有 `rf_*` 令牌、TLS / Ed25519 私钥、配对 PIN、原始 `.blend`/贴图资产以及本机路径中的用户名（脱敏细则见 [架构与安全白皮书](architecture-security.md#6-rayflock-doctor-redaction-guarantees)）。

### 8.2 常见故障速查表

| 故障现象 / 错误码 | 常见原因 | 排查与修复方案 |
| :--- | :--- | :--- |
| Linux 节点报 **`SW_RASTERIZER`（`exit 78`）** | 无头 Vulkan/GL 误退回 `llvmpipe`/`lavapipe`/`swrast`，或环境变量泄露 `DISPLAY`，或 Docker 未启用 `graphics` 能力。 | 确认已设置 `UnsetEnvironment=DISPLAY WAYLAND_DISPLAY`、`VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`；Docker 必配 `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics`；宿主机账号加入 `video,render` 组。 |
| Windows 节点显示 **仅限 Cycles（EEVEE 已屏蔽）** | Worker 运行在 Windows **Session 0** 服务下。 | 卸载 Session 0 服务，改用 `deploy\windows\install-tray-worker.ps1` 在交互桌面会话（Session 1+）运行。 |
| Blackwell 节点显示 **Blender 版本被拦截（BLOCKED）** | 安装了被禁用的 **Blender 5.3.0**（`#166913`/`#166795`）或 **4.2 LTS**，或驱动低于 **R580** 却跑 5.3.1。 | 升级至 **Blender 5.3.1+**（或 `5.2 LTS` / `4.5 LTS`）与 **NVIDIA R580+** 驱动，重新执行 `python3 scripts/m0/blackwell_probe.py` 复检。 |
| Windows 渲染重载帧触发 **`GPU_DEVICE_LOST` / TDR 重置** | 长时间 GPU 内核触发了 Windows WDDM 驱动重置。 | 请先排查显卡驱动、着色器或场景内存负载（`configure-tdr-delay.ps1 -ShowStatus` 可查看当前值；微软仅建议在驱动调试时修改 TDR 注册表）。 |
| Blackwell 首次跑 Cycles 耗时 3–8 分钟 | 首次编译 `sm_120` OptiX PTX JIT 内核。 | 属正常冷编译（10 分钟首编宽限）。保留 `OPTIX_CACHE_PATH` 持久化目录（Docker 挂载宿主机卷）可减少后续编译时间。 |
| **`GPU_OOM` / `UMA_PRESSURE` / 3-Strike 单作业隔离** | 单卡显存或 Mac 统一内存 70% 上限不足；同一作业在某节点连续失败 3 次后，仅对该作业隔离该节点。 | 降低场景内存占用，或选择可用内存更大的节点（如 24 GB Blackwell / 64 GB Mac Studio）；其他作业不受影响。 |
| **`ECC_ERROR`（`ecc_fault`）** | NVIDIA 显卡上报未纠正 ECC 显存错（`> 0`）。 | RayFlock 为保障成图质量已自动禁用该卡。建议重启检查硬件与散热，并执行 `nvidia-smi -q -d ECC` 排查。 |
| macOS M 系列芯片渲染明显偏慢 | 后台代理缺少 `ProcessType=Interactive`，被系统按 `PRIO_DARWIN_BG` 限制在能效小核。 | 使用 `./deploy/macos/install-launchagent.sh` 重新安装，确保 plist 含 `LimitLoadToSessionType=Aqua` 与 `ProcessType=Interactive`。 |
