package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/convert"
	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
)

// ---- Contact photos -----------------------------------------------------------

// noPhotoUntil remembers participants with no photo, so we don't ask the
// phone again on every redraw.
var (
	noPhotoMu    sync.Mutex
	noPhotoUntil = map[string]time.Time{}
)

// avatars returns local image files for the participants' contact photos
// (as the phone has them), fetching any that aren't cached yet. Participants
// without a photo are left out of the result.
func (e *Engine) avatars(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	var missing []string
	now := time.Now()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if path, ok := e.cachedAvatar(id); ok {
			out[id] = path
			continue
		}
		noPhotoMu.Lock()
		skip := now.Before(noPhotoUntil[id])
		noPhotoMu.Unlock()
		if !skip {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	cli := e.currentClient()
	if cli == nil {
		return out, nil // cached ones only while offline
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := cli.GetParticipantThumbnail(callCtx, missing...)
	if err != nil {
		return out, phoneError(err)
	}
	got := map[string]bool{}
	for _, t := range resp.GetThumbnail() {
		data := t.GetData().GetImageBuffer()
		if len(data) == 0 {
			continue
		}
		path := e.avatarPath(t.GetIdentifier(), data)
		if err := writeAtomic(path, data); err != nil {
			e.log.Warn().Err(err).Msg("couldn't save contact photo")
			continue
		}
		out[t.GetIdentifier()] = path
		got[t.GetIdentifier()] = true
	}
	noPhotoMu.Lock()
	for _, id := range missing {
		if !got[id] {
			noPhotoUntil[id] = now.Add(6 * time.Hour)
		}
	}
	noPhotoMu.Unlock()
	return out, nil
}

func (e *Engine) avatarDir() string { return filepath.Join(e.opts.CacheDir, "avatars") }

func avatarKey(participantID string) string {
	sum := sha256.Sum256([]byte(participantID))
	return hex.EncodeToString(sum[:12])
}

func (e *Engine) avatarPath(participantID string, data []byte) string {
	ext := ".jpg"
	if strings.Contains(http.DetectContentType(data), "png") {
		ext = ".png"
	}
	return filepath.Join(e.avatarDir(), avatarKey(participantID)+ext)
}

func (e *Engine) cachedAvatar(participantID string) (string, bool) {
	base := filepath.Join(e.avatarDir(), avatarKey(participantID))
	for _, ext := range []string{".jpg", ".png"} {
		if info, err := os.Stat(base + ext); err == nil && time.Since(info.ModTime()) < 7*24*time.Hour {
			return base + ext, true
		}
	}
	return "", false
}

// ---- Contacts -------------------------------------------------------------------

// contacts lists the phone's contacts, for the To: field of a new message.
func (e *Engine) contacts(ctx context.Context) ([]model.Contact, error) {
	cli, err := e.requireClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := cli.ListContacts(callCtx)
	if err != nil {
		return nil, phoneError(err)
	}
	out := make([]model.Contact, 0, len(resp.GetContacts()))
	seen := map[string]bool{}
	for _, c := range resp.GetContacts() {
		number := c.GetNumber().GetNumber()
		key := convert.NumberKey(number, c.GetNumber().GetFormattedNumber())
		if number == "" || seen[key+"|"+c.GetName()] {
			continue
		}
		seen[key+"|"+c.GetName()] = true
		out = append(out, model.Contact{
			ID:              c.GetContactID(),
			ParticipantID:   c.GetParticipantID(),
			Name:            c.GetName(),
			Number:          number,
			FormattedNumber: c.GetNumber().GetFormattedNumber(),
		})
	}
	return out, nil
}

// ---- New conversations -----------------------------------------------------------

// startConversation finds or creates the conversation with these numbers.
// Several numbers make a group (an RCS group when everyone has RCS).
func (e *Engine) startConversation(ctx context.Context, numbers []string, groupName string) (model.Conversation, error) {
	cli, err := e.requireClient()
	if err != nil {
		return model.Conversation{}, err
	}
	if len(numbers) == 0 {
		return model.Conversation{}, rpc.Errorf(rpc.CodeBadParams, "at least one number is required")
	}
	req := &gmproto.GetOrCreateConversationRequest{}
	for _, n := range numbers {
		// MysteriousInt 2 is what Messages for web sends for a phone number.
		req.Numbers = append(req.Numbers, &gmproto.ContactNumber{MysteriousInt: 2, Number: n, Number2: n})
	}
	if len(numbers) > 1 && groupName != "" {
		req.RCSGroupName = &groupName
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := cli.GetOrCreateConversation(callCtx, req)
	if err == nil && resp.GetStatus() == gmproto.GetOrCreateConversationResponse_CREATE_RCS {
		// Everyone has RCS: the phone wants us to confirm making an RCS group.
		if req.RCSGroupName == nil {
			empty := ""
			req.RCSGroupName = &empty
		}
		yes := true
		req.CreateRCSGroup = &yes
		resp, err = cli.GetOrCreateConversation(callCtx, req)
	}
	if err != nil {
		return model.Conversation{}, phoneError(err)
	}
	conv := resp.GetConversation()
	if !convert.FillConversationIDs(conv) {
		return model.Conversation{}, rpc.Errorf(rpc.CodePhoneRejected, "Your phone couldn't start that conversation.")
	}
	return e.storeConversation(ctx, conv), nil
}

