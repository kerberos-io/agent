// Package motion decides when the agent detects motion and publishes the
// resulting motion events on the MQTT motion endpoint, for both the agent's
// pixel detection and the camera's ONVIF motion events.
//
// See specs/continuous-motion-events.md.
package motion

import (
	"strconv"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/kerberos-io/agent/machinery/src/models"
	log "github.com/sirupsen/logrus"
)

// Source says where a motion event came from.
type Source string

const (
	// SourcePixel is the agent's own pixel-change detection inside the region.
	SourcePixel Source = "pixel"
	// SourceONVIF is a motion event raised by the camera over ONVIF.
	SourceONVIF Source = "onvif"
)

const (
	// DefaultPixelChangeThreshold is used when no sensitivity is configured.
	DefaultPixelChangeThreshold = 150

	// EventGap is how long a source must be quiet before the next motion
	// starts a new event (a new eventId).
	EventGap = 10 * time.Second
)

// Plan is what the pixel motion detector should do for a configuration.
type Plan struct {
	// Detect runs pixel motion detection.
	Detect bool
	// TriggerRecording sends detected motion to the recorder. Never true in
	// continuous mode: continuous already records everything.
	TriggerRecording bool
	// Threshold is the pixel-change threshold to use when detecting.
	Threshold int
	// Continuous is true when the agent records 24/7.
	Continuous bool
}

// IsContinuous reports whether the agent records continuously.
func IsContinuous(config models.Config) bool {
	return config.Capture.Continuous == "true"
}

// RecordingMode is the recordingMode field of a motion event.
func RecordingMode(config models.Config) string {
	if IsContinuous(config) {
		return "continuous"
	}
	return "motion"
}

// PlanFor returns the pixel motion plan for a configuration.
//
// Nil, zero or negative sensitivities use the default in both modes, as the
// configuration loader does, so older configurations keep detecting after an
// upgrade.
//
// Motion mode keeps its historical behaviour: capture.motion "false" turns
// detection off. Continuous mode detects only when a region is drawn and
// never triggers a recording.
func PlanFor(config models.Config) Plan {
	plan := Plan{
		Threshold:  DefaultPixelChangeThreshold,
		Continuous: IsContinuous(config),
	}
	sensitivity := config.Capture.PixelChangeThreshold
	if sensitivity != nil && *sensitivity > 0 {
		plan.Threshold = *sensitivity
	}

	if plan.Continuous {
		plan.Detect = config.Region != nil && len(config.Region.Polygon) > 0
		return plan
	}

	plan.Detect = config.Capture.Motion != "false"
	plan.TriggerRecording = config.Capture.Recording != "false"
	return plan
}

// Event is one motion observation to publish.
type Event struct {
	Source Source
	// Time of the observation; zero means now.
	Time time.Time
	// Changes is the changed-pixel count (0 for ONVIF).
	Changes int
	// Overlay holds the live-view overlay fields of a pixel event (width,
	// height, mainWidth, mainHeight, regions, polygon, pixelChangeThreshold).
	Overlay map[string]interface{}
}

type eventState struct {
	id    string
	start time.Time
	last  time.Time
}

// Publisher publishes motion events and groups them into events per source.
// It is safe for concurrent use.
type Publisher struct {
	mu     sync.Mutex
	now    func() time.Time
	events map[Source]*eventState
}

// NewPublisher returns a Publisher with its own grouping state.
func NewPublisher() *Publisher {
	return &Publisher{now: time.Now, events: map[Source]*eventState{}}
}

var defaultPublisher = NewPublisher()

// Publish publishes ev with the agent-wide publisher.
func Publish(client mqtt.Client, configuration *models.Configuration, ev Event) bool {
	return defaultPublisher.Publish(client, configuration, ev)
}

// Ended records with the agent-wide publisher that motion from source was
// still going on until now.
func Ended(source Source) {
	defaultPublisher.Ended(source)
}

// Ended records that the current event of source lasted until now, without
// publishing anything. Sources that report only state transitions (ONVIF)
// call it when motion stops, so the quiet gap counts from the end of the
// motion instead of from its start. It does nothing when no event is open.
func (p *Publisher) Ended(source Source) {
	t := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if state := p.events[source]; state != nil && t.After(state.last) {
		state.last = t
	}
}

// group returns the event a motion observation at t belongs to, starting a
// new one when the source was quiet for at least EventGap.
func (p *Publisher) group(deviceKey string, source Source, t time.Time) (id string, start time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := p.events[source]
	if state == nil || t.Sub(state.last) >= EventGap {
		state = &eventState{
			id:    deviceKey + "-" + string(source) + "-" + strconv.FormatInt(t.Unix(), 10),
			start: t,
		}
		p.events[source] = state
	}
	state.last = t
	return state.id, state.start
}

// Publish sends a motion event on the MQTT motion endpoint and reports
// whether it was handed to the client. Nothing is sent in offline mode or
// without an MQTT client. With a hub key the event goes to
// kerberos/hub/<hubKey> as action "motion"; without one the plain string
// "motion" goes to kerberos/agent/<deviceKey>.
func (p *Publisher) Publish(client mqtt.Client, configuration *models.Configuration, ev Event) bool {
	config := configuration.Config
	if config.Offline == "true" || client == nil {
		return false
	}

	t := ev.Time
	if t.IsZero() {
		t = p.now()
	}
	eventID, eventStart := p.group(config.Key, ev.Source, t)

	if config.HubKey == "" {
		client.Publish("kerberos/agent/"+config.Key, 2, false, "motion")
		return true
	}

	value := map[string]interface{}{}
	for k, v := range ev.Overlay {
		value[k] = v
	}
	value["timestamp"] = t.Unix()
	value["source"] = string(ev.Source)
	value["recordingMode"] = RecordingMode(config)
	value["eventId"] = eventID
	value["eventStart"] = eventStart.Unix()
	value["changes"] = ev.Changes

	message := models.Message{
		Payload: models.Payload{
			Action:   "motion",
			DeviceId: config.Key,
			Value:    value,
		},
	}
	payload, err := models.PackageMQTTMessage(configuration, message)
	if err != nil {
		log.Info("motion.Publish(): failed to package MQTT message: " + err.Error())
		return false
	}
	client.Publish("kerberos/hub/"+config.HubKey, 2, false, payload)
	return true
}
