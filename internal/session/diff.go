// SPDX-License-Identifier: Apache-2.0
package session

import (
	"encoding/json"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func validName(s string) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" && strings.IndexFunc(s, unicode.IsControl) < 0
}

func shaderValue(v any, warm bool) bool {
	switch x := v.(type) {
	case float64, [3]float64, [4]float64:
		return true
	case []float64:
		return len(x) == 3 || len(x) == 4
	case []any: // JSON vector
		if len(x) != 3 && len(x) != 4 {
			return false
		}
		for _, n := range x {
			if _, ok := n.(float64); !ok {
				return false
			}
		}
		return true
	case string:
		p := strings.TrimPrefix(x, "//")
		_, err := protocol.SanitizeVirtualPath(p)
		return warm && strings.HasPrefix(p, "cas/") && err == nil
	}
	return false
}

// checkedDiff takes ownership of all mutable values before scheduling an
// asynchronous flush. The JSON copy also rejects non-finite floats anywhere
// in a matrix, color or scalar field.
func checkedDiff(id string, d protocol.SessionDiff) (protocol.SessionDiff, error) {
	invalid := protocol.ErrInvalidRequest
	if id == "" || (d.SessionID != "" && d.SessionID != id) || d.Epoch == 0 || d.Epoch > math.MaxUint32 ||
		d.Rev == 0 || d.Rev > math.MaxInt64 || (d.Class != protocol.DiffHot && d.Class != protocol.DiffWarm) ||
		d.ManifestHash != "" || (d.Frame != nil && d.Class != protocol.DiffWarm) {
		return d, invalid
	}
	d.SessionID = id
	if d.Camera == nil && d.World == nil && len(d.Lights) == 0 && len(d.Objects) == 0 &&
		len(d.ShaderInputs) == 0 && d.Frame == nil && d.Samples == nil && d.Progressive == nil && d.ResolutionX == nil && d.ResolutionY == nil && d.Denoise == nil && d.Tile == nil {
		return d, invalid
	}
	if (d.Samples != nil && *d.Samples < 1) || !validSize(d.ResolutionX) || !validSize(d.ResolutionY) || (d.Tile != nil && !d.Tile.Valid()) {
		return d, invalid
	}
	if c := d.Camera; c != nil {
		if *c == (protocol.CameraPatch{Name: c.Name}) || (c.Name != "" && !validName(c.Name)) ||
			c.LensMM < 0 || c.SensorWidth < 0 || c.ClipStart < 0 || c.ClipEnd < 0 ||
			(c.ClipEnd > 0 && c.ClipEnd <= c.ClipStart) || c.OrthoScale < 0 {
			return d, invalid
		}
	}
	if w := d.World; w != nil && w.Color == nil && w.RotationRad == nil && w.Strength == nil {
		return d, invalid
	}
	for _, l := range d.Lights {
		if !validName(l.Name) || (l.Energy == nil && l.Size == nil && l.MatrixWorld == nil && l.Color == nil) ||
			(l.Size != nil && *l.Size < 0) {
			return d, invalid
		}
	}
	for _, o := range d.Objects {
		if !validName(o.Name) || (o.MatrixWorld == [16]float64{} && o.HideRender == nil) {
			return d, invalid
		}
	}
	for _, input := range d.ShaderInputs {
		if !validName(input.MaterialName) || !validName(input.NodeName) || !validName(input.InputName) ||
			!shaderValue(input.Value, d.Class == protocol.DiffWarm) {
			return d, invalid
		}
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return d, invalid
	}
	var clone protocol.SessionDiff
	if err = json.Unmarshal(raw, &clone); err != nil {
		return d, invalid
	}
	return clone, nil
}

func validSize(n *int) bool { return n == nil || (*n > 0 && *n <= math.MaxUint16) }

func replace[T any](dst **T, src *T) {
	if src != nil {
		*dst = src
	}
}

// merge folds absolute attributes by target, preserving the order of first
// appearance. A later energy edit must not erase an earlier light transform.
func merge(dst *protocol.SessionDiff, src protocol.SessionDiff) {
	// A WARM batch being retried may absorb a later HOT edit. Its cached
	// asset or timeline change still requires WARM handling.
	if dst.Class == protocol.DiffWarm {
		src.Class = protocol.DiffWarm
	}
	dst.SessionID, dst.Class, dst.Epoch, dst.Rev = src.SessionID, src.Class, src.Epoch, src.Rev
	replace(&dst.Frame, src.Frame)
	replace(&dst.Samples, src.Samples)
	replace(&dst.Progressive, src.Progressive)
	replace(&dst.ResolutionX, src.ResolutionX)
	replace(&dst.ResolutionY, src.ResolutionY)
	replace(&dst.Denoise, src.Denoise)
	replace(&dst.Tile, src.Tile)
	if c := src.Camera; c != nil {
		if old := dst.Camera; old != nil && old.Name == c.Name {
			if c.MatrixWorld == [16]float64{} {
				c.MatrixWorld = old.MatrixWorld
			}
			if c.LensMM == 0 {
				c.LensMM = old.LensMM
			}
			if c.SensorWidth == 0 {
				c.SensorWidth = old.SensorWidth
			}
			if c.ClipStart == 0 {
				c.ClipStart = old.ClipStart
			}
			if c.ClipEnd == 0 {
				c.ClipEnd = old.ClipEnd
			}
		}
		dst.Camera = c
	}
	if w := src.World; w != nil {
		if dst.World == nil {
			dst.World = &protocol.WorldPatch{}
		}
		replace(&dst.World.Color, w.Color)
		replace(&dst.World.Strength, w.Strength)
		replace(&dst.World.RotationRad, w.RotationRad)
	}
	lights := make(map[string]int, len(dst.Lights))
	for i, l := range dst.Lights {
		lights[l.Name] = i
	}
	for _, l := range src.Lights {
		i, ok := lights[l.Name]
		if !ok {
			lights[l.Name] = len(dst.Lights)
			dst.Lights = append(dst.Lights, l)
			continue
		}
		target := &dst.Lights[i]
		replace(&target.Color, l.Color)
		replace(&target.Energy, l.Energy)
		replace(&target.Size, l.Size)
		replace(&target.MatrixWorld, l.MatrixWorld)
	}
	objects := make(map[string]int, len(dst.Objects))
	for i, o := range dst.Objects {
		objects[o.Name] = i
	}
	for _, o := range src.Objects {
		i, ok := objects[o.Name]
		if !ok {
			objects[o.Name] = len(dst.Objects)
			dst.Objects = append(dst.Objects, o)
			continue
		}
		if o.MatrixWorld != [16]float64{} {
			dst.Objects[i].MatrixWorld = o.MatrixWorld
		}
		replace(&dst.Objects[i].HideRender, o.HideRender)
	}
	inputs := make(map[[3]string]int, len(dst.ShaderInputs))
	for i, v := range dst.ShaderInputs {
		inputs[[3]string{v.MaterialName, v.NodeName, v.InputName}] = i
	}
	for _, v := range src.ShaderInputs {
		key := [3]string{v.MaterialName, v.NodeName, v.InputName}
		if i, ok := inputs[key]; ok {
			dst.ShaderInputs[i] = v
			continue
		}
		inputs[key] = len(dst.ShaderInputs)
		dst.ShaderInputs = append(dst.ShaderInputs, v)
	}
}
