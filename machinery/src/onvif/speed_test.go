package onvif

import (
	"encoding/xml"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/onvif"
	"github.com/kerberos-io/onvif/ptz"
	xsd "github.com/kerberos-io/onvif/xsd"
	xsdonvif "github.com/kerberos-io/onvif/xsd/onvif"
)

const (
	testPanTiltPositionSpace = "http://www.onvif.org/ver10/tptz/PanTiltSpaces/PositionGenericSpace"
	testZoomPositionSpace    = "http://www.onvif.org/ver10/tptz/ZoomSpaces/PositionGenericSpace"
)

func testAbsolutePTZConfiguration() xsdonvif.PTZConfiguration {
	panTiltSpace := xsd.AnyURI(testPanTiltPositionSpace)
	zoomSpace := xsd.AnyURI(testZoomPositionSpace)
	return xsdonvif.PTZConfiguration{
		DefaultAbsolutePantTiltPositionSpace: &panTiltSpace,
		DefaultAbsoluteZoomPositionSpace:     &zoomSpace,
	}
}

var (
	xmlWhitespaceBetweenTags = regexp.MustCompile(`>\s+<`)
	xmlSelfClosingTag        = regexp.MustCompile(`<([\w:]+)([^<>]*?)\s*/>`)
)

// compactXML turns the library's indented, self-closing SOAP output into the
// layout encoding/xml produces, so request bodies compare the same way.
func compactXML(body string) string {
	body = xmlWhitespaceBetweenTags.ReplaceAllString(body, "><")
	return xmlSelfClosingTag.ReplaceAllString(body, "<$1$2></$1>")
}

// speedElement returns the <tptz:Speed> element of an encoded request.
func speedElement(t *testing.T, body string) string {
	t.Helper()
	body = compactXML(body)
	start := strings.Index(body, "<tptz:Speed>")
	end := strings.Index(body, "</tptz:Speed>")
	if start < 0 || end < start {
		t.Fatalf("request has no tptz:Speed element:\n%s", body)
	}
	return body[start : end+len("</tptz:Speed>")]
}

func TestAbsoluteMoveRequestCarriesConfiguredSpeed(t *testing.T) {
	tests := []struct {
		name       string
		configured float64
		want       string
	}{
		{name: "unset defaults to full speed", configured: 0, want: "1"},
		{name: "configured speed", configured: 0.5, want: "0.5"},
		{name: "above one is clamped", configured: 2, want: "1"},
		{name: "negative falls back to full speed", configured: -0.3, want: "1"},
		{name: "NaN falls back to full speed", configured: math.NaN(), want: "1"},
		{name: "infinity falls back to full speed", configured: math.Inf(1), want: "1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := absoluteMoveRequest(testAbsolutePTZConfiguration(), "profile_1",
				ptzTarget{Pan: 0.25, Tilt: -0.5, Zoom: 0.1}, models.NormalizePTZSpeed(test.configured))

			encoded, err := xml.Marshal(request)
			if err != nil {
				t.Fatalf("xml.Marshal() error = %v", err)
			}
			body := string(encoded)
			speed := speedElement(t, body)
			wantSpeed := `<tptz:Speed><onvif:PanTilt x="` + test.want + `" y="` + test.want + `"></onvif:PanTilt><onvif:Zoom x="` + test.want + `"></onvif:Zoom></tptz:Speed>`
			if speed != wantSpeed {
				t.Fatalf("speed = %s, want %s", speed, wantSpeed)
			}
			if strings.Contains(speed, "space=") {
				t.Fatalf("speed = %s, want no space so the camera uses its default speed space", speed)
			}
			// The position keeps its absolute spaces.
			if !strings.Contains(body, `<PanTilt x="0.25" y="-0.5" space="`+testPanTiltPositionSpace+`">`) {
				t.Fatalf("AbsoluteMove XML = %s, want pan/tilt position with its space", body)
			}
			if !strings.Contains(body, `<Zoom x="0.1" space="`+testZoomPositionSpace+`">`) {
				t.Fatalf("AbsoluteMove XML = %s, want zoom position with its space", body)
			}
		})
	}
}

func TestAbsoluteMoveRequestWithoutSpeedOmitsElement(t *testing.T) {
	request := absoluteMoveRequest(testAbsolutePTZConfiguration(), "profile_1", ptzTarget{Pan: 0.1}, 1)
	request.Speed = nil

	encoded, err := xml.Marshal(request)
	if err != nil {
		t.Fatalf("xml.Marshal() error = %v", err)
	}
	if strings.Contains(string(encoded), "Speed") {
		t.Fatalf("AbsoluteMove XML = %s, want no Speed element", encoded)
	}
}

