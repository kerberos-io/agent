package cloud

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/utils"
)

func TestResumableEOFRestartPreservesLatestFailure(t *testing.T) {
	previousDelay := tusBackoffBaseDelay
	tusBackoffBaseDelay = 0
	t.Cleanup(func() { tusBackoffBaseDelay = previousDelay })
	const fileName = "1767355200123-device-key.mp4"
	withRecording(t, fileName, []byte("recording"))
	fake := newFakeTus()
	fake.failFinalize = 1
	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && heads.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer server.Close()

	uploaded, responded, supported, _, err := uploadVaultResumable(testVault(server.URL), "public", "device-key", fileName, "test", "primary")
	if uploaded || !responded || !supported || err == nil ||
		!strings.Contains(err.Error(), "unexpected status on PATCH: 502 Bad Gateway") ||
		strings.Contains(err.Error(), "503 Service Unavailable") {
		t.Fatalf("upload = %t/%t/%t, %v; want the latest finalization failure after EOF restart", uploaded, responded, supported, err)
	}
	patches, _ := fake.patchCounts()
	if heads.Load() != 4 || fake.createCount() != 1 || patches != 1 ||
		len(fake.requestsForMethod(http.MethodDelete)) != 1 {
		t.Fatalf("unexpected retry sequence: heads=%d, creates=%d, patches=%d", heads.Load(), fake.createCount(), patches)
	}
}

func TestResumableCreationKeepsLocationAfterBodyReadError(t *testing.T) {
	previousDelay := tusBackoffBaseDelay
	tusBackoffBaseDelay = 0
	t.Cleanup(func() { tusBackoffBaseDelay = previousDelay })
	const fileName = "1767355200123-device-key.mp4"
	payload := []byte("recording")
	withRecording(t, fileName, payload)
	fake := newFakeTus()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Length", "100")
			fake.ServeHTTP(w, r)
			_, _ = io.WriteString(w, "short")
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer server.Close()

	uploaded, responded, supported, _, err := uploadVaultResumable(testVault(server.URL), "public", "device-key", fileName, "test", "primary")
	if !uploaded || !responded || !supported || err != nil {
		t.Fatalf("upload = %t/%t/%t, %v; want success despite the interrupted optional creation body", uploaded, responded, supported, err)
	}
	if fake.createCount() != 1 || fake.totalBytes() != int64(len(payload)) {
		t.Fatalf("created %d slots and uploaded %d bytes; want one reused slot and %d bytes", fake.createCount(), fake.totalBytes(), len(payload))
	}
}

func TestTusCreateStillRequiresLocationAfterBodyReadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "short")
	}))
	defer server.Close()
	location, status, err := tusCreate(server.Client(), server.URL, 8, "",
		func(http.Header, string) {}, "1767355200123-device-key.mp4")
	if location != "" || status != http.StatusCreated || err == nil ||
		!strings.Contains(err.Error(), "missing Location") {
		t.Fatalf("creation = %q, %d, %v; want missing Location error", location, status, err)
	}
}

func TestTusCreateReportsBoundedServerErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"server error", "ERR_INTERNAL_SERVER_ERROR: A region must be set when sending requests to S3.\n", "A region must be set"},
		{"empty error", "", "500 Internal Server Error"},
		{"large error", strings.Repeat("x", 10000), "[truncated]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			location, status, err := tusCreate(server.Client(), server.URL, 8, "",
				func(http.Header, string) {}, "1767355200123-device-key.mp4")
			if location != "" || status != http.StatusInternalServerError || err == nil ||
				!strings.Contains(err.Error(), tc.want) || len(err.Error()) > 4300 {
				t.Fatalf("creation = %q, %d, %v; want bounded server error", location, status, err)
			}
		})
	}
}

func TestResumableCreateFailureRetainsServerCause(t *testing.T) {
	previousDelay := tusBackoffBaseDelay
	tusBackoffBaseDelay = 0
	t.Cleanup(func() { tusBackoffBaseDelay = previousDelay })
	for _, integration := range []string{"vault", "hub"} {
		t.Run(integration, func(t *testing.T) {
			const fileName = "1767355200123-device-key.mp4"
			withRecording(t, fileName, []byte("recording"))
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != tusUploadPath {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "ERR_INTERNAL_SERVER_ERROR: A region must be set when sending requests to S3.")
			}))
			defer server.Close()
			var uploaded, responded, supported bool
			var err error
			if integration == "vault" {
				uploaded, responded, supported, _, err = uploadVaultResumable(testVault(server.URL), "public", "device-key", fileName, "test", "primary")
			} else {
				uploaded, responded, supported, _, err = uploadHubResumable(testHubConfig(server.URL), fileName, "test", "hub")
			}
			if uploaded || !responded || !supported || err == nil ||
				!strings.Contains(err.Error(), "resumable upload did not complete after retries") ||
				!strings.Contains(err.Error(), "A region must be set") {
				t.Fatalf("upload = %t/%t/%t, %v; want original server cause after retries", uploaded, responded, supported, err)
			}
			if requests.Load() != 4 {
				t.Fatalf("creation attempts = %d, want 4 without legacy fallback", requests.Load())
			}
			if _, err := os.Stat(filepath.Join("data/recordings", fileName)); err != nil {
				t.Fatalf("failed upload must retain the local recording: %v", err)
			}
		})
	}
}

