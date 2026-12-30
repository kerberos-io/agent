package capture

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/packets"
	"github.com/kerberos-io/agent/machinery/src/recordingstate"
	"github.com/tevino/abool"
)

type streamsOnly struct{ RTSPClient }

func (streamsOnly) GetVideoStreams() ([]packets.Stream, error) {
	return []packets.Stream{{Name: "H264", IsVideo: true}}, nil
}
func (streamsOnly) GetAudioStreams() ([]packets.Stream, error) { return nil, nil }

const (
	pauseDevice = "loading-yard"
	pauseKey    = "demo-private-key"
)

// recorder runs HandleRecordStream on a camera that sends a keyframe every
// 200 ms. Every frame carries the time it was sent, so a test can read from a
// recording which moments it holds.
type recorder struct {
	t      *testing.T
	dir    string
	state  *recordingstate.State
	motion chan models.MotionDataPartial
	issued int64
	stop   func() // as when the Agent stops: the queue closes
}

func startRecorder(t *testing.T, continuous string) *recorder {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"config", "recordings", "cloud"} {
		if err := os.MkdirAll(filepath.Join(dir, "data", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	configuration := &models.Configuration{}
	configuration.Config.Key = pauseDevice
	configuration.Config.Timezone = "UTC"
	configuration.Config.Signing = &models.Signing{}
	configuration.Config.Capture.Continuous = continuous
	configuration.Config.Capture.PreRecording = 1
	configuration.Config.Capture.PostRecording = 1
	configuration.Config.Capture.MaxLengthRecording = 60
	camera := &configuration.Config.Capture.IPCamera
	camera.Width, camera.Height = 640, 480
	camera.SPSNALUs = [][]byte{{0x67, 0x42, 0xc0, 0x1e, 0xd9, 0x00, 0xa0, 0x47, 0xfe, 0xc8}}
	camera.PPSNALUs = [][]byte{{0x68, 0xce, 0x38, 0x80}}

	r := &recorder{t: t, dir: dir, state: recordingstate.Load(dir), motion: make(chan models.MotionDataPartial, 10)}
	communication := &models.Communication{
		RecordingState:               r.state,
		IsRecordingManual:            abool.New(),
		RecordingManualHeartbeatSeen: abool.New(),
		RecordingManualHeartbeat:     new(atomic.Int64),
		RecordingManualStart:         new(atomic.Int64),
	}
	queue := packets.NewQueue()
	queue.SetMaxGopCount(6)
	if err := queue.WriteHeader([]packets.Stream{{Name: "H264", IsVideo: true}}); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	sent := make(chan struct{})
	started := make(chan struct{})
	go func() {
		defer close(sent)
		for i := 0; !stop.Load(); i++ {
			now := time.Now().UnixMilli()
			keyframe := i%5 == 0
			_ = queue.WritePacket(packets.Packet{IsVideo: true, IsKeyFrame: keyframe, Codec: "H264", Time: now, CurrentTime: now, Data: stampedFrame(keyframe, now)})
			if i == 0 {
				close(started)
			}
			time.Sleep(40 * time.Millisecond)
		}
	}()
	<-started
	done := make(chan struct{})
	go func() {
		defer close(done)
		HandleRecordStream(queue, dir, configuration, communication, streamsOnly{}, nil, r.motion)
	}()
	r.stop = sync.OnceFunc(func() {
		stop.Store(true)
		<-sent
		close(r.motion)
		_ = queue.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the recorder did not stop")
		}
	})
	t.Cleanup(r.stop)
	return r
}

const stamp = "SENT-AT-"

func stampedFrame(keyframe bool, at int64) []byte {
	nal := byte(0x41)
	if keyframe {
		nal = 0x65
	}
	// Digits as 'A'..'J': a NAL unit must not contain a start code.
	var digits [8]byte
	binary.BigEndian.PutUint64(digits[:], uint64(at))
	text := stamp
	for _, b := range digits {
		text += string([]byte{'A' + b>>4, 'A' + b&15})
	}
	return append([]byte{0, 0, 0, 1, nal, 0x88}, text...)
}

func (r *recorder) request(state string, until int64) {
	r.t.Helper()
	r.issued = max(r.issued+1, time.Now().UnixMilli())
	request := recordingstate.Request{DeviceID: pauseDevice, IssuedAt: r.issued, DesiredState: state, Until: until, RequestedBy: "u1"}
	request.MAC = recordingstate.Sign(request, pauseKey)
	if err := r.state.Apply(request, pauseDevice, pauseKey, nil); err != nil {
		r.t.Fatal(err)
	}
}

func (r *recorder) pause()  { r.request(recordingstate.NoRecording, time.Now().Add(time.Hour).Unix()) }
func (r *recorder) resume() { r.request(recordingstate.Active, 0) }

func (r *recorder) queued() int {
	entries, err := os.ReadDir(filepath.Join(r.dir, "data", "cloud"))
	if err != nil {
		r.t.Fatal(err)
	}
	return len(entries)
}

func (r *recorder) waitFor(what string, done func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if done() {
			return
		}
	}
	r.t.Fatalf("timed out waiting for %s", what)
}

