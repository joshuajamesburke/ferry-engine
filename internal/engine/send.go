package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/util"

	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

const maxAttachmentBytes = 100 << 20

type attachmentParam struct {
	Path string `json:"path"`
	Mime string `json:"mime"`
	Name string `json:"name"`
}

type sendParams struct {
	ConversationID string            `json:"conversation_id"`
	Text           string            `json:"text"`
	Attachments    []attachmentParam `json:"attachments"`
	ReplyToID      string            `json:"reply_to_id"`
}

// outgoing is one message we're about to send: either one attachment or the text.
type outgoing struct {
	tmpID      string
	text       string
	attachment *attachmentParam
	replyTo    string
}

// send writes pending messages to the database right away (so the bubbles
// appear instantly), then delivers them in order in the background. Each
// attachment becomes its own message, followed by the text, as in Messages.
func (e *Engine) send(ctx context.Context, p sendParams) (any, error) {
	if p.ConversationID == "" || (p.Text == "" && len(p.Attachments) == 0) {
		return nil, rpc.Errorf(rpc.CodeBadParams, "conversation_id and text or attachments are required")
	}
	if _, err := e.requireClient(); err != nil {
		return nil, err
	}
	conv, _, err := e.store.GetConversation(ctx, p.ConversationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no such conversation")
	} else if err != nil {
		return nil, err
	}
	if conv.ReadOnly {
		return nil, rpc.Errorf(rpc.CodePhoneRejected, "You can't reply to this conversation.")
	}

	var items []outgoing
	var tmpIDs []string
	var last model.Message
	now := time.Now().UnixMilli()
	for i := range p.Attachments {
		a := p.Attachments[i]
		info, err := os.Stat(a.Path)
		if err != nil {
			return nil, rpc.Errorf(rpc.CodeBadParams, "can't read attachment %s", a.Path)
		} else if info.Size() > maxAttachmentBytes {
			return nil, rpc.Errorf(rpc.CodeBadParams, "attachment is larger than 100 MB")
		}
		if a.Name == "" {
			a.Name = filepath.Base(a.Path)
		}
		if a.Mime == "" {
			a.Mime = mime.TypeByExtension(filepath.Ext(a.Name))
		}
		tmp := util.GenerateTmpID()
		// Keep our own copy so media.get can show it before the phone echoes it back.
		if err := copyFile(a.Path, e.outgoingPath(tmp, 0)); err != nil {
			return nil, fmt.Errorf("copy attachment: %w", err)
		}
		a.Path = e.outgoingPath(tmp, 0)
		pending := model.Message{
			ID: tmp, TmpID: tmp, ConversationID: conv.ID, FromMe: true, TS: now + int64(len(items)),
			Kind: model.KindMessage, Status: model.StatusSending, IsRCS: conv.IsRCS,
			Attachments: []model.Attachment{{Index: 0, Name: a.Name, Mime: a.Mime, Size: info.Size(), Available: true}},
		}
		items = append(items, outgoing{tmpID: tmp, attachment: &a})
		tmpIDs = append(tmpIDs, tmp)
		last = pending
		e.storePending(ctx, pending)
	}
	if p.Text != "" {
		tmp := util.GenerateTmpID()
		pending := model.Message{
			ID: tmp, TmpID: tmp, ConversationID: conv.ID, FromMe: true, TS: now + int64(len(items)),
			Kind: model.KindMessage, Text: p.Text, Status: model.StatusSending, IsRCS: conv.IsRCS, ReplyToID: p.ReplyToID,
		}
		items = append(items, outgoing{tmpID: tmp, text: p.Text, replyTo: p.ReplyToID})
		tmpIDs = append(tmpIDs, tmp)
		last = pending
		e.storePending(ctx, pending)
	}
	e.setPreview(ctx, conv, last, "")

	go e.deliver(e.ctx, conv.ID, items)
	return map[string]any{"tmp_ids": tmpIDs}, nil
}

func (e *Engine) storePending(ctx context.Context, m model.Message) {
	if err := e.store.UpsertMessage(ctx, m, nil); err != nil {
		e.log.Err(err).Msg("failed to store pending message")
	}
	e.rpc.Emit("message.upsert", map[string]any{"message": m})
}

