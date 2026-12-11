// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package coraza

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/corazawaf/coraza/v3/debuglog"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

func TestGetOrCreateSharedWAFFromConfig(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		cfg := Config{Directives: "Include @coraza.conf\nInclude @ftw.conf\nInclude @crs-setup.conf\nInclude @owasp_crs/*.conf"}

		waf, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.NoError(t, err)
		require.NotNil(t, waf)
	})

	t.Run("shared by directives", func(t *testing.T) {
		cfg := Config{Directives: "Include @coraza.conf"}

		first, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.NoError(t, err)
		second, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.NoError(t, err)
		require.Same(t, first, second)
	})

	t.Run("crs_version", func(t *testing.T) {
		directives := "Include @coraza.conf\nInclude @crs-setup.conf\nInclude @owasp_crs/*.conf"
		get := func(t *testing.T, crsVersion string) *SharedWAF {
			t.Helper()
			waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: directives, CRSVersion: crsVersion}, logger.GetLogger())
			require.NoError(t, err)
			return waf
		}

		// Keep the WAFs reachable, so that the shared ones are not collected mid-test.
		defaultWAF, lts, latest := get(t, ""), get(t, "lts"), get(t, "latest")
		// The default is the LTS release.
		require.Same(t, defaultWAF, lts)
		// Same directives against another CRS version must not share the WAF.
		require.NotSame(t, lts, latest)
		// Each CRS version keeps its own WAF: building one doesn't evict the other's.
		require.Same(t, latest, get(t, "latest"))
		require.Same(t, lts, get(t, "lts"))
	})

	t.Run("invalid crs_version", func(t *testing.T) {
		// Only the aliases are accepted: the embedded versions are not exposed.
		latest, err := lookupCRSBundle("latest")
		require.NoError(t, err)
		lts, err := lookupCRSBundle("lts")
		require.NoError(t, err)
		supported := fmt.Sprintf("supported values are: latest (%s), lts (%s)", latest.version, lts.version)
		for v, want := range map[string]string{
			latest.version: fmt.Sprintf(`unsupported crs_version %q, %s; CRS %s is selected by "latest"`, latest.version, supported, latest.version),
			"stable":       fmt.Sprintf(`unsupported crs_version "stable", %s`, supported),
			"LTS":          fmt.Sprintf(`unsupported crs_version "LTS", %s`, supported),
		} {
			t.Run(v, func(t *testing.T) {
				waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: "Include @coraza.conf", CRSVersion: v}, logger.GetLogger())
				require.EqualError(t, err, want)
				require.Nil(t, waf)
			})
		}
	})

	t.Run("FS", func(t *testing.T) {
		fsys := fstest.MapFS{
			"extra/a.conf":  {Data: []byte("SecResponseBodyAccess On\n")},
			"root.conf":     {Data: []byte("SecResponseBodyAccess On\n")},
			"nested/n.conf": {Data: []byte("Include @coraza.conf\n")},
		}
		for _, include := range []string{"/extra/a.conf", "extra/a.conf", "/extra/*.conf", "/*.conf", "/nested/n.conf"} {
			cfg := Config{Directives: "Include " + include}
			waf, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
			require.False(t, err == nil && waf.NewTransaction().IsResponseBodyAccessible(), include)
			cfg.FS = fsys
			waf, err = GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
			require.NoError(t, err, include)
			require.True(t, waf.NewTransaction().IsResponseBodyAccessible(), include)
		}
	})

	t.Run("FS replaces the local filesystem", func(t *testing.T) {
		cfg := Config{Directives: "Include testdata/custom-rule.conf"}
		_, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.NoError(t, err)
		cfg.FS = fstest.MapFS{}
		_, err = GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.ErrorContains(t, err, "testdata/custom-rule.conf")
	})

	t.Run("FS error", func(t *testing.T) {
		cfg := Config{Directives: "Include /a.conf", FS: errFS{errors.New("boom")}}
		_, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.ErrorContains(t, err, "boom")
	})

	t.Run("error", func(t *testing.T) {
		waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: "foo"}, logger.GetLogger())
		require.ErrorContains(t, err, "failed to create WAF")
		require.Nil(t, waf)
	})
}

