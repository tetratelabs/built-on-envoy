// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf_test

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf"
)

func TestValidateConfig(t *testing.T) {
	for _, tc := range []struct {
		name, config, wantError string
	}{
		{
			"valid",
			`{"directives":["Include @coraza.conf","SecRuleEngine On"]}`,
			"",
		},
		{
			"invalid JSON",
			`{`,
			"failed to unmarshal config",
		},
		{
			"invalid mode",
			`{"mode":"BOGUS"}`,
			"invalid mode",
		},
		{
			"invalid metrics",
			`{"metrics":{"unknown":true}}`,
			"invalid metrics",
		},
		{
			"invalid metadata",
			`{"metadata":{"matched_rules":"true"}}`,
			"invalid metadata",
		},
		{
			"invalid log_to_envoy",
			`{"log_to_envoy":"true"}`,
			"failed to unmarshal config",
		},
		{
			"invalid CRS",
			`{"crs_version":"bogus"}`,
			"unsupported crs_version",
		},
		{
			"invalid directive",
			`{"directives":["SecNoSuchDirective On"]}`,
			"failed to create WAF from directives",
		},
		{
			"custom include",
			`{"directives":["Include /boe-validation-test/custom.conf"]}`,
			"",
		},
		{
			"LTS",
			`{"crs_version":"lts","directives":["Include @coraza.conf","Include @crs-setup.conf","Include @owasp_crs/*.conf"]}`,
			"",
		},
		{
			"latest",
			`{"crs_version":"latest","directives":["Include @coraza.conf","Include @crs-setup.conf","Include @owasp_crs/*.conf"]}`,
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := waf.ValidateConfig(
				[]byte(tc.config),
				waf.ValidationOptions{
					UserFS: fstest.MapFS{
						"boe-validation-test/custom.conf": {
							Data: []byte("SecRuleEngine On\n"),
						},
					},
				},
			)

			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
