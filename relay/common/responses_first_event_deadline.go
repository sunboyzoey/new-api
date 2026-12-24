package common

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrFirstEventTimeout = errors.New("upstream did not produce a first Responses event before the deadline")
var ErrResponsesProgressTimeout = errors.New("upstream Responses stream stopped making progress")

// ResponsesFirstEventDeadline cancels only the current upstream attempt.
// Disarm arbitrates the first substantive event against the timer before
// the event can be accounted, buffered for delivery, or written downstream.
type ResponsesFirstEventDeadline struct {
	InitialBufferDelay time.Duration
	InitialBufferBytes int
	Context            context.Context
	cancel             context.CancelCauseFunc
	timer              *time.Timer
	mu                 sync.Mutex
	disarmed           bool
	// Set once before the first upstream frame. Zero disables the post-output deadline.
	ProgressIdleLimit time.Duration
	idleTimer         *time.Timer
	idleDue           time.Time
}

func NewResponsesFirstEventDeadline(parent context.Context, after time.Duration, alternateAvailable func() bool) *ResponsesFirstEventDeadline {
	ctx, cancel := context.WithCancelCause(parent)
	d := &ResponsesFirstEventDeadline{Context: ctx, cancel: cancel}
	d.timer = time.AfterFunc(after, func() {
		if ctx.Err() != nil || !alternateAvailable() {
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if !d.disarmed {
			cancel(ErrFirstEventTimeout)
		}
	})
	return d
}

// ObserveProgress moves the deadline only for substantive upstream output.
func (d *ResponsesFirstEventDeadline) ObserveProgress() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := context.Cause(d.Context); err != nil {
		return err
	}
	if !d.disarmed {
		d.timer.Stop()
	}
	d.disarmed = true
	if d.ProgressIdleLimit > 0 {
		d.idleDue = time.Now().Add(d.ProgressIdleLimit)
		if d.idleTimer == nil {
			d.idleTimer = time.AfterFunc(d.ProgressIdleLimit, d.expireIdle)
		}
	}
	return nil
}

func (d *ResponsesFirstEventDeadline) expireIdle() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.idleDue.IsZero() || d.Context.Err() != nil {
		return
	}
	if remaining := time.Until(d.idleDue); remaining > 0 {
		d.idleTimer.Reset(remaining)
		return
	}
	d.cancel(ErrResponsesProgressTimeout)
}

func (d *ResponsesFirstEventDeadline) Disarm() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timer.Stop()
	d.disarmed = true
	d.idleDue = time.Time{}
	if d.idleTimer != nil {
		d.idleTimer.Stop()
	}
	cause := context.Cause(d.Context)
	return cause != ErrFirstEventTimeout && cause != ErrResponsesProgressTimeout
}

func (d *ResponsesFirstEventDeadline) Close() bool {
	withinDeadline := d.Disarm()
	d.cancel(context.Canceled)
	return withinDeadline
}
