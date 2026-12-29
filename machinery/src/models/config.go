package models

// A struct which contains the global, local and merged config.
type Configuration struct {
	Name         string
	Port         string
	Config       Config
	CustomConfig Config
	GlobalConfig Config
}

// Config is the highlevel struct which contains all the configuration of
// your Kerberos Open Source instance.
type Config struct {
	Type                    string       `json:"type"`
	Key                     string       `json:"key"`
	Name                    string       `json:"name"`
	FriendlyName            string       `json:"friendly_name"`
	Time                    string       `json:"time" bson:"time"`
	Offline                 string       `json:"offline"`
	AutoClean               string       `json:"auto_clean"`
	RemoveAfterUpload       string       `json:"remove_after_upload"`
	MaxDirectorySize        int64        `json:"max_directory_size"`
	MinFreeSpace            int64        `json:"min_free_space,omitempty"`
	Timezone                string       `json:"timezone"`
	Capture                 Capture      `json:"capture"`
	Timetable               []*Timetable `json:"timetable"`
	Region                  *Region      `json:"region"`
	Cloud                   string       `json:"cloud" bson:"cloud"`
	S3                      *S3          `json:"s3,omitempty" bson:"s3,omitempty"`
	KStorage                *KStorage    `json:"kstorage,omitempty" bson:"kstorage,omitempty"`
	KStorageSecondary       *KStorage    `json:"kstorage_secondary,omitempty" bson:"kstorage_secondary,omitempty"`
	Dropbox                 *Dropbox     `json:"dropbox,omitempty" bson:"dropbox,omitempty"`
	S3Compatible            *S3Compat    `json:"s3compatible,omitempty" bson:"s3compatible,omitempty"`
	MQTTURI                 string       `json:"mqtturi" bson:"mqtturi,omitempty"`
	MQTTUsername            string       `json:"mqtt_username" bson:"mqtt_username"`
	MQTTPassword            string       `json:"mqtt_password" bson:"mqtt_password"`
	STUNURI                 string       `json:"stunuri" bson:"stunuri"`
	ForceTurn               string       `json:"turn_force" bson:"turn_force"`
	TURNURI                 string       `json:"turnuri" bson:"turnuri"`
	TURNUsername            string       `json:"turn_username" bson:"turn_username"`
	TURNPassword            string       `json:"turn_password" bson:"turn_password"`
	MoQEnabled              string       `json:"moq_enabled" bson:"moq_enabled"`   /*live view over Media over QUIC*/
	MoQURL                  string       `json:"moq_url" bson:"moq_url"`           /*relay the Agent publishes to*/
	MoQQuality              string       `json:"moq_quality" bson:"moq_quality"`   /*"high" or "low" for one tier, else both*/
	HeartbeatURI            string       `json:"heartbeaturi" bson:"heartbeaturi"` /*obsolete*/
	HubEncryption           string       `json:"hub_encryption" bson:"hub_encryption"`
	HubURI                  string       `json:"hub_uri" bson:"hub_uri"`
	HubKey                  string       `json:"hub_key" bson:"hub_key"`
	HubPrivateKey           string       `json:"hub_private_key" bson:"hub_private_key"`
	HubSite                 string       `json:"hub_site" bson:"hub_site"`
	ConditionURI            string       `json:"condition_uri" bson:"condition_uri"`
	Encryption              *Encryption  `json:"encryption,omitempty" bson:"encryption,omitempty"`
	Signing                 *Signing     `json:"signing,omitempty" bson:"signing,omitempty"`
	RealtimeProcessing      string       `json:"realtimeprocessing,omitempty" bson:"realtimeprocessing,omitempty"`
	RealtimeProcessingTopic string       `json:"realtimeprocessing_topic" bson:"realtimeprocessing_topic"`
}

