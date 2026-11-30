// Command pairtest is the step-1 feasibility check for the app: can we pair an
// Android phone through libgm and read its conversation list from this Mac?
// It's a throwaway test, not part of the app we ship.
//
// Usage:
//
//	signin | pairtest pair-google   # Google-account pairing (tap an emoji on the phone)
//	pairtest pair-qr                # QR pairing, if the phone still offers it
//	pairtest list [-show]           # reconnect with the saved session and list chats
//	pairtest unpair                 # remove this test device from the phone
//
// The session (pairing keys + Google cookies) is saved to
// ~/Library/Application Support/TextsDev/session.json, mode 0600.
// By default nothing personal is printed. -show prints chat names and times.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var (
	verbose = flag.Bool("v", false, "show libgm debug logs (may include message metadata)")
	show    = flag.Bool("show", false, "list: print chat names and times")
	device  = flag.Int("device", 0, "pair-google: which phone to ask when the account has several (0 = most recently seen)")
	reuse   = flag.Bool("reuse", false, "pair-google: reuse the Google sign-in from the last attempt instead of reading stdin")
	logger  zerolog.Logger
)

// diagWriter receives libgm's JSON log lines. Without -v it drops the noise and
// turns the few lines that matter for pairing into plain English.
type diagWriter struct {
	verbose bool
	console io.Writer
}

func (w diagWriter) Write(p []byte) (int, error) {
	if w.verbose {
		return w.console.Write(p)
	}
	var m map[string]any
	if json.Unmarshal(p, &m) != nil {
		return len(p), nil
	}
	msg, _ := m["message"].(string)
	switch msg {
	case "Found multiple primary-looking devices for gaia pairing":
		devs, _ := m["devices"].([]any)
		fmt.Fprintf(os.Stderr, "⚠ Google lists %d phones with Google Messages on this account:\n", len(devs))
		for i, d := range devs {
			dm, _ := d.(map[string]any)
			seen, _ := dm["LastSeen"].(string)
			fmt.Fprintf(os.Stderr, "    phone %d: last seen %s\n", i, ago(seen))
		}
		fmt.Fprintln(os.Stderr, "  Trying phone", *device, "(pass -device N to try another).")
		return len(p), nil
	case "Found UUID to use for gaia pairing":
		seen, _ := m["dest_reg_last_seen"].(string)
		fmt.Fprintf(os.Stderr, "… Sending the pairing request to the phone Google last saw %s\n", ago(seen))
		return len(p), nil
	}
	if lvl, _ := m["level"].(string); lvl == "warn" || lvl == "error" || lvl == "fatal" {
		return w.console.Write(p)
	}
	return len(p), nil
}

func ago(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339Nano, rfc3339)
	if err != nil || t.Year() < 2000 {
		return "(unknown)"
	}
	d := time.Since(t).Round(time.Minute)
	switch {
	case d < 2*time.Minute:
		return "just now"
	case d < 48*time.Hour:
		return d.String() + " ago"
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

// Cookies libgm needs for Google-account pairing (same list as mautrix-gmessages).
var requiredCookies = []string{"SID", "HSID", "SSID", "APISID", "SAPISID", "OSID"}

func main() {
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: pairtest [-v] pair-google | pair-qr | list [-show] | unpair")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	// Let flags come after the command too (e.g. "list -show").
	cmd := flag.Arg(0)
	_ = flag.CommandLine.Parse(flag.Args()[1:])

	console := zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.Kitchen}
	logger = zerolog.New(diagWriter{verbose: *verbose, console: console}).
		Level(zerolog.DebugLevel).With().Timestamp().Logger()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// libgm logs pairing details through the context's logger, not the client's.
	ctx = logger.WithContext(ctx)

	var err error
	switch cmd {
	case "pair-google":
		err = pairGoogle(ctx)
	case "pair-qr":
		err = pairQR(ctx)
	case "list":
		err = list(ctx)
	case "unpair":
		err = unpair(ctx)
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "\n✗", err)
		os.Exit(1)
	}
}

// ---- Session storage --------------------------------------------------------

var saveMu sync.Mutex

func sessionPath() (string, error) {
	base, err := os.UserConfigDir() // ~/Library/Application Support on macOS
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "TextsDev")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "session.json"), nil
}

func saveSession(ad *libgm.AuthData) error {
	saveMu.Lock()
	defer saveMu.Unlock()
	path, err := sessionPath()
	if err != nil {
		return err
	}
	data, err := json.Marshal(ad)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func loadSession() (*libgm.AuthData, error) {
	path, err := sessionPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("not paired yet: run pair-google (or pair-qr) first")
	} else if err != nil {
		return nil, err
	}
	ad := &libgm.AuthData{}
	if err := json.Unmarshal(data, ad); err != nil {
		return nil, fmt.Errorf("session file is corrupt: %w", err)
	}
	return ad, nil
}

