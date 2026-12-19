// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package coraza

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/corazawaf/coraza/v3/experimental/plugins/plugintypes"
	ctypes "github.com/corazawaf/coraza/v3/types"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

// fakeEnvoyLog records the messages Envoy would print, formatted as the SDK's host log does.
type fakeEnvoyLog struct {
	mu       sync.Mutex
	formats  []string
	levels   []shared.LogLevel
	messages []string
}

func (f *fakeEnvoyLog) Log(level shared.LogLevel, format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.formats = append(f.formats, format)
	f.levels = append(f.levels, level)
	f.messages = append(f.messages, fmt.Sprintf(format, args...))
}

// records returns the audit record lines, without the tag.
func (f *fakeEnvoyLog) records(t *testing.T) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for i, m := range f.messages {
		if rest, ok := strings.CutPrefix(m, auditLogTag); ok {
			require.Equal(t, "%s", f.formats[i], "the record goes as an argument, never as the format")
			require.Equal(t, shared.LogLevelInfo, f.levels[i])
			out = append(out, rest)
		}
	}
	return out
}

func installFakeEnvoyLog(t *testing.T) *fakeEnvoyLog {
	t.Helper()
	f := &fakeEnvoyLog{}
	logger.UseEnvoyLog(f)
	t.Cleanup(func() { logger.UseEnvoyLog(nil) })
	return f
}

// fakeFormatter formats a record as {"id":...,"pad":"xxx..."}, padded to size bytes when size is set.
type fakeFormatter struct {
	mime string
	size int
}

func (f fakeFormatter) Format(al plugintypes.AuditLog) ([]byte, error) {
	b, _ := json.Marshal(map[string]string{"id": al.Transaction().ID(), "pad": ""})
	if f.size > len(b) {
		b, _ = json.Marshal(map[string]string{"id": al.Transaction().ID(), "pad": strings.Repeat("x", f.size-len(b))})
	}
	return b, nil
}

func (f fakeFormatter) MIME() string { return f.mime }

var jsonMIME = fakeFormatter{mime: "application/json; charset=utf-8"}

// The fakes below implement only the methods the writer and fakeFormatter call.
type fakeAuditLog struct {
	parts    ctypes.AuditLogParts
	tx       fakeTx
	messages []plugintypes.AuditLogMessage
}

func (a *fakeAuditLog) Parts() ctypes.AuditLogParts                  { return a.parts }
func (a *fakeAuditLog) Transaction() plugintypes.AuditLogTransaction { return a.tx }
func (a *fakeAuditLog) Messages() []plugintypes.AuditLogMessage      { return a.messages }

type fakeTx struct {
	plugintypes.AuditLogTransaction
	id string
	ts int64
}

func (t fakeTx) ID() string           { return t.id }
func (t fakeTx) UnixTimestamp() int64 { return t.ts }

type fakeMessage struct {
	plugintypes.AuditLogMessage
	data plugintypes.AuditLogMessageData
}

func (m fakeMessage) Data() plugintypes.AuditLogMessageData { return m.data }

type fakeData struct {
	plugintypes.AuditLogMessageData
	id int
}

func (d *fakeData) ID() int { return d.id }

func newFakeAuditLog(parts string, ruleIDs ...int) *fakeAuditLog {
	al := &fakeAuditLog{parts: ctypes.AuditLogParts(parts), tx: fakeTx{id: "tx-1", ts: 1765400000}}
	for _, id := range ruleIDs {
		al.messages = append(al.messages, fakeMessage{data: &fakeData{id: id}})
	}
	return al
}

func newInitWriter(t *testing.T, f plugintypes.AuditLogFormatter) *envoyAuditWriter {
	t.Helper()
	w := &envoyAuditWriter{}
	require.NoError(t, w.Init(plugintypes.AuditLogConfig{Formatter: f}))
	return w
}

func writeOne(t *testing.T, w *envoyAuditWriter, al plugintypes.AuditLog) string {
	t.Helper()
	f := installFakeEnvoyLog(t)
	require.NoError(t, w.Write(al))
	records := f.records(t)
	require.Len(t, records, 1)
	return records[0]
}

func decodeIDsOnly(t *testing.T, record string) auditIDsOnly {
	t.Helper()
	var ids auditIDsOnly
	dec := json.NewDecoder(strings.NewReader(record))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&ids), "not an ids-only line: %s", record)
	return ids
}

