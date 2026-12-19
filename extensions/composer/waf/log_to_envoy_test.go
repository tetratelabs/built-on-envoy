// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	fake "github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/fake"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared/mocks"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/sys/unix"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/pkg"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

// captureStderr returns what is written to the process's stderr while fn runs. The WAF's loggers write to the stderr
// file they opened when they were built, so the descriptor itself is redirected.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	saved, err := unix.Dup(2)
	require.NoError(t, err)
	require.NoError(t, unix.Dup2(int(w.Fd()), 2)) //nolint:gosec // a file descriptor fits in an int
	read := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		read <- b
	}()
	func() {
		defer func() {
			_ = unix.Dup2(saved, 2)
			_ = unix.Close(saved)
			_ = w.Close()
		}()
		fn()
	}()
	out := <-read
	_ = r.Close()
	return string(out)
}

// stderrEntries returns the zap entries on stderr whose message contains substr, in the format the WAF has always
// written there: one JSON object per line, with its own time and level.
func stderrEntries(t *testing.T, stderr, substr string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for line := range strings.SplitSeq(stderr, "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		if msg, _ := entry["msg"].(string); strings.Contains(msg, substr) {
			require.Contains(t, entry, "ts")
			require.Contains(t, entry, "level")
			entries = append(entries, entry)
		}
	}
	return entries
}

// requireStderrEntry requires a zap entry with msg on stderr, at level.
func requireStderrEntry(t *testing.T, stderr, msg, level string) {
	t.Helper()
	for _, entry := range stderrEntries(t, stderr, msg) {
		if entry["msg"] == msg {
			require.Equal(t, level, entry["level"])
			return
		}
	}
	require.Failf(t, "no stderr entry", "msg %q not in %q", msg, stderr)
}

// newLogTestConfigHandle returns a filter config handle that takes every Log call except one whose message contains
// marker: that one fails the test unless an expectation set later takes it. expect sets the expectations of
// waf_config_load_failed, which must come before the catch-all metric definitions.
func newLogTestConfigHandle(ctrl *gomock.Controller, marker string, expect func(*mocks.MockHttpFilterConfigHandle)) *mocks.MockHttpFilterConfigHandle {
	h := mocks.NewMockHttpFilterConfigHandle(ctrl)
	h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Cond(func(arg any) bool { return !mentions(arg, marker) })).AnyTimes()
	expect(h)
	h.EXPECT().DefineCounter(gomock.Any(), gomock.Any()).Return(shared.MetricID(1), shared.MetricsSuccess).AnyTimes()
	h.EXPECT().DefineCounter(gomock.Any()).Return(shared.MetricID(1), shared.MetricsSuccess).AnyTimes()
	h.EXPECT().DefineHistogram(gomock.Any()).Return(shared.MetricID(2), shared.MetricsSuccess).AnyTimes()
	h.EXPECT().DefineGauge(gomock.Any()).Return(shared.MetricID(3), shared.MetricsSuccess).AnyTimes()
	return h
}

// mentions says whether a Log argument contains marker. gomock gives the matcher of the last argument the variadic
// arguments one by one, and then, when that fails, all of them as one slice.
func mentions(arg any, marker string) bool {
	switch v := arg.(type) {
	case string:
		return strings.Contains(v, marker)
	case []any:
		for _, e := range v {
			if mentions(e, marker) {
				return true
			}
		}
	}
	return false
}

func containing(marker string) gomock.Matcher {
	return gomock.Cond(func(arg any) bool {
		s, ok := arg.(string)
		return ok && strings.Contains(s, marker)
	})
}

// envoyLine is one Log call that reached a filter config handle.
type envoyLine struct {
	handle  string
	level   shared.LogLevel
	message string
}

// envoyRecorder records the Log calls with a marker that reach any of the filter config handles it made. At the SDK
// version this module is built with, every handle's Log is the same module-wide host log, and the handle installed
// last carries the lines of every filter config with log_to_envoy: whose handle a line reaches says nothing.
type envoyRecorder struct {
	mu    sync.Mutex
	lines []envoyLine
}

func (r *envoyRecorder) handle(ctrl *gomock.Controller, name, marker string) *mocks.MockHttpFilterConfigHandle {
	h := newLogTestConfigHandle(ctrl, marker, expectConfigLoaded)
	h.EXPECT().Log(gomock.Any(), "%s", containing(marker)).Do(func(level shared.LogLevel, _ string, args ...any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lines = append(r.lines, envoyLine{handle: name, level: level, message: fmt.Sprint(args...)})
	}).AnyTimes()
	return h
}

