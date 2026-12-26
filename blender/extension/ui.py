# SPDX-License-Identifier: GPL-3.0-or-later

from pathlib import Path
import textwrap

import bpy

from .operators import runtime
from .properties import preferences


def _message(layout, context, message, error=False):
    if message:
        col = layout.column(align=True)
        col.alert = error
        width = max(22, int(context.region.width / (7 * context.preferences.system.ui_scale)))
        for line in textwrap.wrap(message, width=width):
            col.label(text=line)


def _fleet(layout, context):
    row = layout.row(align=True)
    row.operator("rayflock.connect", text="Refresh Fleet" if runtime.fleet else "Connect",
                 icon="FILE_REFRESH" if runtime.fleet else "LINKED")
    row.operator("rayflock.monitor", text="Web Monitor", icon="URL")
    _message(layout, context, runtime.fleet)
    if runtime.tracker:
        box = layout.box()
        _message(box, context, runtime.tracker.status_line)
        box.operator("rayflock.cancel_render", text="Cancel Render", icon="CANCEL")
    else:
        _message(layout, context, runtime.message)
    if runtime.last_output_path and not runtime.tracker:
        row = layout.row(align=True)
        row.label(text=Path(runtime.last_output_path).name, icon="IMAGE_DATA")
        row.operator("rayflock.open_output", text="", icon="FILE_FOLDER")
    _message(layout, context, runtime.error, True)


def _jobs(layout, context, prefs):
    if hasattr(context.scene, "rayflock_use_cluster"):
        layout.prop(context.scene, "rayflock_use_cluster", toggle=True, icon="NETWORK_DRIVE")
    layout.prop(prefs, "fidelity_tier")
    grid = layout.grid_flow(columns=2, even_columns=True, align=True)
    for mode, title, icon, watch in (
        ("STILL_SINGLE", "Still", "RENDER_STILL", True),
        ("STILL_CLUSTER_CYCLES", "Cluster Cycles", "NETWORK_DRIVE", True),
        ("ANIMATION_POOL", "Animation", "RENDER_ANIMATION", True),
        ("RENDER_SET", "Render Set", "RENDERLAYERS", False),
    ):
        op = grid.operator("rayflock.submit", text=title, icon=icon)
        op.mode = mode
        op.watch = watch


def draw_render_menu(self, context):
    layout = self.layout
    if hasattr(context.scene, "rayflock_use_cluster"):
        badge = f" ({runtime.ready_workers}/{runtime.total_workers} ready)" if runtime.connected else ""
        layout.prop(context.scene, "rayflock_use_cluster",
                    text="Use RayFlock Cluster" + badge, icon="NETWORK_DRIVE")
        if context.scene.rayflock_use_cluster:
            op = layout.operator("rayflock.render_image", text="Render Image (RayFlock)", icon="RENDER_STILL")
            op.force_cluster = True
            op = layout.operator("rayflock.render_animation", text="Render Animation (RayFlock)", icon="RENDER_ANIMATION")
            op.force_cluster = True
            if runtime.tracker:
                layout.operator("rayflock.cancel_render", text="Cancel RayFlock Render", icon="CANCEL")
        layout.separator()


def draw_image_header(self, context):
    layout = self.layout
    if runtime.tracker:
        row = layout.row(align=True)
        row.label(text=runtime.tracker.status_line, icon="NETWORK_DRIVE")
        row.operator("rayflock.cancel_render", text="Cancel", icon="CANCEL")
    elif runtime.last_output_path:
        row = layout.row(align=True)
        row.label(text="RayFlock: " + Path(runtime.last_output_path).name, icon="CHECKMARK")
        row.operator("rayflock.open_output", text="", icon="FILE_FOLDER")


def draw_view3d_header(self, context):
    layout = self.layout
    if runtime.live and runtime.live.view.area == context.area:
        row = layout.row(align=True)
        row.label(text="RayFlock " + (runtime.live.status or "Live"), icon="NETWORK_DRIVE")
        prefs = preferences(context)
        row.operator("rayflock.toggle_tiles", text="",
                     icon="MESH_GRID", depress=bool(getattr(prefs, "show_tile_overlay", True)))
        row.operator("rayflock.stop_live", text="", icon="CANCEL")


class RAYFLOCK_PT_view(bpy.types.Panel):
    bl_label = "RayFlock"
    bl_space_type = "VIEW_3D"
    bl_region_type = "UI"
    bl_category = "RayFlock"

    def draw(self, context):
        prefs = preferences(context)
        layout = self.layout
        _fleet(layout, context)
        layout.separator()
        col = layout.column(align=True)
        col.enabled = not runtime.live
        col.prop(prefs, "live_mode", text="")
        col.prop(prefs, "tiled_live")
        if prefs.tiled_live:
            row = col.row(align=True)
            row.prop(prefs, "tile_cols", text="Cols")
            row.prop(prefs, "tile_rows", text="Rows")
        col.prop(prefs, "hijack_rendered_viewport")
        layout.prop(prefs, "progressive_live")
        layout.prop(prefs, "interactive_scale")
        layout.prop(prefs, "follow_viewport")
        layout.prop(prefs, "show_tile_overlay")
        layout.prop(prefs, "live_preview_samples")
        if context.scene.render.engine in {"BLENDER_EEVEE", "BLENDER_EEVEE_NEXT"}:
            layout.prop(prefs, "eevee_tile_overscan")
        if runtime.live:
            row = layout.row(align=True)
            row.operator("rayflock.stop_live", text="Stop Live", icon="PAUSE")
            row.operator("rayflock.force_resync", icon="FILE_REFRESH")
            _message(layout, context, runtime.live.status)
            if runtime.live.view.fallback:
                _message(layout, context, "Using Image Editor · " + runtime.live.view.fallback)
        else:
            layout.operator("rayflock.start_live", icon="PLAY")
        layout.separator()
        _jobs(layout, context, prefs)


class RAYFLOCK_PT_render(bpy.types.Panel):
    bl_label = "RayFlock Network Rendering"
    bl_space_type = "PROPERTIES"
    bl_region_type = "WINDOW"
    bl_context = "render"

    def draw(self, context):
        layout = self.layout
        _fleet(layout, context)
        _jobs(layout, context, preferences(context))
        layout.operator("rayflock.preflight", icon="CHECKMARK")
