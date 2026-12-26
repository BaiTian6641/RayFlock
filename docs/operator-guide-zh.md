<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock 运维与工作室接入指南（简体中文）

欢迎使用 **RayFlock** —— 面向 **Blender 4.2 LTS – 5.3.1+** 生态的商用级开源异构分布式渲染与实时视窗平台。

RayFlock 将工作室内所有闲置与专用 GPU —— 包括 **NVIDIA Blackwell / RTX（`OptiX` / `Vulkan`）**、**Apple Silicon Mac Studio / MacBook（`Metal` / `MetalRT`）** 以及 **Linux / Windows 工作站** —— 汇聚至同一静帧、动画队列与交互视窗，同时始终保持本地 `.blend` 工程作为唯一可编辑权威源。

---

## 1. 快速上手（`rayflock up`）

RayFlock 采用零 CGO 纯 Go 单二进制交付（`rayflock`），内置 **Manager 控制面**、**Worker 执行监督**、**Local Companion 本地伴生代理**、**Worker Tray 托盘**、**CLI** 与嵌入式 **RayFlock Monitor Web 控制台**。

### 1.1 启动工作站

在每台 Worker 上安装 CLI 和 Blender，并解压同一版本的 `rayflock_blender_runtime.tar.gz` 或 `rayflock_blender_runtime.zip`。GPL 运行时、Apache 许可的 CLI 和 Blender 扩展分别打包。源码目录中已有 `blender/`，可通过 `make runtime` 打包。

```bash
tar -xzf rayflock_blender_runtime.tar.gz
rayflock up --data-dir "$HOME/.local/share/rayflock" --blender-scripts-dir "$PWD/blender"
```

打开 `https://127.0.0.1:8443`，在 **Connection & Token** 中输入首次启动时打印的管理员令牌，妥善保管该令牌。**Demo Mode** 默认关闭。手动开启后，所有作业均为本地模拟，退出演示或刷新页面后恢复真实连接。

`up` 同时启动 Manager、SQLite WAL、CAS、本机 Worker、托盘控制界面和 Companion，并通过 mDNS 广播 `_rayflock._tcp.local.`。单独部署 Manager 时运行 `rayflock manager --listen 0.0.0.0:8443 --data-dir /var/lib/rayflock/manager`，CAS 保存在该目录下。

### 1.2 连接 Blender 扩展

在 Blender 的 **编辑 → 偏好设置 → 获取扩展 → 从磁盘安装** 中选择 `rayflock_blender_extension.zip` 并启用 RayFlock。将 **Companion URL** 留空，在 **Token or Discovery File** 中选择自动生成的 `companion.json`。该文件含本地 IPC 令牌，请勿共享。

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

`worker join` 将 `rf_wrk_` 凭证写入权限为 0600 的文件后退出。`worker` 首次启动时也可通过 `RAYFLOCK_PIN` 或 `RAYFLOCK_JOIN_TOKEN` 配对，成功后清除一次性密钥。令牌和缓存默认路径为 `<data-dir>/worker.token` 和 `<data-dir>/cache`。同目录的 `worker.token.json` 记录 Manager 地址和节点 ID，重启时自动复用。切换地址或节点 ID 时需重新执行 `worker join`。已有 Worker 令牌时可使用 `--token` 或 `RAYFLOCK_TOKEN`。省略 `--manager` 并清除 `RAYFLOCK_MANAGER` 后可通过 mDNS 发现 Manager。

客户端配置 Manager 地址和客户端令牌后，可执行 `rayflock render --manifest /path/to/stage/manifest.json` 提交场景。请保留清单同级的 `blobs/` 目录或清单虚拟路径对应的文件。CLI 会在上传前逐项校验文件。

---

## 3. 网络配置、TLS TOFU 与 Tailscale 跨网段部署

### 3.1 首次信任与证书指纹

Manager 默认启用 HTTPS/WSS，自动生成自签名证书。也可通过 `--tls-cert` 和 `--tls-key` 指定证书和私钥，客户端可通过 `--ca-cert` 指定内部 CA。首次连接时请通过可信渠道核对指纹。CLI 会校验指定或自动发现的指纹，并按主机和端口将叶证书的 SHA-256 保存到 `known_managers.json`（0600）。Worker 使用自己的数据目录，其他 CLI 客户端使用 RayFlock 配置目录。遇到 `TOFU fingerprint mismatch` 时，请先与管理员核实。确认是授权换证后，仅将相应条目更新为已核实的新摘要。

