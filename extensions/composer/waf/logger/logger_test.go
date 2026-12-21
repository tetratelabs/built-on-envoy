// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package logger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestGetLogger(t *testing.T) {
	t.Run("returns the same logger instance", func(t *testing.T) {
		l1 := GetLogger()
		l2 := GetLogger()
		require.NotNil(t, l1)
		require.Same(t, l1, l2)
	})

	t.Run("production mode by default", func(t *testing.T) {
		l := GetLogger()
		// Production logger does not have debug enabled
		require.False(t, l.Core().Enabled(zapcore.DebugLevel))
	})

	t.Run("development mode", func(t *testing.T) {
		once = sync.Once{} // Reset once to reinitialize logger with new env var
		t.Setenv("LOG_MODE", "development")
		l := GetLogger()
		// Development logger has debug enabled
		require.True(t, l.Core().Enabled(zapcore.DebugLevel))
	})
}

func TestNewConfig_NoStacktrace(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug=%v", debug), func(t *testing.T) {
			cfg := newConfig(debug)
			out := filepath.Join(t.TempDir(), "log")
			cfg.OutputPaths = []string{out}
			l, err := cfg.Build()
			require.NoError(t, err)
			l.Error("rule matched")
			l.Warn("rule matched")
			_ = l.Sync()

			b, err := os.ReadFile(out) //nolint:gosec // Test code reads from temp dir.
			require.NoError(t, err)
			require.Contains(t, string(b), "rule matched")
			// A stack trace would name this test function in its frames.
			require.NotContains(t, string(b), "TestNewConfig_NoStacktrace")
		})
	}
}

// fakeEnvoy records each Log call and the message Envoy would print, formatted as the SDK's host log does.
type fakeEnvoy struct {
	mu    sync.Mutex
	calls []fakeCall
}

type fakeCall struct {
	level   shared.LogLevel
	format  string
	args    []any
	message string
}

func (f *fakeEnvoy) Log(level shared.LogLevel, format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{level: level, format: format, args: args, message: fmt.Sprintf(format, args...)})
}

func (f *fakeEnvoy) get() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

// installFake installs a fake Envoy log until t ends.
func installFake(t *testing.T) *fakeEnvoy {
	t.Helper()
	f := &fakeEnvoy{}
	UseEnvoyLog(f)
	t.Cleanup(func() { UseEnvoyLog(nil) })
	return f
}

// newTestLogger builds the logger for the mode as initLogger does, with its stderr output going to a file.
func newTestLogger(t *testing.T, debug bool) (*Logger, string) {
	t.Helper()
	cfg := newConfig(debug)
	out := filepath.Join(t.TempDir(), "stderr")
	cfg.OutputPaths = []string{out}
	l, err := build(&cfg)
	require.NoError(t, err)
	return l, out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // Test code reads from temp dir.
	require.NoError(t, err)
	return string(b)
}

func TestEnvoyLevel(t *testing.T) {
	for _, tc := range []struct {
		zap   zapcore.Level
		envoy shared.LogLevel
	}{
		{zapcore.DebugLevel, shared.LogLevelDebug},
		{zapcore.InfoLevel, shared.LogLevelInfo},
		{zapcore.WarnLevel, shared.LogLevelWarn},
		{zapcore.ErrorLevel, shared.LogLevelError},
		{zapcore.DPanicLevel, shared.LogLevelCritical},
		{zapcore.PanicLevel, shared.LogLevelCritical},
		{zapcore.FatalLevel, shared.LogLevelCritical},
	} {
		t.Run(tc.zap.String(), func(t *testing.T) {
			require.Equal(t, tc.envoy, envoyLevel(tc.zap))
		})
	}
}

func TestLogger_OneCallPerEntry(t *testing.T) {
	f := installFake(t)
	l, out := newTestLogger(t, true) // development mode: Debug is enabled
	logs := []func(string, ...zap.Field){l.Debug, l.Info, l.Warn, l.Error, l.Info}
	for i, log := range logs {
		log(fmt.Sprintf("entry %d", i))
	}
	want := []shared.LogLevel{shared.LogLevelDebug, shared.LogLevelInfo, shared.LogLevelWarn, shared.LogLevelError, shared.LogLevelInfo}
	calls := f.get()
	require.Len(t, calls, len(logs))
	for i, c := range calls {
		require.Equal(t, want[i], c.level)
		require.Equal(t, "%s", c.format)
		require.Len(t, c.args, 1)
		require.Contains(t, c.message, fmt.Sprintf("entry %d", i))
		require.NotRegexp(t, "DEBUG|INFO|WARN|ERROR", c.message, "Envoy prints the level")
		require.NotContains(t, c.message, "\n", "no line ending: Envoy ends the line")
	}
	require.Empty(t, readFile(t, out), "nothing goes to stderr once Envoy's log is installed")
}

