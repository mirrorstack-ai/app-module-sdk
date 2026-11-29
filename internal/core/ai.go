package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ms.AI is the module->model gateway (app-module-sdk#220, core-v2#1406). A module never holds a model
// credential: it POSTs the call to dispatch, which authenticates the MODULE from its credential (never a
// body claim), checks the app's AI budget, calls the model and meters the cost to the APP as this module's
// usage (model list price x1.2, applied once by billing). The wire is the platform model gateway's:
//
//	POST {MS_DISPATCH_URL}/v1/dispatch/apps/{appID}/ai/messages
//	  headers: X-MS-App-ID, X-MS-Service-Secret
//	  body:    {"model","system","messages":[{"role","content"}],"max_tokens","template_key"}
//	refused before any model call: a non-2xx JSON body {"error":{"code","message"}}
//	served: text/event-stream, "data: <json>" frames —
//	  {"type":"delta","text":"..."} ... then {"type":"done","model":"...","usage":{...}}
//	  or {"type":"error","code":"..."} when the model failed mid-answer.

// Model ids the platform roster serves (api-platform internal/agent/models.go). An empty AIRequest.Model
// takes the platform default, today the cheapest enabled model (AIModelHaiku).
const (
	AIModelHaiku  = "anthropic.claude-haiku-5-5"
	AIModelSonnet = "anthropic.claude-sonnet-5-5"
	AIModelOpus   = "anthropic.claude-opus-5-5"
	AIModelFable  = "anthropic.claude-fable-5-1"
)

// AIModels lists the roster ids above, cheapest first.
func AIModels() []string {
	return []string{AIModelHaiku, AIModelSonnet, AIModelOpus, AIModelFable}
}

// AI message roles.
const (
	AIRoleUser      = "user"
	AIRoleAssistant = "assistant"
)

// AIMessage is one conversation turn.
type AIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// AIRequest is one model call. Messages must end on a user message.
type AIRequest struct {
	// Model is a roster id (AIModelHaiku ...); "" = the platform default.
	Model string `json:"model,omitempty"`
	// System is the system prompt. The platform caches it across calls.
	System   string      `json:"system,omitempty"`
	Messages []AIMessage `json:"messages"`
	// MaxTokens caps the answer; 0 = the platform default. The platform clamps it to its own ceiling.
	MaxTokens int64 `json:"max_tokens,omitempty"`
	// TemplateKey names the budget line the call is charged against and is stamped on the usage
	// event ("" = the app-wide AI budget). It is a label of THIS module's, scoped to the app.
	TemplateKey string `json:"template_key,omitempty"`
}

// AIUsage is the token count the platform metered for one call.
type AIUsage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens"`
}

// AIResponse is the answer of one call.
type AIResponse struct {
	Text  string
	Model string
	Usage AIUsage
}

// The three outcomes a module branches on. Every ms.AI error matches exactly one with errors.Is; the
// *AIError behind it carries the platform's status and code.
var (
	// ErrAIInvalidRequest: the request itself is wrong (empty messages, a model the roster does not serve,
	// too large). Retrying the same request fails again.
	ErrAIInvalidRequest = errors.New("mirrorstack: AI request invalid")
	// ErrAILimitReached: a spend limit refused the call before the model ran (the app's AI budget or a
	// per-call/per-day fuse). Show the operator the limit; do not retry in a loop.
	ErrAILimitReached = errors.New("mirrorstack: AI limit reached")
	// ErrAIUnavailable: the platform or the model could not answer (closed, unreachable, failed mid-answer).
	// A later retry may succeed.
	ErrAIUnavailable = errors.New("mirrorstack: AI unavailable")
)

// AIError is the platform's answer to a call that did not complete.
type AIError struct {
	Status  int    // HTTP status; 0 when the request never got an answer
	Code    string // the platform's error code, e.g. "model_not_allowed", "ai_budget_exhausted"
	Message string
	kind    error
	cause   error
}

