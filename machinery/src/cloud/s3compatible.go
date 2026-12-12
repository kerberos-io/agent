package cloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/gin-gonic/gin"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/utils"
	log "github.com/sirupsen/logrus"
)

// Addressing styles for S3-compatible storage. "auto" sends
// virtual-hosted-style requests (https://<bucket>.<endpoint>/<key>) to AWS S3
// and path-style requests (https://<endpoint>/<bucket>/<key>) to other
// endpoints.
const (
	s3AddressingStyleAuto    = "auto"
	s3AddressingStylePath    = "path"
	s3AddressingStyleVirtual = "virtual"
)

// s3CompatibleDefaultRegion is the region requests are signed for when no
// region is configured and the endpoint is not AWS S3. S3-compatible storage
// generally accepts it.
const s3CompatibleDefaultRegion = "us-east-1"

// awsS3Host matches the host names of AWS S3 endpoints, for example
// s3.amazonaws.com, s3.eu-west-1.amazonaws.com, s3-eu-west-1.amazonaws.com,
// s3.dualstack.eu-west-1.amazonaws.com or s3.cn-north-1.amazonaws.com.cn.
var awsS3Host = regexp.MustCompile(`^s3([.-][a-z0-9-]+)*\.amazonaws\.com(\.cn)?$`)