func newClient(ad *libgm.AuthData) *libgm.Client {
	return libgm.NewClient(ad, nil, logger.With().Str("component", "libgm").Logger(), exhttp.SensibleClientSettings)
}

// ---- Pairing ----------------------------------------------------------------

// pendingCookiesPath holds the Google sign-in between pairing attempts, so a
// missed emoji tap doesn't mean signing in again. Deleted once pairing works.
func pendingCookiesPath() (string, error) {
	path, err := sessionPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "pending-cookies.json"), nil
}

func pairGoogle(ctx context.Context) error {
	var cookies map[string]string
	pending, err := pendingCookiesPath()
	if err != nil {
		return err
	}
	if *reuse {
		data, err := os.ReadFile(pending)
		if err != nil {
			return errors.New("no saved sign-in to reuse: run `build/signin | build/pairtest pair-google`")
		}
		if err := json.Unmarshal(data, &cookies); err != nil {
			return fmt.Errorf("saved sign-in is corrupt: %w", err)
		}
		fmt.Println("✓ Reusing your last Google sign-in")
	} else {
		fmt.Fprintln(os.Stderr, "Waiting for Google sign-in cookies on stdin (from the signin window)…")
		if err := json.NewDecoder(os.Stdin).Decode(&cookies); err != nil {
			return fmt.Errorf("couldn't read cookies from stdin (did the sign-in window close early?): %w", err)
		}
	}
	for _, name := range requiredCookies {
		if cookies[name] == "" {
			return fmt.Errorf("sign-in didn't produce the %s cookie, so Google sign-in may have been blocked or left unfinished", name)
		}
	}
	if !*reuse {
		data, _ := json.Marshal(cookies)
		if err := os.WriteFile(pending, data, 0o600); err != nil {
			logger.Warn().Err(err).Msg("couldn't save sign-in for retries")
		}
		fmt.Println("✓ Signed in to Google")
	}
	defer func() {
		// Keep the sign-in only while we still need it for another attempt.
		if _, err := loadSession(); err == nil {
			_ = os.Remove(pending)
		}
	}()

	ad := libgm.NewAuthData()
	ad.SetCookies(cookies)
	cli := newClient(ad)
	cli.GaiaHackyDeviceSwitcher = *device
	cli.SetEventHandler(func(evt any) { logger.Debug().Type("event", evt).Msg("pre-pairing event") })

	if err := cli.FetchConfig(ctx); err != nil {
		return fmt.Errorf("Google rejected the sign-in when fetching Messages config: %w", err)
	}
	emoji, ps, err := cli.StartGaiaPairing(ctx, ctx)
	if err != nil {
		cli.Disconnect()
		switch {
		case errors.Is(err, libgm.ErrNoDevicesFound):
			return errors.New("no phone found for this Google account. In Google Messages on your phone, open Device pairing and make sure it uses this same account")
		case errors.Is(err, libgm.ErrPhoneInactive):
			return errors.New("Google says your phone hasn't been seen recently. Open Google Messages on the phone and try again")
		case errors.Is(err, libgm.ErrPairingInitTimeout):
			return errors.New("your phone didn't respond. Make sure it's online with Google Messages open")
		}
		return fmt.Errorf("couldn't start pairing: %w", err)
	}

	fmt.Printf("\n    On your phone, Google Messages will ask you to confirm.\n    Tap this emoji:   %s\n\n", emoji)

	if _, err := cli.FinishGaiaPairing(ctx, ps); err != nil {
		cli.Disconnect()
		switch {
		case errors.Is(err, libgm.ErrIncorrectEmoji):
			return errors.New("a different emoji was tapped on the phone. Try again with: build/pairtest -reuse pair-google")
		case errors.Is(err, libgm.ErrPairingCancelled):
			return errors.New("pairing was cancelled on the phone. Try again with: build/pairtest -reuse pair-google")
		case errors.Is(err, libgm.ErrPairingTimeout):
			return fmt.Errorf("timed out waiting for the emoji tap on the phone [%v]", err)
		}
		return fmt.Errorf("pairing failed: %w", err)
	}
	cli.Disconnect()
	if err := saveSession(ad); err != nil {
		return fmt.Errorf("paired, but couldn't save the session: %w", err)
	}
	fmt.Println("✓ Paired with your phone (Google account). Session saved.")
	return list(ctx)
}

