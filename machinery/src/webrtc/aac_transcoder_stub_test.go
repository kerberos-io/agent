//go:build !ffmpeg

package webrtc

import (
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/kerberos-io/agent/machinery/src/packets"
	pionWebRTC "github.com/pion/webrtc/v4"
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

type inputOnly struct{}

func (inputOnly) Write(p []byte) (int, error) { return len(p), nil }
func (inputOnly) Close() error                { return nil }

// Audio that the transcoder returns late or in one piece keeps its own length,
// whatever the time between the packets it came with.
func TestDelayedAACAudioKeepsItsDuration(t *testing.T) {
	broadcaster := NewTrackBroadcaster(pionWebRTC.MimeTypePCMU, "audio", trackStreamID)
	peer := &peerTrack{samples: make(chan peerSample, 10), connected: true}
	broadcaster.peers["viewer"] = peer
	transcoder := &AACTranscoder{stdin: inputOnly{}}
	state := &streamState{}
	for i, size := range []int{160, 0, 320, 160, 160} { // 20 ms is 160 bytes
		transcoder.outBuf.Write(make([]byte, size))
		processAudioPacket(packets.Packet{
			Codec: "AAC", IsAudio: true, Data: []byte{1}, TimeLegacy: time.Duration(i+1) * 20 * time.Millisecond,
		}, state, broadcaster, transcoder)
	}
	close(peer.samples)
	var durations []time.Duration
	for sample := range peer.samples {
		durations = append(durations, sample.Duration)
	}
	want := []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 20 * time.Millisecond}
	if !slices.Equal(durations, want) {
		t.Errorf("durations %v, want %v", durations, want)
	}
}
