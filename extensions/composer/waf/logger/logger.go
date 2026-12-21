// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package logger provides logging functionality for the WAF plugin.
package logger

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Logger is an alias for zap.Logger
type Logger = zap.Logger

type logMode string

const (
	// ProductionLogMode uses production logging configuration
	ProductionLogMode logMode = "production"
	// DevelopmentLogMode uses development logging configuration
	DevelopmentLogMode logMode = "development"
)

var (
	mainLogger  *Logger
	envoyLogger *Logger
	once        sync.Once
)

// EnvoyLogger is what the logger needs from an SDK handle: its Log method.
type EnvoyLogger interface {
	Log(level shared.LogLevel, format string, args ...any)
}

type envoySink struct{ EnvoyLogger }

// envoyLog is the handle that LogLine and the logger of GetEnvoyLogger log through. While it is nil, both write to
// stderr.
var envoyLog atomic.Pointer[envoySink]

// UseEnvoyLog installs h as the handle that LogLine and the logger of GetEnvoyLogger log through. It decides nothing
// about where a WAF's lines go: each WAF gets the logger that the log_to_envoy of its filter or per-route
// configuration asks for. Any handle will do and it may be kept after its filter config is gone: at the SDK version
// this module is built with, the Log method of every handle calls the same module-wide host log function and reads no
// state from the handle. The handle is kept at package level because the SDK exports no log call without one and
// Coraza gives an audit log writer no handle. If the SDK adds a log call that needs no handle, this function and
// envoyLog can go.
// A nil h puts both back on stderr; only tests pass nil.
func UseEnvoyLog(h EnvoyLogger) {
	if h == nil {
		envoyLog.Store(nil)
		return
	}
	envoyLog.Store(&envoySink{h})
}

// TODO(wbpcode): may be we can remove this once the SDK provides the logger directly.
func initLogger() {
	isDebugMode := false
	if mode := os.Getenv("LOG_MODE"); mode != "" {
		switch logMode(mode) {
		case DevelopmentLogMode:
			isDebugMode = true
		default:
			isDebugMode = false
		}
	}

	var err error
	cfg := newConfig(isDebugMode)
	if mainLogger, err = cfg.Build(); err == nil {
		envoyLogger, err = build(&cfg)
	}
	if err != nil {
		panic(fmt.Sprintf("failed to create mainLogger: %v", err))
	}
}

// GetLogger returns the main logger (for backward compatibility). It writes to stderr: it is the logger of the WAFs
// whose configuration does not set log_to_envoy.
func GetLogger() *Logger {
	once.Do(initLogger)
	return mainLogger
}

// GetEnvoyLogger returns the logger of the WAFs whose configuration sets log_to_envoy: it logs each entry with one
// Envoy log call through the handle UseEnvoyLog installed, and writes to stderr as GetLogger's does while there is
// none, as before the first Create. It has the same level and mode as GetLogger's.
func GetEnvoyLogger() *Logger {
	once.Do(initLogger)
	return envoyLogger
}

// newConfig returns the zap config for the mode. Stack traces are disabled in both modes: the entries
// logged at Error are rule matches from Coraza, and their trace is the rule-evaluation path, not a fault.
func newConfig(isDebugMode bool) zap.Config {
	config := zap.NewProductionConfig()
	if isDebugMode {
		config = zap.NewDevelopmentConfig()
	}
	config.DisableStacktrace = true
	return config
}

// build builds the logger for cfg with an envoyCore in front of the stderr core. The envoyCore goes under zap's
// sampler, so sampling still applies to the entries sent to Envoy.
func build(cfg *zap.Config) (*Logger, error) {
	sampling := cfg.Sampling
	noSampling := *cfg
	noSampling.Sampling = nil
	enc := envoyEncoder(cfg)
	return noSampling.Build(zap.WrapCore(func(stderr zapcore.Core) zapcore.Core {
		var core zapcore.Core = &envoyCore{stderr: stderr, enc: enc}
		if sampling != nil {
			var opts []zapcore.SamplerOption
			if sampling.Hook != nil {
				opts = append(opts, zapcore.SamplerHook(sampling.Hook))
			}
			core = zapcore.NewSamplerWithOptions(core, time.Second, sampling.Initial, sampling.Thereafter, opts...)
		}
		return core
	}))
}

// envoyEncoder returns the encoder of cfg without the time and the level, which Envoy adds to each line itself, and
// without the line ending, since each entry is one Envoy log call.
func envoyEncoder(cfg *zap.Config) zapcore.Encoder {
	ec := cfg.EncoderConfig
	ec.TimeKey, ec.LevelKey = "", ""
	ec.SkipLineEnding = true
	if cfg.Encoding == "console" {
		return zapcore.NewConsoleEncoder(ec)
	}
	return zapcore.NewJSONEncoder(ec)
}

// envoyCore writes each entry with one Envoy log call once UseEnvoyLog has installed a handle, and to the stderr core
// zap built from the config before that.
type envoyCore struct {
	stderr zapcore.Core
	enc    zapcore.Encoder
}

func (c *envoyCore) Enabled(l zapcore.Level) bool { return c.stderr.Enabled(l) }

func (c *envoyCore) With(fields []zapcore.Field) zapcore.Core {
	enc := c.enc.Clone()
	for i := range fields {
		fields[i].AddTo(enc)
	}
	return &envoyCore{stderr: c.stderr.With(fields), enc: enc}
}

func (c *envoyCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry { //nolint:gocritic // zapcore.Core signature
	if c.Enabled(e.Level) {
		return ce.AddCore(e, c)
	}
	return ce
}

func (c *envoyCore) Write(e zapcore.Entry, fields []zapcore.Field) error { //nolint:gocritic // zapcore.Core signature
	sink := envoyLog.Load()
	if sink == nil {
		return c.stderr.Write(e, fields)
	}
	buf, err := c.enc.EncodeEntry(e, fields)
	if err != nil {
		return err
	}
	// The SDK formats the message with fmt.Sprintf: the entry goes as an argument, never as the format.
	sink.Log(envoyLevel(e.Level), "%s", buf.String())
	buf.Free()
	return nil
}

func (c *envoyCore) Sync() error { return c.stderr.Sync() }

// envoyLevel maps a zap level to the Envoy log level of the entry.
func envoyLevel(l zapcore.Level) shared.LogLevel {
	switch {
	case l <= zapcore.DebugLevel:
		return shared.LogLevelDebug
	case l == zapcore.InfoLevel:
		return shared.LogLevelInfo
	case l == zapcore.WarnLevel:
		return shared.LogLevelWarn
	case l == zapcore.ErrorLevel:
		return shared.LogLevelError
	default: // DPanic, Panic and Fatal
		return shared.LogLevelCritical
	}
}
