package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestServeRoundTrip(t *testing.T) {
	var out bytes.Buffer
	s := NewServer(&out, zerolog.Nop())
	s.Handle("echo", func(ctx context.Context, p json.RawMessage) (any, error) {
		v, err := Decode[struct {
			Text string `json:"text"`
		}](p)
		if err != nil {
			return nil, err
		}
		return map[string]string{"text": v.Text}, nil
	})
	s.Handle("fail", func(ctx context.Context, p json.RawMessage) (any, error) {
		return nil, Errorf(CodeNotFound, "nope")
	})
	s.Handle("boom", func(ctx context.Context, p json.RawMessage) (any, error) {
		return nil, errors.New("plain error")
	})
	s.Handle("empty", func(ctx context.Context, p json.RawMessage) (any, error) { return nil, nil })

	in := strings.Join([]string{
		`{"id":1,"method":"echo","params":{"text":"hi 👋"}}`,
		`{"id":2,"method":"fail"}`,
		`{"id":3,"method":"missing"}`,
		`not json`,
		`{"id":4,"method":"boom"}`,
		`{"id":5,"method":"empty"}`,
		`{"id":6,"method":"echo","params":{"text":5}}`,
	}, "\n") + "\n"
	if err := s.Serve(context.Background(), strings.NewReader(in)); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	s.Emit("status", map[string]string{"state": "connected"})

	got := map[int64]map[string]any{}
	var events int
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad output line %q: %v", sc.Text(), err)
		}
		if _, ok := m["event"]; ok {
			events++
			continue
		}
		got[int64(m["id"].(float64))] = m
	}
	if events != 1 {
		t.Errorf("events = %d", events)
	}
	if r := got[1]["result"].(map[string]any)["text"]; r != "hi 👋" {
		t.Errorf("echo result %v", r)
	}
	code := func(id int64) string { return got[id]["error"].(map[string]any)["code"].(string) }
	if code(2) != CodeNotFound || code(3) != codeNoMethod || code(4) != CodeInternal || code(6) != CodeBadParams {
		t.Errorf("error codes: %v %v %v %v", code(2), code(3), code(4), code(6))
	}
	if _, ok := got[5]["result"]; !ok {
		t.Error("empty result should still have a result field")
	}
	if len(got) != 6 {
		t.Errorf("responses = %d, want 6 (malformed line ignored)", len(got))
	}
}
