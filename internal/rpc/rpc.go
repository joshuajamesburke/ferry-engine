// Package rpc is the engine's side of the app protocol: newline-delimited JSON
// requests on stdin, responses and events on stdout. See PROTOCOL.md.
package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Error codes the app can switch on.
const (
	CodeBadParams     = "bad_params"
	CodeNotConnected  = "not_connected"
	CodeNotPaired     = "not_paired"
	CodeNotFound      = "not_found"
	CodePhoneRejected = "phone_rejected"
	CodePhoneOffline  = "phone_offline"
	CodePairing       = "pairing_failed"
	CodeInternal      = "internal"
	codeNoMethod      = "unknown_method"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

type Handler func(ctx context.Context, params json.RawMessage) (any, error)

type request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type response struct {
	ID     int64  `json:"id"`
	Result any    `json:"result,omitempty"`
	Error  *Error `json:"error,omitempty"`
}

type event struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

type Server struct {
	mu       sync.Mutex
	enc      *json.Encoder
	handlers map[string]Handler
	log      zerolog.Logger
	inflight sync.WaitGroup
}

func NewServer(w io.Writer, log zerolog.Logger) *Server {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &Server{enc: enc, handlers: map[string]Handler{}, log: log}
}

func (s *Server) Handle(method string, h Handler) { s.handlers[method] = h }

func (s *Server) write(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enc.Encode(v); err != nil {
		s.log.Err(err).Msg("failed to write to stdout")
	}
}

// Emit sends an event to the app.
func (s *Server) Emit(name string, data any) {
	if data == nil {
		data = struct{}{}
	}
	s.write(event{Event: name, Data: data})
}

// Serve reads requests until r is closed or ctx is done. Each request runs in
// its own goroutine, so a slow call to the phone doesn't hold up the others.
func (s *Server) Serve(ctx context.Context, r io.Reader) error {
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
		readErr <- sc.Err()
	}()
	for {
		select {
		case <-ctx.Done():
			s.inflight.Wait()
			return ctx.Err()
		case err := <-readErr:
			s.inflight.Wait()
			return err
		case line := <-lines:
			if len(line) == 0 {
				continue
			}
			var req request
			if err := json.Unmarshal(line, &req); err != nil {
				s.log.Warn().Err(err).Msg("ignoring malformed request")
				continue
			}
			s.inflight.Add(1)
			go func() {
				defer s.inflight.Done()
				s.dispatch(ctx, req)
			}()
		}
	}
}

func (s *Server) dispatch(ctx context.Context, req request) {
	h, ok := s.handlers[req.Method]
	if !ok {
		s.write(response{ID: req.ID, Error: Errorf(codeNoMethod, "unknown method %q", req.Method)})
		return
	}
	log := s.log.With().Str("method", req.Method).Int64("req_id", req.ID).Logger()
	defer func() {
		if p := recover(); p != nil {
			log.Error().Any("panic", p).Msg("handler panicked")
			s.write(response{ID: req.ID, Error: Errorf(CodeInternal, "internal error")})
		}
	}()
	started := time.Now()
	result, err := h(log.WithContext(ctx), req.Params)
	// Which requests keep the app waiting, and for how long (never their contents).
	if took := time.Since(started); took > 2*time.Second {
		log.Info().Dur("took", took).Msg("slow request")
	}
	if err != nil {
		var rerr *Error
		if !errors.As(err, &rerr) {
			log.Err(err).Msg("request failed")
			rerr = &Error{Code: CodeInternal, Message: err.Error()}
		}
		s.write(response{ID: req.ID, Error: rerr})
		return
	}
	if result == nil {
		result = struct{}{}
	}
	s.write(response{ID: req.ID, Result: result})
}

// Decode parses params into T, or returns a bad_params error.
func Decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 || string(raw) == "null" {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, Errorf(CodeBadParams, "invalid params: %v", err)
	}
	return v, nil
}
