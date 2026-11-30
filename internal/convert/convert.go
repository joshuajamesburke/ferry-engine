// Package convert turns Google Messages protobufs into the app's model types.
// It's pure functions so it can be unit-tested without a phone.
package convert

import (
	"strings"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
)

// MicroToMilli converts Google's microsecond timestamps to milliseconds.
func MicroToMilli(us int64) int64 { return us / 1000 }

func Participant(p *gmproto.Participant) model.Participant {
	return model.Participant{
		ID:              p.GetID().GetParticipantID(),
		Name:            p.GetFullName(),
		FirstName:       p.GetFirstName(),
		Number:          p.GetID().GetNumber(),
		FormattedNumber: p.GetFormattedNumber(),
		IsMe:            p.GetIsMe(),
		AvatarColor:     p.GetAvatarHexColor(),
		ContactID:       p.GetContactID(),
	}
}

func Conversation(c *gmproto.Conversation) model.Conversation {
	parts := make([]model.Participant, 0, len(c.GetParticipants()))
	for _, p := range c.GetParticipants() {
		parts = append(parts, Participant(p))
	}
	latest := c.GetLatestMessage()
	status := c.GetStatus()
	return model.Conversation{
		ID:          c.GetConversationID(),
		Name:        c.GetName(),
		IsGroup:     c.GetIsGroupChat(),
		IsRCS:       c.GetType() == gmproto.ConversationType_RCS,
		Unread:      c.GetUnread(),
		Pinned:      c.GetPinned(),
		ReadOnly:    c.GetReadOnly(),
		Archived:    status == gmproto.ConversationStatus_ARCHIVED || status == gmproto.ConversationStatus_KEEP_ARCHIVED,
		Folder:      FolderOf(status),
		LastTS:      MicroToMilli(c.GetLastMessageTimestamp()),
		AvatarColor: c.GetAvatarHexColor(),
		Preview: model.Preview{
			Text:       latest.GetDisplayContent(),
			FromMe:     latest.GetFromMe() == 1,
			SenderName: latest.GetDisplayName(),
		},
		Participants:      parts,
		LatestMessageID:   c.GetLatestMessageID(),
		DefaultOutgoingID: c.GetDefaultOutgoingID(),
	}
}

// NormalizeParticipants fixes two quirks of the participant lists phones send.
// The user can appear under several participant IDs with only one flagged
// IsMe, so every entry that is a known self ID, or has one of the user's
// numbers (selfNumbers keys or another IsMe entry's number), is marked IsMe.
// Repeated entries for the same ID, or for the same other person's number,
// are dropped.
func NormalizeParticipants(parts []model.Participant, isSelfID func(string) bool, selfNumbers map[string]bool) []model.Participant {
	numbers := map[string]bool{}
	for n := range selfNumbers {
		numbers[n] = true
	}
	for _, p := range parts {
		if p.IsMe {
			if k := NumberKey(p.Number, p.FormattedNumber); k != "" {
				numbers[k] = true
			}
		}
	}
	seenID := map[string]bool{}
	seenNumber := map[string]bool{}
	out := make([]model.Participant, 0, len(parts))
	for _, p := range parts {
		if seenID[p.ID] {
			continue
		}
		seenID[p.ID] = true
		key := NumberKey(p.Number, p.FormattedNumber)
		if !p.IsMe && ((isSelfID != nil && isSelfID(p.ID)) || (key != "" && numbers[key])) {
			p.IsMe = true
		}
		if !p.IsMe && key != "" {
			if seenNumber[key] {
				continue
			}
			seenNumber[key] = true
		}
		out = append(out, p)
	}
	return out
}

// NumberKey reduces a phone number to digits so different spellings compare
// equal: "+1 (650) 555-0123", "16505550123" and "(650) 555-0123" all give
// "6505550123". It returns "" for emails and short codes.
func NumberKey(number, formatted string) string {
	s := number
	if s == "" {
		s = formatted
	}
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) == 11 && d[0] == '1' {
		d = d[1:]
	}
	if len(d) < 7 {
		return ""
	}
	return d
}

