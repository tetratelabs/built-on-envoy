// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	ctypes "github.com/corazawaf/coraza/v3/types"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	fake "github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/fake"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/pkg"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

// newPluginHandleWithoutPerRouteConfig creates a mock HttpFilterHandle with default expectations including
// GetMostSpecificConfig returning nil (no per-route config).
func newPluginHandleWithoutPerRouteConfig(ctrl *gomock.Controller) *mocks.MockHttpFilterHandle {
	pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
	pluginHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	pluginHandle.EXPECT().GetMostSpecificConfig().Return(nil).AnyTimes()
	expectTxActiveGauge(pluginHandle)
	return pluginHandle
}

// newPluginHandleWithPerRouteConfig creates a mock HttpFilterHandle that returns
// the given per-route config from GetMostSpecificConfig.
func newPluginHandleWithPerRouteConfig(ctrl *gomock.Controller, perRouteConfig any) *mocks.MockHttpFilterHandle {
	pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
	pluginHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	pluginHandle.EXPECT().GetMostSpecificConfig().Return(perRouteConfig).AnyTimes()
	expectTxActiveGauge(pluginHandle)
	return pluginHandle
}

// expectTxActiveGauge allows the waf_tx_active gauge updates, which every
// transaction emits on creation and release.
func expectTxActiveGauge(h *mocks.MockHttpFilterHandle) {
	h.EXPECT().IncrementGaugeValue(shared.MetricID(4), uint64(1)).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().DecrementGaugeValue(shared.MetricID(4), uint64(1)).Return(shared.MetricsSuccess).AnyTimes()
}

// newWAFFactory creates a wafPluginFactory from raw directives, encapsulating the
// JSON marshalling.
func newWAFFactory(t *testing.T, ctrl *gomock.Controller, directives []string, mode string) shared.HttpFilterFactory {
	t.Helper()
	return newWAFFactoryFromConfig(t, ctrl, map[string]any{
		"directives": directives,
		"mode":       mode,
	})
}

// newWAFFactoryFromConfig creates a wafPluginFactory from a raw config map.
func newWAFFactoryFromConfig(t *testing.T, ctrl *gomock.Controller, config map[string]any) shared.HttpFilterFactory {
	t.Helper()
	configBytes, err := json.Marshal(config)
	require.NoError(t, err)

	configHandle := mocks.NewMockHttpFilterConfigHandle(ctrl)
	configHandle.EXPECT().DefineCounter("waf_tx_total").Return(shared.MetricID(1), shared.MetricsSuccess)
	configHandle.EXPECT().DefineCounter("waf_tx_blocked", "authority", "phase", "rule_id").Return(shared.MetricID(2), shared.MetricsSuccess)
	configHandle.EXPECT().DefineHistogram("waf_tx_duration").Return(shared.MetricID(3), shared.MetricsSuccess)
	configHandle.EXPECT().DefineGauge("waf_tx_active").Return(shared.MetricID(4), shared.MetricsSuccess)
	expectConfigLoaded(configHandle)
	configHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()

	factory, err := (&wafPluginConfigFactory{}).Create(configHandle, configBytes)
	stderrLogOnCleanup(t)
	require.NoError(t, err)
	return factory
}

// stderrLogOnCleanup removes the Envoy log handle that a filter config's Create installs when t ends, so that no later
// test logs through a mock of a finished test.
func stderrLogOnCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { logger.UseEnvoyLog(nil) })
}

// Create installs the handle before it builds the WAF, and the WAF logs its build messages where its log_to_envoy
// asks: with true, Coraza's debug log of the directives and the "using OWASP CRS" line go through the handle at info;
// with false, both go to stderr.
func Test_CreateLogsThroughEnvoy(t *testing.T) {
	const crsLine = "using OWASP CRS "
	for _, setting := range []bool{true, false} {
		t.Run(strconv.FormatBool(setting), func(t *testing.T) {
			marker := uniqueMarker("create-logs-through-envoy")
			ctrl := gomock.NewController(t)
			configHandle := mocks.NewMockHttpFilterConfigHandle(ctrl)
			// gomock tries expectations in the order they are set: the specific ones first. Coraza's debug log of
			// the directives it parses shows that the handle is installed before the WAF is built. The marker keeps
			// the message unique, so production sampling, which counts messages across tests, cannot drop it.
			if setting {
				configHandle.EXPECT().Log(shared.LogLevelInfo, "%s", gomock.Cond(func(line any) bool {
					s, ok := line.(string)
					return ok && strings.Contains(s, "Parsing directive") && strings.Contains(s, marker)
				})).MinTimes(1)
			}
			var crsLevels []shared.LogLevel
			configHandle.EXPECT().Log(gomock.Any(), "%s", containing(crsLine)).Do(func(level shared.LogLevel, _ string, _ ...any) {
				crsLevels = append(crsLevels, level)
			}).AnyTimes()
			configHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			expectConfigLoaded(configHandle)
			configHandle.EXPECT().DefineCounter(gomock.Any(), gomock.Any()).Return(shared.MetricID(1), shared.MetricsSuccess).AnyTimes()
			configHandle.EXPECT().DefineCounter(gomock.Any()).Return(shared.MetricID(1), shared.MetricsSuccess).AnyTimes()
			configHandle.EXPECT().DefineHistogram(gomock.Any()).Return(shared.MetricID(2), shared.MetricsSuccess).AnyTimes()
			configHandle.EXPECT().DefineGauge(gomock.Any()).Return(shared.MetricID(3), shared.MetricsSuccess).AnyTimes()

			config, err := json.Marshal(map[string]any{"log_to_envoy": setting, "crs_version": "latest", "directives": []string{
				"SecDebugLogLevel 9", "SecMarker " + marker,
			}})
			require.NoError(t, err)
			stderr := captureStderr(t, func() {
				_, createErr := (&wafPluginConfigFactory{}).Create(configHandle, config)
				stderrLogOnCleanup(t)
				require.NoError(t, createErr)
			})
			onStderr := stderrEntries(t, stderr, crsLine)
			if setting {
				require.Equal(t, []shared.LogLevel{shared.LogLevelInfo}, crsLevels)
				require.Empty(t, onStderr)
				require.NotContains(t, stderr, marker)
			} else {
				require.Empty(t, crsLevels)
				require.Len(t, onStderr, 1)
				require.Equal(t, "info", onStderr[0]["level"])
				require.Equal(t, "latest", onStderr[0]["crs_version"])
				require.NotEmpty(t, stderrEntries(t, stderr, marker))
			}
		})
	}
}

func Test_CreateRefusalCountedWithEnvoyLog(t *testing.T) {
	ctrl := gomock.NewController(t)
	configHandle := mocks.NewMockHttpFilterConfigHandle(ctrl)
	// A refused configuration logs through Envoy while Coraza parses it, and is still counted once in
	// waf_config_load_failed.
	configHandle.EXPECT().Log(shared.LogLevelInfo, "%s", gomock.Cond(func(line any) bool {
		s, ok := line.(string)
		return ok && strings.Contains(s, "Parsing directive") && strings.Contains(s, "create-refusal-counted")
	})).MinTimes(1)
	configHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	expectConfigLoadFailed(configHandle, "directives")

	config, err := json.Marshal(map[string]any{"log_to_envoy": true, "directives": []string{
		"SecDebugLogLevel 9", "SecMarker create-refusal-counted", "SecNoSuchDirective On",
	}})
	require.NoError(t, err)
	stderr := captureStderr(t, func() {
		factory, createErr := (&wafPluginConfigFactory{}).Create(configHandle, config)
		stderrLogOnCleanup(t)
		require.Nil(t, factory)
		require.Error(t, createErr)
	})
	require.NotContains(t, stderr, "create-refusal-counted")
}

func Test_CreateLogsParseWarnToStderr(t *testing.T) {
	const warning = "RESPONSE_ONLY mode is deprecated"
	config, err := json.Marshal(map[string]any{
		"log_to_envoy": true, "directives": []string{"SecRuleEngine On"}, "mode": "RESPONSE_ONLY",
	})
	require.NoError(t, err)
	ctrl := gomock.NewController(t)

	// The configuration's own warning, logged while it is parsed, goes to stderr even with log_to_envoy: the setting
	// is known only once it is parsed. The handle, installed before parsing, must not get it.
	h := newLogTestConfigHandle(ctrl, warning, expectConfigLoaded)
	stderr := captureStderr(t, func() {
		_, err = (&wafPluginConfigFactory{}).Create(h, config)
		stderrLogOnCleanup(t)
		require.NoError(t, err)
	})
	requireStderrEntry(t, stderr, warning+" and will be removed in a future release; use FULL or REQUEST_ONLY instead", "warn")
}

func Test_EnlargeBufferLimitIfNeeded(t *testing.T) {
	t.Run("request body: enlarges when the new chunk reaches the buffer limit", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().ReceivedBufferedRequestBody().Return(false)
		pluginHandle.EXPECT().GetBufferLimit().Return(uint64(10))
		pluginHandle.EXPECT().BufferedRequestBody().Return(fake.NewFakeBodyBuffer([]byte("hello")))
		pluginHandle.EXPECT().ReceivedRequestBody().Return(fake.NewFakeBodyBuffer([]byte("world")))
		pluginHandle.EXPECT().Log(
			shared.LogLevelDebug,
			"Enlarging buffer limit from %d to %d to accommodate request body",
			uint64(10),
			uint64(42),
		)
		pluginHandle.EXPECT().SetBufferLimit(uint64(42))

		plugin := &wafPlugin{handle: pluginHandle}
		plugin.enlargeRequestBufferLimitIfNeeded()
	})

	t.Run("request body: skips when the latest chunk is already buffered", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().ReceivedBufferedRequestBody().Return(true)

		plugin := &wafPlugin{handle: pluginHandle}
		plugin.enlargeRequestBufferLimitIfNeeded()
	})

	t.Run("response body: enlarges when the new chunk reaches the buffer limit", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().ReceivedBufferedResponseBody().Return(false)
		pluginHandle.EXPECT().GetBufferLimit().Return(uint64(12))
		pluginHandle.EXPECT().BufferedResponseBody().Return(fake.NewFakeBodyBuffer([]byte("hello")))
		pluginHandle.EXPECT().ReceivedResponseBody().Return(fake.NewFakeBodyBuffer([]byte("friends")))
		pluginHandle.EXPECT().Log(
			shared.LogLevelDebug,
			"Enlarging buffer limit from %d to %d to accommodate response body",
			uint64(12),
			uint64(44),
		)
		pluginHandle.EXPECT().SetBufferLimit(uint64(44))

		plugin := &wafPlugin{handle: pluginHandle}
		plugin.enlargeResponseBufferLimitIfNeeded()
	})

	t.Run("response body: skips when the latest chunk is already buffered", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().ReceivedBufferedResponseBody().Return(true)

		plugin := &wafPlugin{handle: pluginHandle}
		plugin.enlargeResponseBufferLimitIfNeeded()
	})

	t.Run("response body: skips when the total size stays below the limit", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().ReceivedBufferedResponseBody().Return(false)
		pluginHandle.EXPECT().GetBufferLimit().Return(uint64(16))
		pluginHandle.EXPECT().BufferedResponseBody().Return(fake.NewFakeBodyBuffer([]byte("hello")))
		pluginHandle.EXPECT().ReceivedResponseBody().Return(fake.NewFakeBodyBuffer([]byte("you")))

		plugin := &wafPlugin{handle: pluginHandle}
		plugin.enlargeResponseBufferLimitIfNeeded()
	})
}

