package cloud

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/minio/minio-go/v6"
)

type fakeS3Request struct {
	method string
	path   string
	query  string
	header http.Header
	body   []byte
}

// newFakeS3 starts an S3 API stand-in that records every request and answers
// with the given status and body. When useTLS is set it serves HTTPS with a
// self-signed certificate.
func newFakeS3(t *testing.T, useTLS bool, status int, responseBody string) (*httptest.Server, func() []fakeS3Request) {
	t.Helper()
	var mu sync.Mutex
	var requests []fakeS3Request
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, fakeS3Request{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			header: r.Header.Clone(),
			body:   body,
		})
		mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">eu-west-1</LocationConstraint>`)
			return
		}
		if status == http.StatusOK {
			w.Header().Set("ETag", `"0123456789abcdef"`)
		} else {
			w.Header().Set("Content-Type", "application/xml")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, responseBody)
	})
	var server *httptest.Server
	if useTLS {
		server = httptest.NewTLSServer(handler)
	} else {
		server = httptest.NewServer(handler)
	}
	t.Cleanup(server.Close)
	return server, func() []fakeS3Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]fakeS3Request(nil), requests...)
	}
}

func s3ErrorBody(code, message string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>` + message + `</Message><RequestId>1</RequestId></Error>`
}

func testS3Compatible(endpoint string) *models.S3Compat {
	return &models.S3Compat{
		Endpoint:  endpoint,
		Region:    "us-east-1",
		Bucket:    "recordings",
		AccessKey: "s3-access",
		SecretKey: "s3-secret",
		Directory: "/site-1/",
	}
}

func withRecordingCheckpoint(t *testing.T, fileName string, metadata models.RecordingUploadMetadata) {
	t.Helper()
	payload, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	withQueuedRecordingFPS(t, fileName, string(payload))
}

func TestS3CompatibleEndpoint(t *testing.T) {
	tests := []struct {
		endpoint string
		host     string
		secure   bool
		valid    bool
	}{
		{"https://s3.example.com:9000", "s3.example.com:9000", true, true},
		{"http://192.168.1.10:9000/", "192.168.1.10:9000", false, true},
		{" https://s3.eu-central-1.wasabisys.com ", "s3.eu-central-1.wasabisys.com", true, true},
		{"http://[::1]:9000", "[::1]:9000", false, true},
		{"s3.example.com:9000", "", false, false},
		{"192.168.1.10:9000", "", false, false},
		{"ftp://s3.example.com", "", false, false},
		{"https://s3.example.com/recordings", "", false, false},
		{"https://s3.example.com/?versioning", "", false, false},
		{"https://user:password@s3.example.com", "", false, false},
		{"https://", "", false, false},
		{"", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			host, secure, err := s3CompatibleEndpoint(tt.endpoint)
			if !tt.valid {
				if err == nil {
					t.Fatalf("s3CompatibleEndpoint(%q) = %q, %v, want an error", tt.endpoint, host, secure)
				}
				return
			}
			if err != nil {
				t.Fatalf("s3CompatibleEndpoint(%q) error = %v", tt.endpoint, err)
			}
			if host != tt.host || secure != tt.secure {
				t.Fatalf("s3CompatibleEndpoint(%q) = %q, %v, want %q, %v", tt.endpoint, host, secure, tt.host, tt.secure)
			}
		})
	}
}

func TestS3CompatibleRecordingObjectName(t *testing.T) {
	// Just before midnight UTC, so a local-time date would differ in most zones.
	recorded := time.Date(2026, time.January, 2, 23, 59, 59, 123000000, time.UTC).UnixMilli()
	file := "2026/01/02/" + strconv.FormatInt(recorded, 10) + "-camera-key.mp4"
	tests := []struct {
		directory string
		want      string
	}{
		{"", file},
		{"/", file},
		{"recordings", "recordings/" + file},
		{"/recordings/", "recordings/" + file},
		{" site-1/camera-1 ", "site-1/camera-1/" + file},
		{"a//b/./c", "a/b/c/" + file},
		{"../../escape", "escape/" + file},
	}
	for _, tt := range tests {
		if got := s3CompatibleRecordingObjectName(tt.directory, "camera-key", recorded); got != tt.want {
			t.Errorf("s3CompatibleRecordingObjectName(%q) = %q, want %q", tt.directory, got, tt.want)
		}
	}
}

func TestValidateS3CompatibleSettings(t *testing.T) {
	valid := *testS3Compatible("https://s3.example.com")
	tests := []struct {
		name     string
		settings *models.S3Compat
		want     string
	}{
		{"nil", nil, "no settings"},
		{"endpoint", &models.S3Compat{Bucket: "recordings", AccessKey: "a", SecretKey: "s"}, "endpoint is missing"},
		{"invalid endpoint", &models.S3Compat{Endpoint: "s3:9000", Bucket: "recordings", AccessKey: "a", SecretKey: "s"}, "endpoint must be a URL"},
		{"bucket", &models.S3Compat{Endpoint: valid.Endpoint, AccessKey: "a", SecretKey: "s"}, "bucket is missing"},
		{"invalid bucket", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "recordings/front-door", AccessKey: "a", SecretKey: "s"}, "bucket name is invalid"},
		{"access key", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "recordings", SecretKey: "s"}, "access key"},
		{"secret key", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "recordings", AccessKey: "a"}, "secret key"},
		{"addressing style", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "recordings", AccessKey: "a", SecretKey: "s", AddressingStyle: "dns"}, "addressing style must be auto, path or virtual"},
		{"virtual with IPv4", &models.S3Compat{Endpoint: "http://192.168.1.10:9000", Bucket: "recordings", AccessKey: "a", SecretKey: "s", AddressingStyle: "virtual"}, "host name, not an IP address"},
		{"virtual with IPv6", &models.S3Compat{Endpoint: "http://[::1]:9000", Bucket: "recordings", AccessKey: "a", SecretKey: "s", AddressingStyle: "virtual"}, "host name, not an IP address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateS3CompatibleSettings(tt.settings)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateS3CompatibleSettings() error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
	if err := validateS3CompatibleSettings(&valid); err != nil {
		t.Fatalf("validateS3CompatibleSettings(valid) error = %v", err)
	}
	for _, style := range []string{"", "auto", "path", "virtual", " Virtual "} {
		settings := valid
		settings.AddressingStyle = style
		if err := validateS3CompatibleSettings(&settings); err != nil {
			t.Errorf("validateS3CompatibleSettings(addressing style %q) error = %v", style, err)
		}
	}
	// Path-style requests put the bucket in the path, so an IP address is fine.
	settings := valid
	settings.Endpoint = "http://192.168.1.10:9000"
	settings.AddressingStyle = "path"
	if err := validateS3CompatibleSettings(&settings); err != nil {
		t.Fatalf("validateS3CompatibleSettings(path style with IP address) error = %v", err)
	}
}

// requestURLRecorder answers every request with an empty 200 response and
// records the URL it was sent to, so the addressing of a request can be
// checked without contacting its host.
type requestURLRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (r *requestURLRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	r.mu.Lock()
	r.urls = append(r.urls, req.URL.String())
	r.mu.Unlock()
	header := http.Header{}
	header.Set("ETag", `"0123456789abcdef"`)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func TestS3CompatibleAddressingStyle(t *testing.T) {
	const object = "site-1/2026/01/02/1767355200123-camera-key.mp4"
	// minio-go sends requests for AWS S3 to the dual-stack endpoint of the
	// bucket's region.
	const aws = "s3.dualstack.eu-west-1.amazonaws.com"
	tests := []struct {
		endpoint string
		style    string
		want     string
	}{
		// AWS S3 gets virtual-hosted-style requests, unless path is set.
		{"https://s3.eu-west-1.amazonaws.com", "", "https://recordings." + aws + "/" + object},
		{"https://s3.eu-west-1.amazonaws.com", "auto", "https://recordings." + aws + "/" + object},
		{"https://s3.eu-west-1.amazonaws.com", "virtual", "https://recordings." + aws + "/" + object},
		{"https://s3.eu-west-1.amazonaws.com", "path", "https://" + aws + "/recordings/" + object},
		// Other endpoints get path-style requests, unless virtual is set.
		{"https://s3.example.com:9000", "", "https://s3.example.com:9000/recordings/" + object},
		{"https://s3.example.com:9000", "path", "https://s3.example.com:9000/recordings/" + object},
		{"https://s3.example.com:9000", "virtual", "https://recordings.s3.example.com:9000/" + object},
		{"http://192.168.1.10:9000", "", "http://192.168.1.10:9000/recordings/" + object},
	}
	for _, tt := range tests {
		style := tt.style
		if style == "" {
			style = "unset"
		}
		t.Run(tt.endpoint+" "+style, func(t *testing.T) {
			settings := testS3Compatible(tt.endpoint)
			settings.Region = "eu-west-1"
			settings.AddressingStyle = tt.style
			recorder := &requestURLRecorder{}
			client, err := newS3CompatibleClient(settings.Endpoint, settings, func(http.RoundTripper) http.RoundTripper {
				return recorder
			})
			if err != nil {
				t.Fatalf("newS3CompatibleClient() error = %v", err)
			}

			if _, err := client.PutObject(settings.Bucket, object, bytes.NewReader(TestFile), int64(len(TestFile)), minio.PutObjectOptions{}); err != nil {
				t.Fatalf("PutObject() error = %v", err)
			}
			if len(recorder.urls) != 1 || recorder.urls[0] != tt.want {
				t.Fatalf("requests = %q, want a single PUT to %q", recorder.urls, tt.want)
			}
		})
	}
}

func TestUploadS3CompatiblePutsRecordingWithMetadata(t *testing.T) {
	const fileName = "1767355200123-checkpoint-key.mp4"
	payload := []byte("recording payload")
	withRecording(t, fileName, payload)
	withRecordingCheckpoint(t, fileName, models.RecordingUploadMetadata{
		FileName:          fileName,
		DeviceKey:         "checkpoint-key",
		Timestamp:         1767355200123,
		Duration:          20452,
		FPS:               29.97,
		Encrypted:         true,
		DeviceName:        "front-door",
		RegionCoordinates: "1-2-3-4",
		NumberOfChanges:   "57",
	})
	server, requests := newFakeS3(t, false, http.StatusOK, "")

	configuration := &models.Configuration{Config: models.Config{
		Key:          "config-key",
		Name:         "camera",
		Cloud:        "s3compatible",
		S3Compatible: testS3Compatible(server.URL),
	}}
	uploaded, configured, err := UploadS3Compatible(configuration, fileName)
	if err != nil || !uploaded || !configured {
		t.Fatalf("UploadS3Compatible() = %v, %v, %v, want true, true, nil", uploaded, configured, err)
	}

	got := requests()
	if len(got) != 1 {
		t.Fatalf("got %d requests, want 1 PUT", len(got))
	}
	request := got[0]
	if request.method != http.MethodPut {
		t.Fatalf("method = %s, want PUT", request.method)
	}
	if want := "/recordings/site-1/2026/01/02/1767355200123-checkpoint-key.mp4"; request.path != want {
		t.Fatalf("path = %q, want %q", request.path, want)
	}
	// Over plain HTTP the payload is signed chunk by chunk.
	if !bytes.Contains(request.body, payload) {
		t.Fatalf("body %q does not contain the recording", request.body)
	}
	if got := request.header.Get("X-Amz-Decoded-Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("decoded content length = %q, want %d", got, len(payload))
	}
	for header, want := range map[string]string{
		"Content-Type":                       "video/mp4",
		"X-Amz-Meta-Productid":               "checkpoint-key",
		"X-Amz-Meta-Event-Timestamp":         "1767355200",
		"X-Amz-Meta-Event-Microseconds":      "123000",
		"X-Amz-Meta-Event-Instancename":      "front-door",
		"X-Amz-Meta-Event-Regioncoordinates": "1-2-3-4",
		"X-Amz-Meta-Event-Numberofchanges":   "57",
		"X-Amz-Meta-Duration":                "20452",
		"X-Amz-Meta-Fps":                     "29.97",
		"X-Amz-Meta-Encrypted":               "true",
	} {
		if got := request.header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	// Hub-specific metadata is not sent to third-party storage.
	for _, header := range []string{"X-Amz-Meta-Publickey", "X-Amz-Meta-Uploadtime"} {
		if got := request.header.Get(header); got != "" {
			t.Errorf("%s = %q, want it unset", header, got)
		}
	}
	authorization := request.header.Get("Authorization")
	if !strings.Contains(authorization, "Credential=s3-access/") || !strings.Contains(authorization, "/us-east-1/s3/aws4_request") {
		t.Fatalf("Authorization = %q, want a SigV4 signature for s3-access in us-east-1", authorization)
	}
	if strings.Contains(authorization, "s3-secret") {
		t.Fatal("the secret key was sent in the Authorization header")
	}
}

func TestUploadS3CompatibleFindsDatedRecordingAndLooksUpRegion(t *testing.T) {
	const fileName = "1767355200123-checkpoint-key.mp4"
	payload := []byte("dated recording")
	withRecording(t, "placeholder.mp4", nil)
	datedPath := filepath.Join("data", "recordings", "2026", "01", "02", fileName)
	if err := os.MkdirAll(filepath.Dir(datedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(datedPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	withRecordingCheckpoint(t, fileName, models.RecordingUploadMetadata{
		FileName:  fileName,
		DeviceKey: "checkpoint-key",
		Timestamp: 1767355200123,
	})
	server, requests := newFakeS3(t, false, http.StatusOK, "")

	settings := testS3Compatible(server.URL)
	settings.Region = ""
	settings.Directory = ""
	settings.Bucket = " recordings "
	configuration := &models.Configuration{Config: models.Config{Key: "config-key", Cloud: "s3compatible", S3Compatible: settings}}
	uploaded, configured, err := UploadS3Compatible(configuration, fileName)
	if err != nil || !uploaded || !configured {
		t.Fatalf("UploadS3Compatible() = %v, %v, %v, want true, true, nil", uploaded, configured, err)
	}

	got := requests()
	if len(got) != 2 {
		t.Fatalf("got %d requests, want a bucket location lookup and a PUT", len(got))
	}
	if got[0].method != http.MethodGet || got[0].path != "/recordings/" || got[0].query != "location=" {
		t.Fatalf("first request = %s %s?%s, want the bucket location lookup", got[0].method, got[0].path, got[0].query)
	}
	put := got[1]
	if want := "/recordings/2026/01/02/1767355200123-checkpoint-key.mp4"; put.method != http.MethodPut || put.path != want {
		t.Fatalf("upload = %s %s, want PUT %s", put.method, put.path, want)
	}
	if !strings.Contains(put.header.Get("Authorization"), "/eu-west-1/s3/aws4_request") {
		t.Fatalf("Authorization = %q, want the region returned by the bucket", put.header.Get("Authorization"))
	}
	if !bytes.Contains(put.body, payload) {
		t.Fatalf("body %q does not contain the recording", put.body)
	}
}

func TestUploadS3CompatibleOverTLSWithInsecureSkipVerify(t *testing.T) {
	t.Setenv("AGENT_TLS_INSECURE", "true")
	const fileName = "1767355200123-checkpoint-key.mp4"
	payload := []byte("tls recording")
	withRecording(t, fileName, payload)
	withRecordingCheckpoint(t, fileName, models.RecordingUploadMetadata{
		FileName:  fileName,
		DeviceKey: "checkpoint-key",
		Timestamp: 1767355200123,
	})
	server, requests := newFakeS3(t, true, http.StatusOK, "")

	configuration := &models.Configuration{Config: models.Config{Key: "config-key", Cloud: "s3compatible", S3Compatible: testS3Compatible(server.URL)}}
	uploaded, configured, err := UploadS3Compatible(configuration, fileName)
	if err != nil || !uploaded || !configured {
		t.Fatalf("UploadS3Compatible() = %v, %v, %v, want true, true, nil", uploaded, configured, err)
	}
	got := requests()
	if len(got) != 1 {
		t.Fatalf("got %d requests, want 1", len(got))
	}
	// Over HTTPS the body is sent as is.
	if !bytes.Equal(got[0].body, payload) {
		t.Fatalf("body = %q, want %q", got[0].body, payload)
	}
}

func TestUploadS3CompatibleKeepsRecordingQueuedWhenUploadFails(t *testing.T) {
	const fileName = "1767355200123-checkpoint-key.mp4"
	withRecording(t, fileName, []byte("recording"))
	withRecordingCheckpoint(t, fileName, models.RecordingUploadMetadata{
		FileName:  fileName,
		DeviceKey: "checkpoint-key",
		Timestamp: 1767355200123,
	})
	server, _ := newFakeS3(t, false, http.StatusForbidden, s3ErrorBody("AccessDenied", "Access Denied."))

	configuration := &models.Configuration{Config: models.Config{Key: "config-key", Cloud: "s3compatible", S3Compatible: testS3Compatible(server.URL)}}
	uploaded, configured, err := UploadS3Compatible(configuration, fileName)
	if uploaded || !configured || err == nil {
		t.Fatalf("UploadS3Compatible() = %v, %v, %v, want false, true and an error", uploaded, configured, err)
	}
	if !strings.Contains(err.Error(), "Access Denied") {
		t.Fatalf("error = %v, want the storage error", err)
	}
}

func TestUploadS3CompatibleDropsRecordingWithoutSettingsOrFile(t *testing.T) {
	const fileName = "1767355200123-checkpoint-key.mp4"
	server, requests := newFakeS3(t, false, http.StatusOK, "")

	t.Run("not configured", func(t *testing.T) {
		withRecording(t, fileName, []byte("recording"))
		settings := testS3Compatible(server.URL)
		settings.Bucket = ""
		configuration := &models.Configuration{Config: models.Config{Cloud: "s3compatible", S3Compatible: settings}}
		uploaded, configured, err := UploadS3Compatible(configuration, fileName)
		if uploaded || configured || err == nil {
			t.Fatalf("UploadS3Compatible() = %v, %v, %v, want false, false and an error", uploaded, configured, err)
		}
	})

	t.Run("no settings", func(t *testing.T) {
		withRecording(t, fileName, []byte("recording"))
		configuration := &models.Configuration{Config: models.Config{Cloud: "s3compatible"}}
		uploaded, configured, err := UploadS3Compatible(configuration, fileName)
		if uploaded || configured || err == nil {
			t.Fatalf("UploadS3Compatible() = %v, %v, %v, want false, false and an error", uploaded, configured, err)
		}
	})

	t.Run("recording removed", func(t *testing.T) {
		withRecording(t, "other.mp4", []byte("recording"))
		configuration := &models.Configuration{Config: models.Config{Cloud: "s3compatible", S3Compatible: testS3Compatible(server.URL)}}
		uploaded, configured, err := UploadS3Compatible(configuration, fileName)
		if uploaded || configured || err != nil {
			t.Fatalf("UploadS3Compatible() = %v, %v, %v, want false, false, nil", uploaded, configured, err)
		}
	})

	t.Run("empty recording", func(t *testing.T) {
		withRecording(t, fileName, nil)
		configuration := &models.Configuration{Config: models.Config{Cloud: "s3compatible", S3Compatible: testS3Compatible(server.URL)}}
		uploaded, configured, err := UploadS3Compatible(configuration, fileName)
		if uploaded || configured || err != nil {
			t.Fatalf("UploadS3Compatible() = %v, %v, %v, want false, false, nil", uploaded, configured, err)
		}
	})

	if got := requests(); len(got) != 0 {
		t.Fatalf("got %d requests, want none", len(got))
	}
}

func verifyS3CompatiblePersistence(t *testing.T, settings *models.S3Compat, savedEndpoint string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(models.Config{Cloud: "s3compatible", Name: "front-door", S3Compatible: settings})
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/persistence/verify", bytes.NewReader(payload))
	ctx.Request.Header.Set("Content-Type", "application/json")
	VerifyPersistence(ctx, t.TempDir(), "", "", savedEndpoint)
	return recorder
}

func TestVerifyPersistenceS3CompatibleUploadsTestRecording(t *testing.T) {
	server, requests := newFakeS3(t, false, http.StatusOK, "")

	recorder := verifyS3CompatiblePersistence(t, testS3Compatible(server.URL), server.URL+"/")

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	got := requests()
	if len(got) != 1 {
		t.Fatalf("got %d requests, want 1 PUT", len(got))
	}
	if want := "/recordings/site-1/kerberos-agent-test.mp4"; got[0].method != http.MethodPut || got[0].path != want {
		t.Fatalf("request = %s %s, want PUT %s", got[0].method, got[0].path, want)
	}
	if got := got[0].header.Get("X-Amz-Decoded-Content-Length"); got != strconv.Itoa(len(TestFile)) {
		t.Fatalf("decoded content length = %q, want %d", got, len(TestFile))
	}
}

func TestVerifyPersistenceS3CompatibleOverTLS(t *testing.T) {
	server, requests := newFakeS3(t, true, http.StatusOK, "")

	// The test server uses a self-signed certificate. The error is reported
	// right away instead of being retried until the deadline.
	t.Setenv("AGENT_TLS_INSECURE", "false")
	start := time.Now()
	recorder := verifyS3CompatiblePersistence(t, testS3Compatible(server.URL), server.URL)
	body := recorder.Body.String()
	if recorder.Code != http.StatusBadRequest || !strings.Contains(body, "The connection to the endpoint failed: ") || !strings.Contains(body, "certificate") {
		t.Fatalf("status = %d, body = %s, want 400 with a certificate error", recorder.Code, recorder.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("verification took %s, want the certificate error reported right away", elapsed)
	}

	t.Setenv("AGENT_TLS_INSECURE", "true")
	recorder = verifyS3CompatiblePersistence(t, testS3Compatible(server.URL), server.URL)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200 with AGENT_TLS_INSECURE", recorder.Code, recorder.Body.String())
	}
	if got := requests(); len(got) != 1 || got[0].method != http.MethodPut {
		t.Fatalf("got %d requests, want 1 PUT", len(got))
	}
}

func TestVerifyPersistenceS3CompatibleRejectsUnsavedEndpoint(t *testing.T) {
	server, requests := newFakeS3(t, false, http.StatusOK, "")

	for name, saved := range map[string]string{
		"nothing saved":     "",
		"different address": "https://saved-s3.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			recorder := verifyS3CompatiblePersistence(t, testS3Compatible(server.URL), saved)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", recorder.Code)
			}
			if !strings.Contains(recorder.Body.String(), "S3-compatible storage URI") {
				t.Fatalf("body = %s, want it to ask to save the S3-compatible storage URI", recorder.Body.String())
			}
		})
	}
	if got := requests(); len(got) != 0 {
		t.Fatalf("got %d requests to an endpoint that was not saved, want none", len(got))
	}
}

func TestVerifyPersistenceS3CompatibleRefusesRedirectToAnotherHost(t *testing.T) {
	// Without a region the first request is the bucket region lookup, with a
	// region it is the upload itself. Neither may follow a redirect away from
	// the saved endpoint, because minio-go would sign it for the new host and
	// send its retries there.
	for name, region := range map[string]string{
		"upload":        "us-east-1",
		"region lookup": "",
	} {
		t.Run(name, func(t *testing.T) {
			other, otherRequests := newFakeS3(t, false, http.StatusOK, "")
			saved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
			}))
			t.Cleanup(saved.Close)

			settings := testS3Compatible(saved.URL)
			settings.Region = region
			recorder := verifyS3CompatiblePersistence(t, settings, saved.URL)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s, want 400", recorder.Code, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), "redirect (302 Found)") {
				t.Fatalf("body = %s, want it to report the redirect", recorder.Body.String())
			}
			if got := otherRequests(); len(got) != 0 {
				t.Fatalf("got %d requests to the redirect target, want none", len(got))
			}
		})
	}
}

func TestVerifyPersistenceS3CompatibleAppliesDeadlineToRegionLookup(t *testing.T) {
	timeout := s3CompatibleVerifyTimeout
	s3CompatibleVerifyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { s3CompatibleVerifyTimeout = timeout })

	// The region lookup does not answer until the client gives up, or for
	// five seconds if it never does.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		w.Header().Set("ETag", `"0123456789abcdef"`)
	}))
	t.Cleanup(server.Close)

	settings := testS3Compatible(server.URL)
	settings.Region = ""
	start := time.Now()
	recorder := verifyS3CompatiblePersistence(t, settings, server.URL)
	elapsed := time.Since(start)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s, want 400", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "did not complete the test upload within 200ms") {
		t.Fatalf("body = %s, want it to report the timeout", recorder.Body.String())
	}
	if elapsed > 3*time.Second {
		t.Fatalf("verification took %s, want it to stop at the %s deadline", elapsed, s3CompatibleVerifyTimeout)
	}
}

func TestVerifyPersistenceS3CompatibleReportsErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{"missing bucket", http.StatusNotFound, "NoSuchBucket", "The bucket recordings does not exist"},
		{"wrong credentials", http.StatusForbidden, "SignatureDoesNotMatch", "uploading a test recording"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, _ := newFakeS3(t, false, tt.status, s3ErrorBody(tt.code, "rejected"))
			recorder := verifyS3CompatiblePersistence(t, testS3Compatible(server.URL), server.URL)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", recorder.Code)
			}
			if !strings.Contains(recorder.Body.String(), tt.want) {
				t.Fatalf("body = %s, want it to contain %q", recorder.Body.String(), tt.want)
			}
			if strings.Contains(recorder.Body.String(), "s3-secret") {
				t.Fatal("the secret key is in the response")
			}
		})
	}

	t.Run("incomplete settings", func(t *testing.T) {
		settings := testS3Compatible("https://s3.example.com")
		settings.SecretKey = ""
		recorder := verifyS3CompatiblePersistence(t, settings, settings.Endpoint)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "secret key") {
			t.Fatalf("status = %d, body = %s, want 400 naming the secret key", recorder.Code, recorder.Body.String())
		}
	})
}
