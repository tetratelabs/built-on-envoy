// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/coraza"
)

func TestValidationBuildTags(t *testing.T) {
	config := []byte(`{
		"directives": [
			"SecRuleEngine On",
			"SecRule ARGS \"@rx x\" \"id:100001,phase:1,deny\""
		]
	}`)

	require.NoError(t, waf.ValidateConfig(config, waf.ValidationOptions{}))
}

func TestValidationBuildTagsMissing(t *testing.T) {
	if os.Getenv("BOE_VALIDATION_TEST_MODE") != "missing" {
		t.Skip("requires missing build tags")
	}

	config := []byte(`{
		"directives": [
			"SecRuleEngine On",
			"SecRule ARGS \"@rx x\" \"id:100001,phase:1,deny\""
		]
	}`)

	require.ErrorIs(t, waf.ValidateConfig(config, waf.ValidationOptions{}), coraza.ErrValidationBuildTags)

	err := coraza.ValidateConfig(coraza.Config{Directives: "SecRuleEngine On"}, nil)
	require.ErrorIs(t, err, coraza.ErrValidationBuildTags)
}

func TestValidationMissingRuleID(t *testing.T) {
	config := []byte(`{
		"directives": [
			"SecRuleEngine On",
			"SecRule ARGS \"@rx x\" \"phase:1,deny\""
		]
	}`)

	err := waf.ValidateConfig(config, waf.ValidationOptions{})
	require.ErrorContains(t, err, "rule id is missing")
}
