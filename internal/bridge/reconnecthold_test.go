// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/device-connect-devicefarm/internal/testsupport"
)

// Tests of the reactive hold: a websocket dies in steady state. Teardown-first checks on the same
// path are in adbconn_test.go.

// pumpReceives reads conn as the inbound pump does and sends back each result, the ending error
// included.
func pumpReceives(conn *adbConn) <-chan receivedMessage {
	results := make(chan receivedMessage, 8)
	go func() {
		for {
			message, err := conn.Receive()
			results <- receivedMessage{message: message, err: err}
			if err != nil {
				return
			}
		}
	}()
	return results
}

// roomyHoldPolicy is fastPolicy with a hold a loaded machine cannot outlast. Its tests return at
// the resume, so the length costs nothing.
func roomyHoldPolicy() WSRefreshPolicy {
	policy := fastPolicy()
	policy.ReconnectHold = 10 * time.Second
	return policy
}

// refusingListener accepts and closes every TCP connection at once, so a websocket dial fails
// fast. It counts them. t.Cleanup closes it.
func refusingListener(t *testing.T) (address string, refused *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	refused = &atomic.Int32{}
	go func() {
		for {
			accepted, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			accepted.Close()
			refused.Add(1)
		}
	}()
	return listener.Addr().String(), refused
}

