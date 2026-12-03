package engine

import (
	"context"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
)

// The phone can send a message back without IDs in the usual fields. It has
// to replace the pending bubble in its own chat, not start another one.
func TestSentMessageWithoutUsualIDsStaysInItsChat(t *testing.T) {
	te := newTestEngine(t)
	ctx := context.Background()
	conv := &gmproto.Conversation{Name: "Sam", SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "12"}}
	if mc := te.storeConversation(ctx, conv); mc.ID != "12" {
		t.Fatalf("conversation stored as %q", mc.ID)
	}
	te.storePending(ctx, model.Message{ID: "tmp_1", TmpID: "tmp_1", ConversationID: "12", FromMe: true, TS: 1, Text: "hi", Status: model.StatusSending})

	echo := &gmproto.Message{
		TmpID: "tmp_1", Timestamp: 2_000, Type: 4,
		AnotherMessageID:  &gmproto.AnotherMessageID{MessageID: "345"},
		SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "12"},
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE},
		MessageInfo: []*gmproto.MessageInfo{{Data: &gmproto.MessageInfo_MessageContent{
			MessageContent: &gmproto.MessageContent{Content: "hi"}}}},
	}
	if !te.storeMessage(ctx, echo, true) {
		t.Fatal("the phone's copy was dropped")
	}
	te.storeMessage(ctx, &gmproto.Message{TmpID: "tmp_1"}, true)
	te.storeConversation(ctx, &gmproto.Conversation{Name: "No ID"})

	convs, _ := te.store.ListConversations(ctx, 10)
	msgs, _, _ := te.store.ListMessages(ctx, "12", 0, 10)
	if len(convs) != 1 || len(msgs) != 1 || msgs[0].ID != "345" {
		t.Fatalf("%d conversations, messages %+v", len(convs), msgs)
	}
}

func TestNextCatchUpPage(t *testing.T) {
	// Timestamps from the phone are in microseconds, ours in milliseconds.
	page := []*gmproto.Message{
		{MessageID: "3", ConversationID: "c", Timestamp: 300_000},
		{MessageID: "2", ConversationID: "c", Timestamp: 200_000},
	}
	next := nextCatchUpPage(page, nil, 100)
	if next == nil || next.LastItemID != "2" || next.LastItemTimestamp != 200 {
		t.Fatalf("a gap before this page: got %v", next)
	}
	if nextCatchUpPage(page, nil, 200) != nil {
		t.Error("kept going after reaching the last fetch")
	}
	if nextCatchUpPage(page, nil, 0) != nil {
		t.Error("fetched the whole history of a conversation we never fetched")
	}
	if nextCatchUpPage(nil, next, 100) != nil || nextCatchUpPage(page, next, 100) != nil {
		t.Error("kept going without getting older messages")
	}
}
