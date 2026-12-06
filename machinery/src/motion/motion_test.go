package motion

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/motion/motiontest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func intPtr(v int) *int { return &v }

func region() *models.Region {
	return &models.Region{Polygon: []models.Polygon{{
		Coordinates: []models.Coordinate{{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 1, Y: 1}},
	}}}
}

func TestPlanFor(t *testing.T) {
	cases := []struct {
		name        string
		continuous  string
		motion      string
		recording   string
		region      *models.Region
		sensitivity *int
		want        Plan
	}{
		{"motion mode with region", "false", "", "", region(), nil,
			Plan{Detect: true, TriggerRecording: true, Threshold: 150}},
		{"motion mode without region still runs (empty mask skips)", "false", "", "", nil, nil,
			Plan{Detect: true, TriggerRecording: true, Threshold: 150}},
		{"motion mode with motion off", "false", "false", "", region(), nil,
			Plan{Detect: false, TriggerRecording: true, Threshold: 150}},
		{"motion mode with recording off", "false", "", "false", region(), nil,
			Plan{Detect: true, TriggerRecording: false, Threshold: 150}},
		{"motion mode keeps the default for sensitivity 0", "false", "", "", region(), intPtr(0),
			Plan{Detect: true, TriggerRecording: true, Threshold: 150}},
		{"motion mode custom sensitivity", "false", "", "", region(), intPtr(40),
			Plan{Detect: true, TriggerRecording: true, Threshold: 40}},
		{"continuous without region", "true", "", "", nil, nil,
			Plan{Detect: false, Threshold: 150, Continuous: true}},
		{"continuous with empty region", "true", "", "", &models.Region{}, nil,
			Plan{Detect: false, Threshold: 150, Continuous: true}},
		{"continuous with region", "true", "", "", region(), nil,
			Plan{Detect: true, Threshold: 150, Continuous: true}},
		{"continuous ignores capture.motion", "true", "false", "", region(), nil,
			Plan{Detect: true, Threshold: 150, Continuous: true}},
		{"continuous with sensitivity 0 uses the default", "true", "", "", region(), intPtr(0),
			Plan{Detect: true, Threshold: 150, Continuous: true}},
		{"continuous with negative sensitivity uses the default", "true", "", "", region(), intPtr(-5),
			Plan{Detect: true, Threshold: 150, Continuous: true}},
		{"continuous custom sensitivity", "true", "", "", region(), intPtr(60),
			Plan{Detect: true, Threshold: 60, Continuous: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := models.Config{
				Region: tc.region,
				Capture: models.Capture{
					Continuous:           tc.continuous,
					Motion:               tc.motion,
					Recording:            tc.recording,
					PixelChangeThreshold: tc.sensitivity,
				},
			}
			assert.Equal(t, tc.want, PlanFor(config))
		})
	}
}

func configuration(hubKey, continuous string) *models.Configuration {
	return &models.Configuration{Config: models.Config{
		Key:     "cam-1",
		HubKey:  hubKey,
		Capture: models.Capture{Continuous: continuous},
	}}
}

// clock is a controllable time source for the publisher.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestPublisher() (*Publisher, *clock) {
	c := &clock{t: time.Unix(1765024794, 0)}
	p := NewPublisher()
	p.now = c.now
	return p, c
}

func decodeValue(t *testing.T, msg motiontest.Published) (models.Payload, map[string]interface{}) {
	t.Helper()
	raw, ok := msg.Payload.([]byte)
	require.True(t, ok, "hub payload must be packaged bytes")
	var m models.Message
	require.NoError(t, json.Unmarshal(raw, &m))
	return m.Payload, m.Payload.Value
}

func TestPublishToHub(t *testing.T) {
	p, _ := newTestPublisher()
	client := &motiontest.Client{}

	sent := p.Publish(client, configuration("hub-1", "true"), Event{
		Source:  SourcePixel,
		Changes: 412,
		Overlay: map[string]interface{}{"width": 640, "pixelChangeThreshold": 150},
	})
	require.True(t, sent)

	msgs := client.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "kerberos/hub/hub-1", msgs[0].Topic)
	assert.Equal(t, byte(2), msgs[0].QoS)

	payload, value := decodeValue(t, msgs[0])
	assert.Equal(t, "motion", payload.Action)
	assert.Equal(t, "cam-1", payload.DeviceId)
	assert.Equal(t, "pixel", value["source"])
	assert.Equal(t, "continuous", value["recordingMode"])
	assert.Equal(t, "cam-1-pixel-1765024794", value["eventId"])
	assert.EqualValues(t, 1765024794, value["eventStart"])
	assert.EqualValues(t, 1765024794, value["timestamp"])
	assert.EqualValues(t, 412, value["changes"])
	assert.EqualValues(t, 640, value["width"], "overlay fields are kept")
	assert.EqualValues(t, 150, value["pixelChangeThreshold"])
}