func TestGivenRepeatedTransientDropsWhenResumingThenTheHoldRidesThemOutAndResumesOnce(t *testing.T) {
	// Each drop closes the websocket with no control frame and keeps the session, as a host that
	// lost the connection does. A hold that quits early loses a live session.
	mock := testsupport.NewSessionMockWSS(t, testsupport.SessionMockConfig{DropFirstReattaches: 4})
	logs := &lockedBuffer{}
	conn := newTestAdbConnOnRoute(t, mock.URL, roomyHoldPolicy(), RouteAdb,
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	handshake(t, conn)
	sessionUUID := conn.sessionUUID()
	currentSocket(conn).Close()
	received := pumpReceives(conn)

	// Send waits on the seam for the hold's outcome, so a nil return means the session resumed.
	request := []byte("000chost:devices")
	require.NoError(t, conn.Send(request), "the connection never became writable again")

	result := await(t, received, "the echo on the resumed session")
	require.NoError(t, result.err)
	assert.Equal(t, request, result.message)
	assert.Equal(t, sessionUUID, conn.sessionUUID(), "the hold must resume the SAME session")
	assert.Equal(t, 1, mock.SessionsOpened(), "resuming must not mint a new session")
	assert.Equal(t, 5, mock.Reattaches(), "every dropped attempt plus the one that succeeded")
	assert.Equal(t, 1, strings.Count(logs.String(), "holding the adb connection open"),
		"the hold warns once when it begins, not once per attempt")
	assert.Equal(t, 1, strings.Count(logs.String(), "resumed the adb session"))
	assert.Contains(t, logs.String(), "attempts=5", "the outcome names how many attempts it took")
}

func TestGivenAnEndpointDownAtFirstWhenResumingThenTheHoldDialsUntilItIsBackAndResumes(t *testing.T) {
	mock := testsupport.NewSessionEchoWSS(t)
	conn := newTestAdbConn(t, mock.URL, roomyHoldPolicy())
	handshake(t, conn)
	sessionUUID := conn.sessionUUID()
	downAddress, refusedDials := refusingListener(t)
	redirect(t, conn, fmt.Sprintf("wss://%s/adb", downAddress))
	currentSocket(conn).Close()
	received := pumpReceives(conn)
	// Several dials fail first, so the retry loop does the resume.
	waitFor(t, func() bool { return refusedDials.Load() >= 3 }, "the hold stopped dialing the endpoint")

	redirect(t, conn, mock.URL)

	request := []byte("000chost:devices")
	require.NoError(t, conn.Send(request), "the connection never became writable again")
	result := await(t, received, "the echo on the resumed session")
	require.NoError(t, result.err)
	assert.Equal(t, request, result.message)
	assert.Equal(t, sessionUUID, conn.sessionUUID(), "the hold must resume the SAME session")
	assert.Equal(t, 1, mock.Reattaches(), "the first dial that reaches the server resumes the session")
	assert.Equal(t, 1, mock.SessionsOpened(), "resuming must not mint a new session")
}

func TestGivenAnEndpointDownForTheWholeHoldWhenResumingThenTheLocalConnectionEndsAfterTheHold(t *testing.T) {
	// Through the real pipe: the local adb client sees the hold as a stall and its end as a close.
	mock := testsupport.NewSessionEchoWSS(t)
	logs := &lockedBuffer{}
	policy := fastPolicy()
	policy.ReconnectHold = 400 * time.Millisecond
	conn := newTestAdbConnOnRoute(t, mock.URL, policy, RouteAdb, slog.New(slog.NewTextHandler(logs, nil)))
	handshake(t, conn)
	appSide, pipeSide := localTCPPair(t)
	pipeReturned := make(chan error, 1)
	go func() { pipeReturned <- pipeConn(context.Background(), pipeSide, conn, nil) }()
	redirect(t, conn, "wss://127.0.0.1:1/adb")
	holdStarted := time.Now()
	currentSocket(conn).Close()

	assertClosed(t, appSide, "the local connection must end once the hold runs out")

	assert.GreaterOrEqual(t, time.Since(holdStarted), policy.ReconnectHold,
		"the local connection must stay open for the whole hold")
	assertPipeReturns(t, pipeReturned)
	assert.True(t, conn.isClosed(), "a failed hold ends the connection: it was the last chance")
	assert.Error(t, conn.Send([]byte("000chost:devices")))
	_, err := conn.Receive()
	assert.Error(t, err)
	assert.Contains(t, logs.String(), "could not resume the adb session")
	assert.Equal(t, 1, mock.ConnectionsAccepted(), "every dial went to the dead endpoint")
}

func TestGivenARefusedReconnectWhenResumingThenTheHoldEndsAtOnceAndTheConnectionCloses(t *testing.T) {
	// A refusal is an explicit answer. Waiting out the hold only stalls the adb client and buries
	// the error.
	mock := testsupport.NewSessionMockWSS(t, testsupport.SessionMockConfig{RejectReattach: true})
	policy := fastPolicy()
	policy.ReconnectHold = 2 * time.Second
	conn := newTestAdbConn(t, mock.URL, policy)
	handshake(t, conn)
	currentSocket(conn).Close()
	holdStarted := time.Now()

	_, err := conn.Receive()

	require.Error(t, err, "a refused reconnect must end the read rather than resume")
	assert.Less(t, time.Since(holdStarted), policy.ReconnectHold/2, "a refusal must not wait out the hold")
	// Count connections, not reattaches: RejectReattach refuses before the session lookup, so the
	// reattach counter never moves. One opened the session, one carried the refusal.
	assert.Equal(t, 2, mock.ConnectionsAccepted(), "a refusal is terminal: it must not be retried")
	assert.Equal(t, 1, mock.SessionsOpened(), "a refused reattach must not mint a session either")
	assert.True(t, conn.isClosed(), "the hold was the connection's last chance")
}

func TestGivenASessionEndedCloseDuringTheAckReadWhenResumingThenTheHoldEndsAtOnce(t *testing.T) {
	// The server answers a reattach on an ended session with a session-ended close, not an ack.
	// Read as indeterminate, that close would be retried for the whole hold.
	mock := testsupport.NewSessionEchoWSS(t)
	policy := fastPolicy()
	policy.ReconnectHold = 2 * time.Second
	conn := newTestAdbConn(t, mock.URL, policy)
	handshake(t, conn)
	mock.CloseNewConnections(sessionEndedCloseCode, "session terminating")
	currentSocket(conn).Close()
	holdStarted := time.Now()

	_, err := conn.Receive()

	require.Error(t, err)
	assert.Less(t, time.Since(holdStarted), policy.ReconnectHold/2, "a session-ended close must not wait out the hold")
	assert.Equal(t, 2, mock.ConnectionsAccepted(), "the first socket and the one reattach the server closed")
	assert.True(t, conn.isClosed(), "nothing can resume an ended session")
}

func TestGivenAnUnansweredReattachWhenTheHoldRunsOutThenTheLastAckWaitEndsWithIt(t *testing.T) {
	// The server takes the session over and never acks. ackTimeout caps each ack wait at the hold's
	// time left, so the connection ends with the hold, not a ReattachTimeout later.
	mock := testsupport.NewSessionMockWSS(t, testsupport.SessionMockConfig{SwallowReattachAck: true})
	policy := fastPolicy()
	policy.ReattachTimeout = 10 * time.Second
	policy.ReconnectHold = 500 * time.Millisecond
	conn := newTestAdbConn(t, mock.URL, policy)
	handshake(t, conn)
	currentSocket(conn).Close()
	holdStarted := time.Now()

	_, err := conn.Receive()

	require.Error(t, err)
	elapsed := time.Since(holdStarted)
	assert.GreaterOrEqual(t, elapsed, policy.ReconnectHold, "the hold must run its whole window")
	assert.Less(t, elapsed, policy.ReconnectHold+time.Second, "the last ack wait must end with the hold")
	assert.True(t, conn.isClosed())
	assert.GreaterOrEqual(t, mock.Reattaches(), 1)
}

func TestGivenACloseDuringTheHoldWhenADialIsInFlightThenTheReaderReturnsPromptly(t *testing.T) {
	// A black-hole endpoint parks the hold's first dial for the dialer's whole timeout.
	mock := testsupport.NewSessionEchoWSS(t)
	logs := &lockedBuffer{}
	policy := fastPolicy()
	policy.ReattachTimeout = 10 * time.Second
	policy.ReconnectHold = 10 * time.Second
	conn := newTestAdbConnOnRoute(t, mock.URL, policy, RouteAdb, slog.New(slog.NewTextHandler(logs, nil)))
	handshake(t, conn)
	redirect(t, conn, fmt.Sprintf("wss://%s/adb", blackHoleListener(t)))
	currentSocket(conn).Close()
	results := receiveInBackground(conn)
	// The hold owns the seam for its whole span, so a held seam means the hold runs.
	waitUntilLocked(t, conn.seam.TryRLock, conn.seam.RUnlock, "the hold never took the seam")

	closeStarted := time.Now()
	conn.Close()

	result := await(t, results, "the read to end")
	assert.Error(t, result.err)
	assert.Less(t, time.Since(closeStarted), time.Second, "teardown must cancel the dial, not wait for it")
	assert.NotContains(t, logs.String(), "could not resume", "a teardown is no failed resume")
}

func TestGivenAFailedWriteInSteadyStateWhenSendingThenTheSessionResumesAndTheWriteGoesOutAgain(t *testing.T) {
	// No reader runs, so Send alone drives the resume.
	mock := testsupport.NewSessionEchoWSS(t)
	conn := newTestAdbConn(t, mock.URL, roomyHoldPolicy())
	handshake(t, conn)
	sessionUUID := conn.sessionUUID()
	currentSocket(conn).Close()

	request := []byte("000chost:devices")
	require.NoError(t, conn.Send(request), "a failed write must resume the session and go out again")

	assert.Equal(t, 1, mock.Reattaches(), "the Send alone must have resumed the session")
	// The reader finds its socket replaced: the echo arrives on the resumed websocket.
	message, err := conn.Receive()
	require.NoError(t, err)
	assert.Equal(t, request, message)
	assert.Equal(t, sessionUUID, conn.sessionUUID(), "the resume must keep the SAME session")
	assert.Equal(t, 1, mock.SessionsOpened(), "resuming must not mint a new session")
	assert.Equal(t, append([]byte("000chost:version"), request...), mock.Sessions()[0].Inbound(),
		"the failed write must reach the session exactly once, after the handshake's request")
}

func TestGivenBothPumpsFailingAtOnceWhenResumingThenOneResumeServesBoth(t *testing.T) {
	// The seam serializes the two drivers: whichever loses finds its socket replaced and goes on.
	mock := testsupport.NewSessionEchoWSS(t)
	conn := newTestAdbConn(t, mock.URL, roomyHoldPolicy())
	handshake(t, conn)
	first := currentSocket(conn).(*wsConn)
	results := receiveInBackground(conn)
	waitUntilLocked(t, first.receiveMutex.TryLock, first.receiveMutex.Unlock, "the reader never parked in Receive")

	first.Close()
	request := []byte("000chost:devices")
	sendReturned := make(chan error, 1)
	go func() { sendReturned <- conn.Send(request) }()

	require.NoError(t, await(t, sendReturned, "the Send to resolve"))
	result := await(t, results, "the echo on the resumed session")
	require.NoError(t, result.err)
	assert.Equal(t, request, result.message)
	assert.Equal(t, 1, mock.Reattaches(), "the two failing pumps must share one resume")
	assert.Equal(t, 1, mock.SessionsOpened(), "resuming must not mint a new session")
}

func TestGivenATornDownConnectionWhenAWriteFailsThenSendEndsWithoutADial(t *testing.T) {
	// A teardown whose TryLock lost leaves the phase steady, so the write fails first. A resume
	// here would dial for nothing and warn.
	mock := testsupport.NewSessionEchoWSS(t)
	logs := &lockedBuffer{}
	conn := newTestAdbConnOnRoute(t, mock.URL, fastPolicy(), RouteAdb, slog.New(slog.NewTextHandler(logs, nil)))
	handshake(t, conn)
	require.NoError(t, conn.sockets.closeAll())

	assertNoDialWhileTornDown(t, conn, mock, func() {
		err := conn.Send([]byte("000chost:devices"))
		require.Error(t, err)
		assert.True(t, isBenignPipeEnd(err), "the pipe must not log a teardown, got %v", err)
	})
	assert.NotContains(t, logs.String(), "level=WARN", "a teardown is no failed resume")
}

func TestGivenAContextDeadlineWhenTheAckTimeoutIsDerivedThenTheSoonerBoundWins(t *testing.T) {
	// The hold's deadline rides in ctx. An ack read that ignored it would overrun the hold by up to
	// a ReattachTimeout.
	const reattachTimeout = 2 * time.Second
	conn := newAdbConn(newTestDialer(testTimeout), NewActiveDevice(), testDeviceARN, RouteAdb, newFakeWS(),
		time.Now(), WSRefreshPolicy{ReattachTimeout: reattachTimeout}, newActivityTracker(nil), noopLogger())
	tests := []struct {
		name string
		// remaining is the context's time left; zero means no deadline.
		remaining time.Duration
		want      time.Duration
	}{
		{name: "no deadline keeps the reattach timeout", want: reattachTimeout},
		{name: "a sooner deadline cuts the wait to what is left", remaining: 500 * time.Millisecond, want: 500 * time.Millisecond},
		{name: "a later deadline keeps the reattach timeout", remaining: time.Hour, want: reattachTimeout},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := context.Background()
			if testCase.remaining > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, testCase.remaining)
				defer cancel()
			}

			got := conn.ackTimeout(ctx)

			// The time left is read at the call, so a bounded wait lands a little under it.
			assert.LessOrEqual(t, got, testCase.want)
			assert.Greater(t, got, testCase.want-50*time.Millisecond)
		})
	}
}

