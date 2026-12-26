// SPDX-License-Identifier: Apache-2.0
package session

import (
	"math"
	"strings"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

var tileColors = [...]string{"#22c55e", "#f59e0b", "#38bdf8", "#a855f7", "#f43f5e", "#14b8a6", "#eab308", "#ec4899"}

func workerLabel(w protocol.WorkerRecord) string {
	for _, gpu := range w.GPUDevices {
		if !gpu.Enabled {
			continue
		}
		name, _, _ := strings.Cut(gpu.Name, " (")
		for _, prefix := range []string{"NVIDIA ", "GeForce ", "AMD ", "Apple "} {
			name = strings.TrimPrefix(name, prefix)
		}
		for _, suffix := range []string{" Blackwell", " Laptop GPU", " Graphics"} {
			name, _, _ = strings.Cut(name, suffix)
		}
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return w.WorkerID
}

func tileGrid(r protocol.CreateSessionRequest, team []protocol.WorkerRecord) (*protocol.TileGridSpec, error) {
	n := len(team)
	if n > math.MaxUint8+1 {
		return nil, protocol.ErrInvalidRequest
	}
	cols, rows := 4, 4
	switch {
	case n == 1:
		cols, rows = 2, 2
	case n == 2:
		cols, rows = 3, 2
	case n <= 4:
		cols, rows = 4, 3
	case n > 8:
		cols = int(math.Ceil(math.Sqrt(float64(2 * n))))
		rows = (2*n + cols - 1) / cols
	}
	if r.TileCols != 0 {
		cols = r.TileCols
		if cols > 0 && r.TileRows == 0 {
			rows = max(rows, 1+(2*n-1)/cols)
		}
	}
	if r.TileRows != 0 {
		rows = r.TileRows
		if rows > 0 && r.TileCols == 0 {
			cols = max(cols, 1+(2*n-1)/rows)
		}
	}
	if cols < 1 || rows < 1 || cols > math.MaxUint16/rows {
		return nil, protocol.ErrInvalidRequest
	}
	grid := &protocol.TileGridSpec{Cols: cols, Rows: rows, OverscanPx: max(0, r.OverscanPx)}
	if grid.OverscanPx == 0 && r.Engine == protocol.EngineEEVEE {
		grid.OverscanPx = 32
	}
	for i, w := range team {
		grid.Workers = append(grid.Workers, protocol.SessionWorkerInfo{
			WorkerID: w.WorkerID, Slot: i, Label: workerLabel(w), ColorHex: tileColors[i%len(tileColors)],
		})
	}
	return grid, nil
}

// Spiral clockwise from the central cell. Clip each leg to the grid so even
// a single row or column takes linear time. IDs stay in raster order.
func centerOut(grid *protocol.TileGridSpec, width, height int) []protocol.TileRegion {
	cols, rows := min(grid.Cols, width), min(grid.Rows, height)
	tiles := make([]protocol.TileRegion, 0, cols*rows)
	add := func(x, y int) {
		x0, y0 := x*width/cols, y*height/rows
		tiles = append(tiles, protocol.TileRegion{
			TileID: y*cols + x, TotalTiles: cols * rows, X: x0, Y: y0,
			Width: (x+1)*width/cols - x0, Height: (y+1)*height/rows - y0,
			CanvasW: width, CanvasH: height, OverscanPx: grid.OverscanPx,
		})
	}
	cx, cy := (cols-1)/2, (rows-1)/2
	add(cx, cy)
	for radius := 1; len(tiles) < cols*rows; radius++ {
		left, right, top, bottom := cx-radius, cx+radius, cy-radius, cy+radius
		if right < cols {
			for y := max(top+1, 0); y <= min(bottom, rows-1); y++ {
				add(right, y)
			}
		}
		if bottom < rows {
			for x := min(right-1, cols-1); x >= max(left, 0); x-- {
				add(x, bottom)
			}
		}
		if left >= 0 {
			for y := min(bottom-1, rows-1); y >= max(top, 0); y-- {
				add(left, y)
			}
		}
		if top >= 0 {
			for x := max(left+1, 0); x <= min(right, cols-1); x++ {
				add(x, top)
			}
		}
	}
	return tiles
}
