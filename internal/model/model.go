// Package model holds the JSON types the engine sends to the Mac app.
// They are the app's view of the world; see PROTOCOL.md.
package model

type Participant struct {
	ID              string `json:"id"`
	Name            string `json:"name,omitempty"`
	FirstName       string `json:"first_name,omitempty"`
	Number          string `json:"number,omitempty"`
	FormattedNumber string `json:"formatted_number,omitempty"`
	IsMe            bool   `json:"is_me,omitempty"`
	AvatarColor     string `json:"avatar_color,omitempty"`
	ContactID       string `json:"contact_id,omitempty"`
}

type Preview struct {
	Text       string `json:"text,omitempty"`
	FromMe     bool   `json:"from_me,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
}

// Conversation folders (Conversation.Folder).
const (
	FolderSpam    = "spam"    // Google Messages' Spam & blocked
	FolderDeleted = "deleted" // Google Messages' trash, until the phone empties it
)

type Conversation struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	IsGroup      bool          `json:"is_group,omitempty"`
	IsRCS        bool          `json:"is_rcs,omitempty"`
	Unread       bool          `json:"unread,omitempty"`
	Pinned       bool          `json:"pinned,omitempty"`
	ReadOnly     bool          `json:"read_only,omitempty"`
	Archived     bool          `json:"archived,omitempty"`
	// Folder is where Google Messages keeps a conversation that isn't in the
	// inbox: FolderSpam or FolderDeleted. Empty for the inbox and the archive.
	Folder string `json:"folder,omitempty"`
	LastTS       int64         `json:"last_ts"`
	AvatarColor  string        `json:"avatar_color,omitempty"`
	Preview      Preview       `json:"preview"`
	Participants []Participant `json:"participants"`

	// Not sent to the app.
	LatestMessageID   string `json:"-"`
	DefaultOutgoingID string `json:"-"`
}

type Attachment struct {
	Index     int    `json:"index"`
	Name      string `json:"name,omitempty"`
	Mime      string `json:"mime,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Width     int64  `json:"width,omitempty"`
	Height    int64  `json:"height,omitempty"`
	Available bool   `json:"available"`
}

type Reaction struct {
	Emoji          string   `json:"emoji"`
	ParticipantIDs []string `json:"participant_ids"`
	FromMe         bool     `json:"from_me,omitempty"`
}

const (
	KindMessage = "message"
	KindSystem  = "system"
)

const (
	StatusSending        = "sending"
	StatusSent           = "sent"
	StatusDelivered      = "delivered"
	StatusRead           = "read"
	StatusFailed         = "failed"
	StatusReceived       = "received"
	StatusDownloading    = "downloading"
	StatusDownloadFailed = "download_failed"
)

type Message struct {
	ID             string       `json:"id"`
	TmpID          string       `json:"tmp_id,omitempty"`
	ConversationID string       `json:"conversation_id"`
	SenderID       string       `json:"sender_id,omitempty"`
	FromMe         bool         `json:"from_me,omitempty"`
	TS             int64        `json:"ts"`
	Kind           string       `json:"kind"`
	Text           string       `json:"text,omitempty"`
	Subject        string       `json:"subject,omitempty"`
	Status         string       `json:"status"`
	ReadTS         int64        `json:"read_ts,omitempty"` // when the engine saw it become read; 0 if unknown
	FailureReason  string       `json:"failure_reason,omitempty"`
	IsRCS          bool         `json:"is_rcs,omitempty"`
	ReplyToID      string       `json:"reply_to_id,omitempty"`
	Attachments    []Attachment `json:"attachments,omitempty"`
	Reactions      []Reaction   `json:"reactions,omitempty"`
}

// Contact is one of the phone's contacts, for starting a new conversation.
type Contact struct {
	ID              string `json:"id,omitempty"`
	ParticipantID   string `json:"participant_id,omitempty"`
	Name            string `json:"name"`
	Number          string `json:"number"`
	FormattedNumber string `json:"formatted_number,omitempty"`
}

type Status struct {
	State           string `json:"state"`
	PhoneResponding bool   `json:"phone_responding"`
	BatteryLow      bool   `json:"battery_low,omitempty"`
	Detail          string `json:"detail,omitempty"`
	// SavedSignIn: pairing again can reuse the Google sign-in, so only the
	// emoji tap on the phone is needed (pair.begin without cookies).
	SavedSignIn bool `json:"saved_sign_in,omitempty"`
}

const (
	StateStarting    = "starting"
	StateUnpaired    = "unpaired"
	StatePairing     = "pairing"
	StateConnecting  = "connecting"
	StateConnected   = "connected"
	StateInactive    = "inactive"
	StateNeedsRepair = "needs_repair"
	StateError       = "error"
)
