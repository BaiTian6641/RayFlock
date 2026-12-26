# SPDX-License-Identifier: GPL-3.0-or-later
"""Sample absolute RNA values on the main timer. Handlers only invalidate state."""

import time

import bpy

from .projection import live_projection, row_major


def _node_extra(node):
    if node.type == "VALUE" and node.outputs:
        return ("val", float(node.outputs[0].default_value))
    if node.type == "VALTORGB" and getattr(node, "color_ramp", None):
        cr = node.color_ramp
        return ("ramp", cr.interpolation, tuple((float(e.position), tuple(float(c) for c in e.color)) for e in cr.elements))
    return None


def _graph(tree):
    if not tree:
        return ()
    nodes = tuple((n.name, n.bl_idname, getattr(getattr(n, "image", None), "name", None),
                   getattr(getattr(n, "node_tree", None), "name", None), _node_extra(n)) for n in tree.nodes)
    links = tuple((link.from_node.name, link.from_socket.identifier,
                   link.to_node.name, link.to_socket.identifier) for link in tree.links)
    return nodes, links


def _inputs(material):
    for node in material.node_tree.nodes:
        for socket in node.inputs:
            if socket.is_linked or not socket.enabled or socket.type not in {"VALUE", "VECTOR", "RGBA"}:
                continue
            # The worker addresses sockets by name. Ambiguous secondary
            # sockets must never overwrite the first socket of that name.
            if not socket.name or node.inputs.get(socket.name) != socket:
                continue
            value = socket.default_value
            if socket.type != "VALUE":
                value = list(value)
                if len(value) not in (3, 4):
                    continue
            yield (material.name, node.name, socket.name), {
                "material_name": material.name, "node_name": node.name,
                "input_name": socket.name, "value": value,
            }


def _world(tree):
    patch = {}
    if tree:
        background = next((n for n in tree.nodes if n.type == "BACKGROUND"), None)
        mapping = next((n for n in tree.nodes if n.type == "MAPPING"), None)
        env = next((n for n in tree.nodes if n.type == "TEX_ENVIRONMENT"), None)
        if background:
            patch["color"] = list(background.inputs["Color"].default_value[:3])
            patch["strength"] = background.inputs["Strength"].default_value
        if mapping:
            patch["rotation_rad"] = mapping.inputs["Rotation"].default_value[2]
        elif env:
            patch["rotation_rad"] = env.texture_mapping.rotation[2]
    return patch


def _scene_values(scene):
    """Keys identify targets for coalescing. Only values cross the wire."""
    values = {}
    structure = [("engine", scene.render.engine)]
    materials = {}
    for obj in scene.objects:
        slots = tuple(slot.material.name if slot.material else None for slot in obj.material_slots)
        structure.append((obj.name, obj.type, getattr(obj.data, "name", None), slots,
                          tuple((mod.name, mod.type) for mod in obj.modifiers)))
        for slot in obj.material_slots:
            if slot.material and slot.material.node_tree:
                materials[slot.material.name] = slot.material
        patch = {"name": obj.name, "matrix_world": row_major(obj.matrix_world)}
        if obj.type == "LIGHT":
            light = obj.data
            size = {"AREA": "size", "SUN": "angle"}.get(light.type, "shadow_soft_size")
            patch.update(energy=light.energy, color=list(light.color), size=getattr(light, size))
            values["lights", obj.name] = patch
            values["objects", obj.name] = {"name": obj.name, "hide_render": obj.hide_render}
        elif obj.type != "CAMERA":
            patch["hide_render"] = obj.hide_render
            values["objects", obj.name] = patch
    for name, material in materials.items():
        structure.append((name, _graph(material.node_tree)))
        for key, patch in _inputs(material):
            values["shader_inputs", key] = patch
    tree = scene.world.node_tree if scene.world else None
    structure.append((getattr(scene.world, "name", None), _graph(tree)))
    if world := _world(tree):
        values["world", None] = world
    return structure, values


