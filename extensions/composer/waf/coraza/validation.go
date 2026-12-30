// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package coraza

import (
	"errors"
	"fmt"

	"github.com/corazawaf/coraza/v3/experimental"
	"go.uber.org/zap"
)

//go:generate go run ./internal/genbuildtags

// ErrValidationBuildTags indicates an incorrectly built standalone validator.
var ErrValidationBuildTags = errors.New(
	"standalone WAF validation requires the following Coraza build tags: " + validationRequiredBuildTags,
)

// ValidateConfig builds a WAF without retaining it in the runtime cache.
// The supplied logger is used regardless of the runtime log_to_envoy setting.
// Configuration loading is not sandboxed.
//
//nolint:ffideadcode // Public standalone validation API.
func ValidateConfig(cfg Config, l *zap.Logger) error {
	if !validationBuildTagsPresent {
		return ErrValidationBuildTags
	}

	if l == nil {
		l = zap.NewNop()
	}

	crs, err := lookupCRSBundle(cfg.CRSVersion)
	if err != nil {
		return err
	}

	root := configurationFS(crs, cfg.UserFS)

	// A validation-only WAF must not share a runtime WAF or its logger.
	w, err := newWAF(cfg.Directives, l, root)
	if err != nil {
		return fmt.Errorf("failed to create WAF from directives: %w", err)
	}

	if closer, ok := w.(experimental.WAFCloser); ok {
		if err := closer.Close(); err != nil {
			return fmt.Errorf("failed to close validation WAF: %w", err)
		}
	}

	return nil
}