### 3.2 Tailscale 跨网段与远程算力接入
mDNS 仅限单一二层局域网广播域。若需接入远程渲染机房或居家高性能工作站，推荐直接走 **Tailscale**：
1. Manager 监听 `0.0.0.0:8443`（可选配 `tailscale cert <host>.tailnet.ts.net`）。
2. 远端 Worker 显式传入 `--manager https://<host>.tailnet.ts.net:8443` 跳过 mDNS。
3. CAS 数据面内置 **Zstd 流式压缩**、**SHA-256 块级去重** 与 **>64 MiB 大资产分块断点续传**，多 GB 级 OpenVDB、Alembic 与 UDIM 贴图跨公网仅传一次，后续迭代只增量同步改动文件。

---

## 4. NVIDIA RTX PRO 4000 Blackwell SFF 节点 1 分钟极速接入指南

**NVIDIA RTX PRO 4000 Blackwell SFF**（`sm_120`，24 GB GDDR7 ECC，70 W 半高 TDP，Vulkan 1.4）是 RayFlock 深度实测认证的核心工作站显卡。为避开 Blackwell 在特定驱动与 Blender 版本上的已知坑位，请直接使用内置一键接入脚本完成自检与入群。

### 硬件与版本硬门禁一览
| 检查项 | 认证要求 | RayFlock 自动保护机制 |
| :--- | :--- | :--- |
| **Blender 版本** | **5.3.1+**（推荐）、**5.2 LTS** 或 **4.5 LTS** | 强制拦截 **5.3.0**（上游缺陷 `#166913`/`#166795`）与 **4.2 LTS**（无 `sm_120` OptiX 支持）。 |
| **NVIDIA 驱动** | Blender 5.3.1（CUDA 13）需 **R580+**；4.5 / 5.2 LTS 最低 **R570+** | 已在真实 Fedora 44 + Driver `620.85.02` 实测通过；`< R570` 禁用 GPU，`R570–R579` 自动拒接 5.3+ 作业。 |
| **70 W 功耗包络** | `SwPowerCap` = **绿色健康** | 70 W SFF 满载触发 `SwPowerCap` 属于正常设计包络，不误报异常；仅当 `HwThermalSlowdown` 激活时发出散热告警。 |
| **ECC 显存校验** | `ecc.errors.uncorrected == 0` | 一旦检测到未纠正 ECC 错（`> 0`），立即隔离该卡（`ecc_fault`）避免渲染坏帧。 |
| **OptiX 缓存预热** | 持久化 `OPTIX_CACHE_PATH` | 首次运行 Cycles OptiX 需为 `sm_120` 执行 PTX JIT 编译（内置串行互斥锁与 **10 分钟首编宽限**），落盘后次次秒启。 |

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

脚本自动完成全部 5 步：
1. 校验本机 Blender 为 **5.3.1+ / 5.2 LTS / 4.5 LTS**，自动拦截 `5.3.0` 与 `4.2 LTS`。
2. 调用 [`scripts/m0/blackwell_probe.py`](../scripts/m0/blackwell_probe.py) 检查 R580+ 驱动、24 GB 显存、70 W `SwPowerCap` 与 0 未纠正 ECC 错。
3. 检测 WDDM `TdrDelay`（若仍为 Windows 默认 `2 秒`，提示可选以管理员身份运行 `.\deploy\windows\configure-tdr-delay.ps1 -DelaySeconds 30` 并重启，防止重载 Cycles 核触发显卡重置）。
4. 持久化配置用户级 `OPTIX_CACHE_PATH`（`%LOCALAPPDATA%\RayFlock\optix_cache`）。
5. 注册并拉起 **Windows 11 用户会话托盘代理**（`RayFlock-Worker-Tray`）：完整支持 **Cycles OptiX + EEVEE Vulkan + `GetLastInputInfo()` 空闲即跑**；同时 `rayflock worker` 会自动通过 Win32 API 禁用 Win11 **EcoQoS（效率模式限频）**，并用 Win32 Job Object（`KILL_ON_JOB_CLOSE`）彻底杜绝僵尸 `blender.exe`。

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

脚本会自动校验 R580+ 驱动、ECC 错为 0、`nvidia-persistenced.service` 状态、Blender 版本白名单，并在剥离 `DISPLAY`/`WAYLAND_DISPLAY` 且禁用 Mesa 软件 Vulkan（`VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`）的纯净环境下跑完硬件探针（触发软光栅直接 `exit 78`），同时检测 XFS/Btrfs `FICLONE` 零拷贝沙盒并持久化 `OPTIX_CACHE_PATH`。

---

## 5. 各平台生产部署手册

