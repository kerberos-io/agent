package recordingstate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// Error tells Kerberos Hub why a request was refused. Hub shows a message per
// code, so the values are part of the protocol.
type Error string

const (
	ErrUnauthenticated Error = "unauthenticated" // not signed for this Agent
	ErrInvalid         Error = "invalid"         // unknown state, or a pause without an end
	ErrExpired         Error = "expired"         // the pause is already over, or the request arrived too late
	ErrTooLong         Error = "too_long"        // the pause is longer than MaxPause
	ErrStale           Error = "stale"           // a newer request was applied already
	ErrClock           Error = "clock"           // issued ahead of the Agent's clock
)

func (e Error) Error() string { return "recording state request refused: " + string(e) }

// Request asks the Agent to pause or resume recording.
type Request struct {
	DeviceID     string // the Agent the request was signed for
	IssuedAt     int64  // unix milliseconds
	DesiredState string // Active or NoRecording
	Until        int64  // unix seconds, 0 when resuming
	RequestedBy  string // id of the Hub user
	MAC          string // hex HMAC-SHA256, see Sign
}

// Sign returns the signature of a request: an HMAC-SHA256, keyed with the Hub
// private key, over its fields. Encrypting a message does not authenticate it,
// so an Agent stops recording only for a request signed for that Agent.
func Sign(request Request, hubPrivateKey string) string {
	mac := hmac.New(sha256.New, []byte(hubPrivateKey))
	mac.Write([]byte(strings.Join([]string{
		"update-state-v1",
		request.DeviceID,
		strconv.FormatInt(request.IssuedAt, 10),
		request.DesiredState,
		strconv.FormatInt(request.Until, 10),
		request.RequestedBy,
	}, "\n")))
	return hex.EncodeToString(mac.Sum(nil))
}

func authenticated(request Request, deviceKey, hubPrivateKey string) bool {
	if hubPrivateKey == "" || deviceKey == "" || request.DeviceID != deviceKey {
		return false
	}
	// A line break would let one signed text stand for different fields.
	if strings.Contains(request.DeviceID+request.DesiredState+request.RequestedBy, "\n") {
		return false
	}
	return hmac.Equal([]byte(Sign(request, hubPrivateKey)), []byte(request.MAC))
}

// Apply checks a request and pauses or resumes recording. It returns an Error
// when the request is refused; the state is then unchanged. onPause runs when a
// pause is applied, before anything started with UnlessPaused can follow. It
// must not use the State.
func (s *State) Apply(request Request, deviceKey, hubPrivateKey string, onPause func()) error {
	if s == nil {
		return ErrInvalid
	}
	if !authenticated(request, deviceKey, hubPrivateKey) {
		return ErrUnauthenticated
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()

	now := s.now()
	pause := request.DesiredState == NoRecording
	switch {
	case request.IssuedAt <= 0:
		return ErrInvalid
	case pause && request.Until <= 0:
		return ErrInvalid
	case !pause && (request.DesiredState != Active || request.Until != 0):
		return ErrInvalid
	case time.UnixMilli(request.IssuedAt).Sub(now) > maxClockSkew:
		return ErrClock
	case request.IssuedAt <= s.current.IssuedAt || s.beforeUnknownLocked(request.IssuedAt):
		return ErrStale
	case now.Sub(time.UnixMilli(request.IssuedAt)) > maxRequestAge:
		return ErrExpired
	case pause && request.Until <= now.Unix():
		return ErrExpired
	case pause && time.Unix(request.Until, 0).Sub(now) > MaxPause+maxClockSkew:
		return ErrTooLong
	}

	next := stored{State: request.DesiredState, IssuedAt: request.IssuedAt}
	wasPaused := s.current.State == NoRecording
	if pause {
		next.Until = request.Until
		next.RequestedBy = request.RequestedBy
		next.Since = now.Unix()
		if wasPaused {
			next.Since = s.current.Since
		}
	} else if wasPaused {
		s.resumedAt = now.UnixMilli()
	}
	s.changeLocked(next, now.Unix(), request.RequestedBy)
	if pause && onPause != nil {
		onPause()
	}

	entry := log.WithField("requested_by", request.RequestedBy)
	if pause {
		entry.WithFields(fields("recording_paused")).
			WithField("until", time.Unix(request.Until, 0).UTC().Format(time.RFC3339)).
			Info("Recording paused from Kerberos Hub")
	} else {
		entry.WithFields(fields("recording_resumed")).Info("Recording resumed from Kerberos Hub")
	}
	return nil
}

// beforeUnknownLocked reports whether a request is from before the Agent
// started without a readable state file. When the clock was set back since, that
// moment means nothing and only maxRequestAge applies.
func (s *State) beforeUnknownLocked(issuedAt int64) bool {
	return s.unknownUntil <= s.now().UnixMilli() && issuedAt < s.unknownUntil
}