// recorded returns when the frames in all recordings were sent.
func (r *recorder) recorded() []int64 {
	r.t.Helper()
	var times []int64
	err := filepath.Walk(filepath.Join(r.dir, "data", "recordings"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, part := range strings.Split(string(contents), stamp)[1:] {
			var at int64
			for _, c := range []byte(part[:16]) {
				at = at<<4 | int64(c-'A')
			}
			times = append(times, at)
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return times
}

// A recording closes at the keyframe after the pause started, so it may hold
// up to one group of pictures more. Room for a slow test machine on top.
const closingMargin = 600

func (r *recorder) assertNothingFrom(pausedAt, resumedAt int64) {
	r.t.Helper()
	before, after := 0, 0
	for _, at := range r.recorded() {
		switch {
		case at < pausedAt:
			before++
		case at >= resumedAt:
			after++
		case at > pausedAt+closingMargin:
			r.t.Fatalf("recorded a frame sent %d ms into the pause (%d ms long)", at-pausedAt, resumedAt-pausedAt)
		}
	}
	if before == 0 || after == 0 {
		r.t.Fatalf("frames recorded before the pause = %d, after = %d", before, after)
	}
}

func TestPauseStopsContinuousRecording(t *testing.T) {
	r := startRecorder(t, "true")
	time.Sleep(600 * time.Millisecond)
	pausedAt := time.Now().UnixMilli()
	r.pause()
	r.waitFor("the running recording to close", func() bool { return r.queued() == 1 })
	time.Sleep(1200 * time.Millisecond)
	if got := r.queued(); got != 1 {
		t.Fatalf("recordings during the pause = %d, want 1", got)
	}
	resumedAt := time.Now().UnixMilli()
	r.resume()
	time.Sleep(600 * time.Millisecond)
	r.pause()
	r.waitFor("recording to resume", func() bool { return r.queued() == 2 })
	r.assertNothingFrom(pausedAt, resumedAt)
}

// A pause shorter than the time between two keyframes still ends the recording.
func TestShortPauseEndsContinuousRecording(t *testing.T) {
	r := startRecorder(t, "true")
	time.Sleep(600 * time.Millisecond)
	r.pause()
	r.resume()
	r.waitFor("the running recording to close", func() bool { return r.queued() == 1 })
}

func TestPauseStopsMotionRecording(t *testing.T) {
	r := startRecorder(t, "false")
	trigger := func() { r.motion <- models.MotionDataPartial{Timestamp: time.Now().Unix(), NumberOfChanges: 1000} }
	time.Sleep(600 * time.Millisecond)
	trigger()
	time.Sleep(600 * time.Millisecond)
	pausedAt := time.Now().UnixMilli()
	r.pause()
	r.waitFor("the running recording to close", func() bool { return r.queued() == 1 })

	for i := 0; i < 3; i++ {
		trigger()
	}
	time.Sleep(1200 * time.Millisecond)
	if got := r.queued(); got != 1 || len(r.motion) != 0 {
		t.Fatalf("during the pause: recordings = %d, waiting triggers = %d", got, len(r.motion))
	}

	resumedAt := time.Now().UnixMilli()
	r.resume()
	time.Sleep(400 * time.Millisecond)
	// The packets before this trigger were captured during the pause.
	trigger()
	time.Sleep(600 * time.Millisecond)
	r.pause()
	r.waitFor("recording to resume", func() bool { return r.queued() == 2 })
	r.assertNothingFrom(pausedAt, resumedAt)
}

// Triggers wait in a channel while a recording closes. One from during the
// pause must not record after it, one from after the pause must.
func TestTriggersThatWaitedAroundAPause(t *testing.T) {
	r := startRecorder(t, "false")
	trigger := func() {
		r.motion <- models.MotionDataPartial{NumberOfChanges: 1000, QueuedAt: time.Now().UnixMilli()}
	}
	time.Sleep(600 * time.Millisecond)
	trigger()
	time.Sleep(600 * time.Millisecond)

	// Everything within one group of pictures: the recording is still open.
	r.pause()
	during := models.MotionDataPartial{NumberOfChanges: 1000, QueuedAt: time.Now().UnixMilli()}
	time.Sleep(5 * time.Millisecond)
	r.resume()
	r.motion <- during
	r.waitFor("the running recording to close", func() bool { return r.queued() == 1 })
	time.Sleep(2500 * time.Millisecond)
	if got := r.queued(); got != 1 {
		t.Fatalf("a trigger from during the pause made a recording: %d", got)
	}

	trigger()
	time.Sleep(600 * time.Millisecond)
	r.pause()
	r.resume()
	time.Sleep(5 * time.Millisecond)
	trigger()
	r.waitFor("the trigger after the pause to record", func() bool { return r.queued() == 3 })
}
