# SPDX-License-Identifier: GPL-3.0-or-later
"""RayFlock for Blender. The extension only talks to the local Companion."""

import sys

_KEYMAPS = []


def _classes():
    from . import operators, properties, ui

    return (properties.RayFlockPreferences, *operators.CLASSES,
            ui.RAYFLOCK_PT_view, ui.RAYFLOCK_PT_render)


def _register_keymaps():
    import bpy

    wm = bpy.context.window_manager
    kc = wm.keyconfigs.addon if wm else None
    if not kc:
        return
    km = kc.keymaps.new(name="Screen", space_type="EMPTY")
    _KEYMAPS.append((km, km.keymap_items.new("rayflock.render_image", type="F12", value="PRESS")))
    _KEYMAPS.append((km, km.keymap_items.new("rayflock.render_animation", type="F12", value="PRESS", ctrl=True)))
    if sys.platform == "darwin":
        _KEYMAPS.append((km, km.keymap_items.new("rayflock.render_animation", type="F12", value="PRESS", oskey=True)))


def _unregister_keymaps():
    for km, kmi in _KEYMAPS:
        try:
            km.keymap_items.remove(kmi)
        except Exception:
            pass
    _KEYMAPS.clear()


def register():
    import bpy
    from . import properties, ui
    from .operators import load_post, load_pre, start_auto_connect, start_shading_watch

    for cls in _classes():
        bpy.utils.register_class(cls)
    properties.register_scene_props()
    bpy.types.TOPBAR_MT_render.prepend(ui.draw_render_menu)
    bpy.types.IMAGE_HT_header.append(ui.draw_image_header)
    bpy.types.VIEW3D_HT_header.append(ui.draw_view3d_header)
    _register_keymaps()
    bpy.app.handlers.load_pre.append(load_pre)
    bpy.app.handlers.load_post.append(load_post)
    if not bpy.app.background:
        start_auto_connect(first_interval=0.4)
        start_shading_watch()


def unregister():
    import bpy
    from . import properties, ui
    from .operators import load_post, load_pre, runtime, stop_auto_connect, stop_shading_watch

    stop_shading_watch()
    stop_auto_connect()
    if load_post in bpy.app.handlers.load_post:
        bpy.app.handlers.load_post.remove(load_post)
    if load_pre in bpy.app.handlers.load_pre:
        bpy.app.handlers.load_pre.remove(load_pre)
    _unregister_keymaps()
    try:
        bpy.types.VIEW3D_HT_header.remove(ui.draw_view3d_header)
    except Exception:
        pass
    try:
        bpy.types.IMAGE_HT_header.remove(ui.draw_image_header)
    except Exception:
        pass
    try:
        bpy.types.TOPBAR_MT_render.remove(ui.draw_render_menu)
    except Exception:
        pass
    properties.unregister_scene_props()
    runtime.reset()
    for cls in reversed(_classes()):
        bpy.utils.unregister_class(cls)
