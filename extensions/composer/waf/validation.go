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
	// UserFS supplies additional include and operator data files.
	// Embedded and local files retain their normal precedence.
	// This is not a sandbox.
	UserFS fs.FS

	// Logger receives configuration-loading diagnostics.
	// Nil disables these logs.
	Logger *zap.Logger
}

// ValidateConfig validates a JSON WAF configuration using the same parser and
// WAF construction code as the Envoy filter, without creating a filter handle.
//
// It validates a concrete configuration, as supplied to a per-route filter,
// rather than the empty filter configuration used to enable route overrides.
//
// Consumers must use the shared build tags in Makefile.common for this
// Composer version. After successful parsing, missing tags cause
// coraza.ErrValidationBuildTags.
//
// It does not process HTTP traffic or validate Envoy-specific metric creation.
// Configuration loading may access files or have other side effects; callers
// must isolate untrusted configurations and enforce their own resource limits.
//
//nolint:ffideadcode // Public standalone validation API.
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
