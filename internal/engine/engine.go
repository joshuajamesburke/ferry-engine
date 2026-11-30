// Package engine is the heart of the background process: it owns the libgm
// connection to the phone, keeps the local database in sync, and answers the
// app's requests. See PROTOCOL.md for the app-facing contract.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/convert"
	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

type Options struct {
	DataDir  string
	CacheDir string
	// DevSessionFile, if set, makes the engine load and save the session in a
	// file itself. Only for development without the app (which uses the Keychain).
	DevSessionFile string
	Log            zerolog.Logger
}

type Engine struct {
	opts  Options
	rpc   *rpc.Server
	store *store.Store
	log   zerolog.Logger
	ctx   context.Context

	shutdown     chan struct{}
	shutdownOnce sync.Once

	mu            sync.Mutex
	client        *libgm.Client
	auth          *libgm.AuthData
	connectCancel context.CancelFunc
	status        model.Status
	lastSession   []byte
	sims          map[string]*gmproto.SIMCard // by the SIM's participant ID
	selfIDs       map[string]bool             // participant IDs that are the user
	selfNumbers   map[string]bool             // the user's numbers, as convert.NumberKey
	pairing       *pairing
	ready         bool // got BROWSER_ACTIVE for the current connection
	inactive      bool // another Messages-for-web session took over
	sessionID     string
	didHackyReset bool
	lastConnect   time.Time
	// What's left of a pairing that stopped working: the Google sign-in (the
	// phone unpaired this Mac) or the pairing itself (Google signed it out).
	// Either lets pairing again skip a step.
	repair *libgm.AuthData
	// Connections libgm gave up on in a row, to wait longer before each retry.
	lostCount int
	lastLost  time.Time

	syncing  atomic.Bool
	fetching sync.Map // conversation ID → in-flight recent fetch
}

func New(ctx context.Context, opts Options, srv *rpc.Server, st *store.Store) *Engine {
	e := &Engine{
		opts:     opts,
		rpc:      srv,
		store:    st,
		log:      opts.Log,
		ctx:      opts.Log.WithContext(ctx),
		shutdown: make(chan struct{}),
		status:   model.Status{State: model.StateStarting, PhoneResponding: true},
		sims:        map[string]*gmproto.SIMCard{},
		selfIDs:     map[string]bool{},
		selfNumbers: map[string]bool{},
	}
	e.loadSelfState()
	e.register()
	go e.sessionSaver()
	return e
}

// Done is closed when the app asked the engine to shut down.
func (e *Engine) Done() <-chan struct{} { return e.shutdown }

// Close disconnects from the phone and saves the session. Call once on exit.
func (e *Engine) Close() {
	e.saveSession()
	e.mu.Lock()
	cli := e.client
	e.client = nil // events from here on are ignored
	connectCancel := e.connectCancel
	p := e.pairing
	e.mu.Unlock()
	if cli != nil {
		cli.Disconnect()
	}
	if connectCancel != nil {
		connectCancel()
	}
	if p != nil {
		p.cancel()
		p.cli.Disconnect()
	}
}

// ---- Status -----------------------------------------------------------------

func (e *Engine) updateStatus(f func(s *model.Status)) {
	e.mu.Lock()
	before := e.status
	f(&e.status)
	after := e.status
	e.mu.Unlock()
	if before != after {
		e.log.Info().Str("state", after.State).Bool("phone_responding", after.PhoneResponding).Str("detail", after.Detail).Msg("status")
		e.rpc.Emit("status", after)
	}
}

func (e *Engine) setState(state, detail string) {
	e.updateStatus(func(s *model.Status) {
		s.State = state
		s.Detail = detail
		if state != model.StateConnected && state != model.StateInactive {
			s.PhoneResponding = true // only meaningful while connected
		}
	})
}

func (e *Engine) getStatus() model.Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.status
}

// ---- Session ----------------------------------------------------------------

// saveSession emits session.changed if the pairing data changed since the last
// time (token refreshes and rotated cookies change it silently).
func (e *Engine) saveSession() {
	e.mu.Lock()
	ad := e.auth
	e.mu.Unlock()
	if ad == nil {
		return
	}
	data, err := json.Marshal(ad)
	if err != nil {
		e.log.Err(err).Msg("failed to encode session")
		return
	}
	e.mu.Lock()
	changed := !bytes.Equal(data, e.lastSession)
	if changed {
		e.lastSession = data
	}
	e.mu.Unlock()
	if !changed {
		return
	}
	e.rpc.Emit("session.changed", map[string]any{"session": string(data)})
	if e.opts.DevSessionFile != "" {
		tmp := e.opts.DevSessionFile + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err == nil {
			_ = os.Rename(tmp, e.opts.DevSessionFile)
		} else {
			e.log.Err(err).Msg("failed to write dev session file")
		}
	}
}

