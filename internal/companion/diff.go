// SPDX-License-Identifier: Apache-2.0
package companion

import "github.com/BaiTian6641/RayFlock/internal/protocol"

// mergeHot preserves the first appearance order of targets. Optional fields
// use presence, so edits to zero and false survive coalescing.
func mergeHot(dst *protocol.SessionDiff, src protocol.SessionDiff) {
	dst.SessionID, dst.Class, dst.Epoch, dst.Rev = src.SessionID, src.Class, src.Epoch, src.Rev
	if src.ManifestHash != "" {
		dst.ManifestHash = src.ManifestHash
	}
	update(&dst.Frame, src.Frame)
	update(&dst.Samples, src.Samples)
	update(&dst.Progressive, src.Progressive)
	update(&dst.ResolutionX, src.ResolutionX)
	update(&dst.ResolutionY, src.ResolutionY)
	update(&dst.Denoise, src.Denoise)
	update(&dst.Tile, src.Tile)
	if src.Camera != nil {
		c := *src.Camera
		if prev := dst.Camera; prev != nil && prev.Name == c.Name {
			if c.MatrixWorld == [16]float64{} {
				c.MatrixWorld = prev.MatrixWorld
			}
			if c.LensMM == 0 {
				c.LensMM = prev.LensMM
			}
			if c.SensorWidth == 0 {
				c.SensorWidth = prev.SensorWidth
			}
			if c.ClipStart == 0 {
				c.ClipStart = prev.ClipStart
			}
			if c.ClipEnd == 0 {
				c.ClipEnd = prev.ClipEnd
			}
		}
		dst.Camera = &c
	}
	if w := src.World; w != nil {
		if dst.World == nil {
			dst.World = &protocol.WorldPatch{}
		}
		update(&dst.World.Strength, w.Strength)
		update(&dst.World.Color, w.Color)
		update(&dst.World.RotationRad, w.RotationRad)
	}
	mergeTargets(&dst.Lights, src.Lights, func(l protocol.LightPatch) string { return l.Name }, func(d *protocol.LightPatch, l protocol.LightPatch) {
		update(&d.Energy, l.Energy)
		update(&d.Color, l.Color)
		update(&d.Size, l.Size)
		update(&d.MatrixWorld, l.MatrixWorld)
	})
	mergeTargets(&dst.Objects, src.Objects, func(o protocol.ObjectTransformPatch) string { return o.Name }, func(d *protocol.ObjectTransformPatch, o protocol.ObjectTransformPatch) {
		if o.MatrixWorld != [16]float64{} {
			d.MatrixWorld = o.MatrixWorld
		}
		update(&d.HideRender, o.HideRender)
	})
	mergeTargets(&dst.ShaderInputs, src.ShaderInputs,
		func(i protocol.ShaderInputPatch) [3]string {
			return [3]string{i.MaterialName, i.NodeName, i.InputName}
		},
		func(d *protocol.ShaderInputPatch, i protocol.ShaderInputPatch) { d.Value = i.Value },
	)
}

func update[T any](dst **T, src *T) {
	if src != nil {
		*dst = src
	}
}

func mergeTargets[T any, K comparable](dst *[]T, src []T, key func(T) K, merge func(*T, T)) {
	if len(src) == 0 {
		return
	}
	index := make(map[K]int, len(*dst))
	for i, t := range *dst {
		index[key(t)] = i
	}
	for _, t := range src {
		k := key(t)
		if i, ok := index[k]; ok {
			merge(&(*dst)[i], t)
		} else {
			index[k] = len(*dst)
			*dst = append(*dst, t)
		}
	}
}