// stalledSocket stands in for a websocket whose path died: a write fails at once, and a read parks
// until the test releases it with an end. entered closes when the read starts.
type stalledSocket struct {
	inner    WSConn
	entered  chan struct{}
	released chan struct{}
}

func (socket *stalledSocket) Send([]byte) error { return errors.New("write: broken pipe") }

func (socket *stalledSocket) Receive() ([]byte, error) {
	close(socket.entered)
	<-socket.released
	return nil, io.EOF
}

func (socket *stalledSocket) Close() error { return socket.inner.Close() }

func TestGivenAWriteDrivenResumeAndALaterRefreshWhenTheReaderSeesTheRetiredSocketEndThenTheConnectionLives(t *testing.T) {
	// The reader can still hold the socket a write-driven resume retired when a refresh starts a
	// drain. That socket's end is not the drain's end, so the connection must not end on a cut.
	mock := testsupport.NewSessionEchoWSS(t)
	conn := newTestAdbConn(t, mock.URL, roomyHoldPolicy())
	handshake(t, conn)
	stalled := &stalledSocket{inner: currentSocket(conn), entered: make(chan struct{}), released: make(chan struct{})}
	conn.seam.Lock()
	conn.readFrom, conn.writeTo = stalled, stalled
	conn.seam.Unlock()
	received := pumpReceives(conn)
	select {
	case <-stalled.entered:
	case <-time.After(testTimeout):
		t.Fatal("the reader never parked on the stalled socket")
	}

	request := []byte("000chost:devices")
	require.NoError(t, conn.Send(request), "the write must resume the session and go out again")
	session := mock.Sessions()[0]
	waitFor(t, func() bool { return bytes.HasSuffix(session.Inbound(), request) }, "the resend never reached the server")
	require.NoError(t, conn.refresh(context.Background(), nil))
	close(stalled.released)

	result := await(t, received, "the echo of the resent request")
	require.NoError(t, result.err)
	assert.Equal(t, request, result.message)
	second := []byte("000chost:version")
	require.NoError(t, conn.Send(second))
	result = await(t, received, "the echo after the drain")
	require.NoError(t, result.err)
	assert.Equal(t, second, result.message)
	assert.False(t, conn.isClosed())
	assert.Equal(t, 1, mock.SessionsOpened())
}

