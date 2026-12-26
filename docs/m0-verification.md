# RayFlock Phase M0 — Empirical Verification Report (Blender 5.3.1 + Hardware Baseline)

> **Date**: 2026-12-25  
> **Local Test Host**: Apple M1 (8-core GPU, 16 GB UMA, macOS arm64), Blender **5.3.1** (Python 3.13.13, NumPy 2.3.4, OpenImageIO **3.1.16.0**), Go **1.27.5**, Node **v26.15.1**  
> **Remote Blackwell Probe Host**: `fedora-ms-02-ultra` (`192.168.8.235`), **NVIDIA RTX PRO 4000 Blackwell SFF Edition** (`24467 MiB`, Driver `620.85.02`, 70W TDP)  
> **Remote Ryzen Probe Host**: `polar@192.168.8.130` (AMD Ryzen AI MAX+ PRO 395 w/ Radeon 8060S, Ubuntu Linux, Blender **5.3.1** `/snap/bin/blender`)  
> **Remote Mac Studio Host**: `flare@Flares-Mac-Studio.local` (Apple M2 Ultra, 64 GB UMA)

---

## 1. Summary of Empirical Experiments (E03–E11)

| Experiment | Scope | Result | Key Metrics |
| :--- | :--- | :---: | :--- |
| **E03 / E04** | `use_sample_subset` asymmetric slicing (`32 + 96 spp`) + OpenImageIO multi-part FP64 pass-aware merge vs. single-pass `128 spp` (Metal GPU, premultiplied alpha) | **PASS** | RGB **PSNR = 148.89 dB**, **SSIM = 1.000000**, `|Δμ| = 0.0`, `max_abs_diff = 1e-6`; Alpha `max_diff = 0.0`; Black/White/Cyan-Red composites all **148.9 dB / SSIM 1.000000** (exceeds Gate 4A & Gate 4B) |
| **E06 / E07** | Persistent Data (`use_persistent_data=True`) warm interactive renders + readback latency (640×360, Metal GPU) | **PASS** | Cold `1786.75 ms` → Warm **P50 = 348.10 ms** (**5.13× speedup**), **P95 = 417.73 ms** (meets `P50 ≤ 500 ms`, `P95 ≤ 1200 ms` even on M1 8-core); 6/6 unique changing frames; WebP avg `~40 KB` |
| **E08 / E09** | `ReplayEngine(bpy.types.RenderEngine)` (`RenderResult.load_from_file`) vs. `CompositorNodeImage` fallback under Blender 5.3.1 `scene.compositing_node_group` + `CompositorNodeGlare` + `scene.compositor_effects` + `AgX` | **PASS (`REPLAY_ENGINE` locked)** | `ReplayEngine` vs. direct render: **PSNR = 120.0 dB, max_abs_diff = 0.0, mean_delta = 0.0** (bit-exact). `CompositorNodeImage` fallback degraded to `2.45 dB` when view layers are disabled under 5.3 `compositor_effects`. **Decision: Lock `ReplayEngine` as default Finalizer path.** |
| **E11** | `save_as_mainfile(copy=True, relative_remap=False)` + 3-level nested Linked `.blend` DAG (`main → lib_asset → lib_mat`) + UDIM `1001/1002` + Library Override + dirty unsaved image detection | **PASS** | Original source directory deleted prior to reload; **0 missing libraries**, UDIM tiles `1001/1002` resolved via POSIX `//../udim/...`, Library Override intact (`x = 1.5`), dirty image detected |
| **E10** | `scripts/m0/blackwell_probe.py` executed on live `192.168.8.235` | **PASS (HW verified)** | `NVIDIA RTX PRO 4000 Blackwell SFF Edition` (`GPU-c199cc33-36bf-1de0-a113-4b0beb027ca9`), Driver `620.85.02` (satisfies R580+ CUDA 13 gate), `24467 MiB`, `70.00 W`, `0` uncorrected ECC errors |

---

## 2. Critical Blender 5.3.1 API Gotchas Verified in M0 (Mandatory for Wave 1–2 Streams)

Every downstream implementation in `blender/adapters/`, `blender/runtime/`, `blender/live_session/`, and `blender/finalizer/` **MUST** obey these empirically confirmed Blender 5.3.1 behaviors:

