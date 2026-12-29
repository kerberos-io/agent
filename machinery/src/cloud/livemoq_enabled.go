//go:build moq

package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kerberos-io/agent/machinery/src/cloud/livemoq"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/packets"
	log "github.com/sirupsen/logrus"
	"moq.dev/moq"
)

const (
	defaultMoQRelayURL      = "https://relay.uug.ai/anon"
	minMoQRetryDelay        = time.Second
	maxMoQRetryDelay        = 30 * time.Second
	defaultMoQLivePacketAge = 1500 * time.Millisecond
	minMoQLivePacketAge     = 250 * time.Millisecond
	maxMoQLivePacketAge     = 30 * time.Second
	defaultMoQWriteTimeout  = 5 * time.Second
	minMoQWriteTimeout      = time.Second
	maxMoQWriteTimeout      = time.Minute
	moQWriteWatchInterval   = 250 * time.Millisecond
	slowMoQWriteThreshold   = 100 * time.Millisecond
	moQWriteWarningInterval = 10 * time.Second
	duplicateKeyframeWindow = 500 * time.Millisecond
)

// MoQAvailable tells whether this build can publish live view over MoQ.
const MoQAvailable = true

type liveMoQConfig struct {
	relayURL      string
	broadcast     string
	quality       string
	sourceLabel   string
	queue         *packets.Queue
	communication *models.Communication
	maxPacketAge  time.Duration
	writeTimeout  time.Duration
}

func (c liveMoQConfig) logEntry(event string) *log.Entry {
	return log.WithFields(log.Fields{
		"component": "moq",
		"event":     event,
		"quality":   c.quality,
		"stream":    c.sourceLabel,
	})
}

func moQRelayHost(relayURL string) string {
	parsed, err := url.Parse(relayURL)
	if err != nil {
		return ""
	}
	return parsed.Host
}

func (c liveMoQConfig) packetAgeLimit() time.Duration {
	if c.maxPacketAge > 0 {
		return c.maxPacketAge
	}
	return defaultMoQLivePacketAge
}

func (c liveMoQConfig) writeTimeoutLimit() time.Duration {
	if c.writeTimeout > 0 {
		return c.writeTimeout
	}
	return defaultMoQWriteTimeout
}

func boundedMoQDuration(name string, fallback, minimum, maximum time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}

	value, err := time.ParseDuration(raw)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{
			"component":        "moq",
			"configured_value": raw,
			"effective_value":  fallback.String(),
			"event":            "duration_invalid",
			"variable":         name,
		}).Warn("Invalid MoQ duration; using default")
		return fallback
	}
	if value < minimum {
		log.WithFields(log.Fields{
			"component":        "moq",
			"configured_value": value.String(),
			"effective_value":  minimum.String(),
			"event":            "duration_clamped",
			"minimum":          minimum.String(),
			"variable":         name,
		}).Warn("MoQ duration is below the supported minimum")
		return minimum
	}
	if value > maximum {
		log.WithFields(log.Fields{
			"component":        "moq",
			"configured_value": value.String(),
			"effective_value":  maximum.String(),
			"event":            "duration_clamped",
			"maximum":          maximum.String(),
			"variable":         name,
		}).Warn("MoQ duration exceeds the supported maximum")
		return maximum
	}
	return value
}

// liveMoQSettings reads what to publish, and where, from the Agent
// configuration. The AGENT_LIVE_MOQ_* variables are applied to it when the
// configuration is loaded. No qualities means that MoQ is off.
func liveMoQSettings(config models.Config) (relayURL string, qualities []string) {
	relayURL = strings.TrimSpace(config.MoQURL)
	if relayURL == "" {
		relayURL = defaultMoQRelayURL
	}
	if config.MoQEnabled != "true" {
		return relayURL, nil
	}

	// Both tiers are published by default. A quality pins the Agent to a single
	// tier for deployments that must never publish the other one (viewers asking
	// for the pinned-away tier then find no broadcast).
	switch strings.ToLower(strings.TrimSpace(config.MoQQuality)) {
	case models.StreamQualityHigh:
		return relayURL, []string{models.StreamQualityHigh}
	case models.StreamQualityLow:
		return relayURL, []string{models.StreamQualityLow}
	}
	return relayURL, []string{models.StreamQualityHigh, models.StreamQualityLow}
}