// s3BucketName matches valid bucket names. Besides the characters AWS S3
// allows, uppercase letters, underscores and colons are accepted, because
// older AWS buckets and some S3-compatible storage use them.
var s3BucketName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{1,61}[A-Za-z0-9]$`)

// s3CompatibleVerifyTimeout bounds a persistence verification, so the settings
// page does not wait minutes for an endpoint that does not answer. It is a
// variable so tests can shorten it.
var s3CompatibleVerifyTimeout = 30 * time.Second

// s3CompatibleTestObject is written by VerifyS3Compatible to check write
// access.
const s3CompatibleTestObject = "kerberos-agent-test.mp4"

// UploadS3Compatible uploads a recording to a bucket on AWS S3 or on any other
// storage with an S3-compatible API, such as MinIO, Ceph, Garage, Wasabi,
// Backblaze B2 or Cloudflare R2. The object key uses the same dated layout as
// the other uploaders: <directory>/yyyy/mm/dd/<timestamp>-<deviceKey>.mp4.
func UploadS3Compatible(configuration *models.Configuration, fileName string) (bool, bool, error) {

	config := configuration.Config

	err := validateS3CompatibleSettings(config.S3Compatible)
	var client *s3.Client
	if err == nil {
		client, err = newS3CompatibleClient(config.S3Compatible.Endpoint, config.S3Compatible, nil)
	}
	if err != nil {
		msg := "UploadS3Compatible: S3-compatible storage not properly configured, " + err.Error()
		log.Error(msg)
		return false, false, errors.New(msg)
	}
	settings := config.S3Compatible

	// If the recording no longer exists on disk there is nothing to upload,
	// so the marker can be dropped instead of retrying indefinitely.
	file, err := utils.OpenRecording("data/recordings", fileName)
	if err != nil {
		if os.IsNotExist(err) {
			log.Info("UploadS3Compatible: skipping " + fileName + ", file doesn't exist anymore")
			return false, false, nil
		}
		log.WithError(err).Error("UploadS3Compatible: could not open recording")
		return false, true, err
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		log.WithError(err).Error("UploadS3Compatible: could not stat recording")
		return false, true, err
	}
	if fileInfo.Size() == 0 {
		log.Warn("UploadS3Compatible: skipping " + fileName + ", recording is empty")
		return false, false, nil
	}

	deviceKey, startRecording, userMetadata, err := recordingObjectDetails(config, fileName)
	if err != nil {
		log.WithError(err).Error("UploadS3Compatible: invalid recording upload metadata")
		return false, true, err
	}
	bucket := strings.TrimSpace(settings.Bucket)
	objectName := s3CompatibleRecordingObjectName(settings.Directory, deviceKey, startRecording)

	log.Info("UploadS3Compatible: Upload started for " + fileName)
	ctx := context.Background()
	region, err := s3CompatibleRegion(ctx, client, settings.Endpoint, settings)
	if err == nil {
		// Recordings larger than one part are sent as a multipart upload. The
		// uploader reads each part from the file while sending it, instead of
		// buffering parts in memory as transfermanager does, which keeps memory
		// use low on small devices.
		uploader := manager.NewUploader(client, func(u *manager.Uploader) {
			u.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			u.ClientOptions = append(u.ClientOptions, withS3Region(region))
		})
		_, err = uploader.Upload(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(bucket),
			Key:         aws.String(objectName),
			Body:        file,
			ContentType: aws.String("video/mp4"),
			Metadata:    userMetadata,
		})
	}
	if err != nil {
		msg := "UploadS3Compatible: Uploading Failed, " + err.Error()
		log.Error(msg)
		return false, true, errors.New(msg)
	}

	log.Info("UploadS3Compatible: Upload Finished, " + strconv.FormatInt(fileInfo.Size(), 10) + " bytes uploaded to " + bucket + "/" + objectName)
	return true, true, nil
}

// VerifyS3Compatible checks that a test recording can be written to the bucket
// with the credentials from the request. Only write access is needed, so keys
// that may only put objects pass as well. Only the saved endpoint is
// contacted, so credentials are never sent to an endpoint taken from the
// request body, and redirects to another address are not followed.
func VerifyS3Compatible(config models.Config, configuredEndpoint string, c *gin.Context) {

	fail := func(msg string) {
		msg = "cloud.VerifyS3Compatible(): " + msg
		log.Error(msg)
		c.JSON(http.StatusBadRequest, models.APIResponse{
			Data: msg,
		})
	}

	if err := validateS3CompatibleSettings(config.S3Compatible); err != nil {
		fail("S3-compatible storage not properly configured, " + err.Error())
		return
	}
	settings := config.S3Compatible
	bucket := strings.TrimSpace(settings.Bucket)

	endpoint, err := configuredVerificationURI("S3-compatible storage", settings.Endpoint, configuredEndpoint)
	if err != nil {
		fail(err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), s3CompatibleVerifyTimeout)
	defer cancel()

	transport := &s3CompatibleVerifyTransport{ctx: ctx, cancel: cancel}
	client, err := newS3CompatibleClient(endpoint, settings, func(base http.RoundTripper) http.RoundTripper {
		transport.base = base
		return transport
	})
	if err != nil {
		fail(err.Error())
		return
	}

	objectName := path.Join(s3CompatibleDirectory(settings.Directory), s3CompatibleTestObject)
	region, err := s3CompatibleRegion(ctx, client, endpoint, settings)
	if err == nil {
		_, err = client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(bucket),
			Key:         aws.String(objectName),
			Body:        bytes.NewReader(TestFile),
			ContentType: aws.String("video/mp4"),
		}, withS3Region(region))
	}
	if err != nil {
		var apiErr smithy.APIError
		var bucketNotFound manager.BucketNotFound
		var responseErr *awshttp.ResponseError
		statusCode := 0
		if errors.As(err, &responseErr) {
			statusCode = responseErr.HTTPStatusCode()
		}
		switch {
		case errors.As(err, &bucketNotFound) || (errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchBucket"):
			fail("The bucket " + bucket + " does not exist, create it before uploading recordings.")
		case isFollowedRedirect(statusCode):
			fail("The endpoint answered with a redirect (" + strconv.Itoa(statusCode) + " " + http.StatusText(statusCode) + "). Redirects to another address are not followed, so set the endpoint to the address of the S3 API.")
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			fail("The endpoint did not complete the test upload within " + s3CompatibleVerifyTimeout.String() + ".")
		case transport.firstError() != nil:
			fail("The connection to the endpoint failed: " + transport.firstError().Error())
		default:
			fail("Something went wrong while uploading a test recording: " + err.Error())
		}
		return
	}

	log.WithFields(log.Fields{
		"component": "cloud",
		"event":     "persistence_verified",
		"storage":   "s3compatible",
	}).Info("S3-compatible storage persistence credentials verified")
	c.JSON(http.StatusOK, models.APIResponse{
		Data: "S3-compatible storage is working fine.",
	})
}

// validateS3CompatibleSettings reports the first setting that is missing or
// invalid.
func validateS3CompatibleSettings(settings *models.S3Compat) error {
	if settings == nil {
		return errors.New("no settings found")
	}
	if strings.TrimSpace(settings.Endpoint) == "" {
		return errors.New("the endpoint is missing")
	}
	endpoint, err := s3CompatibleEndpoint(settings.Endpoint)
	if err != nil {
		return err
	}
	if _, err := s3UsePathStyle(settings.AddressingStyle, endpoint); err != nil {
		return err
	}
	bucket := strings.TrimSpace(settings.Bucket)
	if bucket == "" {
		return errors.New("the bucket is missing")
	}
	if err := checkS3BucketName(bucket); err != nil {
		return errors.New("the bucket name is invalid: " + err.Error())
	}
	if settings.AccessKey == "" || settings.SecretKey == "" {
		return errors.New("the access key and/or secret key is missing")
	}
	return nil
}

// checkS3BucketName reports why a bucket name is not valid.
func checkS3BucketName(bucket string) error {
	switch {
	case !s3BucketName.MatchString(bucket):
		return errors.New("it must be 3 to 63 letters, digits, dots, hyphens, underscores or colons, and start and end with a letter or digit")
	case strings.Contains(bucket, "..") || strings.Contains(bucket, ".-") || strings.Contains(bucket, "-."):
		return errors.New("a dot may not be next to another dot or a hyphen")
	case net.ParseIP(bucket) != nil:
		return errors.New("it may not be an IP address")
	}
	return nil
}

// s3CompatibleEndpoint parses an endpoint URL such as
// "https://s3.example.com:9000" and returns it without a trailing slash. The
// scheme selects whether TLS is used.
func s3CompatibleEndpoint(endpoint string) (*url.URL, error) {
	invalid := errors.New("the endpoint must be a URL such as https://s3.example.com:9000, without a path")
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return nil, invalid
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, invalid
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// isAWSS3Endpoint reports whether the endpoint is AWS S3.
func isAWSS3Endpoint(endpoint *url.URL) bool {
	return awsS3Host.MatchString(strings.ToLower(endpoint.Hostname()))
}

// s3UsePathStyle maps the configured addressing style onto the path-style
// setting of the client. An empty style means "auto": virtual-hosted-style
// requests for AWS S3 endpoints and path-style requests for all other
// endpoints.
func s3UsePathStyle(style string, endpoint *url.URL) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "", s3AddressingStyleAuto:
		return !isAWSS3Endpoint(endpoint), nil
	case s3AddressingStylePath:
		return true, nil
	case s3AddressingStyleVirtual:
		if net.ParseIP(endpoint.Hostname()) != nil {
			return false, errors.New("the virtual addressing style needs an endpoint with a host name, not an IP address")
		}
		return false, nil
	}
	return false, errors.New("the addressing style must be auto, path or virtual")
}

// s3CompatibleRegion returns the region that requests for the bucket are signed
// for: the configured region, or else the region of the bucket for AWS S3 and
// us-east-1 for other endpoints. The region of an AWS S3 bucket is looked up
// with an anonymous HEAD request, so the access key needs no extra permission.
func s3CompatibleRegion(ctx context.Context, client *s3.Client, endpoint string, settings *models.S3Compat) (string, error) {
	if region := strings.TrimSpace(settings.Region); region != "" {
		return region, nil
	}
	endpointURL, err := s3CompatibleEndpoint(endpoint)
	if err != nil {
		return "", err
	}
	if !isAWSS3Endpoint(endpointURL) {
		return s3CompatibleDefaultRegion, nil
	}
	bucket := strings.TrimSpace(settings.Bucket)
	region, err := manager.GetBucketRegion(ctx, client, bucket)
	if err != nil {
		return "", fmt.Errorf("could not look up the region of bucket %s: %w", bucket, err)
	}
	if region == "" {
		return s3CompatibleDefaultRegion, nil
	}
	return region, nil
}

// withS3Region signs a request for the given region.
func withS3Region(region string) func(*s3.Options) {
	return func(options *s3.Options) {
		options.Region = region
	}
}

// s3CompatibleVerifyTransport is the transport of the client used by
// VerifyS3Compatible.
//
//   - Redirects: the HTTP client follows redirects with the signed request and
//     its body, so a redirect from the saved endpoint would send the upload and
//     the request headers to a host that was never saved. The Location header
//     of a redirect to another scheme or host is therefore removed, and the
//     HTTP client hands the redirect to the SDK as an error response instead
//     of following it.
//   - Deadline: the verification context is applied to every request, so the
//     deadline also covers the bucket region lookup and every retry.
//   - Errors: the SDK retries a request that got no response, waiting longer
//     each time, and when the deadline stops the retries it only reports the
//     deadline. The first such error, for example a refused connection or an
//     untrusted certificate, is kept and cancels the verification, so it is
//     reported right away.
type s3CompatibleVerifyTransport struct {
	ctx    context.Context
	cancel context.CancelFunc
	base   http.RoundTripper

	mu  sync.Mutex
	err error
}

func (t *s3CompatibleVerifyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req.WithContext(t.ctx))
	if err != nil {
		t.mu.Lock()
		if t.err == nil {
			t.err = err
		}
		t.mu.Unlock()
		t.cancel()
		return nil, err
	}
	if !isFollowedRedirect(resp.StatusCode) {
		return resp, nil
	}
	if location, err := resp.Location(); err != nil || location.Scheme != req.URL.Scheme || location.Host != req.URL.Host {
		log.Warn("cloud.VerifyS3Compatible(): not following the redirect from " + req.URL.Scheme + "://" + req.URL.Host + " to " + resp.Header.Get("Location"))
		resp.Header.Del("Location")
	}
	return resp, nil
}

// firstError returns the error of the first request that got no response.
func (t *s3CompatibleVerifyTransport) firstError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// isFollowedRedirect reports whether the HTTP client follows a response with
// this status code to its Location.
func isFollowedRedirect(statusCode int) bool {
	switch statusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// newS3CompatibleClient creates a client for the given endpoint URL, using the
// addressing style and credentials from settings. Requests are signed for the
// configured region, or for us-east-1 when it is empty; s3CompatibleRegion
// returns the region to use for the bucket. AGENT_TLS_INSECURE skips
// certificate verification, as it does for the other storage providers. When
// wrap is not nil, the client sends its requests through the transport it
// returns.
func newS3CompatibleClient(endpoint string, settings *models.S3Compat, wrap func(http.RoundTripper) http.RoundTripper) (*s3.Client, error) {
	endpointURL, err := s3CompatibleEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	usePathStyle, err := s3UsePathStyle(settings.AddressingStyle, endpointURL)
	if err != nil {
		return nil, err
	}

	insecure := endpointURL.Scheme == "https" && os.Getenv("AGENT_TLS_INSECURE") == "true"
	httpClient := awshttp.NewBuildableClient()
	if insecure {
		tlsConfig := &tls.Config{}
		if defaults := httpClient.GetTransport().TLSClientConfig; defaults != nil {
			tlsConfig = defaults.Clone()
		}
		tlsConfig.InsecureSkipVerify = true
		httpClient = httpClient.WithTransportOptions(func(transport *http.Transport) {
			transport.TLSClientConfig = tlsConfig
		})
	}

	options := s3.Options{
		BaseEndpoint: aws.String(endpointURL.String()),
		UsePathStyle: usePathStyle,
		Region:       s3CompatibleDefaultRegion,
		Credentials:  credentials.NewStaticCredentialsProvider(settings.AccessKey, settings.SecretKey, ""),
		HTTPClient:   httpClient,
		// Recent SDK versions can add a CRC32 checksum to every upload, which
		// several S3-compatible stores reject, so checksums are only sent and
		// validated when an operation requires them. The uploader in
		// UploadS3Compatible has a setting of its own for this.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if region := strings.TrimSpace(settings.Region); region != "" {
		options.Region = region
	}
	if wrap != nil {
		options.HTTPClient = &http.Client{Transport: wrap(httpClient.GetTransport())}
	}
	return s3.New(options), nil
}

// s3CompatibleDirectory normalises the configured directory into an object key
// prefix without leading or trailing slashes. ".." segments are resolved, so
// the prefix cannot climb above the bucket root.
func s3CompatibleDirectory(directory string) string {
	return strings.Trim(path.Clean("/"+strings.TrimSpace(directory)), "/")
}

func s3CompatibleRecordingObjectName(directory, deviceKey string, startRecording int64) string {
	return path.Join(
		s3CompatibleDirectory(directory),
		time.UnixMilli(startRecording).UTC().Format("2006/01/02"),
		strconv.FormatInt(startRecording, 10)+"-"+deviceKey+".mp4",
	)
}
