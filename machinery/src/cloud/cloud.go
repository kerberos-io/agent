package cloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/dromara/carbon/v2"
	"github.com/elastic/go-sysinfo"
	"github.com/gin-gonic/gin"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"net/http"
	"strconv"
	"time"

	"github.com/kerberos-io/agent/machinery/src/capture"
	"github.com/kerberos-io/agent/machinery/src/cloud/livesnapshot"
	"github.com/kerberos-io/agent/machinery/src/encryption"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/onvif"
	"github.com/kerberos-io/agent/machinery/src/packets"
	"github.com/kerberos-io/agent/machinery/src/recordingstate"
	"github.com/kerberos-io/agent/machinery/src/utils"
	"github.com/kerberos-io/agent/machinery/src/webrtc"
	goonvif "github.com/kerberos-io/onvif"
	log "github.com/sirupsen/logrus"
)

func PendingUpload(configDirectory string) {
	ff, err := utils.ReadDirectory(configDirectory + "/data/cloud/")
	if err == nil {
		for _, f := range ff {
			log.Info(f.Name())
		}
	}
}

func HandleUpload(configDirectory string, configuration *models.Configuration, communication *models.Communication) {

	log.Debug("HandleUpload: started")

	config := configuration.Config
	watchDirectory := configDirectory + "/data/cloud/"

	if config.Offline == "true" {
		log.Debug("HandleUpload: stopping as Offline is enabled.")
	} else {

		// Half a second delay between two uploads
		delay := 500 * time.Millisecond

		// Kerberos Hub answers 429 + Retry-After when the organisation reached
		// its upload limit; uploads to Hub then pause until that time. A
		// (re)started loop, e.g. after a reconfiguration, tries again at once.
		uploadsToHub := config.Cloud == "s3" || config.Cloud == "kerberoshub"
		hubUploadPause.Reset()

	loop:
		for {
			wait := 2 * time.Second
			if uploadsToHub {
				if remaining := hubUploadPause.Remaining(); remaining > wait {
					wait = remaining
				}
			}

			// This will check if we need to stop the thread,
			// because of a reconfiguration.
			select {
			case <-communication.HandleUpload:
				break loop
			case <-time.After(wait):
			}

			ff, err := utils.ReadDirectory(watchDirectory)
			if err != nil {
				log.Error("HandleUpload: " + err.Error())
			} else {
				for _, f := range ff {

					// This will check if we need to stop the thread,
					// because of a reconfiguration.
					select {
					case <-communication.HandleUpload:
						break loop
					default:
					}

					markerFileName := f.Name()
					fileName := models.RecordingFileNameFromUploadMarker(markerFileName)
					uploaded := false
					configured := false
					err = nil
					if config.Cloud == "s3" || config.Cloud == "kerberoshub" {
						uploaded, configured, err = UploadKerberosHub(configuration, fileName)
					} else if config.Cloud == "kstorage" || config.Cloud == "kerberosvault" {
						uploaded, configured, err = UploadKerberosVault(configuration, fileName)
					} else if config.Cloud == "dropbox" {
						uploaded, configured, err = UploadDropbox(configuration, fileName)
					} else if config.Cloud == "gdrive" {
						// Todo: implement gdrive upload
					} else if config.Cloud == "onedrive" {
						// Todo: implement onedrive upload
					} else if config.Cloud == "s3compatible" {
						uploaded, configured, err = UploadS3Compatible(configuration, fileName)
					} else if config.Cloud == "webdav" {
						// Todo: implement webdav upload
					} else if config.Cloud == "ftp" {
						// Todo: implement ftp upload
					} else if config.Cloud == "sftp" {
						// Todo: implement sftp upload
					} else if config.Cloud == "aws" {
						// Todo: need to be updated, was previously used for hub.
						uploaded, configured, err = UploadS3(configuration, fileName)
					} else if config.Cloud == "azure" {
						// Todo: implement azure upload
					} else if config.Cloud == "google" {
						// Todo: implement google upload
					}
					// And so on... (have a look here -> https://github.com/kerberos-io/agent/issues/95)

					// Check if the file is uploaded, if so, remove it.
					if uploaded {
						delay = 500 * time.Millisecond // reset
						err := os.Remove(watchDirectory + markerFileName)
						if err != nil {
							log.Error("HandleUpload: " + err.Error())
						}

						// Check if we need to remove the original recording
						// removeAfterUpload is set to false by default
						if config.RemoveAfterUpload != "false" {
							err := utils.RemoveRecording(configDirectory+"/data/recordings", fileName)
							if err != nil {
								log.Error("HandleUpload: " + err.Error())
							}
						}
					} else if !configured {
						err := os.Remove(watchDirectory + markerFileName)
						if err != nil {
							log.Error("HandleUpload: " + err.Error())
						}
					} else {
						delay = 5 * time.Second // slow down
						if err != nil {
							log.Error("HandleUpload: " + err.Error())
						}
					}

					if uploadsToHub && hubUploadPause.Remaining() > 0 {
						// Paused: leave this and the following recordings queued
						// on disk; the outer loop waits until the pause ends.
						break
					}

					time.Sleep(delay)
				}
			}
		}
	}

	log.Debug("HandleUpload: finished")
}

func GetSystemInfo() (models.System, error) {
	var usedMem uint64 = 0
	var totalMem uint64 = 0
	var freeMem uint64 = 0

	var processUsedMem uint64 = 0

	architecture := ""
	cpuId := ""
	KernelVersion := ""
	agentVersion := ""
	var MACs []string
	var IPs []string
	hostname := ""
	bootTime := time.Time{}

	// Read agent version
	version, err := os.Open("./version")
	agentVersion = "unknown"
	if err == nil {
		defer version.Close()
		agentVersionBytes, err := io.ReadAll(version)
		agentVersion = string(agentVersionBytes)
		if err != nil {
			log.Error(err.Error())
		}
	}

	host, err := sysinfo.Host()
	if err == nil {
		cpuId = host.Info().UniqueID
		architecture = host.Info().Architecture
		KernelVersion = host.Info().KernelVersion
		MACs = host.Info().MACs
		IPs = host.Info().IPs
		hostname = host.Info().Hostname
		bootTime = host.Info().BootTime
		memory, err := host.Memory()
		if err == nil {
			usedMem = memory.Used
			totalMem = memory.Total
			freeMem = memory.Free
		}
	}

	process, err := sysinfo.Self()
	if err == nil {
		memInfo, err := process.Memory()
		if err == nil {
			processUsedMem = memInfo.Resident
		}
	}

	system := models.System{
		Hostname:          hostname,
		CPUId:             cpuId,
		KernelVersion:     KernelVersion,
		Version:           agentVersion,
		MACs:              MACs,
		IPs:               IPs,
		BootTime:          uint64(bootTime.Unix()),
		Architecture:      architecture,
		UsedMemory:        usedMem,
		TotalMemory:       totalMem,
		FreeMemory:        freeMem,
		ProcessUsedMemory: processUsedMem,
	}

	return system, nil
}

// rawJSONOrEmptyArray returns pre-marshalled JSON bytes as a json.RawMessage.
// When the input is empty it falls back to an empty JSON array so the
// surrounding payload always stays valid JSON.
func rawJSONOrEmptyArray(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("[]")
	}
	return json.RawMessage(b)
}

const heartbeatResponseBodyLogLimit = 4 * 1024

func readHeartbeatResponseBody(response *http.Response) (string, bool, error) {
	if response == nil || response.Body == nil {
		return "", false, nil
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, heartbeatResponseBodyLogLimit+1))
	if err != nil {
		return "", false, err
	}

	truncated := len(body) > heartbeatResponseBodyLogLimit
	if truncated {
		body = body[:heartbeatResponseBodyLogLimit]
	}

	return strings.TrimSpace(string(body)), truncated, nil
}

func heartbeatFailureLogFields(response *http.Response, responseBody string, responseBodyTruncated bool, elapsed time.Duration) log.Fields {
	fields := log.Fields{
		"component":               "cloud",
		"duration_ms":             elapsed.Milliseconds(),
		"event":                   "heartbeat_failed",
		"response_body_bytes":     len(responseBody),
		"response_body_truncated": responseBodyTruncated,
	}
	if response != nil {
		fields["status_code"] = response.StatusCode
	}
	return fields
}

var (
	heartbeatConnectToONVIFDevice           = onvif.ConnectToOnvifDevice
	heartbeatCreatePullPointSubscription    = onvif.CreatePullPointSubscription
	heartbeatGetDigitalInputs               = onvif.GetDigitalInputs
	heartbeatGetEventMessages               = onvif.GetEventMessages
	heartbeatGetPresetsFromDevice           = onvif.GetPresetsFromDevice
	heartbeatGetPTZConfigurationsFromDevice = onvif.GetPTZConfigurationsFromDevice
	heartbeatGetPTZFunctionsFromDevice      = onvif.GetPTZFunctionsFromDevice
	heartbeatGetRelayOutputs                = onvif.GetRelayOutputs
	heartbeatUnsubscribePullPoint           = onvif.UnsubscribePullPoint
)

type heartbeatONVIFPayload struct {
	enabled     string
	zoom        string
	panTilt     string
	presets     string
	presetsList []byte
	eventsList  []byte
}