// StartLiveStreamMoQ starts the publisher only in the dedicated MoQ build and
// only when enabled in the Agent configuration. Saving the configuration
// restarts it.
//
// Unlike WebRTC and HLS — where a viewer negotiates a session with the Agent and
// can therefore ask for another quality on the fly — MoQ viewers subscribe to a
// relay and never talk to the Agent. The quality selector is honoured by
// publishing each tier as its OWN broadcast (see livemoq.BroadcastPath): the
// high tier from the camera's highest-resolution stream and the low tier from
// its sub stream, so switching quality in the frontend is a resubscribe to the
// other path. Each tier uploads every frame while watched and keyframes only
// while idle, keeping the relay cache current without continuously sending the
// full unused stream.
func StartLiveStreamMoQ(
	ctx context.Context,
	configuration *models.Configuration,
	communication *models.Communication,
	subStreamEnabled bool,
	mainQueue *packets.Queue,
	subQueue *packets.Queue,
) {
	config := configuration.Config
	relayURL, qualities := liveMoQSettings(config)
	if len(qualities) == 0 {
		return
	}
	if config.Offline == "true" || config.Capture.Liveview == "false" {
		log.WithFields(log.Fields{
			"component": "moq",
			"event":     "publisher_disabled",
			"liveview":  config.Capture.Liveview,
			"offline":   config.Offline,
		}).Debug("MoQ publisher disabled by Agent configuration")
		return
	}
	if config.Key == "" {
		log.WithFields(log.Fields{
			"component": "moq",
			"event":     "publisher_configuration_invalid",
			"variable":  "AGENT_KEY",
		}).Warn("MoQ publisher requires an Agent key")
		return
	}

	broadcastPrefix := os.Getenv("AGENT_LIVE_MOQ_BROADCAST_PREFIX")
	maxPacketAge := boundedMoQDuration("AGENT_LIVE_MOQ_MAX_PACKET_AGE", defaultMoQLivePacketAge, minMoQLivePacketAge, maxMoQLivePacketAge)
	writeTimeout := boundedMoQDuration("AGENT_LIVE_MOQ_WRITE_TIMEOUT", defaultMoQWriteTimeout, minMoQWriteTimeout, maxMoQWriteTimeout)

	var publishers sync.WaitGroup
	for _, quality := range qualities {
		queue := mainQueue
		sourceLabel := "main"
		if models.SelectSubStreamForQuality(config, quality, subStreamEnabled) && subQueue != nil {
			queue = subQueue
			sourceLabel = "sub"
		}
		if queue == nil {
			log.WithFields(log.Fields{
				"component": "moq",
				"event":     "packet_queue_unavailable",
				"quality":   quality,
			}).Warn("MoQ packet queue is unavailable")
			continue
		}
		publisherConfig := liveMoQConfig{
			relayURL:      relayURL,
			broadcast:     livemoq.BroadcastPath(broadcastPrefix, config.Key, quality),
			quality:       quality,
			sourceLabel:   sourceLabel,
			queue:         queue,
			communication: communication,
			maxPacketAge:  maxPacketAge,
			writeTimeout:  writeTimeout,
		}
		publishers.Add(1)
		go func() {
			defer publishers.Done()
			runLiveStreamMoQ(ctx, publisherConfig)
		}()
	}
	publishers.Wait()
}

func runLiveStreamMoQ(ctx context.Context, config liveMoQConfig) {
	config.logEntry("publisher_started").Info("MoQ publisher started")
	config.logEntry("publisher_configuration").WithFields(log.Fields{
		"max_packet_age_ms": config.packetAgeLimit().Milliseconds(),
		"relay_host":        moQRelayHost(config.relayURL),
		"write_timeout_ms":  config.writeTimeoutLimit().Milliseconds(),
	}).Debug("MoQ publisher configuration")

	retryDelay := minMoQRetryDelay
	for ctx.Err() == nil {
		connectedAt := time.Now()
		err := publishLiveStreamMoQ(ctx, config)
		if ctx.Err() != nil {
			return
		}
		if config.communication != nil {
			config.communication.RecordMoQReconnect(config.quality)
		}
		config.logEntry("publisher_reconnecting").WithError(err).WithFields(log.Fields{
			"connected_duration_ms": time.Since(connectedAt).Milliseconds(),
			"retry_delay_ms":        retryDelay.Milliseconds(),
		}).Warn("MoQ publisher stopped; reconnecting")
		if time.Since(connectedAt) >= time.Minute {
			retryDelay = minMoQRetryDelay
		}

		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if retryDelay < maxMoQRetryDelay {
			retryDelay *= 2
			if retryDelay > maxMoQRetryDelay {
				retryDelay = maxMoQRetryDelay
			}
		}
	}
}