func (e *Engine) deliver(ctx context.Context, convID string, items []outgoing) {
	for _, it := range items {
		conv, convRaw, err := e.store.GetConversation(ctx, convID)
		if err != nil {
			e.markFailed(ctx, it.tmpID, "This conversation is no longer available.")
			continue
		}
		var infos []*gmproto.MessageInfo
		if it.attachment != nil {
			mc, err := e.upload(ctx, *it.attachment)
			if err != nil {
				e.log.Warn().Err(err).Msg("attachment upload failed")
				e.markFailed(ctx, it.tmpID, "Couldn't upload the attachment.")
				continue
			}
			infos = append(infos, &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MediaContent{MediaContent: mc}})
		} else {
			infos = append(infos, &gmproto.MessageInfo{Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: it.text},
			}})
		}
		req := e.buildRequest(conv, convRaw, it.tmpID, infos, it.replyTo)
		if data, err := proto.Marshal(req); err == nil {
			_ = e.store.SavePendingSend(ctx, it.tmpID, convID, data, time.Now().UnixMilli())
		}
		e.sendRequest(ctx, it.tmpID, req, "")
	}
}

func (e *Engine) upload(ctx context.Context, a attachmentParam) (*gmproto.MediaContent, error) {
	cli, err := e.requireClient()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(a.Path)
	if err != nil {
		return nil, err
	}
	mimeType := a.Mime
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return cli.UploadMedia(callCtx, data, a.Name, mimeType)
}

func (e *Engine) buildRequest(conv model.Conversation, convRaw []byte, tmpID string, infos []*gmproto.MessageInfo, replyTo string) *gmproto.SendMessageRequest {
	req := &gmproto.SendMessageRequest{
		ConversationID: conv.ID,
		MessagePayload: &gmproto.MessagePayload{
			TmpID:          tmpID,
			ConversationID: conv.ID,
			ParticipantID:  conv.DefaultOutgoingID,
			TmpID2:         tmpID,
			MessageInfo:    infos,
		},
		SIMPayload: e.simPayload(conv, convRaw),
		TmpID:      tmpID,
	}
	// Replies only exist in RCS; SMS gets a plain message.
	if replyTo != "" && conv.IsRCS {
		req.Reply = &gmproto.ReplyPayload{MessageID: replyTo}
	}
	return req
}

var sendRetryBackoff = []time.Duration{3 * time.Second, 8 * time.Second, 20 * time.Second}

// sendRequest hands a message to the phone. Success only means the phone
// accepted it; the status moves on when the phone echoes the message back.
// replacesID, if set, is a failed message this one re-sends, deleted once the
// phone accepts the new copy.
func (e *Engine) sendRequest(ctx context.Context, tmpID string, req *gmproto.SendMessageRequest, replacesID string) {
	cli := e.currentClient()
	if cli == nil {
		e.markFailed(ctx, tmpID, "Not connected to your phone.")
		return
	}
	resp, err := cli.SendMessage(ctx, req)
	for attempt := 0; err == nil && isTransientSendFailure(resp.GetStatus()) && attempt < len(sendRetryBackoff); attempt++ {
		e.log.Warn().Str("status", resp.GetStatus().String()).Int("attempt", attempt+1).Msg("phone rejected send, retrying")
		select {
		case <-time.After(sendRetryBackoff[attempt]):
		case <-ctx.Done():
			return
		}
		resp, err = cli.SendMessage(ctx, req)
	}
	switch {
	case errors.Is(err, libgm.ErrPhoneNotResponding):
		// Google accepted it; the phone will send it when it's back online.
		e.log.Info().Str("tmp_id", tmpID).Msg("phone offline, message queued")
		return
	case err != nil:
		e.log.Warn().Err(err).Msg("send failed")
		e.markFailed(ctx, tmpID, "Couldn't reach your phone.")
		return
	case resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS:
		e.log.Warn().Str("status", resp.GetStatus().String()).Msg("phone rejected send")
		e.markFailed(ctx, tmpID, "Your phone couldn't send this message.")
		return
	}
	if replacesID != "" {
		if _, err := cli.DeleteMessage(ctx, replacesID); err != nil {
			e.log.Warn().Err(err).Msg("couldn't delete the failed original after retry")
		}
		if convID, err := e.store.DeleteMessage(ctx, replacesID); err == nil {
			e.rpc.Emit("message.delete", map[string]any{"conversation_id": convID, "message_id": replacesID})
		}
	}
}

