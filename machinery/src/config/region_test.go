package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/tevino/abool"
)

func legacyRegion() *models.Region {
	return &models.Region{
		Name:      "",
		Rectangle: models.Rectangle{X2: 800, Y2: 640},
		Polygon: []models.Polygon{
			{ID: "0", Coordinates: []models.Coordinate{{X: 64, Y: 36}, {X: 576, Y: 36}, {X: 320, Y: 324}}},
			{ID: "1", Coordinates: []models.Coordinate{{X: 0, Y: 0}, {X: 160, Y: 0}, {X: 0, Y: 90}}},
		},
	}
}

func normalizedRegion() *models.Region {
	return &models.Region{
		Name:            "",
		Rectangle:       models.Rectangle{X2: 800, Y2: 640},
		CoordinateSpace: models.CoordinateSpaceNormalized,
		Polygon: []models.Polygon{
			{ID: "0", Coordinates: []models.Coordinate{{X: 0.1, Y: 0.1}, {X: 0.9, Y: 0.1}, {X: 0.5, Y: 0.9}}},
			{ID: "1", Coordinates: []models.Coordinate{{X: 0, Y: 0}, {X: 0.25, Y: 0}, {X: 0, Y: 0.25}}},
		},
	}
}

// standaloneConfigDir prepares a standalone (config.json) deployment.
func standaloneConfigDir(t *testing.T) string {
	t.Helper()
	clearAgentEnv(t)
	t.Setenv("MACHINERY_ENVIRONMENT", "")
	os.Unsetenv("MACHINERY_ENVIRONMENT")
	directory := t.TempDir()
	if err := os.MkdirAll(filepath.Join(directory, "data", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	return directory
}

func writeConfigFile(t *testing.T, directory string, config models.Config) {
	t.Helper()
	data, err := json.MarshalIndent(config, "", "\t")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "data", "config", "config.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readConfigFile(t *testing.T, directory string) (models.Config, map[string]interface{}) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(directory, "data", "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config models.Config
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	return config, raw
}

func TestApplyAgentEnvVarsRegionCoordinateSpace(t *testing.T) {
	for _, prefix := range []string{"", "GLOBAL_"} {
		t.Run("prefix="+prefix+" with coordinate space", func(t *testing.T) {
			clearAgentEnv(t)
			t.Setenv(prefix+"AGENT_REGION_POLYGON", "0.1,0.1;0.9,0.1;0.5,0.9")
			t.Setenv(prefix+"AGENT_REGION_COORDINATE_SPACE", "normalized")
			configuration := &models.Configuration{}
			initConfigPointers(&configuration.Config)

			applyAgentEnvVars(configuration, prefix, false)

			region := configuration.Config.Region
			if !region.IsNormalized() {
				t.Fatalf("coordinate space = %q, want normalized", region.CoordinateSpace)
			}
			want := []models.Coordinate{{X: 0.1, Y: 0.1}, {X: 0.9, Y: 0.1}, {X: 0.5, Y: 0.9}}
			if len(region.Polygon) != 1 || !reflect.DeepEqual(region.Polygon[0].Coordinates, want) {
				t.Fatalf("polygon = %+v, want %+v", region.Polygon, want)
			}
		})

		t.Run("prefix="+prefix+" without coordinate space", func(t *testing.T) {
			clearAgentEnv(t)
			t.Setenv(prefix+"AGENT_REGION_POLYGON", "64,36;576,36;320,324")
			// The region the env polygons replace is normalized (e.g. the
			// bundled config.json): env polygons without a coordinate space
			// are legacy pixels all the same.
			configuration := &models.Configuration{Config: models.Config{Region: normalizedRegion()}}
			initConfigPointers(&configuration.Config)

			applyAgentEnvVars(configuration, prefix, false)

			region := configuration.Config.Region
			if region.IsNormalized() || region.CoordinateSpace != "" {
				t.Fatalf("coordinate space = %q, want legacy (empty)", region.CoordinateSpace)
			}
			if len(region.Polygon) != 1 || region.Polygon[0].Coordinates[1].X != 576 {
				t.Fatalf("polygon = %+v", region.Polygon)
			}
		})
	}

	t.Run("coordinate space without polygons", func(t *testing.T) {
		clearAgentEnv(t)
		t.Setenv("AGENT_REGION_COORDINATE_SPACE", " normalized ")
		configuration := &models.Configuration{}
		initConfigPointers(&configuration.Config)

		applyAgentEnvVars(configuration, "", false)

		if !configuration.Config.Region.IsNormalized() {
			t.Fatalf("coordinate space = %q, want normalized", configuration.Config.Region.CoordinateSpace)
		}
	})

	t.Run("custom layer ignores the global coordinate space", func(t *testing.T) {
		clearAgentEnv(t)
		t.Setenv("GLOBAL_AGENT_REGION_COORDINATE_SPACE", "normalized")
		t.Setenv("AGENT_REGION_POLYGON", "64,36;576,36;320,324")
		configuration := &models.Configuration{}
		initConfigPointers(&configuration.Config)

		applyAgentEnvVars(configuration, "", false)

		if configuration.Config.Region.IsNormalized() {
			t.Fatal("custom env polygons picked up GLOBAL_AGENT_REGION_COORDINATE_SPACE")
		}
	})
}

func TestEnvManagedRegionCoordinateSpace(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("AGENT_REGION_POLYGON", "0.1,0.1;0.9,0.1;0.5,0.9")
	t.Setenv("AGENT_REGION_COORDINATE_SPACE", "normalized")
	got := EnvManagedConfig()
	want := EnvManaged{All: false, Paths: []string{"region.coordinate_space", "region.polygon"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSaveConfigNormalizesRegion(t *testing.T) {
	tests := []struct {
		name                  string
		baseWidth, baseHeight int
		posted                *models.Region
		want                  *models.Region
	}{
		{
			name:      "legacy region is converted with the resolved base size",
			baseWidth: 640, baseHeight: 360,
			posted: legacyRegion(),
			want:   normalizedRegion(),
		},
		{
			name:      "legacy region drawn on stream pixels (no base size configured)",
			baseWidth: 1280, baseHeight: 720,
			posted: &models.Region{Polygon: []models.Polygon{{ID: "0", Coordinates: []models.Coordinate{{X: 128, Y: 72}, {X: 1152, Y: 72}, {X: 640, Y: 648}}}}},
			want: &models.Region{CoordinateSpace: models.CoordinateSpaceNormalized, Polygon: []models.Polygon{
				{ID: "0", Coordinates: []models.Coordinate{{X: 0.1, Y: 0.1}, {X: 0.9, Y: 0.1}, {X: 0.5, Y: 0.9}}},
			}},
		},
		{
			name:      "normalized region is stored as is",
			baseWidth: 640, baseHeight: 360,
			posted: normalizedRegion(),
			want:   normalizedRegion(),
		},
		{
			name:      "normalized region is clamped and rounded",
			baseWidth: 0, baseHeight: 0,
			posted: &models.Region{CoordinateSpace: models.CoordinateSpaceNormalized, Polygon: []models.Polygon{
				{ID: "0", Coordinates: []models.Coordinate{{X: 0.123456, Y: -0.2}, {X: 1.5, Y: 0.5}, {X: 0.5, Y: 0.99999}}},
			}},
			want: &models.Region{CoordinateSpace: models.CoordinateSpaceNormalized, Polygon: []models.Polygon{
				{ID: "0", Coordinates: []models.Coordinate{{X: 0.1235, Y: 0}, {X: 1, Y: 0.5}, {X: 0.5, Y: 1}}},
			}},
		},
		{
			name:      "base size unknown keeps legacy",
			baseWidth: 0, baseHeight: 0,
			posted: legacyRegion(),
			want:   legacyRegion(),
		},
		{
			name:      "legacy region without polygons stays legacy",
			baseWidth: 640, baseHeight: 360,
			posted: &models.Region{Polygon: []models.Polygon{}},
			want:   &models.Region{Polygon: []models.Polygon{}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			directory := standaloneConfigDir(t)
			configuration := &models.Configuration{}
			configuration.Config.Capture.IPCamera.BaseWidth = test.baseWidth
			configuration.Config.Capture.IPCamera.BaseHeight = test.baseHeight

			posted := models.Config{Region: test.posted}
			communication := &models.Communication{IsConfiguring: abool.New()}
			if err := SaveConfig(directory, posted, configuration, communication); err != nil {
				t.Fatal(err)
			}

			saved, raw := readConfigFile(t, directory)
			if !reflect.DeepEqual(saved.Region, test.want) {
				t.Fatalf("stored region = %+v, want %+v", saved.Region, test.want)
			}
			rawRegion := raw["region"].(map[string]interface{})
			if test.want.IsNormalized() && rawRegion["coordinate_space"] != "normalized" {
				t.Fatalf("config.json region = %v, want coordinate_space normalized", rawRegion)
			}
			if !test.want.IsNormalized() {
				if _, ok := rawRegion["coordinate_space"]; ok {
					t.Fatalf("legacy region got a coordinate_space: %v", rawRegion)
				}
			}
		})
	}
}

func TestMigrateStoredRegion(t *testing.T) {
	newConfiguration := func(stored models.Config, baseWidth, baseHeight int) *models.Configuration {
		configuration := &models.Configuration{Config: stored, CustomConfig: stored}
		configuration.Config.Region = stored.Region.Copy()
		configuration.CustomConfig.Region = stored.Region.Copy()
		configuration.Config.Capture.IPCamera.BaseWidth = baseWidth
		configuration.Config.Capture.IPCamera.BaseHeight = baseHeight
		return configuration
	}
	storedConfig := func() models.Config {
		config := models.Config{Name: "camera", Timezone: "Europe/Brussels", Region: legacyRegion()}
		// Base width configured, height derived at runtime: stays as stored.
		config.Capture.IPCamera.BaseWidth = 640
		return config
	}

	t.Run("converts, persists and updates the running config", func(t *testing.T) {
		directory := standaloneConfigDir(t)
		writeConfigFile(t, directory, storedConfig())
		configuration := newConfiguration(storedConfig(), 640, 360)
		communication := &models.Communication{IsConfiguring: abool.New()}

		converted, err := MigrateStoredRegion(directory, configuration, communication)
		if err != nil || !converted {
			t.Fatalf("MigrateStoredRegion() = %v, %v; want true, nil", converted, err)
		}

		saved, _ := readConfigFile(t, directory)
		if !reflect.DeepEqual(saved.Region, normalizedRegion()) {
			t.Fatalf("stored region = %+v, want %+v", saved.Region, normalizedRegion())
		}
		if saved.Capture.IPCamera.BaseWidth != 640 || saved.Capture.IPCamera.BaseHeight != 0 {
			t.Fatalf("stored base size changed to %dx%d", saved.Capture.IPCamera.BaseWidth, saved.Capture.IPCamera.BaseHeight)
		}
		if saved.Name != "camera" || saved.Timezone != "Europe/Brussels" {
			t.Fatalf("other settings changed: %+v", saved)
		}
		if !reflect.DeepEqual(configuration.Config.Region, normalizedRegion()) {
			t.Fatalf("running region = %+v, want normalized", configuration.Config.Region)
		}
		if !reflect.DeepEqual(configuration.CustomConfig.Region, normalizedRegion()) {
			t.Fatalf("custom region = %+v, want normalized", configuration.CustomConfig.Region)
		}
		if configuration.Config.Region == configuration.CustomConfig.Region {
			t.Fatal("running and custom config share one region")
		}
		if communication.IsConfiguring.IsSet() {
			t.Fatal("IsConfiguring is still set")
		}
		select {
		case <-communication.HandleBootstrap:
			t.Fatal("migration requested a restart")
		default:
		}

		// Idempotent: a second run (e.g. after a restart) changes nothing.
		before, _ := os.ReadFile(filepath.Join(directory, "data", "config", "config.json"))
		converted, err = MigrateStoredRegion(directory, configuration, communication)
		if err != nil || converted {
			t.Fatalf("second MigrateStoredRegion() = %v, %v; want false, nil", converted, err)
		}
		after, _ := os.ReadFile(filepath.Join(directory, "data", "config", "config.json"))
		if string(before) != string(after) {
			t.Fatal("second migration rewrote config.json")
		}
	})

	t.Run("does not write env values into config.json", func(t *testing.T) {
		directory := standaloneConfigDir(t)
		writeConfigFile(t, directory, storedConfig())
		configuration := newConfiguration(storedConfig(), 640, 360)
		// CustomConfig holds AGENT_* overrides in standalone mode.
		configuration.CustomConfig.Timezone = "from-env"

		if converted, err := MigrateStoredRegion(directory, configuration, nil); err != nil || !converted {
			t.Fatalf("MigrateStoredRegion() = %v, %v", converted, err)
		}
		saved, _ := readConfigFile(t, directory)
		if saved.Timezone != "Europe/Brussels" {
			t.Fatalf("timezone = %q, want the stored value", saved.Timezone)
		}
	})

	skipped := []struct {
		name                  string
		env                   map[string]string
		stored                models.Config
		baseWidth, baseHeight int
	}{
		{name: "region from AGENT_REGION_POLYGON", env: map[string]string{"AGENT_REGION_POLYGON": "64,36;576,36;320,324"}, stored: storedConfig(), baseWidth: 640, baseHeight: 360},
		{name: "region from GLOBAL_AGENT_REGION_POLYGON", env: map[string]string{"GLOBAL_AGENT_REGION_POLYGON": "64,36;576,36;320,324"}, stored: storedConfig(), baseWidth: 640, baseHeight: 360},
		{name: "coordinate space from env", env: map[string]string{"AGENT_REGION_COORDINATE_SPACE": "pixels"}, stored: storedConfig(), baseWidth: 640, baseHeight: 360},
		{name: "ConfigMap mode", env: map[string]string{"GLOBAL_AGENT_TIMEZONE": "Europe/Brussels"}, stored: storedConfig(), baseWidth: 640, baseHeight: 360},
		{name: "stream not probed", stored: storedConfig(), baseWidth: 640, baseHeight: 0},
		{name: "already normalized", stored: models.Config{Region: normalizedRegion()}, baseWidth: 640, baseHeight: 360},
		{name: "no polygons", stored: models.Config{Region: &models.Region{Polygon: []models.Polygon{}}}, baseWidth: 640, baseHeight: 360},
		{name: "no region", stored: models.Config{}, baseWidth: 640, baseHeight: 360},
	}
	for _, test := range skipped {
		t.Run("skipped: "+test.name, func(t *testing.T) {
			directory := standaloneConfigDir(t)
			for key, value := range test.env {
				t.Setenv(key, value)
			}
			writeConfigFile(t, directory, test.stored)
			before, _ := os.ReadFile(filepath.Join(directory, "data", "config", "config.json"))
			configuration := newConfiguration(test.stored, test.baseWidth, test.baseHeight)
			running := configuration.Config.Region.Copy()

			converted, err := MigrateStoredRegion(directory, configuration, &models.Communication{IsConfiguring: abool.New()})
			if err != nil || converted {
				t.Fatalf("MigrateStoredRegion() = %v, %v; want false, nil", converted, err)
			}
			after, _ := os.ReadFile(filepath.Join(directory, "data", "config", "config.json"))
			if string(before) != string(after) {
				t.Fatal("config.json was rewritten")
			}
			if !reflect.DeepEqual(configuration.Config.Region, running) {
				t.Fatalf("running region changed to %+v", configuration.Config.Region)
			}
		})
	}

	t.Run("skipped while a save is in progress", func(t *testing.T) {
		directory := standaloneConfigDir(t)
		writeConfigFile(t, directory, storedConfig())
		configuration := newConfiguration(storedConfig(), 640, 360)
		communication := &models.Communication{IsConfiguring: abool.New()}
		communication.IsConfiguring.Set()

		if converted, _ := MigrateStoredRegion(directory, configuration, communication); converted {
			t.Fatal("migrated during a save")
		}
		if !communication.IsConfiguring.IsSet() {
			t.Fatal("migration cleared the save's IsConfiguring flag")
		}
	})

	t.Run("read-only config keeps the legacy region running", func(t *testing.T) {
		directory := standaloneConfigDir(t)
		writeConfigFile(t, directory, storedConfig())
		configDir := filepath.Join(directory, "data", "config")
		if err := os.Chmod(filepath.Join(configDir, "config.json"), 0o444); err != nil {
			t.Fatal(err)
		}
		if os.Getuid() == 0 {
			t.Skip("root can write read-only files")
		}
		configuration := newConfiguration(storedConfig(), 640, 360)

		converted, err := MigrateStoredRegion(directory, configuration, nil)
		if err == nil || converted {
			t.Fatalf("MigrateStoredRegion() = %v, %v; want an error", converted, err)
		}
		if !reflect.DeepEqual(configuration.Config.Region, legacyRegion()) {
			t.Fatalf("running region changed to %+v", configuration.Config.Region)
		}
	})
}
