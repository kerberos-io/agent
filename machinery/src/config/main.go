package config

import (
	"context"
	"encoding/json"
	"errors"
	"io/ioutil"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/InVisionApp/conjungo"
	"github.com/kerberos-io/agent/machinery/src/database"
	"github.com/kerberos-io/agent/machinery/src/models"
	log "github.com/sirupsen/logrus"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const factoryConfigRetryDelay = 5 * time.Second

func newFactoryConfigReadContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), database.TIMEOUT)
}

func isRetryableFactoryConfigReadError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err) || mongo.IsNetworkError(err)
}

func readFactoryConfig(collection *mongo.Collection, filter bson.M, destination *models.Config) error {
	for {
		ctx, cancel := newFactoryConfigReadContext()
		err := collection.FindOne(ctx, filter).Decode(destination)
		cancel()
		if !isRetryableFactoryConfigReadError(err) {
			return err
		}

		log.Warn("Factory configuration read timed out or lost its database connection; retrying.")
		time.Sleep(factoryConfigRetryDelay)
	}
}

// ReadUserConfig Reads the user configuration of the Kerberos Open Source instance.
// This will return a models.User struct including the username, password,
// selected language, and if the installation was completed or not.
func ReadUserConfig(configDirectory string) (userConfig models.User) {
	for {
		jsonFile, err := os.Open(configDirectory + "/data/config/user.json")
		if err != nil {
			log.Error("Config file is not found " + configDirectory + "/data/config/user.json, trying again in 5s: " + err.Error())
			time.Sleep(5 * time.Second)
		} else {
			log.Info("Successfully Opened user.json")
			byteValue, _ := ioutil.ReadAll(jsonFile)
			err = json.Unmarshal(byteValue, &userConfig)
			if err != nil {
				log.Error("JSON file not valid: " + err.Error())
			} else {
				jsonFile.Close()
				break
			}
			time.Sleep(5 * time.Second)
		}
		jsonFile.Close()
	}

	return
}