func defaultHeartbeatONVIFPayload() heartbeatONVIFPayload {
	return heartbeatONVIFPayload{
		enabled:     "false",
		zoom:        "false",
		panTilt:     "false",
		presets:     "false",
		presetsList: []byte("[]"),
		eventsList:  []byte("[]"),
	}
}

type heartbeatONVIFState struct {
	cameraConfiguration models.IPCamera
	cameraKey           string
	device              *goonvif.Device
	loopPullPoint       string
	staticLoaded        bool
	staticPayload       heartbeatONVIFPayload
}

func newHeartbeatONVIFState() *heartbeatONVIFState {
	state := &heartbeatONVIFState{}
	state.reset(models.IPCamera{})
	return state
}

func heartbeatONVIFCameraKey(camera models.IPCamera) string {
	return strings.Join([]string{
		camera.ONVIFXAddr,
		camera.ONVIFUsername,
		camera.ONVIFPassword,
		strconv.Itoa(camera.ONVIFChannel),
	}, "\x00")
}

func (state *heartbeatONVIFState) reset(camera models.IPCamera) {
	state.cameraConfiguration = camera
	state.cameraKey = heartbeatONVIFCameraKey(camera)
	state.device = nil
	state.loopPullPoint = ""
	state.staticLoaded = false
	state.staticPayload = defaultHeartbeatONVIFPayload()
}

func (state *heartbeatONVIFState) releaseLoopPullPoint() {
	if state.loopPullPoint != "" && state.device != nil {
		_ = heartbeatUnsubscribePullPoint(state.device, state.loopPullPoint)
	}
	state.loopPullPoint = ""
}

func (state *heartbeatONVIFState) prepare(camera models.IPCamera) {
	cameraKey := heartbeatONVIFCameraKey(camera)
	if state.cameraKey != cameraKey {
		state.releaseLoopPullPoint()
		state.reset(camera)
		return
	}
	state.cameraConfiguration = camera
	if camera.ONVIFXAddr == "" {
		state.releaseLoopPullPoint()
		state.reset(camera)
	}
}

func (state *heartbeatONVIFState) invalidateCachedConnection() {
	state.releaseLoopPullPoint()
	state.device = nil
	state.staticLoaded = false
	state.staticPayload = defaultHeartbeatONVIFPayload()
}

func (state *heartbeatONVIFState) markDisconnected() heartbeatONVIFPayload {
	state.invalidateCachedConnection()
	return defaultHeartbeatONVIFPayload()
}

func (state *heartbeatONVIFState) staticSnapshot() heartbeatONVIFPayload {
	payload := state.staticPayload
	if len(payload.presetsList) == 0 {
		payload.presetsList = []byte("[]")
	}
	payload.eventsList = []byte("[]")
	return payload
}

func marshalHeartbeatONVIFEvents(events []onvif.ONVIFEvents) []byte {
	eventsList, err := json.Marshal(events)
	if err != nil {
		log.Error("cloud.HandleHeartBeat(): error while marshalling events: " + err.Error())
		return []byte("[]")
	}
	return eventsList
}

func (state *heartbeatONVIFState) connect(camera models.IPCamera) (*goonvif.Device, error) {
	if state.device != nil {
		return state.device, nil
	}

	device, _, err := heartbeatConnectToONVIFDevice(&camera)
	if err != nil {
		log.Error("cloud.HandleHeartBeat(): error while connecting to ONVIF device: " + err.Error())
		state.invalidateCachedConnection()
		return nil, err
	}

	state.device = device
	return device, nil
}

func (state *heartbeatONVIFState) refreshStaticPayload(device *goonvif.Device) heartbeatONVIFPayload {
	payload := defaultHeartbeatONVIFPayload()
	payload.enabled = "true"
	staticComplete := true

	configurations, err := heartbeatGetPTZConfigurationsFromDevice(device)
	if err == nil {
		_, canZoom, canPanTilt := heartbeatGetPTZFunctionsFromDevice(configurations)
		if canZoom {
			payload.zoom = "true"
		}
		if canPanTilt {
			payload.panTilt = "true"
		}

		presets, err := heartbeatGetPresetsFromDevice(device, state.cameraConfiguration.ONVIFChannel)
		if err == nil && len(presets) > 0 {
			payload.presets = "true"
			presetsList, marshalErr := json.Marshal(presets)
			if marshalErr != nil {
				log.Error("cloud.HandleHeartBeat(): error while marshalling presets: " + marshalErr.Error())
				staticComplete = false
			} else {
				payload.presetsList = presetsList
			}
		} else {
			if err != nil {
				log.Debug("cloud.HandleHeartBeat(): error while getting presets: " + err.Error())
				staticComplete = false
			} else {
				log.Debug("cloud.HandleHeartBeat(): no presets found.")
			}
		}
	} else {
		log.Debug("cloud.HandleHeartBeat(): error while getting PTZ configurations: " + err.Error())
		staticComplete = false
	}

	state.staticPayload = payload
	state.staticLoaded = staticComplete
	return payload
}

func (state *heartbeatONVIFState) createLoopPullPoint(device *goonvif.Device) error {
	pullPointAddress, err := heartbeatCreatePullPointSubscription(device)
	if err != nil {
		log.Error("cloud.HandleHeartBeat(): error while creating pull point subscription: " + err.Error())
		return err
	}
	if state.loopPullPoint != "" && state.loopPullPoint != pullPointAddress {
		state.releaseLoopPullPoint()
	}
	state.loopPullPoint = pullPointAddress
	return nil
}

func (state *heartbeatONVIFState) fetchInitialStateEvents(device *goonvif.Device) ([]byte, bool, bool, error) {
	pullPointAddressInitialState, err := heartbeatCreatePullPointSubscription(device)
	if err != nil {
		log.Error("cloud.HandleHeartBeat(): error while creating pull point subscription: " + err.Error())
		return []byte("[]"), false, false, err
	}
	if pullPointAddressInitialState == "" {
		return []byte("[]"), false, false, nil
	}

	log.Debug("cloud.HandleHeartBeat(): Fetching events from pullPointAddressInitialState")
	events, err := heartbeatGetEventMessages(device, pullPointAddressInitialState)
	log.Debug("cloud.HandleHeartBeat(): Completed fetching events from pullPointAddressInitialState")
	if err != nil {
		log.Error("cloud.HandleHeartBeat(): error while getting events: " + err.Error())
		_ = heartbeatUnsubscribePullPoint(device, pullPointAddressInitialState)
		return []byte("[]"), true, false, err
	}

	eventsList := []byte("[]")
	if len(events) > 0 {
		eventsList = marshalHeartbeatONVIFEvents(events)
	} else {
		log.Debug("cloud.HandleHeartBeat(): no events found.")
	}

	_ = heartbeatUnsubscribePullPoint(device, pullPointAddressInitialState)
	return eventsList, true, true, nil
}

func (state *heartbeatONVIFState) fallbackEvents(device *goonvif.Device) []byte {
	var events []onvif.ONVIFEvents

	outputs, err := heartbeatGetRelayOutputs(device)
	if err != nil {
		log.Debug("cloud.HandleHeartBeat(): error while getting relay outputs: " + err.Error())
	} else {
		for _, output := range outputs.RelayOutputs {
			events = append(events, onvif.ONVIFEvents{
				Key:       string(output.Token),
				Value:     "false",
				Type:      "output",
				Timestamp: time.Now().Unix(),
			})
		}
	}

	inputs, err := heartbeatGetDigitalInputs(device)
	if err != nil {
		log.Debug("cloud.HandleHeartBeat(): error while getting digital inputs: " + err.Error())
	} else {
		for _, input := range inputs.DigitalInputs {
			events = append(events, onvif.ONVIFEvents{
				Key:       string(input.Token),
				Value:     "false",
				Type:      "input",
				Timestamp: time.Now().Unix(),
			})
		}
	}

	return marshalHeartbeatONVIFEvents(events)
}

func (state *heartbeatONVIFState) fetchEvents(device *goonvif.Device) ([]byte, bool) {
	onvifEventsList, initialStateSubscriptionCreated, _, _ := state.fetchInitialStateEvents(device)
	operationFailed := false

	if state.loopPullPoint != "" {
		log.Debug("cloud.HandleHeartBeat(): Fetching events from pullPointAddressLoopState")
		events, err := heartbeatGetEventMessages(device, state.loopPullPoint)
		log.Debug("cloud.HandleHeartBeat(): Completed fetching events from pullPointAddressLoopState")
		if err == nil && len(events) > 0 {
			onvifEventsList = marshalHeartbeatONVIFEvents(events)
		} else if err != nil {
			log.Error("cloud.HandleHeartBeat(): error while getting events: " + err.Error())
			operationFailed = true
		} else {
			log.Debug("cloud.HandleHeartBeat(): no events found.")
		}
	} else {
		log.Debug("cloud.HandleHeartBeat(): no pull point address found.")
		if err := state.createLoopPullPoint(device); err != nil {
			operationFailed = true
		}
	}

	// Fall back to querying the relay outputs and digital inputs directly when
	// no subscription could be created, and also when the subscriptions
	// produced no I/O events: some devices accept the subscription but reject
	// the pulls, or never publish the initial I/O state.
	noSubscription := !initialStateSubscriptionCreated && state.loopPullPoint == ""
	if noSubscription || heartbeatEventsListEmpty(onvifEventsList) {
		return state.fallbackEvents(device), operationFailed
	}

	return onvifEventsList, operationFailed
}

