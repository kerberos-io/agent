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

// TestOnvifActionPTZKeepZoomJSON decodes an update-ptz-position value the way
// the MQTT router and onvif.HandleONVIFActions do (OnvifAction, then its
// payload into OnvifActionPTZ).
func TestOnvifActionPTZKeepZoomJSON(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "keepZoom true", value: `{"action":"absolute-move","payload":{"x":0.1,"y":-0.2,"z":0.3,"keepZoom":true}}`, want: true},
		{name: "keepZoom false", value: `{"action":"absolute-move","payload":{"x":0.1,"y":-0.2,"z":0.3,"keepZoom":false}}`, want: false},
		{name: "keepZoom absent (older frontends)", value: `{"action":"absolute-move","payload":{"x":0.1,"y":-0.2,"z":0.3}}`, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var action models.OnvifAction
			if err := json.Unmarshal([]byte(test.value), &action); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(action.Payload)
			if err != nil {
				t.Fatal(err)
			}
			var ptz models.OnvifActionPTZ
			if err := json.Unmarshal(payload, &ptz); err != nil {
				t.Fatal(err)
			}
			if action.Action != "absolute-move" || ptz.KeepZoom != test.want {
				t.Fatalf("action = %q, KeepZoom = %v; want absolute-move, %v", action.Action, ptz.KeepZoom, test.want)
			}
			if ptz.X != 0.1 || ptz.Y != -0.2 || ptz.Z != 0.3 {
				t.Fatalf("x/y/z = %v/%v/%v, want 0.1/-0.2/0.3", ptz.X, ptz.Y, ptz.Z)
			}
		})
	}
}