// saveRepair replaces the saved session with what's left of a pairing that
// stopped working (see Engine.repair), or with nothing. It's saved like the
// session, so pairing again can skip a step even after the app restarts.
func (e *Engine) saveRepair(keep *libgm.AuthData) {
	e.mu.Lock()
	e.auth = nil
	e.lastSession = nil
	e.mu.Unlock()
	e.setRepair(keep)
	var data []byte
	if keep != nil {
		var err error
		if data, err = json.Marshal(keep); err != nil {
			e.log.Err(err).Msg("failed to encode what's left of the pairing")
			data = nil
		}
	}
	var session any // null deletes it
	if data != nil {
		session = string(data)
	}
	e.rpc.Emit("session.changed", map[string]any{"session": session})
	if e.opts.DevSessionFile != "" {
		if data != nil {
			_ = os.WriteFile(e.opts.DevSessionFile, data, 0o600)
		} else {
			_ = os.Remove(e.opts.DevSessionFile)
		}
	}
}

// setRepair keeps what's left of an ended pairing in memory, and tells the
// app whether pairing again can skip signing in to Google.
func (e *Engine) setRepair(keep *libgm.AuthData) {
	e.mu.Lock()
	e.repair = keep
	e.mu.Unlock()
	saved := keep != nil && keep.Browser == nil && len(cookiesOf(keep)) > 0
	e.updateStatus(func(s *model.Status) { s.SavedSignIn = saved })
}

func cookiesOf(ad *libgm.AuthData) map[string]string {
	ad.CookiesLock.RLock()
	defer ad.CookiesLock.RUnlock()
	return maps.Clone(ad.Cookies)
}

func (e *Engine) sessionSaver() {
	t := time.NewTicker(2 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			e.saveSession()
		case <-e.ctx.Done():
			return
		}
	}
}

// ---- Connection -------------------------------------------------------------

func (e *Engine) currentClient() *libgm.Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.client
}

func (e *Engine) requireClient() (*libgm.Client, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client == nil {
		if e.auth == nil {
			return nil, rpc.Errorf(rpc.CodeNotPaired, "This Mac isn't paired with a phone yet.")
		}
		return nil, rpc.Errorf(rpc.CodeNotConnected, "Not connected to your phone.")
	}
	return e.client, nil
}

func (e *Engine) connect(ad *libgm.AuthData) { e.startClient(ad, nil) }

// startClient connects with ad, replacing any current connection, and keeps
// retrying in the background. If firstTry isn't nil (buffered), the result of
// the first attempt is sent to it.
func (e *Engine) startClient(ad *libgm.AuthData, firstTry chan<- error) {
	e.mu.Lock()
	if e.connectCancel != nil {
		e.connectCancel()
	}
	old := e.client
	ctx, cancel := context.WithCancel(e.ctx)
	e.connectCancel = cancel
	e.auth = ad
	cli := libgm.NewClient(ad, nil, e.log.With().Str("component", "libgm").Logger(), exhttp.SensibleClientSettings)
	cli.SetEventHandler(func(evt any) { e.handleEvent(cli, evt) })
	e.client = cli
	e.ready, e.inactive, e.didHackyReset, e.sessionID = false, false, false, ""
	e.lastConnect = time.Now()
	e.mu.Unlock()
	if old != nil {
		old.Disconnect()
	}
	e.setState(model.StateConnecting, "")
	go e.connectLoop(ctx, cli, firstTry)
}

// retryDelays is how long to wait before each retry, the last one repeating forever.
var retryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute}

func (e *Engine) connectLoop(ctx context.Context, cli *libgm.Client, firstTry chan<- error) {
	report := func(err error) {
		if firstTry != nil {
			firstTry <- err
			firstTry = nil
		}
	}
	for attempt := 0; ; attempt++ {
		err := cli.Connect(ctx)
		if err == nil {
			report(nil)
			e.setState(model.StateConnected, "")
			e.saveSession()
			go e.fullSync(ctx)
			return
		}
		if ctx.Err() != nil {
			report(ctx.Err())
			return
		}
		if l := lossOf(err); l != 0 {
			e.log.Warn().Err(err).Msg("saved pairing is no longer valid")
			e.needsRepair(l, l.detail())
			report(err)
			return
		}
		report(err)
		delay := retryDelays[min(attempt, len(retryDelays)-1)]
		e.log.Warn().Err(err).Int("attempt", attempt+1).Dur("retry_in", delay).Msg("connect failed")
		e.setState(model.StateConnecting, "Can't reach Google Messages. Retrying…")
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
	}
}