func TestEnvoyWriter_PartLetters(t *testing.T) {
	w := newInitWriter(t, jsonMIME)
	for _, p := range "ABCDEFGHIJKZ" {
		t.Run(string(p), func(t *testing.T) {
			record := writeOne(t, w, newFakeAuditLog("A"+string(p)+"Z"))
			if strings.ContainsRune("BCDEFGIJ", p) {
				ids := decodeIDsOnly(t, record)
				require.Equal(t, cutParts, ids.Cut)
				require.Equal(t, "tx-1", ids.TransactionID)
			} else {
				require.JSONEq(t, `{"id":"tx-1","pad":""}`, record)
			}
		})
	}
}

func TestEnvoyWriter_SizeCut(t *testing.T) {
	t.Run("at the cap: whole", func(t *testing.T) {
		w := newInitWriter(t, fakeFormatter{mime: jsonMIME.mime, size: maxAuditRecordBytes})
		record := writeOne(t, w, newFakeAuditLog("AHKZ"))
		require.Len(t, record, maxAuditRecordBytes)
	})
	t.Run("over the cap: ids only", func(t *testing.T) {
		w := newInitWriter(t, fakeFormatter{mime: jsonMIME.mime, size: maxAuditRecordBytes + 1})
		ids := decodeIDsOnly(t, writeOne(t, w, newFakeAuditLog("AHKZ", 1001)))
		require.Equal(t, auditIDsOnly{
			TransactionID: "tx-1", UnixTimestamp: 1765400000, RuleIDs: []int{1001},
			Bytes: maxAuditRecordBytes + 1, Cut: cutSize,
		}, ids)
	})
	t.Run("the documented cap is 15 KiB", func(t *testing.T) {
		w := newInitWriter(t, fakeFormatter{mime: jsonMIME.mime, size: 15360})
		require.Len(t, writeOne(t, w, newFakeAuditLog("AHKZ")), 15360)
		w = newInitWriter(t, fakeFormatter{mime: jsonMIME.mime, size: 15361})
		require.Equal(t, cutSize, decodeIDsOnly(t, writeOne(t, w, newFakeAuditLog("AHKZ"))).Cut)
	})
	t.Run("parts win over size", func(t *testing.T) {
		w := newInitWriter(t, fakeFormatter{mime: jsonMIME.mime, size: maxAuditRecordBytes + 1})
		ids := decodeIDsOnly(t, writeOne(t, w, newFakeAuditLog("ABKZ")))
		require.Equal(t, cutParts, ids.Cut)
	})
}

func TestEnvoyWriter_IDsOnlyFields(t *testing.T) {
	w := newInitWriter(t, jsonMIME)
	al := newFakeAuditLog("ABKZ", 1001, 942100, 1001)
	// A message without data, as Coraza logs with part H and without part K.
	al.messages = append(al.messages, fakeMessage{data: (*fakeData)(nil)}, fakeMessage{})
	record := writeOne(t, w, al)
	require.Equal(t, auditIDsOnly{
		TransactionID: "tx-1", UnixTimestamp: 1765400000, RuleIDs: []int{1001, 942100}, Cut: cutParts,
	}, decodeIDsOnly(t, record))
	// The record was not formatted, so there is no length to give.
	require.NotContains(t, record, `"bytes"`)

	// Without part K there are no rule ids: an empty list, not null.
	require.Contains(t, writeOne(t, w, newFakeAuditLog("ABZ")), `"rule_ids":[]`)
}

// countingFormatter counts the records it formats.
type countingFormatter struct {
	fakeFormatter
	calls *atomic.Int32
}

func (f countingFormatter) Format(al plugintypes.AuditLog) ([]byte, error) {
	f.calls.Add(1)
	return f.fakeFormatter.Format(al)
}

// The parts are checked before the record is formatted: a record cut for them is never formatted.
func TestEnvoyWriter_PartsCutNotFormatted(t *testing.T) {
	for _, tc := range []struct {
		parts   string
		size    int
		formats int32
		cut     string
	}{
		{"ABIJDEFHZ", 0, 0, cutParts}, // @coraza.conf's parts
		{"ABIJDEFHZ", maxAuditRecordBytes + 1, 0, cutParts},
		{"AHKZ", 0, 1, ""},
		{"AHKZ", maxAuditRecordBytes + 1, 1, cutSize},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.parts, tc.size), func(t *testing.T) {
			f := countingFormatter{fakeFormatter{mime: jsonMIME.mime, size: tc.size}, &atomic.Int32{}}
			record := writeOne(t, newInitWriter(t, f), newFakeAuditLog(tc.parts, 1001))
			require.Equal(t, tc.formats, f.calls.Load())
			if tc.cut == "" {
				require.JSONEq(t, `{"id":"tx-1","pad":""}`, record)
				return
			}
			ids := decodeIDsOnly(t, record)
			require.Equal(t, tc.cut, ids.Cut)
			require.Equal(t, []int{1001}, ids.RuleIDs)
			if tc.cut == cutSize {
				require.Equal(t, tc.size, ids.Bytes)
			} else {
				require.NotContains(t, record, `"bytes"`)
			}
		})
	}
}

