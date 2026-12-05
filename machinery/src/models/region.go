package models

import "math"

// CoordinateSpaceNormalized marks a region whose polygon coordinates are
// fractions of the frame: x = pixel x / frame width, y = pixel y / frame
// height, origin top-left, values from 0 to 1. Any other value (empty or
// "pixels") means legacy pixels of the base frame.
const CoordinateSpaceNormalized = "normalized"

// IsNormalized reports whether the region's polygon coordinates are
// normalized (0-1). Only the coordinate_space field decides, never the values.
func (r *Region) IsNormalized() bool {
	return r != nil && r.CoordinateSpace == CoordinateSpaceNormalized
}

// Copy returns a deep copy of the region, so two configurations never share
// (and mutate) the same polygons.
func (r *Region) Copy() *Region {
	if r == nil {
		return nil
	}
	copied := *r
	if r.Polygon != nil {
		copied.Polygon = make([]Polygon, len(r.Polygon))
		for i, polygon := range r.Polygon {
			copied.Polygon[i] = Polygon{ID: polygon.ID}
			if polygon.Coordinates != nil {
				copied.Polygon[i].Coordinates = append([]Coordinate{}, polygon.Coordinates...)
			}
		}
	}
	return &copied
}

// RoundNormalizedCoordinate clamps a normalized coordinate to [0, 1] and
// rounds it to 4 decimals, the precision normalized regions are stored with.
func RoundNormalizedCoordinate(value float64) float64 {
	if math.IsNaN(value) || value <= 0 {
		return 0
	}
	if value >= 1 {
		return 1
	}
	return math.Round(value*10000) / 10000
}

// NormalizeRegion returns a copy of the region in the normalized coordinate
// space. It never modifies the given region.
//
//   - A normalized region is copied with every coordinate clamped to [0, 1]
//     and rounded to 4 decimals.
//   - A legacy region is converted from pixels of the base frame the editors
//     drew on (baseWidth x baseHeight, the runtime-resolved base size) to
//     fractions of that frame. That is the same scaling motion detection uses
//     for legacy regions, so the detected area doesn't change.
//
// The second result is false, and the region is returned unchanged (as a
// copy), when it can't be expressed as normalized: the region is nil, or it is
// legacy and the base size isn't known (zero, e.g. the stream wasn't probed).
func NormalizeRegion(region *Region, baseWidth, baseHeight int) (*Region, bool) {
	if region == nil {
		return nil, false
	}
	isNormalized := region.IsNormalized()
	if !isNormalized && (baseWidth <= 0 || baseHeight <= 0) {
		return region.Copy(), false
	}

	normalized := *region
	if region.Polygon != nil {
		normalized.Polygon = make([]Polygon, len(region.Polygon))
	}

	scaleX, scaleY := 1.0, 1.0
	if !isNormalized {
		scaleX = float64(baseWidth)
		scaleY = float64(baseHeight)
	}
	for i, polygon := range region.Polygon {
		coordinates := make([]Coordinate, len(polygon.Coordinates))
		for j, c := range polygon.Coordinates {
			coordinates[j] = Coordinate{
				X: RoundNormalizedCoordinate(c.X / scaleX),
				Y: RoundNormalizedCoordinate(c.Y / scaleY),
			}
		}
		normalized.Polygon[i] = Polygon{ID: polygon.ID, Coordinates: coordinates}
	}
	normalized.CoordinateSpace = CoordinateSpaceNormalized
	return &normalized, true
}