func pairQR(ctx context.Context) error {
	ad := libgm.NewAuthData()
	cli := newClient(ad)
	cli.SetEventHandler(func(evt any) { logger.Debug().Type("event", evt).Msg("pre-pairing event") })
	paired := make(chan struct{}, 1)
	onPaired := func(*gmproto.PairedData) {
		select {
		case paired <- struct{}{}:
		default:
		}
	}
	cli.PairCallback.Store(&onPaired)

	if err := cli.FetchConfig(ctx); err != nil {
		return fmt.Errorf("couldn't fetch Messages config: %w", err)
	}
	bgCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	qr, err := cli.StartLogin(bgCtx)
	if err != nil {
		return fmt.Errorf("couldn't start QR pairing: %w", err)
	}

	const attempts = 5
	for i := 1; i <= attempts; i++ {
		fmt.Println("\nOn your phone: Google Messages → profile picture → Device pairing → QR code scanner")
		qrterminal.GenerateHalfBlock(qr, qrterminal.L, os.Stdout)
		fmt.Printf("(code %d of %d, refreshes every 30 seconds)\n", i, attempts)
		select {
		case <-paired:
			cli.Disconnect()
			cancel()
			if err := saveSession(ad); err != nil {
				return fmt.Errorf("paired, but couldn't save the session: %w", err)
			}
			fmt.Println("✓ Paired with your phone (QR). Session saved.")
			// libgm: give the phone a moment to store the pairing before reconnecting,
			// or it may not recognize the session and unpair it.
			time.Sleep(2 * time.Second)
			return list(ctx)
		case <-time.After(30 * time.Second):
			if i == attempts {
				break
			}
			if qr, err = cli.RefreshPhoneRelay(); err != nil {
				cli.Disconnect()
				return fmt.Errorf("couldn't refresh the QR code: %w", err)
			}
		case <-ctx.Done():
			cli.Disconnect()
			return ctx.Err()
		}
	}
	cli.Disconnect()
	return errors.New("no scan after 5 QR codes. If your phone has no QR scanner option, use pair-google")
}

// ---- Reading ----------------------------------------------------------------

func list(ctx context.Context) error {
	ad, err := loadSession()
	if err != nil {
		return err
	}
	cli := newClient(ad)
	cli.SetEventHandler(func(raw any) {
		switch raw.(type) {
		case *events.AuthTokenRefreshed:
			if err := saveSession(ad); err != nil {
				logger.Warn().Err(err).Msg("couldn't save refreshed session")
			}
		case *events.PhoneNotResponding:
			fmt.Fprintln(os.Stderr, "… phone isn't responding yet (is it online?)")
		case *events.PhoneRespondingAgain:
			fmt.Fprintln(os.Stderr, "… phone is responding again")
		case *events.BrowserActive:
			fmt.Fprintln(os.Stderr, "… another Messages-for-web session became active")
		case *events.GaiaLoggedOut:
			fmt.Fprintln(os.Stderr, "✗ Google signed this session out")
		default:
			logger.Debug().Type("event", raw).Msg("event")
		}
	})

	fmt.Println("Connecting to your phone…")
	if err := cli.Connect(ctx); err != nil {
		return fmt.Errorf("couldn't connect with the saved session: %w", err)
	}
	defer func() {
		cli.Disconnect()
		if err := saveSession(ad); err != nil {
			logger.Warn().Err(err).Msg("couldn't save session on exit")
		}
	}()

	var resp *gmproto.ListConversationsResponse
	for attempt := 1; attempt <= 6; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		resp, err = cli.ListConversations(callCtx, &gmproto.ListConversationsRequest{
			Count:  25,
			Folder: gmproto.ListConversationsRequest_INBOX,
		})
		cancel()
		if err == nil || ctx.Err() != nil {
			break
		}
		logger.Debug().Err(err).Int("attempt", attempt).Msg("list conversations failed, retrying")
		time.Sleep(3 * time.Second)
	}
	if err != nil {
		return fmt.Errorf("connected, but couldn't list conversations: %w", err)
	}

	convs := resp.GetConversations()
	var unread, groups int
	var newest time.Time
	for _, c := range convs {
		if c.GetUnread() {
			unread++
		}
		if c.GetIsGroupChat() {
			groups++
		}
		if ts := time.UnixMicro(c.GetLastMessageTimestamp()); ts.After(newest) {
			newest = ts
		}
	}
	fmt.Printf("✓ Read %d recent conversations (%d unread, %d groups). Newest activity: %s\n",
		len(convs), unread, groups, newest.Local().Format("Jan 2, 3:04 PM"))

	if len(convs) > 0 {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		msgs, err := cli.FetchMessages(callCtx, convs[0].GetConversationID(), 20, nil)
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "✗ couldn't load messages from the newest conversation:", err)
		} else {
			fmt.Printf("✓ Loaded %d messages from the newest conversation\n", len(msgs.GetMessages()))
		}
	}

	if *show {
		fmt.Println()
		for _, c := range convs {
			marker := " "
			if c.GetUnread() {
				marker = "•"
			}
			fmt.Printf(" %s %-14s %s\n", marker,
				time.UnixMicro(c.GetLastMessageTimestamp()).Local().Format("Jan 2 3:04PM"), c.GetName())
		}
	}
	return nil
}

func unpair(ctx context.Context) error {
	ad, err := loadSession()
	if err != nil {
		return err
	}
	cli := newClient(ad)
	if err := cli.Unpair(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "Couldn't unpair cleanly (you can also remove it on the phone under Device pairing):", err)
	}
	path, _ := sessionPath()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println("✓ Unpaired and deleted the saved session")
	return nil
}
