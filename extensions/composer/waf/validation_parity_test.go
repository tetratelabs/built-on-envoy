// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build coraza.rule.case_sensitive_args_keys && coraza.rule.no_regex_multiline && coraza.rule.mandatory_rule_id_check

package waf

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidationPerRouteParity(t *testing.T) {
	factory := &wafPluginConfigFactory{}
	for _, data := range []string{
		`{"directives":["SecRuleEngine On"]}`,
		`{"mode":"BOGUS"}`,
		`{"metrics":{"unknown":true}}`,
		`{"metadata":{"matched_rules":"true"}}`,
		`{"crs_version":"bogus"}`,
		`{"directives":["SecNoSuchDirective On"]}`,
	} {
		t.Run(data, func(t *testing.T) {
			_, runtimeErr := factory.CreatePerRoute([]byte(data))
			validationErr := ValidateConfig([]byte(data), ValidationOptions{})
			if runtimeErr == nil {
				require.NoError(t, validationErr)
			} else {
				require.EqualError(t, validationErr, runtimeErr.Error())
			}
		})
	}
}
