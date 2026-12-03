package convert

import (
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

func TestFillConversationIDs(t *testing.T) {
	c := &gmproto.Conversation{
		SomeKindOfGroupID:      &gmproto.SomeKindOfGroupID{ConversationID: "12"},
		LatestMessageAnotherID: &gmproto.AnotherMessageID{MessageID: "345"},
	}
	if !FillConversationIDs(c) || c.ConversationID != "12" || c.LatestMessageID != "345" {
		t.Fatalf("got %q, %q", c.ConversationID, c.LatestMessageID)
	}
	c = &gmproto.Conversation{ConversationID: "7", LatestMessageID: "8",
		SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "12"}}
	if !FillConversationIDs(c) || c.ConversationID != "7" || c.LatestMessageID != "8" {
		t.Fatal("an ID in the usual field was replaced")
	}
	if FillConversationIDs(&gmproto.Conversation{}) || FillConversationIDs(nil) {
		t.Fatal("a conversation without any ID was accepted")
	}
}

func TestFillMessageIDs(t *testing.T) {
	m := &gmproto.Message{
		AnotherMessageID:  &gmproto.AnotherMessageID{MessageID: "345"},
		SomeKindOfGroupID: &gmproto.SomeKindOfGroupID{ConversationID: "12"},
	}
	if !FillMessageIDs(m) || m.MessageID != "345" || m.ConversationID != "12" {
		t.Fatalf("got %q, %q", m.MessageID, m.ConversationID)
	}
	if FillMessageIDs(&gmproto.Message{MessageID: "1"}) || FillMessageIDs(nil) {
		t.Fatal("a message without a conversation was accepted")
	}
}