func heartbeatEventsListEmpty(eventsList []byte) bool {
	trimmed := strings.TrimSpace(string(eventsList))
	return trimmed == "" || trimmed == "[]" || trimmed == "null"
}

func getHeartbeatONVIFPayload(camera models.IPCamera, state *heartbeatONVIFState) heartbeatONVIFPayload {
	if state == nil {
		state = newHeartbeatONVIFState()
	}

	state.prepare(camera)

	if camera.ONVIFXAddr == "" {
		return defaultHeartbeatONVIFPayload()
	}

	device, err := state.connect(camera)
	if err != nil {
		return state.markDisconnected()
	}

	var payload heartbeatONVIFPayload
	if !state.staticLoaded {
		payload = state.refreshStaticPayload(device)
	} else {
		payload = state.staticSnapshot()
	}

	eventsList, operationFailed := state.fetchEvents(device)
	payload.eventsList = eventsList
	if operationFailed {
		state.invalidateCachedConnection()
	}
	return payload
}

func (state *heartbeatONVIFState) unsubscribeLoopPullPoint() {
	if state == nil || state.loopPullPoint == "" || state.cameraConfiguration.ONVIFXAddr == "" {
		return
	}
	state.releaseLoopPullPoint()
}

func HandleHeartBeat(configuration *models.Configuration, communication *models.Communication, uptimeStart time.Time) {
	log.Debug("cloud.HandleHeartBeat(): started")

	// Bound every heartbeat POST so a stalled connection (e.g. a saturated uplink
	// or an unresponsive Hub/Vault) fails fast on this cycle instead of blocking
	// the whole heartbeat loop indefinitely. A hung POST would otherwise stop all
	// further heartbeats, and Hub marks a camera offline once its last heartbeat is
	// older than 180s even while capture is healthy.
	const heartbeatHTTPTimeout = 30 * time.Second
	var client *http.Client
	if os.Getenv("AGENT_TLS_INSECURE") == "true" {
		tr := &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
		client = &http.Client{Transport: tr, Timeout: heartbeatHTTPTimeout}
	} else {
		client = &http.Client{Timeout: heartbeatHTTPTimeout}
	}

	kerberosAgentVersion := utils.VERSION
	onvifState := newHeartbeatONVIFState()

loop:
	for {
		// Configuration migh have changed, so we will reload it.
		config := configuration.Config

		// We'll check ONVIF capabilitites anyhow.. Verify if we have PTZ, presets and inputs/outputs.
		// For the inputs we will keep track of a the inputs and outputs state.
		onvifEnabled := "false"
		onvifZoom := "false"
		onvifPanTilt := "false"
		onvifPresets := "false"
		onvifPresetsList := []byte("[]")
		onvifEventsList := []byte("[]")
		if config.Capture.IPCamera.ONVIFXAddr != "" {
			payload := getHeartbeatONVIFPayload(config.Capture.IPCamera, onvifState)
			onvifEnabled = payload.enabled
			onvifZoom = payload.zoom
			onvifPanTilt = payload.panTilt
			onvifPresets = payload.presets
			onvifPresetsList = payload.presetsList
			onvifEventsList = payload.eventsList
		} else {
			log.Debug("cloud.HandleHeartBeat(): ONVIF is not enabled.")
			onvifState.prepare(models.IPCamera{})
		}

		// We'll capture some more metrics, and send it to Hub, if not in offline mode ofcourse ;) ;)
		if config.Offline == "true" {
			communication.SetHubConfigured(false)
			log.Debug("cloud.HandleHeartBeat(): stopping as Offline is enabled.")
		} else {

			hubURI := config.HeartbeatURI
			key := ""
			username := ""
			vaultURI := ""

			if config.Cloud == "s3" && config.S3 != nil && config.S3.Publickey != "" {
				username = config.S3.Username
				key = config.S3.Publickey
			} else if config.Cloud == "kstorage" && config.KStorage != nil && config.KStorage.CloudKey != "" {
				key = config.KStorage.CloudKey
				username = config.KStorage.Directory
			}

			// This is the new way ;)
			if config.HubURI != "" {
				hubURI = config.HubURI + "/devices/heartbeat"
			}
			if config.HubKey != "" {
				key = config.HubKey
			}
			hubConfigured := hubURI != "" && key != ""
			communication.SetHubConfigured(hubConfigured)

			// Check if we have a friendly name or not.
			name := config.Name
			if config.FriendlyName != "" {
				name = config.FriendlyName
			}

			// Get some system information
			// like the uptime, hostname, memory usage, etc.
			system, _ := GetSystemInfo()

			// Check if the agent is running inside a cluster (Kerberos Factory) or as
			// an open source agent
			isEnterprise := false
			if os.Getenv("DEPLOYMENT") == "factory" || os.Getenv("MACHINERY_ENVIRONMENT") == "kubernetes" {
				isEnterprise = true
			}

			// Congert to string
			macs, _ := json.Marshal(system.MACs)
			ips, _ := json.Marshal(system.IPs)
			cameraConnected := "true"
			if !communication.CameraConnected.Load() {
				cameraConnected = "false"
			}

			hasBackChannel := "false"
			if communication.HasBackChannel.Load() {
				hasBackChannel = "true"
			}

			// Whether this camera records continuously (24/7) rather than on
			// motion. The Hub live view uses this to disable the manual record
			// button, which is a no-op in continuous mode (already recording).
			continuousRecording := "false"
			if config.Capture.Continuous == "true" {
				continuousRecording = "true"
			}

			hub_encryption := "false"
			if config.HubEncryption == "true" {
				hub_encryption = "true"
			}

			e2e_encryption := "false"
			if config.Encryption != nil && config.Encryption.Enabled == "true" {
				e2e_encryption = "true"
			}

			// We will formated the uptime to a human readable format
			// this will be used on Kerberos Hub: Uptime -> 1 day and 2 hours.
			uptimeFormatted := uptimeStart.Format("2006-01-02 15:04:05")
			uptimeString := carbon.Parse(uptimeFormatted).DiffForHumans()
			uptimeString = strings.ReplaceAll(uptimeString, "ago", "")

			// Do the same for boottime
			bootTimeFormatted := time.Unix(int64(system.BootTime), 0).Format("2006-01-02 15:04:05")
			boottimeString := carbon.Parse(bootTimeFormatted).DiffForHumans()
			boottimeString = strings.ReplaceAll(boottimeString, "ago", "")

			// We need a hub URI and hub public key before we will send a heartbeat
			if hubConfigured {

				heartbeat := struct {
					Key                 string                `json:"key"`
					Version             string                `json:"version"`
					HubEncryption       string                `json:"hub_encryption"`
					E2EEncryption       string                `json:"e2e_encryption"`
					Release             string                `json:"release"`
					CPUId               string                `json:"cpuid"`
					CloudUser           string                `json:"clouduser"`
					CloudPublicKey      string                `json:"cloudpublickey"`
					CameraName          string                `json:"cameraname"`
					Enterprise          bool                  `json:"enterprise"`
					Hostname            string                `json:"hostname"`
					Architecture        string                `json:"architecture"`
					TotalMemory         string                `json:"totalMemory"`
					UsedMemory          string                `json:"usedMemory"`
					FreeMemory          string                `json:"freeMemory"`
					ProcessMemory       string                `json:"processMemory"`
					MacList             json.RawMessage       `json:"mac_list"`
					IPList              json.RawMessage       `json:"ip_list"`
					Board               string                `json:"board"`
					Disk1Size           string                `json:"disk1size"`
					Disk3Size           string                `json:"disk3size"`
					DiskVdaSize         string                `json:"diskvdasize"`
					Uptime              string                `json:"uptime"`
					BootTime            string                `json:"boot_time"`
					SiteID              string                `json:"siteID"`
					Onvif               string                `json:"onvif"`
					OnvifZoom           string                `json:"onvif_zoom"`
					OnvifPanTilt        string                `json:"onvif_pantilt"`
					OnvifPresets        string                `json:"onvif_presets"`
					OnvifPresetsList    json.RawMessage       `json:"onvif_presets_list"`
					OnvifEventsList     json.RawMessage       `json:"onvif_events_list"`
					CameraConnected     string                `json:"cameraConnected"`
					HasBackChannel      string                `json:"hasBackChannel"`
					ContinuousRecording string                `json:"continuousRecording"`
					RecordingState      recordingstate.Report `json:"recordingState"`
					LivePreviewHTTP     bool                  `json:"livePreviewHttp"`
					NumberOfFiles       string                `json:"numberoffiles"`
					Timestamp           int64                 `json:"timestamp"`
					CameraType          string                `json:"cameratype"`
					Docker              bool                  `json:"docker"`
					Kios                bool                  `json:"kios"`
					RaspberryPi         bool                  `json:"raspberrypi"`
				}{
					Key:                 config.Key,
					Version:             kerberosAgentVersion,
					HubEncryption:       hub_encryption,
					E2EEncryption:       e2e_encryption,
					Release:             system.Version,
					CPUId:               system.CPUId,
					CloudUser:           username,
					CloudPublicKey:      key,
					CameraName:          name,
					Enterprise:          isEnterprise,
					Hostname:            system.Hostname,
					Architecture:        system.Architecture,
					TotalMemory:         strconv.FormatUint(system.TotalMemory, 10),
					UsedMemory:          strconv.FormatUint(system.UsedMemory, 10),
					FreeMemory:          strconv.FormatUint(system.FreeMemory, 10),
					ProcessMemory:       strconv.FormatUint(system.ProcessUsedMemory, 10),
					MacList:             rawJSONOrEmptyArray(macs),
					IPList:              rawJSONOrEmptyArray(ips),
					Board:               "",
					Disk1Size:           "0",
					Disk3Size:           "0",
					DiskVdaSize:         "0",
					Uptime:              uptimeString,
					BootTime:            boottimeString,
					SiteID:              config.HubSite,
					Onvif:               onvifEnabled,
					OnvifZoom:           onvifZoom,
					OnvifPanTilt:        onvifPanTilt,
					OnvifPresets:        onvifPresets,
					OnvifPresetsList:    rawJSONOrEmptyArray(onvifPresetsList),
					OnvifEventsList:     rawJSONOrEmptyArray(onvifEventsList),
					CameraConnected:     cameraConnected,
					HasBackChannel:      hasBackChannel,
					ContinuousRecording: continuousRecording,
					RecordingState:      communication.RecordingState.Report(config.Capture.Recording == "false"),
					LivePreviewHTTP:     true,
					NumberOfFiles:       "33",
					Timestamp:           1564747908,
					CameraType:          "IPCamera",
					Docker:              true,
					Kios:                false,
					RaspberryPi:         false,
				}

				objectBytes, err := json.Marshal(heartbeat)
				if err != nil {
					log.Error("cloud.HandleHeartBeat(): error while marshalling heartbeat: " + err.Error())
					objectBytes = []byte("{}")
				}
				object := string(objectBytes)

				// Get the private key to encrypt the data using symmetric encryption: AES.
				privateKey := config.HubPrivateKey
				if hub_encryption == "true" && privateKey != "" {
					// Encrypt the data using AES.
					encrypted, err := encryption.AesEncrypt([]byte(object), privateKey)
					if err != nil {
						encrypted = []byte("")
						log.Error("cloud.HandleHeartBeat(): error while encrypting data: " + err.Error())
					}

					// Base64 encode the encrypted data.
					encryptedBase64 := base64.StdEncoding.EncodeToString(encrypted)
					encryptedPayload := struct {
						CloudPublicKey string `json:"cloudpublicKey"`
						Encrypted      bool   `json:"encrypted"`
						EncryptedData  string `json:"encryptedData"`
					}{
						CloudPublicKey: config.HubKey,
						Encrypted:      true,
						EncryptedData:  encryptedBase64,
					}
					encryptedBytes, err := json.Marshal(encryptedPayload)
					if err != nil {
						log.Error("cloud.HandleHeartBeat(): error while marshalling encrypted heartbeat: " + err.Error())
						encryptedBytes = []byte("{}")
					}
					object = string(encryptedBytes)
				}

				var jsonStr = []byte(object)
				buffy := bytes.NewBuffer(jsonStr)
				requestStarted := time.Now()
				communication.RecordHubHeartbeatAttempt(requestStarted)
				req, requestErr := http.NewRequest("POST", hubURI, buffy)
				var resp *http.Response
				if requestErr == nil {
					req.Header.Set("Content-Type", "application/json")
					resp, requestErr = client.Do(req)
				}
				if requestErr == nil && resp != nil && resp.StatusCode == http.StatusOK {
					if resp.Body != nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
					}
					heartbeatAt := time.Now()
					communication.CloudTimestamp.Store(heartbeatAt.Unix())
					communication.RecordHubHeartbeatSuccess(heartbeatAt)
					log.Info("cloud.HandleHeartBeat(): (200) Heartbeat received by Kerberos Hub.")
				} else {
					communication.RecordHubHeartbeatFailure()
					responseBody, responseBodyTruncated, responseBodyErr := readHeartbeatResponseBody(resp)
					if communication.CloudTimestamp != nil && communication.CloudTimestamp.Load() != nil {
						communication.CloudTimestamp.Store(int64(0))
					}
					entry := log.WithFields(heartbeatFailureLogFields(resp, responseBody, responseBodyTruncated, time.Since(requestStarted)))
					if err := errors.Join(requestErr, responseBodyErr); err != nil {
						entry = entry.WithError(err)
					}
					entry.Error("Heartbeat request to Kerberos Hub failed")
				}
			} else {
				log.Error("cloud.HandleHeartBeat(): Disabled as we do not have a public key defined.")
			}

			// If we have a Kerberos Vault connected, we will also send some analytics
			// to that service.
			vaultURI = config.KStorage.URI
			accessKey := config.KStorage.AccessKey
			secretAccessKey := config.KStorage.SecretAccessKey
			if vaultURI != "" && accessKey != "" && secretAccessKey != "" {

				heartbeat := struct {
					Key              string          `json:"key"`
					Version          string          `json:"version"`
					Release          string          `json:"release"`
					CPUId            string          `json:"cpuid"`
					CloudUser        string          `json:"clouduser"`
					CloudPublicKey   string          `json:"cloudpublickey"`
					CameraName       string          `json:"cameraname"`
					Enterprise       bool            `json:"enterprise"`
					Hostname         string          `json:"hostname"`
					Architecture     string          `json:"architecture"`
					TotalMemory      string          `json:"totalMemory"`
					UsedMemory       string          `json:"usedMemory"`
					FreeMemory       string          `json:"freeMemory"`
					ProcessMemory    string          `json:"processMemory"`
					MacList          json.RawMessage `json:"mac_list"`
					IPList           json.RawMessage `json:"ip_list"`
					Board            string          `json:"board"`
					Disk1Size        string          `json:"disk1size"`
					Disk3Size        string          `json:"disk3size"`
					DiskVdaSize      string          `json:"diskvdasize"`
					Uptime           string          `json:"uptime"`
					BootTime         string          `json:"boot_time"`
					SiteID           string          `json:"siteID"`
					Onvif            string          `json:"onvif"`
					OnvifZoom        string          `json:"onvif_zoom"`
					OnvifPanTilt     string          `json:"onvif_pantilt"`
					OnvifPresets     string          `json:"onvif_presets"`
					OnvifPresetsList json.RawMessage `json:"onvif_presets_list"`
					CameraConnected  string          `json:"cameraConnected"`
					NumberOfFiles    string          `json:"numberoffiles"`
					Timestamp        int64           `json:"timestamp"`
					CameraType       string          `json:"cameratype"`
					Docker           bool            `json:"docker"`
					Kios             bool            `json:"kios"`
					RaspberryPi      bool            `json:"raspberrypi"`
				}{
					Key:              config.Key,
					Version:          kerberosAgentVersion,
					Release:          system.Version,
					CPUId:            system.CPUId,
					CloudUser:        username,
					CloudPublicKey:   key,
					CameraName:       name,
					Enterprise:       isEnterprise,
					Hostname:         system.Hostname,
					Architecture:     system.Architecture,
					TotalMemory:      strconv.FormatUint(system.TotalMemory, 10),
					UsedMemory:       strconv.FormatUint(system.UsedMemory, 10),
					FreeMemory:       strconv.FormatUint(system.FreeMemory, 10),
					ProcessMemory:    strconv.FormatUint(system.ProcessUsedMemory, 10),
					MacList:          rawJSONOrEmptyArray(macs),
					IPList:           rawJSONOrEmptyArray(ips),
					Board:            "",
					Disk1Size:        "0",
					Disk3Size:        "0",
					DiskVdaSize:      "0",
					Uptime:           uptimeString,
					BootTime:         boottimeString,
					SiteID:           config.HubSite,
					Onvif:            onvifEnabled,
					OnvifZoom:        onvifZoom,
					OnvifPanTilt:     onvifPanTilt,
					OnvifPresets:     onvifPresets,
					OnvifPresetsList: rawJSONOrEmptyArray(onvifPresetsList),
					CameraConnected:  cameraConnected,
					NumberOfFiles:    "33",
					Timestamp:        1564747908,
					CameraType:       "IPCamera",
					Docker:           true,
					Kios:             false,
					RaspberryPi:      false,
				}

				objectBytes, err := json.Marshal(heartbeat)
				if err != nil {
					log.Error("cloud.HandleHeartBeat(): error while marshalling vault heartbeat: " + err.Error())
					objectBytes = []byte("{}")
				}
				object := string(objectBytes)

				var jsonStr = []byte(object)
				buffy := bytes.NewBuffer(jsonStr)
				req, _ := http.NewRequest("POST", vaultURI+"/devices/heartbeat", buffy)
				req.Header.Set("Content-Type", "application/json")

				resp, err := client.Do(req)
				if resp != nil {
					resp.Body.Close()
				}
				if err == nil && resp.StatusCode == 200 {
					log.Info("cloud.HandleHeartBeat(): (200) Heartbeat received by Kerberos Vault.")
				} else {
					log.Error("cloud.HandleHeartBeat(): (400) Something went wrong while sending to Kerberos Vault.")
				}
			}
		}

		// This will check if we need to stop the thread,
		// because of a reconfiguration.
		select {
		case <-communication.HandleHeartBeat:
			break loop
		case <-time.After(10 * time.Second):
		}
	}

	onvifState.unsubscribeLoopPullPoint()

	log.Debug("cloud.HandleHeartBeat(): finished")
}