func TestPublishRecordingModeMotion(t *testing.T) {
	p, _ := newTestPublisher()
	client := &motiontest.Client{}
	p.Publish(client, configuration("hub-1", "false"), Event{Source: SourceONVIF})

	_, value := decodeValue(t, client.Messages()[0])
	assert.Equal(t, "motion", value["recordingMode"])
	assert.Equal(t, "onvif", value["source"])
	assert.EqualValues(t, 0, value["changes"])
	assert.NotContains(t, value, "width", "ONVIF events carry no overlay")
}

func TestPublishWithoutHubKeyUsesAgentTopic(t *testing.T) {
	p, _ := newTestPublisher()
	client := &motiontest.Client{}
	require.True(t, p.Publish(client, configuration("", "true"), Event{Source: SourcePixel}))

	msgs := client.Messages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "kerberos/agent/cam-1", msgs[0].Topic)
	assert.Equal(t, "motion", msgs[0].Payload)
}

func TestPublishOfflineOrWithoutClientSendsNothing(t *testing.T) {
	p, _ := newTestPublisher()
	client := &motiontest.Client{}
	cfg := configuration("hub-1", "true")
	cfg.Config.Offline = "true"

	assert.False(t, p.Publish(client, cfg, Event{Source: SourcePixel}))
	assert.Empty(t, client.Messages())
	assert.False(t, p.Publish(nil, configuration("hub-1", "true"), Event{Source: SourcePixel}))
}

func TestEventGrouping(t *testing.T) {
	p, c := newTestPublisher()
	client := &motiontest.Client{}
	cfg := configuration("hub-1", "true")
	eventID := func(i int) interface{} {
		_, value := decodeValue(t, client.Messages()[i])
		return value["eventId"]
	}

	p.Publish(client, cfg, Event{Source: SourcePixel})
	c.t = c.t.Add(9 * time.Second)
	p.Publish(client, cfg, Event{Source: SourcePixel})
	c.t = c.t.Add(9 * time.Second) // 18 s after the start, 9 s after the last message
	p.Publish(client, cfg, Event{Source: SourcePixel})
	assert.Equal(t, eventID(0), eventID(1), "within the gap: same event")
	assert.Equal(t, eventID(0), eventID(2), "the gap counts from the last message, not the start")
	_, value := decodeValue(t, client.Messages()[2])
	assert.EqualValues(t, 1765024794, value["eventStart"])

	c.t = c.t.Add(EventGap)
	p.Publish(client, cfg, Event{Source: SourcePixel})
	assert.NotEqual(t, eventID(2), eventID(3), "after a quiet gap: new event")
	_, value = decodeValue(t, client.Messages()[3])
	assert.EqualValues(t, c.t.Unix(), value["eventStart"])
}

func TestEndedMeasuresTheGapFromTheEndOfMotion(t *testing.T) {
	p, c := newTestPublisher()
	client := &motiontest.Client{}
	cfg := configuration("hub-1", "true")
	eventID := func(i int) interface{} {
		_, value := decodeValue(t, client.Messages()[i])
		return value["eventId"]
	}

	p.Publish(client, cfg, Event{Source: SourceONVIF}) // active at 0 s
	c.t = c.t.Add(20 * time.Second)
	p.Ended(SourceONVIF) // inactive at 20 s
	c.t = c.t.Add(5 * time.Second)
	p.Publish(client, cfg, Event{Source: SourceONVIF}) // active again at 25 s
	assert.Equal(t, eventID(0), eventID(1), "only 5 s without motion: same event")

	c.t = c.t.Add(time.Second)
	p.Ended(SourceONVIF)
	c.t = c.t.Add(EventGap)
	p.Publish(client, cfg, Event{Source: SourceONVIF})
	assert.NotEqual(t, eventID(1), eventID(2), "a full gap after the end: new event")
	assert.Len(t, client.Messages(), 3, "Ended publishes nothing")
}

func TestEndedWithoutOpenEventDoesNothing(t *testing.T) {
	p, _ := newTestPublisher()
	p.Ended(SourceONVIF)
	assert.Empty(t, p.events)
}

func TestEventGroupingPerSource(t *testing.T) {
	p, _ := newTestPublisher()
	client := &motiontest.Client{}
	cfg := configuration("hub-1", "true")

	p.Publish(client, cfg, Event{Source: SourcePixel})
	p.Publish(client, cfg, Event{Source: SourceONVIF})

	_, pixel := decodeValue(t, client.Messages()[0])
	_, onvif := decodeValue(t, client.Messages()[1])
	assert.Equal(t, "cam-1-pixel-1765024794", pixel["eventId"])
	assert.Equal(t, "cam-1-onvif-1765024794", onvif["eventId"])
}
