// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Every path that holds the seam exclusively across a network round trip lives here. The
// rest of the machine is in adbconn.go.

// ErrSessionGone is the server's explicit refusal of a reconnect: the named session is unknown,
// expired or ending. It proves only that the attempt that got it did not take over; see
// attachSuccessorRetrying. Exported for ProbeReattach's callers.
var ErrSessionGone = errors.New("remote session is gone")

// errReattachIndeterminate means the UUID reached the server but the outcome is unknown:
// the ack timed out, named the wrong session, or carried an unexpected status. The
// predecessor may already be superseded.
var errReattachIndeterminate = errors.New("reattach outcome is indeterminate")

// errAdbConnClosed means the connection has been torn down.
var errAdbConnClosed = errors.New("adb connection is closed")

// AttachAttempts is one attempt plus one retry, for the proactive refresh. A failed refresh
// keeps the predecessor in service, so more retries only stall the adb client. Exported: the
// config's Validate counts it into a websocket's longest life.
const AttachAttempts = 2

// startRefreshLocked moves the machine into phaseRefreshing and arms the outcome
// channels; exactly one of the two must be closed later. Caller holds the seam.
func (c *adbConn) startRefreshLocked() (sessionUUID string, nextReady, refreshFailed chan struct{}) {
	c.phase = phaseRefreshing
	c.nextReady = make(chan struct{})
	c.refreshFailed = make(chan struct{})
	return c.uuid, c.nextReady, c.refreshFailed
}

// enterDrainingLocked publishes successor as the write target and starts the
// predecessor's drain; reads move over when it ends (commitSwap). Caller holds the seam;
// releases it.
func (c *adbConn) enterDrainingLocked(successor WSConn, openedAt time.Time, nextReady chan struct{}) {
	c.next = successor
	// The predecessor can no longer carry writes (superseded or refused), so the
	// outbound direction moves immediately even though reads stay on it.
	c.writeTo = successor
	c.openedAt = openedAt
	c.phase = phaseDraining
	c.consecutiveFailures = 0
	c.drainingSince = time.Now()
	c.seam.Unlock()
	close(nextReady)
}

// refresh replaces the current websocket with a fresh one re-attached to the same session.
// gate is re-checked under the lock; a nil gate always proceeds.
//
// Keep the seam held across the whole dial and ack. A shorter span lets a Send land in a
// websocket the server stopped listening to; it returns nil and the bytes vanish.
func (c *adbConn) refresh(ctx context.Context, gate func() bool) error {
	// Check the phase under the read lock first. Outside phaseSteady there is nothing to do,
	// and a Lock queued behind a parked Send blocks the reader (see enforceWSDeadline).
	c.seam.RLock()
	steady := c.phase == phaseSteady
	c.seam.RUnlock()
	if !steady {
		return nil
	}

	c.seam.Lock()
	if c.phase != phaseSteady {
		c.seam.Unlock()
		return nil
	}
	if gate != nil && !gate() {
		c.seam.Unlock()
		return nil
	}
	sessionUUID, nextReady, refreshFailed := c.startRefreshLocked()

	// Lock still held: everything up to the publish below is inside the fence.
	successor, openedAt, err := c.attachSuccessorRetrying(ctx, sessionUUID)
	if err != nil {
		// Teardown first: see unwindIfClosedLocked.
		if c.unwindIfClosedLocked(successor, refreshFailed) {
			return err
		}
		// A stopping session detached the device: nothing to fall back to or drop.
		if IsSessionStopping(err) {
			c.failRefreshLocked(refreshFailed)
			return err
		}
		// Test indeterminate before refusal: a refusal after an indeterminate attempt
		// carries both errors, and the fresh-session fallback assumes an unsuperseded
		// predecessor. Capture poisoned under the lock.
		if errors.Is(err, errReattachIndeterminate) {
			poisoned := c.readFrom
			c.failRefreshLocked(refreshFailed)
			c.dropPoisonedPredecessor(poisoned)
			return err
		}
		if errors.Is(err, ErrSessionGone) {
			// Both take over the held lock and release it.
			if c.terminalSessionGone {
				err = c.endOnSessionGoneLocked(refreshFailed, err)
				go c.lookUpGoneSession()
				return err
			}
			return c.restartAsNewSessionLocked(ctx, nextReady, refreshFailed)
		}
		c.failRefreshLocked(refreshFailed)
		return err
	}

	// A Close can have landed during the dial. The phase is unreliable here (Close's
	// TryLock failed against this lock), so check the closed latch.
	if c.unwindIfClosedLocked(successor, refreshFailed) {
		return errAdbConnClosed
	}

	c.enterDrainingLocked(successor, openedAt, nextReady)
	return nil
}

