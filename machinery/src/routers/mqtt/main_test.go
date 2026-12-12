package mqtt

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/kerberos-io/agent/machinery/src/models"
)

func TestEnableMQTTConnectionDiagnostics(t *testing.T) {
	tests := []struct {
		name      string
		brokerURL string
		want      bool
	}{
		{name: "ActiveMQ TLS", brokerURL: "mqtt+ssl://broker.example:8883", want: true},
		{name: "TCP", brokerURL: "tcp://broker.example:1883", want: true},
		{name: "default TCP", brokerURL: "broker.example:1883", want: true},
		{name: "WebSocket", brokerURL: "wss://broker.example/mqtt", want: false},
		{name: "ActiveMQ failover", brokerURL: "failover:(mqtt+ssl://b-1.example:8883,mqtt+ssl://b-2.example:8883)", want: true},
		{name: "mixed TCP and WebSocket", brokerURL: "tcp://b-1.example:1883,wss://b-2.example/mqtt", want: false},
		{name: "empty", brokerURL: "", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := mqtt.NewClientOptions()
			enableMQTTConnectionDiagnostics(options, parseMQTTBrokers(test.brokerURL))
			if got := options.CustomOpenConnectionFn != nil; got != test.want {
				t.Fatalf("CustomOpenConnectionFn configured = %t, want %t", got, test.want)
			}
		})
	}
}

func TestOpenMQTTConnectionReturnsTCPError(t *testing.T) {
	options := *mqtt.NewClientOptions().SetConnectTimeout(100 * time.Millisecond)
	brokerURL, err := url.Parse("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	connection, err := openMQTTConnection(brokerURL, options)
	if connection != nil {
		connection.Close()
		t.Fatal("openMQTTConnection() returned a connection for an unavailable endpoint")
	}
	if err == nil {
		t.Fatal("openMQTTConnection() returned no TCP error")
	}
}

func TestOpenMQTTConnectionEstablishesActiveMQTLS(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	brokerURL, err := url.Parse("mqtt+ssl://" + serverURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	options := *mqtt.NewClientOptions().
		SetConnectTimeout(time.Second).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: true}) // #nosec G402 -- local test server

	connection, err := openMQTTConnection(brokerURL, options)
	if err != nil {
		t.Fatalf("openMQTTConnection() error = %v", err)
	}
	defer connection.Close()
	if _, ok := connection.(*tls.Conn); !ok {
		t.Fatalf("openMQTTConnection() connection type = %T, want *tls.Conn", connection)
	}
}

func TestIsSecureMQTTScheme(t *testing.T) {
	for _, scheme := range []string{"ssl", "tls", "mqtts", "mqtt+ssl", "tcps"} {
		if !isSecureMQTTScheme(scheme) {
			t.Errorf("isSecureMQTTScheme(%q) = false, want true", scheme)
		}
	}
	if isSecureMQTTScheme("tcp") {
		t.Error("isSecureMQTTScheme(\"tcp\") = true, want false")
	}
}

// startFakeBroker accepts MQTT connections, answers CONNECT with an accepted
// CONNACK and records the type of every control packet it receives.
func startFakeBroker(t *testing.T) (string, func() []string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })

	var mu sync.Mutex
	received := []string{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				for {
					packet, err := packets.ReadPacket(conn)
					if err != nil {
						return
					}
					mu.Lock()
					received = append(received, packets.PacketNames[packetType(packet)])
					mu.Unlock()
					switch packet.(type) {
					case *packets.ConnectPacket:
						ack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
						ack.ReturnCode = packets.Accepted
						ack.Write(conn)
					case *packets.PingreqPacket:
						packets.NewControlPacket(packets.Pingresp).Write(conn)
					}
				}
			}(conn)
		}
	}()

	return "tcp://" + listener.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), received...)
	}
}

func packetType(packet packets.ControlPacket) byte {
	switch packet.(type) {
	case *packets.ConnectPacket:
		return packets.Connect
	case *packets.SubscribePacket:
		return packets.Subscribe
	case *packets.PublishPacket:
		return packets.Publish
	case *packets.PingreqPacket:
		return packets.Pingreq
	case *packets.DisconnectPacket:
		return packets.Disconnect
	}
	return 0
}