func HandleLiveStreamSD(livestreamCursor *packets.QueueCursor, configuration *models.Configuration, communication *models.Communication, mqttClient mqtt.Client, rtspClient capture.RTSPClient) {

	log.Debug("cloud.HandleLiveStreamSD(): started")

	config := configuration.Config

	// If offline made is enabled, we will stop the thread.
	if config.Offline == "true" {
		log.Debug("cloud.HandleLiveStreamSD(): stopping as Offline is enabled.")
	} else {

		// Check if we need to enable the live stream
		if config.Capture.Liveview != "false" {

			deviceId := config.Key
			hubKey := ""
			if config.Cloud == "s3" && config.S3 != nil && config.S3.Publickey != "" {
				hubKey = config.S3.Publickey
			} else if config.Cloud == "kstorage" && config.KStorage != nil && config.KStorage.CloudKey != "" {
				hubKey = config.KStorage.CloudKey
			}
			// This is the new way ;)
			if config.HubKey != "" {
				hubKey = config.HubKey
			}

			lastLivestreamRequestMQTT := int64(0)
			lastLivestreamRequestHTTP := int64(0)

			// HTTP transport (preferred when this agent is paired with a Kerberos
			// Hub): ship preview frames to hub-api over HTTPS instead of pushing
			// (large, base64) images through the MQTT broker. Viewers opt in per
			// session via the "http" transport on their keepalive; the legacy MQTT
			// push is kept for viewers (older frontends) that don't, and as a fallback.
			region := ""
			if config.S3 != nil {
				region = config.S3.Region
			}
			var snapshotPublisher *livesnapshot.Publisher
			if config.HubURI != "" && config.HubKey != "" {
				snapshotPublisher = livesnapshot.NewPublisher(livesnapshot.PublisherConfig{
					HubURI:        config.HubURI,
					HubKey:        config.HubKey,
					HubPrivateKey: config.HubPrivateKey,
					Region:        region,
					DeviceKey:     deviceId,
				})
				log.WithFields(log.Fields{
					"component": "cloud",
					"event":     "preview_transport_configured",
					"transport": "http",
				}).Info("Live preview transport configured")
			} else {
				log.WithFields(log.Fields{
					"component": "cloud",
					"event":     "preview_transport_configured",
					"transport": "mqtt",
				}).Info("Live preview transport configured")
			}

			// Track the transport actually used so we log only when it changes; the
			// loop runs once per keyframe and logging every frame would be noise.
			lastTransport := ""

			var cursorError error
			var pkt packets.Packet

			for cursorError == nil {
				pkt, cursorError = livestreamCursor.ReadPacket()
				if len(pkt.Data) == 0 || !pkt.IsKeyFrame {
					continue
				}
				now := time.Now().Unix()
				// Drain both viewer keepalive channels (non-blocking): one for the
				// HTTP transport, one for the legacy MQTT push.
				select {
				case <-communication.HandleLiveSD:
					lastLivestreamRequestMQTT = now
				default:
				}
				select {
				case <-communication.HandleLiveSDHTTP:
					lastLivestreamRequestHTTP = now
				default:
				}

				mqttViewerActive := now-lastLivestreamRequestMQTT <= 3
				httpViewerActive := now-lastLivestreamRequestHTTP <= 3
				if !mqttViewerActive && !httpViewerActive {
					continue
				}

				img, err := rtspClient.DecodePacket(pkt)
				if err != nil {
					continue
				}
				imageResized, _ := utils.ResizeImage(&img, uint(config.Capture.IPCamera.BaseWidth), uint(config.Capture.IPCamera.BaseHeight))
				bytes, _ := utils.ImageToBytes(imageResized)

				// Prefer HTTP for viewers that asked for it. Only if that did not
				// deliver (Hub not configured, or the upload failed) do we also push
				// over MQTT, so a new frontend can still fall back to its MQTT path.
				httpPushed := false
				var httpErr error
				if httpViewerActive && snapshotPublisher != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
					httpErr = snapshotPublisher.PublishSnapshot(ctx, bytes)
					if httpErr == nil {
						httpPushed = true
					}
					cancel()
				}

				pushMQTT := mqttViewerActive || (httpViewerActive && !httpPushed)

				// Log only when the effective transport changes, so an operator can
				// tell at a glance whether a device's preview travels over HTTP or
				// MQTT (and why it fell back) without per-frame log spam.
				transport := ""
				if httpPushed {
					transport = "http"
				} else if pushMQTT {
					transport = "mqtt"
				}
				if transport != "" && transport != lastTransport {
					entry := log.WithFields(log.Fields{
						"component": "cloud",
						"event":     "preview_transport_changed",
						"transport": transport,
					})
					if transport == "mqtt" {
						reason := "viewer_requested_mqtt"
						if httpViewerActive && snapshotPublisher == nil {
							reason = "hub_unconfigured"
						} else if httpViewerActive && httpErr != nil {
							reason = "http_upload_failed"
						}
						entry = entry.WithField("fallback_reason", reason)
					}
					entry.Info("Live preview transport changed")
					lastTransport = transport
				}

				if pushMQTT {
					log.Debug("cloud.HandleLiveStreamSD(): Sending base64 encoded images to MQTT.")
					chunking := config.Capture.LiveviewChunking

					if chunking == "true" {

						// Split encoded image into chunks of 2kb
						// This is to prevent the MQTT message to be too large.
						// By default, bytes are not encoded to base64 here; you are splitting the raw JPEG/PNG bytes.
						// However, in MQTT and web contexts, binary data may not be handled well, so base64 is often used.
						// To avoid base64 encoding, just send the raw []byte chunks as you do here.
						// If you want to avoid base64, make sure the receiver can handle binary payloads.

						chunkSize := 25 * 1024 // 25KB chunks
						var chunks [][]byte
						for i := 0; i < len(bytes); i += chunkSize {
							end := i + chunkSize
							if end > len(bytes) {
								end = len(bytes)
							}
							chunk := bytes[i:end]
							chunks = append(chunks, chunk)
						}

						log.WithFields(log.Fields{
							"chunk_count": len(chunks),
							"chunk_size":  chunkSize,
							"component":   "live_sd",
							"event":       "frame_chunked",
						}).Debug("Live SD frame chunked for MQTT")

						timestamp := time.Now().Unix()
						for i, chunk := range chunks {
							valueMap := make(map[string]interface{})
							valueMap["id"] = timestamp
							valueMap["chunk"] = chunk
							valueMap["chunkIndex"] = i
							valueMap["chunkSize"] = chunkSize
							valueMap["chunkCount"] = len(chunks)
							message := models.Message{
								Payload: models.Payload{
									Version:  "v1.0.0",
									Action:   "receive-sd-stream",
									DeviceId: deviceId,
									Value:    valueMap,
								},
							}
							payload, err := models.PackageMQTTMessage(configuration, message)
							if err == nil {
								mqttClient.Publish("kerberos/hub/"+hubKey+"/"+deviceId, 1, false, payload)
								log.WithFields(log.Fields{
									"chunk_count": len(chunks),
									"chunk_index": i + 1,
									"component":   "live_sd",
									"event":       "chunk_published",
								}).Trace("Live SD chunk published to MQTT")
								time.Sleep(33 * time.Millisecond) // Sleep to avoid flooding the MQTT broker with messages
							} else {
								log.WithError(err).WithFields(log.Fields{
									"component": "live_sd",
									"event":     "chunk_packaging_failed",
								}).Error("Failed to package Live SD MQTT chunk")
							}
						}
					} else {

						valueMap := make(map[string]interface{})
						valueMap["image"] = bytes
						message := models.Message{
							Payload: models.Payload{
								Action:   "receive-sd-stream",
								DeviceId: configuration.Config.Key,
								Value:    valueMap,
							},
						}
						payload, err := models.PackageMQTTMessage(configuration, message)
						if err == nil {
							mqttClient.Publish("kerberos/hub/"+hubKey, 0, false, payload)
						} else {
							log.WithError(err).WithFields(log.Fields{
								"component": "cloud",
								"event":     "preview_message_packaging_failed",
							}).Error("Failed to package live preview message")
						}

					}
				}
				time.Sleep(1000 * time.Millisecond) // Sleep to avoid flooding the MQTT broker with messages
			}

		} else {
			log.Debug("cloud.HandleLiveStreamSD(): stopping as Liveview is disabled.")
		}
	}

	log.Debug("cloud.HandleLiveStreamSD(): finished")
}

