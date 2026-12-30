# SPDX-License-Identifier: GPL-3.0-or-later
"""Blender 4.2–5.3+ RNA differences. Call only on Blender's main thread."""

import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

import bpy


def version_family():
    version = bpy.app.version[:2]
    if version < (4, 2):
        raise RuntimeError("RayFlock requires Blender 4.2 or newer")
    if version < (4, 4):
        return "v42"
    if version < (5, 0):
        return "v44"
    return "v50" if version < (5, 3) else "v53"


def get_eevee_engine_id(scene):
    return "BLENDER_EEVEE_NEXT" if bpy.app.version < (5, 0, 0) else "BLENDER_EEVEE"


def set_image_format(image_settings, fmt, color_depth=None, exr_codec=None, quality=None):
    if hasattr(image_settings, "media_type"):
        image_settings.media_type = "MULTI_LAYER_IMAGE" if fmt == "OPEN_EXR_MULTILAYER" else "IMAGE"
    image_settings.file_format = fmt
    if color_depth is not None:
        image_settings.color_depth = str(color_depth)
    if exr_codec is not None:
        image_settings.exr_codec = exr_codec
    if quality is not None:
        image_settings.quality = quality


def configure_cycles_sampling(scene, seed, total_samples, use_subset, offset, subset_len, pattern=None):
    """Lock the full sequence even when this worker owns only a subrange."""
    c = scene.cycles
    if total_samples <= 0 or (use_subset and (
            offset < 0 or subset_len <= 0 or offset + subset_len > total_samples)):
        raise ValueError("invalid Cycles sample interval")
    if use_subset and (version_family() == "v42" or not hasattr(c, "use_sample_subset")):
        raise ValueError("sample ranges require Blender 4.4+, schedule a single full frame")
    c.seed = seed
    c.use_animated_seed = False
    c.samples = total_samples
    c.time_limit = 0
    c.use_layer_samples = "IGNORE"
    c.use_adaptive_sampling = False
    c.use_denoising = False
    if hasattr(c, "use_sample_subset"):
        c.use_sample_subset = use_subset
        c.sample_offset = offset if use_subset else 0
        if use_subset:
            c.sample_subset_length = subset_len
    if (c.samples != total_samples or c.seed != seed or
            (use_subset and (c.sample_offset != offset or c.sample_subset_length != subset_len))):
        raise ValueError("Cycles clamped the requested seed or sample range")
    choices = ("TABULATED_SOBOL", "SOBOL_BURLEY", "BLUE_NOISE")
    if pattern == "BLUE_NOISE_PURE":
        pattern = "BLUE_NOISE"
    if pattern in choices[:2]:
        choices = choices[:2]  # Same sequence, different spelling across releases.
    elif pattern and pattern != "AUTOMATIC":
        choices = (pattern,)
    for candidate in choices:
        try:
            c.sampling_pattern = candidate
            return candidate
        except TypeError:
            continue
    raise ValueError(f"no supported Cycles sampling pattern in {choices}")


def blackwell_block(version, name, driver=""):
    if not re.search(r"blackwell|RTX\s*50\d\d|RTX\s*PRO\s*\d000", name, re.I):
        return ""
    if version[:2] == (4, 2):
        return "Blender 4.2 LTS does not support Blackwell Cycles"
    if version[:3] == (5, 3, 0):
        return "Blender 5.3.0 Blackwell bugs #166913/#166795, use 5.3.1+"
    if version[:2] not in ((4, 5), (5, 2)) and version < (5, 3, 1):
        return "Blackwell requires Blender 4.5 LTS, 5.2 LTS or 5.3.1+"
    minimum = 580 if version >= (5, 3, 1) else 570
    major = driver.split(".")[0]
    if major.isdigit() and int(major) < minimum:
        return f"Blackwell requires NVIDIA R{minimum}+ on this Blender release"
    return ""


