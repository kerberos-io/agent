package models_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/kerberos-io/agent/machinery/src/models"
)

func TestNormalizePTZSpeed(t *testing.T) {
	tests := []struct {
		speed float64
		want  float64
	}{
		{speed: 0, want: 1},
		{speed: 0.01, want: 0.01},
		{speed: 0.5, want: 0.5},
		{speed: 1, want: 1},
		{speed: 1.5, want: 1},
		{speed: -0.2, want: 1},
		{speed: math.NaN(), want: 1},
		{speed: math.Inf(1), want: 1},
		{speed: math.Inf(-1), want: 1},
	}
	for _, test := range tests {
		if got := models.NormalizePTZSpeed(test.speed); got != test.want {
			t.Errorf("NormalizePTZSpeed(%v) = %v, want %v", test.speed, got, test.want)
		}
	}
}

func TestIPCameraPTZSpeedJSON(t *testing.T) {
	var camera models.IPCamera
	if err := json.Unmarshal([]byte(`{"onvif_ptz_speed":0.6}`), &camera); err != nil {
		t.Fatal(err)
	}
	if camera.ONVIFPTZSpeed != 0.6 {
		t.Fatalf("ONVIFPTZSpeed = %v, want 0.6", camera.ONVIFPTZSpeed)
	}

	// Unset stays out of the saved config.
	encoded, err := json.Marshal(models.IPCamera{})
	if err != nil {
		t.Fatal(err)
	}
	if containsKey(encoded, "onvif_ptz_speed") {
		t.Fatalf("empty IPCamera JSON = %s, want no onvif_ptz_speed", encoded)
	}
}

func containsKey(encoded []byte, key string) bool {
	var fields map[string]any
	_ = json.Unmarshal(encoded, &fields)
	_, ok := fields[key]
	return ok
}