func TestGotoPresetRequestCarriesSpeed(t *testing.T) {
	request := gotoPresetRequest("profile_1", "preset_3", models.NormalizePTZSpeed(0.4))

	encoded, err := xml.Marshal(request)
	if err != nil {
		t.Fatalf("xml.Marshal() error = %v", err)
	}
	body := string(encoded)
	want := `<tptz:Speed><onvif:PanTilt x="0.4" y="0.4"></onvif:PanTilt><onvif:Zoom x="0.4"></onvif:Zoom></tptz:Speed>`
	if speedElement(t, body) != want {
		t.Fatalf("GotoPreset XML = %s, want %s", body, want)
	}
	if !strings.Contains(body, "<tptz:PresetToken>preset_3</tptz:PresetToken>") {
		t.Fatalf("GotoPreset XML = %s, want preset token", body)
	}
}

func TestPTZMoveOptionsForSpeed(t *testing.T) {
	tests := []struct {
		configured float64
		wantMax    float64
		wantMin    float64
	}{
		{configured: 0, wantMax: 1, wantMin: defaultPTZMoveOptions.MinVelocity},
		{configured: 0.5, wantMax: 0.5, wantMin: defaultPTZMoveOptions.MinVelocity},
		{configured: 3, wantMax: 1, wantMin: defaultPTZMoveOptions.MinVelocity},
		{configured: -1, wantMax: 1, wantMin: defaultPTZMoveOptions.MinVelocity},
		// A speed below the minimum velocity lowers the minimum with it.
		{configured: 0.05, wantMax: 0.05, wantMin: 0.05},
	}
	for _, test := range tests {
		options := ptzMoveOptionsForSpeed(test.configured)
		if options.MaxVelocity != test.wantMax || options.MinVelocity != test.wantMin {
			t.Errorf("ptzMoveOptionsForSpeed(%v) max/min = %v/%v, want %v/%v",
				test.configured, options.MaxVelocity, options.MinVelocity, test.wantMax, test.wantMin)
		}
		if options.VelocityGain != defaultPTZMoveOptions.VelocityGain ||
			options.PanTolerance != defaultPTZMoveOptions.PanTolerance ||
			options.NoProgressTimeout != defaultPTZMoveOptions.NoProgressTimeout {
			t.Errorf("ptzMoveOptionsForSpeed(%v) changed gain, tolerance or no-progress settings", test.configured)
		}
	}
	if defaultPTZMoveOptions.MaxVelocity != 1 {
		t.Errorf("default MaxVelocity = %v, want 1", defaultPTZMoveOptions.MaxVelocity)
	}
}

func TestContinuousFallbackVelocityCappedBySpeed(t *testing.T) {
	for _, speed := range []float64{1, 0.6, 0.3, 0.05} {
		options := testPTZMoveOptions()
		capped := ptzMoveOptionsForSpeed(speed)
		options.MaxVelocity = capped.MaxVelocity
		options.MinVelocity = capped.MinVelocity

		// A large move on every axis.
		target := ptzTarget{Pan: 0.9, Tilt: -0.8, Zoom: 0.7}
		client := &fakePTZMoveClient{target: target}
		options.ContinuousTimeout = 2 * options.ContinuousTimeout

		if err := moveToPosition(client, ptzMoveSupport{Continuous: true}, target, options); err != nil {
			t.Fatalf("speed %v: moveToPosition() error = %v", speed, err)
		}
		if len(client.continuousVelocities) == 0 {
			t.Fatalf("speed %v: continuous move was not used", speed)
		}
		for _, velocity := range client.continuousVelocities {
			for _, axis := range []float64{velocity.Pan, velocity.Tilt, velocity.Zoom} {
				if math.Abs(axis) > speed+1e-9 {
					t.Fatalf("speed %v: velocity %+v exceeds the configured speed", speed, velocity)
				}
			}
		}
		first := client.continuousVelocities[0]
		if first.Pan != speed || first.Tilt != -speed || first.Zoom != speed {
			t.Fatalf("speed %v: first velocity = %+v, want full configured speed on every axis", speed, first)
		}
	}
}

// fakePTZDevice is an ONVIF device with a PTZ service. It records PTZ request
// bodies, answers GetStatus with the current position (which jumps to the
// target after an AbsoluteMove) and can reject requests that carry a speed.
type fakePTZDevice struct {
	mu                sync.Mutex
	bodies            []string
	position          ptzTarget
	target            ptzTarget
	rejectSpeed       bool
	absoluteMoveCalls int
}

