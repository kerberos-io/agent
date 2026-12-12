package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
	"github.com/kerberos-io/agent/machinery/src/models"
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
		want     string
	}{
		{"https://s3.example.com:9000", "https://s3.example.com:9000"},
		{"http://192.168.1.10:9000/", "http://192.168.1.10:9000"},
		{" https://s3.eu-central-1.wasabisys.com ", "https://s3.eu-central-1.wasabisys.com"},
		{"http://[::1]:9000", "http://[::1]:9000"},
		{"s3.example.com:9000", ""},
		{"192.168.1.10:9000", ""},
		{"ftp://s3.example.com", ""},
		{"https://s3.example.com/recordings", ""},
		{"https://s3.example.com/?versioning", ""},
		{"https://user:password@s3.example.com", ""},
		{"https://", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			endpoint, err := s3CompatibleEndpoint(tt.endpoint)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("s3CompatibleEndpoint(%q) = %q, want an error", tt.endpoint, endpoint)
				}
				return
			}
			if err != nil {
				t.Fatalf("s3CompatibleEndpoint(%q) error = %v", tt.endpoint, err)
			}
			if endpoint.String() != tt.want {
				t.Fatalf("s3CompatibleEndpoint(%q) = %q, want %q", tt.endpoint, endpoint, tt.want)
			}
		})
	}
}

func TestIsAWSS3Endpoint(t *testing.T) {
	tests := map[string]bool{
		"https://s3.amazonaws.com":                        true,
		"https://s3.eu-west-1.amazonaws.com":              true,
		"https://s3-eu-west-1.amazonaws.com":              true,
		"https://s3.dualstack.eu-central-2.amazonaws.com": true,
		"https://s3-fips.us-gov-west-1.amazonaws.com":     true,
		"https://s3.cn-north-1.amazonaws.com.cn":          true,
		"https://S3.EU-WEST-1.AMAZONAWS.COM:443":          true,
		"https://recordings.s3.amazonaws.com":             false,
		"https://s3.eu-west-1.amazonaws.com.example.com":  false,
		"https://s3.example.com":                          false,
		"https://s3.eu-central-1.wasabisys.com":           false,
		"https://account.r2.cloudflarestorage.com":        false,
		"http://192.168.1.10:9000":                        false,
	}
	for endpoint, want := range tests {
		parsed, err := s3CompatibleEndpoint(endpoint)
		if err != nil {
			t.Fatalf("s3CompatibleEndpoint(%q) error = %v", endpoint, err)
		}
		if got := isAWSS3Endpoint(parsed); got != want {
			t.Errorf("isAWSS3Endpoint(%q) = %v, want %v", endpoint, got, want)
		}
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
		{"short bucket", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "ab", AccessKey: "a", SecretKey: "s"}, "bucket name is invalid"},
		{"bucket with dots", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "site..recordings", AccessKey: "a", SecretKey: "s"}, "bucket name is invalid"},
		{"bucket as IP address", &models.S3Compat{Endpoint: valid.Endpoint, Bucket: "192.168.1.10", AccessKey: "a", SecretKey: "s"}, "bucket name is invalid"},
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
	for _, bucket := range []string{"rec", "site-1.recordings", "Legacy_Bucket:1"} {
		settings := valid
		settings.Bucket = bucket
		if err := validateS3CompatibleSettings(&settings); err != nil {
			t.Errorf("validateS3CompatibleSettings(bucket %q) error = %v", bucket, err)
		}
	}
}

// requestURLRecorder answers every request with an empty 200 response and
// records the URL it was sent to without the query, so the addressing of a
// request can be checked without contacting its host.
type requestURLRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (r *requestURLRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	address := *req.URL
	address.RawQuery = ""
	r.mu.Lock()
	r.urls = append(r.urls, address.String())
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
	const awsHost = "s3.eu-west-1.amazonaws.com"
	tests := []struct {
		endpoint string
		style    string
		want     string
	}{
		// AWS S3 gets virtual-hosted-style requests, unless path is set.
		{"https://" + awsHost, "", "https://recordings." + awsHost + "/" + object},
		{"https://" + awsHost, "auto", "https://recordings." + awsHost + "/" + object},
		{"https://" + awsHost, "virtual", "https://recordings." + awsHost + "/" + object},
		{"https://" + awsHost, "path", "https://" + awsHost + "/recordings/" + object},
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

			_, err = client.PutObject(context.Background(), &s3.PutObjectInput{
				Bucket: aws.String(settings.Bucket),
				Key:    aws.String(object),
				Body:   bytes.NewReader(TestFile),
			})
			if err != nil {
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
	if !bytes.Equal(request.body, payload) {
		t.Fatalf("body = %q, want %q", request.body, payload)
	}
	// Over plain HTTP the signature covers the payload.
	sum := sha256.Sum256(payload)
	if got := request.header.Get("X-Amz-Content-Sha256"); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want the SHA-256 of the recording", got)
	}
	assertNoS3Checksum(t, request)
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

// assertNoS3Checksum fails when a request carries a flexible checksum, which
// several S3-compatible stores reject.
func assertNoS3Checksum(t *testing.T, request fakeS3Request) {
	t.Helper()
	for name := range request.header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-checksum-") || lower == "x-amz-sdk-checksum-algorithm" || lower == "x-amz-trailer" {
			t.Errorf("%s %s has checksum header %s: %q", request.method, request.path, name, request.header.Get(name))
		}
	}
	if encoding := request.header.Get("Content-Encoding"); strings.Contains(encoding, "aws-chunked") {
		t.Errorf("%s %s has Content-Encoding %q", request.method, request.path, encoding)
	}
}

