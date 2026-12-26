# SPDX-License-Identifier: GPL-3.0-or-later
"""Blender camera and RegionView3D projections in CameraPatch coordinates."""

SENSOR_WIDTH = 72.0


def row_major(matrix):
    return [float(value) for row in matrix for value in row]


def camera_patch(camera):
    data = camera.data
    if data.type not in {"ORTHO", "PERSP"}:
        raise ValueError("Live View requires a perspective or orthographic camera")
    return {
        "name": camera.name, "matrix_world": row_major(camera.matrix_world),
        "lens_mm": data.lens, "sensor_width": data.sensor_width,
        "clip_start": data.clip_start, "clip_end": data.clip_end,
        "is_ortho": data.type == "ORTHO", "ortho_scale": data.ortho_scale,
        "shift_x": data.shift_x, "shift_y": data.shift_y, "follow_view3d": False,
    }


def viewport_patch(space, rv3d, camera=None):
    """The worker sets sensor_fit=AUTO. Shifts use the longer image side.

    The perspective matrix has positive center offsets in column 2, whereas
    the orthographic matrix has negative offsets in column 3. Reading the
    actual window matrix also handles camera-view zoom and pan.
    """
    in_camera = rv3d.view_perspective == "CAMERA" and camera is not None
    data = camera.data if in_camera else space
    ortho = data.type == "ORTHO" if in_camera else rv3d.view_perspective == "ORTHO"
    lens = data.lens
    scale = data.ortho_scale if in_camera else 0.0
    shift_x = shift_y = 0.0
    window = getattr(rv3d, "window_matrix", None)
    if window is not None and window[0][0] > 0 and window[1][1] > 0:
        xx, yy = window[0][0], window[1][1]
        fit = min(xx, yy)
        if ortho:
            scale = 2.0 / fit
            shift_x, shift_y = -window[0][3], -window[1][3]
        else:
            lens = SENSOR_WIDTH * fit / 2.0
            shift_x, shift_y = window[0][2], window[1][2]
        shift_x *= fit / (2.0 * xx)
        shift_y *= fit / (2.0 * yy)
    elif ortho and not in_camera:
        scale = rv3d.view_distance * SENSOR_WIDTH / lens
    return {
        "matrix_world": row_major(rv3d.view_matrix.inverted()),
        "lens_mm": lens, "sensor_width": SENSOR_WIDTH,
        "clip_start": data.clip_start, "clip_end": data.clip_end,
        "is_ortho": ortho, "ortho_scale": scale, "shift_x": shift_x,
        "shift_y": shift_y, "follow_view3d": True,
    }


def live_projection(scene, area, follow):
    """Preserve the viewport's aspect after the worker applies pixel aspect."""
    render = scene.render
    if follow:
        space = area.spaces.active
        region = next(r for r in area.regions if r.type == "WINDOW")
        camera = space.camera or scene.camera
        patch = viewport_patch(space, space.region_3d, camera)
        width = region.width
        height = region.height * render.pixel_aspect_x / render.pixel_aspect_y
    else:
        if scene.camera is None:
            raise ValueError("Select a scene camera for Live View")
        patch = camera_patch(scene.camera)
        width, height = render.resolution_x, render.resolution_y
    factor = min(1.0, 960 / max(width, height))
    return {"camera": patch, "resolution_x": max(4, round(width * factor)),
            "resolution_y": max(4, round(height * factor))}
