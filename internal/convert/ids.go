package convert

import "go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

// Since 2026-11-30, phones can leave the usual ID fields of conversations and
// messages empty. Each record carries its IDs a second time, so these copy
// them back to where everything reads them.

// FillConversationIDs reports whether the conversation has an ID.
func FillConversationIDs(c *gmproto.Conversation) bool {
	if c == nil {
		return false
	}
	if c.ConversationID == "" {
		c.ConversationID = c.GetSomeKindOfGroupID().GetConversationID()
	}
	if c.LatestMessageID == "" {
		c.LatestMessageID = c.GetLatestMessageAnotherID().GetMessageID()
	}
	return c.ConversationID != ""
}

// FillMessageIDs reports whether the message has an ID and a conversation.
func FillMessageIDs(m *gmproto.Message) bool {
	if m == nil {
		return false
	}
	if m.MessageID == "" {
		m.MessageID = m.GetAnotherMessageID().GetMessageID()
	}
	if m.ConversationID == "" {
		m.ConversationID = m.GetSomeKindOfGroupID().GetConversationID()
	}
	return m.MessageID != "" && m.ConversationID != ""
}
