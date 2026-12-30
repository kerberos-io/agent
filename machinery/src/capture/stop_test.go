package capture

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/kerberos-io/agent/machinery/src/models"
)

// A recording that is interrupted because the Agent stops is a whole file, and
// waits for its upload.
func TestStoppingFinishesTheRecording(t *testing.T) {
	for name, continuous := range map[string]string{"continuous": "true", "motion": "false"} {
		t.Run(name, func(t *testing.T) {
			r := startRecorder(t, continuous)
			if continuous == "false" {
				r.motion <- models.MotionDataPartial{NumberOfChanges: 1}
			}
			var file string
			r.waitFor("a recording", func() bool {
				_ = filepath.Walk(filepath.Join(r.dir, "data", "recordings"), func(path string, info os.FileInfo, err error) error {
					if err == nil && !info.IsDir() {
						file = path
					}
					return nil
				})
				return file != ""
			})
			time.Sleep(500 * time.Millisecond) // a few pictures
			r.stop()

			if r.queued() != 1 {
				t.Fatalf("%d recordings wait for upload, want 1", r.queued())
			}
			recording, err := mp4.ReadMP4File(file)
			if err != nil {
				t.Fatalf("the recording cannot be read: %v", err)
			}
			if recording.Moov == nil || len(recording.Segments) == 0 {
				t.Fatal("the recording was not finished")
			}
		})
	}
}
