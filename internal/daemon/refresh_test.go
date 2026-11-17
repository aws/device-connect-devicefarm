// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/aws/device-connect-devicefarm/internal/bridge"
	"github.com/aws/device-connect-devicefarm/internal/config"
	"github.com/aws/device-connect-devicefarm/internal/session"
)

// errConnectionReset is a lookup failure detachReason does not classify, so a tick holds on it.
var errConnectionReset = errors.New("connection reset")

// endedSessionReason is the detach reason of a lookup that finds arn:1 COMPLETED.
const endedSessionReason = "remote access session arn:1 has ended (COMPLETED); start a new remote access session, " +
	"then run 'devicefarm-connect device add --session-arn <new ARN>'"

// holdWarning is the one Warn line a tick writes when it starts to hold.
const holdWarning = "could not renew the session endpoint; keeping the device and retrying"

// refreshSuite exercises the daemon's single-tick endpoint refresh. SetupTest
// builds a fake remote-access client and a DaemonManager wired to it; each test
// arranges the attached device and the client's next return, then calls
// refreshEndpointOnce directly (no ticker) and asserts the device state. A hold test
// builds its own manager over a wrapped client and shrinks lookupRetryDelay.
type refreshSuite struct {
	suite.Suite
	client *fakeRemoteAccessClient
	mgr    *DaemonManager
	device *bridge.ActiveDevice
}

func (s *refreshSuite) SetupTest() {
	s.client = newFakeClient(testEndpoint, "Pixel 10 (OS 17)")
	s.mgr = newTestManagerWithClient(s.T(), config.Default(), s.client)
	s.device = bridge.NewActiveDevice()
	s.device.Set(bridge.DeviceInfo{ARN: "arn:1", Endpoint: testEndpoint, Label: "Pixel 10 (OS 17)"})
}

func TestRefreshSuite(t *testing.T) {
	suite.Run(t, new(refreshSuite))
}

// shortLookupRetryDelay sets lookupRetryDelay for one test.
func shortLookupRetryDelay(t *testing.T, delay time.Duration) {
	t.Helper()
	previous := lookupRetryDelay
	lookupRetryDelay = delay
	t.Cleanup(func() { lookupRetryDelay = previous })
}

// debugTextHandler writes every log level into logs.
func debugTextHandler(logs *lockedBuffer) slog.Handler {
	return slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})
}

func (s *refreshSuite) TestAttachedDeviceRefreshedUpdatesEndpointInPlace() {
	s.client.set(testEndpointRenewed, nil)

	refreshed := s.mgr.refreshEndpointOnce(context.Background(), s.device)

	s.Require().True(refreshed, "an attached device must be refreshed")
	current, present := s.device.Current()
	s.Require().True(present, "the device must stay attached across a successful refresh")
	s.Equal(testEndpointRenewed, current.Endpoint, "the renewed endpoint must replace the old one")
	s.Equal("arn:1", current.ARN)
}

func (s *refreshSuite) TestNoDeviceAttachedRefreshIsNoOpAndDoesNotResolve() {
	s.device.Clear()

	refreshed := s.mgr.refreshEndpointOnce(context.Background(), s.device)

	s.False(refreshed, "with no device attached there is nothing to refresh")
	s.Empty(s.client.resolvedARNs(), "no device means no AWS call")
}

func (s *refreshSuite) TestClassifiedFailureRefreshDetachesAtOnceWithTheVerdictsReason() {
	s.client.set("", &session.SessionEndedError{SessionARN: "arn:1", Status: "COMPLETED"})

	refreshed := s.mgr.refreshEndpointOnce(context.Background(), s.device)

	s.False(refreshed)
	_, present := s.device.Current()
	s.False(present, "a session that has ended must be detached")
	last, detached := s.device.LastDetach()
	s.Require().True(detached, "the tick records why it detached")
	s.Equal(endedSessionReason, last.Reason)
	s.Len(s.client.resolvedARNs(), 1, "a classified failure is not retried")
}

