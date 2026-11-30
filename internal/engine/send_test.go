package engine

import (
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
)

func TestApplyReaction(t *testing.T) {
	start := []model.Reaction{
		{Emoji: "❤️", ParticipantIDs: []string{"sam"}},
		{Emoji: "😂", ParticipantIDs: []string{"me"}, FromMe: true},
	}
	// Adding a heart moves my reaction from 😂 to ❤️ (one reaction per person).
	got := applyReaction(start, "me", "❤️", gmproto.SendReactionRequest_ADD)
	if len(got) != 1 || got[0].Emoji != "❤️" || len(got[0].ParticipantIDs) != 2 || !got[0].FromMe {
		t.Fatalf("add: %+v", got)
	}
	if len(start[0].ParticipantIDs) != 1 {
		t.Fatal("applyReaction modified its input")
	}
	got = applyReaction(got, "me", "❤️", gmproto.SendReactionRequest_REMOVE)
	if len(got) != 1 || got[0].FromMe || len(got[0].ParticipantIDs) != 1 {
		t.Fatalf("remove: %+v", got)
	}
	got = applyReaction(nil, "me", "👍", gmproto.SendReactionRequest_SWITCH)
	if len(got) != 1 || got[0].Emoji != "👍" || !got[0].FromMe {
		t.Fatalf("new: %+v", got)
	}
}

func TestPreviewText(t *testing.T) {
	cases := []struct {
		m    model.Message
		want string
	}{
		{model.Message{Text: "hi"}, "hi"},
		{model.Message{Attachments: []model.Attachment{{Mime: "image/jpeg"}}}, "Photo"},
		{model.Message{Attachments: []model.Attachment{{Mime: "video/mp4"}}}, "Video"},
		{model.Message{Attachments: []model.Attachment{{Mime: "application/pdf"}}}, "Attachment"},
	}
	for _, c := range cases {
		if got := previewText(c.m); got != c.want {
			t.Errorf("previewText(%+v) = %q, want %q", c.m, got, c.want)
		}
	}
}
