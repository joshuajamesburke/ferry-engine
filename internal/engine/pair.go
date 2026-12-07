package engine

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"go.mau.fi/util/exhttp"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
)

// Cookies libgm needs from the Google sign-in (same list as mautrix-gmessages).
var requiredCookies = []string{"SID", "HSID", "SSID", "APISID", "SAPISID", "OSID"}

type pairing struct {
	cli    *libgm.Client
	cancel context.CancelFunc
}

type pairFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// pairBegin starts Google-account pairing with the cookies from the app's
// sign-in web view, or with no cookies to reuse the sign-in kept from a
// pairing the phone ended (status saved_sign_in). It returns the emoji to
// show; the outcome arrives later as pair.finished or pair.failed.
//
// If Google had signed this Mac out and the new sign-in is the same account,
// the old pairing resumes instead: the emoji is empty and pair.finished
// follows, with nothing to do on the phone.
func (e *Engine) pairBegin(ctx context.Context, cookies map[string]string) (any, error) {
	e.mu.Lock()
	repair := e.repair
	paired := e.client != nil
	e.mu.Unlock()
	if paired {
		return nil, rpc.Errorf(rpc.CodeBadParams, "already paired; unpair first")
	}
	savedSignIn := len(cookies) == 0
	var ad *libgm.AuthData
	if savedSignIn {
		if repair == nil || repair.Browser != nil || len(cookiesOf(repair)) == 0 {
			f := pairFailure{"rejected", "Sign in to Google to pair."}
			e.rpc.Emit("pair.failed", f)
			return nil, rpc.Errorf(rpc.CodePairing, "%s", f.Message)
		}
		ad = repair.CopyForRepair()
	} else {
		for _, name := range requiredCookies {
			if cookies[name] == "" {
				f := pairFailure{"rejected", "Google sign-in didn't finish. Please sign in again."}
				e.rpc.Emit("pair.failed", f)
				return nil, rpc.Errorf(rpc.CodePairing, "%s", f.Message)
			}
		}
		if repair != nil && repair.Browser != nil && e.resumePairing(ctx, repair, cookies) {
			return map[string]any{"emoji": ""}, nil
		}
		ad = libgm.NewAuthData()
		ad.SetCookies(cookies)
	}

	e.mu.Lock()
	if e.client != nil {
		e.mu.Unlock()
		return nil, rpc.Errorf(rpc.CodeBadParams, "already paired; unpair first")
	}
	if e.pairing != nil {
		e.pairing.cancel()
		e.pairing.cli.Disconnect()
	}
	prevState := e.status.State
	if prevState == model.StatePairing {
		prevState = model.StateUnpaired
	}
	cli := libgm.NewClient(ad, nil, e.log.With().Str("component", "libgm").Str("action", "pair").Logger(), exhttp.SensibleClientSettings)
	cli.SetEventHandler(func(evt any) { e.log.Debug().Type("event", evt).Msg("pre-pairing event") })
	bgCtx, cancel := context.WithCancel(e.ctx)
	p := &pairing{cli: cli, cancel: cancel}
	e.pairing = p
	e.mu.Unlock()
	e.setState(model.StatePairing, "")

	fail := func(f pairFailure) (any, error) {
		if savedSignIn && (f.Code == "rejected" || f.Code == "no_phone") {
			// The kept sign-in no longer works for this phone; sign in again.
			e.saveRepair(nil)
		}
		e.endPairing(p)
		e.setState(prevState, "")
		e.rpc.Emit("pair.failed", f)
		return nil, rpc.Errorf(rpc.CodePairing, "%s", f.Message)
	}
	if err := cli.FetchConfig(ctx); err != nil {
		e.log.Warn().Err(err).Msg("fetch config failed")
		if isOffline(err) {
			return fail(offlineFailure)
		}
		return fail(pairFailure{"rejected", "Google didn't accept the sign-in. Please sign in again."})
	}
	emoji, ps, err := cli.StartGaiaPairing(ctx, bgCtx)
	if err != nil {
		e.log.Warn().Err(err).Msg("start pairing failed")
		return fail(startFailure(err))
	}

	go func() {
		phoneID, err := cli.FinishGaiaPairing(bgCtx, ps)
		if err != nil {
			e.log.Warn().Err(err).Msg("pairing failed")
			e.endPairing(p)
			if bgCtx.Err() == nil {
				e.setState(prevState, "")
				e.rpc.Emit("pair.failed", finishFailure(err))
			}
			return
		}
		e.endPairing(p)
		// A different phone/account than before: start the history fresh.
		ctx := e.ctx
		if prev, err := e.store.GetKV(ctx, kvAccount); err == nil && string(prev) != phoneID {
			e.log.Info().Msg("paired a different account, clearing local history")
			_ = e.store.Reset(ctx)
			e.mu.Lock()
			e.sims, e.selfIDs, e.selfNumbers = map[string]*gmproto.SIMCard{}, map[string]bool{}, map[string]bool{}
			e.mu.Unlock()
		}
		_ = e.store.SetKV(ctx, kvAccount, []byte(phoneID))
		e.mu.Lock()
		e.auth = ad
		e.mu.Unlock()
		e.setRepair(nil)
		e.saveSession()
		e.rpc.Emit("pair.finished", struct{}{})
		e.connect(ad)
	}()
	return map[string]any{"emoji": emoji, "emoji_svg_url": libgm.GetEmojiSVG(emoji)}, nil
}

