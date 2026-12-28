package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCallChecksTargetAndPath(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.RequestURI)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("MS_DISPATCH_URL", srv.URL)
	m, err := New(Config{ID: "m14b4db3ac7f34e6a880ebc763cb3ca55"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, tc := range []struct{ target, path string }{
		{"m0123", "/internal/../secret"},
		{"m0123", "/internal/./users"},
		{"m0123", "/internal//users"},
		{"m0123", "/internal/%2e%2e/secret"},
		{"m0123", "/internal/a%2Fb"},
		{"m0123", "/internal/users#part"},
		{"m0123", `/internal\users`},
		{"m0123", "internal/users"},
		{"m0123", "https://example.test/internal/users"},
		{"m0123", ""},
		{"", "/internal/users"},
		{"..", "/internal/users"},
		{"m0123/other", "/internal/users"},
		{"m0123?x=1", "/internal/users"},
		{"m0123#x", "/internal/users"},
		{"m0123%2F", "/internal/users"},
	} {
		if err := m.Call(context.Background(), tc.target, http.MethodGet, tc.path, nil, nil); err == nil {
			t.Errorf("Call(%q, %q) = nil; want a refusal", tc.target, tc.path)
		}
		if err := m.CallWithOptions(context.Background(), tc.target, http.MethodGet, tc.path, nil, nil, CallOptions{}); err == nil {
			t.Errorf("CallWithOptions(%q, %q) = nil; want a refusal", tc.target, tc.path)
		}
	}
	if len(got) != 0 {
		t.Fatalf("refused calls reached dispatch: %q", got)
	}

	// The shapes modules use: a module id, its UUID form or a slug, and a route
	// with an optional query that may carry encoded characters.
	for _, tc := range []struct{ target, path string }{
		{"m0123", "/platform/users?limit=10"},
		{"14b4db3a-c7f3-4e6a-880e-bc763cb3ca55", "/internal/authorize-url?redirect_uri=https%3A%2F%2Fa.test%2Fcb&x=.."},
		{"user-profile", "/public/profile-fields/"},
	} {
		got = nil
		if err := m.Call(context.Background(), tc.target, http.MethodGet, tc.path, nil, nil); err != nil {
			t.Errorf("Call(%q, %q) = %v", tc.target, tc.path, err)
		}
		want := "/v1/dispatch/apps/module/" + tc.target + tc.path
		if len(got) != 1 || got[0] != want {
			t.Errorf("dispatch got %q; want %q", got, want)
		}
	}
}
