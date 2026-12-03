package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/convert"
	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

const (
	syncConversationCount = 100 // conversations listed on each sync
	syncRecentCount       = 30  // conversations whose recent messages we prefetch
	syncMessageCount      = 30  // messages fetched per conversation
	catchUpPageCount      = 50  // messages per extra page, when more than that were missed
	catchUpMaxPages       = 10
)

// fullSync refreshes the conversation list, then fetches recent messages for
// the conversations that changed since we last looked. Safe to call often;
// concurrent calls collapse into one.
func (e *Engine) fullSync(ctx context.Context) {
	if !e.syncing.CompareAndSwap(false, true) {
		return
	}
	defer e.syncing.Store(false)
	cli := e.currentClient()
	if cli == nil {
		return
	}
	e.rpc.Emit("sync", map[string]any{"phase": "conversations", "done": 0, "total": 0})

	var resp *gmproto.ListConversationsResponse
	var err error
	for attempt := 1; attempt <= 6; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		resp, err = cli.ListConversations(callCtx, &gmproto.ListConversationsRequest{
			Count:  syncConversationCount,
			Folder: gmproto.ListConversationsRequest_INBOX,
		})
		cancel()
		if err == nil || ctx.Err() != nil {
			break
		}
		e.log.Debug().Err(err).Int("attempt", attempt).Msg("list conversations failed, retrying")
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
	}
	if err != nil {
		e.log.Warn().Err(err).Msg("couldn't list conversations")
		return
	}

	type job struct{ id string }
	var jobs []job
	for i, c := range resp.GetConversations() {
		mc := e.storeConversation(ctx, c)
		if i >= syncRecentCount || mc.Archived || mc.ID == "" {
			continue
		}
		synced, _ := e.store.MessagesSyncedTS(ctx, mc.ID)
		count, _ := e.store.CountMessages(ctx, mc.ID)
		if count == 0 || synced < mc.LastTS {
			jobs = append(jobs, job{mc.ID})
		}
	}
	for i, j := range jobs {
		e.rpc.Emit("sync", map[string]any{"phase": "messages", "done": i, "total": len(jobs)})
		if err := e.fetchRecent(ctx, j.id, syncMessageCount); err != nil {
			e.log.Warn().Err(err).Str("conversation_id", j.id).Msg("couldn't fetch recent messages")
		}
		if ctx.Err() != nil {
			return
		}
	}
	e.rpc.Emit("sync", map[string]any{"phase": "done", "done": len(jobs), "total": len(jobs)})
	e.log.Info().Int("conversations", len(resp.GetConversations())).Int("refreshed", len(jobs)).Msg("sync finished")
}

// fetchRecent pulls the newest messages of one conversation from the phone,
// going back to where the last fetch ended so a long gap leaves no hole.
func (e *Engine) fetchRecent(ctx context.Context, convID string, count int) error {
	if _, busy := e.fetching.LoadOrStore(convID, struct{}{}); busy {
		return nil
	}
	defer e.fetching.Delete(convID)
	cli := e.currentClient()
	if cli == nil {
		return rpc.Errorf(rpc.CodeNotConnected, "Not connected to your phone.")
	}
	synced, _ := e.store.MessagesSyncedTS(ctx, convID)
	var cursor *gmproto.Cursor
	for page := 0; page < catchUpMaxPages; page++ {
		callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		resp, err := cli.FetchMessages(callCtx, convID, int64(count), cursor)
		cancel()
		if err != nil {
			return err
		}
		for _, m := range resp.GetMessages() {
			e.storeMessage(ctx, m, false)
		}
		if cursor = nextCatchUpPage(resp.GetMessages(), cursor, synced); cursor == nil {
			break
		}
		count = catchUpPageCount
	}
	if conv, _, err := e.store.GetConversation(ctx, convID); err == nil {
		_ = e.store.SetMessagesSyncedTS(ctx, convID, conv.LastTS)
	}
	return nil
}