func HandleLiveStreamHD(
	configuration *models.Configuration,
	communication *models.Communication,
	mqttClient mqtt.Client,
	rtspClient capture.RTSPClient,
	rtspSubClient capture.RTSPClient,
	subStreamEnabled bool,
	handshakes <-chan models.LiveHDHandshake,
	mainQueue *packets.Queue,
	subQueue *packets.Queue,
) {

	config := configuration.Config

	if config.Offline == "true" {
		log.Debug("cloud.HandleLiveStreamHD(): stopping as Offline is enabled.")
	} else {

		// Check if we need to enable the live stream
		if config.Capture.Liveview != "false" {
			var writers sync.WaitGroup
			defer writers.Wait()

			// Create per-peer broadcasters instead of shared tracks.
			// Each viewer gets its own track with independent, non-blocking writes
			// so a slow/congested peer cannot stall the others.
			//
			// Both the main (high-resolution) and sub (low-resolution) streams are
			// exposed as separate broadcasters that are always forwarding, so a
			// viewer can pick the resolution it needs per peer connection without
			// the agent re-negotiating the RTSP source.
			mainStreams, _ := rtspClient.GetStreams()
			mainVideoBroadcaster := webrtc.NewVideoBroadcaster(mainStreams, rtspClient)
			mainAudioBroadcaster := webrtc.NewAudioBroadcaster(mainStreams)

			if mainVideoBroadcaster == nil && mainAudioBroadcaster == nil {
				log.Error("cloud.HandleLiveStreamHD(): failed to create both video and audio broadcasters for the main stream")
				return
			}
			defer func() {
				if mainVideoBroadcaster != nil {
					mainVideoBroadcaster.Close()
				}
				if mainAudioBroadcaster != nil {
					mainAudioBroadcaster.Close()
				}
			}()

			if mainQueue == nil {
				log.Error("cloud.HandleLiveStreamHD(): main packet queue is unavailable")
				return
			}
			writers.Add(1)
			go func() {
				defer writers.Done()
				webrtc.WriteToTrack(mainQueue.Latest(), configuration, communication, mqttClient, mainVideoBroadcaster, mainAudioBroadcaster, rtspClient)
			}()

			// Sub stream broadcasters, only when a distinct sub stream is available.
			var subVideoBroadcaster *webrtc.TrackBroadcaster
			var subAudioBroadcaster *webrtc.TrackBroadcaster
			if subStreamEnabled && rtspSubClient != nil && subQueue != nil {
				subStreams, _ := rtspSubClient.GetStreams()
				subVideoBroadcaster = webrtc.NewVideoBroadcaster(subStreams, rtspSubClient)
				subAudioBroadcaster = webrtc.NewAudioBroadcaster(subStreams)
				defer func() {
					if subVideoBroadcaster != nil {
						subVideoBroadcaster.Close()
					}
					if subAudioBroadcaster != nil {
						subAudioBroadcaster.Close()
					}
				}()
				writers.Add(1)
				go func() {
					defer writers.Done()
					webrtc.WriteToTrack(subQueue.Latest(), configuration, communication, mqttClient, subVideoBroadcaster, subAudioBroadcaster, rtspSubClient)
				}()
			}
			subBroadcastersReady := subVideoBroadcaster != nil || subAudioBroadcaster != nil

			if config.Capture.ForwardWebRTC == "true" {

			} else {
				log.Info("cloud.HandleLiveStreamHD(): Waiting for peer connections.")
				for handshake := range handshakes {
					// Route each viewer to the main or sub broadcasters based on the
					// quality it requested; "auto" prefers the sub stream when one is
					// available, matching the historical default.
					useSub := models.SelectSubStreamForQuality(config, handshake.Payload.Quality, subStreamEnabled && subBroadcastersReady)
					videoBroadcaster := mainVideoBroadcaster
					audioBroadcaster := mainAudioBroadcaster
					streamLabel := "main"
					if useSub {
						videoBroadcaster = subVideoBroadcaster
						audioBroadcaster = subAudioBroadcaster
						streamLabel = "sub"
					}
					log.WithFields(log.Fields{
						"component": "cloud",
						"event":     "peer_connection_starting",
						"quality":   handshake.Payload.Quality,
						"stream":    streamLabel,
					}).Info("Starting WebRTC peer connection")
					go webrtc.InitializeWebRTCConnection(configuration, communication, mqttClient, videoBroadcaster, audioBroadcaster, handshake)
				}
			}

		} else {
			log.Debug("cloud.HandleLiveStreamHD(): stopping as Liveview is disabled.")
		}
	}
}

