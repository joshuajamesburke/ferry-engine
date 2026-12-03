package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"androidmessenger/engine/internal/model"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestConversationsNewestFirstAndArchivedHidden(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for _, c := range []model.Conversation{
		{ID: "a", Name: "Old", LastTS: 100},
		{ID: "b", Name: "New", LastTS: 300, DefaultOutgoingID: "me1"},
		{ID: "c", Name: "Archived", LastTS: 500, Archived: true},
	} {
		if err := s.UpsertConversation(ctx, c, nil); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.ListConversations(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "b" || list[1].ID != "a" {
		t.Fatalf("got %+v", list)
	}
	// Upsert without an outgoing id keeps the stored one.
	if err := s.UpsertConversation(ctx, model.Conversation{ID: "b", Name: "New", LastTS: 301}, nil); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.GetConversation(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	if c.DefaultOutgoingID != "me1" || c.LastTS != 301 {
		t.Fatalf("got %+v", c)
	}
	if _, _, err := s.GetConversation(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestPendingSendReplacedByEcho(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	pending := model.Message{ID: "tmp_1", TmpID: "tmp_1", ConversationID: "c", TS: 10, Text: "hi", Status: model.StatusSending}
	if err := s.UpsertMessage(ctx, pending, nil); err != nil {
		t.Fatal(err)
	}
	echo := model.Message{ID: "999", TmpID: "tmp_1", ConversationID: "c", TS: 11, Text: "hi", Status: model.StatusSent}
	if err := s.UpsertMessage(ctx, echo, []byte{1}); err != nil {
		t.Fatal(err)
	}
	msgs, _, err := s.ListMessages(ctx, "c", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].ID != "999" || msgs[0].Status != model.StatusSent {
		t.Fatalf("got %+v", msgs)
	}
	byTmp, err := s.GetMessageByTmpID(ctx, "tmp_1")
	if err != nil || byTmp.ID != "999" {
		t.Fatalf("got %+v, %v", byTmp, err)
	}
	// A later update without tmp_id keeps it.
	echo.TmpID = ""
	echo.Status = model.StatusRead
	if err := s.UpsertMessage(ctx, echo, nil); err != nil {
		t.Fatal(err)
	}
	if byTmp, err = s.GetMessageByTmpID(ctx, "tmp_1"); err != nil || byTmp.Status != model.StatusRead {
		t.Fatalf("got %+v, %v", byTmp, err)
	}
	if _, raw, _ := s.GetMessage(ctx, "999"); len(raw) != 1 {
		t.Fatalf("raw was dropped by an update without raw")
	}
}

func TestListMessagesPaging(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for i := 1; i <= 5; i++ {
		m := model.Message{ID: string(rune('0' + i)), ConversationID: "c", TS: int64(i * 10)}
		if err := s.UpsertMessage(ctx, m, nil); err != nil {
			t.Fatal(err)
		}
	}
	page, more, err := s.ListMessages(ctx, "c", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !more || len(page) != 2 || page[0].TS != 40 || page[1].TS != 50 {
		t.Fatalf("newest page: %+v more=%v", page, more)
	}
	page, more, err = s.ListMessages(ctx, "c", 40, 10)
	if err != nil {
		t.Fatal(err)
	}
	if more || len(page) != 3 || page[0].TS != 10 || page[2].TS != 30 {
		t.Fatalf("older page: %+v more=%v", page, more)
	}
	id, ts, err := s.OldestMessage(ctx, "c")
	if err != nil || id != "1" || ts != 10 {
		t.Fatalf("oldest: %s %d %v", id, ts, err)
	}
	conv, err := s.DeleteMessage(ctx, "1")
	if err != nil || conv != "c" {
		t.Fatalf("delete: %s %v", conv, err)
	}
}

func TestSearchEscapesWildcards(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	_ = s.UpsertMessage(ctx, model.Message{ID: "1", ConversationID: "c", TS: 1, Text: "50% off today"}, nil)
	_ = s.UpsertMessage(ctx, model.Message{ID: "2", ConversationID: "c", TS: 2, Text: "500 people"}, nil)
	got, err := s.SearchMessages(ctx, "0%", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("got %+v", got)
	}
	got, _ = s.SearchMessages(ctx, "PEOPLE", 10)
	if len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("case-insensitive search failed: %+v", got)
	}
}

func TestFolders(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for _, c := range []model.Conversation{
		{ID: "inbox", LastTS: 100},
		{ID: "archived", LastTS: 200, Archived: true},
		{ID: "spam-old", LastTS: 300, Archived: true, Folder: model.FolderSpam},
		{ID: "spam-new", LastTS: 400, Archived: true, Folder: model.FolderSpam},
		{ID: "trash", LastTS: 500, Archived: true, Folder: model.FolderDeleted},
	} {
		if err := s.UpsertConversation(ctx, c, nil); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(list []model.Conversation, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, c := range list {
			out = append(out, c.ID)
		}
		return out
	}
	if got := ids(s.ListFolder(ctx, model.FolderSpam, 10)); len(got) != 2 || got[0] != "spam-new" || got[1] != "spam-old" {
		t.Errorf("spam = %v, want spam-new, spam-old", got)
	}
	if got := ids(s.ListFolder(ctx, model.FolderDeleted, 10)); len(got) != 1 || got[0] != "trash" {
		t.Errorf("deleted = %v, want trash", got)
	}
	if got := ids(s.ListConversations(ctx, 10)); len(got) != 1 || got[0] != "inbox" {
		t.Errorf("inbox = %v, want only inbox", got)
	}
	// Taken out of spam on the phone: back in the inbox, gone from Spam.
	if err := s.UpsertConversation(ctx, model.Conversation{ID: "spam-new", LastTS: 400}, nil); err != nil {
		t.Fatal(err)
	}
	if got := ids(s.ListFolder(ctx, model.FolderSpam, 10)); len(got) != 1 || got[0] != "spam-old" {
		t.Errorf("spam after moving one out = %v", got)
	}
}

func TestOpenRemovesRowsWithoutAnID(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "a"} {
		if err := s.UpsertConversation(ctx, model.Conversation{ID: id, LastTS: 1}, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertMessage(ctx, model.Message{ID: "m" + id, ConversationID: id, TS: 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if list, _ := s.ListConversations(ctx, 10); len(list) != 1 || list[0].ID != "a" {
		t.Fatalf("conversations: %+v", list)
	}
	if n, _ := s.CountMessages(ctx, ""); n != 0 {
		t.Fatalf("%d messages without a conversation left", n)
	}
	if n, _ := s.CountMessages(ctx, "a"); n != 1 {
		t.Fatalf("real message removed")
	}
}
