package webrtc

import (
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// aacTranscoderIdle is how long the transcoder keeps running without
	// viewers, so that reloading the page does not start another one.
	aacTranscoderIdle = 10 * time.Second
	// aacTranscoderRetry is the pause after a failed start.
	aacTranscoderRetry = 30 * time.Second
)

// aacOnDemand runs the AAC transcoder only while someone listens. By default it
// is an ffmpeg process, which costs memory and CPU for as long as it runs.
type aacOnDemand struct {
	start func() (*AACTranscoder, error)

	current    *AACTranscoder
	starting   chan *AACTranscoder // gives nil when the start failed
	retryAfter time.Time
	lastViewer time.Time
}

// get returns the transcoder for a stream with this number of viewers, or nil
// when nobody listens or it is not running yet. It never waits: the caller
// also forwards the video.
func (a *aacOnDemand) get(viewers int, now time.Time) *AACTranscoder {
	if a.starting != nil {
		select {
		case a.current = <-a.starting:
			a.starting = nil
			if a.current == nil {
				a.retryAfter = now.Add(aacTranscoderRetry)
			}
		default:
			return nil
		}
	}

	if viewers == 0 {
		if a.current != nil && now.Sub(a.lastViewer) >= aacTranscoderIdle {
			log.Info("webrtc.aacOnDemand: no viewers left, stopping the AAC transcoder")
			go a.current.Close()
			a.current = nil
		}
		return nil
	}

	a.lastViewer = now
	if a.current == nil && !now.Before(a.retryAfter) {
		started := make(chan *AACTranscoder, 1)
		a.starting = started
		go func() {
			transcoder, err := a.start()
			if err != nil {
				log.Error("webrtc.aacOnDemand: failed to create AAC transcoder: " + err.Error())
				transcoder = nil
			}
			started <- transcoder
		}()
	}
	return a.current
}

// close stops the transcoder, also one that is still starting.
func (a *aacOnDemand) close() {
	if a.starting != nil {
		a.current = <-a.starting
		a.starting = nil
	}
	a.current.Close()
	a.current = nil
}
