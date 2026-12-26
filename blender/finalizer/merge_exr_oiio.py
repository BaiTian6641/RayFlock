# SPDX-License-Identifier: GPL-3.0-or-later
"""Merge the manager's accepted slices. Supply slices[{exr_path,sample_start,sample_count}]
and merged_exr_path (or output_path/output_dir) after Blender's -- separator.
"""

from contextlib import ExitStack
from pathlib import Path
import sys
import time

import numpy as np
import OpenImageIO as oiio

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from runtime import common

DISCRETE = {"IndexOB", "IndexMA", "ObjectIndex", "MaterialIndex", "Vector"}
DEPTH = {"Depth", "DenoisingDepth"}


def part_name(spec):
    return spec.get_string_attribute("name") or spec.get_string_attribute("oiio:subimagename")


def channel_pass(spec, channel):
    """Recover (view layer, pass) from qualified channels or a named multipart image."""
    stem, _, component = channel.rpartition(".")
    if component not in ("R", "G", "B", "A", "X", "Y", "Z", "W", "V", "U"):
        stem = channel
    if not stem:
        stem = part_name(spec) or ("Depth" if component == "Z" else "Combined")
    layer, _, name = stem.rpartition(".")
    return layer, name


def specs_for(source):
    specs = []
    while source.seek_subimage(len(specs), 0):
        spec = oiio.ImageSpec(source.spec())
        if spec.deep or spec.depth != 1:
            raise ValueError("expected flat 2D EXR contributions")
        specs.append(spec)
    if not specs:
        raise ValueError("empty EXR")
    return specs


def inspect_exr(path):
    source = oiio.ImageInput.open(str(path))
    if not source:
        raise OSError(f"cannot open {path}: {oiio.geterror()}")
    try:
        return specs_for(source)
    finally:
        source.close()


def pass_names(specs):
    return list(dict.fromkeys(".".join(filter(None, channel_pass(sp, ch)))
                              for sp in specs for ch in sp.channelnames))


def layout(spec):
    return (part_name(spec), spec.channelnames, spec.x, spec.y, spec.width, spec.height,
            spec.full_x, spec.full_y, spec.full_width, spec.full_height)


def sample_counts(slices, expected=None):
    if not slices:
        raise ValueError("no EXR contributions")
    counts = [item["sample_count"] for item in slices]
    if any(type(count) is not int or count <= 0 for count in counts):
        raise ValueError("sample_count must be a positive integer")
    if expected and sum(counts) != expected:
        raise ValueError("incomplete sample coverage")
    if any("sample_start" in item for item in slices):
        intervals = sorted((item["sample_start"], item["sample_count"]) for item in slices)
        end = 0 if expected else intervals[0][0]
        for start, count in intervals:
            if type(start) is not int or start < 0 or start != end:
                raise ValueError("gap or overlap in sample ranges")
            end += count
    return counts


def read_rows(source, index, spec, first, last, begin, end):
    if spec.tile_width:
        data = source.read_image(index, 0, begin, end, oiio.FLOAT)
        if data is not None:
            return data[first-spec.y:last-spec.y]
    else:
        data = source.read_scanlines(index, 0, first, last, 0, begin, end, oiio.FLOAT)
        if data is not None:
            return data
    raise OSError(source.geterror() or "failed reading EXR pixels")


