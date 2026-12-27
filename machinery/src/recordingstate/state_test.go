package recordingstate

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	device = "loading-yard"
	key    = "demo-private-key"
)

type clock struct{ at time.Time }

func (c *clock) now() time.Time          { return c.at }
func (c *clock) advance(d time.Duration) { c.at = c.at.Add(d) }

func newState(t *testing.T) (*State, *clock) {
	t.Helper()
	c := &clock{at: time.Date(2027, 1, 5, 16, 30, 0, 0, time.UTC)}
	return load(filepath.Join(t.TempDir(), "state.json"), c.now), c
}

func signed(r Request) Request {
	r.MAC = Sign(r, key)
	return r
}

func pause(at time.Time, d time.Duration) Request {
	return signed(Request{DeviceID: device, IssuedAt: at.UnixMilli(), DesiredState: NoRecording, Until: at.Add(d).Unix(), RequestedBy: "u1"})
}

func resume(at time.Time) Request {
	return signed(Request{DeviceID: device, IssuedAt: at.UnixMilli(), DesiredState: Active, RequestedBy: "u2"})
}

func apply(t *testing.T, s *State, r Request) {
	t.Helper()
	if err := s.Apply(r, device, key, nil); err != nil {
		t.Fatalf("Apply() = %v", err)
	}
}

// The signature Hub's frontend makes for the same request. Its own test holds
// the same values, so a change on one side fails on that side.
func TestSignMatchesHub(t *testing.T) {
	got := Sign(Request{DeviceID: device, IssuedAt: 1798399223928, DesiredState: NoRecording, Until: 1798402823, RequestedBy: "u1"}, key)
	if want := "73f5303cb83b2c11f9731136f6d9b7671b1e5b7280b2599f77bb22ec59869150"; got != want {
		t.Fatalf("Sign() = %s, want %s", got, want)
	}
}

func TestPauseEndsByItself(t *testing.T) {
	s, c := newState(t)
	expired := make(chan struct{}, 1)
	s.OnExpire(func() { expired <- struct{}{} })
	start := c.at
	apply(t, s, pause(c.at, time.Hour))

	report := s.Report(false)
	if !s.Paused() || report.State != NoRecording || report.Until != start.Add(time.Hour).Unix() || report.RequestedBy != "u1" || report.Since != start.Unix() {
		t.Fatalf("report while paused = %+v", report)
	}
	c.advance(time.Hour - time.Second)
	if !s.Paused() {
		t.Fatal("the pause ended early")
	}
	c.advance(time.Second)
	if s.Paused() {
		t.Fatal("the pause did not end")
	}
	select {
	case <-expired:
	case <-time.After(time.Second):
		t.Fatal("OnExpire was not called")
	}
	report = s.Report(false)
	if report.State != Active || report.Until != 0 || report.RequestedBy != "" || len(report.Changes) != 2 {
		t.Fatalf("report after the pause = %+v", report)
	}
	if last := report.Changes[1]; last.State != Active || last.By != "" || last.At != start.Add(time.Hour).Unix() {
		t.Fatalf("expiry = %+v", last)
	}
	if got := s.ResumedAt(); got != start.Add(time.Hour).UnixMilli() {
		t.Fatalf("ResumedAt() = %d", got)
	}
}

func TestResumeAndChange(t *testing.T) {
	s, c := newState(t)
	start := c.at
	apply(t, s, pause(c.at, time.Hour))
	c.advance(time.Minute)
	apply(t, s, pause(c.at, 4*time.Hour))
	if report := s.Report(false); report.Since != start.Unix() || report.Until != c.at.Add(4*time.Hour).Unix() {
		t.Fatalf("changed pause = %+v", report)
	}
	c.advance(time.Minute)
	apply(t, s, resume(c.at))
	if s.Paused() || s.ResumedAt() != c.at.UnixMilli() {
		t.Fatalf("paused = %t, ResumedAt() = %d", s.Paused(), s.ResumedAt())
	}
	if !s.InterruptedSince(start.UnixMilli()) || s.InterruptedSince(c.at.UnixMilli()) {
		t.Fatal("InterruptedSince() does not cover exactly the pause")
	}
}