// Without a Hub key the agent still connects to the configured broker, so
// motion events reach people's own broker (kerberos-io/agent#389), but it
// does not subscribe to any Hub topic.
func TestConfigureMQTTConnectsWithoutHubKey(t *testing.T) {
	brokerURI, received := startFakeBroker(t)
	configuration := &models.Configuration{Config: models.Config{Key: "agent-key", MQTTURI: brokerURI}}

	client := ConfigureMQTT("", configuration, &models.Communication{})
	if client == nil {
		t.Fatal("ConfigureMQTT() returned no client without a Hub key")
	}
	defer client.Disconnect(100)
	if !client.IsConnected() {
		t.Fatal("client is not connected to the broker")
	}

	client.Publish("kerberos/agent/agent-key", 0, false, "motion").WaitTimeout(2 * time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := received()
		if len(got) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := received()
	if len(got) < 2 || got[0] != "CONNECT" || got[1] != "PUBLISH" {
		t.Fatalf("broker received %v, want CONNECT then PUBLISH", got)
	}
	for _, name := range got {
		if name == "SUBSCRIBE" {
			t.Fatalf("broker received a SUBSCRIBE without a Hub key: %v", got)
		}
	}
}

// Without a Hub key the agent must not connect (anonymously) to the public
// Kerberos broker that is in the default config.
func TestConfigureMQTTSkipsPublicBrokerWithoutHubKey(t *testing.T) {
	configuration := &models.Configuration{Config: models.Config{Key: "agent-key", MQTTURI: "tcp://mqtt.kerberos.io:1883"}}

	if client := ConfigureMQTT("", configuration, &models.Communication{}); client != nil {
		client.Disconnect(100)
		t.Fatal("ConfigureMQTT() connected to the public Kerberos broker without a Hub key")
	}
}

func TestWithoutPublicMQTTBroker(t *testing.T) {
	got := withoutPublicMQTTBroker([]string{
		"tcp://mqtt.kerberos.io:1883",
		"ws://MQTT.Kerberos.io:8080/mqtt",
		"tcp://mqtt.kerberos.io.:1883",
		"tcp://192.168.1.10:1883",
		"mqtt+ssl://b-1.example:8883",
		"tcp://notmqtt.kerberos.io:1883",
	})
	want := []string{"tcp://192.168.1.10:1883", "mqtt+ssl://b-1.example:8883", "tcp://notmqtt.kerberos.io:1883"}
	if len(got) != len(want) {
		t.Fatalf("withoutPublicMQTTBroker() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("withoutPublicMQTTBroker() = %v, want %v", got, want)
		}
	}
}

func TestConfigureMQTTRequiresBrokerURI(t *testing.T) {
	configuration := &models.Configuration{Config: models.Config{Key: "agent-key"}}

	if client := ConfigureMQTT("", configuration, &models.Communication{}); client != nil {
		t.Fatal("ConfigureMQTT() returned a client without an MQTT broker URI")
	}
}

func TestConfigureMQTTRequiresAgentKey(t *testing.T) {
	configuration := &models.Configuration{Config: models.Config{HubKey: "hub-key"}}

	if client := ConfigureMQTT("", configuration, &models.Communication{}); client != nil {
		t.Fatal("ConfigureMQTT() returned a client without an Agent key")
	}
}

func TestEnqueueLatestAudioReplacesOldestFrameWhenFull(t *testing.T) {
	audioChannel := make(chan models.AudioDataPartial, 2)
	audioChannel <- models.AudioDataPartial{Timestamp: 1}
	audioChannel <- models.AudioDataPartial{Timestamp: 2}

	dropped := enqueueLatestAudio(audioChannel, models.AudioDataPartial{Timestamp: 3})
	if !dropped {
		t.Fatal("enqueueLatestAudio() dropped = false, want true")
	}

	first := <-audioChannel
	second := <-audioChannel
	if first.Timestamp != 2 || second.Timestamp != 3 {
		t.Fatalf("queued timestamps = (%d, %d), want (2, 3)", first.Timestamp, second.Timestamp)
	}
}

func TestEnqueueLatestAudioDoesNotBlockNilChannel(t *testing.T) {
	done := make(chan struct{})
	go func() {
		enqueueLatestAudio(nil, models.AudioDataPartial{Timestamp: 1})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("enqueueLatestAudio() blocked on a nil channel")
	}
}

func TestRemoteAccessRequiresExplicitOptIn(t *testing.T) {
	previous, present := os.LookupEnv(remoteAccessEnvironment)
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(remoteAccessEnvironment, previous)
		} else {
			_ = os.Unsetenv(remoteAccessEnvironment)
		}
	})

	_ = os.Unsetenv(remoteAccessEnvironment)
	if remoteAccessEnabled() {
		t.Fatal("remoteAccessEnabled() = true without opt-in")
	}
	_ = os.Setenv(remoteAccessEnvironment, "true")
	if !remoteAccessEnabled() {
		t.Fatal("remoteAccessEnabled() = false after opt-in")
	}
}

func TestNormalizeTerminalSize(t *testing.T) {
	rows, columns := normalizeTerminalSize(0, 0)
	if rows != 24 || columns != 80 {
		t.Fatalf("normalizeTerminalSize(0, 0) = (%d, %d), want (24, 80)", rows, columns)
	}

	rows, columns = normalizeTerminalSize(500, 500)
	if rows != 200 || columns != 400 {
		t.Fatalf("normalizeTerminalSize(500, 500) = (%d, %d), want (200, 400)", rows, columns)
	}
}

