package models_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/utils"
)

func region(space string, points ...[2]float64) *models.Region {
	var coordinates []models.Coordinate
	for _, p := range points {
		coordinates = append(coordinates, models.Coordinate{X: p[0], Y: p[1]})
	}
	return &models.Region{
		Name:            "front",
		Rectangle:       models.Rectangle{X2: 800, Y2: 640},
		CoordinateSpace: space,
		Polygon:         []models.Polygon{{ID: "0", Coordinates: coordinates}},
	}
}

func TestRegionIsNormalized(t *testing.T) {
	var nilRegion *models.Region
	tests := []struct {
		region *models.Region
		want   bool
	}{
		{nilRegion, false},
		{&models.Region{}, false},
		{&models.Region{CoordinateSpace: "pixels"}, false},
		{&models.Region{CoordinateSpace: "Normalized"}, false},
		{&models.Region{CoordinateSpace: models.CoordinateSpaceNormalized}, true},
	}
	for _, test := range tests {
		if got := test.region.IsNormalized(); got != test.want {
			t.Errorf("IsNormalized(%+v) = %v, want %v", test.region, got, test.want)
		}
	}
}

func TestRoundNormalizedCoordinate(t *testing.T) {
	tests := map[float64]float64{
		0:          0,
		-0.2:       0,
		1:          1,
		1.3:        1,
		0.5:        0.5,
		0.12344:    0.1234,
		0.12345678: 0.1235,
		1.0 / 3.0:  0.3333,
		0.99996:    1,
	}
	for in, want := range tests {
		if got := models.RoundNormalizedCoordinate(in); got != want {
			t.Errorf("RoundNormalizedCoordinate(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestNormalizeRegion(t *testing.T) {
	// The base sizes the editors drew on, resolved like components/kerberos.go
	// does once the stream is probed.
	configuredWidth, derivedHeight := utils.ResolveBaseDimensions(640, 0, 1920, 1080)
	bothWidth, bothHeight := utils.ResolveBaseDimensions(800, 450, 1920, 1080)
	streamWidth, streamHeight := utils.ResolveBaseDimensions(0, 0, 928, 576)
	notProbedWidth, notProbedHeight := utils.ResolveBaseDimensions(640, 0, 0, 0)

	tests := []struct {
		name                  string
		region                *models.Region
		baseWidth, baseHeight int
		want                  *models.Region
		wantOK                bool
	}{
		{
			name:      "configured base width 640, derived height",
			region:    region("", [2]float64{64, 36}, [2]float64{576, 36}, [2]float64{320, 324}),
			baseWidth: configuredWidth, baseHeight: derivedHeight,
			want:   region(models.CoordinateSpaceNormalized, [2]float64{0.1, 0.1}, [2]float64{0.9, 0.1}, [2]float64{0.5, 0.9}),
			wantOK: true,
		},
		{
			name:      "both base dimensions set",
			region:    region("pixels", [2]float64{0, 0}, [2]float64{400, 225}, [2]float64{800, 450}),
			baseWidth: bothWidth, baseHeight: bothHeight,
			want:   region(models.CoordinateSpaceNormalized, [2]float64{0, 0}, [2]float64{0.5, 0.5}, [2]float64{1, 1}),
			wantOK: true,
		},
		{
			name:      "no base size configured: stream pixels",
			region:    region("", [2]float64{92.8, 57.6}, [2]float64{464, 288}, [2]float64{928, 576}),
			baseWidth: streamWidth, baseHeight: streamHeight,
			want:   region(models.CoordinateSpaceNormalized, [2]float64{0.1, 0.1}, [2]float64{0.5, 0.5}, [2]float64{1, 1}),
			wantOK: true,
		},
		{
			name:      "stream not probed: no conversion",
			region:    region("", [2]float64{64, 36}, [2]float64{576, 36}, [2]float64{320, 324}),
			baseWidth: notProbedWidth, baseHeight: notProbedHeight,
			want:   region("", [2]float64{64, 36}, [2]float64{576, 36}, [2]float64{320, 324}),
			wantOK: false,
		},
		{
			name:      "only the width known: no conversion",
			region:    region("", [2]float64{64, 36}, [2]float64{576, 36}, [2]float64{320, 324}),
			baseWidth: 640, baseHeight: 0,
			want:   region("", [2]float64{64, 36}, [2]float64{576, 36}, [2]float64{320, 324}),
			wantOK: false,
		},
		{
			name:      "rounded to 4 decimals and clamped",
			region:    region("", [2]float64{100, 100}, [2]float64{-5, 400}, [2]float64{700, 120}),
			baseWidth: 640, baseHeight: 360,
			want:   region(models.CoordinateSpaceNormalized, [2]float64{0.1563, 0.2778}, [2]float64{0, 1}, [2]float64{1, 0.3333}),
			wantOK: true,
		},
		{
			name:      "normalized region is clamped and rounded, base size not needed",
			region:    region(models.CoordinateSpaceNormalized, [2]float64{0.123456, 0.5}, [2]float64{1.2, -0.1}, [2]float64{0.33333, 0.66666}),
			baseWidth: 0, baseHeight: 0,
			want:   region(models.CoordinateSpaceNormalized, [2]float64{0.1235, 0.5}, [2]float64{1, 0}, [2]float64{0.3333, 0.6667}),
			wantOK: true,
		},
		{
			name:      "normalized region ignores the base size",
			region:    region(models.CoordinateSpaceNormalized, [2]float64{0.1, 0.2}, [2]float64{0.9, 0.2}, [2]float64{0.5, 0.8}),
			baseWidth: 640, baseHeight: 360,
			want:   region(models.CoordinateSpaceNormalized, [2]float64{0.1, 0.2}, [2]float64{0.9, 0.2}, [2]float64{0.5, 0.8}),
			wantOK: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := test.region.Copy()
			got, ok := models.NormalizeRegion(test.region, test.baseWidth, test.baseHeight)
			if ok != test.wantOK {
				t.Fatalf("ok = %v, want %v", ok, test.wantOK)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("NormalizeRegion() = %+v, want %+v", got, test.want)
			}
			if !reflect.DeepEqual(test.region, before) {
				t.Fatalf("input region was modified: %+v, was %+v", test.region, before)
			}
			if len(got.Polygon) > 0 && len(got.Polygon[0].Coordinates) > 0 &&
				&got.Polygon[0].Coordinates[0] == &test.region.Polygon[0].Coordinates[0] {
				t.Fatal("result shares coordinates with the input")
			}
		})
	}

	t.Run("nil region", func(t *testing.T) {
		if got, ok := models.NormalizeRegion(nil, 640, 360); got != nil || ok {
			t.Fatalf("NormalizeRegion(nil) = %+v, %v; want nil, false", got, ok)
		}
	})

	t.Run("legacy region without polygons", func(t *testing.T) {
		got, ok := models.NormalizeRegion(&models.Region{}, 640, 360)
		if !ok || got.CoordinateSpace != models.CoordinateSpaceNormalized || got.Polygon != nil {
			t.Fatalf("got %+v, %v", got, ok)
		}
	})

	t.Run("converting twice gives the same region", func(t *testing.T) {
		once, _ := models.NormalizeRegion(region("", [2]float64{100, 100}, [2]float64{300, 50}, [2]float64{200, 300}), 640, 360)
		twice, ok := models.NormalizeRegion(once, 1920, 1080)
		if !ok || !reflect.DeepEqual(once, twice) {
			t.Fatalf("second conversion changed the region: %+v -> %+v", once, twice)
		}
	})
}

// The config sent to the UI (HTTP GET /api/config) and the Hub (MQTT
// receive-config) is models.Config marshalled to JSON, and the Hub's
// update-config is decoded into it: coordinate_space must survive both ways.
func TestRegionCoordinateSpaceJSON(t *testing.T) {
	config := models.Config{Region: region(models.CoordinateSpaceNormalized, [2]float64{0.1, 0.2}, [2]float64{0.9, 0.2}, [2]float64{0.5, 0.8})}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]interface{}
	if err := json.Unmarshal(data, &sent); err != nil {
		t.Fatal(err)
	}
	if got := sent["region"].(map[string]interface{})["coordinate_space"]; got != "normalized" {
		t.Fatalf("region.coordinate_space = %v, want normalized", got)
	}

	var update models.UpdateConfigPayload
	if err := json.Unmarshal([]byte(`{"timestamp":1,"config":`+string(data)+`}`), &update); err != nil {
		t.Fatal(err)
	}
	if !update.Config.Region.IsNormalized() || update.Config.Region.Polygon[0].Coordinates[0].X != 0.1 {
		t.Fatalf("decoded region = %+v", update.Config.Region)
	}

	// A legacy region doesn't get the field.
	legacy, _ := json.Marshal(models.Region{Polygon: []models.Polygon{}})
	if strings.Contains(string(legacy), "coordinate_space") {
		t.Fatalf("legacy region JSON = %s, want no coordinate_space", legacy)
	}
}
