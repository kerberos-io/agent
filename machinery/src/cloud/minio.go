package cloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/utils"
	"github.com/minio/minio-go/v6"
	"github.com/minio/minio-go/v6/pkg/s3utils"
	log "github.com/sirupsen/logrus"
)

// minioVerifyTimeout bounds a persistence verification, so the settings page
// does not wait minutes for an endpoint that does not answer.
const minioVerifyTimeout = 30 * time.Second

// minioTestObject is written by VerifyMinIO to check write access.
const minioTestObject = "kerberos-agent-test.mp4"

// UploadMinIO uploads a recording to a MinIO bucket, or to any other
// S3-compatible object storage. The object key uses the same dated layout as
// the other uploaders: <directory>/yyyy/mm/dd/<timestamp>-<deviceKey>.mp4.
func UploadMinIO(configuration *models.Configuration, fileName string) (bool, bool, error) {

	config := configuration.Config

	err := validateMinIOSettings(config.MinIO)
	var client *minio.Client
	if err == nil {
		client, err = newMinIOClient(config.MinIO.Endpoint, config.MinIO)
	}
	if err != nil {
		msg := "UploadMinIO: MinIO not properly configured, " + err.Error()
		log.Error(msg)
		return false, false, errors.New(msg)
	}
	settings := config.MinIO

	// If the recording no longer exists on disk there is nothing to upload,
	// so the marker can be dropped instead of retrying indefinitely.
	file, err := utils.OpenRecording("data/recordings", fileName)
	if err != nil {
		if os.IsNotExist(err) {
			log.Info("UploadMinIO: skipping " + fileName + ", file doesn't exist anymore")
			return false, false, nil
		}
		log.WithError(err).Error("UploadMinIO: could not open recording")
		return false, true, err
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		log.WithError(err).Error("UploadMinIO: could not stat recording")
		return false, true, err
	}
	if fileInfo.Size() == 0 {
		log.Warn("UploadMinIO: skipping " + fileName + ", recording is empty")
		return false, false, nil
	}

	deviceKey, startRecording, userMetadata, err := recordingObjectDetails(config, fileName)
	if err != nil {
		log.WithError(err).Error("UploadMinIO: invalid recording upload metadata")
		return false, true, err
	}
	bucket := strings.TrimSpace(settings.Bucket)
	objectName := minioRecordingObjectName(settings.Directory, deviceKey, startRecording)

	log.Info("UploadMinIO: Upload started for " + fileName)
	n, err := client.PutObject(bucket, objectName, file, fileInfo.Size(), minio.PutObjectOptions{
		ContentType:  "video/mp4",
		UserMetadata: userMetadata,
	})
	if err != nil {
		msg := "UploadMinIO: Uploading Failed, " + err.Error()
		log.Error(msg)
		return false, true, errors.New(msg)
	}

	log.Info("UploadMinIO: Upload Finished, " + strconv.FormatInt(n, 10) + " bytes uploaded to " + bucket + "/" + objectName)
	return true, true, nil
}

