// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf

import (
	"testing"

	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/mocks"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	waf "github.com/tetratelabs/built-on-envoy/extensions/composer/waf/coraza"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

// configLoadFailedID is the metric id the mocks give waf_config_load_failed.
const configLoadFailedID = shared.MetricID(50)

// expectConfigLoadFailedDefined expects waf_config_load_failed to be defined, and returns that call.
func expectConfigLoadFailedDefined(h *mocks.MockHttpFilterConfigHandle) *gomock.Call {
	return h.EXPECT().DefineCounter("waf_config_load_failed", "reason").Return(configLoadFailedID, shared.MetricsSuccess)
}

// expectConfigLoaded expects what an accepted filter configuration does with waf_config_load_failed:
// it defines it, then creates every reason series at 0.
func expectConfigLoaded(h *mocks.MockHttpFilterConfigHandle) {
	calls := []any{expectConfigLoadFailedDefined(h)}
	for _, reason := range []string{"config", "crs_version", "directives"} {
		calls = append(calls, h.EXPECT().IncrementCounterValue(configLoadFailedID, uint64(0), reason).Return(shared.MetricsSuccess))
	}
	gomock.InOrder(calls...)
}

// expectConfigLoadFailed expects what a refused filter configuration does with waf_config_load_failed:
// it defines it, then increments it by 1 with the reason.
func expectConfigLoadFailed(h *mocks.MockHttpFilterConfigHandle, reason string) {
	gomock.InOrder(
		expectConfigLoadFailedDefined(h),
		h.EXPECT().IncrementCounterValue(configLoadFailedID, uint64(1), reason).Return(shared.MetricsSuccess),
	)
}

// createError is the error the filter configuration was refused with before waf_config_load_failed
// existed: the one parseConfig or GetOrCreateSharedWAFFromConfig returns.
func createError(t *testing.T, config []byte) error {
	t.Helper()
	cfg, err := parseConfig(config, logger.GetLogger())
	if err != nil {
		return err
	}
	_, err = waf.GetOrCreateSharedWAFFromConfig(cfg.engine, logger.GetLogger())
	require.Error(t, err, "the configuration under test must be refused")
	return err
}

func Test_ConfigLoadFailedReasons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		reason string
	}{
		{"invalid json", `{"directives": [`, "config"},
		{"invalid mode", `{"directives": ["SecRuleEngine On"], "mode": "BOGUS"}`, "config"},
		{"invalid metrics", `{"directives": ["SecRuleEngine On"], "metrics": {"authority_lable": false}}`, "config"},
		{"invalid metadata", `{"directives": ["SecRuleEngine On"], "metadata": true}`, "config"},
		{"invalid log_to_envoy", `{"directives": ["SecRuleEngine On"], "log_to_envoy": "true"}`, "config"},
		{"unsupported crs_version", `{"directives": ["SecRuleEngine On"], "crs_version": "v0"}`, "crs_version"},
		// Coraza refuses an unknown directive under any build tags.
		{"unknown directive", `{"directives": ["SecNoSuchDirective On"]}`, "directives"},
		{"missing include", `{"directives": ["Include /nope.conf"]}`, "directives"},
		// A valid crs_version does not make a refusal by Coraza a crs_version one.
		{"unknown directive, crs_version lts", `{"directives": ["SecNoSuchDirective On"], "crs_version": "lts"}`, "directives"},
		{"unknown directive, crs_version latest", `{"directives": ["SecNoSuchDirective On"], "crs_version": "latest"}`, "directives"},
		{"missing CRS include, crs_version latest", `{"directives": ["Include @owasp_crs/nope.conf"], "crs_version": "latest"}`, "directives"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			h := mocks.NewMockHttpFilterConfigHandle(ctrl)
			h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			expectConfigLoadFailed(h, tc.reason)

			factory, err := (&wafPluginConfigFactory{}).Create(h, []byte(tc.config))
			stderrLogOnCleanup(t)
			require.Nil(t, factory)
			// The refusal returns the same error as before the counter.
			require.EqualError(t, err, createError(t, []byte(tc.config)).Error())
		})
	}
}

func Test_ConfigLoadFailedAccepted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config []byte
	}{
		{"directives", []byte(`{"directives": ["SecRuleEngine On"]}`)},
		{"empty config", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			// Expects the metrics every filter configuration defines; any increment by 1 fails the test.
			h := newMetricsTestConfigHandle(ctrl)
			expectConfigLoaded(h)

			factory, err := (&wafPluginConfigFactory{}).Create(h, tc.config)
			stderrLogOnCleanup(t)
			require.NoError(t, err)
			require.NotNil(t, factory)
		})
	}
}

func Test_ConfigLoadFailedNotDefined(t *testing.T) {
	ctrl := gomock.NewController(t)
	h := mocks.NewMockHttpFilterConfigHandle(ctrl)
	h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	// Envoy refuses the definition: nothing is incremented, and the refusal is unchanged.
	h.EXPECT().DefineCounter("waf_config_load_failed", "reason").Return(shared.MetricID(0), shared.MetricsFrozen)

	config := []byte(`{"directives": ["SecRuleEngine On"], "mode": "BOGUS"}`)
	_, err := (&wafPluginConfigFactory{}).Create(h, config)
	stderrLogOnCleanup(t)
	require.EqualError(t, err, createError(t, config).Error())
}
