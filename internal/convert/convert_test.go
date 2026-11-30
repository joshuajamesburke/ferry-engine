package convert

import (
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
)

func text(s string) *gmproto.MessageInfo {
	return &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: s}}}
}

func msg(st gmproto.MessageStatusType, infos ...*gmproto.MessageInfo) *gmproto.Message {
	return &gmproto.Message{
		MessageID:      "m1",
		ConversationID: "c1",
		ParticipantID:  "p1",
		Timestamp:      1_762_550_000_123_456,
		MessageStatus:  &gmproto.MessageStatus{Status: st},
		MessageInfo:    infos,
		Type:           4,
	}
}

func me(id string) bool { return id == "self" }

func TestOutgoingStatuses(t *testing.T) {
	cases := map[gmproto.MessageStatusType]string{
		gmproto.MessageStatusType_OUTGOING_SENDING:        model.StatusSending,
		gmproto.MessageStatusType_OUTGOING_COMPLETE:       model.StatusSent,
		gmproto.MessageStatusType_OUTGOING_DELIVERED:      model.StatusDelivered,
		gmproto.MessageStatusType_OUTGOING_DISPLAYED:      model.StatusRead,
		gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC: model.StatusFailed,
	}
	for st, want := range cases {
		got, action := Message(msg(st, text("hi")), me, nil)
		if action != Store || got.Status != want || !got.FromMe {
			t.Errorf("%v: got status=%q fromMe=%v action=%v, want %q", st, got.Status, got.FromMe, action, want)
		}
	}
	failed, _ := Message(msg(gmproto.MessageStatusType_OUTGOING_FAILED_GENERIC, text("hi")), me, nil)
	if failed.FailureReason == "" {
		t.Error("failed message has no reason")
	}
}

func TestIncomingTextAndTimestamp(t *testing.T) {
	got, action := Message(msg(gmproto.MessageStatusType_INCOMING_COMPLETE, text("line 1"), text("line 2")), me, nil)
	if action != Store || got.FromMe || got.Status != model.StatusReceived {
		t.Fatalf("got %+v", got)
	}
	if got.Text != "line 1\nline 2" {
		t.Errorf("text = %q", got.Text)
	}
	if got.TS != 1_762_550_000_123 {
		t.Errorf("ts = %d, want milliseconds", got.TS)
	}
	if !got.IsRCS {
		t.Error("type 4 should be RCS")
	}
}

func TestDeletedAndDrafts(t *testing.T) {
	if _, a := Message(msg(gmproto.MessageStatusType_MESSAGE_DELETED), me, nil); a != Delete {
		t.Errorf("deleted: action %v", a)
	}
	if _, a := Message(msg(gmproto.MessageStatusType_OUTGOING_DRAFT, text("draft")), me, nil); a != Skip {
		t.Errorf("draft: action %v", a)
	}
}

func TestTombstones(t *testing.T) {
	names := func(id string) string { return map[string]string{"p1": "Sam"}[id] }
	got, a := Message(msg(gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_LEFT), me, names)
	if a != Store || got.Kind != model.KindSystem || got.Text != "Sam left the conversation" {
		t.Errorf("left: %+v %v", got, a)
	}
	if _, a := Message(msg(gmproto.MessageStatusType_TOMBSTONE_PROTOCOL_SWITCH_TO_RCS), me, names); a != Skip {
		t.Errorf("protocol switch should be hidden, action %v", a)
	}
}

func TestAttachmentsAndReactions(t *testing.T) {
	m := msg(gmproto.MessageStatusType_INCOMING_COMPLETE,
		text("look"),
		&gmproto.MessageInfo{Data: &gmproto.MessageInfo_MediaContent{MediaContent: &gmproto.MediaContent{
			Format:     gmproto.MediaFormats_IMAGE_JPEG,
			MediaID:    "media1",
			MediaName:  "IMG.jpg",
			Size:       2048,
			Dimensions: &gmproto.Dimensions{Width: 640, Height: 480},
		}}},
	)
	m.Reactions = []*gmproto.ReactionEntry{
		{Data: &gmproto.ReactionData{Unicode: "❤️"}, ParticipantIDs: []string{"p1", "self"}},
		{Data: &gmproto.ReactionData{Unicode: "😂"}, ParticipantIDs: []string{"p1"}},
	}
	got, a := Message(m, me, nil)
	if a != Store || len(got.Attachments) != 1 {
		t.Fatalf("got %+v %v", got, a)
	}
	att := got.Attachments[0]
	if att.Index != 1 || att.Mime != "image/jpeg" || !att.Available || att.Width != 640 {
		t.Errorf("attachment %+v", att)
	}
	if len(got.Reactions) != 2 || !got.Reactions[0].FromMe || got.Reactions[1].FromMe {
		t.Errorf("reactions %+v", got.Reactions)
	}
}

