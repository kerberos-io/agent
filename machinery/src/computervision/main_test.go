package computervision

import (
	"image"
	"math"
	"reflect"
	"testing"

	geo "github.com/kellydunn/golang-geo"
	"github.com/kerberos-io/agent/machinery/src/models"
)

func coordinates(points ...[2]float64) []models.Coordinate {
	var coords []models.Coordinate
	for _, p := range points {
		coords = append(coords, models.Coordinate{X: p[0], Y: p[1]})
	}
	return coords
}

func TestBuildRegionPolygonKeepsConcaveVertices(t *testing.T) {
	tests := []struct {
		name    string
		coords  []models.Coordinate
		inside  [][2]float64
		outside [][2]float64
	}{
		{
			// Two doorways joined along the top: the slot between them must
			// stay outside the region.
			name:    "U shape",
			coords:  coordinates([2]float64{0, 0}, [2]float64{100, 0}, [2]float64{100, 100}, [2]float64{70, 100}, [2]float64{70, 30}, [2]float64{30, 30}, [2]float64{30, 100}, [2]float64{0, 100}),
			inside:  [][2]float64{{15, 80}, {85, 80}, {50, 15}},
			outside: [][2]float64{{50, 50}, {50, 95}, {45, 65}},
		},
		{
			// Square with a V notch cut up from the bottom edge to (60,40).
			name:    "notch",
			coords:  coordinates([2]float64{0, 0}, [2]float64{100, 0}, [2]float64{100, 100}, [2]float64{60, 40}, [2]float64{0, 100}),
			inside:  [][2]float64{{10, 50}, {90, 50}, {50, 20}},
			outside: [][2]float64{{55, 80}, {65, 90}, {50, 95}},
		},
		{
			name:    "L shape",
			coords:  coordinates([2]float64{0, 0}, [2]float64{100, 0}, [2]float64{100, 40}, [2]float64{40, 40}, [2]float64{40, 100}, [2]float64{0, 100}),
			inside:  [][2]float64{{20, 80}, {80, 20}},
			outside: [][2]float64{{70, 70}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			poly := buildRegionPolygon(test.coords, 1, 1)
			if got, want := len(poly.Points()), len(test.coords); got != want {
				t.Fatalf("polygon has %d vertices, want %d", got, want)
			}
			for _, p := range test.inside {
				if !poly.Contains(geo.NewPoint(p[0], p[1])) {
					t.Errorf("point %v should be inside the region", p)
				}
			}
			for _, p := range test.outside {
				if poly.Contains(geo.NewPoint(p[0], p[1])) {
					t.Errorf("point %v should be outside the region", p)
				}
			}
		})
	}
}

func TestBuildRegionPolygonScalesToFrame(t *testing.T) {
	// A region drawn on a 640x360 base, applied to a 1280x720 frame.
	poly := buildRegionPolygon(coordinates([2]float64{0, 0}, [2]float64{320, 0}, [2]float64{320, 180}, [2]float64{0, 180}), 2, 2)
	if !poly.Contains(geo.NewPoint(600, 300)) {
		t.Error("point inside the scaled region should be inside")
	}
	if poly.Contains(geo.NewPoint(700, 300)) {
		t.Error("point outside the scaled region should be outside")
	}
}

func TestBuildRegionPolygonWithTooFewPointsMatchesNothing(t *testing.T) {
	poly := buildRegionPolygon(coordinates([2]float64{0, 0}, [2]float64{100, 100}), 1, 1)
	if poly.Contains(geo.NewPoint(50, 50)) {
		t.Error("a region with fewer than 3 points should not contain any point")
	}
}

// motionMask builds the per-region pixel mask motion detection uses for a
// cols x rows frame.
func motionMask(region *models.Region, cols, rows, baseWidth, baseHeight int) ([][]int, [][]map[string]int) {
	polyObjects, regionPolygons := buildMotionRegions(region, cols, rows, baseWidth, baseHeight)
	spansPerRegion, total := buildRegionMask(polyObjects, cols, rows)
	mask := make([][]int, len(spansPerRegion))
	listed := 0
	for i, spans := range spansPerRegion {
		for _, span := range spans {
			for pixel := span.start; pixel < span.end; pixel++ {
				mask[i] = append(mask[i], pixel)
			}
		}
		listed += len(mask[i])
	}
	if listed != total {
		panic("region mask total does not match its spans")
	}
	return mask, regionPolygons
}