// attachSuccessorRetrying is attachSuccessor plus one retry, for the proactive refresh.
// An indeterminate ack is retried too: a host that drops the socket mid-reattach sends no
// frame.
//
// Indeterminacy is sticky. Once a UUID goes out unacked, a later refusal proves only that
// that attempt did not take over, so it is re-wrapped.
func (c *adbConn) attachSuccessorRetrying(ctx context.Context, sessionUUID string) (WSConn, time.Time, error) {
	var err error
	indeterminate := false
	for attempt := 1; attempt <= AttachAttempts; attempt++ {
		var successor WSConn
		var openedAt time.Time
		successor, openedAt, err = c.attachSuccessor(ctx, sessionUUID)
		if err == nil {
			return successor, openedAt, nil
		}
		if errors.Is(err, errReattachIndeterminate) {
			indeterminate = true
		}
		// Retry only failures a second try could answer differently. A cancelled ctx needs no
		// check: the next dial fails at once.
		if c.isTerminalAttachFailure(err) {
			return nil, time.Time{}, keepIndeterminateTaint(indeterminate, err)
		}
		if attempt < AttachAttempts {
			c.logger.Debug("retrying the websocket attach once",
				"session", sessionUUID, "attempt", attempt, "error", err)
		}
	}
	return nil, time.Time{}, keepIndeterminateTaint(indeterminate,
		fmt.Errorf("attach a successor websocket after %d attempts: %w", AttachAttempts, err))
}

// keepIndeterminateTaint re-wraps err when an earlier attempt left a UUID unacked. Without
// it a determinate-looking last failure hands a possibly superseded predecessor back to
// service.
func keepIndeterminateTaint(indeterminate bool, err error) error {
	if !indeterminate || errors.Is(err, errReattachIndeterminate) {
		return err
	}
	return fmt.Errorf("%w: after an earlier indeterminate attempt: %w", errReattachIndeterminate, err)
}

// attachSuccessor dials a websocket, sends the session UUID as its whole first
// message, and requires a matching reattach ack. On any failure it closes the
// websocket it dialed, so a caller never inherits a half-attached one.
func (c *adbConn) attachSuccessor(ctx context.Context, sessionUUID string) (WSConn, time.Time, error) {
	// Teardown first: a latched Close must cost no upgrade. register below catches a Close
	// that lands mid-dial.
	if c.isClosed() {
		return nil, time.Time{}, errAdbConnClosed
	}
	// Re-read per attempt: the daemon renews the endpoint every few minutes, and a
	// swap must dial the current one. A miss means the device is gone, so the caller
	// unwinds like any other attach failure.
	endpoint, ok := c.device.EndpointFor(c.arn)
	if !ok {
		return nil, time.Time{}, errAdbConnClosed
	}

	openedAt := time.Now()
	successor, err := c.dialer.Dial(ctx, endpoint, c.route)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("dial successor websocket: %w", err)
	}
	if !c.sockets.register(successor) {
		successor.Close()
		return nil, time.Time{}, errAdbConnClosed
	}

	// The UUID as its own whole message: that framing is the reconnect signal.
	if err := successor.Send([]byte(sessionUUID)); err != nil {
		c.sockets.forget(successor)
		return nil, time.Time{}, fmt.Errorf("send session uuid: %w", err)
	}

	// The UUID is on the wire, so every failure below is indeterminate. Only an explicit
	// ERROR refusal proves nothing took over.
	frame, err := readControlFrameWithin(successor, c.ackTimeout(ctx))
	if err != nil {
		c.sockets.forget(successor)
		return nil, time.Time{}, fmt.Errorf("read reattach ack: %w: %w", errReattachIndeterminate, err)
	}

	switch frame.arm {
	case armReattach:
		if frame.payload != sessionUUID {
			c.sockets.forget(successor)
			return nil, time.Time{}, fmt.Errorf("%w: reattach ack names session %q, expected %q",
				errReattachIndeterminate, frame.payload, sessionUUID)
		}
		return successor, openedAt, nil
	case armError:
		// The one determinate failure: refused outright, so nothing switched.
		c.sockets.forget(successor)
		return nil, time.Time{}, fmt.Errorf("%w: %s", ErrSessionGone, frame.payload)
	default:
		c.sockets.forget(successor)
		return nil, time.Time{}, fmt.Errorf("%w: unexpected control frame %s acking a reattach",
			errReattachIndeterminate, frame.arm)
	}
}

