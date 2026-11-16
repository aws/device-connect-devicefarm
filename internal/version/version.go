// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

// Package version holds the release version embedded from the VERSION file.
package version

import (
	_ "embed"
	"regexp"
	"strconv"
	"strings"
)

//go:embed VERSION
var raw string

// semanticVersion captures the X of vX.Y.Z; a suffix, as in v1.2.3-rc1, passes.
var semanticVersion = regexp.MustCompile(`^v(\d+)\.\d+\.\d+`)

// String returns the embedded version, vX.Y.Z, with the file's line ending trimmed.
func String() string {
	return strings.TrimSpace(raw)
}

// Major returns the X of a vX.Y.Z text; false for another shape.
func Major(text string) (int, bool) {
	match := semanticVersion.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	major, err := strconv.Atoi(match[1])
	return major, err == nil
}
