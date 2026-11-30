package engine

import (
	"context"
	"errors"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
)

// handleEvent receives everything libgm reports for one client. Events from a
// client we've since replaced are ignored.
func (e *Engine) handleEvent(cli *libgm.Client, raw any) {
	e.mu.Lock()
	current := cli == e.client
	e.mu.Unlock()
	if !current {
		return
	}
	ctx := e.ctx
	switch evt := raw.(type) {
	case *libgm.WrappedMessage:
		e.storeMessage(ctx, evt.Message, true)
	case *gmproto.Conversation:
		e.onConversation(ctx, evt)
	case *gmproto.TypingData:
		e.onTyping(ctx, evt)
	case *gmproto.UserAlertEvent:
		e.onAlert(ctx, cli, evt)
	case *gmproto.Settings:
		e.onSettings(ctx, evt)

	case *events.PhoneNotResponding:
		e.updateStatus(func(s *model.Status) { s.PhoneResponding = false })
	case *events.PhoneRespondingAgain:
		e.updateStatus(func(s *model.Status) { s.PhoneResponding = true })
	case *events.ListenTemporaryError:
		e.log.Warn().Err(evt.Error).Msg("connection problem, libgm is retrying")
		e.setState(model.StateConnecting, "Reconnecting…")
	case *events.ListenRecovered:
		e.mu.Lock()
		inactive := e.inactive
		e.mu.Unlock()
		if inactive {
			e.setState(model.StateInactive, inactiveDetail)
		} else {
			e.setState(model.StateConnected, "")
		}
	case *events.ListenFatalError:
		if l := lossOf(evt.Error); l != 0 {
			e.log.Warn().Err(evt.Error).Msg("pairing no longer works")
			go e.needsRepair(l, l.detail())
		} else {
			// libgm gave up on this connection, but the pairing is fine: start over.
			e.log.Error().Err(evt.Error).Msg("lost the connection")
			go e.reconnectAfterLoss(cli)
		}
	case *events.PingFailed:
		if errors.Is(evt.Error, events.ErrRequestedEntityNotFound) {
			go e.needsRepair(unpaired, "Your phone unpaired this Mac. Pair again to keep texting.")
		}
	case *gmproto.RevokePairData:
		go e.needsRepair(unpaired, "This Mac was unpaired from your phone. Pair again to keep texting.")
	case *events.GaiaLoggedOut:
		// The phone's side of the pairing ended (its Google account signed out
		// of Messages, or it unpaired every computer). This Mac's sign-in still works.
		go e.needsRepair(unpaired, "Google Messages on your phone ended this Mac's pairing. Pair again to keep texting.")
	case *events.AuthTokenRefreshed:
		go e.saveSession()
	case *events.HackySetActiveMayFail:
		go e.hackyResetActive(cli)
	case *events.NoDataReceived:
		go e.recoverStall(cli)
	default:
		e.log.Trace().Type("type", raw).Msg("unhandled event")
	}
}

const inactiveDetail = "Google Messages is open in another browser or app."

func (e *Engine) onAlert(ctx context.Context, cli *libgm.Client, evt *gmproto.UserAlertEvent) {
	switch evt.GetAlertType() {
	case gmproto.AlertType_BROWSER_ACTIVE:
		e.mu.Lock()
		wasInactive := e.inactive || !e.ready
		newSID := cli.CurrentSessionID()
		changed := e.sessionID != newSID
		e.sessionID, e.inactive, e.ready = newSID, false, true
		e.mu.Unlock()
		e.setState(model.StateConnected, "")
		if changed || wasInactive {
			go e.fullSync(ctx)
		}
	case gmproto.AlertType_BROWSER_INACTIVE:
		// Someone opened Messages for web elsewhere. Let the user choose to take it back.
		e.mu.Lock()
		e.inactive = true
		e.mu.Unlock()
		e.setState(model.StateInactive, inactiveDetail)
	case gmproto.AlertType_BROWSER_INACTIVE_FROM_TIMEOUT, gmproto.AlertType_BROWSER_INACTIVE_FROM_INACTIVITY:
		// Not another browser, just a timeout: quietly take the session back.
		e.mu.Lock()
		e.inactive = true
		e.mu.Unlock()
		go func() {
			time.Sleep(3 * time.Second)
			if err := cli.SetActiveSession(ctx); err != nil {
				e.log.Warn().Err(err).Msg("failed to retake session after timeout")
				e.setState(model.StateInactive, inactiveDetail)
			}
		}()
	case gmproto.AlertType_MOBILE_BATTERY_LOW:
		e.updateStatus(func(s *model.Status) { s.BatteryLow = true })
	case gmproto.AlertType_MOBILE_BATTERY_RESTORED:
		e.updateStatus(func(s *model.Status) { s.BatteryLow = false })
	case gmproto.AlertType_MOBILE_DATABASE_SYNC_COMPLETE:
		go e.fullSync(ctx)
	}
}

// hackyResetActive mirrors mautrix-gmessages: if the phone never confirms the
// session after connecting, nudge it, then reconnect.
func (e *Engine) hackyResetActive(cli *libgm.Client) {
	e.mu.Lock()
	if e.didHackyReset {
		e.mu.Unlock()
		return
	}
	e.didHackyReset = true
	e.mu.Unlock()
	notReady := func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.client == cli && !e.ready && e.status.PhoneResponding
	}
	time.Sleep(7 * time.Second)
	if !notReady() {
		return
	}
	e.log.Warn().Msg("phone hasn't confirmed the session, setting it active again")
	if err := cli.SetActiveSession(e.ctx); err != nil {
		e.log.Err(err).Msg("failed to set active session")
	}
	time.Sleep(7 * time.Second)
	if !notReady() {
		return
	}
	e.log.Warn().Msg("still not confirmed, reconnecting")
	e.mu.Lock()
	ad := e.auth
	e.mu.Unlock()
	if ad != nil {
		e.connect(ad)
	}
}

// recoverStall resyncs if no data has arrived for a while, in case events were missed.
func (e *Engine) recoverStall(cli *libgm.Client) {
	time.Sleep(30 * time.Second)
	e.mu.Lock()
	ok := e.client == cli && e.ready && !e.inactive
	e.mu.Unlock()
	if ok {
		e.fullSync(e.ctx)
	}
}

func (e *Engine) onTyping(ctx context.Context, evt *gmproto.TypingData) {
	conv, _, err := e.store.GetConversation(ctx, evt.GetConversationID())
	if err != nil {
		return
	}
	number := evt.GetUser().GetNumber()
	for _, p := range conv.Participants {
		if p.Number == number && !p.IsMe {
			e.rpc.Emit("typing", map[string]any{
				"conversation_id": conv.ID,
				"participant_id":  p.ID,
				"typing":          evt.GetType() == gmproto.TypingTypes_STARTED_TYPING,
			})
			return
		}
	}
}