func OpenConfig(configDirectory string, configuration *models.Configuration) {

	// We are checking which deployment this is running, so we can load
	// into the configuration as expected.

	if os.Getenv("DEPLOYMENT") == "factory" || os.Getenv("MACHINERY_ENVIRONMENT") == "kubernetes" {

		// Factory deployment means that configuration is stored in MongoDB
		// Multiple agents have there configuration stored, and can benefit from
		// the concept of a global concept.

		// Write to mongodb
		client := database.New()

		db := client.Client.Database(database.DatabaseName)
		collection := db.Collection("configuration")

		var globalConfig models.Config
		err := readFactoryConfig(collection, bson.M{
			"type": "global",
		}, &globalConfig)
		if err != nil {
			log.Error("Could not find global configuration, using default configuration.")
			panic("Could not find global configuration, using default configuration.")
		}
		if globalConfig.Type != "global" {
			log.Error("Could not find global configuration, might missed the mongodb connection.")
			panic("Could not find global configuration, might missed the mongodb connection.")
		}

		configuration.GlobalConfig = globalConfig

		var customConfig models.Config
		deploymentName := os.Getenv("DEPLOYMENT_NAME")
		err = readFactoryConfig(collection, bson.M{
			"type": "config",
			"name": deploymentName,
		}, &customConfig)
		if err != nil {
			log.Error("Could not find configuration for " + deploymentName + ", using global configuration.")
			customConfig = models.Config{}
		} else if customConfig.Type != "config" {
			log.Error("Custom configuration has an invalid type, using global configuration.")
			customConfig = models.Config{}
		}
		configuration.CustomConfig = customConfig

		// We will merge both configs in a single config file.
		// Read again from database but this store overwrite the same object.

		opts := conjungo.NewOptions()
		opts.SetTypeMergeFunc(
			reflect.TypeOf(""),
			func(t, s reflect.Value, o *conjungo.Options) (reflect.Value, error) {
				targetStr, _ := t.Interface().(string)
				sourceStr, _ := s.Interface().(string)
				finalStr := targetStr
				if sourceStr != "" {
					finalStr = sourceStr
				}
				return reflect.ValueOf(finalStr), nil
			},
		)

		// Reset main configuration Config.
		configuration.Config = models.Config{}

		// Merge the global settings in the main config
		conjungo.Merge(&configuration.Config, configuration.GlobalConfig, opts)

		// Now we might override some settings with the custom config
		conjungo.Merge(&configuration.Config, configuration.CustomConfig, opts)

		// Merge Kerberos Vault settings
		var kerberosvault models.KStorage
		conjungo.Merge(&kerberosvault, configuration.GlobalConfig.KStorage, opts)
		conjungo.Merge(&kerberosvault, configuration.CustomConfig.KStorage, opts)
		configuration.Config.KStorage = &kerberosvault

		// Merge Secondary Kerberos Vault settings
		var kerberosvaultSecondary models.KStorage
		conjungo.Merge(&kerberosvaultSecondary, configuration.GlobalConfig.KStorageSecondary, opts)
		conjungo.Merge(&kerberosvaultSecondary, configuration.CustomConfig.KStorageSecondary, opts)
		configuration.Config.KStorageSecondary = &kerberosvaultSecondary

		// Merge Kerberos S3 settings
		var s3 models.S3
		conjungo.Merge(&s3, configuration.GlobalConfig.S3, opts)
		conjungo.Merge(&s3, configuration.CustomConfig.S3, opts)
		configuration.Config.S3 = &s3

		// Merge S3-compatible storage settings
		var s3Compatible models.S3Compat
		conjungo.Merge(&s3Compatible, configuration.GlobalConfig.S3Compatible, opts)
		conjungo.Merge(&s3Compatible, configuration.CustomConfig.S3Compatible, opts)
		configuration.Config.S3Compatible = &s3Compatible

		// Merge Encryption settings
		var encryption models.Encryption
		conjungo.Merge(&encryption, configuration.GlobalConfig.Encryption, opts)
		conjungo.Merge(&encryption, configuration.CustomConfig.Encryption, opts)
		configuration.Config.Encryption = &encryption

		// Merge timetable manually because it's an array
		configuration.Config.Timetable = configuration.CustomConfig.Timetable

		// Cleanup
		opts = nil

	} else if os.Getenv("DEPLOYMENT") == "" || os.Getenv("DEPLOYMENT") == "agent" {

		// Local deployment means we do a stand-alone installation
		// Configuration is stored into a json file, and there is only 1 agent.

		// Open device config
		for {
			configPath := configDirectory + "/data/config/config.json"
			jsonFile, err := os.Open(configPath)
			if err != nil {
				log.WithError(err).WithFields(log.Fields{
					"component":      "config",
					"event":          "configuration_open_failed",
					"retry_delay_ms": 5000,
				}).Warn("Configuration file unavailable; retrying")
				time.Sleep(5 * time.Second)
			} else {
				log.WithFields(log.Fields{
					"component": "config",
					"event":     "configuration_opened",
				}).Info("Configuration file opened")
				byteValue, _ := ioutil.ReadAll(jsonFile)
				err = json.Unmarshal(byteValue, &configuration.Config)
				jsonFile.Close()
				if err != nil {
					log.Error("JSON file not valid: " + err.Error())
				} else {
					err = json.Unmarshal(byteValue, &configuration.CustomConfig)
					if err != nil {
						log.Error("JSON file not valid: " + err.Error())
					} else {
						break
					}
				}
				time.Sleep(5 * time.Second)
			}
			jsonFile.Close()
		}
	}
	return
}