func TestRefusals(t *testing.T) {
	_, c := newState(t)
	valid := pause(c.at, time.Hour)
	altered := valid
	altered.Until += 3600
	other := signed(Request{DeviceID: "front-entrance", IssuedAt: valid.IssuedAt, DesiredState: NoRecording, Until: valid.Until})
	otherKey := valid
	otherKey.MAC = Sign(valid, "another key")

	tests := map[string]struct {
		request Request
		want    Error
	}{
		"not signed":        {Request{DeviceID: device, IssuedAt: valid.IssuedAt, DesiredState: NoRecording, Until: valid.Until}, ErrUnauthenticated},
		"altered":           {altered, ErrUnauthenticated},
		"for another agent": {other, ErrUnauthenticated},
		"another key":       {otherKey, ErrUnauthenticated},
		"line break":        {signed(Request{DeviceID: device, IssuedAt: valid.IssuedAt, DesiredState: NoRecording, Until: valid.Until, RequestedBy: "a\nb"}), ErrUnauthenticated},
		"no end":            {signed(Request{DeviceID: device, IssuedAt: valid.IssuedAt, DesiredState: NoRecording}), ErrInvalid},
		"unknown state":     {signed(Request{DeviceID: device, IssuedAt: valid.IssuedAt, DesiredState: "deleted"}), ErrInvalid},
		"resume with end":   {signed(Request{DeviceID: device, IssuedAt: valid.IssuedAt, DesiredState: Active, Until: valid.Until}), ErrInvalid},
		"no issue time":     {signed(Request{DeviceID: device, DesiredState: Active}), ErrInvalid},
		"already over":      {pause(c.at, -time.Minute), ErrExpired},
		"too long":          {pause(c.at, MaxPause+maxClockSkew+time.Second), ErrTooLong},
		"never ends":        {signed(Request{DeviceID: device, IssuedAt: valid.IssuedAt, DesiredState: NoRecording, Until: math.MaxInt64 - 807}), ErrTooLong},
		"agent clock":       {pause(c.at.Add(6*time.Minute), time.Hour), ErrClock},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s, _ := newState(t)
			if err := s.Apply(test.request, device, key, nil); !errors.Is(err, test.want) {
				t.Fatalf("Apply() = %v, want %v", err, test.want)
			}
			if s.Paused() || len(s.Report(false).Changes) != 0 {
				t.Fatal("a refused request changed the state")
			}
		})
	}
	t.Run("no private key", func(t *testing.T) {
		s, _ := newState(t)
		request := valid
		request.MAC = Sign(valid, "")
		if err := s.Apply(request, device, "", nil); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("Apply() = %v", err)
		}
	})
}

func TestReplayIsStale(t *testing.T) {
	s, c := newState(t)
	first := pause(c.at, time.Hour)
	apply(t, s, first)
	c.advance(time.Minute)
	apply(t, s, resume(c.at))
	for name, state := range map[string]*State{"running": s, "restarted": load(s.path, c.now)} {
		if err := state.Apply(first, device, key, nil); !errors.Is(err, ErrStale) || state.Paused() {
			t.Fatalf("%s: replayed pause = %v, paused = %t", name, err, state.Paused())
		}
	}
}

func TestRestart(t *testing.T) {
	s, c := newState(t)
	apply(t, s, pause(c.at, time.Hour))

	c.advance(30 * time.Minute)
	if restarted := load(s.path, c.now); !restarted.Paused() || restarted.Report(false).RequestedBy != "u1" {
		t.Fatal("the pause was lost in the restart")
	}
	// A clock years behind must not stretch the pause.
	behind := &clock{at: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if load(s.path, behind.now).Paused() {
		t.Fatal("paused for years on a clock that is behind")
	}
	c.advance(time.Hour)
	if load(s.path, c.now).Paused() {
		t.Fatal("still paused after the end passed while the Agent was off")
	}
}

func TestUnreadableFileMeansActive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if load(path, time.Now).Paused() {
		t.Fatal("paused by an unreadable file")
	}
}