// ackTimeout is ReattachTimeout, capped at ctx's time left, so an ack wait ends with the hold.
func (connection *adbConn) ackTimeout(ctx context.Context) time.Duration {
	within := connection.policy.ReattachTimeout
	if deadline, ok := ctx.Deadline(); ok {
		within = min(within, time.Until(deadline))
	}
	return within
}

// attachWithinHold retries attachSuccessor until one succeeds, endsHold says stop, or
// ReconnectHold runs out. One attempt at a time: the server takes each reattach as a takeover,
// and two at once can end the session. Teardown ends a dial in flight or a wait.
func (connection *adbConn) attachWithinHold(sessionUUID string) (successor WSConn, openedAt time.Time, attempts int, err error) {
	hold := connection.policy.ReconnectHold
	ctx, cancel := context.WithTimeout(context.Background(), hold)
	defer cancel()
	go func() {
		select {
		case <-connection.sockets.whenClosed():
			cancel()
		case <-ctx.Done():
		}
	}()

	delay := connection.policy.ReconnectRetryDelay
	for attempts = 1; ; attempts++ {
		successor, openedAt, err = connection.attachSuccessor(ctx, sessionUUID)
		if err == nil {
			return successor, openedAt, attempts, nil
		}
		if connection.endsHold(err) {
			return nil, time.Time{}, attempts, err
		}
		// Not on a teardown's cancel: that is no failed resume.
		if attempts == 1 && ctx.Err() == nil {
			connection.logger.Warn("the connection to the device dropped; holding the adb connection open while the session is resumed",
				"session", sessionUUID, "for", hold, "error", err)
		}
		// ctx ends at teardown too: the watcher above cancels it.
		if !sleepFor(ctx, nil, jitteredDelay(delay)) {
			return nil, time.Time{}, attempts, fmt.Errorf("resume the session within %s, %d attempts: %w", hold, attempts, err)
		}
		delay = min(2*delay, reconnectRetryMax)
	}
}

// isTerminalAttachFailure reports whether no later attempt can answer err differently: a
// refusal, teardown, or a session the relay reports stopping. The stopping check detaches the
// device.
func (connection *adbConn) isTerminalAttachFailure(err error) bool {
	if errors.Is(err, ErrSessionGone) || errors.Is(err, errAdbConnClosed) {
		return true
	}
	_, stopping := connection.device.detachIfSessionStopping(connection.arn, err)
	return stopping
}

// endsHold reports whether err ends the hold: a terminal attach failure, or a session-ended
// close in place of the ack. Other failures may pass once the path is back.
func (connection *adbConn) endsHold(err error) bool {
	return isCloseWithCode(err, sessionEndedCloseCode) || connection.isTerminalAttachFailure(err)
}

// endOnSessionGoneLocked ends the connection after a refused reattach on a connection that
// may not open a fresh session. Called with the seam held; releases it.
//
// discardSuccessorLocked, not failRefreshLocked: the latter only counts the failure and
// returns the predecessor to service, so teardown would wait for MaxFailures more cycles.
func (connection *adbConn) endOnSessionGoneLocked(refreshFailed chan struct{}, cause error) error {
	connection.logger.Warn("remote session is gone and this connection may not open a fresh one; ending it",
		"session", connection.uuid, "error", cause)
	// discardSuccessorLocked for the phase flip and the parked refresh outcome; there is no
	// successor to discard, the refused one is already closed. Close then ends the reader.
	connection.discardSuccessorLocked(nil, refreshFailed)
	connection.Close()
	return cause
}

