// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf

import (
	"encoding/json"
	"maps"
	"strconv"
	"testing"

	ctypes "github.com/corazawaf/coraza/v3/types"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	fake "github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/fake"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/mocks"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/pkg"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

// metricsTestDirectives block the requests carrying "X-Block-Test: block-me" in phase 1.
var metricsTestDirectives = []string{
	"SecRuleEngine On",
	`SecRule REQUEST_HEADERS:X-Block-Test "@streq block-me" "id:100001,phase:1,deny,status:403,log,msg:'blocked'"`,
}

// newMetricsTestConfigHandle returns a filter config handle mock expecting the metrics that every
// filter config defines, waf_tx_blocked with its default tags.
func newMetricsTestConfigHandle(ctrl *gomock.Controller) *mocks.MockHttpFilterConfigHandle {
	return newMetricsTestConfigHandleTags(ctrl, "authority", "phase", "rule_id")
}

// newMetricsTestConfigHandleTags returns a filter config handle mock expecting the metrics that
// every filter config defines, with waf_tx_blocked defined with exactly the given tags. Gauges are
// not under test here and are accepted.
func newMetricsTestConfigHandleTags(ctrl *gomock.Controller, blockedTags ...any) *mocks.MockHttpFilterConfigHandle {
	h := mocks.NewMockHttpFilterConfigHandle(ctrl)
	h.EXPECT().DefineCounter("waf_tx_total").Return(shared.MetricID(1), shared.MetricsSuccess)
	h.EXPECT().DefineCounter("waf_tx_blocked", blockedTags...).Return(shared.MetricID(2), shared.MetricsSuccess)
	h.EXPECT().DefineHistogram("waf_tx_duration").Return(shared.MetricID(3), shared.MetricsSuccess)
	h.EXPECT().DefineGauge(gomock.Any()).Return(shared.MetricID(4), shared.MetricsSuccess).AnyTimes()
	h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	return h
}

// newMetricsTestFactory creates a filter factory from metricsTestDirectives (unless config sets its
// own) and the given settings, expecting an accepted configuration on waf_config_load_failed.
func newMetricsTestFactory(t *testing.T, configHandle *mocks.MockHttpFilterConfigHandle, config map[string]any) shared.HttpFilterFactory {
	t.Helper()
	full := map[string]any{"directives": metricsTestDirectives}
	maps.Copy(full, config)
	configBytes, err := json.Marshal(full)
	require.NoError(t, err)
	expectConfigLoaded(configHandle)
	factory, err := (&wafPluginConfigFactory{}).Create(configHandle, configBytes)
	stderrLogOnCleanup(t)
	require.NoError(t, err)
	return factory
}

// newMetricsTestPluginHandle returns a stream handle mock that accepts everything a stream does
// except the tagged counters, which each test expects explicitly: an unexpected waf_tx_blocked
// or waf_rule_matched increment fails the test.
func newMetricsTestPluginHandle(ctrl *gomock.Controller) *mocks.MockHttpFilterHandle {
	h := mocks.NewMockHttpFilterHandle(ctrl)
	h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	h.EXPECT().GetMostSpecificConfig().Return(nil).AnyTimes()
	h.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true).AnyTimes()
	h.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true).AnyTimes()
	h.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().IncrementGaugeValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().DecrementGaugeValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().SetMetadata(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	h.EXPECT().SendLocalResponse(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	return h
}

// driveRequest runs a header-only GET through a new stream of the factory, then ends the stream.
// headers override the default pseudo-headers.
func driveRequest(t *testing.T, factory shared.HttpFilterFactory, h shared.HttpFilterHandle, headers map[string][]string) shared.HeadersStatus {
	t.Helper()
	p, ok := factory.Create(h).(*wafPlugin)
	require.True(t, ok, "failed to cast plugin to wafPlugin")
	m := map[string][]string{":authority": {"example.com:8080"}, ":method": {"GET"}, ":path": {"/"}}
	maps.Copy(m, headers)
	status := p.OnRequestHeaders(fake.NewFakeHeaderMap(m), true)
	p.OnStreamComplete()
	return status
}

func Test_ParseConfigMetrics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   authorityLabel
	}{
		{"unset is the header", `{}`, authorityLabel{}},
		{"null is the header", `{"metrics": null}`, authorityLabel{}},
		{"empty metrics is the header", `{"metrics": {}}`, authorityLabel{}},
		{"authority is the header", `{"metrics": {"authority_label": "authority"}}`, authorityLabel{}},
		{"none", `{"metrics": {"authority_label": "none"}}`, authorityLabel{disabled: true}},
		{"other top-level keys are not checked here", `{"mode": "FULL", "unknown": 1}`, authorityLabel{}},
		{"route_name", `{"metrics": {"authority_label": "route_name"}}`, authorityLabel{source: labelSourceRouteName}},
		{"virtual_host_name", `{"metrics": {"authority_label": "virtual_host_name"}}`, authorityLabel{source: labelSourceVirtualHostName}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseConfig([]byte(tc.config), logger.GetLogger())
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.metrics.authority)
			require.Equal(t, defaultRuleMatches, cfg.metrics.ruleMatches)
		})
	}

	for _, tc := range []struct {
		name   string
		config string
		want   bool
	}{
		{"rule_matches unset is off", `{"metrics": {"authority_label": "none"}}`, false},
		{"rule_matches false", `{"metrics": {"rule_matches": false}}`, false},
		{"rule_matches true", `{"metrics": {"rule_matches": true}}`, true},
		{"rule_matches true with authority_label", `{"metrics": {"authority_label": "route_name", "rule_matches": true}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseConfig([]byte(tc.config), logger.GetLogger())
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.metrics.ruleMatches)
		})
	}

	for _, tc := range []struct {
		name    string
		config  string
		wantErr []string
	}{
		{"invalid json", `{invalid`, []string{"failed to unmarshal config"}},
		{"metrics is not an object", `{"metrics": true}`, []string{"invalid metrics"}},
		{"authority_label is not a string", `{"metrics": {"authority_label": false}}`, []string{"invalid metrics"}},
		{"unknown key", `{"metrics": {"authority_lable": false}}`, []string{"invalid metrics", "authority_lable"}},
		{"authority_literal is not a setting", `{"metrics": {"authority_literal": "shop"}}`, []string{"invalid metrics", "authority_literal"}},
		{
			"unknown authority_label",
			`{"metrics": {"authority_label": "host"}}`,
			[]string{"metrics.authority_label", `"host"`, "authority, none, route_name, virtual_host_name"},
		},
		{"label_source is not a setting", `{"metrics": {"label_source": "route_name"}}`, []string{"invalid metrics", "label_source"}},
		{"rule_matches is not a boolean", `{"metrics": {"rule_matches": "yes"}}`, []string{"invalid metrics"}},
		{"rule_matches is a number", `{"metrics": {"rule_matches": 1}}`, []string{"invalid metrics"}},
		{"misspelled rule_matches", `{"metrics": {"rule_match": true}}`, []string{"invalid metrics", "rule_match"}},
		{
			"invalid rule_matches after a valid authority_label",
			`{"metrics": {"authority_label": "none", "rule_matches": "yes"}}`,
			[]string{"invalid metrics"},
		},
		{
			"unknown authority_label beside a valid rule_matches",
			`{"metrics": {"rule_matches": true, "authority_label": "host"}}`,
			[]string{"metrics.authority_label", `"host"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig([]byte(tc.config), logger.GetLogger())
			require.Error(t, err)
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func Test_InvalidMetricsConfigRejectsFilterConfig(t *testing.T) {
	for _, metrics := range []map[string]any{
		{"authority_lable": false},
		{"authority_literal": "shop"},
		{"authority_label": "host"},
		{"authority_label": false},
		{"rule_matches": "yes"},
		{"rule_match": true},
		{"authority_label": "none", "rule_matches": "yes"},
	} {
		ctrl := gomock.NewController(t)
		// The filter config is rejected before any WAF metric is defined: only waf_config_load_failed is,
		// and it counts the refusal.
		configHandle := mocks.NewMockHttpFilterConfigHandle(ctrl)
		expectConfigLoadFailed(configHandle, "config")
		configBytes, err := json.Marshal(map[string]any{"directives": metricsTestDirectives, "metrics": metrics})
		require.NoError(t, err)
		_, err = (&wafPluginConfigFactory{}).Create(configHandle, configBytes)
		stderrLogOnCleanup(t)
		require.ErrorContains(t, err, "invalid metrics")
	}
}

func Test_PerRouteMetricsConfig(t *testing.T) {
	create := func(metrics map[string]any) error {
		configBytes, err := json.Marshal(map[string]any{"directives": metricsTestDirectives, "metrics": metrics})
		require.NoError(t, err)
		_, err = (&wafPluginConfigFactory{}).CreatePerRoute(configBytes)
		return err
	}
	// Valid settings are accepted, although per-route configurations do not override them.
	require.NoError(t, create(map[string]any{"authority_label": "none"}))
	require.NoError(t, create(map[string]any{"rule_matches": true}))
	// Invalid ones are rejected rather than silently ignored.
	require.ErrorContains(t, create(map[string]any{"authority_lable": false}), "invalid metrics")
	require.ErrorContains(t, create(map[string]any{"authority_literal": "shop"}), "invalid metrics")
	require.ErrorContains(t, create(map[string]any{"rule_matches": "yes"}), "invalid metrics")
}

// Test_MetricsAuthorityLabel checks the tags waf_tx_blocked is defined and recorded with, for every
// metrics setting, through a real filter and Coraza transaction.
func Test_MetricsAuthorityLabel(t *testing.T) {
	blockedPhase := strconv.Itoa(int(ctypes.PhaseRequestHeaders))
	withAuthority := []any{"authority", "phase", "rule_id"}
	for _, tc := range []struct {
		name        string
		config      map[string]any
		definedTags []any
		wantTags    []any
	}{
		{"unset is the header without its port", nil, withAuthority, []any{"attacker-1.example", blockedPhase, "100001"}},
		{"empty metrics", map[string]any{"metrics": map[string]any{}}, withAuthority, []any{"attacker-1.example", blockedPhase, "100001"}},
		{"authority_label authority", map[string]any{"metrics": map[string]any{"authority_label": "authority"}}, withAuthority, []any{"attacker-1.example", blockedPhase, "100001"}},
		{
			"authority_label none defines the metric without the authority tag",
			map[string]any{"metrics": map[string]any{"authority_label": "none"}},
			[]any{"phase", "rule_id"},
			[]any{blockedPhase, "100001"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			factory := newMetricsTestFactory(t, newMetricsTestConfigHandleTags(ctrl, tc.definedTags...), tc.config)
			h := newMetricsTestPluginHandle(ctrl)
			h.EXPECT().IncrementCounterValue(shared.MetricID(2), uint64(1), tc.wantTags...).Return(shared.MetricsSuccess)

			status := driveRequest(t, factory, h, map[string][]string{
				":authority":   {"attacker-1.example:8080"},
				"x-block-test": {"block-me"},
			})
			require.Equal(t, shared.HeadersStatusStop, status)
		})
	}

	// The point of the settings: distinct client-chosen authorities share one series.
	for _, tc := range []struct {
		name        string
		metrics     map[string]any
		definedTags []any
		wantTags    []any
	}{
		{"authority_label none", map[string]any{"authority_label": "none"}, []any{"phase", "rule_id"}, []any{blockedPhase, "100001"}},
	} {
		t.Run(tc.name+" shares one series across authorities", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			factory := newMetricsTestFactory(t, newMetricsTestConfigHandleTags(ctrl, tc.definedTags...), map[string]any{"metrics": tc.metrics})
			authorities := []string{"attacker-1.example", "attacker-2.example:8443", "10.1.2.3"}
			h := newMetricsTestPluginHandle(ctrl)
			h.EXPECT().IncrementCounterValue(shared.MetricID(2), uint64(1), tc.wantTags...).
				Return(shared.MetricsSuccess).Times(len(authorities))
			for _, authority := range authorities {
				status := driveRequest(t, factory, h, map[string][]string{
					":authority":   {authority},
					"x-block-test": {"block-me"},
				})
				require.Equal(t, shared.HeadersStatusStop, status)
			}
		})
	}
}

// Test_MetricsAuthorityLabelInternalBlock checks the tags of the blocks that are not caused by a
// rule (internal errors).
func Test_MetricsAuthorityLabelInternalBlock(t *testing.T) {
	phase := strconv.Itoa(int(ctypes.PhaseRequestBody))
	for _, tc := range []struct {
		name        string
		cfg         metricsConfig
		definedTags []any
		wantTags    []any
	}{
		{"header", metricsConfig{}, []any{"authority", "phase", "rule_id"}, []any{"attacker-1.example", phase, ""}},
		{"authority_label none", metricsConfig{authority: authorityLabel{disabled: true}}, []any{"phase", "rule_id"}, []any{phase, ""}},
		{
			"authority_label route_name",
			metricsConfig{authority: authorityLabel{source: labelSourceRouteName}},
			[]any{"authority", "phase", "rule_id"},
			[]any{"rt-a", phase, ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			m := newMetrics(newMetricsTestConfigHandleTags(ctrl, tc.definedTags...), tc.cfg)
			h := mocks.NewMockHttpFilterHandle(ctrl)
			h.EXPECT().GetAttributeString(shared.AttributeIDXdsRouteName).Return(pkg.UnsafeBufferFromString("rt-a"), true).AnyTimes()
			h.EXPECT().IncrementCounterValue(shared.MetricID(2), uint64(1), tc.wantTags...).Return(shared.MetricsSuccess)
			m.RecordBlockInternal(h, "attacker-1.example", ctypes.PhaseRequestBody)
		})
	}
}

// Test_MetricsLabelSource checks the authority tag of waf_tx_blocked for each name source, through
// a real filter and Coraza transaction: distinct client-chosen authorities share the series of their
// route or virtual host, and a missing name is tagged unresolved.
func Test_MetricsLabelSource(t *testing.T) {
	blockedPhase := strconv.Itoa(int(ctypes.PhaseRequestHeaders))
	withAuthority := []any{"authority", "phase", "rule_id"}
	attribute := func(id shared.AttributeID, v string, ok bool) func(*mocks.MockHttpFilterHandle) {
		return func(h *mocks.MockHttpFilterHandle) {
			h.EXPECT().GetAttributeString(id).Return(pkg.UnsafeBufferFromString(v), ok).AnyTimes()
		}
	}
	for _, tc := range []struct {
		name     string
		source   string
		lookup   func(*mocks.MockHttpFilterHandle)
		wantFrom string
	}{
		{"route_name", "route_name", attribute(shared.AttributeIDXdsRouteName, "rt-a", true), "rt-a"},
		{"virtual_host_name", "virtual_host_name", attribute(shared.AttributeIDXdsVirtualHostName, "vh-a", true), "vh-a"},
		{"route without a name", "route_name", attribute(shared.AttributeIDXdsRouteName, "", true), unresolvedLabel},
		{"Envoy without the route attribute", "route_name", attribute(shared.AttributeIDXdsRouteName, "", false), unresolvedLabel},
		{"virtual host without a name", "virtual_host_name", attribute(shared.AttributeIDXdsVirtualHostName, "", true), unresolvedLabel},
		{"Envoy without the virtual host attribute", "virtual_host_name", attribute(shared.AttributeIDXdsVirtualHostName, "", false), unresolvedLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			factory := newMetricsTestFactory(t, newMetricsTestConfigHandleTags(ctrl, withAuthority...),
				map[string]any{"metrics": map[string]any{"authority_label": tc.source}})
			authorities := []string{"attacker-1.example", "attacker-2.example:8443", "10.1.2.3"}
			h := newMetricsTestPluginHandle(ctrl)
			tc.lookup(h)
			h.EXPECT().IncrementCounterValue(shared.MetricID(2), uint64(1), tc.wantFrom, blockedPhase, "100001").
				Return(shared.MetricsSuccess).Times(len(authorities))
			for _, authority := range authorities {
				status := driveRequest(t, factory, h, map[string][]string{
					":authority":   {authority},
					"x-block-test": {"block-me"},
				})
				require.Equal(t, shared.HeadersStatusStop, status)
			}
		})
	}
}