func HandleRealtimeProcessing(processingCursor *packets.QueueCursor, configuration *models.Configuration, communication *models.Communication, mqttClient mqtt.Client, rtspClient capture.RTSPClient) {

	log.Debug("cloud.RealtimeProcessing(): started")

	config := configuration.Config

	// If offline made is enabled, we will stop the thread.
	if config.Offline == "true" {
		log.Debug("cloud.RealtimeProcessing(): stopping as Offline is enabled.")
	} else {

		// Check if we need to enable the realtime processing
		if config.RealtimeProcessing == "true" {
			if mqttClient == nil {
				log.Warn("cloud.RealtimeProcessing(): stopping as MQTT client is not configured.")
				return
			}

			hubKey := ""
			if config.Cloud == "s3" && config.S3 != nil && config.S3.Publickey != "" {
				hubKey = config.S3.Publickey
			} else if config.Cloud == "kstorage" && config.KStorage != nil && config.KStorage.CloudKey != "" {
				hubKey = config.KStorage.CloudKey
			}
			// This is the new way ;)
			if config.HubKey != "" {
				hubKey = config.HubKey
			}

			// We will publish the keyframes to the MQTT topic.
			realtimeProcessingTopic := "kerberos/keyframes/" + hubKey
			if config.RealtimeProcessingTopic != "" {
				realtimeProcessingTopic = config.RealtimeProcessingTopic
			}

			var cursorError error
			var pkt packets.Packet

			for cursorError == nil {
				pkt, cursorError = processingCursor.ReadPacket()
				if len(pkt.Data) == 0 || !pkt.IsKeyFrame {
					continue
				}

				log.Info("cloud.RealtimeProcessing(): Sending base64 encoded images to MQTT.")
				img, err := rtspClient.DecodePacket(pkt)
				if err == nil {
					imageResized, _ := utils.ResizeImage(&img, uint(config.Capture.IPCamera.BaseWidth), uint(config.Capture.IPCamera.BaseHeight))
					bytes, _ := utils.ImageToBytes(imageResized)
					encoded := base64.StdEncoding.EncodeToString(bytes)

					valueMap := make(map[string]interface{})
					valueMap["image"] = encoded
					message := models.Message{
						Payload: models.Payload{
							Action:   "receive-keyframe",
							DeviceId: configuration.Config.Key,
							Value:    valueMap,
						},
					}
					payload, err := models.PackageMQTTMessage(configuration, message)
					if err == nil {
						mqttClient.Publish(realtimeProcessingTopic, 0, false, payload)
					} else {
						log.WithError(err).WithFields(log.Fields{
							"component": "cloud",
							"event":     "realtime_message_packaging_failed",
						}).Error("Failed to package realtime processing message")
					}
				}
			}

		} else {
			log.Debug("cloud.RealtimeProcessing(): stopping as Liveview is disabled.")
		}
	}

	log.Debug("cloud.HandleLiveStreamSD(): finished")
}

// VerifyHub godoc
// @Router /api/hub/verify [post]
// @ID verify-hub
// @Security Bearer
// @securityDefinitions.apikey Bearer
// @in header
// @name Authorization
// @Tags persistence
// @Param config body models.Config true "Config"
// @Summary Will verify the hub connectivity.
// @Description Will verify the hub connectivity.
// @Success 200 {object} models.APIResponse
func VerifyHub(c *gin.Context, configuredHubURI string) {

	var config models.Config
	err := c.BindJSON(&config)

	if err == nil {
		hubURI, err := configuredHubVerificationURI(config.HubURI, configuredHubURI)
		if err != nil {
			c.JSON(http.StatusBadRequest, models.APIResponse{
				Data: "cloud.VerifyHub(): " + err.Error(),
			})
			return
		}
		publicKey := config.HubKey
		privateKey := config.HubPrivateKey

		req, err := http.NewRequest("POST", hubURI+"/subscription/verify", nil)
		if err == nil {
			req.Header.Set("X-Kerberos-Hub-PublicKey", publicKey)
			req.Header.Set("X-Kerberos-Hub-PrivateKey", privateKey)
			var client *http.Client
			if os.Getenv("AGENT_TLS_INSECURE") == "true" {
				tr := &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
				}
				client = &http.Client{Transport: tr, CheckRedirect: rejectVerificationRedirect}
			} else {
				client = &http.Client{CheckRedirect: rejectVerificationRedirect}
			}

			resp, err := client.Do(req)
			if err == nil {
				body, err := io.ReadAll(resp.Body)
				defer resp.Body.Close()
				if err == nil {
					if resp.StatusCode == 200 {
						c.JSON(200, body)
					} else {
						c.JSON(400, models.APIResponse{
							Data: "cloud.VerifyHub(): something went wrong while reaching the Kerberos Hub API: " + string(body),
						})
					}
				} else {
					c.JSON(400, models.APIResponse{
						Data: "cloud.VerifyHub(): something went wrong while ready the response body: " + err.Error(),
					})
				}
			} else {
				c.JSON(400, models.APIResponse{
					Data: "cloud.VerifyHub(): something went wrong while reaching to the Kerberos Hub API: " + hubURI,
				})
			}
		} else {
			c.JSON(400, models.APIResponse{
				Data: "cloud.VerifyHub(): something went wrong while creating the HTTP request: " + err.Error(),
			})
		}
	} else {
		c.JSON(400, models.APIResponse{
			Data: "cloud.VerifyHub(): something went wrong while receiving the config " + err.Error(),
		})
	}
}