func (s *refreshSuite) TestTransientFailuresThenSuccessRefreshRenewsTheEndpointAndKeepsTheDevice() {
	shortLookupRetryDelay(s.T(), 20*time.Millisecond)
	s.client.set(testEndpointRenewed, nil)
	failing := &failFirstLookups{inner: s.client, failures: 2, err: errConnectionReset}
	logs := &lockedBuffer{}
	mgr := newTestManagerLogging(s.T(), config.Default(), failing, debugTextHandler(logs))

	refreshed := mgr.refreshEndpointOnce(context.Background(), s.device)

	s.Require().True(refreshed, "a lookup that succeeds inside the hold refreshes the device")
	current, present := s.device.Current()
	s.Require().True(present, "the device must stay attached through transient failures")
	s.Equal(testEndpointRenewed, current.Endpoint)
	s.Equal(3, failing.callCount(), "two failed lookups, then the one that succeeded")
	s.Equal(1, strings.Count(logs.String(), holdWarning), "the hold is warned about once")
	s.Equal(1, strings.Count(logs.String(), "session endpoint renewed after failed lookups"))
	s.Contains(logs.String(), "failures=2")
}

func (s *refreshSuite) TestTransientFailuresOutlastTheHoldRefreshDetachesWithTheLookupFailedReason() {
	shortLookupRetryDelay(s.T(), 20*time.Millisecond)
	cfg := config.Default()
	cfg.ReconnectHold = 300 * time.Millisecond
	s.client.set("", errConnectionReset)
	logs := &lockedBuffer{}
	mgr := newTestManagerLogging(s.T(), cfg, s.client, debugTextHandler(logs))

	refreshed := mgr.refreshEndpointOnce(context.Background(), s.device)

	s.False(refreshed)
	_, present := s.device.Current()
	s.False(present, "a session that stays unresolvable past the hold must be detached")
	last, detached := s.device.LastDetach()
	s.Require().True(detached, "the tick records why it detached")
	s.Equal("the bridge could not look up remote access session arn:1: connection reset; "+
		"run 'devicefarm-connect device add --session-arn arn:1' to attach it again", last.Reason)
	s.GreaterOrEqual(len(s.client.resolvedARNs()), 2, "the hold retries the lookup")
	s.Contains(logs.String(), "session refresh failed; detached device")
}

func (s *refreshSuite) TestTransientFailureThenClassifiedFailureRefreshDetachesWithTheClassifiedReason() {
	shortLookupRetryDelay(s.T(), 20*time.Millisecond)
	s.client.set("", &session.SessionEndedError{SessionARN: "arn:1", Status: "COMPLETED"})
	failing := &failFirstLookups{inner: s.client, failures: 1, err: errConnectionReset}
	mgr := newTestManagerWithClient(s.T(), config.Default(), failing)

	refreshed := mgr.refreshEndpointOnce(context.Background(), s.device)

	s.False(refreshed)
	last, detached := s.device.LastDetach()
	s.Require().True(detached, "a classified failure ends the hold with a detach")
	s.Equal(endedSessionReason, last.Reason)
	s.Equal(2, failing.callCount())
}

func (s *refreshSuite) TestLookupSlowerThanTheAttachBoundButInsideTheRefreshBoundRefreshesTheEndpoint() {
	// The tick uses the renew margin, not the attach bound, so throttled retries still renew
	// the endpoint. The refresh bound stays far off: the fake's answer must win every time.
	shrinkLookupBounds(s.T(), 50*time.Millisecond, time.Minute)
	s.device.Set(bridge.DeviceInfo{ARN: "arn:1", Endpoint: testEndpoint, Label: "Pixel 10 (OS 17)"})
	s.client.set(testEndpointRenewed, nil)
	s.client.delayAnswersBy(200 * time.Millisecond)

	refreshed := s.mgr.refreshEndpointOnce(context.Background(), s.device)

	s.Require().True(refreshed, "a lookup past the attach bound but inside the refresh bound must refresh")
	current, present := s.device.Current()
	s.Require().True(present)
	s.Equal(testEndpointRenewed, current.Endpoint)
}