func isTransientSendFailure(s gmproto.SendMessageResponse_Status) bool {
	return s == gmproto.SendMessageResponse_FAILURE_2 || s == gmproto.SendMessageResponse_FAILURE_3
}

// markFailed marks a pending message failed, unless the phone already reported on it.
func (e *Engine) markFailed(ctx context.Context, tmpID, reason string) {
	m, err := e.store.GetMessageByTmpID(ctx, tmpID)
	if err != nil || m.Status != model.StatusSending {
		return
	}
	m.Status, m.FailureReason = model.StatusFailed, reason
	if err := e.store.UpsertMessage(ctx, m, nil); err == nil {
		e.rpc.Emit("message.upsert", map[string]any{"message": m})
	}
}

// retry re-sends a failed message. A send that never reached the phone is
// sent again as-is; one the phone itself failed is sent as a new copy, and the
// failed original is deleted once the phone accepts the copy.
func (e *Engine) retry(ctx context.Context, messageID string) (any, error) {
	if _, err := e.requireClient(); err != nil {
		return nil, err
	}
	m, raw, err := e.store.GetMessage(ctx, messageID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, rpc.Errorf(rpc.CodeNotFound, "no such message")
	} else if err != nil {
		return nil, err
	}
	if !m.FromMe || m.Status != model.StatusFailed {
		return nil, rpc.Errorf(rpc.CodeBadParams, "only failed messages can be retried")
	}

	if m.TmpID != "" && m.ID == m.TmpID {
		_, reqData, err := e.store.GetPendingSend(ctx, m.TmpID)
		if err == nil {
			var req gmproto.SendMessageRequest
			if err := proto.Unmarshal(reqData, &req); err == nil {
				m.Status, m.FailureReason = model.StatusSending, ""
				e.storePending(ctx, m)
				go e.sendRequest(e.ctx, m.TmpID, &req, "")
				return map[string]any{"tmp_ids": []string{m.TmpID}}, nil
			}
		}
		// Never even got as far as building the request (e.g. upload failed): start over.
		p := sendParams{ConversationID: m.ConversationID, Text: m.Text, ReplyToID: m.ReplyToID}
		if len(m.Attachments) > 0 {
			att := m.Attachments[0]
			p.Attachments = []attachmentParam{{Path: e.outgoingPath(m.TmpID, 0), Mime: att.Mime, Name: att.Name}}
		}
		res, err := e.send(ctx, p)
		if err == nil {
			_, _ = e.store.DeleteMessage(ctx, m.ID)
			e.rpc.Emit("message.delete", map[string]any{"conversation_id": m.ConversationID, "message_id": m.ID})
		}
		return res, err
	}

	// The phone has the failed message: resend its content as a new message.
	var orig gmproto.Message
	if raw == nil || proto.Unmarshal(raw, &orig) != nil {
		return nil, rpc.Errorf(rpc.CodeInternal, "the failed message can't be read")
	}
	conv, convRaw, err := e.store.GetConversation(ctx, m.ConversationID)
	if err != nil {
		return nil, err
	}
	tmp := util.GenerateTmpID()
	copyMsg := m
	copyMsg.ID, copyMsg.TmpID = tmp, tmp
	copyMsg.TS = time.Now().UnixMilli()
	copyMsg.Status, copyMsg.FailureReason = model.StatusSending, ""
	e.storePending(ctx, copyMsg)
	req := e.buildRequest(conv, convRaw, tmp, orig.GetMessageInfo(), m.ReplyToID)
	if data, err := proto.Marshal(req); err == nil {
		_ = e.store.SavePendingSend(ctx, tmp, conv.ID, data, copyMsg.TS)
	}
	go e.sendRequest(e.ctx, tmp, req, m.ID)
	return map[string]any{"tmp_ids": []string{tmp}}, nil
}

// ---- Reactions, read receipts, typing ----------------------------------------