// VerifyPersistence godoc
// @Router /api/persistence/verify [post]
// @ID verify-persistence
// @Security Bearer
// @securityDefinitions.apikey Bearer
// @in header
// @name Authorization
// @Tags persistence
// @Param config body models.Config true "Config"
// @Summary Will verify the persistence.
// @Description Will verify the persistence.
// @Success 200 {object} models.APIResponse
func VerifyPersistence(c *gin.Context, configDirectory, configuredHubURI, configuredVaultURI, configuredS3CompatibleEndpoint string) {

	var config models.Config
	err := c.BindJSON(&config)
	if err != nil || config.Cloud != "" {

		if config.Cloud == "dropbox" {
			VerifyDropbox(config, c)
		} else if config.Cloud == "s3compatible" {
			VerifyS3Compatible(config, configuredS3CompatibleEndpoint, c)
		} else if config.Cloud == "s3" || config.Cloud == "kerberoshub" {

			if config.HubURI == "" ||
				config.HubKey == "" ||
				config.HubPrivateKey == "" ||
				config.S3 == nil ||
				config.S3.Region == "" {
				msg := "cloud.VerifyPersistence(kerberoshub): Kerberos Hub not properly configured."
				log.Error(msg)
				c.JSON(400, models.APIResponse{
					Data: msg,
				})
			} else {
				hubURI, err := configuredHubVerificationURI(config.HubURI, configuredHubURI)
				if err != nil {
					msg := "cloud.VerifyPersistence(kerberoshub): " + err.Error()
					log.Error(msg)
					c.JSON(http.StatusBadRequest, models.APIResponse{
						Data: msg,
					})
					return
				}

				req, err := http.NewRequest(http.MethodHead, hubURI+"/storage/upload", nil)
				if err != nil {
					msg := "cloud.VerifyPersistence(kerberoshub): error creating Kerberos Hub upload authorization request: " + err.Error()
					log.Error(msg)
					c.JSON(400, models.APIResponse{
						Data: msg,
					})
					return
				}

				timestamp := time.Now().Unix()
				fileName := strconv.FormatInt(timestamp, 10) +
					"_6-967003_" + config.Name + "_200-200-400-400_24_769.mp4"
				req.Header.Set("X-Kerberos-Storage-FileName", fileName)
				req.Header.Set("X-Kerberos-Storage-Capture", "IPCamera")
				req.Header.Set("X-Kerberos-Storage-Device", config.Key)
				req.Header.Set("X-Kerberos-Hub-PublicKey", config.HubKey)
				req.Header.Set("X-Kerberos-Hub-PrivateKey", config.HubPrivateKey)
				req.Header.Set("X-Kerberos-Hub-Region", config.S3.Region)

				var client *http.Client
				if os.Getenv("AGENT_TLS_INSECURE") == "true" {
					tr := &http.Transport{
						TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
					}
					client = &http.Client{Transport: tr, CheckRedirect: rejectVerificationRedirect}
				} else {
					client = &http.Client{CheckRedirect: rejectVerificationRedirect}
				}

				resp, err := client.Do(req)
				if resp != nil {
					defer resp.Body.Close()
				}

				if err == nil && resp != nil {
					if resp.StatusCode == 200 {
						msg := "cloud.VerifyPersistence(kerberoshub): upload allowed using the configured credentials"
						log.Info(msg)
						c.JSON(200, models.APIResponse{
							Data: msg,
						})
					} else {
						msg := hubPersistenceVerificationError(resp.StatusCode)
						log.Error(msg)
						c.JSON(400, models.APIResponse{
							Data: msg,
						})
					}
				} else {
					msg := "cloud.VerifyPersistence(kerberoshub): Kerberos Hub upload authorization request failed"
					if err != nil {
						msg += ": " + err.Error()
					}
					log.Error(msg)
					c.JSON(400, models.APIResponse{
						Data: msg,
					})
				}
			}

		} else if config.Cloud == "kstorage" || config.Cloud == "kerberosvault" {

			uri := config.KStorage.URI
			accessKey := config.KStorage.AccessKey
			secretAccessKey := config.KStorage.SecretAccessKey
			directory := config.KStorage.Directory
			provider := config.KStorage.Provider

			if err == nil && uri != "" && accessKey != "" && secretAccessKey != "" {
				vaultURI, uriErr := configuredVaultVerificationURI(uri, configuredVaultURI)
				if uriErr != nil {
					msg := "cloud.VerifyPersistence(kerberosvault): " + uriErr.Error()
					log.Error(msg)
					c.JSON(http.StatusBadRequest, models.APIResponse{
						Data: msg,
					})
					return
				}

				var client *http.Client
				if os.Getenv("AGENT_TLS_INSECURE") == "true" {
					tr := &http.Transport{
						TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
					}
					client = &http.Client{Transport: tr, CheckRedirect: rejectVerificationRedirect}
				} else {
					client = &http.Client{CheckRedirect: rejectVerificationRedirect}
				}

				req, err := http.NewRequest("POST", vaultURI+"/ping", nil)
				if err == nil {
					req.Header.Add("X-Kerberos-Storage-AccessKey", accessKey)
					req.Header.Add("X-Kerberos-Storage-SecretAccessKey", secretAccessKey)
					resp, err := client.Do(req)

					if err == nil {
						body, err := io.ReadAll(resp.Body)
						defer resp.Body.Close()
						if err == nil && resp.StatusCode == http.StatusOK {

							if provider != "" || directory != "" {

								// Generate a random name.
								timestamp := time.Now().Unix()
								fileName := strconv.FormatInt(timestamp, 10) +
									"_6-967003_" + config.Name + "_200-200-400-400_24_769.mp4"

								// Open test-480p.mp4
								file, err := os.Open(configDirectory + "/data/test-480p.mp4")
								if err != nil {
									msg := "cloud.VerifyPersistence(kerberosvault): error reading test-480p.mp4: " + err.Error()
									log.Error(msg)
									c.JSON(400, models.APIResponse{
										Data: msg,
									})
								}
								defer file.Close()

								req, err := http.NewRequest("POST", vaultURI+"/storage", file)
								if err == nil {

									req.Header.Set("Content-Type", "video/mp4")
									req.Header.Set("X-Kerberos-Storage-CloudKey", config.HubKey)
									req.Header.Set("X-Kerberos-Storage-AccessKey", accessKey)
									req.Header.Set("X-Kerberos-Storage-SecretAccessKey", secretAccessKey)
									req.Header.Set("X-Kerberos-Storage-Provider", provider)
									req.Header.Set("X-Kerberos-Storage-FileName", fileName)
									req.Header.Set("X-Kerberos-Storage-Device", config.Key)
									req.Header.Set("X-Kerberos-Storage-Capture", "IPCamera")
									req.Header.Set("X-Kerberos-Storage-Directory", directory)

									var client *http.Client
									if os.Getenv("AGENT_TLS_INSECURE") == "true" {
										tr := &http.Transport{
											TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
										}
										client = &http.Client{Transport: tr, CheckRedirect: rejectVerificationRedirect}
									} else {
										client = &http.Client{CheckRedirect: rejectVerificationRedirect}
									}

									resp, err := client.Do(req)

									if err == nil {
										if resp != nil {
											body, err := io.ReadAll(resp.Body)
											defer resp.Body.Close()
											if err == nil {
												if resp.StatusCode == 200 {
													log.WithFields(log.Fields{
														"component": "cloud",
														"event":     "persistence_verified",
														"storage":   "primary",
													}).Info("Vault persistence credentials verified")
													c.JSON(200, models.APIResponse{
														Data: body,
													})
												} else {
													msg := "cloud.VerifyPersistence(kerberosvault): Something went wrong while verifying your persistence settings. Make sure your provider is the same as the storage provider in your Kerberos Vault, and the relevant storage provider is configured properly."
													log.Error(msg)
													c.JSON(400, models.APIResponse{
														Data: msg,
													})
												}
											}
										}
									} else {
										msg := "cloud.VerifyPersistence(kerberosvault): Upload of fake recording failed: " + err.Error()
										log.Error(msg)
										c.JSON(400, models.APIResponse{
											Data: msg,
										})
									}
								} else {
									msg := "cloud.VerifyPersistence(kerberosvault): Something went wrong while creating /storage POST request." + err.Error()
									log.Error(msg)
									c.JSON(400, models.APIResponse{
										Data: msg,
									})
								}
							} else {
								msg := "cloud.VerifyPersistence(kerberosvault): Provider and/or directory is missing from the request."
								log.Error(msg)
								c.JSON(400, models.APIResponse{
									Data: msg,
								})
							}
						} else {
							msg := "cloud.VerifyPersistence(kerberosvault): Something went wrong while verifying storage credentials."
							log.WithFields(log.Fields{
								"component":      "cloud",
								"event":          "persistence_verification_rejected",
								"response_bytes": len(body),
								"storage":        "primary",
							}).Error("Vault persistence credential verification rejected")
							c.JSON(400, models.APIResponse{
								Data: msg,
							})
						}
					} else {
						msg := "cloud.VerifyPersistence(kerberosvault): Something went wrong while verifying storage credentials:" + err.Error()
						log.Error(msg)
						c.JSON(400, models.APIResponse{
							Data: msg,
						})
					}
				} else {
					msg := "cloud.VerifyPersistence(kerberosvault): Something went wrong while verifying storage credentials:" + err.Error()
					log.Error(msg)
					c.JSON(400, models.APIResponse{
						Data: msg,
					})
				}
			} else {
				msg := "cloud.VerifyPersistence(kerberosvault): please fill-in the required Kerberos Vault credentials."
				log.Error(msg)
				c.JSON(400, models.APIResponse{
					Data: msg,
				})
			}
		}
	} else {
		msg := "cloud.VerifyPersistence(): no persistence was specified, so there is nothing to verify"
		log.Error(msg)
		c.JSON(400, models.APIResponse{
			Data: msg,
		})
	}
}