def nvidia_devices(devices):
    """Match Cycles' PCI-based persistent IDs with the supervisor's NVML UUIDs."""
    if not any(d.type in ("CUDA", "OPTIX") for d in devices):
        return {}
    try:
        fields = "pci.bus_id,uuid,driver_version,ecc.errors.uncorrected.aggregate.total,memory.total,memory.free"
        query = subprocess.run(["nvidia-smi", "--query-gpu=" + fields, "--format=csv,noheader,nounits"],
                               check=True, capture_output=True, text=True, timeout=5)
    except (OSError, subprocess.SubprocessError):
        return {}
    result = {}
    for line in query.stdout.splitlines():
        row = [item.strip() for item in line.split(",")]
        if len(row) != 6:
            continue
        bus, uuid, driver, ecc, total, free = row
        info = {"uuid": uuid, "driver_version": driver, "vendor": "NVIDIA"}
        for key, value in (("ecc_uncorrected_errors", ecc), ("total_vram_mb", total), ("free_vram_mb", free)):
            if value.isdigit():
                info[key] = int(value)
        # NVML uses 00000000:01:00.0, Cycles uses ..._0000:01:00.
        address = bus.strip().lower().split(".")[0][-10:]
        if uuid and re.fullmatch("[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}", address):
            for device in devices:
                if device.type in ("CUDA", "OPTIX") and address in device.id.lower():
                    result[device.id] = info
    return result


def device_block(device, info):
    if info.get("ecc_uncorrected_errors"):
        return "NVIDIA reported uncorrected ECC errors"
    return blackwell_block(bpy.app.version, device.name, info.get("driver_version", ""))


def match_requested_device(device, info, requested, same_backend_count=0):
    ids = {device.id, info.get("uuid", device.id)}
    if requested is None or bool(ids & requested):
        return True, ids
    dev_id_lower = device.id.lower()
    matched = False
    for req in requested:
        if req.startswith(("AMD-DRM-", "INTEL-DRM-")):
            slot = req.split("-DRM-", 1)[1].lower()
            slot_base = slot.split(".")[0]
            if slot in dev_id_lower or (slot_base and slot_base in dev_id_lower):
                ids.add(req)
                matched = True
            elif (req.startswith("INTEL-DRM-") and device.type == "ONEAPI"
                  and same_backend_count == 1 and len(requested) == 1):
                ids.add(req)
                matched = True
    return matched, ids


def configure_cycles_device(scene, preferred_backend, gpu_uuids=None, cpu_threads=0):
    """None allows the preferred backend. An explicit empty allowlist selects CPU."""
    backend = (preferred_backend or "CPU").upper()
    scene.render.threads_mode = "FIXED" if cpu_threads else "AUTO"
    if cpu_threads:
        scene.render.threads = cpu_threads
    # Apply the owner's opt-out before probing or setting a possibly absent backend.
    if backend == "CPU" or (gpu_uuids is not None and len(gpu_uuids) == 0):
        scene.cycles.device = "CPU"
        return "CPU"
    prefs = bpy.context.preferences.addons["cycles"].preferences
    prefs.compute_device_type = backend
    prefs.refresh_devices()
    requested = set() if gpu_uuids is None else set(gpu_uuids)
    hardware = nvidia_devices(prefs.devices)
    same_backend_count = sum(1 for d in prefs.devices if d.type == backend)
    selected = set()
    for device in prefs.devices:
        info = hardware.get(device.id, {})
        matched, ids = match_requested_device(
            device, info, None if gpu_uuids is None else requested, same_backend_count)
        device.use = device.type == backend and matched
        if device.use:
            blocked = device_block(device, info)
            if blocked:
                raise RuntimeError(blocked)
            selected.update(ids)
    if not selected or requested - selected:
        raise RuntimeError(f"requested {backend} devices unavailable: {sorted(requested - selected)}")
    scene.cycles.device = "GPU"
    return backend


def is_software_renderer(renderer):
    return any(tag in renderer.lower() for tag in (
        "llvmpipe", "lavapipe", "swrast", "swiftshader", "mesa software", "software rasterizer",
    ))


def metal_unavailable():
    # Blender aborts in gpu.init() instead of raising if macOS has no default
    # Metal device (e.g. a CPU-only sandbox). Check the system framework first.
    if sys.platform != "darwin":
        return False
    import ctypes

    metal = ctypes.CDLL("/System/Library/Frameworks/Metal.framework/Metal")
    metal.MTLCreateSystemDefaultDevice.restype = ctypes.c_void_p
    return not metal.MTLCreateSystemDefaultDevice()


