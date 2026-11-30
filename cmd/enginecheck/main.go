// Command enginecheck is a development harness: it launches the engine the
// way the Mac app will (child process, JSON over stdin/stdout), drives it
// through a read-only checklist against the real phone, and prints only
// counts and statuses — never names or message text. It sends nothing.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type msg struct {
	ID     int64           `json:"id"`
	Event  string          `json:"event"`
	Data   json.RawMessage `json:"data"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type client struct {
	stdin   *json.Encoder
	mu      sync.Mutex
	nextID  int64
	waiting map[int64]chan msg
	events  chan msg
	counts  map[string]int
}

func (c *client) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan msg, 1)
	c.waiting[id] = ch
	c.mu.Unlock()
	if err := c.stdin.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s", m.Error.Code, m.Error.Message)
		}
		return m.Result, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("%s timed out after %v", method, timeout)
	}
}

func main() {
	enginePath := flag.String("engine", "build/engine", "engine binary")
	sendConv := flag.String("send-conversation", "", "send mode: conversation ID to send one test text to")
	sendText := flag.String("send-text", "", "send mode: the text to send")
	flag.Parse()
	home, _ := os.UserHomeDir()
	dev := filepath.Join(home, "Library/Application Support/TextsDev")
	sessionFile := filepath.Join(dev, "session.json")
	if _, err := os.Stat(sessionFile); err != nil {
		fail("no dev session at %s — pair first with build/pairtest", sessionFile)
	}

	cmd := exec.Command(*enginePath,
		"--data-dir", filepath.Join(dev, "engine-data"),
		"--cache-dir", filepath.Join(home, "Library/Caches/TextsDev"),
		"--dev-session-file", sessionFile)
	logFile, _ := os.Create(filepath.Join(dev, "engine.log"))
	cmd.Stderr = logFile
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		fail("start engine: %v", err)
	}
	c := &client{stdin: json.NewEncoder(in), waiting: map[int64]chan msg{}, events: make(chan msg, 4096), counts: map[string]int{}}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			var m msg
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				fmt.Println("✗ engine wrote a non-JSON line to stdout")
				continue
			}
			if m.Event != "" {
				c.mu.Lock()
				c.counts[m.Event]++
				c.mu.Unlock()
				c.events <- m
				continue
			}
			c.mu.Lock()
			ch := c.waiting[m.ID]
			delete(c.waiting, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
		close(c.events)
	}()

	step := func(name string) { fmt.Printf("• %s… ", name) }
	ok := func(format string, args ...any) { fmt.Printf("✓ "+format+"\n", args...) }

	step("start with saved pairing")
	res, err := c.call("start", map[string]any{}, 10*time.Second)
	check(err)
	var st struct{ State string }
	_ = json.Unmarshal(res, &st)
	ok("state %s", st.State)

	step("wait for connection and first sync")
	deadline := time.After(3 * time.Minute)
	connected, synced := false, false
	var lastState string
	for !(connected && synced) {
		select {
		case m, open := <-c.events:
			if !open {
				fail("engine exited (see %s)", filepath.Join(dev, "engine.log"))
			}
			switch m.Event {
			case "status":
				var s struct{ State, Detail string }
				_ = json.Unmarshal(m.Data, &s)
				lastState = s.State
				if s.State == "connected" {
					connected = true
				}
				if s.State == "needs_repair" || s.State == "error" {
					fail("engine reported %s: %s", s.State, s.Detail)
				}
			case "sync":
				var s struct{ Phase string }
				_ = json.Unmarshal(m.Data, &s)
				if s.Phase == "done" {
					synced = true
				}
			}
		case <-deadline:
			fail("not connected+synced after 3 minutes (last state %q)", lastState)
		}
	}
	ok("connected and synced")

	if *sendConv != "" {
		sendOne(c, *sendConv, *sendText)
		shutdown(c, cmd, sessionFile)
		return
	}

	step("conversations.list")
	res, err = c.call("conversations.list", map[string]any{"limit": 100}, 10*time.Second)
	check(err)
	var convs struct {
		Conversations []struct {
			ID      string `json:"id"`
			IsRCS   bool   `json:"is_rcs"`
			IsGroup bool   `json:"is_group"`
			Unread  bool   `json:"unread"`
			LastTS  int64  `json:"last_ts"`
		} `json:"conversations"`
	}
	check(json.Unmarshal(res, &convs))
	var rcs, groups, unread int
	sorted := sort.SliceIsSorted(convs.Conversations, func(i, j int) bool {
		return convs.Conversations[i].LastTS > convs.Conversations[j].LastTS
	})
	for _, cv := range convs.Conversations {
		if cv.IsRCS {
			rcs++
		}
		if cv.IsGroup {
			groups++
		}
		if cv.Unread {
			unread++
		}
	}
	ok("%d conversations (%d RCS, %d groups, %d unread), newest first: %v", len(convs.Conversations), rcs, groups, unread, sorted)
	if len(convs.Conversations) == 0 {
		fail("no conversations")
	}

	type message struct {
		ID          string `json:"id"`
		TS          int64  `json:"ts"`
		FromMe      bool   `json:"from_me"`
		Kind        string `json:"kind"`
		Status      string `json:"status"`
		Attachments []struct {
			Index     int    `json:"index"`
			Mime      string `json:"mime"`
			Available bool   `json:"available"`
		} `json:"attachments"`
		Reactions []json.RawMessage `json:"reactions"`
	}
	list := func(convID string, before int64) ([]message, bool) {
		res, err := c.call("messages.list", map[string]any{"conversation_id": convID, "limit": 50, "before_ts": before}, 60*time.Second)
		check(err)
		var r struct {
			Messages []message `json:"messages"`
			HasMore  bool      `json:"has_more"`
		}
		check(json.Unmarshal(res, &r))
		return r.Messages, r.HasMore
	}

	newest := convs.Conversations[0].ID
	step("messages.list for the newest conversation")
	msgs, _ := list(newest, 0)
	ordered := sort.SliceIsSorted(msgs, func(i, j int) bool { return msgs[i].TS < msgs[j].TS })
	statuses := map[string]int{}
	var mine, system int
	for _, m := range msgs {
		statuses[m.Status]++
		if m.FromMe {
			mine++
		}
		if m.Kind == "system" {
			system++
		}
	}
	ok("%d messages (%d mine, %d system), oldest first: %v, statuses %v", len(msgs), mine, system, ordered, statuses)

	step("messages.load_older (history from the phone)")
	res, err = c.call("messages.load_older", map[string]any{"conversation_id": newest, "count": 50}, 90*time.Second)
	check(err)
	var older struct {
		Added   int  `json:"added"`
		HasMore bool `json:"has_more"`
	}
	_ = json.Unmarshal(res, &older)
	after, _ := list(newest, 0)
	_, more := list(newest, 0)
	ok("added %d older messages (has_more %v); newest page still %d, more locally: %v", older.Added, older.HasMore, len(after), more)

	step("find an attachment and download it")
	var found bool
	var reactions int
	for i, cv := range convs.Conversations {
		if i >= 30 || found {
			break
		}
		ms, _ := list(cv.ID, 0)
		for _, m := range ms {
			reactions += len(m.Reactions)
			for _, a := range m.Attachments {
				if found || !a.Available {
					continue
				}
				res, err := c.call("media.get", map[string]any{"message_id": m.ID, "index": a.Index}, 3*time.Minute)
				if err != nil {
					fmt.Printf("\n  ✗ media.get failed: %v\n  ", err)
					continue
				}
				var mr struct {
					Path        string `json:"path"`
					Mime        string `json:"mime"`
					IsThumbnail bool   `json:"is_thumbnail"`
				}
				_ = json.Unmarshal(res, &mr)
				fi, err := os.Stat(mr.Path)
				if err != nil {
					fmt.Printf("\n  ✗ media.get returned a missing file\n  ")
					continue
				}
				ok("downloaded a %s (%d KB, thumbnail: %v)", mr.Mime, fi.Size()/1024, mr.IsThumbnail)
				found = true
			}
		}
	}
	if !found {
		fmt.Println("– no attachments in the 30 newest conversations' recent messages")
	}
	fmt.Printf("  (saw %d reactions along the way)\n", reactions)

	step("messages.search")
	res, err = c.call("messages.search", map[string]any{"query": "the", "limit": 50}, 10*time.Second)
	check(err)
	var sr struct {
		Messages []json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(res, &sr)
	ok("%d results for a common word", len(sr.Messages))

	step("status.get")
	res, err = c.call("status.get", nil, 5*time.Second)
	check(err)
	var s2 struct {
		State           string `json:"state"`
		PhoneResponding bool   `json:"phone_responding"`
	}
	_ = json.Unmarshal(res, &s2)
	ok("%s, phone responding: %v", s2.State, s2.PhoneResponding)

	shutdown(c, cmd, sessionFile)
}

func shutdown(c *client, cmd *exec.Cmd, sessionFile string) {
	fmt.Print("• shutdown… ")
	_, err := c.call("shutdown", nil, 5*time.Second)
	check(err)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			fail("engine exited with %v", err)
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		fail("engine didn't exit within 15s of shutdown")
	}
	if _, err := os.Stat(sessionFile); err != nil {
		fail("session file is gone after shutdown")
	}
	fmt.Println("✓ engine exited cleanly; pairing still saved")

	c.mu.Lock()
	fmt.Println("\nEvents received:", c.counts)
	c.mu.Unlock()
}

// sendOne sends one text and follows its status until it's delivered, read,
// or failed. It prints statuses only.
func sendOne(c *client, convID, text string) {
	if text == "" {
		fail("-send-text is required")
	}
	fmt.Print("• messages.send… ")
	start := time.Now()
	res, err := c.call("messages.send", map[string]any{"conversation_id": convID, "text": text}, 15*time.Second)
	check(err)
	var r struct {
		TmpIDs []string `json:"tmp_ids"`
	}
	check(json.Unmarshal(res, &r))
	if len(r.TmpIDs) != 1 {
		fail("expected one tmp_id, got %d", len(r.TmpIDs))
	}
	tmp := r.TmpIDs[0]
	fmt.Println("✓ accepted")

	last := ""
	realID := ""
	timeout := time.After(2 * time.Minute)
	for {
		select {
		case m, open := <-c.events:
			if !open {
				fail("engine exited")
			}
			if m.Event != "message.upsert" {
				continue
			}
			var u struct {
				Message struct {
					ID            string `json:"id"`
					TmpID         string `json:"tmp_id"`
					Status        string `json:"status"`
					FailureReason string `json:"failure_reason"`
					IsRCS         bool   `json:"is_rcs"`
				} `json:"message"`
			}
			if json.Unmarshal(m.Data, &u) != nil || (u.Message.TmpID != tmp && u.Message.ID != tmp && u.Message.ID != realID) {
				continue
			}
			if u.Message.ID != tmp && realID == "" {
				realID = u.Message.ID
				fmt.Printf("  %5.1fs  phone echoed it back (real ID assigned, replaces the pending bubble)\n", time.Since(start).Seconds())
			}
			if u.Message.Status != last {
				last = u.Message.Status
				extra := ""
				if u.Message.FailureReason != "" {
					extra = " — " + u.Message.FailureReason
				}
				fmt.Printf("  %5.1fs  status: %s (RCS: %v)%s\n", time.Since(start).Seconds(), last, u.Message.IsRCS, extra)
			}
			switch last {
			case "delivered", "read":
				fmt.Println("✓ sent and delivered")
				return
			case "failed":
				fail("send failed")
			}
		case <-timeout:
			if last == "sent" {
				fmt.Println("✓ sent (no delivery report within 2 minutes; Daniel's phone may be offline)")
				return
			}
			fail("no confirmation within 2 minutes (last status %q)", last)
		}
	}
}

func check(err error) {
	if err != nil {
		fail("%v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Printf("\n✗ "+format+"\n", args...)
	os.Exit(1)
}
