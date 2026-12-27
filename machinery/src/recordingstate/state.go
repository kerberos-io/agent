// Package recordingstate holds whether the Agent is allowed to record. Kerberos
// Hub can pause recording until a given time; the Agent resumes by itself when
// that time passes, so a lost connection never leaves a camera paused.
//
// The state lives outside the camera run: a reconnect, a watchdog restart or a
// configuration change does not end a pause. It is kept on disk, so a process
// restart doesn't either.
package recordingstate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// Active and NoRecording are values of models.StateEnum in uug-ai/models,
	// shared with Kerberos Hub and Vault.
	Active      = "active"
	NoRecording = "no_recording"

	// MaxPause bounds a single pause, so a camera is never forgotten in the off
	// position. Turning recording off permanently is a configuration setting.
	MaxPause = 48 * time.Hour

	// maxClockSkew is how far a request may be issued ahead of the Agent's clock.
	maxClockSkew = 5 * time.Minute

	// maxRequestAge is how long a request may be under way. A message that a
	// broker delivers or replays later must not stop a camera from recording.
	maxRequestAge = 10 * time.Minute

	// maxChanges is how many changes are kept and reported.
	maxChanges = 10
)

// Change is one pause, resume or expiry of a pause.
type Change struct {
	IssuedAt int64  `json:"issuedAt"`        // the request behind the change (ms)
	State    string `json:"state"`           // Active or NoRecording
	Until    int64  `json:"until,omitempty"` // end of the pause (unix seconds)
	At       int64  `json:"at"`              // when it was applied (unix seconds)
	By       string `json:"by,omitempty"`    // empty when a pause ended by itself
}

// Report is the state as sent in the heartbeat and shown on the dashboard.
type Report struct {
	State       string   `json:"state"`
	Until       int64    `json:"until,omitempty"`
	Since       int64    `json:"since,omitempty"`
	RequestedBy string   `json:"requestedBy,omitempty"`
	Disabled    bool     `json:"disabled,omitempty"`
	Changes     []Change `json:"changes,omitempty"`
}

// stored is the content of the state file.
type stored struct {
	State       string   `json:"state"`
	Until       int64    `json:"until,omitempty"`
	Since       int64    `json:"since,omitempty"`
	IssuedAt    int64    `json:"issuedAt,omitempty"` // newest applied request (ms), kept after a pause ended
	RequestedBy string   `json:"requestedBy,omitempty"`
	Changes     []Change `json:"changes,omitempty"`
}

// State is safe for concurrent use. A nil *State never pauses.
type State struct {
	mu        sync.Mutex
	now       func() time.Time
	path      string
	current   stored
	resumedAt int64 // end of the last pause (unix ms), 0 when there was none
	unsaved   bool  // the file does not hold the current state
	// unknownUntil is when the Agent started without a readable state file (unix
	// ms), 0 otherwise. Which requests were applied before is then not known, so
	// all of them are refused as already applied.
	unknownUntil int64
	onExpire     func()
}

// Load reads the state file of the Agent. A missing or unreadable file means
// active: a broken disk must not stop a camera from recording.
func Load(configDirectory string) *State {
	return load(filepath.Join(configDirectory, "data", "config", "state.json"), time.Now)
}

func load(path string, now func() time.Time) *State {
	s := &State{now: now, path: path, current: stored{State: Active}}
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.unknownUntil = now().UnixMilli()
		return s
	}
	var current stored
	if err == nil {
		err = json.Unmarshal(contents, &current)
	}
	if err != nil {
		log.WithError(err).WithFields(fields("state_unreadable")).
			Error("Could not read the recording state; recording is active")
		s.unknownUntil = now().UnixMilli()
		return s
	}
	if current.State != NoRecording {
		current.State = Active
	}
	s.current = current
	if s.Paused() {
		log.WithFields(fields("recording_paused")).
			WithField("until", time.Unix(current.Until, 0).UTC().Format(time.RFC3339)).
			Info("Recording is still paused after the restart")
	}
	return s
}

func fields(event string) log.Fields {
	return log.Fields{"component": "recordingstate", "event": event}
}

