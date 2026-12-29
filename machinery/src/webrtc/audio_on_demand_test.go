package webrtc

import (
	"errors"
	"testing"
	"time"
)

func waitForTranscoder(t *testing.T, a *aacOnDemand, now time.Time) *AACTranscoder {
	t.Helper()
	for range 200 {
		if transcoder := a.get(1, now); transcoder != nil {
			return transcoder
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the transcoder did not start for a viewer")
	return nil
}

func TestAACTranscoderRunsOnlyForViewers(t *testing.T) {
	starts := make(chan struct{}, 10)
	a := &aacOnDemand{start: func() (*AACTranscoder, error) {
		starts <- struct{}{}
		return &AACTranscoder{}, nil
	}}
	now := time.Now()

	for range 5 {
		if a.get(0, now) != nil || a.starting != nil {
			t.Fatal("the transcoder started without viewers")
		}
	}
	first := waitForTranscoder(t, a, now)

	// A viewer who comes back soon gets the same one.
	a.get(0, now.Add(aacTranscoderIdle/2))
	if a.get(1, now.Add(aacTranscoderIdle/2)) != first {
		t.Error("a short absence stopped the transcoder")
	}
	now = now.Add(2 * aacTranscoderIdle)
	a.get(0, now)
	if a.current != nil {
		t.Error("the transcoder still runs without viewers")
	}
	waitForTranscoder(t, a, now)
	if len(starts) != 2 {
		t.Errorf("%d starts, want 2", len(starts))
	}
}

func TestAACTranscoderIsNotRetriedForEveryPacket(t *testing.T) {
	starts := make(chan struct{}, 100)
	a := &aacOnDemand{start: func() (*AACTranscoder, error) {
		starts <- struct{}{}
		return nil, errors.New("no ffmpeg")
	}}
	now := time.Now()
	for range 50 {
		if a.get(1, now) != nil {
			t.Fatal("got a transcoder that failed to start")
		}
		time.Sleep(time.Millisecond)
	}
	if len(starts) != 1 {
		t.Errorf("%d starts within the retry pause, want 1", len(starts))
	}
	a.get(1, now.Add(aacTranscoderRetry))
	a.close() // waits for the start that is under way
	if len(starts) != 2 {
		t.Errorf("%d starts after the retry pause, want 2", len(starts))
	}
}