// FolderOf is the folder a conversation with this status is listed in, apart
// from the inbox: Spam (spam and blocked) or Recently Deleted (the trash).
func FolderOf(status gmproto.ConversationStatus) string {
	switch status {
	case gmproto.ConversationStatus_SPAM_FOLDER, gmproto.ConversationStatus_BLOCKED_FOLDER:
		return model.FolderSpam
	case gmproto.ConversationStatus_TRASH_FOLDER:
		return model.FolderDeleted
	}
	return ""
}

// IsHiddenConversation reports conversations the inbox doesn't list.
func IsHiddenConversation(c *gmproto.Conversation) bool {
	switch c.GetStatus() {
	case gmproto.ConversationStatus_DELETED, gmproto.ConversationStatus_SPAM_FOLDER,
		gmproto.ConversationStatus_BLOCKED_FOLDER, gmproto.ConversationStatus_TRASH_FOLDER:
		return true
	}
	return false
}

// Action says what to do with a converted message.
type Action int

const (
	Store  Action = iota // save and show it
	Delete               // the message was deleted; remove it
	Skip                 // internal bookkeeping the app shouldn't show
)

// Message converts a Google message. isMe reports whether a participant ID is
// one of the user's own (their SIMs' participant IDs).
func Message(m *gmproto.Message, isMe func(participantID string) bool, nameOf func(participantID string) string) (model.Message, Action) {
	st := m.GetMessageStatus().GetStatus()
	switch st {
	case gmproto.MessageStatusType_MESSAGE_DELETED, gmproto.MessageStatusType_OUTGOING_DELETED, gmproto.MessageStatusType_INCOMING_DELETED:
		return model.Message{ID: m.GetMessageID(), ConversationID: m.GetConversationID()}, Delete
	case gmproto.MessageStatusType_OUTGOING_DRAFT:
		return model.Message{}, Skip
	}

	out := model.Message{
		ID:             m.GetMessageID(),
		TmpID:          m.GetTmpID(),
		ConversationID: m.GetConversationID(),
		SenderID:       m.GetParticipantID(),
		TS:             MicroToMilli(m.GetTimestamp()),
		Kind:           model.KindMessage,
		Subject:        m.GetSubject(),
		IsRCS:          isRCSType(m.GetType()),
		ReplyToID:      m.GetReplyMessage().GetMessageID(),
	}
	out.FromMe = isOutgoing(st) || m.GetSenderParticipant().GetIsMe() || (out.SenderID != "" && isMe != nil && isMe(out.SenderID))

	if isTombstone(st) {
		if hiddenTombstone(st) {
			return model.Message{}, Skip
		}
		out.Kind = model.KindSystem
		out.Status = model.StatusReceived
		out.Text = joinText(m)
		if out.Text == "" {
			out.Text = tombstoneText(st, nameOf, out.SenderID)
		}
		if out.Text == "" {
			return model.Message{}, Skip
		}
		return out, Store
	}

	out.Text = joinText(m)
	out.Status, out.FailureReason = status(st, m.GetMessageStatus())

	for i, part := range m.GetMessageInfo() {
		mc := part.GetMediaContent()
		if mc == nil {
			continue
		}
		mime := mc.GetMimeType()
		if mime == "" {
			mime = libgm.FormatToMediaType[mc.GetFormat()].Format
		}
		out.Attachments = append(out.Attachments, model.Attachment{
			Index:     i,
			Name:      mc.GetMediaName(),
			Mime:      mime,
			Size:      mc.GetSize(),
			Width:     mc.GetDimensions().GetWidth(),
			Height:    mc.GetDimensions().GetHeight(),
			Available: mc.GetMediaID() != "" || mc.GetThumbnailMediaID() != "" || len(mc.GetMediaData()) > 0,
		})
	}

	for _, r := range m.GetReactions() {
		emoji := r.GetData().GetUnicode()
		if emoji == "" {
			continue
		}
		fromMe := false
		if isMe != nil {
			for _, id := range r.GetParticipantIDs() {
				if isMe(id) {
					fromMe = true
					break
				}
			}
		}
		out.Reactions = append(out.Reactions, model.Reaction{
			Emoji:          emoji,
			ParticipantIDs: append([]string{}, r.GetParticipantIDs()...),
			FromMe:         fromMe,
		})
	}

	if out.Text == "" && len(out.Attachments) == 0 && out.Subject == "" && out.Status != model.StatusDownloading && out.Status != model.StatusDownloadFailed {
		// Nothing to show (e.g. an empty placeholder while the phone syncs).
		return model.Message{}, Skip
	}
	return out, Store
}