def check_gpu_hardware_guard(require_hw_gpu=True):
    import gpu

    try:
        if metal_unavailable():
            raise RuntimeError("no default Metal device")
        if hasattr(gpu, "init"):
            gpu.init()
            renderer = gpu.platform.renderer_get() or ""
        else:
            try:
                renderer = gpu.platform.renderer_get() or ""
            except SystemError:
                # Blender 4.2-5.1 lack public gpu.init(); bootstrap context via minimal EEVEE render.
                scene = bpy.context.scene
                orig_eng, orig_x, orig_y, orig_s = (
                    scene.render.engine, scene.render.resolution_x,
                    scene.render.resolution_y, scene.eevee.taa_render_samples,
                )
                try:
                    scene.render.engine = get_eevee_engine_id(scene)
                    scene.render.resolution_x = scene.render.resolution_y = 16
                    scene.eevee.taa_render_samples = 1
                    bpy.ops.render.render(write_still=False)
                finally:
                    scene.render.engine = orig_eng
                    scene.render.resolution_x, scene.render.resolution_y = orig_x, orig_y
                    scene.eevee.taa_render_samples = orig_s
                renderer = gpu.platform.renderer_get() or ""
    except (OSError, RuntimeError, SystemError, ValueError) as error:
        print(f"GPU initialization failed: {error}", file=sys.stderr)
        renderer = ""
    if require_hw_gpu and (not renderer or is_software_renderer(renderer)):
        print(f"Hardware GPU required, renderer={renderer!r}", file=sys.stderr, flush=True)
        sys.exit(78)
    return renderer


def get_compositor_trees(scene):
    """Return each root/effect and nested compositor group once, including muted groups."""
    roots = [getattr(scene, "node_tree", None), getattr(scene, "compositing_node_group", None)]
    roots.extend(effect.node_group for effect in getattr(scene, "compositor_effects", ()))
    trees = []
    for tree in roots:
        if tree is not None and tree not in trees:
            trees.append(tree)
            roots.extend(node.node_tree for node in tree.nodes if node.type == "GROUP")
    return trees


def _filename(name, default):
    # File names and slot names may themselves contain absolute paths or '../'.
    return re.sub(r'[^\w. #()-]', "_", name).strip(". ") or default


def redirect_file_output_nodes(scene, sandbox_output_dir):
    dirs = []
    root = Path(sandbox_output_dir).resolve()
    for tree in get_compositor_trees(scene):
        for node in tree.nodes:
            if node.type != "OUTPUT_FILE":
                continue
            root.mkdir(parents=True, exist_ok=True)
            directory = tempfile.mkdtemp(prefix="output_", dir=root) + os.sep
            if hasattr(node, "directory"):
                node.directory = directory
                node.file_name = _filename(node.file_name, "frame_")
                for i, item in enumerate(node.file_output_items):
                    item.name = _filename(item.name, f"pass_{i}")
            else:
                node.base_path = directory
                for i, slot in enumerate(node.file_slots):
                    slot.path = _filename(slot.path, f"pass_{i}_")
            dirs.append(directory)
    return dirs


def configure_denoise_node(node, hdr=True, prefilter="ACCURATE", quality="HIGH"):
    for name, value in (("HDR", hdr), ("Prefilter", prefilter), ("Quality", quality)):
        socket = node.inputs.get(name)
        if socket is not None:
            try:
                socket.default_value = value
            except TypeError:
                socket.default_value = value.replace("_", " ").title()
        elif hasattr(node, name.lower()):
            setattr(node, name.lower(), value)
        elif name == "HDR" and hasattr(node, "use_hdr"):
            node.use_hdr = hdr


def matrix_world(values):
    from mathutils import Matrix

    if len(values) != 16:
        raise ValueError("matrix_world needs 16 row-major numbers")
    return Matrix([values[i:i+4] for i in range(0, 16, 4)])


def set_camera_projection_from_patch(cam_obj, patch_dict):
    cam = cam_obj.data
    if "matrix_world" in patch_dict:
        cam_obj.matrix_world = matrix_world(patch_dict["matrix_world"])
    if "is_ortho" in patch_dict:
        cam.type = "ORTHO" if patch_dict["is_ortho"] else "PERSP"
    if patch_dict.get("follow_view3d"):
        cam.sensor_fit = "AUTO"
        cam.sensor_width = 72.0
    elif "sensor_width" in patch_dict:
        cam.sensor_width = patch_dict["sensor_width"] or 36.0
    if "lens_mm" in patch_dict:
        cam.lens = patch_dict["lens_mm"]
    if "matrix_world" in patch_dict and "is_ortho" in patch_dict:
        # Complete Go CameraPatch snapshots omit zero-valued shifts.
        cam.shift_x = patch_dict.get("shift_x", 0)
        cam.shift_y = patch_dict.get("shift_y", 0)
    for key in ("ortho_scale", "shift_x", "shift_y", "clip_start", "clip_end"):
        if key in patch_dict:
            setattr(cam, key, patch_dict[key])
