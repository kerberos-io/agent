package cloud

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/utils"
	log "github.com/sirupsen/logrus"
)

// uploading is held by whoever uploads the waiting recordings, so that one
// recording is never uploaded twice at the same time.
var uploading sync.Mutex

// stopping is set while the Agent stops: a failed upload is then not waited for.
var stopping atomic.Bool

// uploadRecording uploads the recording of an upload marker to the configured
// storage. The marker is removed when it is uploaded, or when there is no
// storage to upload it to (configured is false).
func uploadRecording(configDirectory string, configuration *models.Configuration, config models.Config, markerFileName string) (uploaded, configured bool, err error) {
	fileName := models.RecordingFileNameFromUploadMarker(markerFileName)
	switch config.Cloud {
	case "s3", "kerberoshub":
		uploaded, configured, err = UploadKerberosHub(configuration, fileName)
	case "kstorage", "kerberosvault":
		uploaded, configured, err = UploadKerberosVault(configuration, fileName)
	case "dropbox":
		uploaded, configured, err = UploadDropbox(configuration, fileName)
	case "s3compatible":
		uploaded, configured, err = UploadS3Compatible(configuration, fileName)
	case "aws":
		// Todo: need to be updated, was previously used for hub.
		uploaded, configured, err = UploadS3(configuration, fileName)
	}
	// Todo: gdrive, onedrive, webdav, ftp, sftp, azure and google, see
	// https://github.com/kerberos-io/agent/issues/95

	if uploaded || !configured {
		if err := os.Remove(configDirectory + "/data/cloud/" + markerFileName); err != nil {
			log.Error("HandleUpload: " + err.Error())
		}
	}
	// Check if we need to remove the original recording
	// removeAfterUpload is set to false by default
	if uploaded && config.RemoveAfterUpload != "false" {
		if err := utils.RemoveRecording(configDirectory+"/data/recordings", fileName); err != nil {
			log.Error("HandleUpload: " + err.Error())
		}
	}
	return uploaded, configured, err
}

// UploadBeforeStop uploads the recordings that still wait when the Agent stops,
// until ctx ends. An Agent without a volume loses what is left; one with a
// volume uploads it after its next start. It returns how many are left.
func UploadBeforeStop(ctx context.Context, configDirectory string, configuration *models.Configuration) int {
	if configuration.Config.Offline == "true" {
		return 0
	}
	stopping.Store(true)
	defer stopping.Store(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The upload worker may still be busy with a recording.
		for !uploading.TryLock() {
			if !sleepContext(ctx, 50*time.Millisecond) {
				return
			}
		}
		defer uploading.Unlock()
		uploadWaiting(ctx, configDirectory, configuration)
	}()
	// An upload cannot be interrupted, so a slow one is left behind.
	select {
	case <-done:
	case <-ctx.Done():
	}
	left, _ := utils.ReadDirectory(configDirectory + "/data/cloud/")
	return len(left)
}

// uploadWaiting tries every waiting recording once, also those that are added
// meanwhile: a storage that refuses them does not hold up the stop.
func uploadWaiting(ctx context.Context, configDirectory string, configuration *models.Configuration) {
	config := configuration.Config
	tried := map[string]bool{}
	for found := true; found; {
		found = false
		files, _ := utils.ReadDirectory(configDirectory + "/data/cloud/")
		for _, file := range files {
			if tried[file.Name()] {
				continue
			}
			if ctx.Err() != nil || (config.Cloud == "s3" || config.Cloud == "kerberoshub") && hubUploadPause.Remaining() > 0 {
				return
			}
			tried[file.Name()], found = true, true
			_, _, err := uploadRecording(configDirectory, configuration, config, file.Name())
			if err != nil {
				log.WithError(err).WithFields(log.Fields{
					"component": "upload",
					"event":     "upload_before_stop_failed",
				}).Warn("Could not upload a recording before stopping")
			}
		}
	}
}

func sleepContext(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
