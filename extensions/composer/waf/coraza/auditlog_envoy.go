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
	RuleIDs       []int  `json:"rule_ids"`        // filled only when part K is enabled
	Bytes         int    `json:"bytes,omitempty"` // length of the formatted record, set only when it is cut for its size
	Cut           string `json:"cut"`             // why the record was not logged: "parts" or "size"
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
	// The parts first: a record cut for them is never formatted.
	if hasSensitivePart(al.Parts()) {
		return logIDsOnly(al, 0, cutParts)
	}
	record, err := w.formatter.Format(al)
	if err != nil || len(record) == 0 {
		return err
	}
	if len(record) > maxAuditRecordBytes {
		return logIDsOnly(al, len(record), cutSize)
	}
	logLine(record)
	return nil
}

// logLine logs a record or an ids-only line: one log call per record, at a fixed level.
func logLine(line []byte) {
	logger.LogLine(shared.LogLevelInfo, auditLogTag+string(line))
}

// logIDsOnly logs the ids-only line of al instead of its record, of size bytes when it is cut for its size.
func logIDsOnly(al plugintypes.AuditLog, size int, cut string) error {
	line, err := json.Marshal(idsOnly(al, size, cut))
	if err != nil {
		return err
	}
	logLine(line)
	return nil
}

func (w *envoyAuditWriter) Close() error { return nil }

// hasSensitivePart says whether parts include one of sensitiveParts: a record with such parts is logged as ids only.
func hasSensitivePart(parts ctypes.AuditLogParts) bool {
	for _, p := range parts {
		if sensitiveParts[p] {
			return true
		}
	}
	return false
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
