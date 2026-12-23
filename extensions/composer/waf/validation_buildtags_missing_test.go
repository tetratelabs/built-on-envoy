// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build !coraza.rule.case_sensitive_args_keys || !coraza.rule.no_regex_multiline || !coraza.rule.mandatory_rule_id_check

package waf_test

import (
	"errors"
	"testing"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/coraza"
)

// TestValidationMissingBuildTags verifies that an incorrectly
// built external consumer cannot receive a successful
// configuration validation result.
func TestValidationMissingBuildTags(t *testing.T) {
	config := []byte(`{
		"directives": [
			"SecRuleEngine On"
		]
	}`)

	err := waf.ValidateConfig(
		config,
		waf.ValidationOptions{},
	)

	if !errors.Is(err, coraza.ErrValidationBuildTags) {
		t.Fatalf(
			"expected missing build tags error, got %v",
			err,
		)
	}
}

// TestCorazaValidationMissingBuildTags verifies that consumers
// cannot bypass the guard by calling the lower-level
// standalone validation function directly.
func TestCorazaValidationMissingBuildTags(t *testing.T) {
	err := coraza.ValidateConfig(
		coraza.Config{
			Directives: "SecRuleEngine On",
		},
		nil,
	)

	if !errors.Is(err, coraza.ErrValidationBuildTags) {
		t.Fatalf(
			"expected missing build tags error, got %v",
			err,
		)
	}
}
