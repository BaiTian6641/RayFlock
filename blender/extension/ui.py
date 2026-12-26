# SPDX-License-Identifier: GPL-3.0-or-later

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
    _message(layout, context, runtime.message)
    _message(layout, context, runtime.error, True)


def _jobs(layout, prefs):
    layout.prop(prefs, "fidelity_tier")
    grid = layout.grid_flow(columns=2, even_columns=True, align=True)
    for mode, title, icon in (
        ("STILL_SINGLE", "Still", "RENDER_STILL"),
        ("STILL_CLUSTER_CYCLES", "Cluster Cycles", "NETWORK_DRIVE"),
        ("ANIMATION_POOL", "Animation", "RENDER_ANIMATION"),
        ("RENDER_SET", "Render Set", "RENDERLAYERS"),
    ):
        grid.operator("rayflock.submit", text=title, icon=icon).mode = mode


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
        col = layout.column()
        col.enabled = not runtime.live
        col.prop(prefs, "live_mode", text="")
        layout.prop(prefs, "follow_viewport")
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
        _jobs(layout, prefs)


class RAYFLOCK_PT_render(bpy.types.Panel):
    bl_label = "RayFlock Network Rendering"
    bl_space_type = "PROPERTIES"
    bl_region_type = "WINDOW"
    bl_context = "render"

    def draw(self, context):
        layout = self.layout
        _fleet(layout, context)
        _jobs(layout, preferences(context))
        layout.operator("rayflock.preflight", icon="CHECKMARK")
