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

	err := waf.ValidateConfig(
		config,
		waf.ValidationOptions{},
	)

	// The missing-tag test matrix explicitly requests
	// this mode. Normal Composer tests require validation
	// to succeed.
	if os.Getenv("BOE_VALIDATION_TEST_MODE") == "missing" {
		require.ErrorIs(
			t,
			err,
			coraza.ErrValidationBuildTags,
		)

		// The lower-level standalone API must also
		// enforce the build-tag requirements.
		require.ErrorIs(
			t,
			coraza.ValidateConfig(
				coraza.Config{
					Directives: "SecRuleEngine On",
				},
				nil,
			),
			coraza.ErrValidationBuildTags,
		)

		return
	}

	require.NoError(t, err)
}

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

	require.ErrorContains(t, err, "rule id is missing")
}