class Capture:
    """One live session. Flush after quiet time or at least every 180 ms in a drag."""

    def __init__(self, scene, area, follow, view, epoch=1, rev=0):
        self.scene = scene
        self.area = area
        self.follow = follow
        self.view = view
        self.epoch, self.rev = epoch, rev
        self.owner = object()
        self.structure, self.values = _scene_values(scene)
        self.images = self._images()
        self.projection = None
        self.frame = scene.frame_current
        self.dirty = self.geometry = self.frame_changed = False
        self.resync = False
        self.pending = {}
        self.first = self.last = None
        self.next_scan = 0

    def _images(self):
        return {(im.name, im.filepath) for im in bpy.data.images
                if im.source != "VIEWER" and im != self.view.image}

    def _invalidate(self):
        self.dirty = True

    def _depsgraph(self, scene, graph):
        if scene != self.scene:
            return
        for update in graph.updates:
            item = update.id
            if isinstance(item, bpy.types.Image):
                if item.original != self.view.image:
                    self.dirty = True
                continue
            # Shader edits also mark the *object* as geometry-dirty. Its
            # underlying mesh has only is_updated_shading in that case.
            if isinstance(item, bpy.types.GeometryNodeTree) or (
                    isinstance(item, (bpy.types.Mesh, bpy.types.Curve)) and update.is_updated_geometry):
                self.geometry = True
            self.dirty = True

    def _frame_change(self, scene, graph=None):
        if scene == self.scene:
            self.frame_changed = self.dirty = True

    def start(self):
        handlers = bpy.app.handlers
        handlers.depsgraph_update_post.append(self._depsgraph)
        handlers.frame_change_post.append(self._frame_change)
        for key in ((bpy.types.Camera, "lens"), (bpy.types.Light, "color"),
                    (bpy.types.Object, "hide_render"), (bpy.types.Scene, "camera"),
                    (bpy.types.NodeSocketFloat, "default_value"),
                    (bpy.types.NodeSocketColor, "default_value")):
            bpy.msgbus.subscribe_rna(key=key, owner=self.owner, args=(self,), notify=Capture._invalidate)

    def close(self):
        bpy.msgbus.clear_by_owner(self.owner)
        handlers = bpy.app.handlers
        for sequence, handler in ((handlers.depsgraph_update_post, self._depsgraph),
                                  (handlers.frame_change_post, self._frame_change)):
            if handler in sequence:
                sequence.remove(handler)

    def _changed(self, now):
        if self.first is None:
            self.first = now
        self.last = now

    def force_resync(self):
        self.resync = True
        self._changed(time.monotonic())

    def sample(self, now):
        projection = live_projection(self.scene, self.area, self.follow)
        if projection != self.projection:
            self.projection = projection
            self.pending.update({(key, None): val for key, val in projection.items()})
            self._changed(now)

        frame = self.scene.frame_current
        changed_frame = self.frame_changed or self.frame != frame
        if changed_frame:
            self.frame = frame
            self.pending["frame", None] = frame
            self._changed(now)
        if self.dirty or changed_frame or now >= self.next_scan:
            # Also catch ID additions that do not invalidate the active depsgraph.
            self.next_scan = now + 0.75
            structure, values = _scene_values(self.scene)
            images = self._images()
            if (structure != self.structure or images != self.images
                    or (self.geometry and not changed_frame)):
                self.resync = True
                self._changed(now)
            for key, value in values.items():
                if self.values.get(key) != value:
                    self.pending[key] = value
                    self._changed(now)
            self.structure, self.values, self.images = structure, values, images
            self.dirty = self.geometry = self.frame_changed = False

    def flush(self, session_id, now, *, immediate=False):
        if self.first is None:
            return None
        if not immediate and now - self.last < 0.05 and now - self.first < 0.09:
            return None
        self.rev += 1
        kind = "WARM" if ("frame", None) in self.pending else "HOT"
        diff = {"session_id": session_id, "epoch": self.epoch, "rev": self.rev,
                "class": "RESYNC" if self.resync else kind}
        if not self.resync:
            for (group, key), patch in self.pending.items():
                if key is None:
                    diff[group] = patch
                else:
                    diff.setdefault(group, []).append(patch)
        self.first = self.last = None
        self.pending.clear()
        self.resync = False
        return diff