// Capture defines which camera type (Id) you are using (IP, USB or Raspberry Pi camera),
// and also contains recording specific parameters.
type Capture struct {
	Name                  string      `json:"name"`
	IPCamera              IPCamera    `json:"ipcamera"`
	USBCamera             USBCamera   `json:"usbcamera"`
	RaspiCamera           RaspiCamera `json:"raspicamera"`
	Recording             string      `json:"recording,omitempty"`
	Snapshots             string      `json:"snapshots,omitempty"`
	Motion                string      `json:"motion,omitempty"`
	Liveview              string      `json:"liveview,omitempty"`
	LiveviewChunking      string      `json:"liveview_chunking,omitempty" bson:"liveview_chunking,omitempty"`
	Continuous            string      `json:"continuous,omitempty"`
	PostRecording         int64       `json:"postrecording"`
	PreRecording          int64       `json:"prerecording"`
	GopSize               int         `json:"gopsize,omitempty" bson:"gopsize,omitempty"` // GOP size in seconds, used for pre-recording
	MaxLengthRecording    int64       `json:"maxlengthrecording"`
	TranscodingWebRTC     string      `json:"transcodingwebrtc"`
	TranscodingResolution int64       `json:"transcodingresolution"`
	ForwardWebRTC         string      `json:"forwardwebrtc"`
	Fragmented            string      `json:"fragmented,omitempty" bson:"fragmented,omitempty"`
	FragmentedDuration    int64       `json:"fragmentedduration,omitempty" bson:"fragmentedduration,omitempty"`
	PixelChangeThreshold  *int        `json:"pixelChangeThreshold,omitempty"`
	// ONVIFMotion routes the camera's ONVIF motion events into the
	// agent's motion-triggered recording pipeline. When "true" the
	// agent opens an event/stream against the configured ONVIF
	// endpoint and forwards Motion+Active events to HandleMotion.
	// Requires Capture.IPCamera.ONVIFXAddr / ONVIFUsername /
	// ONVIFPassword to be set. Default empty (disabled) keeps the
	// existing pixel-diff motion detection as the only source.
	ONVIFMotion string `json:"onvif_motion,omitempty" bson:"onvif_motion,omitempty"`
}

