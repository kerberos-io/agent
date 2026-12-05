package onvif

import (
	"encoding/xml"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kerberos-io/onvif/ptz"
	xsdonvif "github.com/kerberos-io/onvif/xsd/onvif"
)

type fakePTZMoveClient struct {
	current              ptzTarget
	target               ptzTarget
	lastVelocity         ptzVelocity
	absoluteErr          error
	continuousErr        error
	stopErr              error
	ignoreAbsolute       bool
	absoluteKeepsZoom    bool // a native move reaches pan/tilt but not the zoom
	stalled              bool
	incompletePosition   bool
	positionErr          error
	positionErrAtCall    int
	positionCalls        int
	absoluteCalls        int
	continuousVelocities []ptzVelocity
	stopCalls            int
	moving               bool
}

func (client *fakePTZMoveClient) GetPosition() (xsdonvif.PTZVector, error) {
	client.positionCalls++
	if client.positionErr != nil && client.positionCalls == client.positionErrAtCall {
		return xsdonvif.PTZVector{}, client.positionErr
	}
	if client.moving && !client.stalled {
		client.current.Pan = moveFakeAxis(client.current.Pan, client.target.Pan, client.lastVelocity.Pan)
		client.current.Tilt = moveFakeAxis(client.current.Tilt, client.target.Tilt, client.lastVelocity.Tilt)
		client.current.Zoom = moveFakeAxis(client.current.Zoom, client.target.Zoom, client.lastVelocity.Zoom)
	}

	panTilt := &xsdonvif.Vector2D{X: client.current.Pan, Y: client.current.Tilt}
	if client.incompletePosition {
		return xsdonvif.PTZVector{PanTilt: panTilt}, nil
	}
	return xsdonvif.PTZVector{
		PanTilt: panTilt,
		Zoom:    &xsdonvif.Vector1D{X: client.current.Zoom},
	}, nil
}

func (client *fakePTZMoveClient) AbsoluteMove(target ptzTarget) error {
	client.absoluteCalls++
	client.target = target
	if client.absoluteErr != nil {
		return client.absoluteErr
	}
	if !client.ignoreAbsolute {
		zoom := client.current.Zoom
		client.current = target
		// A pan/tilt-only AbsoluteMove carries no zoom, so the camera keeps it.
		if target.KeepZoom || client.absoluteKeepsZoom {
			client.current.Zoom = zoom
		}
	}
	return nil
}

func (client *fakePTZMoveClient) ContinuousMove(velocity ptzVelocity) error {
	if client.continuousErr != nil {
		return client.continuousErr
	}
	client.lastVelocity = velocity
	client.continuousVelocities = append(client.continuousVelocities, velocity)
	client.moving = true
	return nil
}

func (client *fakePTZMoveClient) Stop() error {
	client.stopCalls++
	client.moving = false
	return client.stopErr
}

func moveFakeAxis(current float64, target float64, velocity float64) float64 {
	step := velocity * 0.5
	if step == 0 {
		return current
	}
	next := current + step
	if (velocity > 0 && next >= target) || (velocity < 0 && next <= target) {
		return target
	}
	return next
}

func testPTZMoveOptions() ptzMoveOptions {
	options := defaultPTZMoveOptions
	options.NativeTimeout = 50 * time.Millisecond
	options.ContinuousTimeout = 100 * time.Millisecond
	options.NoProgressTimeout = 10 * time.Millisecond
	options.PollInterval = time.Millisecond
	options.ProgressEpsilon = 0.0001
	options.VelocityChange = 0.01
	return options
}

func TestMoveToPositionUsesVerifiedNativeMove(t *testing.T) {
	target := ptzTarget{Pan: 0.5, Tilt: -0.25, Zoom: 0.4}
	client := &fakePTZMoveClient{}

	err := moveToPosition(client, ptzMoveSupport{Absolute: true, Continuous: true}, target, testPTZMoveOptions())
	if err != nil {
		t.Fatalf("moveToPosition() error = %v", err)
	}
	if client.absoluteCalls != 1 {
		t.Fatalf("absolute calls = %d, want 1", client.absoluteCalls)
	}
	if len(client.continuousVelocities) != 0 {
		t.Fatalf("continuous calls = %d, want 0", len(client.continuousVelocities))
	}
}

func TestMoveToPositionFallsBackToSimultaneousContinuousMove(t *testing.T) {
	target := ptzTarget{Pan: 0.5, Tilt: -0.25, Zoom: 0.4}
	client := &fakePTZMoveClient{
		target:      target,
		absoluteErr: errors.New("absolute move rejected"),
	}

	err := moveToPosition(client, ptzMoveSupport{Absolute: true, Continuous: true}, target, testPTZMoveOptions())
	if err != nil {
		t.Fatalf("moveToPosition() error = %v", err)
	}
	if len(client.continuousVelocities) == 0 {
		t.Fatal("continuous fallback was not used")
	}
	first := client.continuousVelocities[0]
	if first.Pan == 0 || first.Tilt == 0 || first.Zoom == 0 {
		t.Fatalf("first fallback velocity = %+v, want all axes moving", first)
	}
	if client.stopCalls != 2 {
		t.Fatalf("stop calls = %d, want native cleanup and fallback cleanup", client.stopCalls)
	}
}

