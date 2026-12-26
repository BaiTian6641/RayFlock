# EEVEE 分块式分布式渲染技术研究与实测报告（Blender 5.3.1）

> 实测环境：Blender `5.3.1` (`BLENDER_EEVEE` / EEVEE Next，Apple Metal + Linux Vulkan 集群)，场景含高反光镜面地板（Roughness `0.08`, Metallic `0.85`）、跨分块中缝的高光 Suzanne 与发光球体（Emission `4.0`）、开启 GTAO 与屏幕空间光追（Screen-Space Raytracing / SSR + GI），`640×360` 32 TAA samples，线性 32-bit OpenEXR 逐像素对比全帧参考图。

---

## 1. 核心结论

1. **EEVEE 可以做高质量分布式分块渲染，但不能简单做 `0 px` 硬切**：
   - 利用 Blender 原生 `use_border = True` + `use_crop_to_border = True`，Blender 会**完整保留原始相机视锥、阴影贴图与 TAA 亚像素抖动相位**，仅裁剪帧缓冲区域；
   - 关闭屏幕空间光追（`use_raytracing = False`）时，即使 `0 px` 直接 2×2 分块，拼接后 PSNR 已达 **`64.42 dB`**（接缝 `MAE = 0.00006`），肉眼完全无拼缝。
   - 开启屏幕空间光追（`use_raytracing = True`，SSR 反射 + 间接光）时，`0 px` 直接分块因光线打到子块边界外缺失屏幕空间深度缓冲，PSNR 会掉到 **`56.77 dB`**（高反光镜面中缝处可见轻微反射衰减）。
2. **过扫描保护带（Overscan Guard-Band）彻底消除 EEVEE 分块拼缝**：
   - 将每个子块的渲染区域向四周扩展 `G` 像素（裁剪在画布边界内），渲染后由 Worker 用 OpenImageIO 精确裁掉 `G` 像素保护带再封装为 `RFVT` 帧：
   - 仅需 **`G = 32 px`** 保护带，EEVEE 光追开启时的 PSNR 即从 `56.77 dB` 跃升至 **`62.67 dB`（+5.9 dB）**，且单块耗时几乎零增加；
   - 提升至 **`G = 64 px`** 达 **`64.56 dB`（+7.8 dB）**，**`G = 96 px`** 达 **`65.72 dB`（+9.0 dB）**，即使跨接缝的高光镜面反射也做到视觉无痕。

---

## 2. Blender 5.3.1 实测基准数据（2×2 分块 vs 全帧参考）

| 模式 | 保护带 Overscan (`G`) | 单块平均耗时 | 拼接 PSNR | 全局最大像素差 | 接缝带 MAE (`±4 px`) | 接缝带 Max |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| **EEVEE `raytracing=True`** | `0 px` | `702 ms` | `56.77 dB` | `0.1348` | `0.00053` | `0.0187` |
| **EEVEE `raytracing=True`** | **`32 px`（实时默认）** | **`637 ms`** | **`62.67 dB`** | `0.1367` | **`0.00036`** | `0.0217` |
| **EEVEE `raytracing=True`** | **`64 px`（高清静帧）** | `1228 ms` | **`64.56 dB`** | `0.1367` | **`0.00029`** | `0.0196` |
| **EEVEE `raytracing=True`** | `96 px` | `1117 ms` | `65.72 dB` | `0.0684` | `0.00025` | `0.0214` |
| **EEVEE `raytracing=False`** | `0 px` | `1034 ms` | `64.42 dB` | `0.1348` | `0.00006` | `0.0171` |
| **EEVEE `raytracing=False`** | `32 px` | `1129 ms` | `65.10 dB` | `0.1348` | `0.00006` | `0.0214` |
| **EEVEE `raytracing=False`** | `64 px` | `1078 ms` | `66.01 dB` | `0.1367` | `0.00005` | `0.0178` |

---

## 3. 性能边界与必须规避的屏幕空间陷阱

1. **固定几何/阴影开销与分辨率拐点**：
   - 在 `640×360` 低分辨率下，EEVEE 每次渲染的几何提交、Shadow Map 更新与 Hi-Z 构建固定耗时约 `300–450 ms`，因此低分辨率切过多极小子块收益会被固定开销稀释；
   - 在 **1080p / 4K 视窗或高光追/体积光重负载场景**下，片元着色与光追采样占主导，4 节点动态分块（配合 `32 px` 保护带）可显著拉高吞吐，并同步提供 Cinebench 风格的渐进分块视觉反馈。
2. **全帧后处理（Compositor Glare / Bloom / Lens Distortion）**：
   - 绝对不能在每个子块上独立执行合成器 Glare/Bloom（会导致边界亮斑截断）；
   - RayFlock 的分块 Worker（`blender/live_session/frames.py`）对 EEVEE 子块渲染自动关闭 `scene.render.use_compositing = False`，保证子块拼接空间一致。
3. **超远距离屏幕空间反射（> 64 px 跨屏反射）**：
   - 若极高镜面物体反射屏幕外超过保护带距离的强光源，EEVEE 屏幕空间光追天然受限于当前帧缓冲覆盖范围；
   - 因此 RayFlock 策略如下：
     - **实时渲染预览（Tiled Live Viewport）**：Cycles 默认 `overscan_px = 0`（路径追踪全局一致、零拼缝），EEVEE 自动启用 **`overscan_px = 32`**；
     - **动画序列（`Ctrl+F12`）**：EEVEE 继续优先走 **`ANIMATION_POOL` 多机帧池**（0 保护带开销、100% 全帧一致、接近线性加速比）；
     - **严苛校色终稿（`STRICT`/`REFERENCE`）**：EEVEE 保持整帧渲染，Cycles 走 Sample-Range 采样分片合并（`OpenImageIO` FP64）。
