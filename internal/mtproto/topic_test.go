package mtproto

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/tg"
)

func TestPinnedSearchRequestSetsTopMsgIDForTopic(t *testing.T) {
	target := resolvedTarget{InputPeer: &tg.InputPeerSelf{}}

	req := pinnedSearchRequest(target, 123)
	if got, ok := req.GetTopMsgID(); !ok || got != 123 {
		t.Fatalf("TopMsgID = %d ok=%t, want 123 true", got, ok)
	}

	req = pinnedSearchRequest(target, 0)
	if got, ok := req.GetTopMsgID(); ok || got != 0 {
		t.Fatalf("TopMsgID = %d ok=%t, want 0 false", got, ok)
	}
}

func TestTopicRepliesRequestUsesMessageThreadID(t *testing.T) {
	target := resolvedTarget{InputPeer: &tg.InputPeerSelf{}}

	req := topicRepliesRequest(target, 123, 50)
	if req.MsgID != 123 {
		t.Fatalf("MsgID = %d, want 123", req.MsgID)
	}
	if req.Limit != 50 {
		t.Fatalf("Limit = %d, want 50", req.Limit)
	}
}

func TestResolveUserIDReadsPrivatePeerAndRejectsSameIDGroup(t *testing.T) {
	mock := newTestInvoker(t)
	session := &Session{raw: tg.NewClient(mock), selfID: 42, cache: map[string]resolvedTarget{}}
	user := &tg.User{ID: 900, Bot: true}
	user.SetAccessHash(12)
	mock.expect(func(input bin.Encoder) {
		request, ok := input.(*tg.ContactsResolveUsernameRequest)
		if !ok || request.Username != "test_bot" {
			t.Fatalf("unexpected identity request %T", input)
		}
	}, tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: 900}, Users: []tg.UserClass{user}})
	mock.expect(func(input bin.Encoder) {
		request, ok := input.(*tg.ContactsResolveUsernameRequest)
		if !ok || request.Username != "wrong_group" {
			t.Fatalf("unexpected identity request %T", input)
		}
	}, tg.ContactsResolvedPeer{Peer: &tg.PeerChat{ChatID: 900}, Chats: []tg.ChatClass{&tg.Chat{ID: 900}}})
	for _, alias := range []string{"@test_bot", "900"} {
		if id, err := session.ResolveUserID(t.Context(), alias); id != 900 || err != nil {
			t.Fatalf("ResolveUserID(%q) = %d, %v", alias, id, err)
		}
	}
	if id, err := session.ResolveUserID(t.Context(), "@wrong_group"); id != 0 || err == nil {
		t.Fatalf("group with same numeric ID was accepted: %d, %v", id, err)
	}
	if session.SelfID() != 42 || len(mock.expectations) != 0 {
		t.Fatalf("self=%d, pending RPCs=%d", session.SelfID(), len(mock.expectations))
	}
}

func TestSendTextInTopicUsesReplyToThreadStarter(t *testing.T) {
	mock := newTestInvoker(t)
	raw := tg.NewClient(mock)
	session := topicTestSession(raw)

	mock.expect(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesSendMessageRequest)
		if !ok {
			t.Fatalf("request type = %T, want *tg.MessagesSendMessageRequest", b)
		}
		reply, ok := req.ReplyTo.(*tg.InputReplyToMessage)
		if !ok {
			t.Fatalf("ReplyTo type = %T, want *tg.InputReplyToMessage", req.ReplyTo)
		}
		if reply.ReplyToMsgID != 123 {
			t.Fatalf("ReplyToMsgID = %d, want 123", reply.ReplyToMsgID)
		}
		if req.Message != "hello" {
			t.Fatalf("Message = %q, want hello", req.Message)
		}
	}, &tg.Updates{})

	if err := session.SendText(context.Background(), "@group", 123, "hello"); err != nil {
		t.Fatalf("SendText() error = %v", err)
	}
	mock.done()
}