// Coraza logs "Transaction started" at debug level for every transaction.
func TestNewWAF_DebugLog(t *testing.T) {
	started := func(t *testing.T, directives string) []observer.LoggedEntry {
		t.Helper()
		// The observer is at Info, as the WAF logger is in production mode.
		core, logs := observer.New(zapcore.InfoLevel)
		waf, err := newWAF(directives, zap.New(core), mustCRSBundles(t).defaultBundle.fs)
		require.NoError(t, err)
		require.NoError(t, waf.NewTransaction().Close())
		return logs.FilterMessageSnippet("Transaction started").All()
	}

	t.Run("SecDebugLogLevel alone logs through the WAF logger", func(t *testing.T) {
		entries := started(t, "Include @coraza.conf\nSecDebugLogLevel 4")
		require.Len(t, entries, 1)
		require.Equal(t, zapcore.InfoLevel, entries[0].Level)
		require.Contains(t, entries[0].Message, "tx_id=")
		require.Equal(t, "debug", entries[0].ContextMap()["debug_level"])
	})

	t.Run("level of the shipped @coraza.conf", func(t *testing.T) {
		require.Empty(t, started(t, "Include @coraza.conf"))
	})

	t.Run("no level set", func(t *testing.T) {
		require.Empty(t, started(t, "SecRuleEngine On"))
	})

	t.Run("SecDebugLog /dev/stderr logs through the WAF logger too", func(t *testing.T) {
		require.Len(t, started(t, "Include @coraza.conf\nSecDebugLog /dev/stderr\nSecDebugLogLevel 4"), 1)
	})

	t.Run("SecDebugLog sends it to the file instead", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "debug.log")
		require.Empty(t, started(t, "Include @coraza.conf\nSecDebugLog "+path+"\nSecDebugLogLevel 4"))
		content, err := os.ReadFile(filepath.Clean(path))
		require.NoError(t, err)
		require.Contains(t, string(content), "[DEBUG] Transaction started tx_id=")
	})

	// A SecDebugLog /dev/stdout directive takes this branch too: Coraza resolves it to os.Stdout.
	t.Run("non-stderr output uses Coraza's line format", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		var buf bytes.Buffer
		l := newDebugLogger(zap.New(core)).WithOutput(&buf).WithLevel(debuglog.LevelDebug)
		l.Debug().Str("k", "v").Msg("hello")
		require.Zero(t, logs.Len())
		require.Contains(t, buf.String(), `[DEBUG] hello k="v"`)
	})
}

func TestNewDebugLogger_Levels(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	l := newDebugLogger(zap.New(core))

	l.Error().Msg("off until a level is set")
	require.Zero(t, logs.Len())

	l = l.WithLevel(debuglog.LevelTrace)
	l.Error().Str("key", "value").Msg("error entry")
	l.Warn().Msg("warn entry")
	l.Info().Msg("info entry")
	l.Debug().Msg("debug entry")
	l.Trace().Msg("trace entry")

	type entry struct {
		level      zapcore.Level
		message    string
		debugLevel any
	}
	var got []entry
	for _, e := range logs.All() {
		got = append(got, entry{e.Level, e.Message, e.ContextMap()["debug_level"]})
	}
	require.Equal(t, []entry{
		{zapcore.ErrorLevel, `error entry key="value"`, "error"},
		{zapcore.WarnLevel, "warn entry", "warn"},
		{zapcore.InfoLevel, "info entry", "info"},
		{zapcore.InfoLevel, "debug entry", "debug"},
		{zapcore.InfoLevel, "trace entry", "trace"},
	}, got)
}

func TestCustomFS(t *testing.T) {
	crs, err := lookupCRSBundle("")
	require.NoError(t, err)
	fsys := customFS{embedded: crs.embeddedFS, custom: fstest.MapFS{"extra/a.conf": {Data: []byte("a")}}}

	for _, name := range []string{"@coraza.conf", "/extra/a.conf", "extra/a.conf", "/"} {
		f, openErr := fsys.Open(name)
		require.NoError(t, openErr, name)
		require.NoError(t, f.Close())
	}
	_, err = fsys.Open("/missing.conf")
	require.ErrorIs(t, err, fs.ErrNotExist)
	_, err = fsys.ReadFile("/missing.conf")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.ErrorContains(t, err, "/missing.conf")

	boom := errors.New("boom")
	for _, failing := range []customFS{
		{embedded: errFS{boom}, custom: fstest.MapFS{}},
		{embedded: crs.embeddedFS, custom: errFS{boom}},
	} {
		_, err = failing.Open("/a.conf")
		require.ErrorIs(t, err, boom)
		_, err = failing.ReadFile("/a.conf")
		require.ErrorIs(t, err, boom)
		require.NotErrorIs(t, err, fs.ErrNotExist)
		_, err = failing.Glob("/*.conf")
		require.ErrorIs(t, err, boom)
	}
}

type errFS struct{ err error }

func (e errFS) Open(string) (fs.File, error) { return nil, e.err }

func (e errFS) Glob(string) ([]string, error) { return nil, e.err }
