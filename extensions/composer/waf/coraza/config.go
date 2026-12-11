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
	"slices"
	"strings"

	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/debuglog"
	ctypes "github.com/corazawaf/coraza/v3/types"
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
	// FS, if set, replaces the local filesystem for included and data files.
	// Leading "/" is stripped so standard io/fs filesystems work directly.
	FS fs.FS
}

// GetOrCreateSharedWAFFromConfig returns the WAF built from cfg. The WAF is shared: a live one
// built from the same directives and CRS version is reused if the files it was built from are
// unchanged.
func GetOrCreateSharedWAFFromConfig(cfg Config, l *zap.Logger) (*SharedWAF, error) {
	crs, err := lookupCRSBundle(cfg.CRSVersion)
	if err != nil {
		return nil, err
	}
	if cfg.CRSVersion != crs.version {
		// An alias or the default: show which CRS version it selects, since upgrades can move it.
		l.Info("using OWASP CRS "+crs.version, zap.String("crs_version", cfg.CRSVersion))
	}
	root := crs.fs
	if cfg.FS != nil {
		root = customFS{embedded: crs.embeddedFS, custom: cfg.FS}
	}
	return crs.wafs.getOrCreate(cfg.Directives, l, root)
}

// customFS reads embedded files first, then custom with leading "/" stripped.
type customFS struct {
	embedded, custom fs.FS
}

func notFound(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid)
}

func (f customFS) Open(name string) (fs.File, error) {
	file, err := f.embedded.Open(name)
	if err == nil || !notFound(err) {
		return file, err
	}
	return f.custom.Open(cleanFSPath(name))
}

func (f customFS) ReadFile(name string) ([]byte, error) {
	content, err := fs.ReadFile(f.embedded, name)
	if err == nil || !notFound(err) {
		return content, err
	}
	content, err = fs.ReadFile(f.custom, cleanFSPath(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return content, err
}

func (f customFS) Glob(pattern string) ([]string, error) {
	m1, err := fs.Glob(f.embedded, pattern)
	if err != nil {
		return nil, err
	}
	m2, err := fs.Glob(f.custom, cleanFSPath(pattern))
	if err != nil {
		return nil, err
	}
	abs := strings.HasPrefix(pattern, "/")
	for _, m := range m2 {
		if abs {
			m = "/" + m
		}
		if !slices.Contains(m1, m) {
			m1 = append(m1, m)
		}
	}
	return m1, nil
}

func cleanFSPath(name string) string {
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
