# SPDX-License-Identifier: GPL-3.0-or-later

import bpy
from bpy.props import BoolProperty, EnumProperty, FloatProperty, IntProperty, StringProperty


def preferences(context):
    entry = context.preferences.addons.get(__package__)
    if not entry:
        raise RuntimeError("Enable RayFlock in Blender Preferences")
    return entry.preferences


class RayFlockPreferences(bpy.types.AddonPreferences):
    bl_idname = __package__

    endpoint: StringProperty(
        name="Companion URL",
        description="http+unix:///path/to/socket or http://127.0.0.1:port. Leave blank for discovery",
    )
    token_file: StringProperty(
        name="Token or Discovery File", subtype="FILE_PATH",
        description="Leave blank to find rayflock/companion.json in your user configuration directory",
    )
    rayflock_scripts_dir: StringProperty(
        name="RayFlock Scripts", subtype="DIR_PATH",
        description="Trusted absolute path to the Blender scripts containing asset_tracer. "
                    "Leave blank to use RAYFLOCK_BLENDER_SCRIPTS or the sibling scripts",
    )
    fidelity_tier: EnumProperty(
        name="Fidelity",
        items=[("PREVIEW", "Preview", "Interactive previews"),
               ("VISUAL", "Visual", "Visually matched devices"),
               ("STRICT", "Strict", "Certified device group and backend"),
               ("REFERENCE", "Reference", "Fixed device and build")],
        default="VISUAL",
    )
    live_mode: EnumProperty(
        name="Live View",
        items=[("POST_VIEW_OVERLAY", "Viewport Overlay", "Render directly inside the active 3D Viewport"),
               ("IMAGE_EDITOR", "Image Editor", "Dock a separate color-managed preview")],
        default="POST_VIEW_OVERLAY",
    )
    follow_viewport: BoolProperty(
        name="Follow Viewport", default=False,
        description="Track the 3D view instead of the scene camera",
    )
    hijack_rendered_viewport: BoolProperty(
        name="Take Over Rendered Shading", default=True,
        description="Automatically route 3D Viewport Rendered shading mode to RayFlock tiled cluster rendering",
    )
    tiled_live: BoolProperty(
        name="Cluster Tile Partitioning", default=True,
        description="Distribute live viewport tiles across ready cluster nodes (turn off for single-node full-frame progressive rendering)",
    )
    tile_cols: IntProperty(
        name="Tile Columns (0=Auto)", default=0, min=0, max=16,
        description="Override live tile grid columns (0 = automatic based on cluster size)",
    )
    tile_rows: IntProperty(
        name="Tile Rows (0=Auto)", default=0, min=0, max=16,
        description="Override live tile grid rows (0 = automatic based on cluster size)",
    )
    progressive_live: BoolProperty(
        name="Progressive Sample Streaming", default=True,
        description="Stream samples progressively from 0 to target inside every tile or frame",
    )
    interactive_scale: FloatProperty(
        name="Orbit Preview Scale", default=0.5, min=0.25, max=1.0, subtype="FACTOR",
        description="Low-resolution scale factor for fast blurry preview while actively rotating the 3D Viewport",
    )
    show_tile_overlay: BoolProperty(
        name="Cinebench Tile Overlay", default=True,
        description="Draw color-coded worker brackets and node labels over active tiles in the 3D Viewport",
    )
    live_preview_samples: IntProperty(
        name="Live Preview Samples", default=16, min=1, max=512,
        description="Target samples when the 3D Viewport settles after camera movement",
    )
    eevee_tile_overscan: IntProperty(
        name="EEVEE Tile Overscan (px)", default=32, min=0, max=128,
        description="Guard-band pixels around EEVEE tiles to eliminate screen-space raytracing seams",
    )
    auto_connect: BoolProperty(
        name="Auto-Connect on Startup", default=True,
        description="Automatically connect to the local RayFlock Companion and refresh cluster readiness",
    )
    auto_open_render_view: BoolProperty(
        name="Show Result in Image Editor", default=True,
        description="Automatically open Blender's Image Editor to display live render progress and finished frames",
    )

    def draw(self, context):
        layout = self.layout
        layout.use_property_split = True
        layout.prop(self, "endpoint")
        layout.prop(self, "token_file")
        layout.prop(self, "rayflock_scripts_dir")
        layout.prop(self, "fidelity_tier")
        layout.prop(self, "live_mode")
        layout.prop(self, "follow_viewport")
        layout.prop(self, "hijack_rendered_viewport")
        layout.prop(self, "tiled_live")
        if self.tiled_live:
            row = layout.row(align=True)
            row.prop(self, "tile_cols")
            row.prop(self, "tile_rows")
        layout.prop(self, "progressive_live")
        layout.prop(self, "interactive_scale")
        layout.prop(self, "show_tile_overlay")
        layout.prop(self, "live_preview_samples")
        layout.prop(self, "eevee_tile_overscan")
        layout.prop(self, "auto_connect")
        layout.prop(self, "auto_open_render_view")
        layout.operator("rayflock.connect")


def register_scene_props():
    bpy.types.Scene.rayflock_use_cluster = BoolProperty(
        name="Use RayFlock Cluster",
        default=True,
        description="Route Render Image (F12) and Render Animation (Ctrl+F12) to the RayFlock cluster",
    )


def unregister_scene_props():
    if hasattr(bpy.types.Scene, "rayflock_use_cluster"):
        del bpy.types.Scene.rayflock_use_cluster