// lookUpGoneSession asks the refusal gate what became of a session the server refused to resume,
// once the connection has ended. A dead session detaches the device; a kept one gets no redial,
// the stream is over. On its own goroutine, so the refresher exits with the pipe.
func (connection *adbConn) lookUpGoneSession() {
	if connection.refusals == nil {
		return
	}
	if _, reason := connection.refusals.consult(connection.arn); reason != "" {
		connection.logger.Warn("the remote session is gone; detached the device", "reason", reason)
	}
}

// restartAsNewSessionLocked opens a brand-new session after a refused reattach. Called
// with the seam held; releases it. Lossy: in-flight adb stream state is gone, so it warns.
func (c *adbConn) restartAsNewSessionLocked(ctx context.Context, nextReady, refreshFailed chan struct{}) error {
	// Teardown first: a dead connection gets no dial and no Warn.
	if c.unwindIfClosedLocked(nil, refreshFailed) {
		return errAdbConnClosed
	}
	c.logger.Warn("remote session is gone; opening a fresh one (in-flight adb stream state is lost)",
		"session", c.uuid)

	// Current endpoint, not a captured one: see attachSuccessor. A miss unwinds on the
	// same path as a failed dial.
	endpoint, ok := c.device.EndpointFor(c.arn)
	if !ok {
		if c.unwindIfClosedLocked(nil, refreshFailed) {
			return errAdbConnClosed
		}
		c.failRefreshLocked(refreshFailed)
		return errAdbConnClosed
	}

	openedAt := time.Now()
	successor, err := c.dialer.Dial(ctx, endpoint, c.route)
	if err != nil {
		// A stopping session detaches the device, so the next cycle dials nothing.
		c.device.detachIfSessionStopping(c.arn, err)
		// Teardown first. Nothing to discard: the dial is what failed.
		if c.unwindIfClosedLocked(nil, refreshFailed) {
			return errAdbConnClosed
		}
		c.failRefreshLocked(refreshFailed)
		return fmt.Errorf("dial fresh session websocket: %w", err)
	}
	// Both checks are needed. register refuses an already-closed set; isClosed catches a
	// Close landing just after register succeeded, which would install a dead socket as
	// writeTo. No test can drive that window.
	if !c.sockets.register(successor) || c.isClosed() {
		c.discardSuccessorLocked(successor, refreshFailed)
		return errAdbConnClosed
	}
	// The old UUID is dead; the fresh session's control frame latches a new one. uuidReady
	// stays closed.
	c.uuid = ""
	// Makes commitSwap resume in phaseFreshHandshake, so Receive consumes the fresh
	// session's own control frame instead of forwarding it to the adb client.
	c.nextNeedsHandshake = true
	predecessor := c.readFrom
	c.enterDrainingLocked(successor, openedAt, nextReady)

	// The client must close the predecessor: the server refused the reattach, so it will
	// never cut this websocket and the parked reader would wait forever.
	c.sockets.forget(predecessor)
	return nil
}

// unwindIfClosedLocked reports whether the connection was torn down. Called with the seam
// held; releases it only on a true return.
//
// Ask isClosed, do not match the error: a Close during the ack wait arrives as
// errReattachIndeterminate, not errAdbConnClosed.
func (c *adbConn) unwindIfClosedLocked(successor WSConn, refreshFailed chan struct{}) bool {
	if !c.isClosed() {
		return false
	}
	c.discardSuccessorLocked(successor, refreshFailed)
	return true
}

// failRefreshLocked returns to steady state after a failed refresh, counts the failure, and
// releases any parked reader. The predecessor stays in service. It does not re-arm
// readSince; WSDeadline budgets for that. Called with the seam held; releases it.
func (c *adbConn) failRefreshLocked(refreshFailed chan struct{}) {
	if c.phase == phaseRefreshing {
		c.phase = phaseSteady
	}
	c.consecutiveFailures++
	c.seam.Unlock()
	close(refreshFailed)
}