// get returns the recorded lines that contain substr.
func (r *envoyRecorder) get(substr string) []envoyLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []envoyLine
	for _, l := range r.lines {
		if strings.Contains(l.message, substr) {
			lines = append(lines, l)
		}
	}
	return lines
}

// logTestDirectives have one rule that logs a match, with marker in its message, at Error (severity CRITICAL) and lets
// the request pass.
func logTestDirectives(marker string) []string {
	return []string{
		"SecRuleEngine On",
		`SecRule REQUEST_HEADERS:X-Log-Test "@streq match" "id:4242,phase:1,log,pass,severity:'CRITICAL',msg:'` + marker + `'"`,
	}
}

// logToEnvoyConfig is a filter configuration with directives and log_to_envoy set to setting, or without it when
// setting is nil.
func logToEnvoyConfig(t *testing.T, directives []string, setting any) []byte {
	t.Helper()
	m := map[string]any{"directives": directives}
	if setting != nil {
		m["log_to_envoy"] = setting
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return b
}

// createLogTest creates the filter config of directives and setting with h, and returns its factory.
func createLogTest(t *testing.T, h shared.HttpFilterConfigHandle, directives []string, setting any) *wafPluginFactory {
	t.Helper()
	f, err := (&wafPluginConfigFactory{}).Create(h, logToEnvoyConfig(t, directives, setting))
	stderrLogOnCleanup(t)
	require.NoError(t, err)
	return f.(*wafPluginFactory)
}

// matchRequest sends a request on path that matches the rule of logTestDirectives through factory, with perRoute as
// the route's per-route configuration.
func matchRequest(ctrl *gomock.Controller, factory *wafPluginFactory, perRoute any, path string) {
	h := mocks.NewMockHttpFilterHandle(ctrl)
	h.EXPECT().Log(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	h.EXPECT().GetMostSpecificConfig().Return(perRoute).AnyTimes()
	h.EXPECT().GetAttributeString(shared.AttributeIDRequestProtocol).Return(pkg.UnsafeBufferFromString("HTTP/1.1"), true).AnyTimes()
	h.EXPECT().GetAttributeString(shared.AttributeIDSourceAddress).Return(pkg.UnsafeBufferFromString("10.0.0.1:12345"), true).AnyTimes()
	h.EXPECT().IncrementCounterValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().RecordHistogramValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().IncrementGaugeValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()
	h.EXPECT().DecrementGaugeValue(gomock.Any(), gomock.Any()).Return(shared.MetricsSuccess).AnyTimes()

	p := factory.Create(h).(*wafPlugin)
	p.OnRequestHeaders(fake.NewFakeHeaderMap(map[string][]string{
		":authority": {"example.com"}, ":method": {"GET"}, ":path": {path}, ":scheme": {"http"},
		"x-log-test": {"match"},
	}), true)
	p.OnStreamComplete()
}

// markerSeq numbers the markers of uniqueMarker.
var markerSeq atomic.Int64

// uniqueMarker returns prefix followed by a number that no earlier call returned. A test whose directives hold it
// builds its own WAF also when it is repeated (go test -count): a WAF built from the same directives is shared until
// the GC collects it, and a shared WAF is not built again, so it logs no build message.
func uniqueMarker(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, markerSeq.Add(1))
}

// Two filter configs with the same directives, one with log_to_envoy and one without, both live at once: each one's
// rule matches go where it asked, and nowhere else.
func Test_LogToEnvoyPerConfig(t *testing.T) {
	const onPath, offPath = "/log-to-envoy-on", "/log-to-envoy-off"
	for _, order := range [][]bool{{true, false}, {false, true}} {
		t.Run(fmt.Sprintf("%v-then-%v", order[0], order[1]), func(t *testing.T) {
			logger.UseEnvoyLog(nil)
			marker := "per-config-" + strings.ReplaceAll(t.Name(), "/", "-")
			directives := logTestDirectives(marker)
			ctrl := gomock.NewController(t)
			rec := &envoyRecorder{}
			factories := map[bool]*wafPluginFactory{}
			stderr := captureStderr(t, func() {
				for i, setting := range order {
					factories[setting] = createLogTest(t, rec.handle(ctrl, fmt.Sprintf("config-%d", i), marker), directives, setting)
				}
				for _, setting := range order {
					path := offPath
					if setting {
						path = onPath
					}
					matchRequest(ctrl, factories[setting], nil, path)
				}
			})
			require.NotSame(t, factories[true].config, factories[false].config)

			// true: one line through Envoy, at the level of the rule's severity, and none on stderr.
			on := rec.get(onPath)
			require.Len(t, on, 1)
			require.Equal(t, shared.LogLevelError, on[0].level)
			require.Contains(t, on[0].message, marker)
			require.NotContains(t, on[0].message, `"ts"`)
			require.Empty(t, stderrEntries(t, stderr, onPath))
			require.NotContains(t, stderr, onPath)

			// false: one line on stderr, in the format it has always had there, and none through Envoy.
			off := stderrEntries(t, stderr, offPath)
			require.Len(t, off, 1)
			require.Equal(t, "error", off[0]["level"])
			require.Contains(t, off[0]["msg"], marker)
			require.Empty(t, rec.get(offPath))
		})
	}
}

// The shared-WAF cache: the same directives give one WAF per value of log_to_envoy, and an absent setting is false.
func Test_LogToEnvoySharedWAF(t *testing.T) {
	logger.UseEnvoyLog(nil)
	const marker = "log-to-envoy-shared-waf"
	ctrl := gomock.NewController(t)
	directives := logTestDirectives(marker)
	create := func(setting any) *wafPluginFactory {
		return createLogTest(t, newLogTestConfigHandle(ctrl, marker, expectConfigLoaded), directives, setting)
	}
	off, absent, offAgain, on, onAgain := create(false), create(nil), create(false), create(true), create(true)

	require.Same(t, off.config, offAgain.config)
	require.Same(t, off.config, absent.config)
	require.Same(t, on.config, onAgain.config)
	require.NotSame(t, off.config, on.config)
}

// The messages Coraza logs while it builds the WAF (its debug log of the directives) go where the filter config asked.
// The load warning of SecAuditLogType envoy goes to stderr either way: Coraza gives the writer's Init no route to the
// WAF's logger.
func Test_LogToEnvoyBuildMessages(t *testing.T) {
	const auditWarning = "SecAuditLogType envoy logs audit records at info level"
	for _, setting := range []bool{true, false} {
		t.Run(fmt.Sprint(setting), func(t *testing.T) {
			logger.UseEnvoyLog(nil)
			marker := uniqueMarker("build-messages-" + fmt.Sprint(setting))
			directives := []string{
				"SecDebugLogLevel 9", "SecMarker " + marker,
				"SecAuditEngine On", "SecAuditLogFormat JSON", "SecAuditLogType envoy",
			}
			rec := &envoyRecorder{}
			stderr := captureStderr(t, func() {
				createLogTest(t, rec.handle(gomock.NewController(t), "config", marker), directives, setting)
			})
			parsing := stderrEntries(t, stderr, marker)
			if setting {
				require.NotEmpty(t, rec.get("Parsing directive"))
				require.Empty(t, parsing)
			} else {
				require.Empty(t, rec.get(""))
				require.NotEmpty(t, parsing)
			}
			require.Len(t, stderrEntries(t, stderr, auditWarning), 1)
		})
	}
}

// SecAuditLogType envoy does not depend on log_to_envoy: its lines go through Envoy with the setting absent, false
// or true, and never to stderr.
func Test_LogToEnvoyAuditLineEitherWay(t *testing.T) {
	for name, setting := range map[string]any{"absent": nil, "false": false, "true": true} {
		t.Run(name, func(t *testing.T) {
			logger.UseEnvoyLog(nil)
			marker := "audit-either-way-" + name
			audit := `waf-audit {"m":"` + marker + `"}`
			h := newLogTestConfigHandle(gomock.NewController(t), marker, expectConfigLoaded)
			h.EXPECT().Log(shared.LogLevelInfo, "%s", audit).Times(1)

			stderr := captureStderr(t, func() {
				createLogTest(t, h, []string{"SecRuleEngine On"}, setting)
				logger.LogLine(shared.LogLevelInfo, audit)
			})
			require.NotContains(t, stderr, marker)
		})
	}
}

// A per-route configuration builds its own WAF with its own log_to_envoy, and never takes the setting of the filter
// configuration its route sits under, in either direction.
func Test_LogToEnvoyPerRoute(t *testing.T) {
	marker := uniqueMarker("log-to-envoy-per-route")
	logger.UseEnvoyLog(nil)
	ctrl := gomock.NewController(t)
	rec := &envoyRecorder{}
	directives := logTestDirectives(marker)
	createPerRoute := func(setting any) any {
		perRoute, err := (&wafPluginConfigFactory{}).CreatePerRoute(logToEnvoyConfig(t, directives, setting))
		require.NoError(t, err)
		return perRoute
	}

	stderr := captureStderr(t, func() {
		baseOn := createLogTest(t, rec.handle(ctrl, "on", marker), []string{"SecRuleEngine On"}, true)
		baseOff := createLogTest(t, rec.handle(ctrl, "off", marker), []string{"SecRuleEngine On"}, false)
		on, off, absent := createPerRoute(true), createPerRoute(false), createPerRoute(nil)
		require.Same(t, off.(*perRouteWafPluginConfig).config, absent.(*perRouteWafPluginConfig).config)
		require.NotSame(t, off.(*perRouteWafPluginConfig).config, on.(*perRouteWafPluginConfig).config)

		matchRequest(ctrl, baseOff, on, "/route-true-under-false")
		matchRequest(ctrl, baseOn, off, "/route-false-under-true")
		matchRequest(ctrl, baseOn, absent, "/route-absent-under-true")

		// What parsing a per-route config logs goes to stderr, as for a filter config.
		_, err := (&wafPluginConfigFactory{}).CreatePerRoute([]byte(`{"mode":"RESPONSE_ONLY","log_to_envoy":true}`))
		require.NoError(t, err)
	})

	// true under false: through Envoy, at the level of the rule's severity, and not on stderr.
	lines := rec.get("/route-true-under-false")
	require.Len(t, lines, 1)
	require.Equal(t, shared.LogLevelError, lines[0].level)
	require.NotContains(t, stderr, "/route-true-under-false")

	// false and absent under true: on stderr, in its format, and not through Envoy.
	for _, path := range []string{"/route-false-under-true", "/route-absent-under-true"} {
		entries := stderrEntries(t, stderr, path)
		require.Len(t, entries, 1, path)
		require.Equal(t, "error", entries[0]["level"], path)
		require.Empty(t, rec.get(path), path)
	}
	require.Len(t, stderrEntries(t, stderr, "RESPONSE_ONLY mode is deprecated"), 1)
}

// Envoy can build a static route table before any filter config's Create has installed the handle. A per-route WAF
// with log_to_envoy built then writes its build messages to stderr; its rule matches go through Envoy once a Create
// has installed a handle, whatever that filter config's own setting.
func Test_LogToEnvoyPerRouteBeforeCreate(t *testing.T) {
	marker := uniqueMarker("per-route-before-create")
	logger.UseEnvoyLog(nil)
	// Coraza's debug log of the directives it parses is a build message; level 0 at the end keeps requests quiet.
	directives := append([]string{"SecDebugLogLevel 9", "SecMarker " + marker}, logTestDirectives(marker)...)
	directives = append(directives, "SecDebugLogLevel 0")
	config, err := json.Marshal(map[string]any{"directives": directives, "log_to_envoy": true, "crs_version": "latest"})
	require.NoError(t, err)

	var perRoute any
	built := captureStderr(t, func() {
		perRoute, err = (&wafPluginConfigFactory{}).CreatePerRoute(config)
		require.NoError(t, err)
	})
	require.NotEmpty(t, stderrEntries(t, built, "Parsing directive"))
	require.NotEmpty(t, stderrEntries(t, built, marker))
	crsLine := stderrEntries(t, built, "using OWASP CRS ")
	require.Len(t, crsLine, 1)
	require.Equal(t, "latest", crsLine[0]["crs_version"])

	ctrl := gomock.NewController(t)
	rec := &envoyRecorder{}
	stderr := captureStderr(t, func() {
		base := createLogTest(t, rec.handle(ctrl, "config", marker), []string{"SecRuleEngine On"}, false)
		matchRequest(ctrl, base, perRoute, "/per-route-before-create")
	})
	lines := rec.get("/per-route-before-create")
	require.Len(t, lines, 1)
	require.Equal(t, shared.LogLevelError, lines[0].level)
	require.NotContains(t, stderr, "/per-route-before-create")
}

func Test_LogToEnvoyNotBoolean(t *testing.T) {
	logger.UseEnvoyLog(nil)
	const marker = "log-to-envoy-not-boolean"
	h := newLogTestConfigHandle(gomock.NewController(t), marker, func(h *mocks.MockHttpFilterConfigHandle) {
		expectConfigLoadFailed(h, "config")
	})
	_, err := (&wafPluginConfigFactory{}).Create(h, logToEnvoyConfig(t, []string{"SecRuleEngine On"}, "true"))
	stderrLogOnCleanup(t)
	require.ErrorContains(t, err, "failed to unmarshal config")
}
