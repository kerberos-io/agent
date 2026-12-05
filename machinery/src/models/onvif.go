package models

import "math"

// DefaultPTZSpeed is the PTZ move speed used when none (or an invalid one) is
// configured: full speed in the generic ONVIF speed space.
const DefaultPTZSpeed = 1.0

// NormalizePTZSpeed returns a usable PTZ move speed in (0, 1]. Unset (0),
// negative, NaN and infinite values fall back to DefaultPTZSpeed; values above
// 1 are clamped to 1.
func NormalizePTZSpeed(speed float64) float64 {
	if math.IsNaN(speed) || math.IsInf(speed, 0) || speed <= 0 {
		return DefaultPTZSpeed
	}
	if speed > 1 {
		return 1
	}
	return speed
}

type OnvifAction struct {
	Action  string      `json:"action" bson:"action"`
	Payload interface{} `json:"payload" bson:"payload"`
}

type OnvifActionPTZ struct {
	Left   int     `json:"left" bson:"left"`
	Right  int     `json:"right" bson:"right"`
	Up     int     `json:"up" bson:"up"`
	Down   int     `json:"down" bson:"down"`
	Center int     `json:"center" bson:"center"`
	Zoom   float64 `json:"zoom" bson:"zoom"`
	Focus  float64 `json:"focus" bson:"focus"`
	X      float64 `json:"x" bson:"x"`
	Y      float64 `json:"y" bson:"y"`
	Z      float64 `json:"z" bson:"z"`
	// KeepZoom makes an absolute-move a pan/tilt-only move: Z is ignored and
	// the camera's zoom is never sent, verified or corrected. Older clients
	// leave it out (false), which keeps moving and verifying zoom as before.
	KeepZoom bool   `json:"keepZoom" bson:"keepZoom"`
	Preset   string `json:"preset" bson:"preset"`
}

type OnvifActionPreset struct {
	Name  string `json:"name" bson:"name"`
	Token string `json:"token" bson:"token"`
}