### 5.1 Windows 11：交互托盘模式（默认）与 Session 0 服务模式
- **推荐默认（`deploy/windows/install-tray-worker.ps1`）**：以当前桌面登录会话（Session 1+）计划任务自启，**Cycles OptiX 与 EEVEE Vulkan 全功能可用**，支持 `GetLastInputInfo()` 动鼠标瞬退。若无人值守 Windows 渲染机仍需跑 EEVEE Vulkan，可配合 Sysinternals **Autologon** 自动登录至锁屏桌面会话。
- **可选 Cycles 专用服务（`deploy/windows/install-service-cycles-only.ps1`）**：注册为标准 Windows Session 0 服务，无需登录桌面即可开机运行。由于 Windows Session 0 隔离 WDDM 图形会话，RayFlock 会**自动屏蔽 EEVEE/Vulkan**（`eevee_verified=false`），仅承接 Cycles 作业，绝不静默降级软渲染。
- **可选 WDDM 超时调优（`deploy/windows/configure-tdr-delay.ps1`）**：将 `TdrDelay` 调至 `30s`、`TdrDdiDelay` 调至 `35s`，支持 `-ShowStatus` 查看现状及 `-Revert` 一键回滚默认（需重启生效）。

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
- **租约级精准防休眠**：仅在执行渲染任务期间拉起绑定子进程生命周期的 `/usr/bin/caffeinate -i -s -w <pid>`，任务结束即自动释放，不影响锁屏安全与空闲睡眠。
- **统一内存（UMA）防 Swap 熔断**：默认按总内存 **70%** 扣除 `--vram-reserve-mb` 计算准入上限，并实时监控 `kern.memorystatus_vm_pressure_level` 内存压力，防止 Mac 陷入 Swap 死亡螺旋；同卷 APFS 利用纯 Go `unix.Clonefile` 实现 `<5 ms` 零写入放大沙盒。
- 卸载：`./deploy/macos/uninstall-launchagent.sh`（按需追加 `--purge-cache` / `--purge-config`）。

macOS 安装程序支持 `--blender-scripts-dir`。

### 5.3 Linux（`systemd` 与 NVIDIA Docker）
- **`systemd` 单元**：见 [`deploy/linux/rayflock-manager.service`](../deploy/linux/rayflock-manager.service) 与 [`deploy/linux/rayflock-worker.service`](../deploy/linux/rayflock-worker.service)。Worker 以非特权账号 `rayflock`（附加 `video,render` 组）运行，剥离 `DISPLAY`/`WAYLAND_DISPLAY`，通过 `DeviceAllow` 精确放行 `/dev/nvidia*`、`/dev/dri/renderD*`、`/dev/kfd`，依赖 `nvidia-persistenced.service`，并保留 `MemoryDenyWriteExecute=no` 以兼容 OptiX/CUDA JIT。
- **Docker NVIDIA**：见 [`deploy/linux/Dockerfile.worker-nvidia`](../deploy/linux/Dockerfile.worker-nvidia) 与 [`deploy/linux/docker-compose.yml`](../deploy/linux/docker-compose.yml)。强制配置 `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics`，挂载宿主机 `OPTIX_CACHE_PATH` 持久化卷与 `shm_size: "2gb"`，全程 **零 `Xvfb`**、非 root 用户运行。

Linux systemd 单元使用 `/opt/rayflock/blender`，从 `/etc/rayflock/worker.env` 读取 `RAYFLOCK_MANAGER`。请在启动服务前用服务账号按单元中指定的路径配对。Docker 宿主机上的 Worker 数据目录和 OptiX 缓存目录需允许 UID 10001 写入。将 `RAYFLOCK_MANAGER` 设置为容器可访问的地址，仅在首次启动时设置 `RAYFLOCK_PIN` 或 `RAYFLOCK_JOIN_TOKEN`。重建容器时保留数据卷。

---

## 6. Worker 托盘控制与「机主至上」本地策略

**核心设计原则：工作站机主的本地策略优先级永远高于 Manager 调度器。**

| 策略项 | 实际效果 |
| :--- | :--- |
| **空闲即跑（Idle-Only）** | 一旦检测到机主移动鼠标或敲击键盘，立即在 **`<500 ms`** 内中止并礼让当前任务（记为 `USER_YIELD`，**0 罚分**、不触发 3-Strike），任务毫秒级无缝重派至集群其他空闲节点；机主离开超过空闲阈值后自动恢复接单。 |
| **7×24 半小时时间表** | 按周一至周日每日 48 个半小时槽位精细排班，白天留给美术创作，下班与周末自动并入渲染农场。 |
| **逐 GPU UUID 开关** | 多卡主机可单独关闭主屏卡（GPU 0）保证日常视窗丝滑，仅开放副卡参与集群渲染。 |
| **桌面显存预留 + Scout Frame 峰值画像** | 预留桌面显存（如 24 GB Blackwell 预留 `2048 MB`、64 GB Mac Studio 预留 `4096 MB`）。大作业分发前自动先跑 1 采样 `SCOUT_FRAME` 测得真实峰值显存 `scout_peak_vram_mb`，提前过滤显存不足的节点，告别盲目爆显存。 |
| **CPU 线程上限** | 限制 CPU 渲染及 OpenImageIO / 合成阶段的并发核数（`FIXED` 模式），避免整机卡顿。 |
| **优雅排空（Drain 模式）** | 停止领取新任务（`draining` → `drained`），等手头当前切片/帧安全提交后再停机或重启，零算力浪费。 |
| **电池与高温保护** | 笔记本拔电切电池自动暂停；NVIDIA 触发 `HwThermalSlowdown` 高温降频时自动降载并告警。 |