func TestUploadS3CompatibleFindsDatedRecordingWithDefaultRegion(t *testing.T) {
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

	// Without a region, endpoints other than AWS S3 are not asked for one and
	// requests are signed for us-east-1.
	got := requests()
	if len(got) != 1 {
		t.Fatalf("got %d requests, want a single PUT", len(got))
	}
	put := got[0]
	if want := "/recordings/2026/01/02/1767355200123-checkpoint-key.mp4"; put.method != http.MethodPut || put.path != want {
		t.Fatalf("upload = %s %s, want PUT %s", put.method, put.path, want)
	}
	if !strings.Contains(put.header.Get("Authorization"), "/us-east-1/s3/aws4_request") {
		t.Fatalf("Authorization = %q, want a signature for us-east-1", put.header.Get("Authorization"))
	}
	if !bytes.Equal(put.body, payload) {
		t.Fatalf("body = %q, want %q", put.body, payload)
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
	if !bytes.Equal(got[0].body, payload) {
		t.Fatalf("body = %q, want %q", got[0].body, payload)
	}
	// Over HTTPS the payload is not hashed for the signature.
	if got := got[0].header.Get("X-Amz-Content-Sha256"); got != "UNSIGNED-PAYLOAD" {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want UNSIGNED-PAYLOAD", got)
	}
	assertNoS3Checksum(t, got[0])
}

func TestUploadS3CompatibleSendsLargeRecordingInParts(t *testing.T) {
	const fileName = "1767355200123-checkpoint-key.mp4"
	const object = "/recordings/site-1/2026/01/02/1767355200123-checkpoint-key.mp4"
	payload := bytes.Repeat([]byte("0123456789abcdef"), int(manager.MinUploadPartSize/16)+64)
	withRecording(t, fileName, payload)
	withRecordingCheckpoint(t, fileName, models.RecordingUploadMetadata{
		FileName:  fileName,
		DeviceKey: "checkpoint-key",
		Timestamp: 1767355200123,
	})

	var mu sync.Mutex
	var requests []fakeS3Request
	parts := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		query := r.URL.Query()
		mu.Lock()
		requests = append(requests, fakeS3Request{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone()})
		if r.Method == http.MethodPut && query.Get("uploadId") == "upload-1" {
			parts[query.Get("partNumber")] = body
		}
		mu.Unlock()
		switch {
		case r.URL.Path != object:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && query.Has("uploads"):
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>recordings</Bucket><UploadId>upload-1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut && query.Get("uploadId") == "upload-1":
			w.Header().Set("ETag", `"part-`+query.Get("partNumber")+`"`)
		case r.Method == http.MethodPost && query.Get("uploadId") == "upload-1":
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>recordings</Bucket><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	configuration := &models.Configuration{Config: models.Config{Key: "config-key", Cloud: "s3compatible", S3Compatible: testS3Compatible(server.URL)}}
	uploaded, configured, err := UploadS3Compatible(configuration, fileName)
	if err != nil || !uploaded || !configured {
		t.Fatalf("UploadS3Compatible() = %v, %v, %v, want true, true, nil", uploaded, configured, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("got %d requests, want a multipart upload of 2 parts", len(requests))
	}
	create, complete := requests[0], requests[len(requests)-1]
	if create.method != http.MethodPost || create.query != "uploads=" {
		t.Fatalf("first request = %s %s?%s, want the multipart upload to be created", create.method, create.path, create.query)
	}
	if create.header.Get("Content-Type") != "video/mp4" || create.header.Get("X-Amz-Meta-Productid") != "checkpoint-key" {
		t.Fatalf("multipart upload created with Content-Type %q and productid %q", create.header.Get("Content-Type"), create.header.Get("X-Amz-Meta-Productid"))
	}
	if complete.method != http.MethodPost || complete.query != "uploadId=upload-1" {
		t.Fatalf("last request = %s %s?%s, want the multipart upload to be completed", complete.method, complete.path, complete.query)
	}
	for _, request := range requests {
		assertNoS3Checksum(t, request)
	}
	if got := append(append([]byte(nil), parts["1"]...), parts["2"]...); len(parts) != 2 || !bytes.Equal(got, payload) {
		t.Fatalf("got %d parts with %d bytes, want 2 parts with the %d bytes of the recording", len(parts), len(got), len(payload))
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

// hostRouter sends every request to target, whatever host its URL names, so
// requests for AWS S3 host names can be answered by a local server. The Host
// header keeps the original host.
type hostRouter struct {
	target string
}

func (r hostRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	target, err := url.Parse(r.target)
	if err != nil {
		return nil, err
	}
	routed := req.Clone(req.Context())
	routed.URL.Scheme = target.Scheme
	routed.URL.Host = target.Host
	routed.Host = req.URL.Host
	return http.DefaultTransport.RoundTrip(routed)
}

func TestS3CompatibleRegion(t *testing.T) {
	const awsEndpoint = "https://s3.eu-west-1.amazonaws.com"
	server, requests := newFakeS3(t, false, http.StatusOK, "")

	region := func(t *testing.T, endpoint, configured string) (string, error) {
		t.Helper()
		settings := testS3Compatible(endpoint)
		settings.Region = configured
		client, err := newS3CompatibleClient(endpoint, settings, func(http.RoundTripper) http.RoundTripper {
			return hostRouter{target: server.URL}
		})
		if err != nil {
			t.Fatalf("newS3CompatibleClient() error = %v", err)
		}
		return s3CompatibleRegion(context.Background(), client, endpoint, settings)
	}

	for _, tt := range []struct {
		name, endpoint, configured, want string
	}{
		{"configured", awsEndpoint, " eu-central-2 ", "eu-central-2"},
		{"configured for other endpoint", "https://s3.example.com", "garage", "garage"},
		{"other endpoint", "https://s3.example.com", "", "us-east-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := region(t, tt.endpoint, tt.configured)
			if err != nil || got != tt.want {
				t.Fatalf("s3CompatibleRegion() = %q, %v, want %q", got, err, tt.want)
			}
			if got := requests(); len(got) != 0 {
				t.Fatalf("got %d requests, want none", len(got))
			}
		})
	}

	t.Run("AWS S3", func(t *testing.T) {
		lookup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead || r.Host != "recordings.s3.eu-west-1.amazonaws.com" || r.URL.Path != "/" {
				t.Errorf("request = %s %s%s, want HEAD recordings.s3.eu-west-1.amazonaws.com/", r.Method, r.Host, r.URL.Path)
			}
			if r.Header.Get("Authorization") != "" {
				t.Errorf("the region lookup was signed: %q", r.Header.Get("Authorization"))
			}
			// AWS S3 names the region even when the request is not allowed.
			w.Header().Set("X-Amz-Bucket-Region", "ap-southeast-3")
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(lookup.Close)
		settings := testS3Compatible(awsEndpoint)
		settings.Region = ""
		client, err := newS3CompatibleClient(awsEndpoint, settings, func(http.RoundTripper) http.RoundTripper {
			return hostRouter{target: lookup.URL}
		})
		if err != nil {
			t.Fatalf("newS3CompatibleClient() error = %v", err)
		}
		got, err := s3CompatibleRegion(context.Background(), client, awsEndpoint, settings)
		if err != nil || got != "ap-southeast-3" {
			t.Fatalf("s3CompatibleRegion() = %q, %v, want ap-southeast-3", got, err)
		}
	})

	t.Run("AWS S3 without bucket", func(t *testing.T) {
		missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(missing.Close)
		settings := testS3Compatible(awsEndpoint)
		settings.Region = ""
		client, err := newS3CompatibleClient(awsEndpoint, settings, func(http.RoundTripper) http.RoundTripper {
			return hostRouter{target: missing.URL}
		})
		if err != nil {
			t.Fatalf("newS3CompatibleClient() error = %v", err)
		}
		_, err = s3CompatibleRegion(context.Background(), client, awsEndpoint, settings)
		var notFound manager.BucketNotFound
		if !errors.As(err, &notFound) {
			t.Fatalf("s3CompatibleRegion() error = %v, want the bucket to be reported missing", err)
		}
	})
}

// newS3CompatibleVerifyClient returns a client that sends its requests through
// a verification transport, like VerifyS3Compatible, and routes them to target.
func newS3CompatibleVerifyClient(t *testing.T, ctx context.Context, endpoint, target string, settings *models.S3Compat) *s3.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	transport := &s3CompatibleVerifyTransport{ctx: ctx, cancel: cancel, base: hostRouter{target: target}}
	client, err := newS3CompatibleClient(endpoint, settings, func(http.RoundTripper) http.RoundTripper {
		return transport
	})
	if err != nil {
		t.Fatalf("newS3CompatibleClient() error = %v", err)
	}
	return client
}

func TestS3CompatibleVerifyTransportRefusesRedirectOfRegionLookup(t *testing.T) {
	const awsEndpoint = "https://s3.eu-west-1.amazonaws.com"
	other, otherRequests := newFakeS3(t, false, http.StatusOK, "")
	saved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(saved.Close)

	settings := testS3Compatible(awsEndpoint)
	settings.Region = ""
	client := newS3CompatibleVerifyClient(t, context.Background(), awsEndpoint, saved.URL, settings)
	_, err := s3CompatibleRegion(context.Background(), client, awsEndpoint, settings)

	var responseErr *awshttp.ResponseError
	if !errors.As(err, &responseErr) || responseErr.HTTPStatusCode() != http.StatusFound {
		t.Fatalf("s3CompatibleRegion() error = %v, want the 302 response", err)
	}
	if got := otherRequests(); len(got) != 0 {
		t.Fatalf("got %d requests to the redirect target, want none", len(got))
	}
}

func TestS3CompatibleVerifyTransportAppliesDeadlineToRegionLookup(t *testing.T) {
	const awsEndpoint = "https://s3.eu-west-1.amazonaws.com"
	// The region lookup does not answer until the client gives up, or for
	// five seconds if it never does.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	settings := testS3Compatible(awsEndpoint)
	settings.Region = ""
	client := newS3CompatibleVerifyClient(t, ctx, awsEndpoint, server.URL, settings)

	// The lookup is sent without a deadline of its own, so only the transport
	// can stop it.
	start := time.Now()
	_, err := s3CompatibleRegion(context.Background(), client, awsEndpoint, settings)
	elapsed := time.Since(start)
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("s3CompatibleRegion() error = %v, want it to stop at the deadline", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("region lookup took %s, want it to stop at the 200ms deadline", elapsed)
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
	if !bytes.Equal(got[0].body, TestFile) {
		t.Fatalf("body has %d bytes, want the %d bytes of the test video", len(got[0].body), len(TestFile))
	}
	assertNoS3Checksum(t, got[0])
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

func TestVerifyPersistenceS3CompatibleReportsFirstConnectionError(t *testing.T) {
	// The endpoint closes every connection without answering. The SDK retries
	// such requests, but the verification stops at the first failure and
	// reports it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var connections atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			_ = conn.Close()
		}
	}()

	endpoint := "http://" + listener.Addr().String()
	recorder := verifyS3CompatiblePersistence(t, testS3Compatible(endpoint), endpoint)

	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "The connection to the endpoint failed: ") {
		t.Fatalf("status = %d, body = %s, want 400 with the connection error", recorder.Code, recorder.Body.String())
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("the endpoint got %d connections, want the verification to stop after the first", got)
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
	// The HTTP client would send the signed request, and for a 307 its body, to
	// the new host. TestS3CompatibleVerifyTransportRefusesRedirectOfRegionLookup
	// covers the region lookup of AWS S3 buckets.
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			other, otherRequests := newFakeS3(t, false, http.StatusOK, "")
			saved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, other.URL+r.URL.RequestURI(), status)
			}))
			t.Cleanup(saved.Close)

			recorder := verifyS3CompatiblePersistence(t, testS3Compatible(saved.URL), saved.URL)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s, want 400", recorder.Code, recorder.Body.String())
			}
			if want := "redirect (" + strconv.Itoa(status) + " " + http.StatusText(status) + ")"; !strings.Contains(recorder.Body.String(), want) {
				t.Fatalf("body = %s, want it to report the %s", recorder.Body.String(), want)
			}
			if got := otherRequests(); len(got) != 0 {
				t.Fatalf("got %d requests to the redirect target, want none", len(got))
			}
		})
	}
}

func TestVerifyPersistenceS3CompatibleAppliesDeadline(t *testing.T) {
	timeout := s3CompatibleVerifyTimeout
	s3CompatibleVerifyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { s3CompatibleVerifyTimeout = timeout })

	// The upload does not get an answer until the client gives up, or for five
	// seconds if it never does.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(server.Close)

	start := time.Now()
	recorder := verifyS3CompatiblePersistence(t, testS3Compatible(server.URL), server.URL)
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