func TestGivenARefreshThatMovedTheWriteTargetWhenAFailedWriteResumesThenTheWriterGoesOnAndTheReaderStillJudgesTheDrain(t *testing.T) {
	// A refresh can take the seam between a failed write and its resume. The writer is off the failed
	// socket by then and resends on the successor. The reader still owns the predecessor's end.
	mock := testsupport.NewSessionEchoWSS(t)
	conn := newTestAdbConn(t, mock.URL, roomyHoldPolicy())
	handshake(t, conn)
	predecessor := currentSocket(conn)
	require.NoError(t, conn.refresh(context.Background(), nil))

	assert.True(t, conn.reconnectReactively(predecessor, errors.New("write: broken pipe"), outboundSide),
		"the write target already moved to the refresh's successor")
	assert.False(t, conn.reconnectReactively(predecessor, io.EOF, inboundSide),
		"a drain's predecessor is the reader's to judge, not to skip")
	assert.Equal(t, 1, mock.Reattaches(), "neither call may start a hold")

	request := []byte("000chost:devices")
	require.NoError(t, conn.Send(request))
	result := await(t, pumpReceives(conn), "the echo after the drain")
	require.NoError(t, result.err)
	assert.Equal(t, request, result.message)
}

func TestGivenAHoldPastTheRefreshDueWhenTheSessionResumesThenTheNextSwapCountsFromTheNewWebsocket(t *testing.T) {
	// The hold outlasts the interval plus the hunt. A cycle still counted from the dead socket's dial
	// would force a swap of the fresh one on the first poll after the resume.
	mock := testsupport.NewSessionEchoWSS(t)
	policy := roomyHoldPolicy()
	policy.Interval = 300 * time.Millisecond
	policy.FreeSecondWait = 50 * time.Millisecond
	policy.QuietWindow = time.Hour // unreachable, so only the forced path can swap
	conn := newTestAdbConn(t, mock.URL, policy)
	handshake(t, conn)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go runRefresher(context.Background(), conn, policy, stop)
	downAddress, _ := refusingListener(t)
	redirect(t, conn, fmt.Sprintf("wss://%s/adb", downAddress))
	currentSocket(conn).Close()
	received := pumpReceives(conn)
	// The path stays down past the dead socket's interval and hunt.
	time.Sleep(policy.Interval + policy.FreeSecondWait + 100*time.Millisecond)

	redirect(t, conn, mock.URL)
	request := []byte("000chost:devices")
	require.NoError(t, conn.Send(request), "the connection never became writable again")
	result := await(t, received, "the echo on the resumed session")
	require.NoError(t, result.err)
	require.Equal(t, 1, mock.Reattaches(), "the hold resumes the session once")

	assert.Never(t, func() bool { return mock.Reattaches() > 1 }, policy.Interval/2, policy.PollInterval,
		"the refresher swapped the fresh websocket at once")
}