// VerifyMinIO checks that a test recording can be written to the bucket with
// the credentials from the request. Only write access is needed, so keys that
// may only put objects pass as well. Only the saved endpoint is contacted, so
// credentials are never sent to an endpoint taken from the request body.
func VerifyMinIO(config models.Config, configuredEndpoint string, c *gin.Context) {

	fail := func(msg string) {
		msg = "cloud.VerifyMinIO(): " + msg
		log.Error(msg)
		c.JSON(http.StatusBadRequest, models.APIResponse{
			Data: msg,
		})
	}

	if err := validateMinIOSettings(config.MinIO); err != nil {
		fail("MinIO not properly configured, " + err.Error())
		return
	}
	settings := config.MinIO
	bucket := strings.TrimSpace(settings.Bucket)

	endpoint, err := configuredVerificationURI("MinIO", settings.Endpoint, configuredEndpoint)
	if err != nil {
		fail(err.Error())
		return
	}

	client, err := newMinIOClient(endpoint, settings)
	if err != nil {
		fail(err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), minioVerifyTimeout)
	defer cancel()

	objectName := path.Join(minioDirectory(settings.Directory), minioTestObject)
	_, err = client.PutObjectWithContext(ctx, bucket, objectName, bytes.NewReader(TestFile), int64(len(TestFile)), minio.PutObjectOptions{
		ContentType: "video/mp4",
	})
	if err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchBucket" {
			fail("The bucket " + bucket + " does not exist, create it before uploading recordings.")
		} else {
			fail("Something went wrong while uploading a test recording: " + err.Error())
		}
		return
	}

	log.WithFields(log.Fields{
		"component": "cloud",
		"event":     "persistence_verified",
		"storage":   "minio",
	}).Info("MinIO persistence credentials verified")
	c.JSON(http.StatusOK, models.APIResponse{
		Data: "MinIO is working fine.",
	})
}

// validateMinIOSettings reports the first setting that is missing or invalid.
func validateMinIOSettings(settings *models.MinIO) error {
	if settings == nil {
		return errors.New("no settings found")
	}
	if strings.TrimSpace(settings.Endpoint) == "" {
		return errors.New("the endpoint is missing")
	}
	if _, _, err := minioEndpoint(settings.Endpoint); err != nil {
		return err
	}
	bucket := strings.TrimSpace(settings.Bucket)
	if bucket == "" {
		return errors.New("the bucket is missing")
	}
	if err := s3utils.CheckValidBucketName(bucket); err != nil {
		return errors.New("the bucket name is invalid: " + err.Error())
	}
	if settings.AccessKey == "" || settings.SecretKey == "" {
		return errors.New("the access key and/or secret key is missing")
	}
	return nil
}

// minioEndpoint splits an endpoint URL such as "https://minio.example.com:9000"
// into the host (with port) the MinIO client expects and whether TLS is used.
func minioEndpoint(endpoint string) (string, bool, error) {
	invalid := errors.New("the endpoint must be a URL such as https://minio.example.com:9000, without a path")
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", false, invalid
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false, invalid
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false, invalid
	}
	return u.Host, u.Scheme == "https", nil
}

// newMinIOClient creates a client for the given endpoint URL, using the
// region and credentials from settings. AGENT_TLS_INSECURE skips certificate
// verification, as it does for the other storage providers.
func newMinIOClient(endpoint string, settings *models.MinIO) (*minio.Client, error) {
	host, secure, err := minioEndpoint(endpoint)
	if err != nil {
		return nil, err
	}

	client, err := minio.NewWithRegion(host, settings.AccessKey, settings.SecretKey, secure, strings.TrimSpace(settings.Region))
	if err != nil {
		return nil, err
	}

	if secure && os.Getenv("AGENT_TLS_INSECURE") == "true" {
		transport, err := minio.DefaultTransport(secure)
		if err != nil {
			return nil, err
		}
		if httpTransport, ok := transport.(*http.Transport); ok {
			if httpTransport.TLSClientConfig == nil {
				httpTransport.TLSClientConfig = &tls.Config{}
			}
			httpTransport.TLSClientConfig.InsecureSkipVerify = true
		}
		client.SetCustomTransport(transport)
	}

	return client, nil
}

// minioDirectory normalises the configured directory into an object key
// prefix without leading or trailing slashes. ".." segments are resolved, so
// the prefix cannot climb above the bucket root.
func minioDirectory(directory string) string {
	return strings.Trim(path.Clean("/"+strings.TrimSpace(directory)), "/")
}

func minioRecordingObjectName(directory, deviceKey string, startRecording int64) string {
	return path.Join(
		minioDirectory(directory),
		time.UnixMilli(startRecording).UTC().Format("2006/01/02"),
		strconv.FormatInt(startRecording, 10)+"-"+deviceKey+".mp4",
	)
}