func TestUploadKerberosVaultReadsDatedLocalRecordings(t *testing.T) {
	previousCount, previousTimeout := kstorageRetryCount, kstorageRetryTimeout
	t.Cleanup(func() { kstorageRetryCount, kstorageRetryTimeout = previousCount, previousTimeout })
	for _, transport := range []string{"resumable", "legacy"} {
		t.Run(transport, func(t *testing.T) {
			const fileName = "1564859471123-device-key.mp4"
			payload := bytes.Repeat([]byte("video"), 1024)
			withRecording(t, fileName, payload)
			datedPath, err := utils.CreateRecordingPath("data/recordings", fileName, time.Unix(1564859471, 0))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join("data/recordings", fileName), datedPath); err != nil {
				t.Fatal(err)
			}
			withQueuedRecordingFPS(t, fileName, `{"filename":"1564859471123-device-key.mp4","device_key":"device-key","timestamp":1564859471123,"duration":27,"fps":25,"device_name":"camera-name","region_coordinates":"1-2-3-4","number_of_changes":"57"}`)
			fake := newFakeTus()
			var legacyBody []byte
			var legacyHeaders http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if transport == "resumable" {
					fake.ServeHTTP(w, r)
					return
				}
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Error(readErr)
				}
				legacyBody = body
				legacyHeaders = r.Header.Clone()
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			if transport == "legacy" {
				t.Setenv("AGENT_DISABLE_RESUMABLE_UPLOAD", "true")
			} else {
				t.Setenv("AGENT_DISABLE_RESUMABLE_UPLOAD", "false")
			}
			kstorageRetryCount, kstorageRetryTimeout = 0, 0
			vault := testVault(server.URL)
			config := &models.Configuration{Config: models.Config{
				Key:               "changed-config-key",
				KStorage:          &vault,
				KStorageSecondary: &models.KStorage{},
			}}
			uploaded, configured, err := UploadKerberosVault(config, fileName)
			if err != nil || !uploaded || !configured {
				t.Fatalf("UploadKerberosVault() = (%v, %v, %v), want success", uploaded, configured, err)
			}
			if transport == "resumable" {
				if got := fake.totalBytes(); got != int64(len(payload)) {
					t.Fatalf("uploaded %d bytes, want %d", got, len(payload))
				}
				posts := fake.requestsForMethod(http.MethodPost)
				if len(posts) != 1 {
					t.Fatalf("got %d creation requests, want 1", len(posts))
				}
				metadata := decodeTusMetadata(posts[0].header.Get("Upload-Metadata"))
				if metadata["filename"] != fileName || metadata["directory"] != "dir" || metadata["timestamp"] != "1564859471123" ||
					metadata["device"] != "device-key" || metadata["device_name"] != "camera-name" ||
					metadata["region_coordinates"] != "1-2-3-4" || metadata["number_of_changes"] != "57" {
					t.Fatalf("unexpected upload metadata: %#v", metadata)
				}
			} else if !bytes.Equal(legacyBody, payload) ||
				legacyHeaders.Get("X-Kerberos-Storage-FileName") != fileName ||
				legacyHeaders.Get("X-Kerberos-Storage-Directory") != "dir" ||
				legacyHeaders.Get("X-Kerberos-Storage-Device") != "device-key" ||
				legacyHeaders.Get(recordingDeviceNameHeader) != "camera-name" ||
				legacyHeaders.Get(recordingRegionHeader) != "1-2-3-4" ||
				legacyHeaders.Get(recordingChangesHeader) != "57" ||
				legacyHeaders.Get(recordingTimestampHeader) != "1564859471123" {
				t.Fatalf("unexpected legacy upload: %d bytes, headers %#v", len(legacyBody), legacyHeaders)
			}
		})
	}
}

// fakeUpload tracks the state of a single resumable upload on the fake server.
type fakeUpload struct {
	size   int64
	offset int64
}

// recordedRequest captures the method and headers of a request received by the
// fake tus server, so tests can assert the client's per-method auth headers.
type recordedRequest struct {
	method string
	header http.Header
}

// fakeTus is a tiny in-memory implementation of the tus 1.0.0 server protocol,
// sufficient to exercise the agent's resumable client.
type fakeTus struct {
	mu             sync.Mutex
	uploads        map[string]*fakeUpload
	counter        int
	creates        int
	lastPatchBytes int64
	patchSizes     []int64

	// unsupported makes the creation endpoint return 404, simulating an older
	// vault without a tus endpoint.
	unsupported bool
	// failFinalize causes the next N completing PATCH requests to return 502
	// after storing the bytes, simulating a failed completion hook.
	failFinalize int

	// loseProgress simulates a vault that never durably retains the in-progress
	// upload: every PATCH is acknowledged (the response advertises the advanced
	// offset) but the stored offset is immediately reset to 0. HEAD therefore
	// keeps reporting 0 and the next chunk — sent at the advanced offset — is
	// rejected with 409, reproducing the cross-replica ERR_MISMATCHED_OFFSET
	// loop that previously wedged the agent's upload worker forever.
	loseProgress bool

	// requests records the headers of every received request (in order) so
	// tests can assert which auth/routing headers the client sent per method.
	requests []recordedRequest
}

