// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package coraza

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	"github.com/corazawaf/coraza/v3/experimental/plugins"
	"github.com/corazawaf/coraza/v3/experimental/plugins/plugintypes"
	ctypes "github.com/corazawaf/coraza/v3/types"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

const (
	// auditLogTag starts every audit record line, so that readers can tell the records from Envoy's other lines.
	auditLogTag = "waf-audit "

	// maxAuditRecordBytes is the size of the longest formatted record that is logged whole; a longer one is logged
	// as ids only. Container runtimes commonly split log lines at 16 KiB (I have not measured this here); 15 KiB
	// leaves room for Envoy's line prefix and the tag.
	maxAuditRecordBytes = 15 * 1024

	cutParts = "parts"
	cutSize  = "size"
)

// sensitiveParts are the audit log parts that carry request or response headers, bodies or uploaded files. Envoy's
// log is read by more people than an audit log file, so a record with any of them is logged as ids only.
var sensitiveParts = map[ctypes.AuditLogPart]bool{
	ctypes.AuditLogPartRequestHeaders:              true, // B
	ctypes.AuditLogPartRequestBody:                 true, // C
	ctypes.AuditLogPartIntermediaryResponseHeaders: true, // D
	ctypes.AuditLogPartIntermediaryResponseBody:    true, // E
	ctypes.AuditLogPartResponseHeaders:             true, // F
	ctypes.AuditLogPartResponseBody:                true, // G
	ctypes.AuditLogPartRequestBodyAlternative:      true, // I
	ctypes.AuditLogPartUploadedFiles:               true, // J
}

func init() {
	plugins.RegisterAuditLogWriter("envoy", func() plugintypes.AuditLogWriter { return &envoyAuditWriter{} })
}

// envoyAuditWriter is the audit log writer selected by "SecAuditLogType envoy". It logs each record as one line of
// Envoy's application log, so that Envoy stays the only writer on its log stream. After Init it holds only the
// formatter, so Write is safe to call from every worker at once.
type envoyAuditWriter struct {
	formatter plugintypes.AuditLogFormatter
}

// auditIDsOnly is the line logged instead of a record that has a sensitive part or is too long.
type auditIDsOnly struct {
	TransactionID string `json:"transaction_id"`
	UnixTimestamp int64  `json:"unix_timestamp"`
	RuleIDs       []int  `json:"rule_ids"` // filled only when part K is enabled
	Bytes         int    `json:"bytes"`    // length of the formatted record
	Cut           string `json:"cut"`      // why the record was not logged: "parts" or "size"
}

func (w *envoyAuditWriter) Init(c plugintypes.AuditLogConfig) error {
	if c.Formatter == nil || !strings.HasPrefix(c.Formatter.MIME(), "application/json") {
		return errors.New("SecAuditLogType envoy needs a JSON SecAuditLogFormat (JSON, JsonLegacy or OCSF)")
	}
	w.formatter = c.Formatter
	// Coraza gives Init no way to reach the logger the WAF is built with, so this warning goes to stderr whatever
	// log_to_envoy says.
	logger.GetLogger().Warn("SecAuditLogType envoy logs audit records at info level on Envoy's dynamic_modules " +
		"logger; Envoy drops them unless that level is enabled, e.g. with --component-log-level dynamic_modules:info")
	return nil
}

func (w *envoyAuditWriter) Write(al plugintypes.AuditLog) error {
	if w.formatter == nil {
		return nil
	}
	record, err := w.formatter.Format(al)
	if err != nil || len(record) == 0 {
		return err
	}
	if cut := cutReason(al.Parts(), len(record)); cut != "" {
		if record, err = json.Marshal(idsOnly(al, len(record), cut)); err != nil {
			return err
		}
	}
	// One log call per record, at a fixed level.
	logger.LogLine(shared.LogLevelInfo, auditLogTag+string(record))
	return nil
}

func (w *envoyAuditWriter) Close() error { return nil }

// cutReason says why a record with these parts and this formatted length is logged as ids only, or "" when it is
// logged whole. The parts win when both hold.
func cutReason(parts ctypes.AuditLogParts, size int) string {
	for _, p := range parts {
		if sensitiveParts[p] {
			return cutParts
		}
	}
	if size > maxAuditRecordBytes {
		return cutSize
	}
	return ""
}

func idsOnly(al plugintypes.AuditLog, size int, cut string) auditIDsOnly {
	line := auditIDsOnly{RuleIDs: []int{}, Bytes: size, Cut: cut}
	if tx := al.Transaction(); tx != nil {
		line.TransactionID = tx.ID()
		line.UnixTimestamp = tx.UnixTimestamp()
	}
	seen := map[int]bool{}
	for _, m := range al.Messages() {
		// Coraza leaves the data of a message nil when part H is enabled without part K.
		d := m.Data()
		if v := reflect.ValueOf(d); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
			continue
		}
		if id := d.ID(); !seen[id] {
			seen[id] = true
			line.RuleIDs = append(line.RuleIDs, id)
		}
	}
	return line
}