func TestDecodeRemotePayloadRejectsMissingSession(t *testing.T) {
	_, err := decodeRemotePayload(models.Payload{Value: map[string]interface{}{
		"kind": "shell",
	}})
	if err == nil {
		t.Fatal("decodeRemotePayload() accepted a missing session id")
	}
}

func TestRemoteSessionOpenRejectsUnprovenEncryption(t *testing.T) {
	previous, present := os.LookupEnv(remoteAccessEnvironment)
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(remoteAccessEnvironment, previous)
		} else {
			_ = os.Unsetenv(remoteAccessEnvironment)
		}
	})
	_ = os.Setenv(remoteAccessEnvironment, "true")

	// The listener passes false when an envelope merely claims to be hidden but
	// no ciphertext was successfully decrypted. The remote handler must reject it.
	if err := validateRemoteAccess(false); !errors.Is(err, errRemoteUnauthenticated) {
		t.Fatalf("validateRemoteAccess(false) error = %v, want %v", err, errRemoteUnauthenticated)
	}
}

func TestRemoteSessionReservationIsIdempotent(t *testing.T) {
	manager := newRemoteAccessManager()
	session := &remoteSession{id: "session-1", kind: "logs"}
	if _, err := manager.reserve(session); err != nil {
		t.Fatalf("first reserve() failed: %v", err)
	}
	if _, err := manager.reserve(session); !errors.Is(err, errRemoteSessionExists) {
		t.Fatalf("duplicate reserve() error = %v, want %v", err, errRemoteSessionExists)
	}
}

func TestParseMQTTBrokers(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{name: "single", raw: "mqtt+ssl://broker.example:8883", want: []string{"mqtt+ssl://broker.example:8883"}},
		{name: "empty", raw: "  ", want: []string{}},
		{
			name: "Amazon MQ failover",
			raw:  "failover:(mqtt+ssl://b-1.mq.eu-west-2.amazonaws.com:8883,mqtt+ssl://b-2.mq.eu-west-2.amazonaws.com:8883)",
			want: []string{"mqtt+ssl://b-1.mq.eu-west-2.amazonaws.com:8883", "mqtt+ssl://b-2.mq.eu-west-2.amazonaws.com:8883"},
		},
		{
			name: "failover with spaces and transport options",
			raw:  " FAILOVER:( ssl://b-1.example:8883 , ssl://b-2.example:8883 )?randomize=false",
			want: []string{"ssl://b-1.example:8883", "ssl://b-2.example:8883"},
		},
		{name: "failover without parentheses", raw: "failover:tcp://b-1.example:1883", want: []string{"tcp://b-1.example:1883"}},
		{name: "comma separated", raw: "tcp://b-1.example:1883,tcp://b-2.example:1883", want: []string{"tcp://b-1.example:1883", "tcp://b-2.example:1883"}},
		{name: "comma in query string", raw: "wss://broker.example/mqtt?token=a,b", want: []string{"wss://broker.example/mqtt?token=a,b"}},
		{name: "comma in password", raw: "mqtt+ssl://user:p,ss@broker.example:8883", want: []string{"mqtt+ssl://user:p,ss@broker.example:8883"}},
		{name: "comma in path", raw: "wss://broker.example/a,b/mqtt", want: []string{"wss://broker.example/a,b/mqtt"}},
		{name: "comma followed by text that looks like a scheme without slashes", raw: "wss://broker.example/mqtt?list=a,b:c", want: []string{"wss://broker.example/mqtt?list=a,b:c"}},
		{
			name: "failover with commas inside a broker URI",
			raw:  "failover:(wss://b-1.example/mqtt?token=a,b,wss://b-2.example/mqtt?token=c,d)",
			want: []string{"wss://b-1.example/mqtt?token=a,b", "wss://b-2.example/mqtt?token=c,d"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := parseMQTTBrokers(test.raw)
			if len(got) != len(test.want) {
				t.Fatalf("parseMQTTBrokers(%q) = %q, want %q", test.raw, got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Fatalf("parseMQTTBrokers(%q) = %q, want %q", test.raw, got, test.want)
				}
			}
		})
	}
}

func TestConfigureMQTTOptionsRegistersFailoverBrokers(t *testing.T) {
	options := mqtt.NewClientOptions()
	for _, broker := range parseMQTTBrokers("failover:(mqtt+ssl://b-1.example:8883,mqtt+ssl://b-2.example:8883)") {
		options.AddBroker(broker)
	}
	if len(options.Servers) != 2 {
		t.Fatalf("registered %d brokers, want 2", len(options.Servers))
	}
	for i, host := range []string{"b-1.example:8883", "b-2.example:8883"} {
		if options.Servers[i].Scheme != "mqtt+ssl" || options.Servers[i].Host != host {
			t.Fatalf("broker %d = %s, want mqtt+ssl://%s", i, options.Servers[i], host)
		}
	}
}