func newFakePTZDevice(t *testing.T, fake *fakePTZDevice) *onvif.Device {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		if r.URL.Path != "/onvif/ptz_service" {
			// GetCapabilities: advertise the PTZ service on this server.
			_, _ = w.Write([]byte(`<Envelope><Body><GetCapabilitiesResponse><Capabilities><PTZ><XAddr>` +
				srv.URL + `/onvif/ptz_service</XAddr></PTZ></Capabilities></GetCapabilitiesResponse></Body></Envelope>`))
			return
		}

		fake.mu.Lock()
		defer fake.mu.Unlock()
		switch {
		case strings.Contains(body, "GetStatus"):
			_, _ = w.Write([]byte(`<Envelope><Body><GetStatusResponse><PTZStatus><Position>` +
				`<PanTilt x="` + formatFloat(fake.position.Pan) + `" y="` + formatFloat(fake.position.Tilt) + `"/>` +
				`<Zoom x="` + formatFloat(fake.position.Zoom) + `"/>` +
				`</Position></PTZStatus></GetStatusResponse></Body></Envelope>`))
		case strings.Contains(body, "AbsoluteMove"):
			fake.bodies = append(fake.bodies, body)
			fake.absoluteMoveCalls++
			if fake.rejectSpeed && strings.Contains(body, "Speed") {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`<Envelope><Body><Fault><Reason>Speed not supported</Reason></Fault></Body></Envelope>`))
				return
			}
			fake.position = fake.target
			_, _ = w.Write([]byte(`<Envelope><Body><AbsoluteMoveResponse/></Body></Envelope>`))
		default:
			fake.bodies = append(fake.bodies, body)
			_, _ = w.Write([]byte(`<Envelope><Body/></Envelope>`))
		}
	}))
	t.Cleanup(srv.Close)

	dev, err := onvif.NewDevice(onvif.DeviceParams{Xaddr: strings.TrimPrefix(srv.URL, "http://")})
	if err != nil {
		t.Fatalf("NewDevice() error = %v", err)
	}
	return dev
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

func (fake *fakePTZDevice) recorded() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return append([]string(nil), fake.bodies...)
}

func testPTZConfigurations() ptz.GetConfigurationsResponse {
	return ptz.GetConfigurationsResponse{PTZConfiguration: []xsdonvif.PTZConfiguration{testAbsolutePTZConfiguration()}}
}

func TestMoveToPositionSendsConfiguredSpeed(t *testing.T) {
	target := ptzTarget{Pan: 0.5, Tilt: 0.25, Zoom: 0.2}
	fake := &fakePTZDevice{target: target}
	dev := newFakePTZDevice(t, fake)

	if err := MoveToPosition(dev, testPTZConfigurations(), "profile_1", target.Pan, target.Tilt, target.Zoom, false, 0.75); err != nil {
		t.Fatalf("MoveToPosition() error = %v", err)
	}
	bodies := fake.recorded()
	if len(bodies) != 1 {
		t.Fatalf("PTZ requests = %d, want 1 AbsoluteMove: %v", len(bodies), bodies)
	}
	want := `<tptz:Speed><onvif:PanTilt x="0.75" y="0.75"></onvif:PanTilt><onvif:Zoom x="0.75"></onvif:Zoom></tptz:Speed>`
	if speedElement(t, bodies[0]) != want {
		t.Fatalf("AbsoluteMove body = %s, want speed %s", bodies[0], want)
	}
	if !strings.Contains(compactXML(bodies[0]), `<Zoom x="0.2" space="`+testZoomPositionSpace+`">`) {
		t.Fatalf("AbsoluteMove body = %s, want zoom position", bodies[0])
	}
}

func TestAbsoluteMoveRequestKeepZoomOmitsZoom(t *testing.T) {
	request := absoluteMoveRequest(testAbsolutePTZConfiguration(), "profile_1",
		ptzTarget{Pan: 0.25, Tilt: -0.5, Zoom: 0.1, KeepZoom: true}, 0.5)

	encoded, err := xml.Marshal(request)
	if err != nil {
		t.Fatalf("xml.Marshal() error = %v", err)
	}
	body := string(encoded)
	wantPosition := `<tptz:Position><PanTilt x="0.25" y="-0.5" space="` + testPanTiltPositionSpace + `"></PanTilt></tptz:Position>`
	if !strings.Contains(body, wantPosition) {
		t.Fatalf("AbsoluteMove XML = %s, want position %s", body, wantPosition)
	}
	wantSpeed := `<tptz:Speed><onvif:PanTilt x="0.5" y="0.5"></onvif:PanTilt></tptz:Speed>`
	if speed := speedElement(t, body); speed != wantSpeed {
		t.Fatalf("speed = %s, want %s", speed, wantSpeed)
	}
	if strings.Contains(body, "Zoom") {
		t.Fatalf("AbsoluteMove XML = %s, want no zoom position or speed", body)
	}
}

