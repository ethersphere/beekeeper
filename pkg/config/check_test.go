package config_test

import (
	"testing"
	"time"

	"github.com/ethersphere/beekeeper/pkg/check/load"
	"github.com/ethersphere/beekeeper/pkg/check/smoke"
	"github.com/ethersphere/beekeeper/pkg/config"
	"gopkg.in/yaml.v3"
)

// checkOptions resolves the options of a check from its YAML definition.
func checkOptions[T any](t *testing.T, in string) T {
	t.Helper()

	var check config.Check
	if err := yaml.Unmarshal([]byte(in), &check); err != nil {
		t.Fatalf("unmarshal check: %v", err)
	}
	got, err := config.Checks[check.Type].NewOptions(config.CheckGlobalConfig{}, check)
	if err != nil {
		t.Fatalf("new options: %v", err)
	}
	opts, ok := got.(T)
	if !ok {
		t.Fatalf("got options of type %T", got)
	}
	return opts
}

func TestSmokeCommittedDepthOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		options   string
		wantDepth uint8
		wantWait  time.Duration
	}{
		{"both set", "{max-committed-depth: 3, committed-depth-check-wait: 1m}", 3, time.Minute},
		{"default wait", "{max-committed-depth: 3}", 3, 5 * time.Minute},
		{"no limit by default", "{content-size: 1}", 0, 5 * time.Minute},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := checkOptions[smoke.Options](t, "{type: smoke, options: "+tc.options+"}")
			if got.MaxCommittedDepth != tc.wantDepth {
				t.Errorf("got max committed depth %d, want %d", got.MaxCommittedDepth, tc.wantDepth)
			}
			if got.CommittedDepthCheckWait != tc.wantWait {
				t.Errorf("got committed depth check wait %s, want %s", got.CommittedDepthCheckWait, tc.wantWait)
			}
		})
	}
}

// TestDefaultPostageLabels verifies that load and smoke do not share postage
// batches when their labels are not configured.
func TestDefaultPostageLabels(t *testing.T) {
	t.Parallel()

	if got := checkOptions[smoke.Options](t, "{type: smoke, options: {content-size: 1}}").PostageLabel; got != "smoke-check" {
		t.Errorf("got smoke label %q, want smoke-check", got)
	}
	if got := checkOptions[load.Options](t, "{type: load, options: {content-size: 1}}").PostageLabel; got != "load-check" {
		t.Errorf("got load label %q, want load-check", got)
	}
}