func newFakeTus() *fakeTus {
	return &fakeTus{uploads: map[string]*fakeUpload{}}
}

func (s *fakeTus) seed(size, offset int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counter++
	id := fmt.Sprintf("seed-%d", s.counter)
	s.uploads[id] = &fakeUpload{size: size, offset: offset}
	return id
}

func (s *fakeTus) totalBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for _, u := range s.uploads {
		total += u.offset
	}
	return total
}

func (s *fakeTus) lastPatch() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPatchBytes
}

// patchCounts returns the number of PATCH requests received and the size of each.
func (s *fakeTus) patchCounts() (int, []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sizes := make([]int64, len(s.patchSizes))
	copy(sizes, s.patchSizes)
	return len(s.patchSizes), sizes
}

func (s *fakeTus) createCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creates
}

// requestsForMethod returns the recorded requests for the given HTTP method.
func (s *fakeTus) requestsForMethod(method string) []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []recordedRequest
	for _, req := range s.requests {
		if req.method == method {
			out = append(out, req)
		}
	}
	return out
}

func (s *fakeTus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, tusUploadPath)
	w.Header().Set("Tus-Resumable", tusResumableVersion)

	s.mu.Lock()
	s.requests = append(s.requests, recordedRequest{method: r.Method, header: r.Header.Clone()})
	s.mu.Unlock()

	switch r.Method {
	case http.MethodPost:
		if s.unsupported {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		length, _ := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
		s.mu.Lock()
		s.counter++
		s.creates++
		newID := fmt.Sprintf("up-%d", s.counter)
		s.uploads[newID] = &fakeUpload{size: length}
		s.mu.Unlock()
		w.Header().Set("Location", tusUploadPath+newID)
		w.WriteHeader(http.StatusCreated)

	case http.MethodHead:
		s.mu.Lock()
		u, ok := s.uploads[id]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Upload-Offset", strconv.FormatInt(u.offset, 10))
		w.Header().Set("Upload-Length", strconv.FormatInt(u.size, 10))
		w.WriteHeader(http.StatusOK)

	case http.MethodPatch:
		s.mu.Lock()
		u, ok := s.uploads[id]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if s.loseProgress {
			reqOffset, _ := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
			s.mu.Lock()
			cur := u.offset
			if reqOffset != cur {
				// The offset the client resumes from no longer matches what this
				// "replica" retained, so reject like a vault returning
				// ERR_MISMATCHED_OFFSET.
				s.mu.Unlock()
				w.Header().Set("Upload-Offset", strconv.FormatInt(cur, 10))
				w.WriteHeader(http.StatusConflict)
				return
			}
			n, _ := io.Copy(io.Discard, r.Body)
			s.lastPatchBytes = n
			s.patchSizes = append(s.patchSizes, n)
			// Advertise progress to the client, then immediately forget it so the
			// next chunk (sent at the advanced offset) mismatches again.
			reported := cur + n
			u.offset = 0
			s.mu.Unlock()
			w.Header().Set("Upload-Offset", strconv.FormatInt(reported, 10))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		u.offset += n
		s.lastPatchBytes = n
		s.patchSizes = append(s.patchSizes, n)
		complete := u.offset >= u.size
		failNow := complete && s.failFinalize > 0
		if failNow {
			s.failFinalize--
		}
		offset := u.offset
		s.mu.Unlock()

		w.Header().Set("Upload-Offset", strconv.FormatInt(offset, 10))
		if failNow {
			// Bytes are stored but the (simulated) completion hook failed.
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case http.MethodDelete:
		s.mu.Lock()
		delete(s.uploads, id)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// withRecording switches into a fresh temp working directory containing a
// recording at data/recordings/<fileName>. The working directory is restored on
// cleanup. Tests using this helper must not run in parallel.
func withRecording(t *testing.T, fileName string, payload []byte) {
	t.Helper()
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })

	if err := os.MkdirAll("data/recordings", 0o755); err != nil {
		t.Fatalf("mkdir recordings: %v", err)
	}
	if err := os.WriteFile(filepath.Join("data/recordings", fileName), payload, 0o644); err != nil {
		t.Fatalf("write recording: %v", err)
	}
}

func withQueuedRecordingFPS(t *testing.T, fileName, fps string) {
	t.Helper()
	if err := os.MkdirAll("data/cloud", 0o755); err != nil {
		t.Fatalf("mkdir cloud queue: %v", err)
	}
	markerName := models.RecordingUploadMetadataFileName(fileName)
	if err := os.WriteFile(filepath.Join("data/cloud", markerName), []byte(fps), 0o644); err != nil {
		t.Fatalf("write cloud queue marker: %v", err)
	}
}

func testVault(uri string) models.KStorage {
	return models.KStorage{
		URI:             uri,
		AccessKey:       "ak",
		SecretAccessKey: "sk",
		Provider:        "gcp",
		Directory:       "dir",
	}
}

func TestUploadKerberosVaultSkipsEmptyRecording(t *testing.T) {
	fileName := "1787015373_3-654_office-camera17_0-0-0-0_-1_1960.mp4"
	withRecording(t, fileName, nil)

	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	vault := testVault(server.URL)
	configuration := &models.Configuration{Config: models.Config{
		Key:               "device-key",
		KStorage:          &vault,
		KStorageSecondary: &models.KStorage{},
	}}

	uploaded, configured, err := UploadKerberosVault(configuration, fileName)
	if err != nil {
		t.Fatalf("UploadKerberosVault() error = %v", err)
	}
	if uploaded || configured {
		t.Fatalf("UploadKerberosVault() uploaded/configured = %v/%v, want false/false", uploaded, configured)
	}
	if requestCount != 0 {
		t.Fatalf("Vault received %d requests, want 0", requestCount)
	}
}

func TestUploadVaultResumable_HappyPath(t *testing.T) {
	srv := newFakeTus()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	payload := bytes.Repeat([]byte("x"), 4096)
	withRecording(t, fileName, payload)
	withQueuedRecordingFPS(t, fileName, `{"filename":"recording.mp4","device_key":"device-key","timestamp":1785934709414,"duration":20452,"fps":29.97}`)

	vault := testVault(ts.URL)
	vault.CustomHeaders = `{"site_id":"site-1","equipment_id":"equipment-3"}`
	uploaded, responded, supported, _, err := uploadVaultResumable(vault, "pk", "dev", fileName, "test", "primary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !uploaded || !responded || !supported {
		t.Fatalf("uploaded/responded/supported = %v/%v/%v, want all true", uploaded, responded, supported)
	}
	if got := srv.totalBytes(); got != int64(len(payload)) {
		t.Fatalf("server received %d bytes, want %d", got, len(payload))
	}
	if _, err := os.Stat(tusSidecarPath(fileName, "primary")); !os.IsNotExist(err) {
		t.Fatalf("expected sidecar to be removed after success, stat err = %v", err)
	}
	posts := srv.requestsForMethod(http.MethodPost)
	metadata := decodeTusMetadata(posts[0].header.Get("Upload-Metadata"))
	if got := metadata["fps"]; got != "29.97" {
		t.Fatalf("POST metadata fps = %q, want %q", got, "29.97")
	}
	if got := metadata["duration"]; got != "20452" {
		t.Fatalf("POST metadata duration = %q, want %q", got, "20452")
	}
	if got := metadata["timestamp"]; got != "1785934709414" {
		t.Fatalf("POST metadata timestamp = %q, want %q", got, "1785934709414")
	}
	var customHeaders map[string]string
	if err := json.Unmarshal([]byte(metadata["custom_headers"]), &customHeaders); err != nil {
		t.Fatal(err)
	}
	if customHeaders["site_id"] != "site-1" || customHeaders["equipment_id"] != "equipment-3" {
		t.Fatalf("POST custom header metadata = %#v", customHeaders)
	}
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodPatch} {
		for _, request := range srv.requestsForMethod(method) {
			if request.header.Get("site_id") != "site-1" || request.header.Get("equipment_id") != "equipment-3" {
				t.Fatalf("%s custom headers = %#v", method, request.header)
			}
			if request.header.Get(customHeadersManifestHeader) == "" {
				t.Fatalf("%s is missing the custom header manifest", method)
			}
		}
	}
}

func TestQueuedRecordingFPSValidation(t *testing.T) {
	for _, test := range []struct {
		name string
		fps  string
		want string
	}{
		{name: "json", fps: `{"fps":29}`, want: "29"},
		{name: "json fractional", fps: `{"fps":17.35}`, want: "17.35"},
		{name: "json with future field", fps: `{"fps":29,"codec":"h264"}`, want: "29"},
		{name: "json without fps", fps: `{}`},
		{name: "json invalid fps", fps: `{"fps":241}`},
		{name: "legacy fractional", fps: "29.97", want: "29.97"},
		{name: "legacy trimmed", fps: " 25 \n", want: "25"},
		{name: "empty"},
		{name: "invalid", fps: "invalid"},
		{name: "zero", fps: "0"},
		{name: "negative", fps: "-1"},
		{name: "nan", fps: "NaN"},
		{name: "infinite", fps: "+Inf"},
		{name: "unreasonable", fps: "241"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fileName := "recording.mp4"
			withRecording(t, fileName, []byte("recording"))
			withQueuedRecordingFPS(t, fileName, test.fps)

			if got := queuedRecordingFPS(fileName); got != test.want {
				t.Fatalf("queuedRecordingFPS() = %q, want %q", got, test.want)
			}

			header := make(http.Header)
			setQueuedRecordingMetadataHeaders(header, fileName)
			if got := header.Get(recordingFPSHeader); got != test.want {
				t.Fatalf("legacy FPS header = %q, want %q", got, test.want)
			}
		})
	}
}

