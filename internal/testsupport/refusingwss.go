// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package testsupport

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// RefusingWSS answers every request as the service answers a refused upgrade: a status and the
// JSON body {"error":"<code>","message":"<text>"}. Its loopback leaf chains to TestRoots.
type RefusingWSS struct {
	URL string

	requests atomic.Int32
}

// NewRefusingWSS starts the refusing endpoint, torn down via t.Cleanup.
func NewRefusingWSS(t *testing.T, status int, errorCode, message string) *RefusingWSS {
	t.Helper()
	// A string map always encodes.
	body, _ := json.Marshal(map[string]string{"error": errorCode, "message": message})
	refusing := &RefusingWSS{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		refusing.requests.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = writer.Write(body)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{loadAuthority().loopbackLeaf}}
	server.StartTLS()
	t.Cleanup(server.Close)
	refusing.URL = fmt.Sprintf("wss://%s/adb", server.Listener.Addr())
	return refusing
}

// Requests returns how many requests were refused. One client dial is two: the upgrade, then the
// plain request that reads its answer.
func (refusing *RefusingWSS) Requests() int {
	return int(refusing.requests.Load())
}
