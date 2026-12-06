package onvif

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/kerberos-io/agent/machinery/src/conditions"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/motion"
	"github.com/kerberos-io/onvif/event/stream"
	log "github.com/sirupsen/logrus"
)

// The library handles in-stream reconnect; these guards cover the
// initial-connect path the library cannot see.
const (
	initialBackoff = time.Second
	maxBackoff     = 5 * time.Minute
)

// HandleONVIFEventStream opens an event/stream against the configured
// ONVIF camera, publishes its Motion events on the MQTT motion endpoint and,
// in motion recording mode, routes them into communication.HandleMotion.
//
// Behind the Capture.ONVIFMotion flag; the goroutine returns
// immediately when not enabled. The flag is read once at start, so
// toggling at runtime requires an agent restart. On transient
// construction failure (camera not yet ready at boot, brief network
// blip, credential reload) the goroutine retries with exponential
// backoff. Exits when ctx is cancelled.
func HandleONVIFEventStream(ctx context.Context, configuration *models.Configuration, communication *models.Communication, mqttClient mqtt.Client) {
	log.Debug("onvif.HandleONVIFEventStream(): started")
	defer log.Debug("onvif.HandleONVIFEventStream(): finished")

	if !isONVIFMotionEnabled(configuration.Config.Capture.ONVIFMotion) {
		return
	}
	if configuration.Config.Capture.IPCamera.ONVIFXAddr == "" {
		log.Warn("onvif.HandleONVIFEventStream(): ONVIFMotion enabled but ONVIFXAddr is empty; nothing to do")
		return
	}

	backoff := initialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		recoverable := runStreamOnce(ctx, configuration, communication, mqttClient)
		if !recoverable {
			return
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// runStreamOnce returns true when the caller should retry construction
// (transient failure), false on clean ctx-driven shutdown.
func runStreamOnce(ctx context.Context, configuration *models.Configuration, communication *models.Communication, mqttClient mqtt.Client) (retry bool) {
	camera := configuration.Config.Capture.IPCamera

	device, _, err := ConnectToOnvifDevice(&camera)
	if err != nil {
		log.Error("onvif.HandleONVIFEventStream(): connect: " + err.Error())
		return true
	}

	deviceID := resolveDeviceID(configuration.Name, camera.ONVIFXAddr)
	s, err := stream.NewStream(ctx, device, stream.Options{DeviceID: deviceID})
	if err != nil {
		log.Error("onvif.HandleONVIFEventStream(): open stream: " + err.Error())
		return true
	}
	defer func() {
		if err := s.Close(); err != nil {
			log.Debug("onvif.HandleONVIFEventStream(): close: " + err.Error())
		}
	}()

	log.WithFields(log.Fields{
		"component": "onvif",
		"event":     "event_stream_started",
	}).Info("Consuming ONVIF events")

	// recovering = the first successful event after an error streak
	// logs a recovery line so on-call operators see the clear-of-
	// condition for the ERROR they were paged on.
	var recovering bool
	for {
		select {
		case <-ctx.Done():
			return false
		case ev, ok := <-s.Events():
			if !ok {
				return false
			}
			if recovering {
				log.WithFields(log.Fields{
					"component": "onvif",
					"event":     "event_stream_recovered",
				}).Info("ONVIF event stream recovered")
				recovering = false
			}
			dispatchEvent(ctx, ev, configuration, communication, mqttClient)
		case e, ok := <-s.Errors():
			if !ok {
				return false
			}
			recovering = true
			logStreamError(e)
		}
	}
}

// dispatchEvent publishes motion-active events on the MQTT motion endpoint
// and, in motion recording mode with recording enabled, routes them to
// HandleMotion. In continuous mode nothing reads HandleMotion, so the event
// is only published.
//
// The ctx pre-check + ctx-in-select guards a shutdown race: the agent
// closes HandleMotion shortly after cancelling ctx, and a stale event
// reaching the send would otherwise panic on a closed channel.
func dispatchEvent(ctx context.Context, ev stream.Event, configuration *models.Configuration, communication *models.Communication, mqttClient mqtt.Client) {
	topic := sanitiseTopic(ev.Topic)
	if ev.Kind != stream.KindMotion {
		log.Debug("onvif.dispatchEvent(): non-motion event " + ev.Kind.String() + " topic=" + topic)
		return
	}
	if !isTransition(ev.Operation) {
		if ev.State == stream.StateActive {
			log.Debug("onvif.dispatchEvent(): " + ev.Operation.String() + " is not a transition, not a trigger: topic=" + topic)
		}
		return
	}
	if ev.State != stream.StateActive {
		// Motion stopped: the camera only reports transitions, so remember
		// when, for the motion event grouping.
		if ev.State == stream.StateInactive {
			motion.Ended(motion.SourceONVIF)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}

	// The time window and condition URI gate publishing, as for pixel motion.
	// The recording trigger below keeps its existing behaviour.
	loc, _ := time.LoadLocation(configuration.Config.Timezone)
	if valid, err := conditions.Validate(loc, configuration); valid {
		motion.Publish(mqttClient, configuration, motion.Event{Source: motion.SourceONVIF})
	} else if err != nil {
		log.Debug("onvif.dispatchEvent(): not publishing motion: " + err.Error())
	}

	if motion.IsContinuous(configuration.Config) || configuration.Config.Capture.Recording == "false" {
		return
	}

	dataToPass := models.MotionDataPartial{
		Timestamp:       time.Now().Unix(),
		NumberOfChanges: 0, // ONVIF does not quantify motion area.
	}
	if ctx.Err() != nil {
		return
	}
	if communication.TrySendMotion(dataToPass) {
		// Logged on the send, not before it: this line records that a
		// recording started, so a dropped event must not leave one.
		log.Debug("onvif.dispatchEvent(): recording trigger " + ev.Kind.String() + " topic=" + topic)
	} else {
		log.Debug("onvif.dispatchEvent(): HandleMotion full, dropping ONVIF motion event")
	}
}

// isTransition reports whether an operation represents a state change.
// A camera replays every property's current state as Initialized on
// each new subscription and announces removals as Deleted; neither is
// motion starting. Absent (Unknown) counts — PropertyOperation is
// optional per WS-Notification and many non-property events omit it.
func isTransition(op stream.PropertyOperation) bool {
	return op == stream.PropertyChanged || op == stream.PropertyUnknown
}

// maxLoggedTopic bounds a topic in the log; the wire imposes no limit,
// and the reject path logs every event received.
const maxLoggedTopic = 256

// sanitiseTopic makes a camera-controlled topic safe to concatenate
// into a log line. logrus's coloured text formatter writes the message
// unquoted, so a raw newline would let a camera forge entries in the
// log being used to diagnose it.
func sanitiseTopic(topic string) string {
	if len(topic) > maxLoggedTopic {
		topic = topic[:maxLoggedTopic] + "…(truncated)"
	}
	quoted := strconv.Quote(topic)
	return quoted[1 : len(quoted)-1]
}

// logStreamError logs at a level matching severity: recreate is loud
// because it usually means the camera is offline; pull and renew are
// debug because the library recovers from them automatically.
func logStreamError(e error) {
	var recreate stream.ErrRecreateFailed
	var pull stream.ErrPullFailed
	var renew stream.ErrRenewFailed
	switch {
	case errors.As(e, &recreate):
		log.Error("onvif.HandleONVIFEventStream(): subscription recreate failed (camera may be offline): " + recreate.Err.Error())
	case errors.As(e, &renew):
		log.Debug("onvif.HandleONVIFEventStream(): renew failed (will recover via pull/recreate): " + renew.Err.Error())
	case errors.As(e, &pull):
		log.Debug("onvif.HandleONVIFEventStream(): pull failed (will retry): " + pull.Err.Error())
	default:
		log.Info("onvif.HandleONVIFEventStream(): stream error: " + e.Error())
	}
}

func isONVIFMotionEnabled(v string) bool {
	return strings.EqualFold(strings.TrimSpace(v), "true")
}

// resolveDeviceID falls back from operator-supplied name to ONVIF
// endpoint to a constant placeholder so log lines always have
// something to grep.
func resolveDeviceID(configName, xaddr string) string {
	if n := strings.TrimSpace(configName); n != "" {
		return n
	}
	if x := strings.TrimSpace(xaddr); x != "" {
		return x
	}
	return "unknown"
}

// sleepCtx returns false if ctx was cancelled, true if d elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