func TestQueuedRecordingFPSAllowsMissingHistoricalMarker(t *testing.T) {
	fileName := "recording.mp4"
	withRecording(t, fileName, []byte("recording"))

	if got := queuedRecordingFPS(fileName); got != "" {
		t.Fatalf("queuedRecordingFPS() = %q, want empty for missing marker", got)
	}
	header := make(http.Header)
	setQueuedRecordingMetadataHeaders(header, fileName)
	if got := header.Get(recordingFPSHeader); got != "" {
		t.Fatalf("legacy FPS header = %q, want empty for missing marker", got)
	}
}

func TestQueuedRecordingMetadataHeaders(t *testing.T) {
	fileName := "recording.mp4"
	withRecording(t, fileName, []byte("recording"))
	withQueuedRecordingFPS(t, fileName, `{"filename":"recording.mp4","device_key":"device-key","timestamp":1785934709414,"duration":20452,"fps":25,"encrypted":true}`)

	header := make(http.Header)
	setQueuedRecordingMetadataHeaders(header, fileName)
	if got := header.Get(recordingFPSHeader); got != "25" {
		t.Fatalf("FPS header = %q", got)
	}
	if got := header.Get(recordingDurationHeader); got != "20452" {
		t.Fatalf("duration header = %q", got)
	}
	if got := header.Get(recordingTimestampHeader); got != "1785934709414" {
		t.Fatalf("timestamp header = %q", got)
	}
	if got := header.Get(recordingEncryptedHeader); got != "true" {
		t.Fatalf("encrypted header = %q", got)
	}
	metadata := map[string]string{}
	addRecordingTusMetadata(metadata, fileName)
	if got := metadata["encrypted"]; got != "true" {
		t.Fatalf("encrypted TUS metadata = %q", got)
	}
}

