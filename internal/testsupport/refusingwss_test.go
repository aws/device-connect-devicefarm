// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package testsupport

import (
	"crypto/tls"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGivenARefusingEndpointWhenRequestedThenItAnswersTheStatusAndTheJsonBodyAndCountsTheRequest(t *testing.T) {
	refusing := NewRefusingWSS(t, http.StatusBadRequest, "SomeCode", `a "quoted" message`)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: TestRoots()}}}
	t.Cleanup(client.CloseIdleConnections)

	response, err := client.Get("https://" + strings.TrimPrefix(refusing.URL, "wss://"))

	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
	assert.JSONEq(t, `{"error":"SomeCode","message":"a \"quoted\" message"}`, string(body))
	assert.Equal(t, 1, refusing.Requests())
}
