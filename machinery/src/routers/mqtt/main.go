package mqtt

import (
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/ioutil"
	"math/rand"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/kerberos-io/agent/machinery/src/capture"
	configService "github.com/kerberos-io/agent/machinery/src/config"
	"github.com/kerberos-io/agent/machinery/src/encryption"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/onvif"
	"github.com/kerberos-io/agent/machinery/src/recordingstate"
	"github.com/kerberos-io/agent/machinery/src/webrtc"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

// We'll cache the MQTT settings to know if we need to reinitialize the MQTT client connection.
// If we update the configuration but no new MQTT settings are provided, we don't need to restart it.
var PREV_MQTTURI string
var PREV_MQTTUsername string
var PREV_MQTTPassword string
var PREV_HubKey string
var PREV_AgentKey string

type pahoErrorLogger struct{}

func (pahoErrorLogger) Println(values ...interface{}) {
	log.WithFields(log.Fields{
		"component": "routers/mqtt",
		"event":     "paho_error",
	}).Error(strings.TrimSpace(fmt.Sprintln(values...)))
}

func (pahoErrorLogger) Printf(format string, values ...interface{}) {
	log.WithFields(log.Fields{
		"component": "routers/mqtt",
		"event":     "paho_error",
	}).Errorf(strings.TrimSpace(format), values...)
}

func init() {
	mqtt.ERROR = pahoErrorLogger{}
}

// parseMQTTBrokers turns the configured MQTT URI into the list of brokers to
// connect to. Besides a single broker URI it accepts an ActiveMQ-style
// failover URI, as used by Amazon MQ active/standby brokers:
//
//	failover:(mqtt+ssl://b-1.example:8883,mqtt+ssl://b-2.example:8883)
//
// and a plain comma-separated list of broker URIs. Transport options after
// the closing parenthesis (e.g. "?randomize=false") are ignored: paho tries
// the brokers in the order they are listed, on connect and on reconnect.
//
// A comma only separates brokers when the text after it starts with a URI
// scheme ("scheme://"). Any other comma belongs to the current broker URI,
// so existing single-broker URIs with commas in their credentials, path or
// query string (e.g. "wss://broker/mqtt?token=a,b") keep working.
// publicMQTTBrokerHost is the open Kerberos broker in the default config. It
// serves Hub; agents without a Hub key must not connect to it.
const publicMQTTBrokerHost = "mqtt.kerberos.io"

// withoutPublicMQTTBroker drops the public Kerberos broker from the list.
func withoutPublicMQTTBroker(brokers []string) []string {
	kept := []string{}
	for _, broker := range brokers {
		if u, err := url.Parse(broker); err == nil && strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), publicMQTTBrokerHost) {
			continue
		}
		kept = append(kept, broker)
	}
	return kept
}

func parseMQTTBrokers(raw string) []string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= len("failover:") && strings.EqualFold(raw[:len("failover:")], "failover:") {
		raw = strings.TrimSpace(raw[len("failover:"):])
		if strings.HasPrefix(raw, "(") {
			if end := strings.LastIndex(raw, ")"); end > 0 {
				raw = raw[1:end]
			} else {
				raw = raw[1:]
			}
		}
	}

	segments := []string{}
	for _, segment := range strings.Split(raw, ",") {
		if len(segments) > 0 && !mqttBrokerSchemePattern.MatchString(strings.TrimSpace(segment)) {
			segments[len(segments)-1] += "," + segment
			continue
		}
		segments = append(segments, segment)
	}

	brokers := []string{}
	for _, broker := range segments {
		if broker = strings.TrimSpace(broker); broker != "" {
			brokers = append(brokers, broker)
		}
	}
	return brokers
}

// mqttBrokerSchemePattern matches the start of a URI with a scheme (RFC 3986).
var mqttBrokerSchemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// enableMQTTConnectionDiagnostics installs our instrumented TCP/TLS dialer.
// The custom dialer is used for every broker, so it is only installed when
// all brokers use a TCP-based scheme (WebSocket brokers keep paho's dialer).
func enableMQTTConnectionDiagnostics(options *mqtt.ClientOptions, brokerURLs []string) {
	if len(brokerURLs) == 0 {
		return
	}
	for _, brokerURL := range brokerURLs {
		if !strings.Contains(brokerURL, "://") {
			continue
		}
		parsedURL, err := url.Parse(brokerURL)
		if err != nil {
			return
		}
		switch strings.ToLower(parsedURL.Scheme) {
		case "", "mqtt", "tcp", "ssl", "tls", "mqtts", "mqtt+ssl", "tcps":
		default:
			return
		}
	}
	options.SetCustomOpenConnectionFn(openMQTTConnection)
}