func TestEnvoyWriter_TagAndJSON(t *testing.T) {
	w := newInitWriter(t, jsonMIME)
	f := installFakeEnvoyLog(t)
	al := newFakeAuditLog("AHKZ")
	al.tx.id = "/?q=%27%20or%201%3D1"
	require.NoError(t, w.Write(al))

	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.messages, 1)
	want, err := jsonMIME.Format(al)
	require.NoError(t, err)
	require.Equal(t, auditLogTag+string(want), f.messages[0], "one line: the tag, then the record byte for byte")
	require.True(t, strings.HasPrefix(f.messages[0], "waf-audit {"), "the documented tag: %s", f.messages[0])
	var back map[string]string
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(f.messages[0], auditLogTag)), &back))
	require.Equal(t, "/?q=%27%20or%201%3D1", back["id"])
}

func TestEnvoyWriter_RefusesNonJSON(t *testing.T) {
	for name, f := range map[string]plugintypes.AuditLogFormatter{
		"native": fakeFormatter{mime: "application/x-coraza-auditlog-native"},
		"none":   fakeFormatter{mime: ""},
		"nil":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			err := (&envoyAuditWriter{}).Init(plugintypes.AuditLogConfig{Formatter: f})
			require.EqualError(t, err, "SecAuditLogType envoy needs a JSON SecAuditLogFormat (JSON, JsonLegacy or OCSF)")
		})
	}
	t.Run("ocsf", func(t *testing.T) {
		require.NoError(t, (&envoyAuditWriter{}).Init(plugintypes.AuditLogConfig{Formatter: fakeFormatter{mime: "application/json"}}))
	})
}