// Paused reports whether nothing may be recorded right now.
func (s *State) Paused() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausedLocked()
}

// ResumedAt is when the last pause ended (unix milliseconds), 0 when recording
// was not paused since the Agent started. Footage from before it must not be
// recorded any more.
func (s *State) ResumedAt() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	return s.resumedAt
}

// InterruptedSince reports whether recording is paused, or was paused at any
// moment after since (unix milliseconds). A recording that started at since has
// to end, also when the pause was shorter than the time between two keyframes.
func (s *State) InterruptedSince(since int64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausedLocked() || s.resumedAt > since
}

// Report returns the state for the heartbeat and the dashboard. disabled tells
// that recording is turned off in the configuration.
func (s *State) Report(disabled bool) Report {
	if s == nil {
		return Report{State: Active, Disabled: disabled}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	report := Report{State: Active, Disabled: disabled}
	if s.pausedLocked() {
		report.State = NoRecording
		report.Until = s.current.Until
		report.Since = s.current.Since
		report.RequestedBy = s.current.RequestedBy
	}
	report.Changes = append([]Change(nil), s.current.Changes...)
	return report
}

// OnExpire sets the function called when a pause ended by itself. It replaces
// the previous one and runs in its own goroutine.
func (s *State) OnExpire(callback func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onExpire = callback
}

// UnlessPaused runs start and returns true, or returns false while recording is
// paused. No pause is applied while start runs. start must not use the State.
func (s *State) UnlessPaused(start func()) bool {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pausedLocked() {
			return false
		}
	}
	start()
	return true
}

// Run ends a pause on time, also when nothing else looks at the state, and
// retries a failed write. It returns when ctx is done.
func (s *State) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick()
		}
	}
}

func (s *State) tick() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	if s.unsaved && writeFile(s.path, s.current) == nil {
		s.unsaved = false
		log.WithFields(fields("state_stored")).Info("Stored the recording state after an earlier failure")
	}
}

func (s *State) pausedLocked() bool {
	s.expireLocked()
	if s.current.State != NoRecording {
		return false
	}
	// A clock far behind (a board without a battery-backed clock, before time
	// synchronisation) would stretch the pause for years.
	// The margin keeps the longest pause active when the clock is corrected.
	return time.Unix(s.current.Until, 0).Sub(s.now()) <= MaxPause+2*maxClockSkew
}

func (s *State) expireLocked() {
	if s.current.State != NoRecording || s.now().Unix() < s.current.Until {
		return
	}
	until := s.current.Until
	s.resumedAt = until * 1000
	s.changeLocked(stored{State: Active, IssuedAt: s.current.IssuedAt}, until, "")
	log.WithFields(fields("recording_resumed")).Info("The recording pause ended; recording is active")
	if s.onExpire != nil {
		go s.onExpire()
	}
}

// changeLocked makes next the current state, adds it to the changes and stores
// both. The pause also applies when it cannot be stored.
func (s *State) changeLocked(next stored, at int64, by string) {
	changes := append(append([]Change(nil), s.current.Changes...), Change{
		IssuedAt: next.IssuedAt,
		State:    next.State,
		Until:    next.Until,
		At:       at,
		By:       by,
	})
	if len(changes) > maxChanges {
		changes = changes[len(changes)-maxChanges:]
	}
	next.Changes = changes
	s.current = next
	err := writeFile(s.path, s.current)
	s.unsaved = err != nil
	if err != nil {
		log.WithError(err).WithFields(fields("state_store_failed")).
			Error("Could not store the recording state; it is lost when the Agent restarts")
		// An older pause in the file would come back after a restart. Removing
		// the file works on a full disk; otherwise Run keeps trying to write it.
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.WithError(err).WithFields(fields("state_remove_failed")).
				Error("Could not remove the outdated recording state")
		}
	}
}

// writeFile replaces the state file in one step, so a crash never leaves half
// a file behind.
func writeFile(path string, state stored) error {
	contents, err := json.Marshal(state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(contents)
	if err == nil {
		err = file.Chmod(0o644)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
