package sdktest_test

import (
	"context"
	"errors"
	"testing"

	ms "github.com/mirrorstack-ai/app-module-sdk"
	"github.com/mirrorstack-ai/app-module-sdk/auth"
	"github.com/mirrorstack-ai/app-module-sdk/sdktest"
)

func TestAIServer_FakesTheRoute(t *testing.T) {
	fake := sdktest.NewAIServer(t, func(req ms.AIRequest) (string, error) {
		switch req.TemplateKey {
		case "spent":
			return "", &ms.AIError{Status: 429, Code: "ai_budget_exhausted"}
		case "dies":
			return "half", errors.New("overloaded")
		}
		return "answer to " + req.Messages[len(req.Messages)-1].Content, nil
	})
	ctx := auth.Set(context.Background(), auth.Identity{AppID: "app-1"})
	ask := func(tpl string) (ms.AIResponse, error) {
		return ms.AI(ctx, ms.AIRequest{TemplateKey: tpl, Messages: []ms.AIMessage{{Role: ms.AIRoleUser, Content: "q"}}})
	}

	resp, err := ask("")
	if err != nil || resp.Text != "answer to q" || resp.Model != ms.AIModelHaiku {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if _, err := ask("spent"); !errors.Is(err, ms.ErrAILimitReached) {
		t.Fatalf("spent: err = %v", err)
	}
	if resp, err := ask("dies"); !errors.Is(err, ms.ErrAIUnavailable) || resp.Text != "half" {
		t.Fatalf("dies: resp=%+v err=%v", resp, err)
	}
	calls := fake.Calls()
	if len(calls) != 3 || calls[0].AppID != "app-1" || calls[1].Request.TemplateKey != "spent" {
		t.Fatalf("calls = %+v", calls)
	}
}
