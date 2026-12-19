// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package logger

import (
	"bytes"
	"testing"

	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"
	"github.com/stretchr/testify/require"
)

func TestLogLine_PercentRoundTrip(t *testing.T) {
	f := installFake(t)
	var out bytes.Buffer
	prev := lineFallback
	lineFallback = &out
	t.Cleanup(func() { lineFallback = prev })
	const line = `waf-audit {"uri":"/?q=%27%20or%201%3D1"}`
	LogLine(shared.LogLevelInfo, line)

	calls := f.get()
	require.Len(t, calls, 1)
	require.Equal(t, shared.LogLevelInfo, calls[0].level)
	require.Equal(t, "%s", calls[0].format)
	require.Equal(t, line, calls[0].message)
	require.Empty(t, out.String(), "nothing goes to stderr once Envoy's log is installed")
}

func TestLogLine_BeforeInstall(t *testing.T) {
	UseEnvoyLog(nil)
	var out bytes.Buffer
	prev := lineFallback
	lineFallback = &out
	t.Cleanup(func() { lineFallback = prev })
	LogLine(shared.LogLevelInfo, "a %27 line")
	require.Equal(t, "a %27 line\n", out.String())
}
