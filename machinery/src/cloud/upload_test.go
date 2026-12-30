package cloud

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kerberos-io/agent/machinery/src/models"
)

const waitingRecording = "1564859471_6-474162_oprit_577-283-727-375_1153_27.mp4"

func waitingForVault(t *testing.T, uri string) *models.Configuration {
	t.Helper()
	withRecording(t, waitingRecording, []byte("recording"))
	if err := os.MkdirAll("data/cloud", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("data/cloud/"+waitingRecording, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	previousCount, previousTimeout := kstorageRetryCount, kstorageRetryTimeout
	kstorageRetryCount, kstorageRetryTimeout = 0, 0
	t.Cleanup(func() { kstorageRetryCount, kstorageRetryTimeout = previousCount, previousTimeout })
	t.Setenv("AGENT_DISABLE_RESUMABLE_UPLOAD", "true")
	return &models.Configuration{Config: models.Config{
		Key: "device-key", Cloud: "kstorage", RemoveAfterUpload: "true",
		KStorage:          &models.KStorage{URI: uri, AccessKey: "a", SecretAccessKey: "s", Directory: "d", Provider: "p", MaxRetries: 10},
		KStorageSecondary: &models.KStorage{},
	}}
}

func TestUploadBeforeStop(t *testing.T) {
	accept := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	t.Run("uploads what waits", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(accept))
		defer server.Close()
		if left := UploadBeforeStop(t.Context(), ".", waitingForVault(t, server.URL)); left != 0 {
			t.Fatalf("%d left", left)
		}
		if _, err := os.Stat("data/recordings/" + waitingRecording); !os.IsNotExist(err) {
			t.Fatalf("the uploaded recording is still there: %v", err)
		}
	})
	t.Run("does not keep trying a storage that refuses", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if left := UploadBeforeStop(ctx, ".", waitingForVault(t, server.URL)); left != 1 || ctx.Err() != nil {
			t.Fatalf("%d left, %v", left, ctx.Err())
		}
	})
	t.Run("tries a refused recording once, also when another is accepted", func(t *testing.T) {
		const accepted = "1564859472_6-474162_oprit_577-283-727-375_1153_27.mp4"
		var refusals atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Kerberos-Storage-FileName") == accepted {
				accept(w, r)
				return
			}
			refusals.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		configuration := waitingForVault(t, server.URL)
		for _, file := range []string{"data/recordings/" + accepted, "data/cloud/" + accepted} {
			if err := os.WriteFile(file, []byte("recording"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if left := UploadBeforeStop(t.Context(), ".", configuration); left != 1 || refusals.Load() != 1 {
			t.Fatalf("%d left, refused %d times", left, refusals.Load())
		}
	})
	t.Run("does not wait between resumable attempts", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		configuration := waitingForVault(t, server.URL)
		t.Setenv("AGENT_DISABLE_RESUMABLE_UPLOAD", "false")
		start := time.Now()
		if left := UploadBeforeStop(t.Context(), ".", configuration); left != 1 || time.Since(start) > 2*time.Second {
			t.Fatalf("%d left after %s", left, time.Since(start))
		}
	})
	t.Run("gives up at the deadline", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer server.Close()
		configuration := waitingForVault(t, server.URL)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if left := UploadBeforeStop(ctx, ".", configuration); left != 1 {
			t.Fatalf("%d left", left)
		}
		close(release)
		uploading.Lock() // the upload ended
		uploading.Unlock()
	})
	t.Run("waits for the upload worker", func(t *testing.T) {
		var uploads atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			uploads.Add(1)
			accept(w, r)
		}))
		defer server.Close()
		configuration := waitingForVault(t, server.URL)
		uploading.Lock()
		time.AfterFunc(200*time.Millisecond, func() {
			if uploads.Load() != 0 {
				t.Error("uploaded while the worker was busy")
			}
			uploading.Unlock()
		})
		if left := UploadBeforeStop(t.Context(), ".", configuration); left != 0 || uploads.Load() == 0 {
			t.Fatalf("%d left, %d uploads", left, uploads.Load())
		}
	})
	t.Run("offline", func(t *testing.T) {
		configuration := waitingForVault(t, "http://127.0.0.1:1")
		configuration.Config.Offline = "true"
		if left := UploadBeforeStop(t.Context(), ".", configuration); left != 0 {
			t.Fatalf("%d left", left)
		}
	})
}
