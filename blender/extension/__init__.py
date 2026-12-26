# SPDX-License-Identifier: GPL-3.0-or-later
"""RayFlock for Blender. The extension only talks to the local Companion."""


def _classes():
    from . import operators, properties, ui

    return (properties.RayFlockPreferences, *operators.CLASSES,
            ui.RAYFLOCK_PT_view, ui.RAYFLOCK_PT_render)


def register():
    import bpy
    from .operators import load_pre

    for cls in _classes():
        bpy.utils.register_class(cls)
    bpy.app.handlers.load_pre.append(load_pre)


def unregister():
    import bpy
    from .operators import load_pre, runtime

    bpy.app.handlers.load_pre.remove(load_pre)
    runtime.reset()
    for cls in reversed(_classes()):
        bpy.utils.unregister_class(cls)