func (e *Engine) react(ctx context.Context, messageID, emoji, action string) error {
	cli, err := e.requireClient()
	if err != nil {
		return err
	}
	act, ok := map[string]gmproto.SendReactionRequest_Action{
		"add": gmproto.SendReactionRequest_ADD, "remove": gmproto.SendReactionRequest_REMOVE, "switch": gmproto.SendReactionRequest_SWITCH,
	}[action]
	if !ok || emoji == "" {
		return rpc.Errorf(rpc.CodeBadParams, "emoji and action (add, remove, switch) are required")
	}
	m, _, err := e.store.GetMessage(ctx, messageID)
	if err != nil {
		return rpc.Errorf(rpc.CodeNotFound, "no such message")
	}
	conv, convRaw, err := e.store.GetConversation(ctx, m.ConversationID)
	if err != nil {
		return rpc.Errorf(rpc.CodeNotFound, "no such conversation")
	}
	resp, err := cli.SendReaction(ctx, &gmproto.SendReactionRequest{
		MessageID:    m.ID,
		ReactionData: gmproto.MakeReactionData(emoji),
		Action:       act,
		SIMPayload:   e.simPayload(conv, convRaw),
	})
	if err != nil {
		return phoneError(err)
	} else if !resp.GetSuccess() {
		return rpc.Errorf(rpc.CodePhoneRejected, "Your phone couldn't add the reaction.")
	}
	// Reflect it locally now; the phone's own update will follow.
	me := conv.DefaultOutgoingID
	m.Reactions = applyReaction(m.Reactions, me, emoji, act)
	if err := e.store.UpsertMessage(ctx, m, nil); err == nil {
		e.rpc.Emit("message.upsert", map[string]any{"message": m})
	}
	return nil
}

// applyReaction updates reactions for one person (me). Everyone gets one
// reaction per message, so adding or switching replaces any previous one.
func applyReaction(rs []model.Reaction, me, emoji string, act gmproto.SendReactionRequest_Action) []model.Reaction {
	var out []model.Reaction
	for _, r := range rs {
		if act != gmproto.SendReactionRequest_REMOVE || r.Emoji == emoji {
			r.ParticipantIDs = slices.DeleteFunc(slices.Clone(r.ParticipantIDs), func(id string) bool { return id == me })
			r.FromMe = false
		}
		if len(r.ParticipantIDs) > 0 {
			out = append(out, r)
		}
	}
	if act == gmproto.SendReactionRequest_REMOVE {
		return out
	}
	for i := range out {
		if out[i].Emoji == emoji {
			out[i].ParticipantIDs = append(out[i].ParticipantIDs, me)
			out[i].FromMe = true
			return out
		}
	}
	return append(out, model.Reaction{Emoji: emoji, ParticipantIDs: []string{me}, FromMe: true})
}

func (e *Engine) markRead(ctx context.Context, convID string) error {
	cli, err := e.requireClient()
	if err != nil {
		return err
	}
	conv, _, err := e.store.GetConversation(ctx, convID)
	if err != nil {
		return rpc.Errorf(rpc.CodeNotFound, "no such conversation")
	}
	msgID := conv.LatestMessageID
	if msgID == "" {
		msgs, _, _ := e.store.ListMessages(ctx, convID, 0, 1)
		if len(msgs) == 0 {
			return nil
		}
		msgID = msgs[0].ID
	}
	if err := cli.MarkRead(ctx, convID, msgID); err != nil {
		return phoneError(err)
	}
	if conv.Unread {
		conv.Unread = false
		if err := e.store.UpsertConversation(ctx, conv, nil); err == nil {
			e.rpc.Emit("conversation.upsert", map[string]any{"conversation": conv})
		}
	}
	return nil
}

func (e *Engine) setTyping(ctx context.Context, convID string) error {
	cli, err := e.requireClient()
	if err != nil {
		return err
	}
	conv, convRaw, err := e.store.GetConversation(ctx, convID)
	if err != nil {
		return rpc.Errorf(rpc.CodeNotFound, "no such conversation")
	}
	return phoneError(cli.SetTyping(ctx, convID, e.simPayload(conv, convRaw)))
}

func phoneError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, libgm.ErrPhoneNotResponding) {
		return rpc.Errorf(rpc.CodePhoneOffline, "Your phone isn't responding.")
	}
	return rpc.Errorf(rpc.CodePhoneRejected, "%v", err)
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
