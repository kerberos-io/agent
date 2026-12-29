//go:build !ffmpeg

package webrtc

import (
	"os/exec"
	"testing"
	"time"
)

// The audio must not lag behind the video: ffmpeg has to answer the first
// packets, not collect a second of audio first.
func TestAACTranscoderAnswersTheFirstPackets(t *testing.T) {
	if !AACTranscodingAvailable() {
		t.Skip("ffmpeg is not installed")
	}
	adts, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=0.5",
		"-c:a", "aac", "-f", "adts", "pipe:1").Output()
	if err != nil || len(adts) == 0 {
		t.Skipf("ffmpeg cannot make AAC here: %v", err)
	}
	transcoder, err := NewAACTranscoder()
	if err != nil {
		t.Fatal(err)
	}
	defer transcoder.Close()

	// Half a second of audio, less than ffmpeg would collect by default. The
	// input stays open, as it does for a camera.
	pcmu, err := transcoder.Transcode(adts)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); len(pcmu) < 3000 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		pcmu = append(pcmu, transcoder.readAvailable()...)
	}
	if len(pcmu) < 3000 { // of the 4000 that half a second has at 8 kHz
		t.Errorf("got %d bytes of audio", len(pcmu))
	}
}