func TestLogger_PercentRoundTrip(t *testing.T) {
	f := installFake(t)
	l, _ := newTestLogger(t, false)
	const msg = "GET /?q=%27%20or%201%3D1&p=100%"
	l.Info(msg)

	calls := f.get()
	require.Len(t, calls, 1)
	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(calls[0].message), &entry))
	require.Equal(t, msg, entry["msg"])
}

func TestLogger_BeforeInstall(t *testing.T) {
	f := &fakeEnvoy{}
	l, out := newTestLogger(t, false)
	l.Info("before install")
	require.Empty(t, f.get())

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(readFile(t, out)), &entry), "today's stderr output, one JSON line")
	require.Equal(t, "before install", entry["msg"])
	require.Contains(t, entry, "ts")
	require.Contains(t, entry, "level")

	// Installing and removing the handle switches the same logger over and back.
	UseEnvoyLog(f)
	l.Info("installed")
	UseEnvoyLog(nil)
	l.Info("removed")
	require.Len(t, f.get(), 1)
	require.NotContains(t, readFile(t, out), "installed")
	require.Contains(t, readFile(t, out), "removed")
}

func TestLogger_EnvoyLineHasNoTime(t *testing.T) {
	f := installFake(t)
	l, _ := newTestLogger(t, false)
	l.With(zap.String("with", "a")).Warn("rule matched", zap.String("severity", "warning"))

	calls := f.get()
	require.Len(t, calls, 1)
	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(calls[0].message), &entry))
	require.NotContains(t, entry, "ts", "Envoy prints the time")
	require.NotContains(t, entry, "level", "Envoy prints the level")
	require.Equal(t, "rule matched", entry["msg"])
	require.Equal(t, "a", entry["with"])
	require.Equal(t, "warning", entry["severity"])
	require.Contains(t, entry, "caller")
}

func TestLogger_WithLeavesParentAlone(t *testing.T) {
	f := installFake(t)
	l, _ := newTestLogger(t, false)
	l.With(zap.String("child", "a")).Warn("child line")
	l.Warn("parent line")

	calls := f.get()
	require.Len(t, calls, 2)
	var parent map[string]any
	require.NoError(t, json.Unmarshal([]byte(calls[1].message), &parent))
	require.Equal(t, "parent line", parent["msg"])
	require.NotContains(t, parent, "child")
}

func TestLogger_ProductionSamplingKept(t *testing.T) {
	f := installFake(t)
	l, _ := newTestLogger(t, false)
	// Production sampling logs the first 100 entries with the same level and message in each second, then every 100th.
	for range 300 {
		l.Info("same message")
	}
	require.Less(t, len(f.get()), 300)
	require.GreaterOrEqual(t, len(f.get()), 100)
}

func TestGetEnvoyLogger(t *testing.T) {
	t.Cleanup(func() { once = sync.Once{} }) // the next GetLogger builds both again
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug=%v", debug), func(t *testing.T) {
			once = sync.Once{}
			if debug {
				t.Setenv("LOG_MODE", "development")
			}
			l, e := GetLogger(), GetEnvoyLogger()
			require.Same(t, e, GetEnvoyLogger())
			require.NotSame(t, l, e)
			// The same level and mode.
			require.Equal(t, debug, l.Core().Enabled(zapcore.DebugLevel))
			require.Equal(t, debug, e.Core().Enabled(zapcore.DebugLevel))

			// With a handle installed, only the Envoy logger logs through it.
			f := installFake(t)
			l.Warn("stderr logger " + t.Name())
			e.Warn("envoy logger " + t.Name())
			calls := f.get()
			require.Len(t, calls, 1)
			require.Contains(t, calls[0].message, "envoy logger "+t.Name())
		})
	}
}

// The Envoy logger without a handle writes to stderr what GetLogger's would: the same lines as a logger built from
// the same config by zap alone, as GetLogger's is.
func TestLogger_StderrAsBefore(t *testing.T) {
	logAll := func(l *Logger) {
		l.Info("info entry", zap.String("k", "v"))
		l.With(zap.Int("n", 1)).Warn("warn entry")
		l.Error("error entry %27")
		_ = l.Sync()
	}
	ts := regexp.MustCompile(`"ts":[0-9.e+]+`)
	cfg := newConfig(false)
	before := filepath.Join(t.TempDir(), "before")
	cfg.OutputPaths = []string{before}
	zl, err := cfg.Build()
	require.NoError(t, err)
	logAll(zl)

	l, out := newTestLogger(t, false)
	logAll(l)

	want := ts.ReplaceAllString(readFile(t, before), `"ts":0`)
	require.Equal(t, 3, strings.Count(want, "\n"))
	require.Equal(t, want, ts.ReplaceAllString(readFile(t, out), `"ts":0`))
}