func TestQueuedRecordingFPSAllowsLegacyMarkerFileName(t *testing.T) {
	fileName := "recording.mp4"
	withRecording(t, fileName, []byte("recording"))
	if err := os.MkdirAll("data/cloud", 0o755); err != nil {
		t.Fatalf("mkdir cloud queue: %v", err)
	}
	if err := os.WriteFile(filepath.Join("data/cloud", fileName), []byte("25"), 0o644); err != nil {
		t.Fatalf("write legacy cloud queue marker: %v", err)
	}

	if got := queuedRecordingFPS(fileName); got != "25" {
		t.Fatalf("queuedRecordingFPS() = %q, want legacy marker FPS", got)
	}
}

func TestUploadVaultResumable_Chunked(t *testing.T) {
	srv := newFakeTus()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	// 10 KiB payload uploaded in 4 KiB chunks => 3 PATCH requests (4096+4096+2048).
	payload := bytes.Repeat([]byte("c"), 10240)
	withRecording(t, fileName, payload)
	t.Setenv("AGENT_TUS_CHUNK_SIZE_BYTES", "4096")

	uploaded, _, supported, _, err := uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !uploaded || !supported {
		t.Fatalf("expected chunked upload success, got uploaded=%v supported=%v", uploaded, supported)
	}
	if got := srv.totalBytes(); got != int64(len(payload)) {
		t.Fatalf("server received %d bytes, want %d", got, len(payload))
	}
	count, sizes := srv.patchCounts()
	if count != 3 {
		t.Fatalf("expected 3 chunked PATCH requests, got %d (sizes=%v)", count, sizes)
	}
	want := []int64{4096, 4096, 2048}
	for i, w := range want {
		if sizes[i] != w {
			t.Fatalf("chunk %d size = %d, want %d (sizes=%v)", i, sizes[i], w, sizes)
		}
	}
	if _, err := os.Stat(tusSidecarPath(fileName, "primary")); !os.IsNotExist(err) {
		t.Fatalf("expected sidecar removed after success, stat err = %v", err)
	}
}

func TestUploadVaultResumable_ChunkingDisabled(t *testing.T) {
	srv := newFakeTus()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	payload := bytes.Repeat([]byte("d"), 10240)
	withRecording(t, fileName, payload)
	// 0 disables chunking: the whole file should go out in a single PATCH.
	t.Setenv("AGENT_TUS_CHUNK_SIZE_BYTES", "0")

	uploaded, _, supported, _, err := uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !uploaded || !supported {
		t.Fatalf("expected success, got uploaded=%v supported=%v", uploaded, supported)
	}
	count, sizes := srv.patchCounts()
	if count != 1 {
		t.Fatalf("expected a single PATCH when chunking is disabled, got %d (sizes=%v)", count, sizes)
	}
	if sizes[0] != int64(len(payload)) {
		t.Fatalf("single PATCH size = %d, want %d", sizes[0], len(payload))
	}
}