func (s *refreshSuite) TestContextCancelledRefreshFailsDeviceKept() {
	s.client.set("", errors.New("context canceled"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	refreshed := s.mgr.refreshEndpointOnce(ctx, s.device)

	s.False(refreshed)
	_, present := s.device.Current()
	s.True(present, "a cancelled context is daemon shutdown, not a dead session; the device must be kept")
}

func (s *refreshSuite) TestContextCancelledDuringTheHoldRefreshReturnsPromptlyAndKeepsTheDevice() {
	s.client.set("", errConnectionReset)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refreshed := make(chan bool, 1)
	go func() { refreshed <- s.mgr.refreshEndpointOnce(ctx, s.device) }()
	s.Require().Eventually(func() bool { return len(s.client.resolvedARNs()) == 1 }, testTimeout, testPollInterval,
		"the first lookup must fail before the cancel lands in the retry sleep")

	cancel()

	select {
	case result := <-refreshed:
		s.False(result)
	case <-time.After(time.Second):
		s.Fail("the cancel must end the retry sleep at once")
	}
	_, present := s.device.Current()
	s.True(present, "a cancelled context is daemon shutdown, not a dead session; the device must be kept")
	_, detached := s.device.LastDetach()
	s.False(detached)
	s.Len(s.client.resolvedARNs(), 1, "no lookup after the cancel")
}

func (s *refreshSuite) TestAttachmentChangedDuringTheHoldRefreshStopsWithoutADetachOrAnotherLookup() {
	tests := []struct {
		name   string
		change func()
	}{
		{name: "the device is removed", change: func() { s.device.Clear() }},
		{name: "another device replaces it", change: func() {
			s.device.Clear()
			s.device.Set(bridge.DeviceInfo{ARN: "arn:2", Endpoint: testEndpoint, Label: "Pixel 9 (OS 16)"})
		}},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.SetupTest()
			shortLookupRetryDelay(s.T(), 20*time.Millisecond)
			failing := &failFirstLookups{inner: s.client, failures: 1, err: errConnectionReset}
			// The hook runs before each lookup; the only lookup fails and leaves the attachment changed.
			changing := &attachDuringResolve{inner: failing, attach: tc.change}
			mgr := newTestManagerWithClient(s.T(), config.Default(), changing)

			refreshed := mgr.refreshEndpointOnce(context.Background(), s.device)

			s.False(refreshed)
			_, detached := s.device.LastDetach()
			s.False(detached, "a change under the hold is not the tick's detach")
			s.Equal(1, failing.callCount(), "a changed attachment gets no more lookups")
		})
	}
}

func (s *refreshSuite) TestHungLookupsRefreshDetachesNoLaterThanTheHold() {
	// Every lookup runs until something cuts it. The tick must end with the hold either way: when
	// the refresh bound is the shorter one, and when the hold is. The attach bound stays far off.
	tests := []struct {
		name          string
		lookupTimeout time.Duration
		minimumCalls  int
		holdWarnings  int
	}{
		{name: "lookups time out inside the hold", lookupTimeout: 100 * time.Millisecond, minimumCalls: 2, holdWarnings: 1},
		// No retry fits, so no Warn says the tick retries.
		{name: "the first lookup outlasts the hold", lookupTimeout: 10 * time.Second, minimumCalls: 1, holdWarnings: 0},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.SetupTest()
			shortLookupRetryDelay(s.T(), 20*time.Millisecond)
			shrinkLookupBounds(s.T(), time.Minute, tc.lookupTimeout)
			cfg := config.Default()
			cfg.ReconnectHold = 400 * time.Millisecond
			hanging := &hangingLookups{}
			logs := &lockedBuffer{}
			mgr := newTestManagerLogging(s.T(), cfg, hanging, debugTextHandler(logs))
			started := time.Now()

			refreshed := mgr.refreshEndpointOnce(context.Background(), s.device)

			s.False(refreshed)
			s.LessOrEqual(time.Since(started), cfg.ReconnectHold+time.Second, "the tick must end with the hold")
			s.GreaterOrEqual(hanging.callCount(), tc.minimumCalls)
			s.Equal(tc.holdWarnings, strings.Count(logs.String(), holdWarning))
			last, detached := s.device.LastDetach()
			s.Require().True(detached)
			s.Contains(last.Reason, "deadline exceeded")
		})
	}
}