func openMQTTConnection(uri *url.URL, options mqtt.ClientOptions) (net.Conn, error) {
	host := uri.Hostname()
	fields := log.Fields{
		"component": "routers/mqtt",
		"host":      host,
		"port":      uri.Port(),
		"scheme":    uri.Scheme,
	}
	logMQTTDNSResolution(host, options.ConnectTimeout, fields)

	connectionStartedAt := time.Now()
	dialer := options.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: options.ConnectTimeout}
	}

	proxyConfigured := os.Getenv("all_proxy") != ""
	proxyMode := "direct"
	if proxyConfigured {
		proxyMode = "socks"
	}
	fields["proxy_mode"] = proxyMode
	log.WithFields(fields).Info("Opening MQTT TCP connection")

	var (
		connection net.Conn
		err        error
	)
	if proxyConfigured {
		connection, err = proxy.FromEnvironment().Dial("tcp", uri.Host)
	} else {
		connection, err = dialer.Dial("tcp", uri.Host)
	}
	fields["duration_ms"] = time.Since(connectionStartedAt).Milliseconds()
	if err != nil {
		logMQTTNetworkError("MQTT TCP connection failed", err, fields)
		return nil, err
	}

	fields["local_address"] = connection.LocalAddr().String()
	fields["remote_address"] = connection.RemoteAddr().String()
	log.WithFields(fields).Info("MQTT TCP connection established")

	if !isSecureMQTTScheme(uri.Scheme) {
		return connection, nil
	}

	tlsConfig := options.TLSConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	} else {
		tlsConfig = tlsConfig.Clone()
	}
	if tlsConfig.ServerName == "" {
		tlsConfig.ServerName = host
	}

	tlsConnection := tls.Client(connection, tlsConfig)
	tlsStartedAt := time.Now()
	if options.ConnectTimeout > 0 {
		_ = tlsConnection.SetDeadline(connectionStartedAt.Add(options.ConnectTimeout))
	}
	if err = tlsConnection.Handshake(); err != nil {
		_ = connection.Close()
		fields["duration_ms"] = time.Since(tlsStartedAt).Milliseconds()
		fields["server_name"] = tlsConfig.ServerName
		logMQTTNetworkError("MQTT TLS handshake failed", err, fields)
		return nil, err
	}
	_ = tlsConnection.SetDeadline(time.Time{})

	state := tlsConnection.ConnectionState()
	fields["cipher_suite"] = tls.CipherSuiteName(state.CipherSuite)
	fields["duration_ms"] = time.Since(tlsStartedAt).Milliseconds()
	fields["server_name"] = tlsConfig.ServerName
	fields["tls_version"] = tls.VersionName(state.Version)
	log.WithFields(fields).Info("MQTT TLS handshake established")
	return tlsConnection, nil
}

func logMQTTDNSResolution(host string, timeout time.Duration, fields log.Fields) {
	if host == "" || net.ParseIP(host) != nil {
		return
	}

	lookupTimeout := timeout
	if lookupTimeout <= 0 || lookupTimeout > 5*time.Second {
		lookupTimeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()

	startedAt := time.Now()
	addresses, err := net.DefaultResolver.LookupHost(ctx, host)
	dnsFields := cloneLogFields(fields)
	dnsFields["duration_ms"] = time.Since(startedAt).Milliseconds()
	if err != nil {
		logMQTTNetworkError("MQTT broker DNS resolution failed", err, dnsFields)
		return
	}

	dnsFields["resolved_addresses"] = addresses
	log.WithFields(dnsFields).Info("MQTT broker DNS resolved")
}

func logMQTTNetworkError(message string, err error, fields log.Fields) {
	errorFields := cloneLogFields(fields)
	if networkError, ok := err.(net.Error); ok {
		errorFields["network_timeout"] = networkError.Timeout()
	}
	if operationError, ok := err.(*net.OpError); ok {
		errorFields["network"] = operationError.Net
		errorFields["operation"] = operationError.Op
	}
	log.WithError(err).WithFields(errorFields).Error(message)
}

func cloneLogFields(fields log.Fields) log.Fields {
	cloned := make(log.Fields, len(fields))
	for key, value := range fields {
		cloned[key] = value
	}
	return cloned
}

func isSecureMQTTScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "ssl", "tls", "mqtts", "mqtt+ssl", "tcps":
		return true
	default:
		return false
	}
}

func HasMQTTClientModified(configuration *models.Configuration) bool {
	MTTURI := configuration.Config.MQTTURI
	MTTUsername := configuration.Config.MQTTUsername
	MQTTPassword := configuration.Config.MQTTPassword
	HubKey := configuration.Config.HubKey
	AgentKey := configuration.Config.Key
	if PREV_MQTTURI != MTTURI || PREV_MQTTUsername != MTTUsername || PREV_MQTTPassword != MQTTPassword || PREV_HubKey != HubKey || PREV_AgentKey != AgentKey {
		log.Info("HasMQTTClientModified: MQTT settings have been modified, restarting MQTT client.")
		return true
	}
	return false
}

// Configuring MQTT to subscribe for various bi-directional messaging
// Listen and reply (a generic method to share and retrieve information)
//
// - [SUBSCRIPTION] kerberos/agent/{hubkey} 		(hub -> agent)
// - [PUBLISH] kerberos/hub/{hubkey}  		(agent -> hub)
//
// Motion events are published on kerberos/hub/{hubkey} as action "motion"
// (see the motion package); without a hub key, the plain string "motion" goes
// to kerberos/agent/{devicekey}.

