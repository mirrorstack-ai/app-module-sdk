package sdktest

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mirrorstack-ai/app-module-sdk/internal/core"
)

// AICall is one request the fake received.
type AICall struct {
	AppID   string
	Request core.AIRequest
}

// AIServer is a fake of the platform's ms.AI route for module unit tests, so
// a module builds and tests against the real SDK client with no platform and
// no model. It speaks the same wire (refusal JSON, SSE frames) as dispatch.
type AIServer struct {
	URL string

	mu    sync.Mutex
	calls []AICall
}

// Calls returns every request received so far, in order.
func (s *AIServer) Calls() []AICall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AICall(nil), s.calls...)
}

// NewAIServer starts the fake and points ms.AI at it for the rest of the test
// (t.Setenv, so the test must not be parallel). answer decides each call:
//   - text, nil: the answer, streamed as two deltas then done
//   - an *ms.AIError with a Status: refused before the model ran with that
//     status and Code (e.g. &ms.AIError{Status: 429, Code: "ai_budget_exhausted"})
//   - any other error: the model fails mid-answer, after the text so far
//
// Usage on the done frame counts one token per 4 bytes, so a test can assert
// that usage is passed through, not that it is priced right.
func NewAIServer(t testing.TB, answer func(req core.AIRequest) (string, error)) *AIServer {
	t.Helper()
	s := &AIServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req core.AIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeAIRefusal(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		s.mu.Lock()
		s.calls = append(s.calls, AICall{AppID: r.Header.Get("X-MS-App-ID"), Request: req})
		s.mu.Unlock()

		text, err := answer(req)
		var refusal *core.AIError
		if errors.As(err, &refusal) && refusal.Status != 0 {
			writeAIRefusal(w, refusal.Status, refusal.Code, refusal.Message)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		half := len(text) / 2
		for _, piece := range []string{text[:half], text[half:]} {
			if piece != "" {
				writeAIFrame(w, map[string]any{"type": "delta", "text": piece})
			}
		}
		if err != nil {
			writeAIFrame(w, map[string]any{"type": "error", "code": "provider_error"})
			return
		}
		model := req.Model
		if model == "" {
			model = core.AIModelHaiku
		}
		prompt := len(req.System)
		for _, m := range req.Messages {
			prompt += len(m.Content)
		}
		writeAIFrame(w, map[string]any{"type": "done", "model": model,
			"usage": core.AIUsage{InputTokens: int64(prompt / 4), OutputTokens: int64(len(text) / 4)}})
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	t.Setenv("MS_DISPATCH_URL", srv.URL)
	t.Setenv("MS_INTERNAL_SECRET", "sdktest-ai")
	return s
}

func writeAIRefusal(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
		"code": cmp.Or(code, strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))), "message": message}})
}

func writeAIFrame(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(w, "data: %s\n\n", b)
}