func Test_DisableWaf(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	wafPluginFactory := newWAFFactory(t, ctrl, []string{"SecRuleEngine Off"}, "FULL")

	t.Run("WAF disabled should skip processing", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-12345"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
		})

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, false)
		assert.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected header status to continue when WAF is disabled")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"name":"test","value":123}`))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected body status to continue when WAF is disabled")

		trailers := fake.NewFakeHeaderMap(map[string][]string{
			"grpc-status": {"0"},
		})
		trailerStatus := wafPlugin.OnRequestTrailers(trailers)
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus,
			"expected trailer status to continue when WAF is disabled")

		responseHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"application/json"},
		})
		headerStatus = wafPlugin.OnResponseHeaders(responseHeaders, false)
		assert.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected response header status to continue when WAF is disabled")

		responseBodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"result":"success"}`))
		bodyStatus = wafPlugin.OnResponseBody(responseBodyBuffer, false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected response body status to continue when WAF is disabled")

		responseTrailers := fake.NewFakeHeaderMap(map[string][]string{
			"grpc-status": {"0"},
		})
		trailerStatus = wafPlugin.OnResponseTrailers(responseTrailers)
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus,
			"expected response trailer status to continue when WAF is disabled")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Get source address", func(t *testing.T) {
		// Get source address.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)

		plugin := wafPluginFactory.Create(pluginHandle)

		// To simplify the test, we can call the getSourceAddress directly.
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		var address string
		var port int

		// No attribute set, should return default.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString(""), false)
		address, port = wafPlugin.getSourceAddress()
		assert.Equal(t, "127.0.0.1", address, "expected default address")
		assert.Equal(t, 80, port, "expected default port")

		// No port should return default.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1"), true)
		address, port = wafPlugin.getSourceAddress()
		assert.Equal(t, "127.0.0.1", address, "expected default address")
		assert.Equal(t, 80, port, "expected default port")

		// Invalid port.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:xyz"), true)
		address, port = wafPlugin.getSourceAddress()
		assert.Equal(t, "127.0.0.1", address, "expected default address")
		assert.Equal(t, 80, port, "expected default port")

		// Valid address and port.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.7:8080"), true)
		address, port = wafPlugin.getSourceAddress()
		assert.Equal(t, "127.0.0.7", address, "expected address 127.0.0.7")
		assert.Equal(t, 8080, port, "expected port 8080")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Get request protocol", func(t *testing.T) {
		// Get request protocol.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)

		plugin := wafPluginFactory.Create(pluginHandle)

		// To simplify the test, we can call the getRequestProtocol directly.
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		var protocol string

		// No attribute set, should return default.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString(""), false)
		protocol = wafPlugin.getRequestProtocol()
		assert.Equal(t, "HTTP/1.1", protocol, "expected default protocol HTTP/1.1")

		// Attribute set.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/2"), true)
		protocol = wafPlugin.getRequestProtocol()
		assert.Equal(t, "HTTP/2", protocol, "expected protocol HTTP/2")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})
}

func Test_RequestOnlyWaf(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	wafPluginFactory := newWAFFactory(t, ctrl, []string{
		"Include @coraza.conf",
		"Include @ftw.conf",
		"Include @crs-setup.conf",
		"Include @owasp_crs/*.conf",
	}, "REQUEST_ONLY")

	t.Run("Header only request", func(t *testing.T) {
		// Header only request.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-12345"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
		})
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, true)
		assert.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected header status to continue for header only request")
		assert.False(t, wafPlugin.isTunnel, "expected isTunnel to be false for non-upgrade request")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Handle CONNECT request", func(t *testing.T) {
		// Envoy passes a CONNECT request with end_stream=false and no :path: the tunnel
		// payload follows as body data, which ends only with the tunnel. The WAF must run
		// phase 2 on the headers instead of waiting for the end of the body.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"www.coreruleset.org:443"},
			":method":      {"CONNECT"},
			"x-request-id": {"req-12345"},
			"user-agent":   {"ComposerTest/1.0"},
		})
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, false)
		require.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected header status to continue for CONNECT request")
		require.True(t, wafPlugin.isTunnel, "expected isTunnel to be true for CONNECT request")
		require.True(t, wafPlugin.requestBodyProcessed, "expected phase 2 to run on the CONNECT request headers")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte("\x16\x03\x01 tunnel bytes"))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, false)
		require.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected tunnel data to stream through for CONNECT request")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Handle request with upgrade", func(t *testing.T) {
		// Handle request with upgrade.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"connection":   {"keep-alive, Upgrade"},
			"upgrade":      {"websocket"},
			"x-request-id": {"req-12345"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
		})
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, false)
		require.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected header status to continue for upgrade request")
		require.True(t, wafPlugin.isTunnel, "expected isTunnel to be true for upgrade request")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"name":"test","value":123}`))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, false)
		require.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected body status to continue for upgrade request")

		bodyBuffer2 := fake.NewFakeBodyBuffer([]byte{})
		bodyStatus = wafPlugin.OnRequestBody(bodyBuffer2, true)
		require.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected final body status to continue for upgrade request")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Handle request with body", func(t *testing.T) {
		// Handle request with body.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"POST"},
			":path":        {"/submit"},
			"x-request-id": {"req-67890"},
			"user-agent":   {"ComposerTest/1.0"},
			"content-type": {"application/json"},
		})
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, false)
		require.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected header status to stop for request with body")
		require.False(t, wafPlugin.isTunnel, "expected isTunnel to be false for non-upgrade request")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"name":"test","value":123}`))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, false)
		require.Equal(t, shared.BodyStatusStopAndBuffer, bodyStatus,
			"expected body status to stop and buffer for request body")

		// Final body processing.
		bodyBuffer2 := fake.NewFakeBodyBuffer([]byte{})
		pluginHandle.EXPECT().ReceivedBufferedRequestBody().Return(true)
		bodyStatus = wafPlugin.OnRequestBody(bodyBuffer2, true)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected no immediate response from WAF for simple request body")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Handle request with body and trailers", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"POST"},
			":path":        {"/submit"},
			"x-request-id": {"req-54321"},
			"user-agent":   {"ComposerTest/1.0"},
			"content-type": {"application/json"},
		})
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, false)
		require.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected header status to stop for request with body")
		require.False(t, wafPlugin.isTunnel, "expected isTunnel to be false for non-upgrade request")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"name":"test","value":123}`))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, false)
		require.Equal(t, shared.BodyStatusStopAndBuffer, bodyStatus,
			"expected body status to stop and buffer for request body")

		trailers := fake.NewFakeHeaderMap(map[string][]string{
			"grpc-status": {"0"},
		})
		trailerStatus := wafPlugin.OnRequestTrailers(trailers)
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus,
			"expected no immediate response from WAF for simple request trailers")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})

	t.Run("Response should be no-op in request only mode", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		requestHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-12345"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
		})

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		// Run the request phase so a transaction exists. The response phase must
		// still be skipped because the mode is REQUEST_ONLY (not because the
		// transaction is missing).
		require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(requestHeaders, true))
		require.NotNil(t, wafPlugin.txContext, "transaction must stay live until OnStreamComplete")
		require.True(t, wafPlugin.txDone, "analysis must be done once phase 2 completes in REQUEST_ONLY mode")

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"application/json"},
		})
		headerStatus := wafPlugin.OnResponseHeaders(fakeHeaderMap, false)
		assert.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected response headers to be no-op in request only mode")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"result":"success"}`))
		bodyStatus := wafPlugin.OnResponseBody(bodyBuffer, false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected response body to be no-op in request only mode")

		trailers := fake.NewFakeHeaderMap(map[string][]string{
			"grpc-status": {"0"},
		})
		trailerStatus := wafPlugin.OnResponseTrailers(trailers)
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus,
			"expected response trailers to be no-op in request only mode")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})
}

