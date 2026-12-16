package config_test

import (
	"strings"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestDataPlaneLimitDefaults(t *testing.T) {
	cfg := config.Default()
	cfg.ApplyDefaults()
	if cfg.DataPlane.MaxResolveMB != 64 || cfg.DataPlane.MaxPipeSteps != 16 {
		t.Fatalf("defaults: max_resolve_mb=%d max_pipe_steps=%d", cfg.DataPlane.MaxResolveMB, cfg.DataPlane.MaxPipeSteps)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
}

func TestDataPlaneLimitRelationsAreValidated(t *testing.T) {
	cases := []struct {
		name string
		set  func(*config.DataPlaneConfig)
		want string
	}{
		{"spill above disk budget", func(d *config.DataPlaneConfig) { d.DiskSpillMB, d.MaxDiskMB = 20, 10 }, "disk_spill_mb"},
		{"threshold not below spill size", func(d *config.DataPlaneConfig) { d.ThresholdBytes, d.DiskSpillMB = 2<<20, 1 }, "threshold_bytes"},
		{"threshold above memory budget", func(d *config.DataPlaneConfig) {
			d.ThresholdBytes, d.MaxMemoryMB, d.DiskSpillMB = 3<<20, 2, 100
		}, "max_memory_mb"},
	}
	for _, tc := range cases {
		cfg := config.Default()
		cfg.ApplyDefaults()
		tc.set(&cfg.DataPlane)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want mention of %s", tc.name, err, tc.want)
		}
	}
}

func TestDataPlaneSpillSwitchesDefaultOff(t *testing.T) {
	cfg := config.Default()
	cfg.ApplyDefaults()
	if cfg.DataPlane.SpillStructured || cfg.DataPlane.SpillImages || cfg.DataPlane.ImageThresholdBytes != 0 {
		t.Fatalf("spill switches must default off: %+v", cfg.DataPlane)
	}
	cfg.DataPlane.ImageThresholdBytes = -1
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "image_threshold_bytes") {
		t.Fatalf("negative image_threshold_bytes: err = %v", err)
	}
}