func joinText(m *gmproto.Message) string {
	var parts []string
	for _, part := range m.GetMessageInfo() {
		switch data := part.GetData().(type) {
		case *gmproto.MessageInfo_MessageContent:
			if t := data.MessageContent.GetContent(); t != "" {
				parts = append(parts, t)
			}
		case *gmproto.MessageInfo_LocationContent:
			if t := data.LocationContent.GetMessageContent().GetContent(); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// SMS and MMS are types 1–3; everything else Google sends is RCS.
func isRCSType(t int64) bool { return t > 3 }

func isOutgoing(st gmproto.MessageStatusType) bool { return st > 0 && st < 100 }

func isTombstone(st gmproto.MessageStatusType) bool { return st >= 200 && st < 300 }

// hiddenTombstone reports system markers the app shouldn't show. We show only
// membership and rename changes; protocol switches ("now texting with RCS"),
// "chat created" markers and the like stay hidden.
func hiddenTombstone(st gmproto.MessageStatusType) bool {
	switch st {
	case gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_JOINED,
		gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_LEFT,
		gmproto.MessageStatusType_TOMBSTONE_SELF_LEFT,
		gmproto.MessageStatusType_TOMBSTONE_GROUP_RENAMED_LOCAL,
		gmproto.MessageStatusType_TOMBSTONE_GROUP_RENAMED_GLOBAL,
		gmproto.MessageStatusType_TOMBSTONE_GROUP_NAME_CLEARED_GLOBAL,
		gmproto.MessageStatusType_TOMBSTONE_SELF_REMOVED_FROM_GROUP,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PARTICIPANT_REMOVED_FROM_GROUP,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_PARTICIPANT_JOINED,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_PARTICIPANT_LEFT,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_SELF_LEFT,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_SELF_REMOVED_FROM_ENCRYPTED_GROUP,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PARTICIPANT_REMOVED_FROM_ENCRYPTED_GROUP:
		return false
	}
	return true
}

func tombstoneText(st gmproto.MessageStatusType, nameOf func(string) string, senderID string) string {
	name := "Someone"
	if nameOf != nil && senderID != "" {
		if n := nameOf(senderID); n != "" {
			name = n
		}
	}
	switch st {
	case gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_JOINED,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_PARTICIPANT_JOINED:
		return name + " joined the conversation"
	case gmproto.MessageStatusType_TOMBSTONE_PARTICIPANT_LEFT,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_PARTICIPANT_LEFT:
		return name + " left the conversation"
	case gmproto.MessageStatusType_TOMBSTONE_SELF_LEFT,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_ENCRYPTED_GROUP_SELF_LEFT:
		return "You left the conversation"
	case gmproto.MessageStatusType_TOMBSTONE_SELF_REMOVED_FROM_GROUP,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_SELF_REMOVED_FROM_ENCRYPTED_GROUP:
		return "You were removed from the conversation"
	case gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PARTICIPANT_REMOVED_FROM_GROUP,
		gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_PARTICIPANT_REMOVED_FROM_ENCRYPTED_GROUP:
		return name + " was removed from the conversation"
	case gmproto.MessageStatusType_TOMBSTONE_GROUP_RENAMED_LOCAL, gmproto.MessageStatusType_TOMBSTONE_GROUP_RENAMED_GLOBAL:
		return name + " renamed the conversation"
	case gmproto.MessageStatusType_TOMBSTONE_GROUP_NAME_CLEARED_GLOBAL:
		return name + " removed the conversation name"
	}
	return ""
}

func status(st gmproto.MessageStatusType, ms *gmproto.MessageStatus) (string, string) {
	switch st {
	case gmproto.MessageStatusType_OUTGOING_COMPLETE:
		return model.StatusSent, ""
	case gmproto.MessageStatusType_OUTGOING_DELIVERED:
		return model.StatusDelivered, ""
	case gmproto.MessageStatusType_OUTGOING_DISPLAYED:
		return model.StatusRead, ""
	case gmproto.MessageStatusType_OUTGOING_YET_TO_SEND, gmproto.MessageStatusType_OUTGOING_SENDING,
		gmproto.MessageStatusType_OUTGOING_RESENDING, gmproto.MessageStatusType_OUTGOING_AWAITING_RETRY,
		gmproto.MessageStatusType_OUTGOING_SEND_AFTER_PROCESSING, gmproto.MessageStatusType_OUTGOING_VALIDATING,
		gmproto.MessageStatusType_OUTGOING_NOT_DELIVERED_YET, gmproto.MessageStatusType_OUTGOING_SCHEDULED,
		gmproto.MessageStatusType_OUTGOING_REVOCATION_PENDING:
		return model.StatusSending, ""
	case gmproto.MessageStatusType_OUTGOING_FAILED_TOO_LARGE:
		return model.StatusFailed, "The attachment is too large to send."
	case gmproto.MessageStatusType_OUTGOING_FAILED_EMERGENCY_NUMBER:
		return model.StatusFailed, "Messages to emergency numbers can only be sent from your phone."
	case gmproto.MessageStatusType_INCOMING_YET_TO_MANUAL_DOWNLOAD:
		return model.StatusDownloadFailed, "Auto-download is off. Download this message on your phone."
	case gmproto.MessageStatusType_INCOMING_MANUAL_DOWNLOADING, gmproto.MessageStatusType_INCOMING_AUTO_DOWNLOADING,
		gmproto.MessageStatusType_INCOMING_RETRYING_MANUAL_DOWNLOAD, gmproto.MessageStatusType_INCOMING_RETRYING_AUTO_DOWNLOAD,
		gmproto.MessageStatusType_INCOMING_AWAITING_AUTO_DOWNLOAD:
		return model.StatusDownloading, ""
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED, gmproto.MessageStatusType_INCOMING_DOWNLOAD_CANCELED,
		gmproto.MessageStatusType_INCOMING_EXPIRED_OR_NOT_AVAILABLE, gmproto.MessageStatusType_INCOMING_DOWNLOAD_RESTRICTED:
		return model.StatusDownloadFailed, "This message couldn't be downloaded on your phone."
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED_TOO_LARGE:
		return model.StatusDownloadFailed, "This message is too large to download."
	case gmproto.MessageStatusType_INCOMING_DOWNLOAD_FAILED_SIM_HAS_NO_DATA:
		return model.StatusDownloadFailed, "Your phone needs mobile data to download this message."
	case gmproto.MessageStatusType_INCOMING_FAILED_TO_DECRYPT, gmproto.MessageStatusType_INCOMING_DECRYPTION_ABORTED:
		return model.StatusDownloadFailed, "This message couldn't be decrypted."
	}
	if isOutgoing(st) {
		// Every other outgoing status is a failure of some kind.
		reason := strings.TrimSpace(ms.GetStatusText())
		if reason == "" {
			reason = "Not Delivered"
		}
		return model.StatusFailed, reason
	}
	return model.StatusReceived, ""
}
