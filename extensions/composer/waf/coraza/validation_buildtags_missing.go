// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build !coraza.rule.case_sensitive_args_keys || !coraza.rule.no_regex_multiline || !coraza.rule.mandatory_rule_id_check

package coraza

// validationBuildTagsPresent is false when any of the
// Coraza build tags required by Composer are missing.
const validationBuildTagsPresent = false
