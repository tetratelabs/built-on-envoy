// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package waf

import (
	"io/fs"

	"go.uber.org/zap"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/coraza"
)

// ValidationOptions configures standalone WAF configuration validation.
type ValidationOptions struct {
	// UserFS supplies additional include and operator data files. Embedded and
	// local files retain their normal precedence. This is not a sandbox.
	UserFS fs.FS

	// Logger receives configuration-loading diagnostics. Nil disables these logs.
	Logger *zap.Logger
}

// ValidateConfig validates a JSON WAF configuration using the same parser and
// WAF construction code as the Envoy filter, without creating a filter handle.
//
// It validates a concrete configuration, as supplied to a per-route filter,
// rather than the empty filter configuration used to enable route overrides.
//
// Consumers must build their applications with the same Coraza build tags
// used by Composer:
//
//   - coraza.rule.case_sensitive_args_keys
//   - coraza.rule.no_regex_multiline
//   - coraza.rule.mandatory_rule_id_check
//
// Validation returns an error if any of these build tags are missing.
// See Composer's Makefile.common for the runtime build configuration.
//
// It does not process HTTP traffic or validate Envoy-specific metric creation.
// Configuration loading may access files or have other side effects; callers
// must isolate untrusted configurations and enforce their own resource limits.
//
//nolint:ffideadcode // Public API intended for external validation consumers.
func ValidateConfig(data []byte, options ValidationOptions) error {
	l := options.Logger
	if l == nil {
		l = zap.NewNop()
	}

	cfg, err := parseConfig(data, l)
	if err != nil {
		return err
	}

	cfg.engine.UserFS = options.UserFS

	return coraza.ValidateConfig(cfg.engine, l)
}
