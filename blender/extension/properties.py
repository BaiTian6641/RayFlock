# SPDX-License-Identifier: GPL-3.0-or-later

import bpy
from bpy.props import BoolProperty, EnumProperty, StringProperty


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
        description="Companion secret file or discovery JSON with address and token",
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
        items=[("IMAGE_EDITOR", "Image Editor", "Dock a color-managed preview"),
               ("POST_VIEW_OVERLAY", "Viewport Overlay", "Show the remote frame under 3D gizmos")],
        default="IMAGE_EDITOR",
    )
    follow_viewport: BoolProperty(
        name="Follow Viewport", default=False,
        description="Track the 3D view instead of the scene camera",
    )

    def draw(self, context):
        layout = self.layout
        layout.use_property_split = True
        layout.prop(self, "endpoint")
        layout.prop(self, "token_file")
        layout.prop(self, "fidelity_tier")
        layout.prop(self, "live_mode")
        layout.prop(self, "follow_viewport")
        layout.operator("rayflock.connect")