func (e *AIError) Error() string {
	msg := "mirrorstack: ms.AI"
	if e.Status != 0 {
		msg += fmt.Sprintf(" -> %d", e.Status)
	}
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

// Is matches the outcome sentinel; Unwrap exposes a transport cause (context.DeadlineExceeded ...).
func (e *AIError) Is(target error) bool { return target == e.kind }
func (e *AIError) Unwrap() error        { return e.cause }

// aiErrorKind sorts a refusal into one outcome. A code naming a limit wins over its status, so a fuse the
// platform answers with 503 still reads as a limit, not an outage.
func aiErrorKind(status int, code string) error {
	switch {
	case strings.HasPrefix(code, "fuse_"), strings.Contains(code, "budget"), status == http.StatusTooManyRequests:
		return ErrAILimitReached
	case status == http.StatusUnauthorized, status == http.StatusForbidden, status == http.StatusNotFound:
		return ErrAIUnavailable // a credential or a missing route is the platform's state, not the request's
	case status >= 400 && status < 500:
		return ErrAIInvalidRequest
	}
	return ErrAIUnavailable
}

// aiCallTimeout bounds one call end to end. The platform gives a model turn 3 minutes; the rest is slack
// for the budget check and the stream. callHTTP's 15 s would cut every long answer.
const aiCallTimeout = 4 * time.Minute

// aiMaxFrame bounds one SSE line, so a broken stream cannot grow the buffer without limit.
const aiMaxFrame = 1 << 20

var aiHTTP = &http.Client{Timeout: aiCallTimeout}

// AI makes one model call for the current app and returns the whole answer. See AIStream.
func AI(ctx context.Context, req AIRequest) (AIResponse, error) {
	return AIStream(ctx, req, nil)
}

// AIStream makes one model call for the current app, handing each piece of the answer to onDelta as it
// arrives (nil = only collect). An onDelta error stops the call and is returned as is. On a failure the
// response holds whatever text arrived before it.
func AIStream(ctx context.Context, req AIRequest, onDelta func(text string) error) (AIResponse, error) {
	if len(req.Messages) == 0 {
		return AIResponse{}, &AIError{Code: "invalid_request", Message: "messages must not be empty", kind: ErrAIInvalidRequest}
	}
	appID, err := appIDFromContext(ctx, "AI")
	if err != nil {
		return AIResponse{}, err
	}
	secret, err := outboundServiceSecret(ctx, "AI")
	if err != nil {
		return AIResponse{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return AIResponse{}, err
	}
	target := dispatchBaseFor(ctx) + dispatchIngressPrefix + "/apps/" + url.PathEscape(appID) + "/ai/messages"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return AIResponse{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	hreq.Header.Set("X-MS-App-ID", appID)
	if secret != "" {
		hreq.Header.Set("X-MS-Service-Secret", secret)
	}

	resp, err := aiHTTP.Do(hreq)
	if err != nil {
		return AIResponse{}, &AIError{Message: "the platform did not answer", kind: ErrAIUnavailable, cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return AIResponse{}, aiRefusal(resp)
	}
	return readAIStream(resp.Body, onDelta)
}

// aiRefusal reads a pre-stream refusal: {"error":{"code","message"}}, or any other body as the message.
func aiRefusal(resp *http.Response) *AIError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	e := &AIError{Status: resp.StatusCode}
	if json.Unmarshal(raw, &env) == nil && env.Error.Code != "" {
		e.Code, e.Message = env.Error.Code, env.Error.Message
	} else {
		e.Message = strings.TrimSpace(string(raw))
	}
	e.kind = aiErrorKind(e.Status, e.Code)
	return e
}

type aiFrame struct {
	Type  string  `json:"type"`
	Text  string  `json:"text"`
	Code  string  `json:"code"`
	Model string  `json:"model"`
	Usage AIUsage `json:"usage"`
}

// readAIStream folds the SSE frames into one response. A stream that ends without a done frame is a
// failure: the answer may be cut short, and a module must not store half an answer as a whole one.
func readAIStream(body io.Reader, onDelta func(string) error) (AIResponse, error) {
	var out AIResponse
	var text strings.Builder
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), aiMaxFrame)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue // blank separators, comments, other SSE fields
		}
		var f aiFrame
		if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &f); err != nil {
			out.Text = text.String()
			return out, &AIError{Status: http.StatusBadGateway, Code: "stream_unreadable", kind: ErrAIUnavailable, cause: err}
		}
		switch f.Type {
		case "delta":
			text.WriteString(f.Text)
			if onDelta != nil {
				if err := onDelta(f.Text); err != nil {
					out.Text = text.String()
					return out, err
				}
			}
		case "done":
			out.Text, out.Model, out.Usage = text.String(), f.Model, f.Usage
			return out, nil
		case "error":
			out.Text = text.String()
			code := f.Code
			if code == "" {
				code = "provider_error"
			}
			return out, &AIError{Status: http.StatusBadGateway, Code: code, Message: "the model failed mid-answer", kind: ErrAIUnavailable}
		}
	}
	out.Text = text.String()
	return out, &AIError{Status: http.StatusBadGateway, Code: "stream_cut", Message: "the answer ended before it was done", kind: ErrAIUnavailable, cause: sc.Err()}
}
