package processor

import (
	"fmt"
	"image"
	"sort"
)

type colorBucket struct {
	rSum, gSum, bSum int
	count            int
}

// ExtractPalette computes up to maxColors dominant distinct hex colors from img
// using fast 4-bit-per-channel color quantization.
func ExtractPalette(img image.Image, maxColors int) []string {
	if img == nil || maxColors <= 0 {
		return nil
	}
	b := img.Bounds()
	buckets := make(map[uint16]*colorBucket, 64)

	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, a := img.At(x, y).RGBA()
			if a < 0x4000 { // ignore mostly transparent pixels
				continue
			}
			r8 := int(r >> 8)
			g8 := int(g >> 8)
			b8 := int(bl >> 8)
			key := uint16(((r8 >> 4) << 8) | ((g8 >> 4) << 4) | (b8 >> 4))
			bk := buckets[key]
			if bk == nil {
				bk = &colorBucket{}
				buckets[key] = bk
			}
			bk.rSum += r8
			bk.gSum += g8
			bk.bSum += b8
			bk.count++
		}
	}
	if len(buckets) == 0 {
		return nil
	}

	sorted := make([]*colorBucket, 0, len(buckets))
	for _, bk := range buckets {
		sorted = append(sorted, bk)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].count > sorted[j].count })

	type rgb struct{ r, g, b int }
	var chosen []rgb
	out := make([]string, 0, maxColors)
	for _, bk := range sorted {
		cr := bk.rSum / bk.count
		cg := bk.gSum / bk.count
		cb := bk.bSum / bk.count

		// Skip near-duplicate colors unless we have very few buckets left.
		tooClose := false
		for _, prev := range chosen {
			dr := cr - prev.r
			dg := cg - prev.g
			db := cb - prev.b
			if dr*dr+dg*dg+db*db < 1800 {
				tooClose = true
				break
			}
		}
		if tooClose && len(sorted) > maxColors {
			continue
		}
		chosen = append(chosen, rgb{cr, cg, cb})
		out = append(out, fmt.Sprintf("#%02x%02x%02x", cr, cg, cb))
		if len(out) >= maxColors {
			break
		}
	}
	return out
}