func TestSendTextWithoutTopicLeavesReplyToEmpty(t *testing.T) {
	mock := newTestInvoker(t)
	raw := tg.NewClient(mock)
	session := topicTestSession(raw)

	mock.expect(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesSendMessageRequest)
		if !ok {
			t.Fatalf("request type = %T, want *tg.MessagesSendMessageRequest", b)
		}
		if req.ReplyTo != nil {
			t.Fatalf("ReplyTo = %+v, want nil", req.ReplyTo)
		}
	}, &tg.Updates{})

	if err := session.SendText(context.Background(), "@group", 0, "hello"); err != nil {
		t.Fatalf("SendText() error = %v", err)
	}
	mock.done()
}

func TestSyncChatInTopicUsesRepliesAndPinnedSearchTopMsgID(t *testing.T) {
	mock := newTestInvoker(t)
	raw := tg.NewClient(mock)
	session := topicTestSession(raw)

	mock.expect(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesGetRepliesRequest)
		if !ok {
			t.Fatalf("request type = %T, want *tg.MessagesGetRepliesRequest", b)
		}
		if req.MsgID != 123 || req.Limit != 50 {
			t.Fatalf("unexpected replies request: %+v", req)
		}
	}, &tg.MessagesMessages{
		Messages: []tg.MessageClass{
			&tg.Message{ID: 2, Date: 1, Message: "topic msg"},
		},
	})
	mock.expect(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesSearchRequest)
		if !ok {
			t.Fatalf("request type = %T, want *tg.MessagesSearchRequest", b)
		}
		if got, ok := req.GetTopMsgID(); !ok || got != 123 {
			t.Fatalf("TopMsgID = %d ok=%t, want 123 true", got, ok)
		}
	}, &tg.MessagesMessages{})

	snapshot, err := session.SyncChat(context.Background(), "@group", 123, 50)
	if err != nil {
		t.Fatalf("SyncChat() error = %v", err)
	}
	if snapshot.MessageThreadID != 123 {
		t.Fatalf("MessageThreadID = %d, want 123", snapshot.MessageThreadID)
	}
	if len(snapshot.Messages) != 1 || snapshot.Messages[0].ID != 2 {
		t.Fatalf("unexpected messages: %+v", snapshot.Messages)
	}
	mock.done()
}

func topicTestSession(raw *tg.Client) *Session {
	return &Session{
		raw:    raw,
		sender: message.NewSender(raw),
		cache: map[string]resolvedTarget{
			"@group": {
				Raw:       "@group",
				Display:   "@group",
				PeerID:    42,
				InputPeer: &tg.InputPeerSelf{},
			},
		},
		pinnedCache: map[pinnedCacheKey]pinnedCacheEntry{},
	}
}

type testInvoker struct {
	t            *testing.T
	expectations []invokeExpectation
}

type invokeExpectation struct {
	check  func(bin.Encoder)
	result any
}

func newTestInvoker(t *testing.T) *testInvoker {
	t.Helper()
	return &testInvoker{t: t}
}

func (i *testInvoker) expect(check func(bin.Encoder), result any) {
	i.expectations = append(i.expectations, invokeExpectation{check: check, result: result})
}

func (i *testInvoker) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	i.t.Helper()
	if len(i.expectations) == 0 {
		i.t.Fatalf("unexpected request: %T", input)
	}
	expectation := i.expectations[0]
	i.expectations = i.expectations[1:]
	expectation.check(input)

	switch out := output.(type) {
	case *tg.UpdatesBox:
		result, ok := expectation.result.(tg.UpdatesClass)
		if !ok {
			i.t.Fatalf("result type = %T, want tg.UpdatesClass", expectation.result)
		}
		out.Updates = result
	case *tg.MessagesMessagesBox:
		result, ok := expectation.result.(tg.MessagesMessagesClass)
		if !ok {
			i.t.Fatalf("result type = %T, want tg.MessagesMessagesClass", expectation.result)
		}
		out.Messages = result
	case *tg.ContactsResolvedPeer:
		*out = expectation.result.(tg.ContactsResolvedPeer)
	default:
		i.t.Fatalf("output type = %T", output)
	}
	return nil
}

func (i *testInvoker) done() {
	i.t.Helper()
	if len(i.expectations) != 0 {
		i.t.Fatalf("unused expectations: %d", len(i.expectations))
	}
}
