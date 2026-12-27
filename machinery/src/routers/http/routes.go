package http

import (
	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/kerberos-io/agent/machinery/src/capture"
	"github.com/kerberos-io/agent/machinery/src/components"
	"github.com/kerberos-io/agent/machinery/src/onvif"
	"github.com/kerberos-io/agent/machinery/src/routers/websocket"

	"github.com/kerberos-io/agent/machinery/src/cloud"
	"github.com/kerberos-io/agent/machinery/src/models"
)

func AddRoutes(r *gin.Engine, authMiddleware *jwt.GinJWTMiddleware, configDirectory string, configuration *models.Configuration, communication *models.Communication, captureDevice *capture.Capture) *gin.RouterGroup {

	r.GET("/health", func(c *gin.Context) {
		HealthCheck(c, communication)
	})

	// The WebSocket carries the live camera stream, so it needs a token like
	// the API. Browsers cannot set headers on WebSocket requests, so the UI
	// passes it as the ?token= query parameter.
	r.GET("/ws", authMiddleware.MiddlewareFunc(), func(c *gin.Context) {
		websocket.WebsocketHandler(c, configuration, communication, captureDevice)
	})

	// This is legacy should be removed in future! Now everything
	// lives under the /api prefix.
	r.GET("/config", authMiddleware.MiddlewareFunc(), func(c *gin.Context) {
		components.GetConfig(c, captureDevice, configuration, communication)
	})

	// This is legacy should be removed in future! Now everything
	// lives under the /api prefix.
	r.POST("/config", authMiddleware.MiddlewareFunc(), func(c *gin.Context) {
		components.UpdateConfig(c, configDirectory, configuration, communication)
	})

	api := r.Group("/api")
	{
		// Public endpoints (no authentication required)
		api.POST("/login", authMiddleware.LoginHandler)

		// Apply JWT authentication middleware.
		// All routes registered below this line require a valid JWT token.
		api.Use(authMiddleware.MiddlewareFunc())
		{
			api.GET("/dashboard", func(c *gin.Context) {
				components.GetDashboard(c, configDirectory, configuration, communication)
			})

			api.POST("/latest-events", func(c *gin.Context) {
				components.GetLatestEvents(c, configDirectory, configuration, communication)
			})

			api.GET("/days", func(c *gin.Context) {
				components.GetDays(c, configDirectory, configuration, communication)
			})

			api.GET("/config", func(c *gin.Context) {
				components.GetConfig(c, captureDevice, configuration, communication)
			})

			api.POST("/config", func(c *gin.Context) {
				components.UpdateConfig(c, configDirectory, configuration, communication)
			})

			// Will verify the hub settings.
			api.POST("/hub/verify", func(c *gin.Context) {
				cloud.VerifyHub(c, configuration.Config.HubURI)
			})

			// Will verify the persistence settings.
			api.POST("/persistence/verify", func(c *gin.Context) {
				cloud.VerifyPersistence(c, configDirectory, configuration.Config.HubURI, savedVaultURI(configuration.Config.KStorage), savedS3CompatibleEndpoint(configuration.Config.S3Compatible))
			})

			// Will verify the secondary persistence settings.
			api.POST("/persistence/secondary/verify", func(c *gin.Context) {
				cloud.VerifySecondaryPersistence(c, configDirectory, savedVaultURI(configuration.Config.KStorageSecondary))
			})

			// Camera specific methods.
			api.POST("/camera/restart", func(c *gin.Context) {
				components.RestartAgent(c, communication)
			})

			api.POST("/camera/stop", func(c *gin.Context) {
				components.StopAgent(c, communication)
			})

			api.POST("/camera/record", func(c *gin.Context) {
				components.MakeRecording(c, communication)
			})

			api.GET("/camera/snapshot/jpeg", func(c *gin.Context) {
				components.GetSnapshotRaw(c, captureDevice, configuration, communication)
			})

			api.GET("/camera/snapshot/base64", func(c *gin.Context) {
				components.GetSnapshotBase64(c, captureDevice, configuration, communication)
			})

			// Onvif specific methods.
			api.GET("/camera/discover", DiscoverCameras)
			api.POST("/camera/onvif/verify", onvif.VerifyOnvifConnection)
			api.POST("/camera/onvif/login", LoginToOnvif)
			api.POST("/camera/onvif/capabilities", GetOnvifCapabilities)
			api.POST("/camera/onvif/presets", GetOnvifPresets)
			api.POST("/camera/onvif/gotopreset", func(c *gin.Context) {
				GoToOnvifPreset(c, configuration)
			})
			api.POST("/camera/onvif/pantilt", DoOnvifPanTilt)
			api.POST("/camera/onvif/zoom", DoOnvifZoom)
			api.POST("/camera/onvif/focus", DoOnvifFocus)
			api.POST("/camera/onvif/inputs", DoGetDigitalInputs)
			api.POST("/camera/onvif/outputs", DoGetRelayOutputs)
			api.POST("/camera/onvif/outputs/:output", DoTriggerRelayOutput)
			api.POST("/camera/verify/:streamType", capture.VerifyCamera)
		}
	}
	return api
}

// savedVaultURI returns the Kerberos Vault URI from the saved configuration,
// which is the only endpoint a persistence verify request may contact.
func savedVaultURI(storage *models.KStorage) string {
	if storage == nil {
		return ""
	}
	return storage.URI
}

// savedS3CompatibleEndpoint returns the S3-compatible storage endpoint from the
// saved configuration, which is the only endpoint a persistence verify request
// may contact.
func savedS3CompatibleEndpoint(storage *models.S3Compat) string {
	if storage == nil {
		return ""
	}
	return storage.Endpoint
}