---

## 7. 生产工作流：实时视窗、Render Sets 与 Pre-Flight 预检门禁

### 7.1 RayFlock Live 实时视窗联动
1. 在 Blender 打开工程，点击 RayFlock 面板 **启动实时视窗（Start Live Session）**。
2. 插件自动执行 9 类外部资产闭包（UDIM、OpenVDB、Alembic/USD、嵌套 Linked `.blend`、`$OCIO`、字体等），由 Local Companion 增量推送缺失块，并在远端高性能 GPU 拉起常驻显存（`use_persistent_data=True`）的 **Warm Blender Daemon**。
3. 本地旋转视窗（精确对齐 72 mm 虚拟传感器焦距）、调灯光、改材质参数或拖时间轴时，仅发送白名单声明式增量补丁并附带严格单调递增的 `(epoch, rev)` 版本号，过期旧帧自动丢弃，永不回闪。
4. 默认在停靠式原生 **Image Editor** 中显示远端光追画面（完整保留 Blender 原生 **AgX / ACES 2.0 / `$OCIO`** 显示变换与 3D 建模手感），也可按需开启 **`POST_VIEW` 叠加层**（保留原生 3D Gizmo 操作）。

### 7.2 Render Sets 批量矩阵与 Pre-Flight 透明降级
支持按 `Scene × Camera / Marker × ViewLayer` 维度一键提交批量渲染矩阵。作业进入队列前须经过 **Pre-Flight 预检门禁**，命中兼容性边界时**透明提示并自动走安全路径**，绝不静默出坏图：
- **命中 Cryptomatte（V1）** → 自动降级为 `STILL_SINGLE` 单节点整帧渲染，并标注提示，避免跨片排序通道损坏。
- **命中 OSL 着色器** → 自动排除 Apple Silicon Metal 节点，仅调度至支持 OSL 的后端。
- **Blender 4.2 / 4.3 节点** → 自动降级为单节点整帧渲染（4.2/4.3 不支持 `use_sample_subset`）。
- **轻量快速帧（预测集群加速 `≤ 15%`）** → 自动跳过分布式合并开销，直派最快单卡。
- **EEVEE 或 `STRICT` 级动画镜头** → 自动锁定单一硬件亲和指纹（`affinity_fingerprint`），杜绝跨厂商显卡导致的帧间闪烁。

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
| Windows 渲染重载帧触发 **`GPU_DEVICE_LOST` / TDR 重置** | Windows WDDM 默认 `TdrDelay=2s` 过短，长核 Cycles 帧被系统误判卡死重置驱动。 | 以管理员身份运行 `.\deploy\windows\configure-tdr-delay.ps1 -DelaySeconds 30` 并**重启电脑**。 |
| Blackwell 首次跑 Cycles 耗时 3–8 分钟 | 首次编译 `sm_120` OptiX PTX JIT 内核。 | 属正常冷编译（RayFlock 给予 10 分钟首编宽限）。确认 `OPTIX_CACHE_PATH` 指向持久化目录（Docker 挂载宿主机卷），后续任务将秒级启动。 |
| **`GPU_OOM` / `UMA_PRESSURE` / 3-Strike 单作业隔离** | 单卡显存或 Mac 统一内存 70% 上限不足；同一作业在某节点连续失败 3 次后，仅对该作业隔离该节点。 | 提高显存预留或让调度器自动迁移至大显存节点（如 24 GB Blackwell / 64 GB Mac Studio）；其他轻量作业不受影响。 |
| **`ECC_ERROR`（`ecc_fault`）** | NVIDIA 显卡上报未纠正 ECC 显存错（`> 0`）。 | RayFlock 为保障成图质量已自动禁用该卡。建议重启检查硬件与散热，并执行 `nvidia-smi -q -d ECC` 排查。 |
| macOS M 系列芯片渲染明显偏慢 | 后台代理缺少 `ProcessType=Interactive`，被系统按 `PRIO_DARWIN_BG` 限制在能效小核。 | 使用 `./deploy/macos/install-launchagent.sh` 重新安装，确保 plist 含 `LimitLoadToSessionType=Aqua` 与 `ProcessType=Interactive`。 |
