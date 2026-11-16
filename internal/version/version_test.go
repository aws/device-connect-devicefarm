// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package version

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGivenEmbeddedVersionFileWhenReadThenIsATrimmedSemanticVersionWithLeadingV(t *testing.T) {
	// Release tooling derives file names and the tag from this shape.
	got := String()

	assert.Regexp(t, `^v[0-9]+\.[0-9]+\.[0-9]+$`, got)
	onDisk, err := os.ReadFile("VERSION")
	require.NoError(t, err)
	assert.Equal(t, got+"\n", string(onDisk), "VERSION is one line plus LF")
}

func TestGivenVersionTextsWhenTheMajorIsReadThenOnlyAvXYZShapeParses(t *testing.T) {
	cases := []struct {
		text   string
		major  int
		parsed bool
	}{
		{"v1.0.0", 1, true},
		{"v12.3.4", 12, true},
		{"v2.0.0-rc1", 2, true},
		{"1.0.0", 0, false},
		{"v1.0", 0, false},
		{"v1", 0, false},
		{"version 1.0.41", 0, false},
		{"", 0, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.text, func(t *testing.T) {
			major, parsed := Major(testCase.text)

			assert.Equal(t, testCase.parsed, parsed)
			assert.Equal(t, testCase.major, major)
		})
	}
}
