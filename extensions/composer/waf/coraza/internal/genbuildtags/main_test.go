// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"go/build/constraint"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTags(t *testing.T) {
	for _, input := range []string{
		"",
		"a,a",
		"a-b",
	} {
		if _, err := parseTags(input); err == nil {
			t.Fatalf("expected error for %q", input)
		}
	}

	tags, err := parseTags("a,b c")

	if err != nil || strings.Join(tags, ",") != "a,b,c" {
		t.Fatalf(
			"unexpected tags: %v, %v",
			tags,
			err,
		)
	}
}

func TestGenerateFiles(t *testing.T) {
	tags := []string{"a", "b", "c"}

	files, err := generateFiles(tags)
	if err != nil {
		t.Fatal(err)
	}

	if len(files) != 2 {
		t.Fatal("expected two files")
	}

	for i, file := range files {
		source := string(file.content)

		// Ensure the licence header appears first and
		// is not duplicated.
		if !strings.HasPrefix(source, license) {
			t.Fatalf(
				"%s: expected licence header at the beginning",
				file.name,
			)
		}

		if strings.Count(source, license) != 1 {
			t.Fatalf(
				"%s: expected exactly one licence header",
				file.name,
			)
		}

		// Locate the build constraint rather than
		// assuming it appears on the first line.
		var buildLine string

		for _, line := range strings.Split(source, "\n") {
			if strings.HasPrefix(line, "//go:build ") {
				buildLine = line
				break
			}
		}

		if buildLine == "" {
			t.Fatalf(
				"%s: missing build constraint",
				file.name,
			)
		}

		expr, err := constraint.Parse(buildLine)
		if err != nil {
			t.Fatal(err)
		}

		// Exercise every combination of the three
		// synthetic build tags.
		for mask := 0; mask < 8; mask++ {
			enabled := map[string]bool{}

			for j, tag := range tags {
				enabled[tag] = mask&(1<<j) != 0
			}

			want := (mask == 7) == (i == 0)

			if expr.Eval(func(tag string) bool {
				return enabled[tag]
			}) != want {
				t.Fatalf(
					"incorrect constraint: %s, mask %d",
					file.name,
					mask,
				)
			}
		}
	}
}

func TestWriteOrCheck(t *testing.T) {
	path := filepath.Join(
		t.TempDir(),
		"generated.go",
	)

	original := []byte("original")

	if err := writeOrCheck(
		path,
		original,
		false,
	); err != nil {
		t.Fatal(err)
	}

	if err := writeOrCheck(
		path,
		[]byte("changed"),
		true,
	); err == nil {
		t.Fatal("expected stale file error")
	}

	// Checking a stale file must not modify it.
	if err := writeOrCheck(
		path,
		original,
		true,
	); err != nil {
		t.Fatal(err)
	}
}
