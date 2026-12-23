package core

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func localDevEnv(t *testing.T, localDBURL string) {
	t.Helper()
	for _, name := range []string{"MS_PLATFORM_TOKEN", "MS_PLATFORM_TOKEN_FILE", "MS_INTERNAL_SECRET", localListenAllEnv} {
		t.Setenv(name, "")
	}
	t.Setenv("MS_LOCAL_DB_URL", localDBURL)
}

// startResult runs Start, which blocks for as long as it serves.
func startResult(t *testing.T) error {
	t.Helper()
	m, err := New(Config{ID: "m14b4db3ac7f34e6a880ebc763cb3ca55"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// MS_LOCAL_DB_URL also turns on dev migrations, which need a live database.
	m.devMode = false
	done := make(chan error, 1)
	go func() { done <- m.Start() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Start() is serving; want it to return")
		return nil
	}
}

func TestStartWithoutSecretListensOnLoopback(t *testing.T) {
	for name, localDBURL := range map[string]string{
		"no database":    "",
		"local database": "postgres://localhost:5433/mirrorstack",
	} {
		t.Run(name, func(t *testing.T) {
			localDevEnv(t, localDBURL)
			// The port is taken, so Start returns and its error names the address it tried.
			held, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			_, port, _ := net.SplitHostPort(held.Addr().String())
			t.Setenv("PORT", port)
			if err := startResult(t); err == nil || !strings.Contains(err.Error(), "127.0.0.1:"+port) {
				t.Fatalf("Start() = %v; want it to listen on 127.0.0.1:%s", err, port)
			}
		})
	}
}

func TestLocalListenAddr(t *testing.T) {
	localDevEnv(t, "")
	for _, tc := range []struct{ secret, listenAll, want string }{
		{want: "127.0.0.1:8080"},
		{listenAll: "0", want: "127.0.0.1:8080"},
		{listenAll: "1", want: ":8080"},
		{secret: "s", want: ":8080"},
	} {
		t.Setenv("MS_INTERNAL_SECRET", tc.secret)
		t.Setenv(localListenAllEnv, tc.listenAll)
		if got := localListenAddr("8080"); got != tc.want {
			t.Errorf("secret=%q listenAll=%q: localListenAddr = %q; want %q", tc.secret, tc.listenAll, got, tc.want)
		}
	}
}

func TestLocalDevAcceptsOnlyLocalAndConsoleOrigins(t *testing.T) {
	localDevEnv(t, "")
	reached := false
	handler := localDevCORS(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	serve := func(method, origin string) *httptest.ResponseRecorder {
		reached = false
		req := httptest.NewRequestWithContext(context.Background(), method, "/platform/users", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	for _, origin := range []string{
		"https://evil.example", "null", "http://localhost.evil.example",
		"https://apps.mirrorstack.ai.evil.example", "http://apps.mirrorstack.ai", "http://192.168.1.20:3001",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodOptions} {
			rec := serve(method, origin)
			if rec.Code != http.StatusForbidden || reached || rec.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("%s from %q: code=%d reached=%v; want 403 and no CORS grant", method, origin, rec.Code, reached)
			}
		}
	}

	for _, origin := range []string{
		"http://localhost:3001", "http://127.0.0.1:9080", "http://[::1]:3000",
		"https://apps.mirrorstack.ai", "https://account.mirrorstack.ai", "https://apps.alpha.mirrorstack.ai",
	} {
		if rec := serve(http.MethodGet, origin); !reached || rec.Header().Get("Access-Control-Allow-Origin") != origin {
			t.Errorf("GET from %q: reached=%v; want it served with its origin allowed", origin, reached)
		}
		if rec := serve(http.MethodOptions, origin); rec.Code != http.StatusNoContent {
			t.Errorf("preflight from %q: code=%d; want 204", origin, rec.Code)
		}
	}

	if serve(http.MethodPost, ""); !reached {
		t.Error("a request without an Origin header must be served")
	}
}

// A real server and the router of a real module: the check is for requests
// that arrived over a connection, and New must switch it on.
func TestLocalDevRefusesAForeignHost(t *testing.T) {
	localDevEnv(t, "")
	serve := func(host string) int {
		m, err := New(Config{ID: "m14b4db3ac7f34e6a880ebc763cb3ca55"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		srv := httptest.NewServer(m.Router())
		defer srv.Close()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/__mirrorstack/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}

	for _, host := range []string{"evil.example:8080", "localhost.evil.example", "192.168.1.5:9080"} {
		if code := serve(host); code != http.StatusForbidden {
			t.Errorf("Host %q: code=%d; want 403", host, code)
		}
	}
	for _, host := range []string{"localhost:9080", "LOCALHOST", "127.0.0.1:8080", "[::1]:8080", "[::1]"} {
		if code := serve(host); code != http.StatusOK {
			t.Errorf("Host %q: code=%d; want 200", host, code)
		}
	}

	t.Setenv(localListenAllEnv, "1")
	if code := serve("module:8080"); code != http.StatusOK {
		t.Errorf("Host module:8080 with %s=1: code=%d; want 200", localListenAllEnv, code)
	}

	t.Setenv(localListenAllEnv, "")
	t.Setenv("MS_INTERNAL_SECRET", "s")
	if code := serve("module:8080"); code != http.StatusOK {
		t.Errorf("Host module:8080 with a platform secret: code=%d; want 200", code)
	}
}
