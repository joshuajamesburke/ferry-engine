package engine

import (
	"context"
	"encoding/json"
	"errors"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"

	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

func (e *Engine) register() {
	h := e.rpc.Handle

	h("start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			Session *string `json:"session"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return e.start(ctx, p.Session)
	})
	h("status.get", func(ctx context.Context, raw json.RawMessage) (any, error) {
		return e.getStatus(), nil
	})
	h("shutdown", func(ctx context.Context, raw json.RawMessage) (any, error) {
		e.shutdownOnce.Do(func() { close(e.shutdown) })
		return nil, nil
	})

	h("pair.begin", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			Cookies map[string]string `json:"cookies"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return e.pairBegin(ctx, p.Cookies)
	})
	h("pair.cancel", func(ctx context.Context, raw json.RawMessage) (any, error) {
		e.pairCancel()
		return nil, nil
	})
	h("unpair", func(ctx context.Context, raw json.RawMessage) (any, error) {
		e.unpair(ctx)
		return nil, nil
	})
	h("reconnect", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			Reason string `json:"reason"`
		}](raw)
		if err != nil {
			return nil, err
		}
		e.reconnect(p.Reason)
		return e.getStatus(), nil
	})
	h("session.take_over", func(ctx context.Context, raw json.RawMessage) (any, error) {
		cli, err := e.requireClient()
		if err != nil {
			return nil, err
		}
		return nil, phoneError(cli.SetActiveSession(ctx))
	})

	h("conversations.list", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			Limit  int    `json:"limit"`
			Folder string `json:"folder"`
		}](raw)
		if err != nil {
			return nil, err
		}
		var convs []model.Conversation
		switch p.Folder {
		case "":
			convs, err = e.store.ListConversations(ctx, orDefault(p.Limit, 100))
		case model.FolderSpam, model.FolderDeleted:
			if p.Folder == model.FolderSpam {
				e.fetchSpam(ctx)
			}
			convs, err = e.store.ListFolder(ctx, p.Folder, orDefault(p.Limit, 100))
		default:
			return nil, rpc.Errorf(rpc.CodeBadParams, "unknown folder %q", p.Folder)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"conversations": convs}, nil
	})
	h("conversations.get", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			ConversationID string `json:"conversation_id"`
		}](raw)
		if err != nil {
			return nil, err
		}
		c, _, err := e.store.GetConversation(ctx, p.ConversationID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, rpc.Errorf(rpc.CodeNotFound, "no such conversation")
		} else if err != nil {
			return nil, err
		}
		return map[string]any{"conversation": c}, nil
	})
	h("conversations.mark_read", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			ConversationID string `json:"conversation_id"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return nil, e.markRead(ctx, p.ConversationID)
	})

	h("messages.list", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			ConversationID string `json:"conversation_id"`
			Limit          int    `json:"limit"`
			BeforeTS       int64  `json:"before_ts"`
		}](raw)
		if err != nil {
			return nil, err
		}
		limit := orDefault(p.Limit, 50)
		msgs, more, err := e.store.ListMessages(ctx, p.ConversationID, p.BeforeTS, limit)
		if err != nil {
			return nil, err
		}
		// A conversation we've never opened: get its recent messages first.
		if len(msgs) == 0 && p.BeforeTS == 0 && e.currentClient() != nil {
			if err := e.fetchRecent(ctx, p.ConversationID, syncMessageCount); err != nil {
				e.log.Debug().Err(err).Msg("first fetch for conversation failed")
			}
			if msgs, more, err = e.store.ListMessages(ctx, p.ConversationID, 0, limit); err != nil {
				return nil, err
			}
		}
		return map[string]any{"messages": msgs, "has_more": more}, nil
	})
	h("messages.load_older", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			ConversationID string `json:"conversation_id"`
			Count          int    `json:"count"`
		}](raw)
		if err != nil {
			return nil, err
		}
		added, more, err := e.loadOlder(ctx, p.ConversationID, orDefault(p.Count, 50))
		if err != nil {
			return nil, phoneOrRPCError(err)
		}
		return map[string]any{"added": added, "has_more": more}, nil
	})
	h("messages.send", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[sendParams](raw)
		if err != nil {
			return nil, err
		}
		return e.send(ctx, p)
	})
	h("messages.retry", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			MessageID string `json:"message_id"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return e.retry(ctx, p.MessageID)
	})
	h("messages.react", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			MessageID string `json:"message_id"`
			Emoji     string `json:"emoji"`
			Action    string `json:"action"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return nil, e.react(ctx, p.MessageID, p.Emoji, p.Action)
	})
	h("messages.search", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}](raw)
		if err != nil {
			return nil, err
		}
		msgs, err := e.store.SearchMessages(ctx, p.Query, orDefault(p.Limit, 50))
		if err != nil {
			return nil, err
		}
		return map[string]any{"messages": msgs}, nil
	})
	h("media.get", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			MessageID string `json:"message_id"`
			Index     int    `json:"index"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return e.getMedia(ctx, p.MessageID, p.Index)
	})
	h("avatars.get", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			ParticipantIDs []string `json:"participant_ids"`
		}](raw)
		if err != nil {
			return nil, err
		}
		paths, err := e.avatars(ctx, p.ParticipantIDs)
		if err != nil {
			return nil, err
		}
		return map[string]any{"avatars": paths}, nil
	})
	h("contacts.list", func(ctx context.Context, raw json.RawMessage) (any, error) {
		list, err := e.contacts(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"contacts": list}, nil
	})
	h("conversations.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			Numbers []string `json:"numbers"`
			Name    string   `json:"name"`
		}](raw)
		if err != nil {
			return nil, err
		}
		c, err := e.startConversation(ctx, p.Numbers, p.Name)
		if err != nil {
			return nil, err
		}
		return map[string]any{"conversation": c}, nil
	})
	h("typing.set", func(ctx context.Context, raw json.RawMessage) (any, error) {
		p, err := rpc.Decode[struct {
			ConversationID string `json:"conversation_id"`
		}](raw)
		if err != nil {
			return nil, err
		}
		return nil, e.setTyping(ctx, p.ConversationID)
	})
}

// start loads the session (from the app, or the dev session file) and connects.
func (e *Engine) start(ctx context.Context, session *string) (any, error) {
	var data []byte
	if session != nil && *session != "" {
		data = []byte(*session)
	} else if e.opts.DevSessionFile != "" {
		data, _ = readFileIfExists(e.opts.DevSessionFile)
	}
	if len(data) == 0 {
		e.setState(model.StateUnpaired, "")
		return e.getStatus(), nil
	}
	ad := &libgm.AuthData{}
	if err := json.Unmarshal(data, ad); err != nil {
		e.log.Err(err).Msg("saved session is unreadable")
		e.saveRepair(nil)
		e.setState(model.StateNeedsRepair, "The saved pairing couldn't be read. Pair again to keep texting.")
		return e.getStatus(), nil
	}
	e.mu.Lock()
	e.lastSession = data
	e.mu.Unlock()
	switch {
	case ad.Browser != nil && ad.HasCookies():
		e.connect(ad)
	case ad.Browser != nil:
		// Google signed this Mac out earlier; signing in again resumes the pairing.
		e.setRepair(ad)
		e.setState(model.StateNeedsRepair, signedOut.detail())
	case len(cookiesOf(ad)) > 0:
		// The phone unpaired this Mac earlier; the sign-in is kept for pairing again.
		e.setRepair(ad)
		e.setState(model.StateNeedsRepair, "")
	default:
		e.setState(model.StateUnpaired, "")
	}
	return e.getStatus(), nil
}

func phoneOrRPCError(err error) error {
	var rerr *rpc.Error
	if errors.As(err, &rerr) {
		return rerr
	}
	return phoneError(err)
}

func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