func ConfigureMQTT(configDirectory string, configuration *models.Configuration, communication *models.Communication) mqtt.Client {
	installRemoteAccessHook()

	config := configuration.Config

	// Set the MQTT settings.
	PREV_MQTTURI = configuration.Config.MQTTURI
	PREV_MQTTUsername = configuration.Config.MQTTUsername
	PREV_MQTTPassword = configuration.Config.MQTTPassword
	PREV_HubKey = configuration.Config.HubKey
	PREV_AgentKey = configuration.Config.Key

	if config.Offline == "true" {
		log.Info("routers.mqtt.main.ConfigureMQTT(): not starting as running in Offline mode.")
	} else {
		hubKey := ""
		if config.Cloud == "s3" && config.S3 != nil && config.S3.Publickey != "" {
			hubKey = config.S3.Publickey
		} else if config.Cloud == "kstorage" && config.KStorage != nil && config.KStorage.CloudKey != "" {
			hubKey = config.KStorage.CloudKey
		}
		if config.HubKey != "" {
			hubKey = config.HubKey
		}
		if config.Key == "" {
			log.Warn("routers.mqtt.main.ConfigureMQTT(): not starting without an Agent key")
			return nil
		}

		// The URI may list several brokers (failover), paho tries them in order.
		mqttBrokers := parseMQTTBrokers(config.MQTTURI)
		if len(mqttBrokers) == 0 {
			log.Warn("routers.mqtt.main.ConfigureMQTT(): not starting without an MQTT broker URI")
			return nil
		}

		// Without a Hub key the agent still connects: people use their own
		// broker to receive motion events (kerberos/agent/{devicekey}). Only the
		// Hub subscription is skipped, see MQTTListenerHandler. The public
		// Kerberos broker (the default URI) is only used together with Hub.
		if hubKey == "" {
			mqttBrokers = withoutPublicMQTTBroker(mqttBrokers)
			if len(mqttBrokers) == 0 {
				log.WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "public_broker_skipped",
				}).Info("No Hub key: not connecting to the public Kerberos MQTT broker, set AGENT_MQTT_URI to your own broker to receive motion events")
				return nil
			}
			log.WithFields(log.Fields{
				"component": "routers/mqtt",
				"event":     "standalone_broker",
			}).Info("No Hub key: connecting to the MQTT broker for motion events only")
		}

		opts := mqtt.NewClientOptions()

		// We will set the MQTT endpoint to which we want to connect
		// and share and receive messages to/from.
		for _, broker := range mqttBrokers {
			opts.AddBroker(broker)
		}

		// Our MQTT broker can have username/password credentials
		// to protect it from the outside.
		mqtt_username := config.MQTTUsername
		mqtt_password := config.MQTTPassword
		if mqtt_username != "" || mqtt_password != "" {
			opts.SetUsername(mqtt_username)
			opts.SetPassword(mqtt_password)
		}
		log.WithFields(log.Fields{
			"broker_configured":   len(mqttBrokers) > 0,
			"broker_count":        len(mqttBrokers),
			"component":           "routers/mqtt",
			"event":               "credentials_configured",
			"password_configured": mqtt_password != "",
			"username_configured": mqtt_username != "",
		}).Debug("MQTT connection configuration loaded")

		// Some extra options to make sure the connection behaves
		// properly. More information here: github.com/eclipse/paho.mqtt.golang.
		//opts.SetCleanSession(true)
		enableMQTTConnectionDiagnostics(opts, mqttBrokers)
		opts.SetCleanSession(false)
		opts.SetResumeSubs(true)
		opts.SetStore(mqtt.NewMemoryStore())
		opts.SetConnectRetry(true)
		opts.SetAutoReconnect(true)
		opts.SetConnectRetryInterval(5 * time.Second)
		opts.SetMaxReconnectInterval(1 * time.Minute)
		opts.SetKeepAlive(30 * time.Second)
		opts.SetPingTimeout(10 * time.Second)
		opts.SetWriteTimeout(10 * time.Second)
		opts.SetOrderMatters(false)
		opts.SetConnectTimeout(30 * time.Second)
		opts.SetConnectionLostHandler(func(client mqtt.Client, err error) {
			entry := log.WithFields(log.Fields{
				"component": "routers/mqtt",
				"event":     "connection_lost",
			})
			if err != nil {
				entry = entry.WithError(err)
			}
			entry.Error("MQTT connection lost")
		})
		opts.SetReconnectingHandler(func(client mqtt.Client, options *mqtt.ClientOptions) {
			log.WithFields(log.Fields{
				"component": "routers/mqtt",
				"event":     "reconnecting",
			}).Warn("Reconnecting to MQTT broker")
		})
		opts.SetOnConnectHandler(func(c mqtt.Client) {
			log.WithFields(log.Fields{
				"component": "routers/mqtt",
				"event":     "session_online",
			}).Info("MQTT session is online")
		})

		rand.Seed(time.Now().UnixNano())
		random := rand.Intn(100)
		mqttClientID := config.Key + strconv.Itoa(random) // this random int is to avoid conflicts.

		// This is a worked-around.
		// current S3 (Kerberos Hub SAAS) is using a secured MQTT, where the client id,
		// should match the kerberos hub key.
		if config.Cloud == "s3" {
			mqttClientID = config.Key
		}

		opts.SetClientID(mqttClientID)
		log.WithFields(log.Fields{
			"component":            "routers/mqtt",
			"event":                "client_configured",
			"randomized_client_id": config.Cloud != "s3",
		}).Debug("MQTT client configured")
		rand.Seed(time.Now().UnixNano())

		opts.OnConnect = func(c mqtt.Client) {
			// We managed to connect to the MQTT broker, hurray!
			log.WithFields(log.Fields{
				"component": "routers/mqtt",
				"event":     "connected",
			}).Info("MQTT broker connected")
			log.WithFields(log.Fields{
				"broker_configured": len(mqttBrokers) > 0,
				"component":         "routers/mqtt",
				"event":             "connection_details",
			}).Debug("MQTT connection details")

			// Create a susbcription for listen and reply
			MQTTListenerHandler(c, hubKey, configDirectory, configuration, communication)
		}
		mqc := mqtt.NewClient(opts)
		if token := mqc.Connect(); token.WaitTimeout(30 * time.Second) {
			if token.Error() != nil {
				log.WithError(token.Error()).WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "initial_connection_failed",
				}).Error("Failed to establish initial MQTT connection")
			} else {
				log.WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "initial_connection_established",
				}).Info("Initial MQTT connection established")
			}
		} else {
			log.WithFields(log.Fields{
				"component":  "routers/mqtt",
				"event":      "initial_connection_timeout",
				"timeout_ms": (30 * time.Second).Milliseconds(),
			}).Warn("Initial MQTT connection is still retrying")
		}
		return mqc
	}

	return nil
}

// recentHDSessions tracks recently-seen WebRTC viewer session IDs so we can
// dedupe duplicate request-hd-stream messages without relying on the broker's
// (and the viewer's) wall clock. The viewer's offer-republish loop can fire
// the same request several times for the same session_id while waiting for an
// answer; the broker can also redeliver a message after a reconnect with
// CleanSession=false. In both cases we want to handle the session exactly
// once.
//
// Entries expire after recentHDSessionTTL. The map is small (one entry per
// active viewer over the TTL window) so a periodic sweep is sufficient.
const recentHDSessionTTL = 60 * time.Second

var (
	recentHDSessionsMu sync.Mutex
	recentHDSessions   = make(map[string]time.Time)
)