func TestLegacyAndNormalizedRegionsGiveTheSameMask(t *testing.T) {
	// A region drawn on a 640x360 base frame, and the same region normalized.
	// The fractions are exact in binary, so both scale to identical pixels.
	legacy := &models.Region{Polygon: []models.Polygon{
		{ID: "0", Coordinates: coordinates([2]float64{80, 45}, [2]float64{560, 45}, [2]float64{480, 315}, [2]float64{160, 315})},
		{ID: "1", Coordinates: coordinates([2]float64{0, 0}, [2]float64{160, 0}, [2]float64{0, 90})},
	}}
	normalized, ok := models.NormalizeRegion(legacy, 640, 360)
	if !ok {
		t.Fatal("legacy region was not converted")
	}

	for _, frame := range [][2]int{{640, 360}, {1920, 1080}, {320, 180}} {
		cols, rows := frame[0], frame[1]
		legacyMask, legacyPolygons := motionMask(legacy, cols, rows, 640, 360)
		normalizedMask, normalizedPolygons := motionMask(normalized, cols, rows, 640, 360)
		if len(legacyMask) != 2 || len(legacyMask[0]) == 0 || len(legacyMask[1]) == 0 {
			t.Fatalf("%dx%d: legacy mask is empty: %d regions", cols, rows, len(legacyMask))
		}
		if !reflect.DeepEqual(legacyMask, normalizedMask) {
			t.Errorf("%dx%d: masks differ: legacy %d/%d pixels, normalized %d/%d pixels", cols, rows,
				len(legacyMask[0]), len(legacyMask[1]), len(normalizedMask[0]), len(normalizedMask[1]))
		}
		if !reflect.DeepEqual(legacyPolygons, normalizedPolygons) {
			t.Errorf("%dx%d: event polygons differ: %v vs %v", cols, rows, legacyPolygons, normalizedPolygons)
		}
	}

	// A normalized region ignores the base size: changing it must not move
	// the region, while it does move a legacy one.
	moved, _ := motionMask(normalized, 1920, 1080, 800, 450)
	same, _ := motionMask(normalized, 1920, 1080, 640, 360)
	if !reflect.DeepEqual(moved, same) {
		t.Error("normalized mask changed with the base size")
	}
}

func TestLegacyRegionWithoutBaseSizeUsesFramePixels(t *testing.T) {
	legacy := &models.Region{Polygon: []models.Polygon{{ID: "0", Coordinates: coordinates([2]float64{10, 10}, [2]float64{50, 10}, [2]float64{50, 50}, [2]float64{10, 50})}}}
	withoutBase, polygons := motionMask(legacy, 100, 100, 0, 0)
	withBase, _ := motionMask(legacy, 100, 100, 100, 100)
	if !reflect.DeepEqual(withoutBase, withBase) {
		t.Fatal("legacy region without base size is not in frame pixels")
	}
	if polygons[0][2]["x"] != 50 || polygons[0][2]["y"] != 50 {
		t.Fatalf("event polygon = %v, want frame pixels", polygons)
	}
}

