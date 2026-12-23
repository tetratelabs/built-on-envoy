// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build coraza.rule.case_sensitive_args_keys && coraza.rule.no_regex_multiline && coraza.rule.mandatory_rule_id_check

package coraza

// validationBuildTagsPresent indicates that Coraza was built
// with all build tags required by Composer.
const validationBuildTagsPresent = true
