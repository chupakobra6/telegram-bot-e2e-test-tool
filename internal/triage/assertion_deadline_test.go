package triage

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/igor/telegram-bot-e2e-test-tool/internal/engine"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/protocol"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/state"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/transcript"
)

type assertionReadTransport struct {
	engine.Transport
	delay        time.Duration
	ignoreCancel bool
	text         string
}

func (r assertionReadTransport) SyncChat(ctx context.Context, chat string, thread, _ int) (state.ChatState, error) {
	if r.ignoreCancel {
		time.Sleep(r.delay)
	} else {
		select {
		case <-ctx.Done():
			return state.ChatState{}, ctx.Err()
		case <-time.After(r.delay):
		}
	}
	return state.ChatState{Target: chat, MessageThreadID: thread, Messages: []state.VisibleMessage{
		{ID: 1, Text: r.text},
	}}, nil
}

func TestTextAssertionDeadlineReceipt(t *testing.T) {
	const expected = "expected phrase"
	for _, assertion := range []struct {
		action   string
		matching string
		mismatch string
	}{
		{"assert_visible_text", expected, "other phrase"},
		{"assert_not_visible_text", "other phrase", expected},
	} {
		for _, tc := range []struct {
			name        string
			transport   assertionReadTransport
			cancelAfter time.Duration
			elapsed     time.Duration
			execution   string
			property    string
			event       string
			snapshot    bool
			wantErr     error
		}{
			{name: "timely_match", transport: assertionReadTransport{delay: 5 * time.Millisecond, text: assertion.matching},
				elapsed: 5 * time.Millisecond, execution: "passed", property: "assertions_passed", event: "state_snapshot", snapshot: true},
			{name: "timely_mismatch", transport: assertionReadTransport{delay: 5 * time.Millisecond, text: assertion.mismatch},
				elapsed: 20 * time.Millisecond, execution: "failed", property: "assertions_failed", event: "timeout", snapshot: true},
			{name: "cancellable_read", transport: assertionReadTransport{delay: 80 * time.Millisecond, text: assertion.matching},
				elapsed: 20 * time.Millisecond, execution: "failed", property: "unknown", event: "timeout", wantErr: context.DeadlineExceeded},
			{name: "late_snapshot", transport: assertionReadTransport{delay: 80 * time.Millisecond, ignoreCancel: true, text: assertion.matching},
				elapsed: 80 * time.Millisecond, execution: "failed", property: "unknown", event: "timeout", wantErr: context.DeadlineExceeded},
			{name: "external_cancel", transport: assertionReadTransport{delay: 80 * time.Millisecond, text: assertion.matching},
				cancelAfter: 10 * time.Millisecond, elapsed: 10 * time.Millisecond, execution: "failed", property: "unknown", event: "error", wantErr: context.Canceled},
		} {
			t.Run(assertion.action+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if tc.cancelAfter > 0 {
						time.AfterFunc(tc.cancelAfter, cancel)
					}
					tr := transcript.New()
					runner := engine.New(tc.transport, tr, io.Discard, 50, 30*time.Millisecond)
					cmd := protocol.Command{ID: "check", Chat: "@synthetic", Action: assertion.action, Text: expected, TimeoutMS: 20}
					start := time.Now()
					err := runner.Execute(ctx, cmd)
					if elapsed := time.Since(start); elapsed != tc.elapsed {
						t.Errorf("elapsed = %s, want %s", elapsed, tc.elapsed)
					}
					var product *engine.ProductFailure
					if tc.property == "assertions_failed" {
						if !errors.As(err, &product) {
							t.Errorf("assertion error = %v, want ProductFailure", err)
						}
					} else if !errors.Is(err, tc.wantErr) {
						t.Errorf("assertion error = %v, want %v", err, tc.wantErr)
					}
					row := BuildSummaryRow(tr, "synthetic.jsonl", "deadline", "", "", "", "", err)
					if row.ExecutionStatus != tc.execution || row.PropertyStatus != tc.property {
						t.Errorf("receipt = %s/%s, want %s/%s", row.ExecutionStatus, row.PropertyStatus, tc.execution, tc.property)
					}
					if len(tr.Events) != 2 || tr.Events[1].Output == nil {
						t.Fatalf("expected one result event, got %+v", tr.Events)
					}
					result := tr.Events[1].Output
					if result.Type != tc.event || (result.Snapshot != nil) != tc.snapshot {
						t.Fatalf("event = %s, snapshot = %t, want %s, %t", result.Type, result.Snapshot != nil, tc.event, tc.snapshot)
					}
					if result.Snapshot != nil && (len(result.Snapshot.Messages) != 1 || result.Snapshot.Messages[0].Text != tc.transport.text) {
						t.Errorf("event has unexpected snapshot: %+v", result.Snapshot)
					}
				})
			})
		}
	}
}