// reconnect starts a fresh connection with the current pairing, for when the
// Mac wakes up or its network changes and the old one is likely dead. It
// leaves alone a session another browser took over (connecting would take it
// back) and a connection that only just started.
func (e *Engine) reconnect(reason string) bool {
	e.mu.Lock()
	ad, cli, inactive, pairing := e.auth, e.client, e.inactive, e.pairing != nil
	recent := time.Since(e.lastConnect) < 3*time.Second
	e.mu.Unlock()
	if ad == nil || cli == nil || inactive || pairing || recent {
		return false
	}
	e.log.Info().Str("reason", reason).Msg("reconnecting")
	e.connect(ad)
	return true
}

// reconnectAfterLoss starts over when libgm gives up on a connection for a
// reason other than the pairing ending, waiting longer each time in a row.
func (e *Engine) reconnectAfterLoss(cli *libgm.Client) {
	e.mu.Lock()
	if e.client != cli {
		e.mu.Unlock()
		return
	}
	if time.Since(e.lastLost) > 10*time.Minute {
		e.lostCount = 0
	}
	delay := retryDelays[min(e.lostCount, len(retryDelays)-1)]
	e.lostCount++
	e.lastLost = time.Now()
	ad := e.auth
	e.mu.Unlock()
	e.setState(model.StateConnecting, "Reconnecting…")
	select {
	case <-time.After(delay):
	case <-e.ctx.Done():
		return
	}
	e.mu.Lock()
	current := e.client == cli
	e.mu.Unlock()
	if current && ad != nil {
		e.log.Info().Int("in_a_row", e.lostCount).Msg("reconnecting after losing the connection")
		e.connect(ad)
	}
}

// loss is why a pairing stopped working.
type loss int

const (
	// unpaired: the phone or Google removed this Mac. The Google sign-in still works.
	unpaired loss = iota + 1
	// signedOut: Google no longer accepts the sign-in. The pairing itself still exists.
	signedOut
)

func (l loss) detail() string {
	if l == signedOut {
		return "Google signed this Mac out. Sign in again to keep texting."
	}
	return "Your phone or Google ended this Mac's pairing. Pair again to keep texting."
}

// lossOf says whether err means the pairing no longer works, and how (0 if it
// doesn't: a network problem, worth retrying). Matches mautrix-gmessages.
func lossOf(err error) loss {
	status := 0
	var httpErr events.HTTPError
	if errors.As(err, &httpErr) && httpErr.Resp != nil {
		status = httpErr.Resp.StatusCode
	}
	switch {
	case errors.Is(err, events.ErrRequestedEntityNotFound), status == http.StatusNotFound:
		return unpaired
	case errors.Is(err, events.ErrInvalidCredentials), status == http.StatusUnauthorized, status == http.StatusForbidden:
		return signedOut
	}
	return 0
}

// needsRepair drops the pairing but keeps the local history, so pairing the
// same phone again picks up where it left off. It also keeps whichever half
// still works, so pairing again skips a step: the Google sign-in when the
// phone unpaired this Mac (only the emoji tap is needed), or the pairing when
// Google signed it out (signing in again is enough).
func (e *Engine) needsRepair(l loss, detail string) {
	e.mu.Lock()
	cli := e.client
	e.client = nil
	if e.connectCancel != nil {
		e.connectCancel()
		e.connectCancel = nil
	}
	ad := e.auth
	e.mu.Unlock()
	if cli != nil {
		cli.Disconnect()
	}
	var keep *libgm.AuthData
	if ad != nil {
		switch l {
		case unpaired:
			if len(cookiesOf(ad)) > 0 {
				keep = ad.CopyForRepair()
			}
		case signedOut:
			if ad.Browser != nil {
				ad.SetCookies(nil)
				keep = ad
			}
		}
	}
	e.saveRepair(keep)
	e.setState(model.StateNeedsRepair, detail)
}

// ---- Self identity & SIMs ---------------------------------------------------