func TestNormalizeParticipants(t *testing.T) {
	// Shaped like a real 1:1 chat: the user listed three times, one flagged.
	parts := []model.Participant{
		{ID: "265", Name: "Me", FormattedNumber: "(650) 555-0100", IsMe: true},
		{ID: "3", Name: "Daniel", Number: "+14085550199"},
		{ID: "1", Name: "Me", FormattedNumber: "(650) 555-0100"},
		{ID: "555", Name: "Me", Number: "+16505550100"},
		{ID: "3", Name: "Daniel", Number: "+14085550199"}, // same ID again
		{ID: "9", Name: "Daniel", FormattedNumber: "(408) 555-0199"}, // same person, other ID
		{ID: "e", Name: "x@example.com", Number: "x@example.com"},
	}
	got := NormalizeParticipants(parts, nil, nil)
	var others, me []string
	for _, p := range got {
		if p.IsMe {
			me = append(me, p.ID)
		} else {
			others = append(others, p.ID)
		}
	}
	if len(me) != 3 || len(others) != 2 || others[0] != "3" || others[1] != "e" {
		t.Fatalf("me=%v others=%v", me, others)
	}

	// Known self ID or SIM number with no IsMe flag in the list at all.
	got = NormalizeParticipants([]model.Participant{
		{ID: "7", Number: "+16505550100"},
		{ID: "8", Number: "+14085550199"},
		{ID: "42"},
	}, func(id string) bool { return id == "42" }, map[string]bool{"6505550100": true})
	if !got[0].IsMe || got[1].IsMe || !got[2].IsMe {
		t.Fatalf("got %+v", got)
	}
}

func TestNumberKey(t *testing.T) {
	for in, want := range map[string]string{
		"+1 (650) 555-0100": "6505550100",
		"16505550100":       "6505550100",
		"(650) 555-0100":    "6505550100",
		"+447700900123":     "447700900123",
		"55555":             "",
		"x@example.com":     "",
	} {
		if got := NumberKey(in, ""); got != want {
			t.Errorf("NumberKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConversation(t *testing.T) {
	c := Conversation(&gmproto.Conversation{
		ConversationID:       "c1",
		Name:                 "Sam Lee",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 2_000_000,
		Status:               gmproto.ConversationStatus_ARCHIVED,
		LatestMessage:        &gmproto.LatestMessage{DisplayContent: "hey", FromMe: 1},
		Participants: []*gmproto.Participant{{
			ID:       &gmproto.SmallInfo{ParticipantID: "p1", Number: "+15551234567"},
			FullName: "Sam Lee",
		}},
		DefaultOutgoingID: "self",
	})
	if !c.IsRCS || !c.Archived || c.LastTS != 2000 || !c.Preview.FromMe || c.Preview.Text != "hey" {
		t.Errorf("got %+v", c)
	}
	if len(c.Participants) != 1 || c.Participants[0].Number != "+15551234567" || c.DefaultOutgoingID != "self" {
		t.Errorf("participants %+v", c.Participants)
	}
}

func TestFolders(t *testing.T) {
	cases := map[gmproto.ConversationStatus]string{
		gmproto.ConversationStatus_ACTIVE:         "",
		gmproto.ConversationStatus_ARCHIVED:       "",
		gmproto.ConversationStatus_SPAM_FOLDER:    model.FolderSpam,
		gmproto.ConversationStatus_BLOCKED_FOLDER: model.FolderSpam,
		gmproto.ConversationStatus_TRASH_FOLDER:   model.FolderDeleted,
		gmproto.ConversationStatus_DELETED:        "", // gone for good
	}
	for status, want := range cases {
		c := Conversation(&gmproto.Conversation{ConversationID: "c", Status: status})
		if c.Folder != want {
			t.Errorf("%v: folder = %q, want %q", status, c.Folder, want)
		}
		if hidden := IsHiddenConversation(&gmproto.Conversation{Status: status}); want != "" && !hidden {
			t.Errorf("%v should be out of the inbox", status)
		}
	}
}