1. **Multi-Part OpenEXR Subimages (CRITICAL)**:
   - Blender 5.3.1 `OPEN_EXR_MULTILAYER` writes **multi-part OpenEXR files** where each render pass lives in its own subimage (`subimage 0`: `ViewLayer.Combined`, `subimage 1`: `ViewLayer.Depth`, `subimage 2`: `ViewLayer.Normal`, `subimage 3`: `ViewLayer.Denoising Albedo`, `subimage 4`: `ViewLayer.Denoising Specular Albedo`, `subimage 5`: `ViewLayer.Denoising Normal`, `subimage 6`: `ViewLayer.Denoising Roughness`, `subimage 7`: `ViewLayer.Denoising Depth`).
   - `oiio.ImageBuf(path)` reads only `subimage 0` by default! `merge_exr_oiio.py` MUST iterate all subimages via `oiio.ImageInput.seek_subimage(idx, 0)` and write all subimages back with `oiio.ImageOutput.open(path, tuple(specs))` + `out.open(path, spec, "AppendSubimage")` (string mode in OIIO 3.1 Python bindings), preserving every subimage `name` attribute so `ReplayEngine` (`RenderResult.load_from_file`) reloads all passes cleanly.
2. **`ImageFormatSettings.media_type` Split in Blender 5.0+**:
   - Both `scene.render.image_settings` and `CompositorNodeOutputFile.format` expose `media_type ∈ {'IMAGE', 'MULTI_LAYER_IMAGE', 'VIDEO'}`.
   - Setting `file_format = 'OPEN_EXR_MULTILAYER'` raises `TypeError` unless `media_type = 'MULTI_LAYER_IMAGE'` is set first.
   - Setting `file_format = 'PNG'` / `'WEBP'` / `'OPEN_EXR'` on a node whose `media_type` is `'MULTI_LAYER_IMAGE'` raises `TypeError` unless `media_type = 'IMAGE'` is set first.
3. **`cycles.sampling_pattern` Enum Rename in Blender 5.x**:
   - Blender 5.3.1 exposes `('AUTOMATIC', 'TABULATED_SOBOL', 'BLUE_NOISE')` (`'SOBOL_BURLEY'` raises `TypeError`).
   - Adapters must select `'TABULATED_SOBOL'` on 5.x and `'SOBOL_BURLEY'` on 4.4–4.5.
4. **Headless `--background` `CompositorNodeViewer` Limitation in Blender 5.3.1**:
   - In Blender 5.3.1 `--background` mode, `bpy.data.images['Viewer Node']` stays `256×256` all-zeros (both GPU and CPU compositor) because headless render skips viewer evaluation.
   - **Verified Live Readback Strategy**: Use `Viewer Node` only when it reports non-zero pixels matching render dimensions; otherwise automatically fall back to `RenderResult.save_render()` onto tmpfs (`/dev/shm` on Linux, RAM/temp dir on macOS/Windows) writing uncompressed 16-bit half-float `OPEN_EXR` (for linear HDR `RGBA16F_ZSTD` to Blender native AgX Image Editor) and/or `WEBP` (`WebP_SDR8` for Web Monitor).
5. **Headless `gpu.platform.renderer_get()` Requires `gpu.init()` in 5.3.1**:
   - Calling `gpu.platform.renderer_get()` in `--background` raises `SystemError: GPU functions for drawing requires the gpu module to be initialized. See gpu.init.` unless `gpu.init()` is invoked first (guarded with `if hasattr(gpu, "init"): gpu.init()`).
6. **Blender 5.3 Compositor APIs**:
   - `Scene.node_tree` is removed (`hasattr(scene, "node_tree") == False`).
   - `Scene.compositing_node_group` works (with 6.0 deprecation warning) alongside the new `Scene.compositor_effects` stack (`SceneCompositorEffects.new(name)` → `.node_group`, `.enable_for_render`, `.enable_for_preview`).
   - `CompositorNodeOutputFile` uses `.directory` (with trailing path separator), `.file_name`, and `.file_output_items.new("RGBA", name=...)`.
   - `CompositorNodeDenoise` (`HDR`, `Prefilter`, `Quality`) and `CompositorNodeGlare` (`Type`, `Threshold`, `Strength`, ...) use node input sockets rather than node properties.
7. **Finalizer Default Path Decision**:
   - **`ReplayEngine(bpy.types.RenderEngine)` + `RenderResult.load_from_file()`** is **empirically verified bit-exact (PSNR 120 dB, 0.0 diff)** with Blender 5.3.1 `scene.compositing_node_group` + `scene.compositor_effects` + `Glare` + `AgX` + `CompositorNodeOutputFile` redirection, and is locked as RayFlock's primary Finalizer path (`REPLAY_VERIFIED`).