func publishLiveStreamMoQ(ctx context.Context, config liveMoQConfig) error {
	client, err := moq.Dial(ctx, config.relayURL)
	if err != nil {
		return fmt.Errorf("connect to relay: %w", err)
	}
	defer client.Close()
	config.logEntry("relay_connected").WithField("relay_host", moQRelayHost(config.relayURL)).
		Info("MoQ relay connected")

	publisherCtx, cancelPublisher := context.WithCancel(ctx)
	defer cancelPublisher()
	sessionClosed := make(chan error, 1)
	sessionWatchDone := make(chan struct{})
	go func() {
		defer close(sessionWatchDone)
		sessionClosed <- client.Session().Closed(publisherCtx)
		cancelPublisher()
	}()

	broadcast, err := client.CreateBroadcast(config.broadcast)
	if err != nil {
		return fmt.Errorf("create broadcast: %w", err)
	}
	var finishBroadcastOnce sync.Once
	var finishBroadcastErr error
	finishBroadcast := func() error {
		finishBroadcastOnce.Do(func() {
			finishBroadcastErr = broadcast.Finish()
		})
		return finishBroadcastErr
	}
	defer finishBroadcast()

	stream, err := broadcast.PublishVideo(moq.VideoFormatAvc3, nil)
	if err != nil {
		return fmt.Errorf("create H.264 media stream: %w", err)
	}
	var finishStreamOnce sync.Once
	var finishStreamErr error
	finishStream := func() error {
		finishStreamOnce.Do(func() {
			finishStreamErr = stream.Finish()
		})
		return finishStreamErr
	}
	defer finishStream()

	// Advertise the broadcast's route so consumers and peers can discover it.
	// moq.dev/moq v0.7 makes CreateBroadcast produce an *unannounced* broadcast:
	// frames written to it flow, but the broadcast stays "invisible and
	// unroutable for local consumers and peers alike" until Announce is called
	// (see BroadcastProducer.Announce). The pre-v0.7 library (moq-go v0.5)
	// announced implicitly on publish, so this call was lost in the v0.7
	// migration and every subscriber got an unroutable broadcast. The zero
	// Route advertises this broadcast's exact path, which is what consumers
	// request.
	if err := broadcast.Announce(moq.Route{}); err != nil {
		return fmt.Errorf("announce broadcast: %w", err)
	}

	// Publish the complete stream while watched and only keyframes while idle.
	// `publishing` starts true so the track becomes discoverable on the relay
	// before the first subscriber; after that, the subscriber watcher selects the
	// full-rate or keyframe-refresh mode.
	publishing := &atomic.Bool{}
	publishing.Store(true)
	subscriberWatchDone := make(chan struct{})
	go func() {
		defer close(subscriberWatchDone)
		watchLiveStreamMoQSubscribers(publisherCtx, stream, publishing, config)
	}()
	writeWatchdog := &livemoq.WriteWatchdog{}
	writeWatchDone := make(chan struct{})
	closePublisher := func() error {
		return closeLiveMoQPublisher(finishStream, finishBroadcast, client.Close)
	}
	go func() {
		defer close(writeWatchDone)
		watchLiveStreamMoQWrites(publisherCtx, closePublisher, writeWatchdog, config)
	}()
	defer func() {
		cancelPublisher()
		<-writeWatchDone
		<-subscriberWatchDone
		<-sessionWatchDone
	}()

	cursor := config.queue.Latest()
	gate := livemoq.FrameGate{}
	audienceGate := livemoq.AudienceGate{}
	deduplicator := livemoq.KeyframeDeduplicator{}
	var lastSlowWriteWarning time.Time
	var lastDuplicateKeyframeWarning time.Time
	var lastMalformedNALUWarning time.Time
	var lastFrameWriteDropWarning time.Time
	var lastNormalizeErrorWarning time.Time
	for {
		select {
		case err := <-sessionClosed:
			return fmt.Errorf("relay session closed: %w", err)
		default:
		}

		packet, err := cursor.ReadPacketContext(publisherCtx)
		if err != nil {
			select {
			case sessionErr := <-sessionClosed:
				return fmt.Errorf("relay session closed: %w", sessionErr)
			default:
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read packet: %w", err)
		}
		if !packet.IsVideo || len(packet.Data) == 0 || !strings.EqualFold(packet.Codec, "H264") {
			continue
		}
		allowedForAudience, enteredIdle := audienceGate.Allow(publishing.Load(), packet.IsKeyFrame)
		if enteredIdle {
			gate.Reset()
			deduplicator.Reset()
		}
		if !allowedForAudience {
			continue
		}
		allowed, event := gate.Allow(packet.IsKeyFrame, packet.CurrentTime, time.Now(), config.packetAgeLimit())
		switch event {
		case livemoq.FrameGateEventStarted:
			config.logEntry("broadcast_live").WithFields(log.Fields{
				"codec":        packet.Codec,
				"timestamp_ms": packet.Time,
			}).Info("MoQ broadcast is live")
		case livemoq.FrameGateEventLagging:
			config.logEntry("stream_lagging").WithFields(log.Fields{
				"max_packet_age_ms": config.packetAgeLimit().Milliseconds(),
				"timestamp_ms":      packet.Time,
			}).Warn("MoQ stream is lagging; dropping packets until a recent keyframe")
		case livemoq.FrameGateEventRecovered:
			config.logEntry("stream_recovered").WithField("timestamp_ms", packet.Time).
				Info("MoQ stream recovered at a recent keyframe")
		}
		if !allowed {
			continue
		}
		payload, normalizationStats, err := livemoq.NormalizeH264AccessUnitWithStats(packet.Data)
		if err != nil {
			// A frame whose Annex B bitstream cannot be parsed (e.g. garbage at a
			// looped source's splice) must not tear down the publisher any more than
			// a frame the relay rejects below. Drop it and resync at the next
			// keyframe; the context cancel at the top of the loop handles shutdown.
			gate.Reset()
			deduplicator.Reset()
			if time.Since(lastNormalizeErrorWarning) >= moQWriteWarningInterval {
				config.logEntry("access_unit_parse_failed").WithError(err).WithFields(log.Fields{
					"keyframe":     packet.IsKeyFrame,
					"timestamp_ms": packet.Time,
				}).Warn("Could not parse an H.264 access unit; dropping it and resyncing at the next keyframe")

				lastNormalizeErrorWarning = time.Now()
			}
			continue
		}
		if normalizationStats.MalformedNALUs > 0 && time.Since(lastMalformedNALUWarning) >= moQWriteWarningInterval {
			config.logEntry("malformed_nalu_dropped").WithFields(log.Fields{
				"malformed_nalu_count": normalizationStats.MalformedNALUs,
				"timestamp_ms":         packet.Time,
			}).Warn("Dropped malformed NAL units (forbidden zero bit set) from MoQ access unit")

			lastMalformedNALUWarning = time.Now()
		}
		// If normalization dropped the whole access unit (e.g. a wholly malformed
		// splice frame from a looped source), there is nothing to publish. Skip it
		// and resync at the next keyframe rather than writing an empty frame.
		if len(payload) == 0 {
			gate.Reset()
			deduplicator.Reset()
			continue
		}
		if normalizationStats.DuplicateIDRNALUs > 0 && time.Since(lastDuplicateKeyframeWarning) >= moQWriteWarningInterval {
			config.logEntry("duplicate_idr_removed").WithFields(log.Fields{
				"duplicate_idr_count": normalizationStats.DuplicateIDRNALUs,
				"timestamp_ms":        packet.Time,
			}).Warn("Removed duplicate IDR NAL units from MoQ keyframe")

			lastDuplicateKeyframeWarning = time.Now()
		}
		if packet.IsKeyFrame && deduplicator.IsDuplicate(packet.Time, packet.CurrentTime, payload, time.Now(), duplicateKeyframeWindow) {
			if time.Since(lastDuplicateKeyframeWarning) >= moQWriteWarningInterval {
				config.logEntry("duplicate_keyframe_dropped").WithField("timestamp_ms", packet.Time).
					Warn("Dropped duplicate MoQ keyframe")

				lastDuplicateKeyframeWarning = time.Now()
			}
			continue
		}
		frame := moq.Frame{
			Payload:     payload,
			TimestampUs: livemoq.TimestampUs(packet.Time),
		}
		writeStartedAt := time.Now()
		writeWatchdog.Begin(writeStartedAt)
		err = stream.WriteFrame(frame)
		writeWatchdog.End()
		if err != nil {
			// A frame the codec rejects (e.g. a malformed access unit at a looped
			// source's splice that slipped past normalization) must not tear down
			// the whole publisher. If the relay session is still open, drop this
			// frame and resync at the next keyframe; only a closed session or a
			// cancelled context is a genuine reconnect condition.
			select {
			case sessionErr := <-sessionClosed:
				return fmt.Errorf("relay session closed: %w", sessionErr)
			default:
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			gate.Reset()
			deduplicator.Reset()
			if time.Since(lastFrameWriteDropWarning) >= moQWriteWarningInterval {
				config.logEntry("frame_write_dropped").WithError(err).WithFields(log.Fields{
					"keyframe":     packet.IsKeyFrame,
					"timestamp_ms": packet.Time,
				}).Warn("Relay rejected a frame; dropping it and resyncing at the next keyframe")

				lastFrameWriteDropWarning = time.Now()
			}
			continue
		}
		writeDuration := time.Since(writeStartedAt)
		if config.communication != nil {
			config.communication.RecordMoQWrite(config.quality, writeDuration, time.Now())
		}
		if writeDuration >= slowMoQWriteThreshold && time.Since(lastSlowWriteWarning) >= moQWriteWarningInterval {
			packetAge := time.Duration(0)
			if packet.CurrentTime > 0 {
				packetAge = time.Since(time.UnixMilli(packet.CurrentTime))
				if packetAge < 0 {
					packetAge = 0
				}
			}
			config.logEntry("slow_frame_write").WithFields(log.Fields{
				"duration_ms":   writeDuration.Milliseconds(),
				"keyframe":      packet.IsKeyFrame,
				"packet_age_ms": packetAge.Milliseconds(),
			}).Warn("MoQ frame write was slow")

			lastSlowWriteWarning = time.Now()
		}
	}
}

func closeLiveMoQPublisher(finishStream, finishBroadcast, closeClient func() error) error {
	streamErr := finishStream()
	broadcastErr := finishBroadcast()
	clientErr := closeClient()
	return errors.Join(streamErr, broadcastErr, clientErr)
}

func watchLiveStreamMoQWrites(ctx context.Context, closePublisher func() error, watchdog *livemoq.WriteWatchdog, config liveMoQConfig) {
	ticker := time.NewTicker(moQWriteWatchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if err := closePublisher(); err != nil {
				config.logEntry("publisher_close_failed").WithError(err).
					Debug("MoQ publisher reported an error while closing")
			}
			return
		case now := <-ticker.C:
			writeDuration, active := watchdog.Elapsed(now)
			if !active || writeDuration < config.writeTimeoutLimit() {
				continue
			}
			config.logEntry("frame_write_timeout").WithFields(log.Fields{
				"duration_ms": writeDuration.Milliseconds(),
				"timeout_ms":  config.writeTimeoutLimit().Milliseconds(),
			}).Warn("MoQ frame write timed out; reconnecting relay client")

			if config.communication != nil {
				config.communication.RecordMoQWriteTimeout()
			}
			if err := closePublisher(); err != nil {
				config.logEntry("publisher_close_failed").WithError(err).
					Warn("MoQ publisher reported an error while closing after a write timeout")
			}
			return
		}
	}
}

// watchLiveStreamMoQSubscribers flips the publisher between uploading and idling
// as viewers subscribe to and leave this tier's broadcast. Used and Unused both
// block, so they are followed from their own goroutine.
//
// It deliberately never turns publishing off before the first subscriber has
// been observed: the relay catalog is only complete once media has flowed, so
// going idle up front could keep the tier undiscoverable. On any error it fails
// open (keeps publishing) — a stalled watcher must never take the live view down.
func watchLiveStreamMoQSubscribers(ctx context.Context, stream *moq.MediaProducer, publishing *atomic.Bool, config liveMoQConfig) {
	for ctx.Err() == nil {
		if err := stream.Used(ctx); err != nil {
			publishing.Store(true)
			return
		}
		if publishing.CompareAndSwap(false, true) {
			config.logEntry("subscriber_joined").Info("MoQ subscriber joined; resuming broadcast")
		}

		if err := stream.Unused(ctx); err != nil {
			publishing.Store(true)
			return
		}
		publishing.Store(false)
		config.logEntry("subscribers_idle").Info("MoQ broadcast idle; refreshing keyframes only")
	}
}