// configuredVerificationURI only lets a verify request reach the endpoint that
// is already saved in the agent configuration. It returns the saved value, not
// the requested one, so credentials are never sent to a URI from the request body.
func configuredVerificationURI(target, requested, configured string) (string, error) {
	requested = strings.TrimRight(strings.TrimSpace(requested), "/")
	configured = strings.TrimRight(strings.TrimSpace(configured), "/")
	if configured == "" {
		return "", errors.New("save the " + target + " URI before verifying it")
	}
	if requested != configured {
		return "", errors.New("the " + target + " URI does not match the saved configuration; save it before verifying")
	}
	return configured, nil
}

func configuredHubVerificationURI(requested, configured string) (string, error) {
	return configuredVerificationURI("Hub", requested, configured)
}

func configuredVaultVerificationURI(requested, configured string) (string, error) {
	return configuredVerificationURI("Kerberos Vault", requested, configured)
}

func rejectVerificationRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func hubPersistenceVerificationError(statusCode int) string {
	reason := "Kerberos Hub rejected upload authorization"
	switch statusCode {
	case http.StatusBadRequest:
		reason += ": the credentials or device/project assignment are invalid, or the storage limit was reached"
	case http.StatusUnauthorized:
		reason += ": the account has no active subscription or the subscription expired"
	case http.StatusForbidden:
		reason += ": the device is muted"
	case http.StatusTooManyRequests:
		reason += ": the organisation reached its upload limit for this period"
	}
	return "cloud.VerifyPersistence(kerberoshub): " + reason + " (HTTP " + strconv.Itoa(statusCode) + ")"
}

// VerifySecondaryPersistence godoc
// @Router /api/persistence/secondary/verify [post]
// @ID verify-secondary-persistence
// @Security Bearer
// @securityDefinitions.apikey Bearer
// @in header
// @name Authorization
// @Tags persistence
// @Param config body models.Config true "Config"
// @Summary Will verify the secondary persistence.
// @Description Will verify the secondary persistence.
// @Success 200 {object} models.APIResponse
func VerifySecondaryPersistence(c *gin.Context, configDirectory, configuredVaultURI string) {

	var config models.Config
	err := c.BindJSON(&config)
	if err != nil || config.Cloud != "" {

		if config.Cloud == "kstorage" || config.Cloud == "kerberosvault" {

			if config.KStorageSecondary == nil {
				msg := "cloud.VerifySecondaryPersistence(kerberosvault): please fill-in the required Kerberos Vault credentials."
				log.Error(msg)
				c.JSON(400, models.APIResponse{
					Data: msg,
				})

			} else {

				uri := config.KStorageSecondary.URI
				accessKey := config.KStorageSecondary.AccessKey
				secretAccessKey := config.KStorageSecondary.SecretAccessKey
				directory := config.KStorageSecondary.Directory
				provider := config.KStorageSecondary.Provider

				if err == nil && uri != "" && accessKey != "" && secretAccessKey != "" {
					vaultURI, uriErr := configuredVaultVerificationURI(uri, configuredVaultURI)
					if uriErr != nil {
						msg := "cloud.VerifySecondaryPersistence(kerberosvault): " + uriErr.Error()
						log.Error(msg)
						c.JSON(http.StatusBadRequest, models.APIResponse{
							Data: msg,
						})
						return
					}

					var client *http.Client
					if os.Getenv("AGENT_TLS_INSECURE") == "true" {
						tr := &http.Transport{
							TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
						}
						client = &http.Client{Transport: tr, CheckRedirect: rejectVerificationRedirect}
					} else {
						client = &http.Client{CheckRedirect: rejectVerificationRedirect}
					}

					req, err := http.NewRequest("POST", vaultURI+"/ping", nil)
					if err == nil {
						req.Header.Add("X-Kerberos-Storage-AccessKey", accessKey)
						req.Header.Add("X-Kerberos-Storage-SecretAccessKey", secretAccessKey)
						resp, err := client.Do(req)

						if err == nil {
							body, err := io.ReadAll(resp.Body)
							defer resp.Body.Close()
							if err == nil && resp.StatusCode == http.StatusOK {

								if provider != "" || directory != "" {

									// Generate a random name.
									timestamp := time.Now().Unix()
									fileName := strconv.FormatInt(timestamp, 10) +
										"_6-967003_" + config.Name + "_200-200-400-400_24_769.mp4"

									// Open test-480p.mp4
									file, err := os.Open(configDirectory + "/data/test-480p.mp4")
									if err != nil {
										msg := "cloud.VerifyPersistence(kerberosvault): error reading test-480p.mp4: " + err.Error()
										log.Error(msg)
										c.JSON(400, models.APIResponse{
											Data: msg,
										})
									}
									defer file.Close()

									req, err := http.NewRequest("POST", vaultURI+"/storage", file)
									if err == nil {

										req.Header.Set("Content-Type", "video/mp4")
										req.Header.Set("X-Kerberos-Storage-CloudKey", config.HubKey)
										req.Header.Set("X-Kerberos-Storage-AccessKey", accessKey)
										req.Header.Set("X-Kerberos-Storage-SecretAccessKey", secretAccessKey)
										req.Header.Set("X-Kerberos-Storage-Provider", provider)
										req.Header.Set("X-Kerberos-Storage-FileName", fileName)
										req.Header.Set("X-Kerberos-Storage-Device", config.Key)
										req.Header.Set("X-Kerberos-Storage-Capture", "IPCamera")
										req.Header.Set("X-Kerberos-Storage-Directory", directory)

										var client *http.Client
										if os.Getenv("AGENT_TLS_INSECURE") == "true" {
											tr := &http.Transport{
												TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
											}
											client = &http.Client{Transport: tr, CheckRedirect: rejectVerificationRedirect}
										} else {
											client = &http.Client{CheckRedirect: rejectVerificationRedirect}
										}

										resp, err := client.Do(req)

										if err == nil {
											if resp != nil {
												body, err := io.ReadAll(resp.Body)
												defer resp.Body.Close()
												if err == nil {
													if resp.StatusCode == 200 {
														log.WithFields(log.Fields{
															"component": "cloud",
															"event":     "persistence_verified",
															"storage":   "secondary",
														}).Info("Vault persistence credentials verified")
														c.JSON(200, models.APIResponse{
															Data: body,
														})
													} else {
														msg := "cloud.VerifySecondaryPersistence(kerberosvault): Something went wrong while verifying your persistence settings. Make sure your provider is the same as the storage provider in your Kerberos Vault, and the relevant storage provider is configured properly."
														log.Error(msg)
														c.JSON(400, models.APIResponse{
															Data: msg,
														})
													}
												}
											}
										} else {
											msg := "cloud.VerifySecondaryPersistence(kerberosvault): Upload of fake recording failed: " + err.Error()
											log.Error(msg)
											c.JSON(400, models.APIResponse{
												Data: msg,
											})
										}
									} else {
										msg := "cloud.VerifySecondaryPersistence(kerberosvault): Something went wrong while creating /storage POST request." + err.Error()
										log.Error(msg)
										c.JSON(400, models.APIResponse{
											Data: msg,
										})
									}
								} else {
									msg := "cloud.VerifySecondaryPersistence(kerberosvault): Provider and/or directory is missing from the request."
									log.Error(msg)
									c.JSON(400, models.APIResponse{
										Data: msg,
									})
								}
							} else {
								msg := "cloud.VerifySecondaryPersistence(kerberosvault): Something went wrong while verifying storage credentials."
								log.WithFields(log.Fields{
									"component":      "cloud",
									"event":          "persistence_verification_rejected",
									"response_bytes": len(body),
									"storage":        "secondary",
								}).Error("Vault persistence credential verification rejected")
								c.JSON(400, models.APIResponse{
									Data: msg,
								})
							}
						} else {
							msg := "cloud.VerifySecondaryPersistence(kerberosvault): Something went wrong while verifying storage credentials:" + err.Error()
							log.Error(msg)
							c.JSON(400, models.APIResponse{
								Data: msg,
							})
						}
					} else {
						msg := "cloud.VerifySecondaryPersistence(kerberosvault): Something went wrong while verifying storage credentials:" + err.Error()
						log.Error(msg)
						c.JSON(400, models.APIResponse{
							Data: msg,
						})
					}
				} else {
					msg := "cloud.VerifySecondaryPersistence(kerberosvault): please fill-in the required Kerberos Vault credentials."
					log.Error(msg)
					c.JSON(400, models.APIResponse{
						Data: msg,
					})
				}
			}
		}
	} else {
		msg := "cloud.VerifySecondaryPersistence(): no secondary persistence was specified, so there is nothing to verify"
		log.Error(msg)
		c.JSON(400, models.APIResponse{
			Data: msg,
		})
	}
}
