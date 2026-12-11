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
	"strings"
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
				require.ErrorIs(t, err, ErrUnsupportedCRSVersion)
				require.Nil(t, waf)
			})
		}
	})

	t.Run("user_fs", func(t *testing.T) {
		t.Chdir(t.TempDir())
		absolute := filepath.Join(t.TempDir(), "rules")
		relative := strings.TrimPrefix(absolute, "/")
		// Expose just Open so this also exercises the io/fs fallbacks for ReadFile and Glob.
		fsys := struct{ fs.FS }{fstest.MapFS{
			relative + "/a.conf":     {Data: []byte("SecResponseBodyAccess On\n")},
			relative + "/rules.txt":  {Data: []byte("SecRuleEngine On\nSecRule REQUEST_URI \"@pmFromFile words.txt\" \"id:1001,phase:1,deny\"\n")},
			relative + "/words.txt":  {Data: []byte("blocked\n")},
			relative + "/nested.txt": {Data: []byte("Include a.conf\nInclude @coraza.conf\n")},
		}}
		for _, include := range []string{relative + "/a.conf", absolute + "/a.conf", absolute + "/*.conf", absolute + "/nested.txt"} {
			t.Run(include, func(t *testing.T) {
				cfg := Config{Directives: "Include " + include, UserFS: fsys}
				waf, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
				require.NoError(t, err)
				tx := waf.NewTransaction()
				defer func() { require.NoError(t, tx.Close()) }()
				require.True(t, tx.IsResponseBodyAccessible())
			})
		}

		t.Run("data file", func(t *testing.T) {
			waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: "Include " + absolute + "/rules.txt", UserFS: fsys}, logger.GetLogger())
			require.NoError(t, err)
			tx := waf.NewTransaction()
			defer func() { require.NoError(t, tx.Close()) }()
			tx.ProcessURI("/blocked", "GET", "HTTP/1.1")
			require.NotNil(t, tx.ProcessRequestHeaders())
		})
	})

	t.Run("user_fs absolute glob", func(t *testing.T) {
		// The same relative path exists under the working directory. An absolute
		// match must keep its leading slash when Coraza reads it.
		t.Chdir(t.TempDir())
		absolute := filepath.Join(t.TempDir(), "rules")
		relative := strings.TrimPrefix(absolute, "/")
		require.NoError(t, os.MkdirAll(relative, 0o750))
		require.NoError(t, os.WriteFile(relative+"/a.conf", []byte("SecResponseBodyAccess Off\n"), 0o600))
		fsys := fstest.MapFS{relative + "/a.conf": {Data: []byte("SecResponseBodyAccess On\n")}}
		waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: "Include " + absolute + "/*.conf", UserFS: fsys}, logger.GetLogger())
		require.NoError(t, err)
		tx := waf.NewTransaction()
		defer func() { require.NoError(t, tx.Close()) }()
		require.True(t, tx.IsResponseBodyAccessible())
	})

	t.Run("user_fs host precedence", func(t *testing.T) {
		host := filepath.Join(t.TempDir(), "rule.conf")
		require.NoError(t, os.WriteFile(host, []byte("SecResponseBodyAccess Off\n"), 0o600))
		cfg := Config{
			Directives: "Include " + host,
			UserFS:     fstest.MapFS{strings.TrimPrefix(host, "/"): {Data: []byte("SecResponseBodyAccess On\n")}},
		}
		load := func() *SharedWAF {
			t.Helper()
			waf, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
			require.NoError(t, err)
			return waf
		}
		hostWAF := load()
		hostTx := hostWAF.NewTransaction()
		defer func() { require.NoError(t, hostTx.Close()) }()
		require.False(t, hostTx.IsResponseBodyAccessible())

		require.NoError(t, os.Remove(host))
		userWAF := load()
		require.NotSame(t, hostWAF, userWAF)
		userTx := userWAF.NewTransaction()
		defer func() { require.NoError(t, userTx.Close()) }()
		require.True(t, userTx.IsResponseBodyAccessible())

		cfg.UserFS = nil
		_, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.ErrorContains(t, err, host)
	})

	t.Run("user_fs without Glob", func(t *testing.T) {
		// os.DirFS has no Glob: globs must still resolve against both the CRS and user files.
		t.Chdir(t.TempDir())
		userDir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(userDir, "rules"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(userDir, "rules/a.conf"), []byte("SecResponseBodyAccess On\n"), 0o600))
		userFS := os.DirFS(userDir)
		cfg := Config{
			Directives: "Include @crs-setup.conf\nInclude @owasp_crs/*.conf\nInclude rules/*.conf",
			UserFS:     userFS,
		}
		waf, err := GetOrCreateSharedWAFFromConfig(cfg, logger.GetLogger())
		require.NoError(t, err)
		tx := waf.NewTransaction()
		defer func() { require.NoError(t, tx.Close()) }()
		require.True(t, tx.IsResponseBodyAccessible())

		// Globs match no embedded @ files, and the CRS version's hidden rules stay hidden.
		waf, err = GetOrCreateSharedWAFFromConfig(Config{Directives: "Include *.conf", UserFS: userFS}, logger.GetLogger())
		require.NoError(t, err)
		genericTx := waf.NewTransaction()
		defer func() { require.NoError(t, genericTx.Close()) }()
		require.False(t, genericTx.IsResponseBodyAccessible())
		_, err = GetOrCreateSharedWAFFromConfig(Config{Directives: "Include @owasp_crs_lts/*.conf", UserFS: userFS}, logger.GetLogger())
		require.ErrorContains(t, err, "@owasp_crs_lts")
	})

	t.Run("user_fs host glob", func(t *testing.T) {
		hostDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "a.conf"), []byte("SecResponseBodyAccess On\n"), 0o600))
		waf, err := GetOrCreateSharedWAFFromConfig(Config{
			Directives: "SecResponseBodyAccess Off\nInclude " + hostDir + "/*.conf",
			UserFS:     os.DirFS(t.TempDir()),
		}, logger.GetLogger())
		require.NoError(t, err)
		tx := waf.NewTransaction()
		defer func() { require.NoError(t, tx.Close()) }()
		require.True(t, tx.IsResponseBodyAccessible())
	})

	t.Run("user_fs error", func(t *testing.T) {
		// mergefs panics on a ReadFile error that wraps no other.
		file := filepath.Join(t.TempDir(), "a.conf")
		_, err := GetOrCreateSharedWAFFromConfig(Config{Directives: "Include " + file, UserFS: errFS{}}, logger.GetLogger())
		require.ErrorContains(t, err, "boom")
	})

	t.Run("error", func(t *testing.T) {
		waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: "foo"}, logger.GetLogger())
		require.ErrorContains(t, err, "failed to create WAF")
		require.NotErrorIs(t, err, ErrUnsupportedCRSVersion)
		require.Nil(t, waf)
	})
}

func TestUserFSGlobPreservesCallerMatches(t *testing.T) {
	caller := reusedGlobFS{matches: []string{"rules/a.conf"}}
	fsys := userFS{caller}

	matches, err := fsys.Glob("/rules/*.conf")
	require.NoError(t, err)
	require.Equal(t, []string{"/rules/a.conf"}, matches)

	matches, err = fsys.Glob("rules/*.conf")
	require.NoError(t, err)
	require.Equal(t, []string{"rules/a.conf"}, matches)
}

type reusedGlobFS struct {
	fs.FS
	matches []string
}

func (f reusedGlobFS) Glob(string) ([]string, error) { return f.matches, nil }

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

// errFS fails every Open with an error that wraps no other.
type errFS struct{}

func (errFS) Open(string) (fs.File, error) { return nil, errors.New("boom") }