func TestMoveToPositionFallsBackWhenNativeMoveMakesNoProgress(t *testing.T) {
	target := ptzTarget{Pan: 0.3, Tilt: 0.2, Zoom: 0.1}
	client := &fakePTZMoveClient{
		target:         target,
		ignoreAbsolute: true,
	}
	options := testPTZMoveOptions()
	options.NoProgressTimeout = 3 * time.Millisecond

	err := moveToPosition(client, ptzMoveSupport{Absolute: true, Continuous: true}, target, options)
	if err != nil {
		t.Fatalf("moveToPosition() error = %v", err)
	}
	if len(client.continuousVelocities) == 0 {
		t.Fatal("continuous fallback was not used")
	}
}

func TestMoveToPositionStopsAfterContinuousStatusError(t *testing.T) {
	target := ptzTarget{Pan: 0.3, Tilt: 0.2, Zoom: 0.1}
	client := &fakePTZMoveClient{
		target:            target,
		positionErr:       errors.New("status unavailable"),
		positionErrAtCall: 3,
	}

	err := moveToPosition(client, ptzMoveSupport{Continuous: true}, target, testPTZMoveOptions())
	if err == nil || !strings.Contains(err.Error(), "status unavailable") {
		t.Fatalf("moveToPosition() error = %v, want status error", err)
	}
	if client.stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", client.stopCalls)
	}
}

func TestMoveToPositionStopsWhenContinuousMoveIsRejected(t *testing.T) {
	target := ptzTarget{Pan: 0.3, Tilt: 0.2, Zoom: 0.1}
	client := &fakePTZMoveClient{
		target:        target,
		continuousErr: errors.New("continuous move rejected"),
	}

	err := moveToPosition(client, ptzMoveSupport{Continuous: true}, target, testPTZMoveOptions())
	if err == nil || !strings.Contains(err.Error(), "continuous move rejected") {
		t.Fatalf("moveToPosition() error = %v, want movement error", err)
	}
	if client.stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", client.stopCalls)
	}
}

func TestMoveToPositionReturnsNoProgressErrorAndStops(t *testing.T) {
	target := ptzTarget{Pan: 0.3, Tilt: 0.2, Zoom: 0.1}
	client := &fakePTZMoveClient{
		target:  target,
		stalled: true,
	}
	options := testPTZMoveOptions()
	options.NoProgressTimeout = 3 * time.Millisecond

	err := moveToPosition(client, ptzMoveSupport{Continuous: true}, target, options)
	if err == nil || !strings.Contains(err.Error(), "made no progress") {
		t.Fatalf("moveToPosition() error = %v, want no-progress error", err)
	}
	if client.stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", client.stopCalls)
	}
}

func TestMoveToPositionReturnsDeadlineErrorAndStops(t *testing.T) {
	target := ptzTarget{Pan: 100, Tilt: 100, Zoom: 100}
	client := &fakePTZMoveClient{target: target}
	options := testPTZMoveOptions()
	options.ContinuousTimeout = 3 * time.Millisecond
	options.NoProgressTimeout = 50 * time.Millisecond

	err := moveToPosition(client, ptzMoveSupport{Continuous: true}, target, options)
	if err == nil || !strings.Contains(err.Error(), "target not reached within") {
		t.Fatalf("moveToPosition() error = %v, want deadline error", err)
	}
	if client.stopCalls != 1 {
		t.Fatalf("stop calls = %d, want 1", client.stopCalls)
	}
}

func TestMoveToPositionRejectsIncompletePosition(t *testing.T) {
	client := &fakePTZMoveClient{incompletePosition: true}

	err := moveToPosition(client, ptzMoveSupport{Continuous: true}, ptzTarget{Pan: 0.1}, testPTZMoveOptions())
	if err == nil || !strings.Contains(err.Error(), "incomplete PTZ position") {
		t.Fatalf("moveToPosition() error = %v, want incomplete-position error", err)
	}
}

func TestCombinedContinuousMoveVelocityIncludesEveryAxis(t *testing.T) {
	request := ptz.ContinuousMove{
		Velocity: ptz.Speed{
			PanTilt: &xsdonvif.Vector2D{X: 0.5, Y: -0.25},
			Zoom:    &xsdonvif.Vector1D{X: 0.2},
		},
	}

	encoded, err := xml.Marshal(request)
	if err != nil {
		t.Fatalf("xml.Marshal() error = %v", err)
	}
	xmlBody := string(encoded)
	if !strings.Contains(xmlBody, `PanTilt x="0.5" y="-0.25"`) {
		t.Fatalf("ContinuousMove XML = %s, want pan and tilt", xmlBody)
	}
	if !strings.Contains(xmlBody, `Zoom x="0.2"`) {
		t.Fatalf("ContinuousMove XML = %s, want zoom", xmlBody)
	}
}