func TestMoveToPositionKeepZoomSendsPanTiltOnly(t *testing.T) {
	// The camera is at zoom 0.6 and keeps it; the payload asks for zoom 0.2,
	// which keepZoom ignores. The pan/tilt readback alone confirms the move.
	fake := &fakePTZDevice{
		position: ptzTarget{Pan: -0.1, Tilt: 0, Zoom: 0.6},
		target:   ptzTarget{Pan: 0.5, Tilt: 0.25, Zoom: 0.6},
	}
	dev := newFakePTZDevice(t, fake)

	if err := MoveToPosition(dev, testPTZConfigurations(), "profile_1", 0.5, 0.25, 0.2, true, 0.75); err != nil {
		t.Fatalf("MoveToPosition() error = %v", err)
	}
	bodies := fake.recorded()
	if len(bodies) != 1 {
		t.Fatalf("PTZ requests = %d, want 1 AbsoluteMove and no stop or continuous move: %v", len(bodies), bodies)
	}
	body := compactXML(bodies[0])
	if !strings.Contains(body, `<PanTilt x="0.5" y="0.25" space="`+testPanTiltPositionSpace+`">`) {
		t.Fatalf("AbsoluteMove body = %s, want pan/tilt position", body)
	}
	want := `<tptz:Speed><onvif:PanTilt x="0.75" y="0.75"></onvif:PanTilt></tptz:Speed>`
	if speedElement(t, body) != want {
		t.Fatalf("AbsoluteMove body = %s, want speed %s", body, want)
	}
	if strings.Contains(body, "Zoom") {
		t.Fatalf("AbsoluteMove body = %s, want no zoom position or speed", body)
	}
}

func TestAbsolutePanTiltMoveDefaultsToFullSpeed(t *testing.T) {
	fake := &fakePTZDevice{}
	dev := newFakePTZDevice(t, fake)

	if err := AbsolutePanTiltMove(dev, testPTZConfigurations(), "profile_1", 0, 0, 0, 0); err != nil {
		t.Fatalf("AbsolutePanTiltMove() error = %v", err)
	}
	bodies := fake.recorded()
	if len(bodies) != 1 {
		t.Fatalf("PTZ requests = %d, want 1", len(bodies))
	}
	want := `<tptz:Speed><onvif:PanTilt x="1" y="1"></onvif:PanTilt><onvif:Zoom x="1"></onvif:Zoom></tptz:Speed>`
	if speedElement(t, bodies[0]) != want {
		t.Fatalf("AbsoluteMove body = %s, want speed %s", bodies[0], want)
	}
}

func TestAbsoluteMoveRetriesWithoutSpeedWhenRejected(t *testing.T) {
	target := ptzTarget{Pan: -0.4, Tilt: 0.1, Zoom: 0.3}
	fake := &fakePTZDevice{target: target, rejectSpeed: true}
	dev := newFakePTZDevice(t, fake)

	if err := MoveToPosition(dev, testPTZConfigurations(), "profile_1", target.Pan, target.Tilt, target.Zoom, false, 0.5); err != nil {
		t.Fatalf("MoveToPosition() error = %v", err)
	}
	bodies := fake.recorded()
	if len(bodies) != 2 {
		t.Fatalf("AbsoluteMove requests = %d, want a rejected one with speed and a retry without", len(bodies))
	}
	if !strings.Contains(bodies[0], "<tptz:Speed>") {
		t.Fatalf("first AbsoluteMove = %s, want speed", bodies[0])
	}
	if strings.Contains(bodies[1], "Speed") {
		t.Fatalf("retried AbsoluteMove = %s, want no speed", bodies[1])
	}
}

func TestCallWithPTZSpeedFallbackDoesNotRetryTransportErrors(t *testing.T) {
	calls := 0
	err := callWithPTZSpeedFallback("test", func(withSpeed bool) error {
		calls++
		return io.ErrUnexpectedEOF
	})
	if err != io.ErrUnexpectedEOF || calls != 1 {
		t.Fatalf("err = %v, calls = %d; want transport error after 1 call", err, calls)
	}
}
