// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package coraza provides WAF configuration and initialization using the Coraza WAF engine.
package coraza

import (
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"strings"

	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/debuglog"
	ctypes "github.com/corazawaf/coraza/v3/types"
	"github.com/jcchavezs/mergefs"
	"go.uber.org/zap"
)

// Config is what a WAF is built from. It is parsed, together with the rest of the filter
// configuration, by the caller.
type Config struct {
	// Directives are the Coraza directives, joined with newlines.
	Directives string
	// CRSVersion selects the OWASP CRS version the directives are resolved against.
	// Supported values are "lts" and "latest". Empty selects the default one.
	CRSVersion string
	// UserFS adds a filesystem for includes and operator data files. The CRS files and
	// the local filesystem take precedence when reading a file. Include globs also
	// match files in UserFS. Absolute paths are resolved from the root of UserFS.
	UserFS fs.FS
	// LogToEnvoy is the log_to_envoy of the filter or per-route configuration. The WAF logs its rule matches and debug
	// log with the logger it is built with, so the setting is part of the shared-WAF cache key: the caller passes the
	// logger that matches it.
	LogToEnvoy bool
}

// ErrUnsupportedCRSVersion is wrapped by the error GetOrCreateSharedWAFFromConfig returns when crs_version
// selects no CRS version, so callers can tell it apart with errors.Is.
var ErrUnsupportedCRSVersion = errors.New("unsupported crs_version")

// GetOrCreateSharedWAFFromConfig returns the WAF built from cfg, logging with l. The WAF is shared: a live one
// built from the same directives, CRS version and LogToEnvoy is reused if the files it was built from are
// unchanged. l must be the logger cfg.LogToEnvoy asks for.
func GetOrCreateSharedWAFFromConfig(cfg Config, l *zap.Logger) (*SharedWAF, error) {
	crs, err := lookupCRSBundle(cfg.CRSVersion)
	if err != nil {
		return nil, err
	}
	if cfg.CRSVersion != crs.version {
		// An alias or the default: show which CRS version it selects, since upgrades can move it.
		l.Info("using OWASP CRS "+crs.version, zap.String("crs_version", cfg.CRSVersion))
	}
	return crs.wafs.getOrCreate(cfg.Directives, cfg.LogToEnvoy, l, configurationFS(crs, cfg.UserFS))
}

// configurationFS resolves files identically for runtime and standalone builds.
func configurationFS(crs *crsBundle, additional fs.FS) fs.FS {
	if additional != nil {
		return mergefs.Merge(crs.fs, userFS{additional})
	}
	return crs.fs
}

// userFS adapts a UserFS for mergefs and Coraza:
//   - it strips the leading "/" of absolute paths, which io/fs names cannot have;
//   - it has Glob and ReadFile, since mergefs drops them from the merged filesystem unless
//     every filesystem has them, and the CRS filesystem resolves globs through its own Glob;
//   - it wraps errors, since mergefs's ReadFile panics on errors that do not wrap another.
type userFS struct{ fsys fs.FS }

func (u userFS) Open(name string) (fs.File, error) { return u.fsys.Open(relPath(name)) }

func (u userFS) ReadFile(name string) ([]byte, error) {
	content, err := fs.ReadFile(u.fsys, relPath(name))
	if err != nil && errors.Unwrap(err) == nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return content, err
}

func (u userFS) Glob(pattern string) ([]string, error) {
	matches, err := fs.Glob(u.fsys, relPath(pattern))
	if err != nil || len(matches) == 0 || !strings.HasPrefix(pattern, "/") {
		return matches, err
	}
	// A custom GlobFS may reuse its match slice.
	absolute := make([]string, len(matches))
	for i, m := range matches {
		absolute[i] = path.Join("/", m)
	}
	return absolute, nil
}

// relPath returns name as an io/fs name: cleaned, without a leading "/".
func relPath(name string) string {
	name = strings.TrimPrefix(path.Clean(name), "/")
	if name == "" {
		return "."
	}
	return name
}

// newWAF creates a new WAF, reading included and data files from root.
func newWAF(directives string, l *zap.Logger, root fs.FS) (coraza.WAF, error) {
	conf := coraza.NewWAFConfig().
		WithDebugLogger(newDebugLogger(l)).
		WithErrorCallback(newSlogError(l)).
		WithRootFS(root)
	return coraza.NewWAF(conf.WithDirectives(directives))
}

// newDebugLogger returns the logger Coraza writes its debug log to. Without a SecDebugLog directive the
// entries go through l, so SecDebugLogLevel alone turns the debug log on and Coraza does not write to
// Envoy's output itself. A SecDebugLog directive still sends them to the file it names, in Coraza's format:
// the file printer copies Coraza's unexported defaultPrinterFactory (debuglog/default.go).
func newDebugLogger(l *zap.Logger) debuglog.Logger {
	logger := debuglog.DefaultWithPrinterFactory(func(w io.Writer) debuglog.Printer {
		// Coraza asks for a printer on os.Stderr first, and again on the output a SecDebugLog directive opens.
		// It resolves /dev/stderr to os.Stderr too, so that path also logs through l.
		if w != os.Stderr {
			// Keep in sync with coraza/v3 debuglog.defaultPrinterFactory (v3.8.1), which is unexported.
			out := log.New(w, "", log.LstdFlags)
			return func(lvl debuglog.Level, message, fields string) {
				out.Printf("[%s] %s %s", lvl.String(), message, fields)
			}
		}
		return func(lvl debuglog.Level, message, fields string) {
			// Keep the fields in the message; do not move them to a zap field. In production mode zap samples
			// entries that share a level and a message, so a constant message such as "Transaction started"
			// would be thinned out under load. The fields (tx_id and the like) keep the messages apart.
			if fields != "" {
				message += " " + fields
			}
			levelField := zap.String("debug_level", strings.ToLower(lvl.String()))

			switch lvl {
			case debuglog.LevelError:
				l.Error(message, levelField)
			case debuglog.LevelWarn:
				l.Warn(message, levelField)
			default:
				// SecDebugLogLevel has already selected this entry. Logging debug and trace entries at Debug
				// level would drop them again unless the logger is in development mode too.
				l.Info(message, levelField)
			}
		}
	})
	// As without a debug logger: nothing is logged until SecDebugLogLevel sets a level.
	return logger.WithLevel(debuglog.LevelNoLog)
}

func newSlogError(l *zap.Logger) func(err ctypes.MatchedRule) {
	return func(err ctypes.MatchedRule) {
		msg := err.ErrorLog()
		severity := strings.ToLower(err.Rule().Severity().String())
		severityField := zap.String("severity", severity)

		switch severity {
		case "emergency", "alert", "critical", "error":
			l.Error(msg, severityField)
		case "warning":
			l.Warn(msg, severityField)
		default:
			// Rules without an explicit severity "unknown" and informational severities ("notice", "info") are logged at Info level.
			// The error callback is only invoked for triggered rules with the log action, so suppressing these at Debug level would silently drop intentional log entries.
			l.Info(msg, severityField)
		}
	}
}