func TestGetPTZFunctionsHandlesMissingConfiguration(t *testing.T) {
	functions, canZoom, canPanTilt := GetPTZFunctionsFromDevice(ptz.GetConfigurationsResponse{})
	if len(functions) != 0 || canZoom || canPanTilt {
		t.Fatalf("GetPTZFunctionsFromDevice() = %v, %t, %t; want empty capabilities", functions, canZoom, canPanTilt)
	}
}

func TestMoveToPositionKeepZoomVerifiesPanTiltOnly(t *testing.T) {
	// The camera sits at zoom 0.6; the payload's zoom is ignored (MoveToPosition
	// zeroes it), so the reported zoom differs from target.Zoom.
	client := &fakePTZMoveClient{current: ptzTarget{Pan: -0.2, Tilt: 0.1, Zoom: 0.6}}
	target := ptzTarget{Pan: 0.5, Tilt: -0.25, KeepZoom: true}

	err := moveToPosition(client, ptzMoveSupport{Absolute: true, Continuous: true}, target, testPTZMoveOptions())
	if err != nil {
		t.Fatalf("moveToPosition() error = %v", err)
	}
	if client.absoluteCalls != 1 || len(client.continuousVelocities) != 0 || client.stopCalls != 0 {
		t.Fatalf("absolute/continuous/stop calls = %d/%d/%d, want 1/0/0",
			client.absoluteCalls, len(client.continuousVelocities), client.stopCalls)
	}
	if client.current.Zoom != 0.6 {
		t.Fatalf("zoom = %v, want unchanged 0.6", client.current.Zoom)
	}
}

func TestMoveToPositionKeepZoomAcceptsPositionWithoutZoom(t *testing.T) {
	client := &fakePTZMoveClient{incompletePosition: true}
	target := ptzTarget{Pan: 0.3, Tilt: 0.2, KeepZoom: true}

	if err := moveToPosition(client, ptzMoveSupport{Absolute: true}, target, testPTZMoveOptions()); err != nil {
		t.Fatalf("moveToPosition() error = %v", err)
	}
}

func TestMoveToPositionKeepZoomFallbackNeverMovesZoom(t *testing.T) {
	client := &fakePTZMoveClient{
		current:     ptzTarget{Zoom: 0.6},
		absoluteErr: errors.New("absolute move rejected"),
	}
	target := ptzTarget{Pan: 0.5, Tilt: -0.25, KeepZoom: true}
	client.target = target

	err := moveToPosition(client, ptzMoveSupport{Absolute: true, Continuous: true}, target, testPTZMoveOptions())
	if err != nil {
		t.Fatalf("moveToPosition() error = %v", err)
	}
	if len(client.continuousVelocities) == 0 {
		t.Fatal("continuous fallback was not used")
	}
	if first := client.continuousVelocities[0]; first.Pan == 0 || first.Tilt == 0 {
		t.Fatalf("first fallback velocity = %+v, want pan and tilt moving", first)
	}
	for _, velocity := range client.continuousVelocities {
		if velocity.Zoom != 0 {
			t.Fatalf("fallback velocity = %+v, want zero zoom velocity", velocity)
		}
	}
	if client.current.Pan != target.Pan || client.current.Tilt != target.Tilt || client.current.Zoom != 0.6 {
		t.Fatalf("position = %+v, want pan/tilt on target and zoom unchanged 0.6", client.current)
	}
}

// When a native move reaches pan/tilt but the camera reports another zoom,
// keepZoom accepts the move while the default still verifies and corrects zoom.
func TestMoveToPositionZoomMismatchWithAndWithoutKeepZoom(t *testing.T) {
	for _, keepZoom := range []bool{true, false} {
		client := &fakePTZMoveClient{
			current:           ptzTarget{Zoom: 0.6},
			absoluteKeepsZoom: true,
		}
		target := ptzTarget{Pan: 0.5, Tilt: -0.25, Zoom: 0.2, KeepZoom: keepZoom}
		if keepZoom {
			target.Zoom = 0 // as MoveToPosition does
		}
		options := testPTZMoveOptions()
		options.NoProgressTimeout = 3 * time.Millisecond

		if err := moveToPosition(client, ptzMoveSupport{Absolute: true, Continuous: true}, target, options); err != nil {
			t.Fatalf("keepZoom=%v: moveToPosition() error = %v", keepZoom, err)
		}
		if keepZoom {
			if len(client.continuousVelocities) != 0 || client.current.Zoom != 0.6 {
				t.Fatalf("keepZoom: continuous calls = %d, zoom = %v; want 0 calls and zoom 0.6",
					len(client.continuousVelocities), client.current.Zoom)
			}
			continue
		}
		if len(client.continuousVelocities) == 0 {
			t.Fatal("without keepZoom: zoom mismatch was not corrected by the continuous fallback")
		}
		first := client.continuousVelocities[0]
		if first.Pan != 0 || first.Tilt != 0 || first.Zoom >= 0 {
			t.Fatalf("without keepZoom: first fallback velocity = %+v, want zoom-out only", first)
		}
		if client.current.Zoom != 0.2 {
			t.Fatalf("without keepZoom: zoom = %v, want corrected to 0.2", client.current.Zoom)
		}
	}
}
