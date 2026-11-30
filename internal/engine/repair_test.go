package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"androidmessenger/engine/internal/model"
	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

func TestLossOf(t *testing.T) {
	status := func(code int) error {
		return events.HTTPError{Action: "polling", Resp: &http.Response{StatusCode: code}}
	}
	cases := []struct {
		name string
		err  error
		want loss
	}{
		{"phone unpaired (404)", status(http.StatusNotFound), unpaired},
		{"entity not found", fmt.Errorf("refresh: %w", events.ErrRequestedEntityNotFound), unpaired},
		{"signed out (401)", status(http.StatusUnauthorized), signedOut},
		{"forbidden (403)", status(http.StatusForbidden), signedOut},
		{"invalid credentials", fmt.Errorf("refresh: %w", events.ErrInvalidCredentials), signedOut},
		{"server error, retry", status(http.StatusServiceUnavailable), 0},
		{"no network, retry", &url.Error{Op: "Get", URL: "https://example.invalid", Err: errors.New("offline")}, 0},
		{"not logged in, retry", errors.New("failed to reconnect: not logged in"), 0},
	}
	for _, c := range cases {
		if got := lossOf(c.err); got != c.want {
			t.Errorf("%s: lossOf = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestIsOffline(t *testing.T) {
	if !isOffline(&url.Error{Op: "Get", URL: "https://example.invalid", Err: errors.New("no route")}) {
		t.Error("a request that never got an answer should count as offline")
	}
	if isOffline(events.HTTPError{Resp: &http.Response{StatusCode: http.StatusUnauthorized}}) {
		t.Error("an answer from Google isn't offline")
	}
}

// testEngine is an engine with no phone, recording what it tells the app.
type testEngine struct {
	*Engine
	out *bytes.Buffer
}

func newTestEngine(t *testing.T) testEngine {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	out := &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e := New(ctx, Options{Log: zerolog.Nop(), CacheDir: t.TempDir()}, rpc.NewServer(out, zerolog.Nop()), st)
	return testEngine{e, out}
}

// lastSession is the last session.changed the app was sent ("" for null).
func (te testEngine) lastSession(t *testing.T) (string, bool) {
	t.Helper()
	var session string
	found := false
	sc := bufio.NewScanner(bytes.NewReader(te.out.Bytes()))
	for sc.Scan() {
		var line struct {
			Event string `json:"event"`
			Data  struct {
				Session *string `json:"session"`
			} `json:"data"`
		}
		if json.Unmarshal(sc.Bytes(), &line) == nil && line.Event == "session.changed" {
			found = true
			session = ""
			if line.Data.Session != nil {
				session = *line.Data.Session
			}
		}
	}
	return session, found
}

func pairedAuth() *libgm.AuthData {
	ad := libgm.NewAuthData()
	ad.Browser = &gmproto.Device{SourceID: "browser"}
	ad.Mobile = &gmproto.Device{SourceID: "someone@example.com"}
	ad.TachyonAuthToken = []byte("token")
	ad.DestRegID = uuid.New() // a Google-account pairing
	ad.DestPhoneID = 42
	ad.SetCookies(map[string]string{"SID": "sid", "OSID": "osid"})
	return ad
}

func TestUnpairedByPhoneKeepsTheSignIn(t *testing.T) {
	te := newTestEngine(t)
	te.auth = pairedAuth()
	te.needsRepair(unpaired, "Your phone unpaired this Mac.")

	s := te.getStatus()
	if s.State != model.StateNeedsRepair || !s.SavedSignIn {
		t.Fatalf("status = %+v, want needs_repair with the sign-in saved", s)
	}
	session, ok := te.lastSession(t)
	if !ok || session == "" {
		t.Fatal("the kept sign-in should be saved for after a restart")
	}
	var kept libgm.AuthData
	if err := json.Unmarshal([]byte(session), &kept); err != nil {
		t.Fatal(err)
	}
	if kept.Browser != nil || kept.TachyonAuthToken != nil {
		t.Error("the ended pairing's keys should be dropped")
	}
	if kept.Cookies["SID"] != "sid" || kept.DestPhoneID != 42 {
		t.Errorf("kept %+v, want the cookies and the phone", kept.Cookies)
	}

	// After a restart, the engine still knows only the tap is needed.
	again := newTestEngine(t)
	if _, err := again.start(context.Background(), &session); err != nil {
		t.Fatal(err)
	}
	if s := again.getStatus(); s.State != model.StateNeedsRepair || !s.SavedSignIn {
		t.Fatalf("after restart: %+v, want needs_repair with the sign-in saved", s)
	}
}

func TestSignedOutByGoogleKeepsThePairing(t *testing.T) {
	te := newTestEngine(t)
	te.auth = pairedAuth()
	te.needsRepair(signedOut, signedOut.detail())

	if s := te.getStatus(); s.State != model.StateNeedsRepair || s.SavedSignIn {
		t.Fatalf("status = %+v, want needs_repair needing a sign-in", s)
	}
	session, _ := te.lastSession(t)
	var kept libgm.AuthData
	if err := json.Unmarshal([]byte(session), &kept); err != nil {
		t.Fatal(err)
	}
	if kept.Browser == nil || len(kept.Cookies) != 0 {
		t.Errorf("want the pairing kept and the rejected cookies dropped, got browser=%v cookies=%d",
			kept.Browser != nil, len(kept.Cookies))
	}

	again := newTestEngine(t)
	if _, err := again.start(context.Background(), &session); err != nil {
		t.Fatal(err)
	}
	s := again.getStatus()
	if s.State != model.StateNeedsRepair || s.SavedSignIn || s.Detail != signedOut.detail() {
		t.Fatalf("after restart: %+v, want needs_repair asking to sign in", s)
	}
	// Without a sign-in there's nothing to pair with.
	if _, err := again.pairBegin(context.Background(), nil); err == nil {
		t.Fatal("pairing without cookies should need a sign-in here")
	}
}

func TestUnpairForgetsEverything(t *testing.T) {
	te := newTestEngine(t)
	te.auth = pairedAuth()
	// A downloaded photo and a contact picture.
	for _, dir := range []string{te.mediaDir(), te.avatarDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.jpg"), []byte("jpeg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	te.needsRepair(unpaired, "")
	te.unpair(context.Background())

	if err := te.store.Reset(context.Background()); err != nil {
		t.Errorf("clearing the database (with VACUUM) failed: %v", err)
	}
	for _, dir := range []string{te.mediaDir(), te.avatarDir()} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s should be deleted with the conversations", filepath.Base(dir))
		}
	}

	if s := te.getStatus(); s.State != model.StateUnpaired || s.SavedSignIn {
		t.Fatalf("status = %+v, want unpaired with nothing saved", s)
	}
	if session, ok := te.lastSession(t); !ok || session != "" {
		t.Fatalf("session = %q, want it deleted", session)
	}
	if te.repair != nil {
		t.Fatal("the kept sign-in should be gone")
	}
}

func TestReconnectNeedsAPairing(t *testing.T) {
	te := newTestEngine(t)
	if te.reconnect("wake") {
		t.Fatal("nothing to reconnect without a pairing")
	}
}