// OverrideWithEnvironmentVariables builds the effective configuration from the
// environment variables.
//
// In ConfigMap/standalone mode (DEPLOYMENT empty or "agent") the global
// configuration is delivered as GLOBAL_AGENT_* environment variables and the
// per-agent configuration as AGENT_* environment variables. We parse them into
// the separate global and custom configurations and build the effective
// configuration as "global overridden by custom", mirroring the MongoDB-backed
// factory behaviour. This keeps the global and per-agent (custom) configuration
// separated so the factory edit page can distinguish inherited global settings
// from per-agent overrides.
func OverrideWithEnvironmentVariables(configuration *models.Configuration) {
	if os.Getenv("DEPLOYMENT") == "" || os.Getenv("DEPLOYMENT") == "agent" {
		initConfigPointers(&configuration.Config)

		// Parse the global configuration from the GLOBAL_AGENT_* variables.
		globalWrap := &models.Configuration{Config: configuration.GlobalConfig}
		initConfigPointers(&globalWrap.Config)
		applyAgentEnvVars(globalWrap, "GLOBAL_", false)
		configuration.GlobalConfig = globalWrap.Config

		// Parse the per-agent (custom) configuration from the AGENT_* variables.
		// In ConfigMap mode the per-agent overrides are delivered exclusively
		// through AGENT_* environment variables, so we must start from an empty
		// configuration rather than the bundled config.json that OpenConfig loaded
		// into CustomConfig. Otherwise defaults from that file (e.g. cloud="s3")
		// would leak into the custom config and be mistaken for explicit per-agent
		// overrides, hiding inherited global settings (the factory edit page would
		// show the local default instead of the inherited global persistence).
		customBase := configuration.CustomConfig
		if isConfigMapMode() {
			customBase = models.Config{}
		}
		customWrap := &models.Configuration{Config: customBase}
		initConfigPointers(&customWrap.Config)
		applyAgentEnvVars(customWrap, "", false)
		configuration.CustomConfig = customWrap.Config

		// Build the effective configuration: global base, then per-agent
		// overrides on top. Defaults (e.g. signing) are applied on the last
		// pass only.
		applyAgentEnvVars(configuration, "GLOBAL_", false)
		applyAgentEnvVars(configuration, "", true)
	} else {
		// Factory/MongoDB mode: the global and custom configurations are already
		// loaded and merged from MongoDB; we only override the effective
		// configuration with any AGENT_* environment variables.
		applyAgentEnvVars(configuration, "", true)
	}
}

// isConfigMapMode reports whether the agent is running in ConfigMap mode, i.e.
// whether a global configuration layer is delivered separately through
// GLOBAL_AGENT_* environment variables. In that mode the per-agent (custom)
// configuration must be built solely from the AGENT_* overrides and must not be
// seeded with the bundled config.json defaults, so that inherited global
// settings remain distinguishable from explicit per-agent overrides.
func isConfigMapMode() bool {
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "GLOBAL_AGENT_") {
			return true
		}
	}
	return false
}

// initConfigPointers ensures all pointer sub-structs are non-nil so that the
// environment-variable parsing can assign into them without dereferencing a nil
// pointer.
func initConfigPointers(config *models.Config) {
	if config.KStorage == nil {
		config.KStorage = &models.KStorage{}
	}
	if config.KStorageSecondary == nil {
		config.KStorageSecondary = &models.KStorage{}
	}
	if config.S3 == nil {
		config.S3 = &models.S3{}
	}
	if config.Encryption == nil {
		config.Encryption = &models.Encryption{}
	}
	if config.Signing == nil {
		config.Signing = &models.Signing{}
	}
	if config.Dropbox == nil {
		config.Dropbox = &models.Dropbox{}
	}
	if config.S3Compatible == nil {
		config.S3Compatible = &models.S3Compat{}
	}
	if config.Region == nil {
		config.Region = &models.Region{}
	}
}

// parseRegionPolygons parses the AGENT_REGION_POLYGON value into motion
// regions. Points are "x,y" pairs separated by ";", and several polygons can
// be given separated by "|", e.g. "0,0;10,0;10,10|20,20;30,20;30,30". Each
// part becomes its own polygon, with IDs "0", "1", ... assigned in order.
// Invalid points are ignored, and empty parts or parts with fewer than 3 valid
// points are skipped.
func parseRegionPolygons(value string) []models.Polygon {
	polygons := []models.Polygon{}
	for _, part := range strings.Split(value, "|") {
		var coordinates []models.Coordinate
		for _, pair := range strings.Split(part, ";") {
			xy := strings.Split(strings.TrimSpace(pair), ",")
			if len(xy) != 2 {
				continue
			}
			x, errX := strconv.ParseFloat(strings.TrimSpace(xy[0]), 64)
			y, errY := strconv.ParseFloat(strings.TrimSpace(xy[1]), 64)
			if errX != nil || errY != nil {
				continue
			}
			coordinates = append(coordinates, models.Coordinate{X: x, Y: y})
		}
		if len(coordinates) < 3 {
			continue
		}
		polygons = append(polygons, models.Polygon{
			ID:          strconv.Itoa(len(polygons)),
			Coordinates: coordinates,
		})
	}
	return polygons
}