func TestPauseAppliesWithoutDisk(t *testing.T) {
	c := &clock{at: time.Date(2027, 1, 5, 16, 30, 0, 0, time.UTC)}
	s := load(filepath.Join(t.TempDir(), "missing", "state.json"), c.now)
	apply(t, s, pause(c.at, time.Hour))
	if !s.Paused() {
		t.Fatal("a pause that cannot be stored was not applied")
	}
}

func TestChangesAreCapped(t *testing.T) {
	s, c := newState(t)
	for i := 0; i < 8; i++ {
		c.advance(time.Second)
		apply(t, s, pause(c.at, time.Hour))
		c.advance(time.Second)
		apply(t, s, resume(c.at))
	}
	changes := s.Report(false).Changes
	if len(changes) != maxChanges || changes[maxChanges-1].IssuedAt != c.at.UnixMilli() {
		t.Fatalf("changes = %+v", changes)
	}
}

func TestReportWithoutState(t *testing.T) {
	var s *State
	contents, err := json.Marshal(s.Report(true))
	if err != nil || string(contents) != `{"state":"active","disabled":true}` {
		t.Fatalf("report = %s, %v", contents, err)
	}
	if s.Paused() || s.InterruptedSince(0) || s.ResumedAt() != 0 {
		t.Fatal("a missing state paused the Agent")
	}
}

// Without the state file the Agent does not know which requests it applied, so
// a pause sent before it started is not accepted again.
func TestReplayAfterLosingTheFile(t *testing.T) {
	s, c := newState(t)
	first := pause(c.at, 4*time.Hour)
	apply(t, s, first)
	c.advance(time.Minute)
	apply(t, s, resume(c.at))
	c.advance(time.Minute)
	for name, damage := range map[string]func() error{
		"unreadable": func() error { return os.WriteFile(s.path, []byte("{"), 0o644) },
		"missing":    func() error { return os.Remove(s.path) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		restarted := load(s.path, c.now)
		if err := restarted.Apply(first, device, key, nil); !errors.Is(err, ErrStale) || restarted.Paused() {
			t.Fatalf("%s: replayed pause = %v, paused = %t", name, err, restarted.Paused())
		}
		apply(t, restarted, pause(c.at, time.Hour))
	}
}

func TestLateRequestIsRefused(t *testing.T) {
	s, c := newState(t)
	sent := c.at
	c.advance(maxRequestAge + time.Second)
	if err := s.Apply(pause(sent, 4*time.Hour), device, key, nil); !errors.Is(err, ErrExpired) || s.Paused() {
		t.Fatalf("a pause that was under way for too long = %v", err)
	}
}

func TestLongestPauseSurvivesClockCorrection(t *testing.T) {
	s, c := newState(t)
	// The clock of Hub is a little ahead, and that of the Agent is set back.
	apply(t, s, pause(c.at.Add(2*time.Minute), MaxPause))
	c.advance(-3 * time.Minute)
	if !s.Paused() {
		t.Fatal("setting the clock back ended the pause")
	}
}

// A resume that cannot be stored must not be undone by a restart.
func TestResumeIsStoredOnceTheDiskWorks(t *testing.T) {
	s, c := newState(t)
	apply(t, s, pause(c.at, 4*time.Hour))
	path := s.path
	// Replacing a directory that is not empty fails, like a disk that is full.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Minute)
	apply(t, s, resume(c.at))
	if s.Paused() || !s.unsaved {
		t.Fatalf("paused = %t, unsaved = %t", s.Paused(), s.unsaved)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	s.tick()
	if s.unsaved || load(path, c.now).current.IssuedAt != c.at.UnixMilli() {
		t.Fatal("the resume was not stored once the disk worked again")
	}
}

func TestUnlessPaused(t *testing.T) {
	s, c := newState(t)
	manual := false
	start := func() { manual = true }
	if !s.UnlessPaused(start) || !manual {
		t.Fatal("an active Agent did not start")
	}
	if err := s.Apply(pause(c.at, time.Hour), device, key, func() { manual = false }); err != nil || manual {
		t.Fatalf("Apply() = %v, manual recording = %t", err, manual)
	}
	if s.UnlessPaused(start) || manual {
		t.Fatal("started during a pause")
	}
	var missing *State
	if !missing.UnlessPaused(start) {
		t.Fatal("an Agent without a state did not start")
	}
}