// markHDSessionSeen returns true if this session_id was already processed
// within the TTL window (i.e. this message should be treated as a duplicate).
// It also opportunistically prunes expired entries.
func markHDSessionSeen(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	recentHDSessionsMu.Lock()
	defer recentHDSessionsMu.Unlock()
	now := time.Now()
	// Lazy GC — cheap given the expected map size.
	for k, t := range recentHDSessions {
		if now.Sub(t) > recentHDSessionTTL {
			delete(recentHDSessions, k)
		}
	}
	if _, exists := recentHDSessions[sessionID]; exists {
		return true
	}
	recentHDSessions[sessionID] = now
	return false
}

func MQTTListenerHandler(mqttClient mqtt.Client, hubKey string, configDirectory string, configuration *models.Configuration, communication *models.Communication) {
	if hubKey == "" {
		log.Info("routers.mqtt.main.MQTTListenerHandler(): no hub key provided, not subscribing to kerberos/hub/{hubkey}")
	} else {
		// Tell open Hub pages when a pause ends by itself.
		communication.RecordingState.OnExpire(func() {
			acknowledgeUpdateState(mqttClient, hubKey, "", nil, configuration, communication)
		})

		agentListener := fmt.Sprintf("kerberos/agent/%s", hubKey)
		token := mqttClient.Subscribe(agentListener, 1, func(c mqtt.Client, msg mqtt.Message) {

			// Decode the message, we are expecting following format.
			// {
			//   mid: string, "unique id for the message"
			//	 timestamp: int64, "unix timestamp when the message was generated"
			//   encrypted: boolean,
			//	 fingerprint: string, "fingerprint of the message to validate authenticity"
			//	 payload: Payload, "a json object which might be encrypted"
			// }

			var message models.Message
			json.Unmarshal(msg.Payload(), &message)

			// We will receive all messages from our hub, so we'll need to filter to the relevant device.
			if message.Mid != "" && message.Timestamp != 0 && message.DeviceId == configuration.Config.Key {
				var payload models.Payload
				remoteAuthenticated := false

				// Messages might be hidden, if so we'll need to decrypt them using the Kerberos Hub private key.
				if message.Hidden && configuration.Config.HubEncryption == "true" {
					hiddenValue := message.Payload.HiddenValue
					if len(hiddenValue) > 0 {
						privateKey := configuration.Config.HubPrivateKey
						if privateKey != "" {
							data, err := base64.StdEncoding.DecodeString(hiddenValue)
							if err != nil {
								return
							}
							visibleValue, err := encryption.AesDecrypt(data, privateKey)
							if err != nil {
								log.Error("routers.mqtt.main.MQTTListenerHandler(): error decrypting message: " + err.Error())
								return
							}
							if err := json.Unmarshal(visibleValue, &payload); err == nil {
								message.Payload = payload
								remoteAuthenticated = true
							}
						} else {
							log.Error("routers.mqtt.main.MQTTListenerHandler(): error decrypting message, no private key provided.")
						}
					}
				}

				// Messages might be end-to-end encrypted, if so we'll need to decrypt them,
				// using our own keys.
				if message.Encrypted && configuration.Config.Encryption != nil && configuration.Config.Encryption.Enabled == "true" {
					encryptedValue := message.Payload.EncryptedValue
					if len(encryptedValue) > 0 {
						symmetricKey := configuration.Config.Encryption.SymmetricKey
						privateKey := configuration.Config.Encryption.PrivateKey
						r := strings.NewReader(privateKey)
						pemBytes, _ := ioutil.ReadAll(r)
						block, _ := pem.Decode(pemBytes)
						if block == nil {
							log.Error("routers.mqtt.main.MQTTListenerHandler(): error decoding PEM block containing private key")
							return
						} else {
							// Parse private key
							b := block.Bytes
							key, err := x509.ParsePKCS8PrivateKey(b)
							if err != nil {
								log.Error("routers.mqtt.main.MQTTListenerHandler(): error parsing private key: " + err.Error())
								return
							} else {
								// Conver key to *rsa.PrivateKey
								rsaKey, _ := key.(*rsa.PrivateKey)

								// Get encrypted key from message, delimited by :::
								encryptedKey := strings.Split(encryptedValue, ":::")[0]   // encrypted with RSA
								encryptedValue := strings.Split(encryptedValue, ":::")[1] // encrypted with AES
								// Convert encrypted value to []byte
								decryptedKey, err := encryption.DecryptWithPrivateKey(encryptedKey, rsaKey)
								if decryptedKey != nil {
									if string(decryptedKey) == symmetricKey {
										// Decrypt value with decryptedKey
										data, err := base64.StdEncoding.DecodeString(encryptedValue)
										if err != nil {
											return
										}
										decryptedValue, err := encryption.AesDecrypt(data, string(decryptedKey))
										if err != nil {
											log.Error("routers.mqtt.main.MQTTListenerHandler(): error decrypting message: " + err.Error())
											return
										}
										if err := json.Unmarshal(decryptedValue, &payload); err == nil {
											remoteAuthenticated = true
										}
									} else {
										log.Error("routers.mqtt.main.MQTTListenerHandler(): error decrypting message, assymetric keys do not match.")
										return
									}
								} else if err != nil {
									log.Error("routers.mqtt.main.MQTTListenerHandler(): error decrypting message: " + err.Error())
									return
								}
							}
						}
					}
				} else {
					payload = message.Payload
				}

				// We'll find out which message we received, and act accordingly.
				log.WithFields(log.Fields{
					"action":    payload.Action,
					"component": "routers/mqtt",
					"event":     "message_received",
				}).Debug("MQTT message received")

				// NOTE: We intentionally do NOT discard request-hd-stream /
				// receive-hd-candidates messages based on a wall-clock age. The
				// viewer and agent clocks can drift (especially on embedded
				// devices), which previously caused valid requests to be
				// silently dropped and forced the user to refresh the page.
				// Duplicate handling for request-hd-stream is done by session_id
				// inside HandleRequestHDStream (see markHDSessionSeen).

				switch payload.Action {
				case "record":
					go HandleRecording(mqttClient, hubKey, payload, configuration, communication)
				case "update-state":
					go HandleUpdateState(mqttClient, hubKey, message.Mid, payload, configuration, communication)
				case "get-audio-backchannel":
					HandleAudio(mqttClient, hubKey, payload, configuration, communication)
				case "get-ptz-position":
					go HandleGetPTZPosition(mqttClient, hubKey, payload, configuration, communication)
				case "update-ptz-position":
					go HandleUpdatePTZPosition(mqttClient, hubKey, payload, configuration, communication)
				case "navigate-ptz":
					go HandleNavigatePTZ(mqttClient, hubKey, payload, configuration, communication)
				case "request-config":
					go HandleRequestConfig(mqttClient, hubKey, payload, configuration, communication)
				case "verify-stream":
					go HandleVerifyStream(mqttClient, hubKey, payload, configuration, communication)
				case "update-config":
					go HandleUpdateConfig(mqttClient, hubKey, payload, configDirectory, configuration, communication)
				case "request-sd-stream":
					go HandleRequestSDStream(mqttClient, hubKey, payload, configuration, communication)
				case "request-hd-stream":
					go HandleRequestHDStream(mqttClient, hubKey, payload, configuration, communication)
				case "request-hls-stream":
					go HandleRequestHLSStream(mqttClient, hubKey, payload, configuration, communication)
				case "receive-hd-candidates":
					go HandleReceiveHDCandidates(mqttClient, hubKey, payload, configuration, communication)
				case "trigger-relay":
					go HandleTriggerRelay(mqttClient, hubKey, payload, configuration, communication)
				case "remote-session-open":
					go HandleRemoteSessionOpen(mqttClient, hubKey, payload, remoteAuthenticated, configuration)
				case "remote-session-input":
					go HandleRemoteSessionInput(mqttClient, hubKey, payload, remoteAuthenticated, configuration)
				case "remote-session-resize":
					go HandleRemoteSessionResize(payload, remoteAuthenticated)
				case "remote-session-close":
					go HandleRemoteSessionClose(payload, remoteAuthenticated)
				}

			}
		})

		if token.WaitTimeout(10 * time.Second) {
			if token.Error() != nil {
				log.WithError(token.Error()).WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "subscription_failed",
				}).Error("Failed to subscribe to Agent MQTT topic")
			} else {
				log.Info("routers.mqtt.main.MQTTListenerHandler(): subscribed to " + agentListener)
			}
		} else {
			log.Error("routers.mqtt.main.MQTTListenerHandler(): timed out while subscribing to " + agentListener)
		}
	}
}

