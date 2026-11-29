package engine

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/igor/telegram-bot-e2e-test-tool/internal/protocol"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/state"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/transcript"
)

type observationStep struct {
	delay        time.Duration
	ignoreCancel bool
	snapshot     state.ChatState
}

type observationTransport struct {
	*fakeTransport
	steps         []observationStep
	next          int
	dispatchDelay time.Duration
}

func (t *observationTransport) SyncChat(ctx context.Context, _ string, _ int, _ int) (state.ChatState, error) {
	if t.next >= len(t.steps) {
		return t.steps[len(t.steps)-1].snapshot, nil
	}
	step := t.steps[t.next]
	t.next++
	if step.ignoreCancel {
		time.Sleep(step.delay)
	} else {
		select {
		case <-ctx.Done():
			return state.ChatState{}, ctx.Err()
		case <-time.After(step.delay):
		}
	}
	return step.snapshot, nil
}

func (t *observationTransport) ClickButton(ctx context.Context, chat string, thread, id int, data []byte) error {
	if t.dispatchDelay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(t.dispatchDelay):
		}
	}
	return t.fakeTransport.ClickButton(ctx, chat, thread, id, data)
}

func TestObservationDeadline(t *testing.T) {
	old := state.ChatState{Messages: []state.VisibleMessage{{ID: 1, Sender: "bot", Text: "original"}}}
	button := state.ChatState{Messages: []state.VisibleMessage{
		{ID: 2, Sender: "bot", Text: "new view", Buttons: [][]state.InlineButton{{{Text: "Next", Kind: "callback", CallbackData: "YQ=="}}}},
	}}
	soon := 5 * time.Millisecond
	late := 80 * time.Millisecond
	for _, tc := range []struct {
		name, action                        string
		steps                               []observationStep
		pending                             bool
		cancelAfter, dispatchDelay, elapsed time.Duration
		wantErr                             error
		clicks                              int
		result                              string
	}{
		{name: "wait_timely", action: "wait", steps: []observationStep{{snapshot: old}, {delay: soon, snapshot: button}}, elapsed: 10 * time.Millisecond, result: "state_update"},
		{name: "wait_pending", action: "wait", pending: true, result: "state_update"},
		{name: "wait_late_baseline", action: "wait", steps: []observationStep{{delay: late, ignoreCancel: true, snapshot: old}}, elapsed: late, wantErr: context.DeadlineExceeded, result: "timeout"},
		{name: "wait_late_poll", action: "wait", steps: []observationStep{{snapshot: old}, {delay: late, ignoreCancel: true, snapshot: button}}, elapsed: 85 * time.Millisecond, wantErr: context.DeadlineExceeded, result: "timeout"},
		{name: "wait_cancellable_poll", action: "wait", steps: []observationStep{{snapshot: old}, {delay: late, snapshot: button}}, elapsed: 20 * time.Millisecond, wantErr: context.DeadlineExceeded, result: "timeout"},
		{name: "wait_outer_cancel", action: "wait", steps: []observationStep{{snapshot: old}, {delay: late, snapshot: button}}, cancelAfter: 10 * time.Millisecond, elapsed: 10 * time.Millisecond, wantErr: context.Canceled, result: "error"},
		{name: "click_timely", action: "click_button", steps: []observationStep{{snapshot: old}, {delay: soon, snapshot: button}}, elapsed: 10 * time.Millisecond, clicks: 1, result: "state_snapshot"},
		{name: "click_dispatch_own_budget", action: "click_button", steps: []observationStep{{snapshot: old}, {delay: soon, snapshot: button}}, dispatchDelay: late, elapsed: 90 * time.Millisecond, clicks: 1, result: "state_snapshot"},
		{name: "click_late_initial", action: "click_button", steps: []observationStep{{delay: late, ignoreCancel: true, snapshot: button}}, elapsed: late, wantErr: context.DeadlineExceeded, result: "error"},
		{name: "click_late_poll", action: "click_button", steps: []observationStep{{snapshot: old}, {delay: late, ignoreCancel: true, snapshot: button}}, elapsed: 85 * time.Millisecond, wantErr: context.DeadlineExceeded, result: "error"},
		{name: "click_cancellable_poll", action: "click_button", steps: []observationStep{{snapshot: old}, {delay: late, snapshot: button}}, elapsed: 20 * time.Millisecond, wantErr: context.DeadlineExceeded, result: "error"},
		{name: "click_initial_read_shares_lookup_budget", action: "click_button", steps: []observationStep{{delay: 12 * time.Millisecond, snapshot: old}, {delay: late, snapshot: button}}, elapsed: 20 * time.Millisecond, wantErr: context.DeadlineExceeded, result: "error"},
		{name: "click_outer_cancel", action: "click_button", steps: []observationStep{{snapshot: old}, {delay: late, ignoreCancel: true, snapshot: button}}, cancelAfter: 10 * time.Millisecond, elapsed: 85 * time.Millisecond, wantErr: context.Canceled, result: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				transport := &observationTransport{fakeTransport: &fakeTransport{}, steps: tc.steps, dispatchDelay: tc.dispatchDelay}
				tr := transcript.New()
				runner := New(transport, tr, io.Discard, 50, 5*time.Millisecond)
				if tc.pending {
					runner.pendingWait = &pendingVisibleChange{chat: "@synthetic", snapshot: button, diff: state.Diff(old, button)}
				}
				start := time.Now()
				err := runner.Execute(ctx, protocol.Command{ID: "observation", Action: tc.action, Chat: "@synthetic", TimeoutMS: 20, ButtonText: "Next"})
				result := tr.Events[len(tr.Events)-1].Output
				if elapsed := time.Since(start); elapsed != tc.elapsed || !errors.Is(err, tc.wantErr) || len(transport.clickCalls) != tc.clicks || result.Type != tc.result {
					t.Errorf("elapsed=%s err=%v clicks=%d event=%s, want %s %v %d %s", elapsed, err, len(transport.clickCalls), result.Type, tc.elapsed, tc.wantErr, tc.clicks, tc.result)
				}
				if tc.wantErr != nil && result.Snapshot != nil && len(result.Snapshot.Messages) > 0 && result.Snapshot.Messages[0].ID == 2 {
					t.Errorf("accepted late observation in failed result: %+v", result.Snapshot)
				}
				if tc.wantErr != nil && runner.lastState != nil && len(runner.lastState.Messages) > 0 && runner.lastState.Messages[0].ID == 2 {
					t.Errorf("replaced last known state with a late observation: %+v", runner.lastState)
				}
			})
		})
	}
}