func TestEnvoyWriter_ConcurrentWrite(t *testing.T) {
	w := newInitWriter(t, jsonMIME)
	f := installFakeEnvoyLog(t)
	const goroutines, writes = 16, 100
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for n := range writes {
				al := newFakeAuditLog("AHKZ")
				al.tx.id = fmt.Sprintf("tx-%02d-%03d", g, n)
				if n%2 == 1 {
					al.parts = ctypes.AuditLogParts("ABZ")
				}
				require.NoError(t, w.Write(al))
			}
		})
	}
	wg.Wait()
	records := f.records(t)
	require.Len(t, records, goroutines*writes)
	seen := map[string]bool{}
	for _, r := range records {
		var v struct {
			ID            string `json:"id"`
			TransactionID string `json:"transaction_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(r), &v))
		seen[v.ID+v.TransactionID] = true
	}
	require.Len(t, seen, goroutines*writes)
}

// coraza: the writer as Coraza selects and calls it.
func TestEnvoyWriter_Coraza(t *testing.T) {
	const rule = `SecRule ARGS:x "@streq bad" "id:1001,phase:1,log,pass"`
	newWAFWithEnvoyWriter := func(t *testing.T, directives ...string) (*SharedWAF, error) {
		t.Helper()
		all := append([]string{
			"SecRuleEngine On", "SecAuditEngine On", "SecAuditLogType envoy", rule,
			"# " + t.Name(),
		}, directives...) // a WAF per test: Init runs once per distinct directives
		return GetOrCreateSharedWAFFromConfig(Config{Directives: strings.Join(all, "\n")}, zap.NewNop())
	}
	request := func(t *testing.T, waf *SharedWAF) {
		t.Helper()
		tx := waf.NewTransaction()
		tx.ProcessURI("/?x=bad&q=%27%20or%201%3D1", "GET", "HTTP/1.1")
		tx.AddRequestHeader("Cookie", "session=secret")
		tx.ProcessRequestHeaders()
		tx.ProcessLogging()
		require.NoError(t, tx.Close())
	}

	t.Run("JSON is accepted and warns at load", func(t *testing.T) {
		f := installFakeEnvoyLog(t)
		waf, err := newWAFWithEnvoyWriter(t, "SecAuditLogFormat JSON", "SecAuditLogParts AHKZ")
		require.NoError(t, err)
		// The load warning goes to stderr, whatever log_to_envoy says: Init cannot reach the WAF's logger.
		// Test_LogToEnvoyBuildMessages in package waf checks its text there.
		f.mu.Lock()
		require.Empty(t, f.messages)
		f.mu.Unlock()

		request(t, waf)
		records := f.records(t)
		require.Len(t, records, 1)
		var record struct {
			Transaction struct {
				Request struct {
					URI string `json:"uri"`
				} `json:"request"`
			} `json:"transaction"`
			Messages []struct {
				Data struct {
					ID int `json:"id"`
				} `json:"data"`
			} `json:"messages"`
		}
		require.NoError(t, json.Unmarshal([]byte(records[0]), &record))
		require.Equal(t, "/?x=bad&q=%27%20or%201%3D1", record.Transaction.Request.URI)
		require.Len(t, record.Messages, 1)
		require.Equal(t, 1001, record.Messages[0].Data.ID)
	})

	t.Run("header parts give ids only", func(t *testing.T) {
		f := installFakeEnvoyLog(t)
		waf, err := newWAFWithEnvoyWriter(t, "SecAuditLogFormat JSON", "SecAuditLogParts ABKZ")
		require.NoError(t, err)
		request(t, waf)
		records := f.records(t)
		require.Len(t, records, 1)
		require.NotContains(t, records[0], "secret")
		ids := decodeIDsOnly(t, records[0])
		require.Equal(t, cutParts, ids.Cut)
		require.Equal(t, []int{1001}, ids.RuleIDs)
		require.NotEmpty(t, ids.TransactionID)
		require.NotContains(t, records[0], `"bytes"`)
	})

	t.Run("part H without K gives no rule ids", func(t *testing.T) {
		f := installFakeEnvoyLog(t)
		waf, err := newWAFWithEnvoyWriter(t, "SecAuditLogFormat JSON", "SecAuditLogParts ABHZ")
		require.NoError(t, err)
		request(t, waf)
		records := f.records(t)
		require.Len(t, records, 1)
		require.Empty(t, decodeIDsOnly(t, records[0]).RuleIDs)
	})

	// What the manifest says about the parts @coraza.conf ships with, and about its AHKZ example.
	newIncludeWAF := func(t *testing.T, parts string) *SharedWAF {
		t.Helper()
		directives := []string{
			"Include @coraza.conf", "SecRuleEngine On", "SecAuditEngine On", "SecAuditLogType envoy", parts, rule,
			"# " + t.Name(),
		}
		waf, err := GetOrCreateSharedWAFFromConfig(Config{Directives: strings.Join(directives, "\n")}, zap.NewNop())
		require.NoError(t, err)
		return waf
	}

	t.Run("@coraza.conf parts give ids only without rule ids", func(t *testing.T) {
		f := installFakeEnvoyLog(t)
		request(t, newIncludeWAF(t, ""))
		records := f.records(t)
		require.Len(t, records, 1)
		ids := decodeIDsOnly(t, records[0])
		require.Equal(t, cutParts, ids.Cut)
		require.Empty(t, ids.RuleIDs)
	})

	t.Run("@coraza.conf with parts AHKZ gives whole records with rule ids", func(t *testing.T) {
		f := installFakeEnvoyLog(t)
		request(t, newIncludeWAF(t, "SecAuditLogParts AHKZ"))
		records := f.records(t)
		require.Len(t, records, 1)
		require.NotContains(t, records[0], "secret")
		var record struct {
			Messages []struct {
				Data struct {
					ID int `json:"id"`
				} `json:"data"`
			} `json:"messages"`
		}
		require.NoError(t, json.Unmarshal([]byte(records[0]), &record))
		var ruleIDs []int
		for _, m := range record.Messages {
			ruleIDs = append(ruleIDs, m.Data.ID)
		}
		require.Contains(t, ruleIDs, 1001)
	})

	// What the manifest says whole records still carry.
	t.Run("whole records carry the query string and the matched data", func(t *testing.T) {
		f := installFakeEnvoyLog(t)
		waf, err := newWAFWithEnvoyWriter(t, "SecAuditLogFormat JSON", "SecAuditLogParts AHKZ",
			`SecRule REQUEST_HEADERS:Cookie "@contains session" "id:1002,phase:1,log,pass,logdata:'%{MATCHED_VAR}'"`)
		require.NoError(t, err)
		request(t, waf)
		records := f.records(t)
		require.Len(t, records, 1)
		require.Contains(t, records[0], "q=%27%20or%201%3D1", "the URI keeps its query string")
		require.Contains(t, records[0], "session=secret", "the rule's logdata, a header value")
	})

	t.Run("native format is refused", func(t *testing.T) {
		for _, format := range []string{"", "SecAuditLogFormat Native"} {
			_, err := newWAFWithEnvoyWriter(t, format)
			require.ErrorContains(t, err, "SecAuditLogType envoy needs a JSON SecAuditLogFormat")
		}
	})

	t.Run("OCSF and JsonLegacy are accepted", func(t *testing.T) {
		for _, format := range []string{"SecAuditLogFormat OCSF", "SecAuditLogFormat JsonLegacy"} {
			_, err := newWAFWithEnvoyWriter(t, format)
			require.NoError(t, err)
		}
	})
}