func TestNormalizedRegionMaskIsResolutionIndependent(t *testing.T) {
	normalized := &models.Region{
		CoordinateSpace: models.CoordinateSpaceNormalized,
		Polygon: []models.Polygon{{ID: "0", Coordinates: coordinates(
			[2]float64{0.125, 0.25}, [2]float64{0.75, 0.25}, [2]float64{0.875, 0.75}, [2]float64{0.25, 0.875},
		)}},
	}
	// Covered fraction of the shoelace area: the mask must cover the same
	// share of every frame and the same normalized bounding box.
	const wantFraction = 0.359375

	for _, frame := range [][2]int{{640, 360}, {1920, 1080}, {928, 576}} {
		cols, rows := frame[0], frame[1]
		// Base size must not matter for a normalized region.
		mask, polygons := motionMask(normalized, cols, rows, 640, 360)
		if len(mask) != 1 || len(mask[0]) == 0 {
			t.Fatalf("%dx%d: empty mask", cols, rows)
		}
		fraction := float64(len(mask[0])) / float64(cols*rows)
		if math.Abs(fraction-wantFraction) > 0.01 {
			t.Errorf("%dx%d: mask covers %.4f of the frame, want %.4f", cols, rows, fraction, wantFraction)
		}

		minX, minY, maxX, maxY := cols, rows, 0, 0
		for _, pixel := range mask[0] {
			x, y := pixel%cols, pixel/cols
			minX, minY = min(minX, x), min(minY, y)
			maxX, maxY = max(maxX, x), max(maxY, y)
		}
		box := [4]float64{float64(minX) / float64(cols), float64(minY) / float64(rows), float64(maxX+1) / float64(cols), float64(maxY+1) / float64(rows)}
		want := [4]float64{0.125, 0.25, 0.875, 0.875}
		for i := range box {
			if math.Abs(box[i]-want[i]) > 0.005 {
				t.Errorf("%dx%d: normalized bounding box %v, want %v", cols, rows, box, want)
				break
			}
		}

		// The motion event keeps sending image pixels.
		if got := polygons[0][2]; got["x"] != int(0.875*float64(cols)) || got["y"] != int(0.75*float64(rows)) {
			t.Errorf("%dx%d: event polygon point = %v, want image pixels", cols, rows, got)
		}
	}
}

func TestRegionMaskMatchesThePolygonPixelByPixel(t *testing.T) {
	const cols, rows = 100, 60
	region := &models.Region{Polygon: []models.Polygon{
		// A U shape has two spans on its lower rows; the full frame has spans
		// that end where the next row starts.
		{ID: "0", Coordinates: coordinates([2]float64{5, 5}, [2]float64{95, 5}, [2]float64{95, 55}, [2]float64{70, 55}, [2]float64{70, 20}, [2]float64{30, 20}, [2]float64{30, 55}, [2]float64{5, 55})},
		{ID: "1", Coordinates: coordinates([2]float64{-1, -1}, [2]float64{101, -1}, [2]float64{101, 61}, [2]float64{-1, 61})},
	}}
	polygons, _ := buildMotionRegions(region, cols, rows, 0, 0)
	mask, _ := motionMask(region, cols, rows, 0, 0)
	for i, polygon := range polygons {
		var want []int
		for pixel := 0; pixel < cols*rows; pixel++ {
			if polygon.Contains(geo.NewPoint(float64(pixel%cols), float64(pixel/cols))) {
				want = append(want, pixel)
			}
		}
		if len(want) == 0 || !reflect.DeepEqual(mask[i], want) {
			t.Errorf("region %d: mask has %d pixels, want %d", i, len(mask[i]), len(want))
		}
	}
	if len(mask[1]) != cols*rows {
		t.Errorf("full-frame region covers %d pixels, want %d", len(mask[1]), cols*rows)
	}
}

func TestAbsDiffCountsOnlyPixelsInsideTheSpans(t *testing.T) {
	const cols, rows = 10, 4
	before, after := image.NewGray(image.Rect(0, 0, cols, rows)), image.NewGray(image.Rect(0, 0, cols, rows))
	for i := range after.Pix {
		after.Pix[i] = 200
	}
	spans := []pixelSpan{{start: 12, end: 15}, {start: 27, end: 30}}
	changes, rectangle, _ := AbsDiffBitwiseAndThreshold(before, before, after, 60, spans)
	want := models.MotionRectangle{X: 2, Y: 1, Width: 7, Height: 1}
	if changes != 6 || rectangle != want {
		t.Errorf("got %d changes in %+v, want 6 in %+v", changes, rectangle, want)
	}
}