// discardSuccessorLocked ends a refresh with phaseClosed: discards the successor (nil is
// fine) and releases any parked reader. Called with the seam held; releases it. For a Close
// that raced the attach, whose TryLock failed against this lock, for a refused reattach
// that is terminal for the connection, and for a failed reactive hold.
func (c *adbConn) discardSuccessorLocked(successor WSConn, refreshFailed chan struct{}) {
	c.phase = phaseClosed
	c.seam.Unlock()
	c.sockets.forget(successor)
	close(refreshFailed)
}

// dropPoisonedPredecessor closes the websocket that was in service when a reattach outcome
// became unknown, so the reader sees an error instead of silence.
//
// Takes the socket as a parameter, not a re-read of c.readFrom: this runs after the seam is
// released, so readFrom may already have advanced.
func (c *adbConn) dropPoisonedPredecessor(poisoned WSConn) {
	c.logger.Warn("reattach outcome unknown; dropping the predecessor websocket rather than risk silently discarded writes",
		"session", c.sessionUUID())
	c.sockets.forget(poisoned)
}

// pumpSide names the pipe pump whose socket failed.
type pumpSide int

const (
	inboundSide pumpSide = iota
	outboundSide
)

// reconnectReactively resumes the session when failed, the websocket in service, dies with
// cause. The local adb connection stays open for up to ReconnectHold meanwhile. Reports whether
// side's pump has a live websocket: resumed here, or already moved off failed. A failed hold
// closes the connection; the dead socket back in service would only start another hold.
//
// Either pump drives it; the seam serializes them, and the second finds its socket replaced.
// Lossy: the server drops the chunk in flight when a websocket dies abnormally, so up to one
// read chunk is missing. The outcome is logged at Warn, except a teardown or a detach, which log
// their own reason.
func (c *adbConn) reconnectReactively(failed WSConn, cause error, side pumpSide) bool {
	c.seam.Lock()
	if c.phase == phaseClosed {
		c.seam.Unlock()
		return false
	}
	// This pump is already off failed: the other pump resumed, or for the writer a refresh moved
	// writeTo. Not readFrom in a drain: the reader judges that predecessor's end itself.
	inService := c.readFrom
	if side == outboundSide {
		inService = c.writeTo
	}
	if inService != failed {
		c.seam.Unlock()
		return true
	}
	if c.phase != phaseSteady {
		c.seam.Unlock()
		return false
	}
	sessionUUID, nextReady, refreshFailed := c.startRefreshLocked()

	c.logger.Debug("adb websocket failed unexpectedly; attempting to resume the session",
		"session", sessionUUID, "error", cause)
	started := time.Now()

	// Lock held across the hold, as in refresh, so a Send waits instead of failing mid-recovery.
	successor, openedAt, attempts, err := c.attachWithinHold(sessionUUID)
	if err != nil {
		// Teardown first, as in refresh: a Close mid-attach is no failure to warn about.
		if c.unwindIfClosedLocked(successor, refreshFailed) {
			return false
		}
		// A stopping session or an endpoint miss means the device detached; its detach says why.
		if !IsSessionStopping(err) && !errors.Is(err, errAdbConnClosed) {
			c.logger.Warn("could not resume the adb session", "session", sessionUUID,
				"attempts", attempts, "after", time.Since(started).Round(time.Second), "error", err)
		}
		c.discardSuccessorLocked(nil, refreshFailed)
		c.Close()
		// The stream is over: ask about the session as refresh does.
		if c.terminalSessionGone && errors.Is(err, ErrSessionGone) {
			go c.lookUpGoneSession()
		}
		return false
	}

	if c.unwindIfClosedLocked(successor, refreshFailed) {
		return false
	}
	dead := c.readFrom
	c.readFrom = successor
	c.readSince = openedAt
	c.openedAt = openedAt
	c.writeTo = successor
	c.phase = phaseSteady
	c.consecutiveFailures = 0
	c.seam.Unlock()
	// Publish to release a Close waiting on the outcome; reads already moved, nothing to
	// drain.
	close(nextReady)

	c.sockets.forget(dead)
	c.logger.Warn("resumed the adb session on a new websocket (bytes in flight may be lost)",
		"session", sessionUUID, "attempts", attempts, "after", time.Since(started).Round(time.Second), "error", cause)
	return true
}