func TestTusChunkSize(t *testing.T) {
	cases := []struct {
		name string
		env  string
		set  bool
		want int64
	}{
		{name: "default when unset", set: false, want: tusDefaultChunkSize},
		{name: "default on invalid", env: "notanumber", set: true, want: tusDefaultChunkSize},
		{name: "explicit value", env: "65536", set: true, want: 65536},
		{name: "zero disables", env: "0", set: true, want: 0},
		{name: "negative disables", env: "-5", set: true, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("AGENT_TUS_CHUNK_SIZE_BYTES", tc.env)
			} else {
				t.Setenv("AGENT_TUS_CHUNK_SIZE_BYTES", "")
			}
			if got := tusChunkSize(); got != tc.want {
				t.Fatalf("tusChunkSize() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestUploadVaultResumable_Unsupported(t *testing.T) {
	srv := newFakeTus()
	srv.unsupported = true
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "f.mp4"
	withRecording(t, fileName, []byte("hello"))

	uploaded, _, supported, _, _ := uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
	if uploaded {
		t.Fatal("expected uploaded=false against a vault without a tus endpoint")
	}
	if supported {
		t.Fatal("expected supported=false so the caller falls back to the legacy upload")
	}
}

// TestUploadVaultResumable_NetworkErrorKeepsRetryBudget verifies that when the
// vault is unreachable (mimicking the internet being disconnected) the resumable
// upload reports responded=false. That is what stops the caller
// (UploadKerberosVault) from consuming its retry budget and entering the long
// back-off timeout on a transient network outage, so the recording keeps being
// retried until connectivity returns.
func TestUploadVaultResumable_NetworkErrorKeepsRetryBudget(t *testing.T) {
	// Bind then immediately release a loopback port so every connection to it is
	// refused, producing a transport-level error (no HTTP response).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if cerr := ln.Close(); cerr != nil {
		t.Fatalf("close listener: %v", cerr)
	}

	// Keep the between-attempt back-off tiny so the test stays fast.
	oldDelay := tusBackoffBaseDelay
	tusBackoffBaseDelay = time.Millisecond
	defer func() { tusBackoffBaseDelay = oldDelay }()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	withRecording(t, fileName, bytes.Repeat([]byte("n"), 2048))

	uploaded, responded, supported, _, err := uploadVaultResumable(testVault("http://"+addr), "pk", "dev", fileName, "test", "primary")
	if uploaded {
		t.Fatal("expected uploaded=false when the vault is unreachable")
	}
	if !supported {
		t.Fatal("a transport error is not a missing tus endpoint; expected supported=true")
	}
	if responded {
		t.Fatal("expected responded=false for a pure network error so the retry budget is preserved")
	}
	if err == nil {
		t.Fatal("expected an error when the vault is unreachable")
	}
}

func TestUploadVaultResumable_MismatchedOffsetGivesUp(t *testing.T) {
	// A vault that never durably retains the in-progress upload (offset resets to
	// 0 between chunks) makes every resume "progress" by one chunk and then fail
	// the next chunk with 409. Before the high-water gating fix this refreshed the
	// retry budget every attempt and looped forever, wedging the upload worker and
	// saturating the uplink (which starved heartbeats and reported the camera
	// offline). The loop must now be bounded: give up after a fixed number of
	// non-progressing attempts and report responded=true so the caller re-queues.
	srv := newFakeTus()
	srv.loseProgress = true
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Keep the between-attempt back-off tiny so the test stays fast.
	oldDelay := tusBackoffBaseDelay
	tusBackoffBaseDelay = time.Millisecond
	defer func() { tusBackoffBaseDelay = oldDelay }()

	// Force multiple chunks so there is always a second chunk to be rejected.
	t.Setenv("AGENT_TUS_CHUNK_SIZE_BYTES", "4096")

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	withRecording(t, fileName, bytes.Repeat([]byte("m"), 12288))

	done := make(chan struct{})
	var uploaded, responded bool
	var upErr error
	go func() {
		uploaded, responded, _, _, upErr = uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("resumable upload did not terminate: the retry loop is unbounded on a persistent mismatched offset")
	}

	if uploaded {
		t.Fatal("expected uploaded=false when the vault never retains the offset")
	}
	if !responded {
		t.Fatal("expected responded=true (the vault answered) so the caller re-queues the recording")
	}
	if upErr == nil {
		t.Fatal("expected an error when the upload cannot complete")
	}

	// The bounded retry budget must cap the number of PATCH requests. Two PATCHes
	// per attempt across a handful of attempts stays comfortably below this.
	if count, _ := srv.patchCounts(); count > 50 {
		t.Fatalf("expected a bounded number of PATCH requests, got %d (retry loop not bounded)", count)
	}
}

func TestUploadVaultResumable_FinalizeRetry(t *testing.T) {
	srv := newFakeTus()
	srv.failFinalize = 1
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	payload := bytes.Repeat([]byte("y"), 2048)
	withRecording(t, fileName, payload)

	uploaded, _, supported, _, err := uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !uploaded || !supported {
		t.Fatalf("expected success after a failed finalize + restart, got uploaded=%v supported=%v", uploaded, supported)
	}
	if got := srv.createCount(); got < 2 {
		t.Fatalf("expected at least 2 create requests (restart after failed finalize), got %d", got)
	}
}

// When finalization keeps failing the agent gives up, but it must still
// terminate the completed upload: the vault keeps the full object in temporary
// storage (tus-uploads/) until it is finalized or terminated.
func TestUploadVaultResumable_FinalizeGiveUpTerminatesUpload(t *testing.T) {
	srv := newFakeTus()
	srv.failFinalize = 2
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	payload := bytes.Repeat([]byte("y"), 2048)
	withRecording(t, fileName, payload)

	uploaded, responded, supported, _, err := uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
	if err == nil || uploaded {
		t.Fatalf("expected the upload to give up after two failed finalizes, got uploaded=%v err=%v", uploaded, err)
	}
	if !responded || !supported {
		t.Fatalf("expected responded and supported, got responded=%v supported=%v", responded, supported)
	}
	if got := srv.createCount(); got != 2 {
		t.Fatalf("expected 2 create requests, got %d", got)
	}
	if got := len(srv.requestsForMethod(http.MethodDelete)); got != 2 {
		t.Fatalf("expected both completed uploads to be terminated, got %d DELETE requests", got)
	}
	if got := srv.totalBytes(); got != 0 {
		t.Fatalf("expected no uploads left on the server, %d bytes remain", got)
	}
	if _, statErr := os.Stat(tusSidecarPath(fileName, "primary")); !os.IsNotExist(statErr) {
		t.Fatalf("expected the resume sidecar to be removed, stat err=%v", statErr)
	}
}

func TestUploadVaultResumable_ResumeFromSidecar(t *testing.T) {
	srv := newFakeTus()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	total := 8192
	half := 4096
	payload := bytes.Repeat([]byte("z"), total)
	withRecording(t, fileName, payload)

	// Simulate a previous run that uploaded half the file before being interrupted.
	id := srv.seed(int64(total), int64(half))
	baseURL := strings.TrimRight(ts.URL, "/") + tusUploadPath
	saveTusResumeState(tusSidecarPath(fileName, "primary"), tusResumeState{
		UploadURL: strings.TrimRight(baseURL, "/") + "/" + id,
		VaultURI:  baseURL,
		Size:      int64(total),
	})

	uploaded, _, supported, _, err := uploadVaultResumable(testVault(ts.URL), "pk", "dev", fileName, "test", "primary")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !uploaded || !supported {
		t.Fatalf("expected resume success, got uploaded=%v supported=%v", uploaded, supported)
	}
	if got := srv.lastPatch(); got != int64(total-half) {
		t.Fatalf("resume should only send the remaining %d bytes, sent %d", total-half, got)
	}
	if srv.createCount() != 0 {
		t.Fatalf("resume should not create a new upload, got %d creates", srv.createCount())
	}
}

func testHubConfig(hubURI string) *models.Config {
	return &models.Config{
		Key:           "device-key",
		HubURI:        hubURI,
		HubKey:        "hubpub",
		HubPrivateKey: "hubpriv",
		S3:            &models.S3{Region: "eu-west"},
	}
}

// decodeTusMetadata parses a tus Upload-Metadata header value ("key b64,key b64")
// back into a map of decoded key/value pairs.
func decodeTusMetadata(meta string) map[string]string {
	out := map[string]string{}
	if meta == "" {
		return out
	}
	for _, pair := range strings.Split(meta, ",") {
		parts := strings.SplitN(strings.TrimSpace(pair), " ", 2)
		if parts[0] == "" {
			continue
		}
		val := ""
		if len(parts) == 2 {
			if b, err := base64.StdEncoding.DecodeString(parts[1]); err == nil {
				val = string(b)
			}
		}
		out[parts[0]] = val
	}
	return out
}

func TestUploadHubResumable_HappyPath(t *testing.T) {
	srv := newFakeTus()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"
	payload := bytes.Repeat([]byte("h"), 4096)
	withRecording(t, fileName, payload)
	withQueuedRecordingFPS(t, fileName, "29.97")

	uploaded, _, supported, _, err := uploadHubResumable(testHubConfig(ts.URL), fileName, "test", "hub")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !uploaded || !supported {
		t.Fatalf("uploaded/supported = %v/%v, want both true", uploaded, supported)
	}
	if got := srv.totalBytes(); got != int64(len(payload)) {
		t.Fatalf("server received %d bytes, want %d", got, len(payload))
	}

	// The Hub auth headers must be present on every request type (POST/HEAD/PATCH),
	// because Kerberos Hub validates them on each proxied request. Conversely the
	// vault credentials/routing are injected by Kerberos Hub on the agent's behalf
	// and must never be sent by the agent on the hub path.
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodPatch} {
		reqs := srv.requestsForMethod(method)
		if len(reqs) == 0 {
			t.Fatalf("expected at least one %s request", method)
		}
		for _, req := range reqs {
			if got := req.header.Get("X-Kerberos-Hub-PublicKey"); got != "hubpub" {
				t.Errorf("%s: X-Kerberos-Hub-PublicKey = %q, want %q", method, got, "hubpub")
			}
			if got := req.header.Get("X-Kerberos-Hub-PrivateKey"); got != "hubpriv" {
				t.Errorf("%s: X-Kerberos-Hub-PrivateKey = %q, want %q", method, got, "hubpriv")
			}
			if got := req.header.Get("X-Kerberos-Hub-Region"); got != "eu-west" {
				t.Errorf("%s: X-Kerberos-Hub-Region = %q, want %q", method, got, "eu-west")
			}
			if got := req.header.Get("X-Kerberos-Storage-Device"); got != "device-key" {
				t.Errorf("%s: X-Kerberos-Storage-Device = %q, want %q", method, got, "device-key")
			}
			for _, h := range []string{
				"X-Kerberos-Storage-AccessKey",
				"X-Kerberos-Storage-SecretAccessKey",
				"X-Kerberos-Storage-CloudKey",
				"X-Kerberos-Storage-Provider",
				"X-Kerberos-Storage-Directory",
			} {
				if got := req.header.Get(h); got != "" {
					t.Errorf("%s: %s should be empty on the hub path, got %q", method, h, got)
				}
			}
		}
	}

	// The creation request carries the upload metadata; on the hub path it must
	// omit directory/provider/cloudkey (Hub resolves those) but include
	// filename/device/capture. The filename header is also set on create.
	posts := srv.requestsForMethod(http.MethodPost)
	if got := posts[0].header.Get("X-Kerberos-Storage-FileName"); got != fileName {
		t.Errorf("POST X-Kerberos-Storage-FileName = %q, want %q", got, fileName)
	}
	meta := decodeTusMetadata(posts[0].header.Get("Upload-Metadata"))
	for _, omitted := range []string{"directory", "provider", "cloudkey"} {
		if _, ok := meta[omitted]; ok {
			t.Errorf("hub metadata must omit %q, got %v", omitted, meta)
		}
	}
	if meta["filename"] != fileName {
		t.Errorf("hub metadata filename = %q, want %q", meta["filename"], fileName)
	}
	if meta["device"] != "device-key" {
		t.Errorf("hub metadata device = %q, want %q", meta["device"], "device-key")
	}
	if meta["capture"] != "IPCamera" {
		t.Errorf("hub metadata capture = %q, want %q", meta["capture"], "IPCamera")
	}
	if meta["fps"] != "29.97" {
		t.Errorf("hub metadata fps = %q, want %q", meta["fps"], "29.97")
	}
}

func TestUploadHubResumable_Unsupported(t *testing.T) {
	srv := newFakeTus()
	srv.unsupported = true
	ts := httptest.NewServer(srv)
	defer ts.Close()

	fileName := "f.mp4"
	withRecording(t, fileName, []byte("hello"))

	uploaded, _, supported, _, _ := uploadHubResumable(testHubConfig(ts.URL), fileName, "test", "hub")
	if uploaded {
		t.Fatal("expected uploaded=false against a hub without a tus endpoint")
	}
	if supported {
		t.Fatal("expected supported=false so the caller falls back to the legacy upload")
	}
}

func TestEncodeTusMetadata(t *testing.T) {
	got := encodeTusMetadata(map[string]string{
		"b":     "2",
		"a":     "1",
		"empty": "",
	})
	// keys sorted, empty values skipped, values base64-encoded.
	want := "a MQ==,b Mg=="
	if got != want {
		t.Fatalf("encodeTusMetadata = %q, want %q", got, want)
	}
}

func TestResolveTusLocation(t *testing.T) {
	cases := []struct {
		name     string
		base     string
		location string
		want     string
	}{
		{
			name:     "absolute path location",
			base:     "http://host/storage/tus/",
			location: "/storage/tus/abc",
			want:     "http://host/storage/tus/abc",
		},
		{
			name:     "absolute url keeps configured host",
			base:     "http://host/storage/tus/",
			location: "http://internal:8080/storage/tus/xyz",
			want:     "http://host/storage/tus/xyz",
		},
		{
			name:     "relative id",
			base:     "http://host/api/storage/tus/",
			location: "abc",
			want:     "http://host/api/storage/tus/abc",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveTusLocation(tc.base, tc.location); got != tc.want {
				t.Fatalf("resolveTusLocation(%q, %q) = %q, want %q", tc.base, tc.location, got, tc.want)
			}
		})
	}
}

func TestTusResumeStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer os.Chdir(old)

	path := tusSidecarPath("file.mp4", "primary")
	state := tusResumeState{UploadURL: "http://host/storage/tus/abc", VaultURI: "http://host/storage/tus/", Size: 123}
	saveTusResumeState(path, state)

	if got := loadTusResumeState(path, state.VaultURI); got != state.UploadURL {
		t.Fatalf("loadTusResumeState = %q, want %q", got, state.UploadURL)
	}
	// A mismatched vault URI must not be reused.
	if got := loadTusResumeState(path, "http://other/storage/tus/"); got != "" {
		t.Fatalf("loadTusResumeState with mismatched vault = %q, want empty", got)
	}
}