// Test_ResponseOnlyWaf exercises the deprecated RESPONSE_ONLY mode. The request
// phase is skipped (no request-phase rules run), but a transaction is still
// created when the request traverses the filter, so the response phase can be
// evaluated.
// This differs from Test_ResponsePhaseWithoutRequestPhase, where the
// request phase never runs at all and the WAF must fail open.
func Test_ResponseOnlyWaf(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// No SecRuleEngine On: the recommended @coraza.conf runs in DetectionOnly, so
	// response-phase matches are logged but never interrupt. This keeps the test
	// focused on phase routing rather than blocking behavior.
	wafPluginFactory := newWAFFactory(t, ctrl, []string{
		"Include @coraza.conf",
		"Include @ftw.conf",
		"Include @crs-setup.conf",
		"Include @owasp_crs/*.conf",
	}, "RESPONSE_ONLY")

	newRequestHeaders := func() shared.HeaderMap {
		return fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-12345"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
		})
	}

	t.Run("Request phase is a no-op", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
		// Only request.protocol is read: the response-only early return happens before source.address is looked up.
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		headerStatus := wafPlugin.OnRequestHeaders(newRequestHeaders(), false)
		assert.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected request headers to be no-op in response only mode")
		require.NotNil(t, wafPlugin.txContext, "transaction must still be created so the response phase can run")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"result":"success"}`))
		bodyStatus := wafPlugin.OnResponseBody(bodyBuffer, false)
		require.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected request body to be no-op in response only mode")

		trailers := fake.NewFakeHeaderMap(map[string][]string{"grpc-status": {"0"}})
		trailerStatus := wafPlugin.OnRequestTrailers(trailers)
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus, "expected request trailers to be no-op in response only mode")

		wafPlugin.OnStreamComplete()
	})

	t.Run("Response phase is inspected", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		// The request must traverse the filter first so the transaction exists.
		require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(newRequestHeaders(), true))
		require.NotNil(t, wafPlugin.txContext)

		responseHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"application/json"},
		})
		headerStatus := wafPlugin.OnResponseHeaders(responseHeaders, true)
		assert.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected response headers to continue for a clean response in DetectionOnly")

		wafPlugin.OnStreamComplete()
	})
}

// Test_ResponsePhaseWithoutRequestPhase is the regression test for the fail-open
// guard. When Envoy runs the response/encode path without the request/decode path,
// the WAF must not create a new transaction from scratch at response phase. This
// would lead to false positives generated because of the CRS has not been initialized.
func Test_ResponsePhaseWithoutRequestPhase(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Full configuration with FULL mode, CRS and engine On
	factory := newWAFFactory(t, ctrl, []string{
		"Include @coraza.conf",
		"SecRuleEngine On",
		"Include @crs-setup.conf",
		"Include @owasp_crs/*.conf",
	}, "FULL")

	pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
	plugin := factory.Create(pluginHandle)
	wafPlugin, ok := plugin.(*wafPlugin)
	require.True(t, ok, "failed to cast plugin to wafPlugin")

	// OnRequestHeaders is never called, so there is no transaction from the request phase.
	respHeaders := fake.NewFakeHeaderMap(map[string][]string{
		":status":      {"431"},
		"content-type": {"text/html"},
	})
	require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnResponseHeaders(respHeaders, false),
		"response headers must fail open when the request phase never ran")

	body := fake.NewFakeBodyBuffer([]byte("Request Header Fields Too Large"))
	require.Equal(t, shared.BodyStatusContinue, wafPlugin.OnResponseBody(body, true),
		"response body must fail open when the request phase never ran")

	trailers := fake.NewFakeHeaderMap(map[string][]string{"grpc-status": {"0"}})
	require.Equal(t, shared.TrailersStatusContinue, wafPlugin.OnResponseTrailers(trailers),
		"response trailers must fail open when the request phase never ran")

	// No transaction must have been created in the response phase.
	require.Nil(t, wafPlugin.txContext, "no transaction should be created in the response phase")
	wafPlugin.OnStreamComplete()
}

func Test_WellKnownHttpFilterConfigFactories(t *testing.T) {
	factories := WellKnownHttpFilterConfigFactories()
	require.NotNil(t, factories, "expected non-nil factories map")
	require.Len(t, factories, 1, "expected exactly one factory")

	factory, ok := factories[ExtensionName]
	require.True(t, ok, "expected factory for extension name %q", ExtensionName)
	assert.IsType(t, &wafPluginConfigFactory{}, factory,
		"expected factory to be of type *wafPluginConfigFactory")
}

func Test_FullWaf(t *testing.T) {
	// Full WAF tests can be added here.
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	wafPluginFactory := newWAFFactory(t, ctrl, []string{
		"Include @coraza.conf",
		"Include @ftw.conf",
		"Include @crs-setup.conf",
		"Include @owasp_crs/*.conf",
	}, "FULL")

	t.Run("Full WAF request and response processing", func(t *testing.T) {
		// Full WAF request and response processing.
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		// Request processing.
		fakeRequestHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"POST"},
			":path":        {"/submit"},
			"x-request-id": {"req-99999"},
			"user-agent":   {"ComposerTest/1.0"},
			"content-type": {"application/json"},
		})
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		headerStatus := wafPlugin.OnRequestHeaders(fakeRequestHeaders, false)
		require.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected request header status to stop in full WAF mode")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"name":"fulltest","value":456}`))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, false)
		require.Equal(t, shared.BodyStatusStopAndBuffer, bodyStatus,
			"expected request body status to stop and buffer in full WAF mode")

		// Final request body processing.
		bodyBuffer2 := fake.NewFakeBodyBuffer([]byte{})
		pluginHandle.EXPECT().ReceivedBufferedRequestBody().Return(true)
		bodyStatus = wafPlugin.OnRequestBody(bodyBuffer2, true)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus,
			"expected no immediate response from WAF for full request body")

		// Response processing.
		fakeResponseHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"application/json"},
		})
		headerStatus = wafPlugin.OnResponseHeaders(fakeResponseHeaders, false)
		require.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected response header status to stop in full WAF mode")

		responseBodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"result":"fullsuccess"}`))
		bodyStatus = wafPlugin.OnResponseBody(responseBodyBuffer, false)
		require.Equal(t, shared.BodyStatusStopAndBuffer, bodyStatus,
			"expected response body status to stop and buffer in full WAF mode")

		// Trailers processing.
		trailers := fake.NewFakeHeaderMap(map[string][]string{
			"grpc-status": {"0"},
		})
		trailerStatus := wafPlugin.OnResponseTrailers(trailers)
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus,
			"expected no immediate response from WAF for full response trailers")

		// Ensure destroy is called.
		wafPlugin.OnStreamComplete()
	})
}

func Test_BlockRequestWaf(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Use custom rules that block requests with specific patterns.
	// Rule 100001: block request headers if X-Block-Test header is "block-me" (status 403).
	// Rule 100002: block request body if it contains "malicious-payload" (status 403).
	// Rule 100003: block response body if it contains "leaked-secret" (status 403).
	wafPluginFactory := newWAFFactory(t, ctrl, []string{
		"SecRuleEngine On",
		"SecRequestBodyAccess On",
		"SecResponseBodyAccess On",
		`SecResponseBodyMimeType text/plain application/json`,
		`SecRule REQUEST_HEADERS:X-Block-Test "@streq block-me" "id:100001,phase:1,deny,status:403,msg:'Blocked by test rule'"`,
		`SecAction "id:100010,phase:1,pass,nolog,ctl:forceRequestBodyVariable=on"`,
		`SecRule REQUEST_BODY "@contains malicious-payload" "id:100002,phase:2,deny,status:403,msg:'Blocked request body'"`,
		`SecRule RESPONSE_BODY "@contains leaked-secret" "id:100003,phase:4,deny,status:403,msg:'Blocked response body'"`,
	}, "FULL")

	t.Run("Block request on headers", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

		// Expect block metrics: rule 100001, phase 1 (request headers).
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1),
			"example.com",
			strconv.Itoa(int(ctypes.PhaseRequestHeaders)),
			"100001",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100001)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestHeaders))
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_headers_blocked")

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-block-header"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
			"x-block-test": {"block-me"},
		})

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, true)
		assert.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected request to be blocked on headers")

		wafPlugin.OnStreamComplete()
	})

	t.Run("Block request on body", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

		// Expect block metrics: rule 100002, phase 2 (request body).
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1),
			"example.com",
			strconv.Itoa(int(ctypes.PhaseRequestBody)),
			"100002",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100002)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_body_blocked")

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"POST"},
			":path":        {"/submit"},
			"x-request-id": {"req-block-body"},
			"user-agent":   {"ComposerTest/1.0"},
			"content-type": {"application/json"},
		})

		headerStatus := wafPlugin.OnRequestHeaders(fakeHeaderMap, false)
		require.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected header status to stop for request with body")

		bodyBuffer := fake.NewFakeBodyBuffer([]byte(`{"data":"malicious-payload"}`))
		bodyStatus := wafPlugin.OnRequestBody(bodyBuffer, true)
		assert.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus,
			"expected request body to be blocked")

		wafPlugin.OnStreamComplete()
	})

	t.Run("Block response on body", func(t *testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

		plugin := wafPluginFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok, "failed to cast plugin to wafPlugin")

		// Process request headers first (clean request, no block).
		fakeRequestHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com:8080"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-block-response"},
			"user-agent":   {"ComposerTest/1.0"},
			"accept":       {"*/*"},
		})
		headerStatus := wafPlugin.OnRequestHeaders(fakeRequestHeaders, true)
		require.Equal(t, shared.HeadersStatusContinue, headerStatus,
			"expected request headers to continue for clean request")

		// Process response headers.
		fakeResponseHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"application/json"},
		})
		headerStatus = wafPlugin.OnResponseHeaders(fakeResponseHeaders, false)
		require.Equal(t, shared.HeadersStatusStop, headerStatus,
			"expected response header status to stop for response with body")

		// Expect block metrics: rule 100003, phase 4 (response body).
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1),
			"example.com",
			strconv.Itoa(int(ctypes.PhaseResponseBody)),
			"100003",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100003)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_response_body_blocked")

		responseBody := fake.NewFakeBodyBuffer([]byte(`{"secret":"leaked-secret"}`))
		bodyStatus := wafPlugin.OnResponseBody(responseBody, true)
		assert.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus,
			"expected response body to be blocked")

		wafPlugin.OnStreamComplete()
	})
}

func Test_BlockRequest(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Create a real metrics instance backed by mock counters.
	configHandle := mocks.NewMockHttpFilterConfigHandle(ctrl)
	configHandle.EXPECT().DefineCounter("waf_tx_total").Return(shared.MetricID(1), shared.MetricsSuccess)
	configHandle.EXPECT().DefineCounter("waf_tx_blocked", "authority", "phase", "rule_id").Return(shared.MetricID(2), shared.MetricsSuccess)
	configHandle.EXPECT().DefineHistogram("waf_tx_duration").Return(shared.MetricID(3), shared.MetricsSuccess)
	configHandle.EXPECT().DefineGauge("waf_tx_active").Return(shared.MetricID(4), shared.MetricsSuccess)
	m := newMetrics(configHandle, metricsConfig{})

	t.Run("nil interruption sends 500 and records internal block metric", func(*testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)

		p := &wafPlugin{
			handle:            pluginHandle,
			metrics:           m,
			metadataNamespace: defaultMetadataNamespace,
			authority:         "example.com",
		}

		// RecordBlockInternal: authority, phase (empty rule_id).
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1),
			"example.com",
			strconv.Itoa(int(ctypes.PhaseRequestBody)),
			"",
		).Return(shared.MetricsSuccess)
		// Only block_phase metadata is set (no block_rule for internal errors).
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(500), nil, nil, "waf_internal_error")

		p.blockRequest(nil, ctypes.PhaseRequestBody, "waf_internal_error")
	})

	t.Run("interruption with zero status defaults to 403", func(*testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)

		p := &wafPlugin{
			handle:            pluginHandle,
			metrics:           m,
			metadataNamespace: defaultMetadataNamespace,
			authority:         "example.com",
		}

		interruption := &ctypes.Interruption{
			Status: 0,
			RuleID: 12345,
		}

		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1),
			"example.com",
			strconv.Itoa(int(ctypes.PhaseRequestHeaders)),
			"12345",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 12345)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestHeaders))
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_headers_blocked")

		p.blockRequest(interruption, ctypes.PhaseRequestHeaders, "waf_request_headers_blocked")
	})

	t.Run("interruption with explicit status uses that status", func(*testing.T) {
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)

		p := &wafPlugin{
			handle:            pluginHandle,
			metrics:           m,
			metadataNamespace: defaultMetadataNamespace,
			authority:         "blocked.example.com",
		}

		interruption := &ctypes.Interruption{
			Status: 429,
			RuleID: 99999,
		}

		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1),
			"blocked.example.com",
			strconv.Itoa(int(ctypes.PhaseResponseBody)),
			"99999",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 99999)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(429), nil, nil, "waf_response_body_blocked")

		p.blockRequest(interruption, ctypes.PhaseResponseBody, "waf_response_body_blocked")
	})
}

// newGRPCTestHandle returns a mock handle that allows the metrics and metadata of a transaction, so
// that the gRPC tests only check the local reply.
func newGRPCTestHandle(ctrl *gomock.Controller) *mocks.MockHttpFilterHandle {
	h := newPluginHandleWithoutPerRouteConfig(ctrl)
	h.EXPECT().IncrementCounterValue(gomock.Any(), gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().IncrementCounterValue(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().RecordHistogramValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/2"), true).AnyTimes()
	h.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true).AnyTimes()
	h.EXPECT().SetMetadata(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	return h
}

func grpcRequestHeaders(contentType string, extra map[string][]string) shared.HeaderMap {
	headers := map[string][]string{
		":authority":   {"example.com"},
		":method":      {"POST"},
		":path":        {"/pkg.Service/Method"},
		"content-type": {contentType},
	}
	maps.Copy(headers, extra)
	return fake.NewFakeHeaderMap(headers)
}

// Envoy 1.40 and earlier send a module's local reply to a gRPC client with grpc-status 0, so a
// blocked gRPC call reads as a success unless the reply carries its own grpc-status.
func Test_GRPCLocalReplyCarriesGrpcStatus(t *testing.T) {
	// Each case has its own controller, so that a failing case does not abort the others.
	grpcStatus := func(code string) [][2]string { return [][2]string{{"grpc-status", code}} }

	t.Run("request headers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		wafPluginFactory := newWAFFactory(t, ctrl, []string{
			"SecRuleEngine On",
			`SecRule REQUEST_HEADERS:X-Block-Test "@streq block-me" "id:100001,phase:1,deny,status:403"`,
			`SecRule REQUEST_HEADERS:X-Block-Test "@streq slow-down" "id:100002,phase:1,deny,status:429"`,
		}, "FULL")

		tests := []struct {
			contentType string
			block       string
			status      uint32
			want        [][2]string
		}{
			{"application/grpc", "block-me", 403, grpcStatus("7")},
			{"application/grpc+proto", "block-me", 403, grpcStatus("7")},
			{"application/grpc", "slow-down", 429, grpcStatus("14")},
			// Not gRPC for Envoy either: the reply is unchanged.
			{"application/grpc-web", "block-me", 403, nil},
			{"application/grpc-web+proto", "block-me", 403, nil},
			{"application/grpcx", "block-me", 403, nil},
			{"application/json", "block-me", 403, nil},
			{"", "block-me", 403, nil},
		}
		for _, tt := range tests {
			t.Run(tt.contentType+" "+tt.block, func(t *testing.T) {
				pluginHandle := newGRPCTestHandle(gomock.NewController(t))
				pluginHandle.EXPECT().SendLocalResponse(tt.status, tt.want, nil, "waf_request_headers_blocked")

				plugin := wafPluginFactory.Create(pluginHandle)
				status := plugin.OnRequestHeaders(grpcRequestHeaders(tt.contentType,
					map[string][]string{"x-block-test": {tt.block}}), false)
				require.Equal(t, shared.HeadersStatusStop, status)
				plugin.OnStreamComplete()
			})
		}
	})

	t.Run("request body over the limit with Reject", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		wafPluginFactory := newWAFFactory(t, ctrl, []string{
			"SecRuleEngine On",
			"SecRequestBodyAccess On",
			"SecRequestBodyLimit 5",
			"SecRequestBodyLimitAction Reject",
		}, "FULL")

		pluginHandle := newGRPCTestHandle(ctrl)
		// Envoy maps 413 to UNKNOWN.
		pluginHandle.EXPECT().SendLocalResponse(uint32(413), grpcStatus("2"), nil, "waf_request_body_overflow")

		plugin := wafPluginFactory.Create(pluginHandle)
		require.Equal(t, shared.HeadersStatusStop, plugin.OnRequestHeaders(grpcRequestHeaders("application/grpc", nil), false))
		bodyStatus := plugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("hello world")), false)
		require.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus)
		plugin.OnStreamComplete()
	})

	t.Run("response headers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		wafPluginFactory := newWAFFactory(t, ctrl, []string{
			"SecRuleEngine On",
			`SecRule RESPONSE_HEADERS:X-Leak "@streq yes" "id:100003,phase:3,deny,status:403"`,
		}, "FULL")

		pluginHandle := newGRPCTestHandle(ctrl)
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), grpcStatus("7"), nil, "waf_response_headers_blocked")

		plugin := wafPluginFactory.Create(pluginHandle)
		require.Equal(t, shared.HeadersStatusContinue, plugin.OnRequestHeaders(grpcRequestHeaders("application/grpc", nil), true))
		status := plugin.OnResponseHeaders(fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"application/grpc"},
			"x-leak":       {"yes"},
		}), false)
		require.Equal(t, shared.HeadersStatusStop, status)
		plugin.OnStreamComplete()
	})

	t.Run("internal error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		pluginHandle := newGRPCTestHandle(ctrl)
		pluginHandle.EXPECT().SendLocalResponse(uint32(500), grpcStatus("2"), nil, "waf_internal_error")

		configHandle := mocks.NewMockHttpFilterConfigHandle(ctrl)
		configHandle.EXPECT().DefineCounter("waf_tx_total").Return(shared.MetricID(1), shared.MetricsSuccess)
		configHandle.EXPECT().DefineCounter("waf_tx_blocked", "authority", "phase", "rule_id").Return(shared.MetricID(2), shared.MetricsSuccess)
		configHandle.EXPECT().DefineHistogram("waf_tx_duration").Return(shared.MetricID(3), shared.MetricsSuccess)
		configHandle.EXPECT().DefineGauge("waf_tx_active").Return(shared.MetricID(4), shared.MetricsSuccess)
		p := &wafPlugin{
			handle:            pluginHandle,
			metrics:           newMetrics(configHandle, metricsConfig{}),
			metadataNamespace: defaultMetadataNamespace,
			isGRPC:            true,
		}
		p.blockRequest(nil, ctypes.PhaseRequestBody, "waf_internal_error")
	})
}

func Test_HTTPToGRPCStatus(t *testing.T) {
	// The values of Envoy's Grpc::Utility::httpToGrpcStatus, except 200, which
	// envoyproxy/envoy#48565 keeps as OK for a module's local reply.
	for status, want := range map[int]int{
		200: 0, 400: 13, 401: 16, 403: 7, 404: 12, 429: 14, 502: 14, 503: 14, 504: 14,
		406: 2, 413: 2, 424: 2, 500: 2,
	} {
		assert.Equal(t, want, httpToGRPCStatus(status), "HTTP %d", status)
	}
}

func Test_IsGRPCRequest(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string][]string
		want    bool
	}{
		{"grpc", map[string][]string{":path": {"/s/M"}, "content-type": {"application/grpc"}}, true},
		{"grpc with subtype", map[string][]string{":path": {"/s/M"}, "content-type": {"application/grpc+json"}}, true},
		{"grpc-web", map[string][]string{":path": {"/s/M"}, "content-type": {"application/grpc-web"}}, false},
		{"other prefix", map[string][]string{":path": {"/s/M"}, "content-type": {"application/grpcx"}}, false},
		{"no path", map[string][]string{"content-type": {"application/grpc"}}, false},
		{"no content-type", map[string][]string{":path": {"/s/M"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isGRPCRequest(fake.NewFakeHeaderMap(tt.headers)))
		})
	}
}

// A rule matching request body is expected to be blocked when SecRequestBodyAccess is On, but not inspected when it is Off.
func Test_SecRequestBodyAccessOff(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		name            string
		reqBodyAccessOn bool
		expectedStatus  shared.BodyStatus
	}{
		{
			name:            "SecRequestBodyAccess On: body is blocked",
			reqBodyAccessOn: true,
			expectedStatus:  shared.BodyStatusStopNoBuffer,
		},
		{
			name:            "SecRequestBodyAccess Off: body is not inspected",
			reqBodyAccessOn: false,
			expectedStatus:  shared.BodyStatusContinue,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqBodyAccessDir := "SecRequestBodyAccess Off"
			if tc.reqBodyAccessOn {
				reqBodyAccessDir = "SecRequestBodyAccess On"
			}
			wafPluginFactory := newWAFFactory(t, ctrl, []string{
				"SecRuleEngine On",
				reqBodyAccessDir,
				`SecAction "id:100010,phase:1,pass,nolog,ctl:forceRequestBodyVariable=on"`,
				`SecRule REQUEST_BODY "@contains malicious-payload" "id:100002,phase:2,deny,status:403,msg:'Blocked request body'"`,
			}, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

			if tc.reqBodyAccessOn {
				pluginHandle.EXPECT().IncrementCounterValue(
					shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestBody)), "100002",
				).Return(shared.MetricsSuccess)
				pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100002)
				pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
				pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_body_blocked")
			}

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
				":authority":   {"example.com:8080"},
				":method":      {"POST"},
				":path":        {"/submit"},
				"content-type": {"application/json"},
			})
			require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnRequestHeaders(fakeHeaderMap, false))

			bodyStatus := wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte(`{"data":"malicious-payload"}`)), true)
			require.Equal(t, tc.expectedStatus, bodyStatus)

			if tc.expectedStatus == shared.BodyStatusContinue {
				// Ensure the body was not buffered at all when SecRequestBodyAccess is Off.
				// This ensures that it is not the WAF logic skipping the inspection, but we optimize the filter behavior to not buffer the body at all when access is off or MIME type does not match.
				reqBodyReader, err := wafPlugin.txContext.RequestBodyReader()
				require.NoError(t, err)
				bodyBytes, err := io.ReadAll(reqBodyReader)
				require.NoError(t, err)
				require.Empty(t, bodyBytes, "expected request body to not be buffered when SecRequestBodyAccess is Off")
			}

			wafPlugin.OnStreamComplete()
		})
	}
}

// Even when SecRequestBodyAccess is Off, phase 2 rules needs to be evaluated.
// This is needed because some rules can match arguments that are populated in phase 1 (e.g., ARGS from the query string) and do not require request body access.
// This is a common pattern in CRS rules.
func Test_Phase2ArgsRuleWithSecRequestBodyAccessOff(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		name            string
		reqBodyAccessOn bool
	}{
		{
			name:            "SecRequestBodyAccess On: phase 2 ARGS rule is executed",
			reqBodyAccessOn: true,
		},
		{
			name:            "SecRequestBodyAccess Off: phase 2 ARGS rule is still executed",
			reqBodyAccessOn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqBodyAccessDir := "SecRequestBodyAccess Off"
			if tc.reqBodyAccessOn {
				reqBodyAccessDir = "SecRequestBodyAccess On"
			}
			wafPluginFactory := newWAFFactory(t, ctrl, []string{
				"SecRuleEngine On",
				reqBodyAccessDir,
				`SecRule ARGS "@contains malicious-payload" "id:100002,phase:2,deny,status:403,msg:'Blocked ARGS'"`,
			}, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

			// ARGS rule fires regardless of SecRequestBodyAccess: both cases block.
			pluginHandle.EXPECT().IncrementCounterValue(
				shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestBody)), "100002",
			).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100002)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
			pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_body_blocked")

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			fakeHeaderMap := fake.NewFakeHeaderMap(map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/submit?payload=malicious-payload"},
			})
			require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnRequestHeaders(fakeHeaderMap, false))

			bodyStatus := wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer(nil), true)
			require.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus, "expected ARGS rule to fire in phase 2 regardless of SecRequestBodyAccess")

			wafPlugin.OnStreamComplete()
		})
	}
}

func Test_Phase2RulesOnHeaderOnlyRequest(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		name       string
		directives []string
		headers    map[string][]string
		ruleID     int
		// openStream is true when Envoy passes the headers with end_stream=false although
		// the request has no body to wait for (upgrade, CONNECT).
		openStream bool
	}{
		{
			name: "phase 2 cookie rule executes on header-only request",
			directives: []string{
				"SecRuleEngine On",
				`SecRule REQUEST_COOKIES "@contains malicious-cookie" "id:100201,phase:2,deny,status:403,msg:'Blocked cookie'"`,
			},
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/"},
				"cookie":     {"session=malicious-cookie"},
			},
			ruleID: 100201,
		},
		{
			name: "phase 2 request header rule executes on header-only request",
			directives: []string{
				"SecRuleEngine On",
				`SecRule REQUEST_HEADERS:test "@contains malicious-header" "id:100202,phase:2,deny,status:403,msg:'Blocked header'"`,
			},
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/"},
				"test":       {"malicious-header"},
			},
			ruleID: 100202,
		},
		{
			name: "phase 2 rule executes on upgrade (websocket) request",
			directives: []string{
				"SecRuleEngine On",
				`SecRule REQUEST_HEADERS:x-custom "@contains malicious-value" "id:100203,phase:2,deny,status:403,msg:'Blocked upgrade request'"`,
			},
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/ws"},
				"connection": {"keep-alive, Upgrade"},
				"upgrade":    {"websocket"},
				"x-custom":   {"malicious-value"},
			},
			ruleID:     100203,
			openStream: true,
		},
		{
			name: "phase 2 rule executes on CONNECT request",
			directives: []string{
				"SecRuleEngine On",
				`SecRule REQUEST_HEADERS:x-custom "@contains malicious-value" "id:100204,phase:2,deny,status:403,msg:'Blocked CONNECT request'"`,
			},
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"CONNECT"},
				"x-custom":   {"malicious-value"},
			},
			ruleID:     100204,
			openStream: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			wafPluginFactory := newWAFFactory(t, ctrl, tc.directives, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)
			pluginHandle.EXPECT().IncrementCounterValue(
				shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestBody)), strconv.Itoa(tc.ruleID),
			).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, tc.ruleID)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
			pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_body_blocked")

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			headerStatus := wafPlugin.OnRequestHeaders(fake.NewFakeHeaderMap(tc.headers), !tc.openStream)
			require.Equal(t, shared.HeadersStatusStop, headerStatus, "expected phase 2 block on header-only request")

			wafPlugin.OnStreamComplete()
		})
	}
}

// Envoy removes Transfer-Encoding before HTTP filters run, so the filter derives
// it for HTTP/1.x requests that carry a body without Content-Length.
func Test_TransferEncodingDerivedForChunkedRequests(t *testing.T) {
	const (
		ruleSawChunked = 100301
		ruleSawNoTE    = 100302
	)
	directives := []string{
		"SecRuleEngine On",
		`SecRule REQUEST_HEADERS:Transfer-Encoding "@streq chunked" "id:100301,phase:1,deny,status:403"`,
		`SecRule &REQUEST_HEADERS:Transfer-Encoding "@eq 0" "id:100302,phase:1,deny,status:403"`,
	}

	testCases := []struct {
		name        string
		protocol    string
		headers     map[string][]string
		endOfStream bool
		ruleID      int
	}{
		{
			name:     "chunked POST",
			protocol: "HTTP/1.1",
			headers:  map[string][]string{":method": {"POST"}, ":path": {"/"}},
			ruleID:   ruleSawChunked,
		},
		{
			name:     "chunked GET",
			protocol: "HTTP/1.1",
			headers:  map[string][]string{":method": {"GET"}, ":path": {"/"}},
			ruleID:   ruleSawChunked,
		},
		{
			name:     "chunked POST over HTTP/1.0",
			protocol: "HTTP/1.0",
			headers:  map[string][]string{":method": {"POST"}, ":path": {"/"}},
			ruleID:   ruleSawChunked,
		},
		{
			name:     "POST with Content-Length",
			protocol: "HTTP/1.1",
			headers:  map[string][]string{":method": {"POST"}, ":path": {"/"}, "content-length": {"7"}},
			ruleID:   ruleSawNoTE,
		},
		{
			name:        "GET without a body",
			protocol:    "HTTP/1.1",
			headers:     map[string][]string{":method": {"GET"}, ":path": {"/"}},
			endOfStream: true,
			ruleID:      ruleSawNoTE,
		},
		{
			name:     "websocket upgrade",
			protocol: "HTTP/1.1",
			headers: map[string][]string{
				":method": {"GET"}, ":path": {"/ws"}, "connection": {"Upgrade"}, "upgrade": {"websocket"},
			},
			ruleID: ruleSawNoTE,
		},
		{
			name:     "CONNECT",
			protocol: "HTTP/1.1",
			headers:  map[string][]string{":method": {"CONNECT"}},
			ruleID:   ruleSawNoTE,
		},
		{
			name:     "HTTP/2 POST without Content-Length",
			protocol: "HTTP/2",
			headers:  map[string][]string{":method": {"POST"}, ":path": {"/"}},
			ruleID:   ruleSawNoTE,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			wafPluginFactory := newWAFFactory(t, ctrl, directives, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString(tc.protocol), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)
			pluginHandle.EXPECT().IncrementCounterValue(
				shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestHeaders)), strconv.Itoa(tc.ruleID),
			).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, tc.ruleID)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestHeaders))
			pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_headers_blocked")

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			headers := maps.Clone(tc.headers)
			headers[":authority"] = []string{"example.com:8080"}
			headerStatus := wafPlugin.OnRequestHeaders(fake.NewFakeHeaderMap(headers), tc.endOfStream)
			require.Equal(t, shared.HeadersStatusStop, headerStatus)

			wafPlugin.OnStreamComplete()
		})
	}
}

func Test_Phase4RulesOnHeaderOnlyResponse(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testCases := []struct {
		name            string
		directives      []string
		reqHeaders      map[string][]string
		respHeaders     map[string][]string
		respEndOfStream bool
		ruleID          int
	}{
		{
			name: "phase 4 response header rule executes on header-only response",
			directives: []string{
				"SecRuleEngine On",
				`SecRule RESPONSE_HEADERS:content-type "@contains application/json" "id:100401,phase:4,deny,status:403,msg:'Blocked response header'"`,
			},
			respHeaders: map[string][]string{
				":status":      {"200"},
				"content-type": {"application/json"},
			},
			respEndOfStream: true,
			ruleID:          100401,
		},
		{
			name: "phase 4 response status rule executes on header-only response",
			directives: []string{
				"SecRuleEngine On",
				`SecRule RESPONSE_STATUS "@eq 204" "id:100402,phase:4,deny,status:403,msg:'Backend returned 204'"`,
			},
			respHeaders: map[string][]string{
				":status": {"204"},
			},
			respEndOfStream: true,
			ruleID:          100402,
		},
		{
			name: "phase 4 rule executes on upgrade (websocket) response",
			directives: []string{
				"SecRuleEngine On",
				`SecRule RESPONSE_HEADERS:x-custom "@contains blocked" "id:100403,phase:4,deny,status:403,msg:'Blocked upgrade response'"`,
			},
			reqHeaders: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/ws"},
				"connection": {"keep-alive, Upgrade"},
				"upgrade":    {"websocket"},
			},
			respHeaders: map[string][]string{
				":status":    {"101"},
				"connection": {"Upgrade"},
				"upgrade":    {"websocket"},
				"x-custom":   {"blocked-value"},
			},
			respEndOfStream: false,
			ruleID:          100403,
		},
		{
			name: "phase 4 rule executes on SSE response",
			directives: []string{
				"SecRuleEngine On",
				`SecRule RESPONSE_STATUS "@eq 200" "id:100404,phase:4,deny,status:403,msg:'Blocked SSE response'"`,
			},
			respHeaders: map[string][]string{
				":status":      {"200"},
				"content-type": {"text/event-stream"},
			},
			respEndOfStream: false,
			ruleID:          100404,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			wafPluginFactory := newWAFFactory(t, ctrl, tc.directives, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)
			pluginHandle.EXPECT().IncrementCounterValue(
				shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseResponseBody)), strconv.Itoa(tc.ruleID),
			).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, tc.ruleID)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
			pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_response_body_blocked")

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			reqHeaders := tc.reqHeaders
			if reqHeaders == nil {
				reqHeaders = map[string][]string{
					":authority": {"example.com:8080"},
					":method":    {"GET"},
					":path":      {"/"},
				}
			}
			requestHeaders := fake.NewFakeHeaderMap(reqHeaders)
			require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(requestHeaders, true))

			headerStatus := wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(tc.respHeaders), tc.respEndOfStream)
			require.Equal(t, shared.HeadersStatusStop, headerStatus, "expected phase 4 block before releasing response headers")

			wafPlugin.OnStreamComplete()
		})
	}
}

func Test_SecResponseBodyAccessOff(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		name             string
		respBodyAccessOn bool
		mimeType         string
		expectedStatus   shared.BodyStatus
	}{
		{
			name:             "SecResponseBodyAccess On, matching MIME type: body is blocked",
			respBodyAccessOn: true,
			mimeType:         "application/json",
			expectedStatus:   shared.BodyStatusStopNoBuffer,
		},
		{
			name:             "SecResponseBodyAccess On, non-matching MIME type: body is NOT stored NOR inspected",
			respBodyAccessOn: true,
			mimeType:         "text/plain",
			expectedStatus:   shared.BodyStatusContinue,
		},
		{
			name:             "SecResponseBodyAccess Off: body is not inspected",
			respBodyAccessOn: false,
			mimeType:         "application/json",
			expectedStatus:   shared.BodyStatusContinue,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respBodyAccessDir := "SecResponseBodyAccess Off"
			if tc.respBodyAccessOn {
				respBodyAccessDir = "SecResponseBodyAccess On"
			}
			wafPluginFactory := newWAFFactory(t, ctrl, []string{
				"SecRuleEngine On",
				respBodyAccessDir,
				"SecResponseBodyMimeType " + tc.mimeType,
				`SecRule RESPONSE_BODY "@contains leaked-secret" "id:100003,phase:4,deny,status:403,msg:'Blocked response body'"`,
			}, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

			if tc.expectedStatus == shared.BodyStatusStopNoBuffer {
				pluginHandle.EXPECT().IncrementCounterValue(
					shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseResponseBody)), "100003",
				).Return(shared.MetricsSuccess)
				pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100003)
				pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
				pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_response_body_blocked")
			}

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			requestHeaders := fake.NewFakeHeaderMap(map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/"},
			})
			require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(requestHeaders, true))

			require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(map[string][]string{
				":status":      {"200"},
				"content-type": {"application/json"},
			}), false))

			bodyStatus := wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte(`{"secret":"leaked-secret"}`)), true)
			require.Equal(t, tc.expectedStatus, bodyStatus)

			if tc.expectedStatus == shared.BodyStatusContinue {
				// Ensure the body was not buffered at all when SecResponseBodyAccess is Off or MIME type does not match.
				respBodyReader, err := wafPlugin.txContext.ResponseBodyReader()
				require.NoError(t, err)
				bodyBytes, err := io.ReadAll(respBodyReader)
				require.NoError(t, err)
				require.Empty(t, string(bodyBytes), "expected response body to not be buffered when SecResponseBodyAccess is Off or MIME type does not match")
			}
			wafPlugin.OnStreamComplete()
		})
	}
}

// Even when SecResponseBodyAccess is Off, phase 4 rules needs to be evaluated.
func Test_Phase4ResponseHeadersRuleWithSecResponseBodyAccessOff(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	for _, tc := range []struct {
		name             string
		respBodyAccessOn bool
	}{
		{
			name:             "SecResponseBodyAccess On: phase 4 RESPONSE_HEADERS rule is executed",
			respBodyAccessOn: true,
		},
		{
			name:             "SecResponseBodyAccess Off: phase 4 RESPONSE_HEADERS rule is still executed",
			respBodyAccessOn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respBodyAccessDir := "SecResponseBodyAccess Off"
			if tc.respBodyAccessOn {
				respBodyAccessDir = "SecResponseBodyAccess On"
			}
			wafPluginFactory := newWAFFactory(t, ctrl, []string{
				"SecRuleEngine On",
				respBodyAccessDir,
				`SecRule RESPONSE_HEADERS:content-type "@contains application/json" "id:100003,phase:4,deny,status:403,msg:'Blocked response header'"`,
			}, "FULL")

			pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
			pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

			// RESPONSE_HEADERS rule fires regardless of SecResponseBodyAccess: both cases block.
			pluginHandle.EXPECT().IncrementCounterValue(
				shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseResponseBody)), "100003",
			).Return(shared.MetricsSuccess)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100003)
			pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
			pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_response_body_blocked")

			wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			requestHeaders := fake.NewFakeHeaderMap(map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"GET"},
				":path":      {"/"},
			})
			require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(requestHeaders, true))

			require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(map[string][]string{
				":status":      {"200"},
				"content-type": {"application/json"},
			}), false))

			bodyStatus := wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer(nil), true)
			require.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus, "expected RESPONSE_HEADERS rule to fire in phase 4 regardless of SecResponseBodyAccess")

			wafPlugin.OnStreamComplete()
		})
	}
}

func Test_CreatePerRoute(t *testing.T) {
	t.Run("valid config", func(t *testing.T) {
		config := map[string]interface{}{
			"directives": []string{"SecRuleEngine On"},
			"mode":       "REQUEST_ONLY",
		}
		configBytes, err := json.Marshal(config)
		require.NoError(t, err)

		result, err := (&wafPluginConfigFactory{}).CreatePerRoute(configBytes)
		require.NoError(t, err)
		require.NotNil(t, result)

		perRoute, ok := result.(*perRouteWafPluginConfig)
		require.True(t, ok, "expected *perRouteWafPluginConfig")
		require.NotNil(t, perRoute.config)
		assert.Equal(t, modeRequestOnly, perRoute.mode)
	})

	t.Run("invalid config returns error", func(t *testing.T) {
		result, err := (&wafPluginConfigFactory{}).CreatePerRoute([]byte(`{invalid`))
		require.Error(t, err)
		require.Nil(t, result)
	})
}

func Test_PerRouteConfigOverride(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Factory with WAF disabled (SecRuleEngine Off).
	baseFactory := newWAFFactory(t, ctrl, []string{"SecRuleEngine Off"}, "FULL")

	t.Run("per-route config overrides factory config", func(t *testing.T) {
		// Create a per-route config that enables WAF with blocking rules.
		perRouteConfig := map[string]interface{}{
			"directives": []string{
				"Include @coraza.conf",
				"Include @ftw.conf",
				"Include @crs-setup.conf",
				"Include @owasp_crs/*.conf",
			},
			"mode":                  "REQUEST_ONLY",
			"request_uri_path_only": true,
		}
		perRouteBytes, err := json.Marshal(perRouteConfig)
		require.NoError(t, err)

		perRoute, err := (&wafPluginConfigFactory{}).CreatePerRoute(perRouteBytes)
		require.NoError(t, err)

		pluginHandle := newPluginHandleWithPerRouteConfig(ctrl, perRoute)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
			pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		plugin := baseFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok)

		// The per-route config should enable WAF processing with REQUEST_ONLY mode.
		assert.Equal(t, modeRequestOnly, wafPlugin.mode)
		assert.True(t, wafPlugin.requestURIPathOnly)

		// Verify request headers are processed (WAF is enabled via per-route).
		fakeHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com"},
			":method":      {"GET"},
			":path":        {"/"},
			":scheme":      {"http"},
			"x-request-id": {"req-12345"},
		})
		status := wafPlugin.OnRequestHeaders(fakeHeaders, true)
		assert.Equal(t, shared.HeadersStatusContinue, status,
			"expected request to pass with benign request")

		// Response should be skipped in REQUEST_ONLY mode.
		respHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":status":      {"200"},
			"content-type": {"text/plain"},
		})
		respStatus := wafPlugin.OnResponseHeaders(respHeaders, true)
		assert.Equal(t, shared.HeadersStatusContinue, respStatus,
			"expected response to pass in REQUEST_ONLY mode")

		wafPlugin.OnStreamComplete()
	})

	t.Run("nil per-route config uses factory config", func(t *testing.T) {
		// No per-route config (GetMostSpecificConfig returns nil).
		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)

		plugin := baseFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok)

		// Factory has SecRuleEngine Off, so everything should continue.
		fakeHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-12345"},
		})
		status := wafPlugin.OnRequestHeaders(fakeHeaders, true)
		assert.Equal(t, shared.HeadersStatusContinue, status,
			"expected continue with WAF disabled (factory config)")

		wafPlugin.OnStreamComplete()
	})

	t.Run("non-matching per-route config type uses factory config", func(t *testing.T) {
		// GetMostSpecificConfig returns a non-*perRouteWafPluginConfig value.
		pluginHandle := newPluginHandleWithPerRouteConfig(ctrl, "not-a-per-route-config")
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
			pkg.UnsafeBufferFromString("HTTP/1.1"), true)

		plugin := baseFactory.Create(pluginHandle)
		wafPlugin, ok := plugin.(*wafPlugin)
		require.True(t, ok)

		// Should fall back to factory config (WAF disabled).
		fakeHeaders := fake.NewFakeHeaderMap(map[string][]string{
			":authority":   {"example.com"},
			":method":      {"GET"},
			":path":        {"/"},
			"x-request-id": {"req-12345"},
		})
		status := wafPlugin.OnRequestHeaders(fakeHeaders, true)
		assert.Equal(t, shared.HeadersStatusContinue, status,
			"expected continue with WAF disabled (factory fallback)")

		wafPlugin.OnStreamComplete()
	})
}

// When SecRequestBodyLimitAction ProcessPartial is set, the body has to be inspected up
// to the configured limit and then streamed without keeping buffering the entire body.
func Test_ProcessPartialBodyLimit(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	// Same directives are shared between request body subtests.
	// Same rule 100020 is expected to:
	// - match and block in the first subtest where "hello" is within the 5-byte inspection window.
	// - not match in the second subtest where "hello" is outside the inspection window, and the body is streamed after the limit is hit.
	reqPartialDirs := []string{
		"SecRuleEngine On",
		"SecRequestBodyAccess On",
		"SecRequestBodyLimit 5",
		"SecRequestBodyLimitAction ProcessPartial",
		`SecRule REQUEST_BODY "@contains hello" "id:100020,phase:2,deny,status:403,msg:'Matched in inspection window'"`,
	}
	reqHeaders := map[string][]string{
		":authority":   {"example.com:8080"},
		":method":      {"POST"},
		":path":        {"/submit"},
		"content-type": {"application/x-www-form-urlencoded"},
	}

	t.Run("request body: rule matching within inspection window blocks", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, reqPartialDirs, "FULL")

		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestBody)), "100020",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100020)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, gomock.Any(), "waf_request_body_blocked")

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnRequestHeaders(fake.NewFakeHeaderMap(reqHeaders), false))

		// "hello" is in bytes 1-5, within the inspection window: 100020 matches and blocks the request.
		bodyStatus := wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("hello world")), false)
		assert.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus, "expected rule matching within the 5-byte inspection window to block")
		wafPlugin.OnStreamComplete()
	})

	t.Run("request body: ProcessPartial streams after limit, rule outside window does not fire", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, reqPartialDirs, "FULL")

		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnRequestHeaders(fake.NewFakeHeaderMap(reqHeaders), false))

		// "hello" is outside the inspection window: 100020 does not match
		pluginHandle.EXPECT().ReceivedBufferedRequestBody().Return(true)
		bodyStatus := wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("this is a longer body. matching hello world outside of checked body limits")), false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected BodyStatusContinue: rule outside window does not fire, body is not kept buffering nor scanned")
		assert.True(t, wafPlugin.requestBodyProcessed, "expected requestBodyProcessed to be true after limit hit")

		// Subsequent chunks stream through because the body is already marked as processed.
		bodyStatus = wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("more data")), false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected BodyStatusContinue for subsequent body after ProcessPartial")

		// Trailers also short-circuit.
		trailerStatus := wafPlugin.OnRequestTrailers(fake.NewFakeHeaderMap(map[string][]string{"grpc-status": {"0"}}))
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus, "expected TrailersStatusContinue after ProcessPartial")

		wafPlugin.OnStreamComplete()
	})

	t.Run("request body: ProcessPartial enlarges buffer when latest chunk is not buffered", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, reqPartialDirs, "FULL")

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().GetMostSpecificConfig().Return(nil).AnyTimes()
		expectTxActiveGauge(pluginHandle)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().ReceivedBufferedRequestBody().Return(false)
		pluginHandle.EXPECT().GetBufferLimit().Return(uint64(8))
		pluginHandle.EXPECT().BufferedRequestBody().Return(fake.NewFakeBodyBuffer([]byte("worl")))
		pluginHandle.EXPECT().ReceivedRequestBody().Return(fake.NewFakeBodyBuffer([]byte("dhello")))
		pluginHandle.EXPECT().Log(
			shared.LogLevelDebug,
			"Enlarging buffer limit from %d to %d to accommodate request body",
			uint64(8),
			uint64(42),
		)
		pluginHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		pluginHandle.EXPECT().SetBufferLimit(uint64(42))

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnRequestHeaders(fake.NewFakeHeaderMap(reqHeaders), false))

		wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("worl")), false)
		bodyStatus := wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("dhello")), false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected ProcessPartial path to enlarge the request buffer and continue streaming")
		assert.True(t, wafPlugin.requestBodyProcessed, "expected requestBodyProcessed to be true after limit hit")

		wafPlugin.OnStreamComplete()
	})

	t.Run("request body: Reject triggers 413", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, []string{
			"SecRuleEngine On",
			"SecRequestBodyAccess On",
			"SecRequestBodyLimit 5",
			"SecRequestBodyLimitAction Reject",
		}, "FULL")

		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestBody)), gomock.Any(),
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, gomock.Any())
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(413), nil, gomock.Any(), "waf_request_body_overflow")

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnRequestHeaders(fake.NewFakeHeaderMap(reqHeaders), false))

		bodyStatus := wafPlugin.OnRequestBody(fake.NewFakeBodyBuffer([]byte("hello world")), false)
		assert.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus, "expected BodyStatusStopNoBuffer when SecRequestBodyLimitAction is Reject")

		wafPlugin.OnStreamComplete()
	})

	respPartialDirs := []string{
		"SecRuleEngine On",
		"SecResponseBodyAccess On",
		"SecResponseBodyMimeType text/plain",
		"SecResponseBodyLimit 5",
		"SecResponseBodyLimitAction ProcessPartial",
		`SecRule RESPONSE_BODY "@contains hello" "id:100030,phase:4,deny,status:403,msg:'Matched in inspection window'"`,
	}
	respRequestHeaders := fake.NewFakeHeaderMap(map[string][]string{
		":authority": {"example.com:8080"},
		":method":    {"GET"},
		":path":      {"/"},
	})
	respHeaders := map[string][]string{
		":status":      {"200"},
		"content-type": {"text/plain"},
	}

	t.Run("response body: rule matching within inspection window blocks", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, respPartialDirs, "FULL")

		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseResponseBody)), "100030",
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 100030)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(403), gomock.Any(), gomock.Any(), "waf_response_body_blocked")

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(respRequestHeaders, true))
		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(respHeaders), false))

		// "hello" is in bytes 1-5, within the inspection window: 100030 matches and blocks.
		bodyStatus := wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte("hello world")), false)
		assert.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus, "expected rule matching within the 5-byte inspection window to block")

		wafPlugin.OnStreamComplete()
	})

	t.Run("response body: ProcessPartial streams after limit, rule outside window does not fire", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, respPartialDirs, "FULL")

		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(respRequestHeaders, true))
		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(respHeaders), false))

		// "hello" is outside the inspection window: 100030 does not match.
		pluginHandle.EXPECT().ReceivedBufferedResponseBody().Return(true)
		bodyStatus := wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte("worldhello")), false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected BodyStatusContinue: rule outside window does not fire, body is not kept buffering")
		assert.True(t, wafPlugin.responseBodyProcessed, "expected responseBodyProcessed to be true after limit hit")

		// Subsequent chunks stream through because the body is already marked as processed.
		bodyStatus = wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte("more data")), false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected BodyStatusContinue for subsequent response body after ProcessPartial")

		// Trailers also short-circuit.
		trailerStatus := wafPlugin.OnResponseTrailers(fake.NewFakeHeaderMap(map[string][]string{"grpc-status": {"0"}}))
		assert.Equal(t, shared.TrailersStatusContinue, trailerStatus, "expected TrailersStatusContinue after ProcessPartial")

		wafPlugin.OnStreamComplete()
	})

	t.Run("response body: ProcessPartial enlarges buffer when latest chunk is not buffered", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, respPartialDirs, "FULL")

		pluginHandle := mocks.NewMockHttpFilterHandle(ctrl)
		pluginHandle.EXPECT().GetMostSpecificConfig().Return(nil).AnyTimes()
		expectTxActiveGauge(pluginHandle)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().ReceivedBufferedResponseBody().Return(false)
		pluginHandle.EXPECT().GetBufferLimit().Return(uint64(8))
		pluginHandle.EXPECT().BufferedResponseBody().Return(fake.NewFakeBodyBuffer([]byte("worl")))
		pluginHandle.EXPECT().ReceivedResponseBody().Return(fake.NewFakeBodyBuffer([]byte("dhello")))
		pluginHandle.EXPECT().Log(
			shared.LogLevelDebug,
			"Enlarging buffer limit from %d to %d to accommodate response body",
			uint64(8),
			uint64(42),
		)
		pluginHandle.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		pluginHandle.EXPECT().SetBufferLimit(uint64(42))

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(respRequestHeaders, true))
		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(respHeaders), false))

		wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte("worl")), false)
		bodyStatus := wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte("dhello")), false)
		assert.Equal(t, shared.BodyStatusContinue, bodyStatus, "expected ProcessPartial path to enlarge the buffer and continue streaming")
		assert.True(t, wafPlugin.responseBodyProcessed, "expected responseBodyProcessed to be true after limit hit")

		wafPlugin.OnStreamComplete()
	})

	t.Run("response body: Reject triggers 500", func(t *testing.T) {
		wafPluginFactory := newWAFFactory(t, ctrl, []string{
			"SecRuleEngine On",
			"SecResponseBodyAccess On",
			"SecResponseBodyMimeType text/plain",
			"SecResponseBodyLimit 5",
			"SecResponseBodyLimitAction Reject",
		}, "FULL")

		pluginHandle := newPluginHandleWithoutPerRouteConfig(ctrl)
		pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("127.0.0.1:8080"), true)
		pluginHandle.EXPECT().IncrementCounterValue(
			shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseResponseBody)), gomock.Any(),
		).Return(shared.MetricsSuccess)
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, gomock.Any())
		pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseResponseBody))
		pluginHandle.EXPECT().SendLocalResponse(uint32(500), gomock.Any(), gomock.Any(), "waf_response_body_overflow")

		wafPlugin, ok := wafPluginFactory.Create(pluginHandle).(*wafPlugin)
		require.True(t, ok)

		require.Equal(t, shared.HeadersStatusContinue, wafPlugin.OnRequestHeaders(respRequestHeaders, true))
		require.Equal(t, shared.HeadersStatusStop, wafPlugin.OnResponseHeaders(fake.NewFakeHeaderMap(respHeaders), false))

		bodyStatus := wafPlugin.OnResponseBody(fake.NewFakeBodyBuffer([]byte("hello world")), false)
		assert.Equal(t, shared.BodyStatusStopNoBuffer, bodyStatus, "expected BodyStatusStopNoBuffer when SecResponseBodyLimitAction is Reject")

		wafPlugin.OnStreamComplete()
	})
}

func Test_PerRouteConfigBlocksRequest(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Factory with WAF disabled.
	baseFactory := newWAFFactory(t, ctrl, []string{"SecRuleEngine Off"}, "FULL")

	// Per-route config with a custom rule that blocks X-Block-Test header.
	perRouteConfig := map[string]interface{}{
		"directives": []string{
			"SecRuleEngine On",
			`SecRule REQUEST_HEADERS:X-Block-Test "@streq block-me" "id:200001,phase:1,deny,status:403,msg:'Blocked by per-route rule'"`,
		},
		"mode": "FULL",
	}
	perRouteBytes, err := json.Marshal(perRouteConfig)
	require.NoError(t, err)

	perRoute, err := (&wafPluginConfigFactory{}).CreatePerRoute(perRouteBytes)
	require.NoError(t, err)

	pluginHandle := newPluginHandleWithPerRouteConfig(ctrl, perRoute)
	pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
		pkg.UnsafeBufferFromString("HTTP/1.1"), true)
	pluginHandle.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
		pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)
	pluginHandle.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
	pluginHandle.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)

	pluginHandle.EXPECT().IncrementCounterValue(
		shared.MetricID(2), uint64(1),
		"example.com",
		strconv.Itoa(int(ctypes.PhaseRequestHeaders)),
		"200001",
	).Return(shared.MetricsSuccess)
	pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockRule, 200001)
	pluginHandle.EXPECT().SetMetadata("io.builtonenvoy.waf", metadataKeyBlockPhase, int(ctypes.PhaseRequestHeaders))
	pluginHandle.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_headers_blocked")

	plugin := baseFactory.Create(pluginHandle)
	wafPlugin, ok := plugin.(*wafPlugin)
	require.True(t, ok)

	fakeHeaders := fake.NewFakeHeaderMap(map[string][]string{
		":authority":   {"example.com"},
		":method":      {"GET"},
		":path":        {"/"},
		":scheme":      {"http"},
		"x-request-id": {"req-block"},
		"x-block-test": {"block-me"},
	})

	status := wafPlugin.OnRequestHeaders(fakeHeaders, true)
	assert.Equal(t, shared.HeadersStatusStop, status,
		"expected per-route WAF to block request")

	wafPlugin.OnStreamComplete()
}

// Test_TxDoneBeforeStreamComplete drives, in FULL mode, every callback path that
// can terminate the WAF analysis and asserts the transaction is marked done and
// its metrics are emitted at the callback boundary, before OnStreamComplete that
// for long-lived streams might be far later. The transaction itself stays
// live until OnStreamComplete, which runs audit logging (phase 5) outside the
// data path, so responses are never delayed by the audit log writers, and then
// closes it. Upgraded and SSE streams are the exception: see
// Test_TxReleasedEarlyOnLongLivedStreams.
func Test_TxDoneBeforeStreamComplete(t *testing.T) {
	directives := []string{
		"SecRuleEngine On",
		"SecRequestBodyAccess On",
		"SecResponseBodyAccess On",
		"SecResponseBodyMimeType text/plain application/json",
		`SecRule REQUEST_HEADERS:X-Block-Test "@streq block-me" "id:100001,phase:1,deny,status:403,msg:'blocked req headers'"`,
		`SecAction "id:100010,phase:1,pass,nolog,ctl:forceRequestBodyVariable=on"`,
		`SecRule REQUEST_BODY "@contains malicious-payload" "id:100002,phase:2,deny,status:403,msg:'blocked req body'"`,
		`SecRule RESPONSE_HEADERS:X-Block-Test "@streq block-me" "id:100003,phase:3,deny,status:403,msg:'blocked resp headers'"`,
		`SecRule RESPONSE_BODY "@contains leaked-secret" "id:100004,phase:4,deny,status:403,msg:'blocked resp body'"`,
	}

	newReq := func(extra map[string][]string) shared.HeaderMap {
		m := map[string][]string{":authority": {"example.com:8080"}, ":method": {"GET"}, ":path": {"/"}, "x-request-id": {"req-fin"}}
		maps.Copy(m, extra)
		return fake.NewFakeHeaderMap(m)
	}
	newResp := func(extra map[string][]string) shared.HeaderMap {
		m := map[string][]string{":status": {"200"}, "content-type": {"application/json"}}
		maps.Copy(m, extra)
		return fake.NewFakeHeaderMap(m)
	}

	// expectTxFinalized sets the metrics + attribute lookups that every processed
	// FULL-mode tx performs exactly once. Times(1) (gomock default) means a second
	// emission (e.g. from the OnStreamComplete fallback) would fail the test.
	expectTxFinalized := func(h *mocks.MockHttpFilterHandle) {
		h.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		h.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
		h.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
		h.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)
	}
	blockAt := func(phase ctypes.RulePhase, ruleID int, reason string) func(*mocks.MockHttpFilterHandle) {
		return func(h *mocks.MockHttpFilterHandle) {
			h.EXPECT().IncrementCounterValue(shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(phase)), strconv.Itoa(ruleID)).Return(shared.MetricsSuccess)
			h.EXPECT().SetMetadata(defaultMetadataNamespace, metadataKeyBlockRule, ruleID)
			h.EXPECT().SetMetadata(defaultMetadataNamespace, metadataKeyBlockPhase, int(phase))
			h.EXPECT().SendLocalResponse(uint32(403), nil, nil, reason)
		}
	}

	for _, tc := range []struct {
		name  string
		setup func(*mocks.MockHttpFilterHandle)
		drive func(t *testing.T, p *wafPlugin)
	}{
		{
			name:  "block on request headers (phase 1)",
			setup: blockAt(ctypes.PhaseRequestHeaders, 100001, "waf_request_headers_blocked"),
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusStop, p.OnRequestHeaders(newReq(map[string][]string{"x-block-test": {"block-me"}}), true))
			},
		},
		{
			name:  "block on request body (phase 2)",
			setup: blockAt(ctypes.PhaseRequestBody, 100002, "waf_request_body_blocked"),
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusStop, p.OnRequestHeaders(newReq(map[string][]string{":method": {"POST"}, ":path": {"/submit"}}), false))
				require.False(t, p.txDone, "request body pending: analysis must not be done yet in FULL mode")
				require.Equal(t, shared.BodyStatusStopNoBuffer, p.OnRequestBody(fake.NewFakeBodyBuffer([]byte(`{"d":"malicious-payload"}`)), true))
			},
		},
		{
			name:  "block on response headers (phase 3)",
			setup: blockAt(ctypes.PhaseResponseHeaders, 100003, "waf_response_headers_blocked"),
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(newReq(nil), true))
				require.False(t, p.txDone, "clean request: analysis must not be done before the response phases in FULL mode")
				require.Equal(t, shared.HeadersStatusStop, p.OnResponseHeaders(newResp(map[string][]string{"x-block-test": {"block-me"}}), false))
			},
		},
		{
			name:  "block on response body (phase 4)",
			setup: blockAt(ctypes.PhaseResponseBody, 100004, "waf_response_body_blocked"),
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(newReq(nil), true))
				require.Equal(t, shared.HeadersStatusStop, p.OnResponseHeaders(newResp(nil), false))
				require.False(t, p.txDone, "response body pending: analysis must not be done yet")
				require.Equal(t, shared.BodyStatusStopNoBuffer, p.OnResponseBody(fake.NewFakeBodyBuffer([]byte(`{"x":"leaked-secret"}`)), true))
			},
		},
		{
			name: "clean pass, analysis done at response body end-of-stream",
			// The buffered response-body path runs enlargeResponseBufferLimitIfNeeded;
			// short-circuit it — buffer sizing is incidental to finalization here.
			setup: func(h *mocks.MockHttpFilterHandle) {
				h.EXPECT().ReceivedBufferedResponseBody().Return(true)
			},
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(newReq(nil), true))
				require.Equal(t, shared.HeadersStatusStop, p.OnResponseHeaders(newResp(nil), false))
				require.False(t, p.txDone, "response body pending: analysis must not be done yet")
				require.Equal(t, shared.BodyStatusContinue, p.OnResponseBody(fake.NewFakeBodyBuffer([]byte(`{"ok":true}`)), true))
			},
		},
		{
			name: "clean pass, analysis done at response headers end-of-stream",
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(newReq(nil), true))
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(newResp(nil), true))
				require.True(t, p.txDone, "analysis must be done once phase 4 ran at response headers end-of-stream")
				// Data arriving after the analysis is done (e.g. SSE chunks) must stream
				// through without re-processing or re-emitting metrics (Times(1) guard).
				require.Equal(t, shared.BodyStatusContinue, p.OnResponseBody(fake.NewFakeBodyBuffer([]byte("data: tick\n\n")), false))
			},
		},
		{
			name: "clean pass, analysis done at response trailers",
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(newReq(nil), true))
				require.Equal(t, shared.HeadersStatusStop, p.OnResponseHeaders(newResp(nil), false))
				require.Equal(t, shared.BodyStatusStopAndBuffer, p.OnResponseBody(fake.NewFakeBodyBuffer([]byte(`{"ok":true}`)), false))
				require.False(t, p.txDone, "buffering response body: analysis must not be done yet")
				require.Equal(t, shared.TrailersStatusContinue, p.OnResponseTrailers(fake.NewFakeHeaderMap(map[string][]string{"grpc-status": {"0"}})))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			h := mocks.NewMockHttpFilterHandle(ctrl)
			h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			h.EXPECT().GetMostSpecificConfig().Return(nil).AnyTimes()
			active := 0
			h.EXPECT().IncrementGaugeValue(shared.MetricID(4), uint64(1)).Do(func(shared.MetricID, uint64, ...string) { active++ }).Return(shared.MetricsSuccess).AnyTimes()
			h.EXPECT().DecrementGaugeValue(shared.MetricID(4), uint64(1)).Do(func(shared.MetricID, uint64, ...string) { active-- }).Return(shared.MetricsSuccess).AnyTimes()
			expectTxFinalized(h)
			if tc.setup != nil {
				tc.setup(h)
			}

			p, ok := newWAFFactory(t, ctrl, directives, "FULL").Create(h).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			tc.drive(t, p)

			// Core invariant: the analysis is done and the metrics are already
			// emitted at the callback boundary (Times(1) guards a re-emission),
			// while the transaction stays live so audit logging can run at stream
			// completion, outside the data path.
			require.True(t, p.txDone, "tx must be done, with its metrics emitted, at the callback boundary")
			require.NotNil(t, p.txContext, "transaction must stay live until OnStreamComplete for audit logging")
			require.Equal(t, 1, active, "waf_tx_active must count the live transaction")

			// OnStreamComplete runs audit logging and closes the transaction,
			// without re-emitting the metrics (Times(1) guard).
			p.OnStreamComplete()
			require.Nil(t, p.txContext)
			require.Zero(t, active, "waf_tx_active must drop once the transaction is released")
		})
	}
}

// Test_TxReleasedEarlyOnLongLivedStreams complements Test_TxDoneBeforeStreamComplete:
// upgraded (e.g. WebSocket) and SSE streams can stay open for hours with nothing
// left to inspect, so their transaction is released, running audit logging
// (phase 5), as soon as the analysis is done instead of at OnStreamComplete.
// After the release, every callback must pass through without logging: frames
// keep flowing for the whole stream lifetime.
func Test_TxReleasedEarlyOnLongLivedStreams(t *testing.T) {
	upgradeReq := func(extra map[string][]string) shared.HeaderMap {
		m := map[string][]string{
			":authority": {"example.com:8080"}, ":method": {"GET"}, ":path": {"/ws"},
			"connection": {"Upgrade"}, "upgrade": {"websocket"},
		}
		maps.Copy(m, extra)
		return fake.NewFakeHeaderMap(m)
	}
	switchingProtocols := func() shared.HeaderMap {
		return fake.NewFakeHeaderMap(map[string][]string{":status": {"101"}, "connection": {"Upgrade"}, "upgrade": {"websocket"}})
	}
	sseReq := func(extra map[string][]string) shared.HeaderMap {
		m := map[string][]string{":authority": {"example.com:8080"}, ":method": {"GET"}, ":path": {"/events"}}
		maps.Copy(m, extra)
		return fake.NewFakeHeaderMap(m)
	}
	eventStream := func() shared.HeaderMap {
		return fake.NewFakeHeaderMap(map[string][]string{":status": {"200"}, "content-type": {"text/event-stream"}})
	}
	// Times(1) (gomock default): a second emission would fail the test.
	expectTxMetrics := func(h *mocks.MockHttpFilterHandle) {
		h.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
		h.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
	}

	for _, tc := range []struct {
		name  string
		setup func(*mocks.MockHttpFilterHandle)
		// drive runs the callbacks up to the point where the analysis is done.
		drive func(t *testing.T, p *wafPlugin)
		// then runs the callbacks that follow it, if any, before data starts flowing.
		then     func(t *testing.T, p *wafPlugin)
		released bool
		// mode is the WAF mode, FULL when empty.
		mode string
	}{
		{
			name:  "upgrade: released after the response headers",
			setup: expectTxMetrics, released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(upgradeReq(nil), false))
				require.NotNil(t, p.txContext, "the analysis is not done until the response headers in FULL mode")
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(switchingProtocols(), false))
			},
		},
		{
			name:  "CONNECT: released after the response headers",
			setup: expectTxMetrics, released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				req := fake.NewFakeHeaderMap(map[string][]string{":authority": {"example.com:443"}, ":method": {"CONNECT"}})
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(req, false))
				require.NotNil(t, p.txContext, "the analysis is not done until the response headers in FULL mode")
				resp := fake.NewFakeHeaderMap(map[string][]string{":status": {"200"}})
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(resp, false))
			},
		},
		{
			name:  "SSE: released after the response headers",
			setup: expectTxMetrics, released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(sseReq(nil), true))
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(eventStream(), false))
			},
		},
		{
			// No transaction metrics are emitted with the rule engine off.
			name:     "upgrade with the rule engine off: released after the request headers",
			released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(upgradeReq(map[string][]string{"x-engine-off": {"yes"}}), false))
			},
			then: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(switchingProtocols(), false))
			},
		},
		{
			// A blocked stream ends right away: it is released by OnStreamComplete as any other stream.
			name: "blocked upgrade: not released early",
			setup: func(h *mocks.MockHttpFilterHandle) {
				expectTxMetrics(h)
				h.EXPECT().IncrementCounterValue(shared.MetricID(2), uint64(1), "example.com", strconv.Itoa(int(ctypes.PhaseRequestHeaders)), "100001").Return(shared.MetricsSuccess)
				h.EXPECT().SetMetadata(defaultMetadataNamespace, metadataKeyBlockRule, 100001)
				h.EXPECT().SetMetadata(defaultMetadataNamespace, metadataKeyBlockPhase, int(ctypes.PhaseRequestHeaders))
				h.EXPECT().SendLocalResponse(uint32(403), nil, nil, "waf_request_headers_blocked")
			},
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusStop, p.OnRequestHeaders(upgradeReq(map[string][]string{"x-block-test": {"block-me"}}), false))
			},
		},
		{
			// In REQUEST_ONLY mode the analysis is done after the request, and a response is
			// only known to be SSE from its headers.
			name:  "SSE in REQUEST_ONLY mode: released after the response headers",
			mode:  "REQUEST_ONLY",
			setup: expectTxMetrics, released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(sseReq(nil), true))
				require.NotNil(t, p.txContext, "the stream is not known to be long-lived before the response headers")
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(eventStream(), false))
			},
		},
		{
			// The response headers can arrive before the request body ends. The analysis is then
			// not done yet, and the stream is released once the request body has been processed.
			// This relies on isSSE being set before OnResponseHeaders returns in REQUEST_ONLY mode.
			name:  "SSE in REQUEST_ONLY mode, response headers before the request body ends: released after the body",
			mode:  "REQUEST_ONLY",
			setup: expectTxMetrics, released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusStop, p.OnRequestHeaders(sseReq(nil), false))
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(eventStream(), false))
				require.NotNil(t, p.txContext, "the analysis is not done until the request body has been processed")
				require.False(t, p.txDone)
				require.Equal(t, shared.BodyStatusContinue, p.OnRequestBody(fake.NewFakeBodyBuffer([]byte("data")), true))
			},
		},
		{
			// No transaction metrics are emitted with the rule engine off.
			name:     "SSE with the rule engine off: released after the response headers",
			released: true,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(sseReq(map[string][]string{"x-engine-off": {"yes"}}), true))
				require.NotNil(t, p.txContext, "the stream is not known to be long-lived before the response headers")
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(eventStream(), false))
			},
		},
		{
			// A response that is not SSE keeps its transaction until OnStreamComplete.
			name:  "plain response in REQUEST_ONLY mode: not released early",
			mode:  "REQUEST_ONLY",
			setup: expectTxMetrics,
			drive: func(t *testing.T, p *wafPlugin) {
				require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(sseReq(nil), true))
				plain := fake.NewFakeHeaderMap(map[string][]string{":status": {"200"}, "content-type": {"application/json"}})
				require.Equal(t, shared.HeadersStatusContinue, p.OnResponseHeaders(plain, false))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			auditLog := filepath.Join(t.TempDir(), "audit.log")
			auditEntries := func() int {
				content, err := os.ReadFile(filepath.Clean(auditLog))
				require.NoError(t, err)
				return bytes.Count(content, []byte("\n"))
			}
			directives := []string{
				"SecRuleEngine On",
				"SecAuditEngine On", "SecAuditLogType Serial", "SecAuditLogFormat JSON", "SecAuditLog " + auditLog,
				`SecRule REQUEST_HEADERS:X-Block-Test "@streq block-me" "id:100001,phase:1,deny,status:403"`,
				`SecRule REQUEST_HEADERS:X-Engine-Off "@streq yes" "id:100002,phase:1,pass,nolog,ctl:ruleEngine=Off"`,
			}

			// Strict handle counting the Log calls.
			logs := 0
			h := mocks.NewMockHttpFilterHandle(ctrl)
			h.EXPECT().GetMostSpecificConfig().Return(nil).AnyTimes()
			active := 0
			h.EXPECT().IncrementGaugeValue(shared.MetricID(4), uint64(1)).Do(func(shared.MetricID, uint64, ...string) { active++ }).Return(shared.MetricsSuccess).AnyTimes()
			h.EXPECT().DecrementGaugeValue(shared.MetricID(4), uint64(1)).Do(func(shared.MetricID, uint64, ...string) { active-- }).Return(shared.MetricsSuccess).AnyTimes()
			h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(...any) { logs++ }).AnyTimes()
			h.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			h.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)
			if tc.setup != nil {
				tc.setup(h)
			}

			p, ok := newWAFFactory(t, ctrl, directives, cmp.Or(tc.mode, "FULL")).Create(h).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			tc.drive(t, p)

			if !tc.released {
				require.NotNil(t, p.txContext, "transaction must stay live until OnStreamComplete")
				require.Equal(t, 1, active, "waf_tx_active must count the live transaction")
				require.Zero(t, auditEntries())
				p.OnStreamComplete()
				require.Nil(t, p.txContext)
				require.Zero(t, active, "waf_tx_active must drop once the transaction is released")
				require.Equal(t, 1, auditEntries())
				return
			}

			require.Nil(t, p.txContext, "transaction must be released once the analysis is done")
			require.Zero(t, active, "waf_tx_active must drop as soon as the transaction is released")
			require.Equal(t, 1, auditEntries(), "audit logging must run when the transaction is released")

			// The rest of the stream passes through without logging, without
			// re-emitting the metrics (Times(1) guard) and without logging the
			// transaction again.
			logs = 0
			if tc.then != nil {
				tc.then(t, p)
			}
			data := fake.NewFakeBodyBuffer([]byte("data"))
			require.Equal(t, shared.BodyStatusContinue, p.OnRequestBody(data, false))
			require.Equal(t, shared.BodyStatusContinue, p.OnResponseBody(data, false))
			require.Equal(t, shared.TrailersStatusContinue, p.OnRequestTrailers(fake.NewFakeHeaderMap(nil)))
			require.Equal(t, shared.TrailersStatusContinue, p.OnResponseTrailers(fake.NewFakeHeaderMap(nil)))
			p.OnStreamComplete()
			require.Zero(t, logs, "a released stream must not log on every callback")
			require.Equal(t, 1, auditEntries(), "the transaction must not be logged again at stream end")
			require.Zero(t, active, "waf_tx_active must not be decremented again at stream end")
		})
	}
}

// Test_ReleaseTransactionWithoutTransaction verifies that releasing is a no-op,
// rather than a nil dereference, when there is no transaction.
func Test_ReleaseTransactionWithoutTransaction(t *testing.T) {
	p := &wafPlugin{}
	require.NotPanics(t, p.releaseTransaction)
}

// Test_RequestURI checks that REQUEST_URI is the absolute URL by default, and
// the path and query with request_uri_path_only, so that path-based rules
// such as "@beginsWith /" can match.
func Test_RequestURI(t *testing.T) {
	tests := []struct {
		name     string
		pathOnly *bool
		headers  map[string][]string
		// want is REQUEST_URI: since Coraza v3.8.2 the path and query in both modes.
		want string
		// wantRaw is REQUEST_URI_RAW, the target as passed to Coraza.
		wantRaw string
	}{
		{
			name: "default: absolute URL",
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"POST"},
				":path":      {"/api/v1/push?x=1"},
				":scheme":    {"https"},
			},
			want:    "/api/v1/push?x=1",
			wantRaw: "https://example.com:8080/api/v1/push?x=1",
		},
		{
			name:     "path only disabled: absolute URL",
			pathOnly: new(false),
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"POST"},
				":path":      {"/api/v1/push?x=1"},
			},
			want:    "/api/v1/push?x=1",
			wantRaw: "http://example.com:8080/api/v1/push?x=1",
		},
		{
			name:     "path only: path and query",
			pathOnly: new(true),
			headers: map[string][]string{
				":authority": {"example.com:8080"},
				":method":    {"POST"},
				":path":      {"/api/v1/push?x=1"},
				":scheme":    {"https"},
			},
			want:    "/api/v1/push?x=1",
			wantRaw: "/api/v1/push?x=1",
		},
		{
			name: "default: CONNECT without path",
			headers: map[string][]string{
				":authority": {"10.0.0.1:443"},
				":method":    {"CONNECT"},
			},
			want:    "//10.0.0.1:443",
			wantRaw: "//10.0.0.1:443",
		},
		{
			name: "default: CONNECT to an IPv6 target",
			headers: map[string][]string{
				":authority": {"[2001:db8::1]:443"},
				":method":    {"CONNECT"},
			},
			want:    "//[2001:db8::1]:443",
			wantRaw: "//[2001:db8::1]:443",
		},
		{
			// Envoy strips the port with strip_any_host_port (or strip_matching_host_port).
			name: "default: CONNECT without a port",
			headers: map[string][]string{
				":authority": {"www.example.com"},
				":method":    {"CONNECT"},
			},
			want:    "//www.example.com",
			wantRaw: "//www.example.com",
		},
		{
			name:     "path only: CONNECT without path",
			pathOnly: new(true),
			headers: map[string][]string{
				":authority": {"10.0.0.1:443"},
				":method":    {"CONNECT"},
			},
			want:    "//10.0.0.1:443",
			wantRaw: "//10.0.0.1:443",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			h := newPluginHandleWithoutPerRouteConfig(ctrl)
			h.EXPECT().IncrementCounterValue(shared.MetricID(1), uint64(1)).Return(shared.MetricsSuccess)
			h.EXPECT().RecordHistogramValue(shared.MetricID(3), gomock.Any()).Return(shared.MetricsSuccess)
			h.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(
				pkg.UnsafeBufferFromString("HTTP/1.1"), true)
			h.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(
				pkg.UnsafeBufferFromString("10.0.0.1:12345"), true)

			// Any other REQUEST_URI or REQUEST_URI_RAW value, or a URI that fails to parse, is denied.
			directives := []string{
				"SecRuleEngine On",
				`SecRule REQUEST_URI "!@streq ` + tt.want + `" "id:100501,phase:1,deny"`,
				`SecRule REQUEST_URI_RAW "!@streq ` + tt.wantRaw + `" "id:100503,phase:1,deny"`,
				`SecRule URI_PARSE_ERROR "@eq 1" "id:100502,phase:1,deny"`,
			}
			config := map[string]any{"directives": directives, "mode": "FULL"}
			if tt.pathOnly != nil {
				config["request_uri_path_only"] = *tt.pathOnly
			}
			p, ok := newWAFFactoryFromConfig(t, ctrl, config).Create(h).(*wafPlugin)
			require.True(t, ok, "failed to cast plugin to wafPlugin")

			require.Equal(t, shared.HeadersStatusContinue, p.OnRequestHeaders(fake.NewFakeHeaderMap(tt.headers), true))
			p.OnStreamComplete()
		})
	}
}