// nextCatchUpPage is where to continue after a page of messages, or nil once
// they reach back to synced, the time of the last fetch (0: never fetched).
func nextCatchUpPage(page []*gmproto.Message, prev *gmproto.Cursor, synced int64) *gmproto.Cursor {
	var oldest *gmproto.Message
	for _, m := range page {
		if convert.FillMessageIDs(m) && (oldest == nil || m.GetTimestamp() < oldest.GetTimestamp()) {
			oldest = m
		}
	}
	if oldest == nil || synced == 0 {
		return nil
	}
	ts := convert.MicroToMilli(oldest.GetTimestamp())
	if ts <= synced || (prev != nil && ts >= prev.LastItemTimestamp) {
		return nil
	}
	return &gmproto.Cursor{LastItemID: oldest.GetMessageID(), LastItemTimestamp: ts}
}

// loadOlder fetches the page of messages before the oldest one we have.
func (e *Engine) loadOlder(ctx context.Context, convID string, count int) (int, bool, error) {
	cli, err := e.requireClient()
	if err != nil {
		return 0, false, err
	}
	var cursor *gmproto.Cursor
	oldestID, oldestTS, err := e.store.OldestMessage(ctx, convID)
	if err == nil {
		cursor = &gmproto.Cursor{LastItemID: oldestID, LastItemTimestamp: oldestTS}
	} else if !errors.Is(err, store.ErrNotFound) {
		return 0, false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	resp, err := cli.FetchMessages(callCtx, convID, int64(count), cursor)
	cancel()
	if err != nil {
		return 0, false, err
	}
	added := 0
	for _, m := range resp.GetMessages() {
		// The phone can include the cursor message itself, or newer ones.
		if cursor != nil && convert.MicroToMilli(m.GetTimestamp()) >= oldestTS {
			continue
		}
		if e.storeMessage(ctx, m, false) {
			added++
		}
	}
	return added, len(resp.GetMessages()) > 0 && added > 0, nil
}

// storeConversation returns a conversation with an empty ID, and stores
// nothing, if the phone didn't say which conversation it is.
func (e *Engine) storeConversation(ctx context.Context, c *gmproto.Conversation) model.Conversation {
	if !convert.FillConversationIDs(c) {
		e.log.Warn().Msg("ignored a conversation without an ID")
		return model.Conversation{}
	}
	mc := convert.Conversation(c)
	if convert.IsHiddenConversation(c) {
		mc.Archived = true
	}
	mc.Participants = convert.NormalizeParticipants(mc.Participants, e.isSelf, e.selfNumbersCopy())
	raw, _ := proto.Marshal(c)
	if err := e.store.UpsertConversation(ctx, mc, raw); err != nil {
		e.log.Err(err).Str("conversation_id", mc.ID).Msg("failed to store conversation")
		return mc
	}
	e.noteSelf(ctx, mc)
	e.rpc.Emit("conversation.upsert", map[string]any{"conversation": mc})
	return mc
}

// fetchSpam asks Google for its Spam & blocked folder, so Spam lists what the
// phone has there (status changes only tell us about conversations that move
// while Texts is running). Best effort: offline, Spam shows what's stored.
func (e *Engine) fetchSpam(ctx context.Context) {
	cli := e.currentClient()
	if cli == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := cli.ListConversations(callCtx, &gmproto.ListConversationsRequest{
		Count:  100,
		Folder: gmproto.ListConversationsRequest_SPAM_BLOCKED,
	})
	if err != nil {
		e.log.Debug().Err(err).Msg("couldn't list spam")
		return
	}
	for _, c := range resp.GetConversations() {
		if convert.FolderOf(c.GetStatus()) == "" {
			// Listed as spam, whatever its own status says.
			c.Status = gmproto.ConversationStatus_SPAM_FOLDER
		}
		e.storeConversation(ctx, c)
	}
}

func (e *Engine) onConversation(ctx context.Context, c *gmproto.Conversation) {
	mc := e.storeConversation(ctx, c)
	if mc.ID == "" || mc.LatestMessageID == "" || mc.Archived {
		return
	}
	// The message event usually arrives on its own right after. If it doesn't,
	// fetch the conversation's recent messages ourselves.
	go func() {
		time.Sleep(3 * time.Second)
		if _, _, err := e.store.GetMessage(ctx, mc.LatestMessageID); errors.Is(err, store.ErrNotFound) && !e.syncing.Load() {
			if err := e.fetchRecent(ctx, mc.ID, 10); err != nil {
				e.log.Debug().Err(err).Str("conversation_id", mc.ID).Msg("catch-up fetch failed")
			}
		}
	}()
}

// storeMessage converts and saves one message from the phone and tells the
// app. With updatePreview, the conversation's preview line is updated too
// (live events; syncs get fresh conversation records anyway). It reports
// whether the message was stored.
func (e *Engine) storeMessage(ctx context.Context, m *gmproto.Message, updatePreview bool) bool {
	if !convert.FillMessageIDs(m) {
		e.log.Warn().Msg("ignored a message without an ID")
		return false
	}
	conv, _, convErr := e.store.GetConversation(ctx, m.GetConversationID())
	isMe := func(id string) bool {
		if e.isSelf(id) {
			return true
		}
		for _, p := range conv.Participants {
			if p.ID == id {
				return p.IsMe
			}
		}
		return false
	}
	nameOf := func(id string) string {
		for _, p := range conv.Participants {
			if p.ID == id {
				if p.FirstName != "" {
					return p.FirstName
				}
				return p.Name
			}
		}
		return ""
	}
	mm, action := convert.Message(m, isMe, nameOf)
	switch action {
	case convert.Skip:
		return false
	case convert.Delete:
		if convID, err := e.store.DeleteMessage(ctx, mm.ID); err == nil {
			e.rpc.Emit("message.delete", map[string]any{"conversation_id": convID, "message_id": mm.ID})
		}
		return false
	}
	raw, _ := proto.Marshal(m)
	// Google doesn't say when a message was read, so note when we see it
	// change to read, and keep that time on later updates.
	if prev, _, err := e.store.GetMessage(ctx, mm.ID); err == nil {
		if prev.ReadTS > 0 {
			mm.ReadTS = prev.ReadTS
		} else if mm.Status == model.StatusRead && prev.Status != model.StatusRead {
			mm.ReadTS = time.Now().UnixMilli()
		}
	} else if mm.TmpID != "" && mm.Status == model.StatusRead {
		mm.ReadTS = time.Now().UnixMilli()
	}
	if mm.TmpID != "" {
		// The phone has its own copy now, so a retry would resend from that.
		_ = e.store.DeletePendingSend(ctx, mm.TmpID)
	}
	if err := e.store.UpsertMessage(ctx, mm, raw); err != nil {
		e.log.Err(err).Str("message_id", mm.ID).Msg("failed to store message")
		return false
	}
	e.rpc.Emit("message.upsert", map[string]any{"message": mm})
	if updatePreview && convErr == nil && mm.TS >= conv.LastTS {
		e.setPreview(ctx, conv, mm, nameOf(mm.SenderID))
	}
	return true
}

func (e *Engine) setPreview(ctx context.Context, conv model.Conversation, m model.Message, senderName string) {
	conv.LastTS = m.TS
	conv.Preview = model.Preview{Text: previewText(m), FromMe: m.FromMe}
	if conv.IsGroup && !m.FromMe {
		conv.Preview.SenderName = senderName
	}
	if err := e.store.UpsertConversation(ctx, conv, nil); err != nil {
		e.log.Err(err).Msg("failed to update conversation preview")
		return
	}
	e.rpc.Emit("conversation.upsert", map[string]any{"conversation": conv})
}

func previewText(m model.Message) string {
	if m.Text != "" {
		return m.Text
	}
	if len(m.Attachments) > 0 {
		mime := m.Attachments[0].Mime
		switch {
		case strings.HasPrefix(mime, "image/"):
			return "Photo"
		case strings.HasPrefix(mime, "video/"):
			return "Video"
		case strings.HasPrefix(mime, "audio/"):
			return "Audio Message"
		}
		return "Attachment"
	}
	return m.Subject
}