// resumePairing tries a pairing that Google signed out with a fresh sign-in,
// as mautrix-gmessages does. If it's the same Google account, the pairing
// carries on and nothing is needed on the phone. Returns false to pair from
// scratch instead.
func (e *Engine) resumePairing(ctx context.Context, ad *libgm.AuthData, cookies map[string]string) bool {
	log := e.log.With().Str("action", "resume").Logger()
	ad.SetCookies(cookies)
	check := libgm.NewClient(ad, nil, log, exhttp.SensibleClientSettings)
	if err := check.FetchConfig(ctx); err != nil {
		log.Warn().Err(err).Msg("couldn't check the new sign-in")
		ad.SetCookies(nil)
		return false
	}
	if email := check.Config.GetDeviceInfo().GetEmail(); email == "" || email != ad.Mobile.GetSourceID() {
		log.Info().Msg("signed in with a different account; pairing from scratch")
		ad.SetCookies(nil)
		return false
	}
	firstTry := make(chan error, 1)
	e.startClient(ad, firstTry)
	select {
	case err := <-firstTry:
		if err != nil && lossOf(err) != 0 {
			// connectLoop has put the pairing back aside (needsRepair).
			log.Warn().Err(err).Msg("the pairing didn't resume; pairing from scratch")
			return false
		}
	case <-ctx.Done():
	}
	log.Info().Msg("resumed the pairing with the new sign-in")
	e.setRepair(nil)
	e.rpc.Emit("pair.finished", struct{}{})
	return true
}

func (e *Engine) endPairing(p *pairing) {
	e.mu.Lock()
	if e.pairing == p {
		e.pairing = nil
	}
	e.mu.Unlock()
	p.cli.Disconnect()
}

func (e *Engine) pairCancel() {
	e.mu.Lock()
	p := e.pairing
	e.mu.Unlock()
	if p == nil {
		return
	}
	p.cancel()
	e.endPairing(p)
	e.setState(model.StateUnpaired, "")
}

var offlineFailure = pairFailure{"offline", "Couldn't reach Google. Check your internet connection and try again."}

// isOffline: the request never got an answer from Google.
func isOffline(err error) bool {
	var netErr net.Error
	var httpErr events.HTTPError
	return errors.As(err, &netErr) && !errors.As(err, &httpErr)
}

func startFailure(err error) pairFailure {
	switch {
	case lossOf(err) == signedOut:
		return pairFailure{"rejected", "Google didn't accept the sign-in. Please sign in again."}
	case errors.Is(err, libgm.ErrPhoneNotFound):
		return pairFailure{"no_phone", "The phone this Mac was paired with isn't on this Google account anymore. Sign in with the account Google Messages uses on your phone."}
	case isOffline(err):
		return offlineFailure
	case errors.Is(err, libgm.ErrNoDevicesFound):
		// Usually Google Messages is set to pair by QR code. The sign-in is
		// fine, so the app keeps it for Try Again.
		return pairFailure{"no_account_pairing", "Google didn’t find a phone set up to pair with this Google account."}
	case errors.Is(err, libgm.ErrPhoneInactive):
		return pairFailure{"phone_inactive", "Google hasn't seen your phone recently. Open Google Messages on your phone and try again."}
	case errors.Is(err, libgm.ErrPairingInitTimeout):
		return pairFailure{"phone_not_responding", "Your phone didn't respond. Make sure it's online, open Google Messages, and try again."}
	}
	return pairFailure{"unknown", "Couldn't start pairing. Please try again."}
}

func finishFailure(err error) pairFailure {
	switch {
	case errors.Is(err, libgm.ErrIncorrectEmoji):
		return pairFailure{"wrong_emoji", "A different emoji was tapped on your phone. Please try again."}
	case errors.Is(err, libgm.ErrPairingCancelled):
		return pairFailure{"cancelled", "Pairing was cancelled on your phone."}
	case errors.Is(err, libgm.ErrPairingTimeout):
		return pairFailure{"timeout", "Your phone didn't confirm in time. Please try again."}
	}
	return pairFailure{"unknown", "Pairing didn't complete. Please try again."}
}

// unpair removes this Mac from the phone and deletes all local data.
func (e *Engine) unpair(ctx context.Context) {
	e.mu.Lock()
	cli := e.client
	e.client = nil
	if e.connectCancel != nil {
		e.connectCancel()
		e.connectCancel = nil
	}
	e.mu.Unlock()
	if cli != nil {
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := cli.Unpair(callCtx); err != nil {
			e.log.Warn().Err(err).Msg("unpair request failed; the phone may still list this Mac")
		}
		cancel()
		cli.Disconnect()
	}
	_ = e.store.Reset(ctx)
	// Downloaded photos and files, and contact pictures, go with the conversations.
	if e.opts.CacheDir != "" {
		for _, dir := range []string{e.mediaDir(), e.avatarDir()} {
			if err := os.RemoveAll(dir); err != nil {
				e.log.Warn().Err(err).Str("dir", dir).Msg("couldn't delete cached files")
			}
		}
	}
	e.mu.Lock()
	e.sims, e.selfIDs, e.selfNumbers = map[string]*gmproto.SIMCard{}, map[string]bool{}, map[string]bool{}
	e.mu.Unlock()
	e.saveRepair(nil) // forgets the Google sign-in too
	e.setState(model.StateUnpaired, "")
}