func HandleRecording(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to RecordPayload
	jsonData, _ := json.Marshal(value)
	var recordPayload models.RecordPayload
	json.Unmarshal(jsonData, &recordPayload)

	timestamp := recordPayload.Timestamp
	if timestamp == 0 {
		timestamp = time.Now().Unix()
	}

	if recordPayload.Recording {
		// Not while a pause is being applied: a start that slips in after the
		// pause ended manual recording would still be on when the pause ends.
		if !communication.RecordingState.UnlessPaused(func() {
			startManualRecording(recordPayload, timestamp, communication)
		}) {
			log.Info("routers.mqtt.main.HandleRecording(): ignoring manual recording, recording is paused.")
		}
	} else {
		// Stop the manual recording; the motion recorder closes the clip once the
		// post-recording window elapses. Clear the heartbeat/start markers too.
		log.Info("routers.mqtt.main.HandleRecording(): manual recording stopped.")
		communication.StopManualRecording()
	}
}

func startManualRecording(recordPayload models.RecordPayload, timestamp int64, communication *models.Communication) {
	now := time.Now().UnixMilli()
	if recordPayload.Heartbeat {
		// Keep-alive from a viewer that supports heartbeats. Only refresh while
		// a manual recording is actually running; if it already auto-stopped
		// (heartbeat timeout / max duration) we IGNORE it so a stray heartbeat
		// can't restart a recording we just ended. Seeing a heartbeat also arms
		// the recorder's heartbeat-timeout auto-stop.
		if communication.IsRecordingManual.IsSet() {
			communication.RecordingManualHeartbeat.Store(now)
			communication.RecordingManualHeartbeatSeen.Set()
			log.Debug("routers.mqtt.main.HandleRecording(): manual recording heartbeat received.")
		} else {
			log.Debug("routers.mqtt.main.HandleRecording(): ignoring heartbeat, no active manual recording.")
		}
	} else {
		// Explicit start from the live view (record button). Start a manual
		// recording and keep it running — the motion recorder honours
		// communication.IsRecordingManual and won't auto-close on the
		// post-recording timeout while it's set. We also inject a motion event
		// so the recording starts immediately, even when nothing is moving.
		communication.RecordingManualHeartbeat.Store(now)
		if communication.IsRecordingManual.SetToIf(false, true) {
			communication.RecordingManualStart.Store(now)
			communication.RecordingManualHeartbeatSeen.UnSet()
			log.Info("routers.mqtt.main.HandleRecording(): manual recording started.")
			if !communication.TrySendMotion(models.MotionDataPartial{Timestamp: timestamp, NumberOfChanges: 100000000}) {
				log.Warn("routers.mqtt.main.HandleRecording(): motion channel full, manual recording start not queued.")
			}
		}
	}
}

// HandleUpdateState pauses or resumes recording and always answers, so Hub never
// has to guess whether a camera stopped recording.
func HandleUpdateState(mqttClient mqtt.Client, hubKey string, mid string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	jsonData, _ := json.Marshal(payload.Value)
	var request models.UpdateStatePayload
	err := json.Unmarshal(jsonData, &request)
	if err != nil {
		err = recordingstate.ErrInvalid
	} else {
		err = communication.RecordingState.Apply(recordingstate.Request{
			DeviceID:     payload.DeviceId,
			IssuedAt:     request.IssuedAt,
			DesiredState: request.DesiredState,
			Until:        request.Until,
			RequestedBy:  request.RequestedBy,
			MAC:          request.MAC,
		}, configuration.Config.Key, configuration.Config.HubPrivateKey, communication.StopManualRecording)
	}
	if err != nil {
		log.WithError(err).WithFields(log.Fields{
			"component": "routers/mqtt",
			"event":     "update_state_refused",
		}).Warn("Refused a request to pause or resume recording")
	}
	acknowledgeUpdateState(mqttClient, hubKey, mid, err, configuration, communication)
}