// applyAgentEnvVars applies the AGENT_* environment variables (optionally
// carrying the given prefix, e.g. "GLOBAL_") onto configuration.Config. When
// applyDefaults is true, defaults (such as the signing key) are applied after
// parsing; this should only be done for the effective configuration.
func applyAgentEnvVars(configuration *models.Configuration, prefix string, applyDefaults bool) {
	environmentVariables := os.Environ()

	if prefix == "" {
		if deploymentName := os.Getenv("DEPLOYMENT_NAME"); deploymentName != "" {
			configuration.Config.Name = deploymentName
			if configuration.Config.FriendlyName == "" {
				configuration.Config.FriendlyName = deploymentName
			}
		}
	}

	// Initialize the configuration for some new fields.
	if configuration.Config.KStorageSecondary == nil {
		configuration.Config.KStorageSecondary = &models.KStorage{}
	}
	if configuration.Config.S3Compatible == nil {
		configuration.Config.S3Compatible = &models.S3Compat{}
	}

	for _, env := range environmentVariables {
		fullKey := strings.SplitN(env, "=", 2)[0]
		if strings.HasPrefix(fullKey, prefix+"AGENT_") && !(prefix == "" && strings.HasPrefix(fullKey, "GLOBAL_AGENT_")) {
			key := strings.TrimPrefix(fullKey, prefix)
			value := os.Getenv(fullKey)
			switch key {

			/* General configuration */
			case "AGENT_KEY":
				configuration.Config.Key = value
				break
			case "AGENT_NAME":
				configuration.Config.FriendlyName = value
				break
			case "AGENT_TIMEZONE":
				configuration.Config.Timezone = value
				break
			case "AGENT_OFFLINE":
				configuration.Config.Offline = value
				break
			case "AGENT_AUTO_CLEAN":
				configuration.Config.AutoClean = value
				break
			case "AGENT_AUTO_CLEAN_MAX_SIZE":
				size, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					configuration.Config.MaxDirectorySize = size
				}
				break
			case "AGENT_AUTO_CLEAN_MIN_FREE_SPACE":
				size, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					configuration.Config.MinFreeSpace = size
				}
				break

			/* Camera configuration */
			case "AGENT_CAPTURE_IPCAMERA_RTSP":
				configuration.Config.Capture.IPCamera.RTSP = value
				break

			case "AGENT_CAPTURE_IPCAMERA_RTSP_TRANSPORT":
				configuration.Config.Capture.IPCamera.RTSPTransport = value
				break

			case "AGENT_CAPTURE_IPCAMERA_SUB_RTSP":
				configuration.Config.Capture.IPCamera.SubRTSP = value
				break

			/* Base width and height for the liveview and motion regions */
			case "AGENT_CAPTURE_IPCAMERA_BASE_WIDTH":
				configuration.Config.Capture.IPCamera.BaseWidth, _ = strconv.Atoi(value)
				break
			case "AGENT_CAPTURE_IPCAMERA_BASE_HEIGHT":
				configuration.Config.Capture.IPCamera.BaseHeight, _ = strconv.Atoi(value)
				break

			/* ONVIF connnection settings */
			case "AGENT_CAPTURE_IPCAMERA_ONVIF":
				configuration.Config.Capture.IPCamera.ONVIF = value
				break
			case "AGENT_CAPTURE_IPCAMERA_ONVIF_XADDR":
				configuration.Config.Capture.IPCamera.ONVIFXAddr = value
				break
			case "AGENT_CAPTURE_IPCAMERA_ONVIF_USERNAME":
				configuration.Config.Capture.IPCamera.ONVIFUsername = value
				break
			case "AGENT_CAPTURE_IPCAMERA_ONVIF_PASSWORD":
				configuration.Config.Capture.IPCamera.ONVIFPassword = value
				break
			case "AGENT_CAPTURE_IPCAMERA_ONVIF_CHANNEL":
				configuration.Config.Capture.IPCamera.ONVIFChannel, _ = strconv.Atoi(value)
				break
			case "AGENT_CAPTURE_IPCAMERA_ONVIF_PTZ_SPEED":
				// Speed (0-1) of absolute PTZ moves and presets; anything
				// outside (0, 1] falls back to full speed.
				speed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err == nil {
					configuration.Config.Capture.IPCamera.ONVIFPTZSpeed = models.NormalizePTZSpeed(speed)
				}
				break

			/* Recording mode */
			case "AGENT_CAPTURE_RECORDING":
				configuration.Config.Capture.Recording = value
				break
			case "AGENT_CAPTURE_CONTINUOUS":
				configuration.Config.Capture.Continuous = value
				break
			case "AGENT_CAPTURE_LIVEVIEW":
				configuration.Config.Capture.Liveview = value
				break
			case "AGENT_CAPTURE_MOTION":
				configuration.Config.Capture.Motion = value
				break
			case "AGENT_CAPTURE_ONVIF_MOTION":
				configuration.Config.Capture.ONVIFMotion = value
				break
			case "AGENT_CAPTURE_SNAPSHOTS":
				configuration.Config.Capture.Snapshots = value
				break
			case "AGENT_CAPTURE_PRERECORDING":
				duration, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					configuration.Config.Capture.PreRecording = duration
				}
				break
			case "AGENT_CAPTURE_POSTRECORDING":
				duration, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					configuration.Config.Capture.PostRecording = duration
				}
				break
			case "AGENT_CAPTURE_MAXLENGTH":
				duration, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					configuration.Config.Capture.MaxLengthRecording = duration
				}
				break
			case "AGENT_CAPTURE_PIXEL_CHANGE":
				count, err := strconv.Atoi(value)
				if err == nil {
					configuration.Config.Capture.PixelChangeThreshold = &count
				}
				break
			case "AGENT_CAPTURE_FRAGMENTED":
				configuration.Config.Capture.Fragmented = value
				break
			case "AGENT_CAPTURE_FRAGMENTED_DURATION":
				duration, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					configuration.Config.Capture.FragmentedDuration = duration
				}
				break

			/* Conditions */

			case "AGENT_TIME":
				configuration.Config.Time = value
				break
			case "AGENT_TIMETABLE":
				var timetable []*models.Timetable

				// Convert value to timetable array with (start1, end1, start2, end2)
				// Where days are limited by ; and time by ,
				// su;mo;tu;we;th;fr;sa
				// 0,43199,43200,86400;0,43199,43200,86400

				// Split days
				daysString := strings.Split(value, ";")
				for _, dayString := range daysString {
					// Split time
					timeString := strings.Split(dayString, ",")
					if len(timeString) == 4 {
						start1, err := strconv.ParseInt(timeString[0], 10, 64)
						if err != nil {
							continue
						}
						end1, err := strconv.ParseInt(timeString[1], 10, 64)
						if err != nil {
							continue
						}
						start2, err := strconv.ParseInt(timeString[2], 10, 64)
						if err != nil {
							continue
						}
						end2, err := strconv.ParseInt(timeString[3], 10, 64)
						if err != nil {
							continue
						}
						timetable = append(timetable, &models.Timetable{
							Start1: int(start1),
							End1:   int(end1),
							Start2: int(start2),
							End2:   int(end2),
						})
					}
				}
				configuration.Config.Timetable = timetable
				break

			case "AGENT_REGION_POLYGON":
				// One or more polygons: "x,y;x,y;x,y|x,y;x,y;x,y"
				configuration.Config.Region.Polygon = parseRegionPolygons(value)
				// The polygons are in the coordinate space the environment
				// says, never the one of the region they replace (e.g. the
				// bundled config.json is normalized, while env polygons
				// without AGENT_REGION_COORDINATE_SPACE are legacy pixels).
				configuration.Config.Region.CoordinateSpace = strings.TrimSpace(os.Getenv(prefix + "AGENT_REGION_COORDINATE_SPACE"))
				break
			case "AGENT_REGION_COORDINATE_SPACE":
				// How AGENT_REGION_POLYGON is expressed: "normalized" (0-1
				// fractions of the frame), or empty/"pixels" for legacy
				// base-frame pixels.
				configuration.Config.Region.CoordinateSpace = strings.TrimSpace(value)
				break

			/* MQTT settings for bi-directional communication */
			case "AGENT_MQTT_URI":
				configuration.Config.MQTTURI = value
				break
			case "AGENT_MQTT_USERNAME":
				configuration.Config.MQTTUsername = value
				break
			case "AGENT_MQTT_PASSWORD":
				configuration.Config.MQTTPassword = value
				break

			/* MQTT chunking of low-resolution images into multiple messages */
			case "AGENT_CAPTURE_LIVEVIEW_CHUNKING":
				configuration.Config.Capture.LiveviewChunking = value
				break

			/* Real-time streaming of keyframes to a MQTT topic */
			case "AGENT_REALTIME_PROCESSING":
				configuration.Config.RealtimeProcessing = value
				break
			case "AGENT_REALTIME_PROCESSING_TOPIC":
				configuration.Config.RealtimeProcessingTopic = value
				break

			/* WebRTC settings for live-streaming (remote) */
			case "AGENT_STUN_URI":
				configuration.Config.STUNURI = value
				break
			case "AGENT_FORCE_TURN":
				configuration.Config.ForceTurn = value
				break
			case "AGENT_TURN_URI":
				configuration.Config.TURNURI = value
				break
			case "AGENT_TURN_USERNAME":
				configuration.Config.TURNUsername = value
				break
			case "AGENT_TURN_PASSWORD":
				configuration.Config.TURNPassword = value
				break

			/* MoQ (Media over QUIC) settings for live-streaming (remote) */
			case "AGENT_LIVE_MOQ_ENABLED":
				configuration.Config.MoQEnabled = value
				break
			case "AGENT_LIVE_MOQ_URL":
				configuration.Config.MoQURL = value
				break
			case "AGENT_LIVE_MOQ_QUALITY":
				configuration.Config.MoQQuality = value
				break

			/* Cloud settings for persisting recordings */
			case "AGENT_CLOUD":
				configuration.Config.Cloud = value
				break

			case "AGENT_REMOVE_AFTER_UPLOAD":
				configuration.Config.RemoveAfterUpload = value
				break

			/* When connected and storing in Kerberos Hub (SAAS) */
			case "AGENT_HUB_ENCRYPTION":
				configuration.Config.HubEncryption = value
				break
			case "AGENT_HUB_URI":
				configuration.Config.HubURI = value
				break
			case "AGENT_HUB_KEY":
				configuration.Config.HubKey = value
				break
			case "AGENT_HUB_PRIVATE_KEY":
				configuration.Config.HubPrivateKey = value
				break
			case "AGENT_HUB_SITE":
				configuration.Config.HubSite = value
				break
			case "AGENT_HUB_REGION":
				configuration.Config.S3.Region = value
				break

			/* When storing in a Vault */
			case "AGENT_KERBEROSVAULT_URI":
				configuration.Config.KStorage.URI = value
				break
			case "AGENT_KERBEROSVAULT_ACCESS_KEY":
				configuration.Config.KStorage.AccessKey = value
				break
			case "AGENT_KERBEROSVAULT_SECRET_KEY":
				configuration.Config.KStorage.SecretAccessKey = value
				break
			case "AGENT_KERBEROSVAULT_PROVIDER":
				configuration.Config.KStorage.Provider = value
				break
			case "AGENT_KERBEROSVAULT_DIRECTORY":
				configuration.Config.KStorage.Directory = value
				break
			case "AGENT_KERBEROSVAULT_CUSTOM_HEADERS":
				configuration.Config.KStorage.CustomHeaders = value
				break

			/* Retry policy and timeout */
			case "AGENT_KERBEROSVAULT_MAX_RETRIES":
				maxRetries, err := strconv.Atoi(value)
				if err == nil {
					configuration.Config.KStorage.MaxRetries = maxRetries
				}
				break
			case "AGENT_KERBEROSVAULT_TIMEOUT":
				timeout, err := strconv.Atoi(value)
				if err == nil {
					configuration.Config.KStorage.Timeout = timeout
				}
				break

			/* When storing in a secondary Vault */
			case "AGENT_KERBEROSVAULT_SECONDARY_URI":
				configuration.Config.KStorageSecondary.URI = value
				break
			case "AGENT_KERBEROSVAULT_SECONDARY_ACCESS_KEY":
				configuration.Config.KStorageSecondary.AccessKey = value
				break
			case "AGENT_KERBEROSVAULT_SECONDARY_SECRET_KEY":
				configuration.Config.KStorageSecondary.SecretAccessKey = value
				break
			case "AGENT_KERBEROSVAULT_SECONDARY_PROVIDER":
				configuration.Config.KStorageSecondary.Provider = value
				break
			case "AGENT_KERBEROSVAULT_SECONDARY_DIRECTORY":
				configuration.Config.KStorageSecondary.Directory = value
				break
			case "AGENT_KERBEROSVAULT_SECONDARY_CUSTOM_HEADERS":
				configuration.Config.KStorageSecondary.CustomHeaders = value
				break

			/* When storing in dropbox */
			case "AGENT_DROPBOX_ACCESS_TOKEN":
				configuration.Config.Dropbox.AccessToken = value
				break
			case "AGENT_DROPBOX_DIRECTORY":
				configuration.Config.Dropbox.Directory = value
				break

			/* When storing in AWS S3 or another S3-compatible storage */
			case "AGENT_S3COMPATIBLE_ENDPOINT":
				configuration.Config.S3Compatible.Endpoint = value
				break
			case "AGENT_S3COMPATIBLE_REGION":
				configuration.Config.S3Compatible.Region = value
				break
			case "AGENT_S3COMPATIBLE_BUCKET":
				configuration.Config.S3Compatible.Bucket = value
				break
			case "AGENT_S3COMPATIBLE_ACCESS_KEY":
				configuration.Config.S3Compatible.AccessKey = value
				break
			case "AGENT_S3COMPATIBLE_SECRET_KEY":
				configuration.Config.S3Compatible.SecretKey = value
				break
			case "AGENT_S3COMPATIBLE_DIRECTORY":
				configuration.Config.S3Compatible.Directory = value
				break
			case "AGENT_S3COMPATIBLE_ADDRESSING_STYLE":
				configuration.Config.S3Compatible.AddressingStyle = value
				break

			/* When encryption is enabled */
			case "AGENT_ENCRYPTION":
				configuration.Config.Encryption.Enabled = value
				break
			case "AGENT_ENCRYPTION_RECORDINGS":
				configuration.Config.Encryption.Recordings = value
				break
			case "AGENT_ENCRYPTION_FINGERPRINT":
				configuration.Config.Encryption.Fingerprint = value
				break
			case "AGENT_ENCRYPTION_PRIVATE_KEY":
				encryptionPrivateKey := strings.ReplaceAll(value, "\\n", "\n")
				configuration.Config.Encryption.PrivateKey = encryptionPrivateKey
				break
			case "AGENT_ENCRYPTION_SYMMETRIC_KEY":
				configuration.Config.Encryption.SymmetricKey = value
				break

			/* When signing is enabled */
			case "AGENT_SIGNING":
				configuration.Config.Signing.Enabled = value
				break
			case "AGENT_SIGNING_PRIVATE_KEY":
				signingPrivateKey := strings.ReplaceAll(value, "\\n", "\n")
				configuration.Config.Signing.PrivateKey = signingPrivateKey
				break
			}
		}
	}

	// Motion sensitivity historically used 0 to mean "use the default". Preserve
	// that behaviour for configurations created before this field became a
	// pointer, and also recover invalid negative values. Only apply this to the
	// effective configuration so missing values can still be inherited between
	// the separate global and custom layers.
	if applyDefaults && (configuration.Config.Capture.PixelChangeThreshold == nil || *configuration.Config.Capture.PixelChangeThreshold <= 0) {
		defaultPixelChangeThreshold := 150
		configuration.Config.Capture.PixelChangeThreshold = &defaultPixelChangeThreshold
	}

	// Signing is a new feature, so if empty we set default values. Only applied
	// for the effective configuration (applyDefaults), not for the separate
	// global/custom views.
	if applyDefaults && (configuration.Config.Signing == nil || configuration.Config.Signing.PrivateKey == "") {
		configuration.Config.Signing = &models.Signing{
			Enabled:    "true",
			PrivateKey: "-----BEGIN PRIVATE KEY-----\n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\n-----END PRIVATE KEY-----",
		}
	}

	// When the agent is configured through environment variables the global and
	// custom configurations were already parsed separately (see
	// OverrideWithEnvironmentVariables), so there is no need to mirror the
	// effective configuration into CustomConfig anymore.
}