def reduce_rows(sources, specs, counts, index, first, last, classes, depths):
    spec = specs[index]
    shape = (last - first, spec.width, spec.nchannels)
    result = np.zeros(shape, dtype=np.float64)
    discrete = {}
    minima = []
    for ci, (layer, kind) in enumerate(classes[index]):
        if kind in DEPTH:
            minima.append(ci)
            result[:, :, ci] = np.inf
        elif kind in DISCRETE:
            discrete.setdefault(layer, []).append(ci)
    best_depth = {layer: np.full(shape[:2], np.inf) for layer in discrete if layer in depths}
    largest = counts.index(max(counts))
    total = sum(counts)
    for k, source in enumerate(sources):
        pixels = read_rows(source, index, spec, first, last, 0, spec.nchannels)
        for ci, (_, kind) in enumerate(classes[index]):
            # Linear, premultiplied, including alpha and *all* XYZ normal components.
            dst = result[:, :, ci]
            if ci in minima:
                np.minimum(dst, pixels[:, :, ci], out=dst)
            elif kind not in DISCRETE:
                dst += pixels[:, :, ci].astype(np.float64) * (counts[k] / total)
        for layer, channels in discrete.items():
            if layer not in depths:
                if k == largest:
                    result[:, :, channels] = pixels[:, :, channels]
                continue
            part, z = depths[layer]
            if part == index:
                depth = pixels[:, :, z]
            else:
                depth = read_rows(source, part, specs[part], first, last, z, z+1)[:, :, 0]
            closer = (depth < best_depth[layer]) if k else np.ones(shape[:2], dtype=bool)
            best_depth[layer][closer] = depth[closer]
            for ci in channels:
                np.copyto(result[:, :, ci], pixels[:, :, ci], where=closer)
    return result.astype(np.float32)


def merge(slices, destination, total_samples=None):
    start = time.perf_counter()
    counts = sample_counts(slices, total_samples)
    with ExitStack() as stack:
        sources = []
        for item in slices:
            source = oiio.ImageInput.open(str(item["exr_path"]))
            if not source:
                raise OSError(oiio.geterror())
            stack.callback(source.close)
            current = specs_for(source)
            if not sources:
                specs = current
            elif list(map(layout, current)) != list(map(layout, specs)):
                raise ValueError("mismatched EXR parts, channels or windows")
            sources.append(source)

        classes = []
        depths = {}
        for i, spec in enumerate(specs):
            if layout(spec)[2:] != layout(specs[0])[2:]:
                raise ValueError("inconsistent EXR render windows")
            channels = []
            for ci, name in enumerate(spec.channelnames):
                layer, kind = channel_pass(spec, name)
                kind = kind.replace(" ", "")
                if kind.startswith(("CryptoObject", "CryptoMaterial", "CryptoAsset")):
                    raise ValueError("Cryptomatte requires a single full frame")
                channels.append((layer, kind))
                if kind == "Depth":
                    depths[layer] = (i, ci)
            classes.append(channels)

        outputs = []
        for spec in specs:
            out_spec = oiio.ImageSpec(spec)
            out_spec.set_format(oiio.FLOAT)
            out_spec.tile_width = out_spec.tile_height = out_spec.tile_depth = 0
            out_spec.attribute("compression", "zip")
            for attr in spec.extra_attribs:
                if attr.name.startswith("cycles.") and attr.name.endswith(".samples"):
                    out_spec.attribute(attr.name, str(sum(counts)))
            outputs.append(out_spec)

        with common.atomic_path(destination) as path:
            out = oiio.ImageOutput.create(str(path))
            if not out or not out.open(str(path), tuple(outputs) if len(outputs) > 1 else outputs[0]):
                raise OSError(out.geterror() if out else oiio.geterror())
            try:
                for i, spec in enumerate(outputs):
                    if i and not out.open(str(path), spec, "AppendSubimage"):
                        raise OSError(out.geterror())
                    # Bound accumulator memory independently of sample count and frame height.
                    step = spec.height if specs[i].tile_width else 64
                    for first in range(spec.y, spec.y + spec.height, step):
                        last = min(first + step, spec.y + spec.height)
                        rows = reduce_rows(sources, specs, counts, i, first, last, classes, depths)
                        if not out.write_scanlines(first, last, 0, rows):
                            raise OSError(out.geterror())
            finally:
                if not out.close():
                    raise OSError(out.geterror())
    return {"merged_exr_path": str(destination), "total_samples": sum(counts),
            "subimages": [part_name(sp) for sp in outputs], "passes": pass_names(outputs),
            "width": specs[0].width, "height": specs[0].height, "duration_ms": common.elapsed_ms(start)}


def main():
    spec = common.read_spec()
    path = spec.get("merged_exr_path") or common.output_path(spec, "merged", "OPEN_EXR_MULTILAYER")
    return merge(spec["slices"], path, spec.get("total_samples"))


if __name__ == "__main__":
    common.run_cli("RAYFLOCK_MERGE_JSON:", main)
