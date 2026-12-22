// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build coraza.rule.case_sensitive_args_keys && coraza.rule.no_regex_multiline && coraza.rule.mandatory_rule_id_check

package waf_test

import (
	"errors"
	"testing"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/coraza"
)

// TestValidationRequiredBuildTags verifies that standalone
// validation can proceed when all required build tags are present.
func TestValidationRequiredBuildTags(t *testing.T) {
	config := []byte(`{
		"directives": [
			"SecRuleEngine On",
			"SecRule ARGS \"@rx x\" \"id:100001,phase:1,deny\""
		]
	}`)

	if err := waf.ValidateConfig(
		config,
		waf.ValidationOptions{},
	); err != nil {
		t.Fatalf("expected valid configuration: %v", err)
	}
}

// TestValidationMissingRuleID covers the configuration-loading
// difference identified during review of PR #798.
//
// Composer requires rule IDs, so standalone validation must
// reject the same rule when built with Composer's build tags.
func TestValidationMissingRuleID(t *testing.T) {
	config := []byte(`{
		"directives": [
			"SecRuleEngine On",
			"SecRule ARGS \"@rx x\" \"phase:1,deny\""
		]
	}`)

	err := waf.ValidateConfig(
		config,
		waf.ValidationOptions{},
	)

	if err == nil {
		t.Fatal("expected rule without an ID to be rejected")
	}

	// Confirm that compilation was attempted and that the
	// failure was not caused by missing build tags.
	if errors.Is(err, coraza.ErrValidationBuildTags) {
		t.Fatalf("unexpected build configuration error: %v", err)
	}

	t.Logf("Rule rejected: %v", err)
}
