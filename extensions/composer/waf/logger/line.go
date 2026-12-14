// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package logger

import (
	"fmt"
	"io"
	"os"

	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
)

// lineFallback is where LogLine writes before UseEnvoyLog has installed a handle.
var lineFallback io.Writer = os.Stderr

// LogLine logs line as it is, with one Envoy log call at level, and writes it to stderr as one line before
// UseEnvoyLog has installed a handle. Envoy drops it when level is not enabled for its dynamic_modules logger.
func LogLine(level shared.LogLevel, line string) {
	if sink := envoyLog.Load(); sink != nil {
		// The SDK formats the message with fmt.Sprintf: the line goes as an argument, never as the format.
		sink.Log(level, "%s", line)
		return
	}
	_, _ = fmt.Fprintln(lineFallback, line)
}