// acknowledgeUpdateState publishes the current recording state. mid is the
// request it answers, empty when a pause ended by itself.
func acknowledgeUpdateState(mqttClient mqtt.Client, hubKey string, mid string, refused error, configuration *models.Configuration, communication *models.Communication) {
	report := communication.RecordingState.Report(false)
	value := map[string]interface{}{
		"ok":         refused == nil,
		"state":      report.State,
		"agent_time": time.Now().Unix(),
	}
	if mid != "" {
		value["mid"] = mid
	}
	if report.Until != 0 {
		value["until"] = report.Until
	}
	var code recordingstate.Error
	if errors.As(refused, &code) {
		value["error"] = string(code)
	}
	message, err := models.PackageMQTTMessage(configuration, models.Message{
		Payload: models.Payload{
			Action:   "acknowledge-update-state",
			DeviceId: configuration.Config.Key,
			Value:    value,
		},
	})
	if err != nil {
		log.WithError(err).WithFields(log.Fields{
			"component": "routers/mqtt",
			"event":     "update_state_packaging_failed",
		}).Error("Failed to package the recording state message")
		return
	}
	mqttClient.Publish("kerberos/hub/"+hubKey, 2, false, message)
}

func HandleAudio(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to AudioPayload
	jsonData, _ := json.Marshal(value)
	var audioPayload models.AudioPayload
	json.Unmarshal(jsonData, &audioPayload)

	if audioPayload.Timestamp != 0 {
		audioDataPartial := models.AudioDataPartial{
			Timestamp: audioPayload.Timestamp,
			Data:      audioPayload.Data,
		}
		if enqueueLatestAudio(communication.HandleAudio, audioDataPartial) {
			log.Debug("routers.mqtt.main.HandleAudio(): dropped stale audio because the backchannel queue was full")
		}
	}
}

func enqueueLatestAudio(audioChannel chan models.AudioDataPartial, audio models.AudioDataPartial) bool {
	select {
	case audioChannel <- audio:
		return false
	default:
	}

	select {
	case <-audioChannel:
	default:
	}

	select {
	case audioChannel <- audio:
	default:
	}
	return true
}

func HandleGetPTZPosition(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to PTZPositionPayload
	jsonData, _ := json.Marshal(value)
	var positionPayload models.PTZPositionPayload
	json.Unmarshal(jsonData, &positionPayload)

	if positionPayload.Timestamp != 0 {
		// Get Position from device
		pos, err := onvif.GetPositionFromDevice(*configuration)
		if err != nil {
			log.Error("routers.mqtt.main.HandlePTZPosition(): error getting position from device: " + err.Error())
		} else {
			// Needs to wrapped!
			posString := fmt.Sprintf("%f,%f,%f", pos.PanTilt.X, pos.PanTilt.Y, pos.Zoom.X)
			message := models.Message{
				Payload: models.Payload{
					Action:   "ptz-position",
					DeviceId: configuration.Config.Key,
					Value: map[string]interface{}{
						"timestamp": positionPayload.Timestamp,
						"position":  posString,
					},
				},
			}
			payload, err := models.PackageMQTTMessage(configuration, message)
			if err == nil {
				mqttClient.Publish("kerberos/hub/"+hubKey, 2, false, payload)
			} else {
				log.WithError(err).WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "ptz_position_packaging_failed",
				}).Error("Failed to package PTZ position message")
			}
		}
	}
}

func HandleUpdatePTZPosition(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to PTZPositionPayload
	jsonData, _ := json.Marshal(value)
	var onvifAction models.OnvifAction
	json.Unmarshal(jsonData, &onvifAction)

	if onvifAction.Action != "" {
		if communication.CameraConnected.Load() {
			if communication.TrySendONVIF(onvifAction) {
				log.Info("routers.mqtt.main.MQTTListenerHandleONVIF(): Received an action - " + onvifAction.Action)
			} else {
				log.Warn("routers.mqtt.main.MQTTListenerHandleONVIF(): action channel unavailable or full")
			}
		} else {
			log.Info("routers.mqtt.main.MQTTListenerHandleONVIF(): received action, but camera is not connected.")
		}
	}
}

func HandleRequestConfig(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to RequestConfigPayload
	jsonData, _ := json.Marshal(value)
	var configPayload models.RequestConfigPayload
	json.Unmarshal(jsonData, &configPayload)

	if configPayload.Timestamp != 0 {

		// Get Config from the device
		key := configuration.Config.Key
		name := configuration.Config.Name
		if configuration.Config.FriendlyName != "" {
			name = configuration.Config.FriendlyName
		}

		if key != "" && name != "" {

			// Copy the config, as we don't want to share the encryption part.
			deepCopy := configuration.Config

			var configMap map[string]interface{}
			inrec, _ := json.Marshal(deepCopy)
			json.Unmarshal(inrec, &configMap)

			// Unset encryption part.
			delete(configMap, "encryption")

			// Tell the Hub which settings come from environment variables:
			// those are applied again on every start, so the Hub shows them
			// as read-only instead of saving changes that would be undone.
			if envManaged := configService.EnvManagedConfig(); !envManaged.IsEmpty() && configMap != nil {
				configMap["env_managed"] = envManaged
			}

			message := models.Message{
				Payload: models.Payload{
					Action:   "receive-config",
					DeviceId: configuration.Config.Key,
					Value:    configMap,
				},
			}
			payload, err := models.PackageMQTTMessage(configuration, message)
			if err == nil {
				mqttClient.Publish("kerberos/hub/"+hubKey, 2, false, payload)
			} else {
				log.WithError(err).WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "configuration_packaging_failed",
				}).Error("Failed to package configuration message")
			}

		} else {
			log.Info("routers.mqtt.main.HandleRequestConfig(): no config available")
		}

		log.Info("routers.mqtt.main.HandleRequestConfig(): Received a request for the config")
	}
}