const (
	kvSIMs    = "sims"
	kvSelfIDs = "self_ids"
	kvAccount = "account"
)

func (e *Engine) loadSelfState() {
	ctx := context.Background()
	if data, err := e.store.GetKV(ctx, kvSIMs); err == nil {
		var blobs [][]byte
		if json.Unmarshal(data, &blobs) == nil {
			for _, b := range blobs {
				var sim gmproto.SIMCard
				if proto.Unmarshal(b, &sim) == nil {
					e.sims[sim.GetSIMParticipant().GetID()] = &sim
					e.addSIMNumber(&sim)
				}
			}
		}
	}
	if data, err := e.store.GetKV(ctx, kvSelfIDs); err == nil {
		var ids []string
		if json.Unmarshal(data, &ids) == nil {
			for _, id := range ids {
				e.selfIDs[id] = true
			}
		}
	}
}

func (e *Engine) isSelf(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, isSIM := e.sims[id]
	return isSIM || e.selfIDs[id]
}

// addSIMNumber records a SIM's phone number as one of the user's. Caller holds e.mu.
func (e *Engine) addSIMNumber(sim *gmproto.SIMCard) {
	d := sim.GetSIMData()
	if k := convert.NumberKey(d.GetInternationalPhoneNumber(), d.GetFormattedPhoneNumber()); k != "" {
		e.selfNumbers[k] = true
	}
}

func (e *Engine) selfNumbersCopy() map[string]bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]bool, len(e.selfNumbers))
	for k := range e.selfNumbers {
		out[k] = true
	}
	return out
}

// noteSelf learns the user's participant IDs and numbers from a conversation
// whose participants were already normalized (convert.NormalizeParticipants).
func (e *Engine) noteSelf(ctx context.Context, c model.Conversation) {
	var add []string
	if c.DefaultOutgoingID != "" {
		add = append(add, c.DefaultOutgoingID)
	}
	e.mu.Lock()
	for _, p := range c.Participants {
		if !p.IsMe {
			continue
		}
		if p.ID != "" {
			add = append(add, p.ID)
		}
		if k := convert.NumberKey(p.Number, p.FormattedNumber); k != "" {
			e.selfNumbers[k] = true
		}
	}
	changed := false
	for _, id := range add {
		if !e.selfIDs[id] {
			e.selfIDs[id] = true
			changed = true
		}
	}
	var ids []string
	if changed {
		for id := range e.selfIDs {
			ids = append(ids, id)
		}
	}
	e.mu.Unlock()
	if changed {
		data, _ := json.Marshal(ids)
		if err := e.store.SetKV(ctx, kvSelfIDs, data); err != nil {
			e.log.Err(err).Msg("failed to save self IDs")
		}
	}
}

func (e *Engine) onSettings(ctx context.Context, s *gmproto.Settings) {
	if s.GetSIMCards() == nil {
		return
	}
	sims := map[string]*gmproto.SIMCard{}
	var blobs [][]byte
	for _, sim := range s.GetSIMCards() {
		sims[sim.GetSIMParticipant().GetID()] = sim
		if b, err := proto.Marshal(sim); err == nil {
			blobs = append(blobs, b)
		}
	}
	e.mu.Lock()
	e.sims = sims
	for _, sim := range sims {
		e.addSIMNumber(sim)
	}
	e.mu.Unlock()
	data, _ := json.Marshal(blobs)
	if err := e.store.SetKV(ctx, kvSIMs, data); err != nil {
		e.log.Err(err).Msg("failed to save SIMs")
	}
}

// simPayload picks the SIM to send from: the conversation's own outgoing SIM,
// else whatever SIM the conversation record names.
func (e *Engine) simPayload(conv model.Conversation, raw []byte) *gmproto.SIMPayload {
	e.mu.Lock()
	sim := e.sims[conv.DefaultOutgoingID]
	e.mu.Unlock()
	if sim != nil {
		return sim.GetSIMData().GetSIMPayload()
	}
	if raw != nil {
		var c gmproto.Conversation
		if proto.Unmarshal(raw, &c) == nil {
			return c.GetSimCard().GetSIMData().GetSIMPayload()
		}
	}
	return nil
}

// ---- Paths ------------------------------------------------------------------

func (e *Engine) mediaDir() string { return filepath.Join(e.opts.CacheDir, "media") }

func (e *Engine) outgoingPath(tmpID string, index int) string {
	return filepath.Join(e.mediaDir(), fmt.Sprintf("out-%s-%d", tmpID, index))
}