// IPCamera configuration, such as the RTSP url of the IPCamera and the FPS.
// Also includes ONVIF integration
type IPCamera struct {
	RTSP   string `json:"rtsp"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	FPS    string `json:"fps"`

	// RTSPTransport selects the transport used for RTSP media: "tcp"
	// (default), "udp" or "auto" (UDP first, falling back to TCP).
	RTSPTransport string `json:"rtsp_transport,omitempty" bson:"rtsp_transport,omitempty"`

	SubRTSP   string `json:"sub_rtsp"`
	SubWidth  int    `json:"sub_width"`
	SubHeight int    `json:"sub_height"`

	BaseWidth  int `json:"base_width"`
	BaseHeight int `json:"base_height"`

	SubFPS        string   `json:"sub_fps"`
	ONVIF         string   `json:"onvif,omitempty" bson:"onvif"`
	ONVIFXAddr    string   `json:"onvif_xaddr" bson:"onvif_xaddr"`
	ONVIFUsername string   `json:"onvif_username" bson:"onvif_username"`
	ONVIFPassword string   `json:"onvif_password" bson:"onvif_password"`
	ONVIFChannel  int      `json:"onvif_channel,omitempty" bson:"onvif_channel,omitempty"` // 1-based video input on multi-channel devices (encoders, NVRs); 0 = first profile
	SPSNALUs      [][]byte `json:"sps_nalus,omitempty" bson:"sps_nalus,omitempty"`
	PPSNALUs      [][]byte `json:"pps_nalus,omitempty" bson:"pps_nalus,omitempty"`
	VPSNALUs      [][]byte `json:"vps_nalus,omitempty" bson:"vps_nalus,omitempty"`
	// Sub stream parameter sets, captured separately from the main stream so the
	// live HLS muxer can build a correct init segment when a viewer switches the
	// live view to the sub (low-resolution) stream.
	SubSPSNALUs [][]byte `json:"sub_sps_nalus,omitempty" bson:"sub_sps_nalus,omitempty"`
	SubPPSNALUs [][]byte `json:"sub_pps_nalus,omitempty" bson:"sub_pps_nalus,omitempty"`
	SubVPSNALUs [][]byte `json:"sub_vps_nalus,omitempty" bson:"sub_vps_nalus,omitempty"`
	SampleRate  int      `json:"sample_rate,omitempty" bson:"sample_rate,omitempty"`
	Channels    int      `json:"channels,omitempty" bson:"channels,omitempty"`

	// ONVIFPTZSpeed is the speed (0-1, generic ONVIF speed space) sent with
	// absolute PTZ moves and presets, and the velocity cap of the
	// continuous-move fallback. 0 or an invalid value means full speed (1);
	// read it through NormalizePTZSpeed.
	ONVIFPTZSpeed float64 `json:"onvif_ptz_speed,omitempty" bson:"onvif_ptz_speed,omitempty"`
}

// USBCamera configuration, such as the device path (/dev/video*)
type USBCamera struct {
	Device string `json:"device"`
}

// RaspiCamera configuration, such as the device path (/dev/video*)
type RaspiCamera struct {
	Device string `json:"device"`
}

// Region specifies the type (Id) of Region Of Interest (ROI), you
// would like to use.
type Region struct {
	Name      string    `json:"name"`
	Rectangle Rectangle `json:"rectangle"`
	// CoordinateSpace says how the polygon coordinates are expressed:
	// "normalized" (CoordinateSpaceNormalized) means fractions (0-1) of the
	// frame width and height; empty or "pixels" means legacy pixels of the
	// base frame (capture.ipcamera.base_width x base_height).
	CoordinateSpace string    `json:"coordinate_space,omitempty"`
	Polygon         []Polygon `json:"polygon"`
}

// Rectangle is defined by a starting point, left top (x1,y1) and end point (x2,y2).
type Rectangle struct {
	X1 int `json:"x1"`
	Y1 int `json:"y1"`
	X2 int `json:"x2"`
	Y2 int `json:"y2"`
}

// Polygon is a sequence of coordinates (x,y). The ID specifies an unique identifier,
// as multiple polygons can be defined.
type Polygon struct {
	ID          string       `json:"id"`
	Coordinates []Coordinate `json:"coordinates"`
}

// Coordinate belongs to a Polygon.
type Coordinate struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Timetable allows you to set a Time Of Intterest (TOI), which limits recording or
// detection to a predefined time interval. Two tracks can be set, which allows you
// to give some flexibility.
type Timetable struct {
	Start1 int `json:"start1"`
	End1   int `json:"end1"`
	Start2 int `json:"start2"`
	End2   int `json:"end2"`
}

// S3 integration
type S3 struct {
	Proxy     string `json:"proxy,omitempty" bson:"proxy,omitempty"`
	ProxyURI  string `json:"proxyuri,omitempty" bson:"proxyuri,omitempty"`
	Bucket    string `json:"bucket,omitempty" bson:"bucket,omitempty"`
	Region    string `json:"region,omitempty" bson:"region,omitempty"`
	Username  string `json:"username,omitempty" bson:"username,omitempty"`
	Publickey string `json:"publickey,omitempty" bson:"publickey,omitempty"`
	Secretkey string `json:"secretkey,omitempty" bson:"secretkey,omitempty"`
}

// KStorage contains the credentials of the Kerberos Storage/Kerberos Cloud instance.
// By defining KStorage you can make your recordings available in the cloud, at a centrel place.
type KStorage struct {
	URI             string `json:"uri,omitempty" bson:"uri,omitempty"`
	CloudKey        string `json:"cloud_key,omitempty" bson:"cloud_key,omitempty"` /* old way, remove this */
	AccessKey       string `json:"access_key,omitempty" bson:"access_key,omitempty"`
	SecretAccessKey string `json:"secret_access_key,omitempty" bson:"secret_access_key,omitempty"`
	Provider        string `json:"provider,omitempty" bson:"provider,omitempty"`
	Directory       string `json:"directory,omitempty" bson:"directory,omitempty"`
	CustomHeaders   string `json:"custom_headers,omitempty" bson:"custom_headers,omitempty"`
	MaxRetries      int    `json:"max_retries,omitempty" bson:"max_retries,omitempty"`
	Timeout         int    `json:"timeout,omitempty" bson:"timeout,omitempty"`
}

// Dropbox integration
type Dropbox struct {
	AccessToken string `json:"access_token,omitempty" bson:"access_token,omitempty"`
	Directory   string `json:"directory,omitempty" bson:"directory,omitempty"`
}

// S3Compat holds the settings of the S3-compatible storage provider (cloud
// "s3compatible"): AWS S3 or any other storage with an S3-compatible API, such
// as MinIO, Ceph, Garage, Wasabi, Backblaze B2 or Cloudflare R2. Endpoint is
// the URL of the S3 API including the scheme, for example
// "https://s3.eu-west-1.amazonaws.com". Region is optional; when empty it is
// looked up from the bucket on AWS S3, and us-east-1 is used for other
// endpoints.
type S3Compat struct {
	Endpoint  string `json:"endpoint,omitempty" bson:"endpoint,omitempty"`
	Region    string `json:"region,omitempty" bson:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty" bson:"bucket,omitempty"`
	AccessKey string `json:"access_key,omitempty" bson:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty" bson:"secret_key,omitempty"`
	Directory string `json:"directory,omitempty" bson:"directory,omitempty"`

	// AddressingStyle selects how requests address the bucket: "auto"
	// (default), "path" or "virtual".
	AddressingStyle string `json:"addressing_style,omitempty" bson:"addressing_style,omitempty"`
}

// Encryption
type Encryption struct {
	Enabled      string `json:"enabled" bson:"enabled"`
	Recordings   string `json:"recordings" bson:"recordings"`
	Fingerprint  string `json:"fingerprint" bson:"fingerprint"`
	PrivateKey   string `json:"private_key" bson:"private_key"`
	SymmetricKey string `json:"symmetric_key" bson:"symmetric_key"`
}

// Signing
type Signing struct {
	Enabled    string `json:"enabled" bson:"enabled"`
	PrivateKey string `json:"private_key" bson:"private_key"`
}