func TestGivenASwapJudgedOnAWebsocketWhenTheGateRunsThenOnlyThatWebsocketIsSwapped(t *testing.T) {
	// A resume can land between the refresher's judgment and refresh taking the seam. A forced swap
	// of the replacement would be lossy, so the gate voids it.
	tests := []struct {
		name        string
		resumeFirst bool
		wantSwaps   int
	}{
		{name: "the judged websocket is still in service", resumeFirst: false, wantSwaps: 1},
		{name: "a resume replaced the judged websocket", resumeFirst: true, wantSwaps: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := testsupport.NewSessionEchoWSS(t)
			conn := newTestAdbConn(t, mock.URL, roomyHoldPolicy())
			handshake(t, conn)
			judged := conn.writeOpenedAt()
			if tc.resumeFirst {
				currentSocket(conn).Close()
				received := pumpReceives(conn)
				require.NoError(t, conn.Send([]byte("000chost:devices")), "the connection never became writable again")
				require.NoError(t, await(t, received, "the echo on the resumed session").err)
				require.Equal(t, 1, mock.Reattaches(), "the hold resumes the session once")
			}

			reattachesBefore := mock.Reattaches()

			require.NoError(t, conn.refresh(context.Background(), swapGate(conn, judged, 0)))

			assert.Equal(t, tc.wantSwaps, mock.Reattaches()-reattachesBefore)
		})
	}
}