func SaveConfig(configDirectory string, config models.Config, configuration *models.Configuration, communication *models.Communication) error {
	if !communication.IsConfiguring.IsSet() {
		communication.IsConfiguring.Set()

		// The posted config carries the runtime-resolved base size (see
		// utils.ResolveBaseDimensions). Persist the configured base size
		// instead, so the coordinate space the region polygons are drawn in
		// doesn't change when the config is saved.
		config.Capture.IPCamera.BaseWidth = configuration.CustomConfig.Capture.IPCamera.BaseWidth
		config.Capture.IPCamera.BaseHeight = configuration.CustomConfig.Capture.IPCamera.BaseHeight

		// Store the motion region normalized (0-1). A legacy region is in
		// pixels of the base frame the editor drew on, which is the base size
		// resolved for the running stream.
		config.Region = normalizeRegionForStore(config.Region, configuration)

		err := StoreConfig(configDirectory, config)
		if err != nil {
			communication.IsConfiguring.UnSet()
			return err
		}

		if communication.CameraConnected.Load() {
			select {
			case communication.HandleBootstrap <- "restart":
				log.Info("config.main.SaveConfig(): update config, restart agent.")
			case <-time.After(1 * time.Second):
				log.Info("config.main.SaveConfig(): update config, restart agent.")
			}
		}

		communication.IsConfiguring.UnSet()

		return nil
	} else {
		return errors.New("☄ Already reconfiguring")
	}
}

func StoreConfig(configDirectory string, config models.Config) error {

	// Encryption key can be set wrong.
	if config.Encryption != nil {
		encryptionPrivateKey := config.Encryption.PrivateKey
		// Replace \\n by \n
		encryptionPrivateKey = strings.ReplaceAll(encryptionPrivateKey, "\\n", "\n")
		config.Encryption.PrivateKey = encryptionPrivateKey
	}

	// Save into database
	if os.Getenv("DEPLOYMENT") == "factory" || os.Getenv("MACHINERY_ENVIRONMENT") == "kubernetes" {
		// Write to mongodb
		client := database.New()

		db := client.Client.Database(database.DatabaseName)
		collection := db.Collection("configuration")

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := collection.UpdateOne(ctx, bson.M{
			"type": "config",
			"name": os.Getenv("DEPLOYMENT_NAME"),
		}, bson.M{"$set": config})

		return err

		// Save into file
	} else if os.Getenv("DEPLOYMENT") == "" || os.Getenv("DEPLOYMENT") == "agent" {
		res, _ := json.MarshalIndent(config, "", "\t")
		err := ioutil.WriteFile(configDirectory+"/data/config/config.json", res, 0644)
		return err
	}

	return errors.New("Not able to update config")
}
