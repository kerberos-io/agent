package mqtt

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/recordingstate"
	"github.com/tevino/abool"
)

type publishRecorder struct {
	mqtt.Client
	topics   []string
	messages []models.Message
	t        *testing.T
}

func (p *publishRecorder) Publish(topic string, _ byte, _ bool, payload interface{}) mqtt.Token {
	var message models.Message
	if err := json.Unmarshal(payload.([]byte), &message); err != nil {
		p.t.Fatal(err)
	}
	p.topics = append(p.topics, topic)
	p.messages = append(p.messages, message)
	return &mqtt.DummyToken{}
}

func TestHandleUpdateStateAnswers(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "data", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configuration := &models.Configuration{}
	configuration.Config.Key = "loading-yard"
	configuration.Config.HubPrivateKey = "demo-private-key"
	communication := &models.Communication{
		RecordingState:               recordingstate.Load(dir),
		IsRecordingManual:            abool.New(),
		RecordingManualHeartbeatSeen: abool.New(),
		RecordingManualHeartbeat:     new(atomic.Int64),
		RecordingManualStart:         new(atomic.Int64),
	}
	communication.IsRecordingManual.Set()
	client := &publishRecorder{t: t}

	now := time.Now()
	until := now.Add(time.Hour).Unix()
	mac := recordingstate.Sign(recordingstate.Request{
		DeviceID: "loading-yard", IssuedAt: now.UnixMilli(), DesiredState: "no_recording", Until: until, RequestedBy: "u1",
	}, "demo-private-key")
	payload := models.Payload{Action: "update-state", DeviceId: "loading-yard", Value: map[string]interface{}{
		"timestamp": now.Unix(), "issued_at": now.UnixMilli(), "desired_state": "no_recording", "until": until, "requested_by": "u1", "mac": "",
	}}

	HandleUpdateState(client, "hub", "m1", payload, configuration, communication)
	payload.Value["mac"] = mac
	HandleUpdateState(client, "hub", "m2", payload, configuration, communication)
	HandleUpdateState(client, "hub", "m3", payload, configuration, communication)

	want := []struct {
		mid, state, code string
		ok               bool
	}{
		{"m1", "active", "unauthenticated", false},
		{"m2", "no_recording", "", true},
		{"m3", "no_recording", "stale", false},
	}
	if len(client.messages) != len(want) {
		t.Fatalf("answers = %d, want %d", len(client.messages), len(want))
	}
	for i, w := range want {
		message := client.messages[i]
		value := message.Payload.Value
		code, _ := value["error"].(string)
		if client.topics[i] != "kerberos/hub/hub" || message.Payload.Action != "acknowledge-update-state" ||
			value["mid"] != w.mid || value["ok"] != w.ok || value["state"] != w.state || code != w.code {
			t.Errorf("answer %d on %s = %+v", i, client.topics[i], value)
		}
		if agentTime, _ := value["agent_time"].(float64); int64(agentTime) < now.Unix() {
			t.Errorf("answer %d has agent_time %v", i, value["agent_time"])
		}
	}
	if got, _ := client.messages[1].Payload.Value["until"].(float64); int64(got) != until {
		t.Errorf("until = %v, want %d", got, until)
	}
	if communication.IsRecordingManual.IsSet() {
		t.Error("a manual recording survived the pause")
	}

	// A paused Agent does not start a recording from the live view.
	HandleRecording(client, "hub", models.Payload{Value: map[string]interface{}{"timestamp": now.Unix(), "recording": true}}, configuration, communication)
	if communication.IsRecordingManual.IsSet() {
		t.Error("a manual recording started during the pause")
	}
}