// HandleVerifyStream probes an RTSP stream (the one supplied in the request, or
// the currently configured main/sub stream) and reports back whether it can be
// connected to and decoded, along with the discovered codec/resolution/fps.
func HandleVerifyStream(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to VerifyStreamPayload
	jsonData, _ := json.Marshal(value)
	var verifyPayload models.VerifyStreamPayload
	json.Unmarshal(jsonData, &verifyPayload)

	if verifyPayload.Timestamp == 0 {
		return
	}

	stream := verifyPayload.Stream
	if stream != "sub" {
		stream = "main"
	}

	// Resolve which RTSP url to verify: prefer the one supplied in the request
	// (so users can verify unsaved edits), otherwise fall back to the configured
	// stream url for the requested stream type.
	rtspUrl := verifyPayload.RTSP
	if rtspUrl == "" {
		if stream == "sub" {
			rtspUrl = configuration.Config.Capture.IPCamera.SubRTSP
		} else {
			rtspUrl = configuration.Config.Capture.IPCamera.RTSP
		}
	}

	success := false
	errMsg := ""
	width := 0
	height := 0
	codec := ""
	fps := 0.0

	if rtspUrl == "" {
		errMsg = "No RTSP url configured for this stream."
	} else {
		// Probe the stream with a bounded timeout so a dead/unreachable camera
		// can't hang the handler goroutine.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		rtspClient := &capture.Golibrtsp{
			Url:       rtspUrl,
			Transport: configuration.Config.Capture.IPCamera.RTSPTransport,
		}
		errConnect := rtspClient.Connect(ctx, ctx)
		if errConnect != nil {
			errMsg = errConnect.Error()
		} else {
			videoStreams, errStreams := rtspClient.GetVideoStreams()
			if errStreams != nil || len(videoStreams) == 0 {
				errMsg = "Connected, but no decodable video stream was found."
			} else {
				success = true
				vs := videoStreams[0]
				width = vs.Width
				height = vs.Height
				codec = vs.Name
				fps = vs.FPS
			}
		}
		// Always release the connection.
		rtspClient.Close(ctx)
	}

	message := models.Message{
		Payload: models.Payload{
			Action:   "verify-stream-result",
			DeviceId: configuration.Config.Key,
			Value: map[string]interface{}{
				"timestamp": verifyPayload.Timestamp,
				"stream":    stream,
				"success":   success,
				"error":     errMsg,
				"width":     width,
				"height":    height,
				"codec":     codec,
				"fps":       fps,
			},
		},
	}
	packagedPayload, err := models.PackageMQTTMessage(configuration, message)
	if err == nil {
		mqttClient.Publish("kerberos/hub/"+hubKey, 2, false, packagedPayload)
	} else {
		log.WithError(err).WithFields(log.Fields{
			"component": "routers/mqtt",
			"event":     "stream_verification_packaging_failed",
		}).Error("Failed to package stream verification result")
	}
}

func HandleUpdateConfig(mqttClient mqtt.Client, hubKey string, payload models.Payload, configDirectory string, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value

	// Convert map[string]interface{} to UpdateConfigPayload
	jsonData, _ := json.Marshal(value)
	var configPayload models.UpdateConfigPayload
	json.Unmarshal(jsonData, &configPayload)

	if configPayload.Timestamp != 0 {

		config := configPayload.Config

		// Make sure to remove Encryption part, as we don't want to save it.
		config.Encryption = configuration.Config.Encryption

		err := configService.SaveConfig(configDirectory, config, configuration, communication)
		if err == nil {
			log.Info("routers.mqtt.main.HandleUpdateConfig(): Config updated")
			message := models.Message{
				Payload: models.Payload{
					Action:   "acknowledge-update-config",
					DeviceId: configuration.Config.Key,
				},
			}
			payload, err := models.PackageMQTTMessage(configuration, message)
			if err == nil {
				mqttClient.Publish("kerberos/hub/"+hubKey, 2, false, payload)
			} else {
				log.WithError(err).WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "configuration_acknowledgement_packaging_failed",
				}).Error("Failed to package configuration acknowledgement")
			}
		} else {
			log.Info("routers.mqtt.main.HandleUpdateConfig(): Config update failed")
		}
	}
}

func HandleRequestSDStream(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value
	// Convert map[string]interface{} to RequestSDStreamPayload
	jsonData, _ := json.Marshal(value)
	var requestSDStreamPayload models.RequestSDStreamPayload
	json.Unmarshal(jsonData, &requestSDStreamPayload)

	if requestSDStreamPayload.Timestamp != 0 {
		if communication.CameraConnected.Load() {
			// A viewer that opted into the HTTP transport is signalled on a separate
			// channel so the producer ships its frames to hub-api over HTTP instead of
			// publishing them over MQTT. Any other (or absent) transport keeps the
			// legacy MQTT image push, so older frontends behave exactly as before.
			if requestSDStreamPayload.Transport == "http" {
				select {
				case communication.HandleLiveSDHTTP <- time.Now().Unix():
				default:
				}
			} else {
				select {
				case communication.HandleLiveSD <- time.Now().Unix():
				default:
				}
			}
			log.Info("routers.mqtt.main.HandleRequestSDStream(): received request to livestream.")
		} else {
			log.Info("routers.mqtt.main.HandleRequestSDStream(): received request to livestream, but camera is not connected.")
		}
	}
}

