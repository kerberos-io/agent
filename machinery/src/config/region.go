package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"

	"github.com/kerberos-io/agent/machinery/src/models"
	log "github.com/sirupsen/logrus"
)

// regionMigrationFailureLogged keeps a failing startup migration (e.g. a
// read-only config.json) from logging on every camera run.
var regionMigrationFailureLogged atomic.Bool

// normalizeRegionForStore returns the motion region as it should be stored.
// A normalized region is clamped and rounded. A legacy region with polygons is
// converted to normalized using the base size resolved for the running stream
// (the size of the snapshot the editors drew on). When that size isn't known
// yet, or the region has no polygons, the region is kept as posted.
func normalizeRegionForStore(region *models.Region, configuration *models.Configuration) *models.Region {
	if region == nil {
		return nil
	}
	if !region.IsNormalized() && len(region.Polygon) == 0 {
		return region
	}
	baseWidth := configuration.Config.Capture.IPCamera.BaseWidth
	baseHeight := configuration.Config.Capture.IPCamera.BaseHeight
	normalized, ok := models.NormalizeRegion(region, baseWidth, baseHeight)
	if !ok {
		log.WithFields(log.Fields{
			"component":   "config",
			"event":       "region_normalize_skipped",
			"base_width":  baseWidth,
			"base_height": baseHeight,
		}).Info("Base size not known yet; storing the motion region in legacy pixels")
		return region
	}
	return normalized
}

// regionIsEnvManaged reports whether the motion region comes from environment
// variables (AGENT_REGION_POLYGON / AGENT_REGION_COORDINATE_SPACE, or ConfigMap
// mode where every setting does). Such a region is applied again on every
// start, so the stored copy must not be migrated.
func regionIsEnvManaged() bool {
	envManaged := EnvManagedConfig()
	if envManaged.All {
		return true
	}
	for _, path := range envManaged.Paths {
		if path == "region" || path == "region.polygon" || path == "region.coordinate_space" {
			return true
		}
	}
	return false
}

// readStoredConfig returns the configuration as it is stored: config.json in
// standalone mode (read again, so values that environment variables put into
// CustomConfig aren't written back), the agent's own MongoDB document
// (CustomConfig) in Factory mode.
func readStoredConfig(configDirectory string, configuration *models.Configuration) (models.Config, error) {
	if os.Getenv("DEPLOYMENT") == "factory" || os.Getenv("MACHINERY_ENVIRONMENT") == "kubernetes" {
		return configuration.CustomConfig, nil
	}
	if os.Getenv("DEPLOYMENT") == "" || os.Getenv("DEPLOYMENT") == "agent" {
		var stored models.Config
		data, err := os.ReadFile(filepath.Join(configDirectory, "data", "config", "config.json"))
		if err != nil {
			return stored, err
		}
		err = json.Unmarshal(data, &stored)
		return stored, err
	}
	return models.Config{}, errors.New("unknown deployment, configuration is not stored by the agent")
}

// MigrateStoredRegion converts a stored legacy motion region (pixels of the
// base frame) to normalized coordinates, once the stream is probed and the base
// size is resolved (configuration.Config.Capture.IPCamera.BaseWidth/Height).
// The converted region is persisted through StoreConfig (config.json or
// MongoDB) and replaces the in-memory region, so motion detection uses it from
// this run on. It does not restart the agent.
//
// Nothing happens when the region comes from environment variables, the base
// size isn't known, the stored region is already normalized or has no
// polygons, or a configuration save is in progress. It returns whether the
// stored region was converted.
func MigrateStoredRegion(configDirectory string, configuration *models.Configuration, communication *models.Communication) (bool, error) {
	baseWidth := configuration.Config.Capture.IPCamera.BaseWidth
	baseHeight := configuration.Config.Capture.IPCamera.BaseHeight
	if baseWidth <= 0 || baseHeight <= 0 {
		return false, nil
	}
	if regionIsEnvManaged() {
		return false, nil
	}

	// Don't race a SaveConfig: it holds IsConfiguring while it stores.
	if communication != nil && communication.IsConfiguring != nil {
		if !communication.IsConfiguring.SetToIf(false, true) {
			return false, nil
		}
		defer communication.IsConfiguring.UnSet()
	}

	stored, err := readStoredConfig(configDirectory, configuration)
	if err != nil {
		return false, logRegionMigrationFailure(err)
	}
	legacy := stored.Region
	if legacy == nil || legacy.IsNormalized() || len(legacy.Polygon) == 0 {
		return false, nil
	}
	normalized, ok := models.NormalizeRegion(legacy, baseWidth, baseHeight)
	if !ok {
		return false, nil
	}

	stored.Region = normalized
	if err := StoreConfig(configDirectory, stored); err != nil {
		return false, logRegionMigrationFailure(err)
	}

	// Use the converted region in memory as well. The effective region only
	// changes when it is the stored one (not, e.g., a Factory global region).
	if region := configuration.Config.Region; region != nil && !region.IsNormalized() &&
		reflect.DeepEqual(region.Polygon, legacy.Polygon) {
		configuration.Config.Region = normalized.Copy()
	}
	configuration.CustomConfig.Region = normalized.Copy()

	log.WithFields(log.Fields{
		"component":   "config",
		"event":       "region_normalized",
		"base_width":  baseWidth,
		"base_height": baseHeight,
		"polygons":    len(normalized.Polygon),
	}).Info("Stored motion region converted to normalized coordinates")
	return true, nil
}

func logRegionMigrationFailure(err error) error {
	if regionMigrationFailureLogged.CompareAndSwap(false, true) {
		log.WithError(err).WithFields(log.Fields{
			"component": "config",
			"event":     "region_normalize_failed",
		}).Warn("Could not convert the stored motion region to normalized coordinates; keeping legacy pixels")
	}
	return err
}
