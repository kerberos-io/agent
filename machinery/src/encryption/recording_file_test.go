package encryption

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEncryptRecordingFile(t *testing.T) {
	const size = 8 << 20
	for name, content := range map[string][]byte{
		"recording": bytes.Repeat([]byte("frame-01"), size/8),
		"empty":     {},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "clip.mp4")
			if err := os.WriteFile(path, content, 0644); err != nil {
				t.Fatal(err)
			}
			// The first call derives the key.
			if _, err := EncryptRecording(nil, testRecordingKey); err != nil {
				t.Fatal(err)
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if err := EncryptRecordingFile(path, testRecordingKey); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&after)
			if used := after.TotalAlloc - before.TotalAlloc; used > uint64(len(content))+1<<20 {
				t.Errorf("allocated %d bytes for a recording of %d", used, len(content))
			}

			encrypted, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if want := recordingHeaderSize + len(content) + recordingTagSize; len(encrypted) != want {
				t.Errorf("%d bytes, want %d", len(encrypted), want)
			}
			decrypted, err := DecryptRecording(encrypted, testRecordingKey)
			if err != nil || !bytes.Equal(decrypted, content) {
				t.Errorf("the recording does not come back: %v", err)
			}
		})
	}
}

func TestEncryptRecordingFileKeepsTheRecordingOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, []byte("clip"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := EncryptRecordingFile(path, ""); err == nil {
		t.Error("an empty key was accepted")
	}
	if content, _ := os.ReadFile(path); string(content) != "clip" {
		t.Errorf("the recording became %q", content)
	}
	if err := EncryptRecordingFile(path+".missing", testRecordingKey); err == nil {
		t.Error("a missing recording was accepted")
	}
}