// HandleRequestHLSStream is the viewer keepalive for live HLS. Like the SD
// stream it simply signals that a viewer is watching; the agent owns the live
// HLS session, so a single non-zero timestamp on the channel keeps the segment
// pipeline alive (see cloud.HandleLiveStreamHLS). Viewers republish this
// periodically; when the keepalives stop, the agent tears the session down.
func HandleRequestHLSStream(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value
	jsonData, _ := json.Marshal(value)
	var requestHLSStreamPayload models.RequestHLSStreamPayload
	json.Unmarshal(jsonData, &requestHLSStreamPayload)

	if requestHLSStreamPayload.Timestamp != 0 {
		if communication.CameraConnected.Load() {
			// Forward the requested quality ("auto"|"high"|"low"; empty => auto) so
			// the producer can switch the live session between the main and sub
			// stream on demand. The send doubles as the viewer keepalive.
			select {
			case communication.HandleLiveHLS <- requestHLSStreamPayload.Quality:
			default:
			}
			log.Info("routers.mqtt.main.HandleRequestHLSStream(): received request to livestream over HLS.")
		} else {
			log.Info("routers.mqtt.main.HandleRequestHLSStream(): received request to livestream over HLS, but camera is not connected.")
		}
	}
}

func HandleRequestHDStream(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value
	// Convert map[string]interface{} to RequestHDStreamPayload
	jsonData, _ := json.Marshal(value)
	var requestHDStreamPayload models.RequestHDStreamPayload
	json.Unmarshal(jsonData, &requestHDStreamPayload)

	if requestHDStreamPayload.Timestamp != 0 {
		if communication.CameraConnected.Load() {
			// Dedupe by session_id: the viewer republishes its offer while
			// waiting for an answer (and the broker may redeliver), and we
			// don't want to spawn multiple peer connections for the same
			// browser session.
			if markHDSessionSeen(requestHDStreamPayload.SessionID) {
				log.WithFields(log.Fields{
					"component":  "routers/mqtt",
					"event":      "duplicate_hd_stream_request",
					"session_id": requestHDStreamPayload.SessionID,
				}).Debug("Ignoring duplicate HD stream request")
				return
			}
			// Set the Hub key, so we can send back the answer.
			requestHDStreamPayload.HubKey = hubKey
			if !communication.TrySendLiveHDHandshake(models.LiveHDHandshake{
				Payload: requestHDStreamPayload,
			}) {
				log.Error("routers.mqtt.main.HandleRequestHDStream(): handshake channel unavailable or full, dropping request")
				return
			}
			log.Info("routers.mqtt.main.HandleRequestHDStream(): received request to setup webrtc.")
		} else {
			log.Info("routers.mqtt.main.HandleRequestHDStream(): received request to setup webrtc, but camera is not connected.")
		}
	}
}

func HandleReceiveHDCandidates(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value
	// Convert map[string]interface{} to ReceiveHDCandidatesPayload
	jsonData, _ := json.Marshal(value)
	var receiveHDCandidatesPayload models.ReceiveHDCandidatesPayload
	json.Unmarshal(jsonData, &receiveHDCandidatesPayload)

	if receiveHDCandidatesPayload.Timestamp != 0 {
		if communication.CameraConnected.Load() {
			// Register candidate channel
			key := configuration.Config.Key + "/" + receiveHDCandidatesPayload.SessionID
			go webrtc.RegisterCandidates(key, receiveHDCandidatesPayload)
		} else {
			log.Info("routers.mqtt.main.HandleReceiveHDCandidates(): received candidate, but camera is not connected.")
		}
	}
}

func HandleNavigatePTZ(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value
	jsonData, _ := json.Marshal(value)
	var navigatePTZPayload models.NavigatePTZPayload
	json.Unmarshal(jsonData, &navigatePTZPayload)

	if navigatePTZPayload.Timestamp != 0 {
		if communication.CameraConnected.Load() {
			action := navigatePTZPayload.Action
			var onvifAction models.OnvifAction
			json.Unmarshal([]byte(action), &onvifAction)
			if communication.TrySendONVIF(onvifAction) {
				log.Info("routers.mqtt.main.HandleNavigatePTZ(): Received an action - " + onvifAction.Action)
			} else {
				log.Warn("routers.mqtt.main.HandleNavigatePTZ(): action channel unavailable or full")
			}
		} else {
			log.Info("routers.mqtt.main.HandleNavigatePTZ(): received action, but camera is not connected.")
		}
	}
}

func HandleTriggerRelay(mqttClient mqtt.Client, hubKey string, payload models.Payload, configuration *models.Configuration, communication *models.Communication) {
	value := payload.Value
	jsonData, _ := json.Marshal(value)
	var triggerRelayPayload models.TriggerRelay
	json.Unmarshal(jsonData, &triggerRelayPayload)

	if triggerRelayPayload.Timestamp != 0 {
		if communication.CameraConnected.Load() {
			// Get token (name of relay)
			token := triggerRelayPayload.Token
			// Connect to Onvif device
			cameraConfiguration := configuration.Config.Capture.IPCamera
			device, _, err := onvif.ConnectToOnvifDevice(&cameraConfiguration)
			if err == nil {
				// Trigger relay output
				err := onvif.TriggerRelayOutput(device, token)
				if err != nil {
					log.WithError(err).WithFields(log.Fields{
						"component": "routers/mqtt",
						"event":     "relay_output_failed",
					}).Error("Failed to trigger relay output")
				} else {
					log.WithFields(log.Fields{
						"component": "routers/mqtt",
						"event":     "relay_output_triggered",
					}).Info("Relay output triggered")
				}
			} else {
				log.WithError(err).WithFields(log.Fields{
					"component": "routers/mqtt",
					"event":     "relay_device_connection_failed",
				}).Error("Failed to connect to relay device")
			}

		} else {
			log.Info("routers.mqtt.main.HandleTriggerRelay(): received trigger, but camera is not connected.")
		}
	}
}

func DisconnectMQTT(mqttClient mqtt.Client, config *models.Config) {
	if mqttClient != nil {
		// Cleanup all subscriptions
		// New methods
		mqttClient.Unsubscribe("kerberos/agent/" + PREV_HubKey)
		mqttClient.Disconnect(1000)
		mqttClient = nil
		log.Info("routers.mqtt.main.DisconnectMQTT(): MQTT client disconnected.")
	}
}
