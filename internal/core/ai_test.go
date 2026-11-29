package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mirrorstack-ai/app-module-sdk/auth"
)

// aiTestServer points dispatch at h and returns an app-scoped context.
func aiTestServer(t *testing.T, h http.HandlerFunc) context.Context {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv("MS_DISPATCH_URL", srv.URL)
	t.Setenv("MS_INTERNAL_SECRET", "sess-secret")
	return auth.Set(context.Background(), auth.Identity{AppID: "a-456"})
}

func sse(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, f := range frames {
		fmt.Fprintf(w, "data: %s\n\n", f)
	}
}

func TestAI_StreamsAndCollects(t *testing.T) {
	ctx := aiTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/dispatch/apps/a-456/ai/messages" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-MS-App-ID") != "a-456" || r.Header.Get("X-MS-Service-Secret") != "sess-secret" {
			t.Errorf("headers: app=%q secret=%q", r.Header.Get("X-MS-App-ID"), r.Header.Get("X-MS-Service-Secret"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["model"] != AIModelSonnet || body["system"] != "be brief" || body["template_key"] != "tpl-1" || body["max_tokens"] != float64(64) {
			t.Errorf("body = %v", body)
		}
		sse(w, `{"type":"delta","text":"Hel"}`, `{"type":"delta","text":"lo"}`,
			`{"type":"done","model":"anthropic.claude-sonnet-5-5","usage":{"input_tokens":12,"output_tokens":2,"cache_creation_input_tokens":3,"cache_read_input_tokens":4,"calls":1}}`)
	})
	req := AIRequest{Model: AIModelSonnet, System: "be brief", MaxTokens: 64, TemplateKey: "tpl-1",
		Messages: []AIMessage{{Role: AIRoleUser, Content: "hi"}}}

	var pieces []string
	resp, err := AIStream(ctx, req, func(s string) error { pieces = append(pieces, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "Hello" || resp.Model != AIModelSonnet || strings.Join(pieces, "|") != "Hel|lo" {
		t.Fatalf("resp=%+v pieces=%v", resp, pieces)
	}
	if want := (AIUsage{InputTokens: 12, OutputTokens: 2, CacheWriteTokens: 3, CacheReadTokens: 4}); resp.Usage != want {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, want)
	}
	if resp, err := AI(ctx, req); err != nil || resp.Text != "Hello" {
		t.Fatalf("AI = %+v, %v", resp, err)
	}
}

func TestAI_RefusalsMapToOneOutcome(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   error
		code   string
	}{
		{429, `{"error":{"code":"ai_budget_exhausted","message":"the app's AI budget is spent"}}`, ErrAILimitReached, "ai_budget_exhausted"},
		{503, `{"error":{"code":"fuse_day_spend","message":"day cap"}}`, ErrAILimitReached, "fuse_day_spend"},
		{400, `{"error":{"code":"model_not_allowed","message":"no"}}`, ErrAIInvalidRequest, "model_not_allowed"},
		{413, `{"error":{"code":"prompt_too_large","message":"no"}}`, ErrAIInvalidRequest, "prompt_too_large"},
		{503, `{"error":{"code":"gateway_closed","message":"closed"}}`, ErrAIUnavailable, "gateway_closed"},
		{403, `{"error":{"code":"forbidden","message":"bad credential"}}`, ErrAIUnavailable, "forbidden"},
		{404, `404 page not found`, ErrAIUnavailable, ""},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%d_%s", c.status, c.code), func(t *testing.T) {
			ctx := aiTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				fmt.Fprint(w, c.body)
			})
			_, err := AI(ctx, AIRequest{Messages: []AIMessage{{Role: AIRoleUser, Content: "hi"}}})
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			for _, other := range []error{ErrAIInvalidRequest, ErrAILimitReached, ErrAIUnavailable} {
				if other != c.want && errors.Is(err, other) {
					t.Fatalf("err %v also matches %v", err, other)
				}
			}
			var ae *AIError
			if !errors.As(err, &ae) || ae.Status != c.status || ae.Code != c.code {
				t.Fatalf("AIError = %+v", ae)
			}
		})
	}
}

func TestAI_FailureMidAnswerKeepsPartialText(t *testing.T) {
	for name, tail := range map[string]string{
		"error frame": `{"type":"error","code":"provider_overloaded"}`,
		"cut stream":  ``,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := aiTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				frames := []string{`{"type":"delta","text":"par"}`}
				if tail != "" {
					frames = append(frames, tail)
				}
				sse(w, frames...)
			})
			resp, err := AI(ctx, AIRequest{Messages: []AIMessage{{Role: AIRoleUser, Content: "hi"}}})
			if !errors.Is(err, ErrAIUnavailable) || resp.Text != "par" {
				t.Fatalf("resp=%+v err=%v", resp, err)
			}
		})
	}
}

func TestAI_OnDeltaErrorStops(t *testing.T) {
	ctx := aiTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"type":"delta","text":"a"}`, `{"type":"delta","text":"b"}`, `{"type":"done"}`)
	})
	stop := errors.New("client went away")
	resp, err := AIStream(ctx, AIRequest{Messages: []AIMessage{{Role: AIRoleUser, Content: "hi"}}},
		func(string) error { return stop })
	if !errors.Is(err, stop) || resp.Text != "a" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestAI_RefusedLocally(t *testing.T) {
	called := false
	ctx := aiTestServer(t, func(w http.ResponseWriter, r *http.Request) { called = true })
	if _, err := AI(ctx, AIRequest{}); !errors.Is(err, ErrAIInvalidRequest) {
		t.Fatalf("empty messages: err = %v", err)
	}
	if _, err := AI(context.Background(), AIRequest{Messages: []AIMessage{{Role: AIRoleUser, Content: "hi"}}}); err == nil {
		t.Fatal("no app scope: want an error")
	}
	if called {
		t.Fatal("a locally refused call reached the platform")
	}
}
