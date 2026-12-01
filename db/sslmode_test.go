package db

import (
	"context"
	"encoding/json"
	"testing"
)

// T188: the platform vends the sslmode WITH the endpoint. These pin that the
// vended mode is what the pool dials, that the env var is only a fallback, and
// that an unknown mode never reaches the DSN.

func sslCred(mode string) Credential {
	return Credential{Host: "db.example", Port: 5432, Database: "app", Username: "r_app_mod", Token: "tok", SSLMode: mode}
}

// tlsShape reports whether the parsed config dials TLS and whether it keeps a
// cleartext fallback — the two facts sslmode decides in pgx.
func tlsShape(t *testing.T, cred Credential) (tls bool, cleartextFallback bool) {
	t.Helper()
	cfg, err := createPoolConfig(cred, nil)
	if err != nil {
		t.Fatalf("createPoolConfig: %v", err)
	}
	for _, fb := range cfg.ConnConfig.Fallbacks {
		if fb.TLSConfig == nil {
			cleartextFallback = true
		}
	}
	return cfg.ConnConfig.TLSConfig != nil, cleartextFallback
}

func TestVendedSSLModeWinsOverTheEnvironment(t *testing.T) {
	// The module's env says plaintext; the platform says this endpoint needs
	// TLS. The endpoint's own mode must win (an RDS-IAM role over cleartext is
	// refused by pg_hba, T171).
	t.Setenv(envSSLMode, "disable")
	tls, fallback := tlsShape(t, sslCred("require"))
	if !tls || fallback {
		t.Fatalf("vended require: tls=%v cleartextFallback=%v, want TLS with no fallback", tls, fallback)
	}
	tls, _ = tlsShape(t, sslCred("disable"))
	if tls {
		t.Fatal("vended disable dialed TLS")
	}
}

func TestCredentialWithoutSSLModeFallsBackToEnvThenRequire(t *testing.T) {
	t.Setenv(envSSLMode, "disable")
	if tls, _ := tlsShape(t, sslCred("")); tls {
		t.Fatal("unvended mode ignored MS_MODULE_DB_SSLMODE=disable")
	}
	t.Setenv(envSSLMode, "")
	tls, fallback := tlsShape(t, sslCred(""))
	if !tls || fallback {
		t.Fatalf("unset everywhere: tls=%v cleartextFallback=%v, want require (TLS, no fallback)", tls, fallback)
	}
}

func TestUnknownVendedSSLModeIsRefused(t *testing.T) {
	for _, mode := range []string{"required", "require host=evil.example", "REQUIRE"} {
		if err := sslCred(mode).validate(); err == nil {
			t.Errorf("sslMode %q accepted", mode)
		}
		if _, _, err := NewPoolCache().Get(context.Background(), sslCred(mode)); err == nil {
			t.Errorf("PoolCache.Get accepted sslMode %q", mode)
		}
	}
	for mode := range sslModes {
		if err := sslCred(mode).validate(); err != nil {
			t.Errorf("sslMode %q refused: %v", mode, err)
		}
	}
}

func TestSSLModeRidesTheWireAsSslMode(t *testing.T) {
	// The cross-repo contract: api-platform's moduleinvoke.DBCredential and the
	// task broker's database wire both emit "sslMode".
	var c Credential
	if err := json.Unmarshal([]byte(`{"host":"h","port":5432,"database":"d","username":"u","token":"t","sslMode":"prefer"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.SSLMode != "prefer" {
		t.Fatalf("SSLMode=%q, want prefer", c.SSLMode)
	}
	out, _ := json.Marshal(Credential{Host: "h"})
	if string(out) != `{"host":"h","port":0,"database":"","username":"","token":""}` {
		t.Fatalf("an empty SSLMode must be omitted on the wire, got %s", out)
	}
}

func TestPoolKeySeparatesTransportModes(t *testing.T) {
	t.Setenv(envSSLMode, "")
	if sslCred("require").cacheKey() == sslCred("disable").cacheKey() {
		t.Fatal("a require pool and a disable pool share one cache key")
	}
	if sslCred("").cacheKey() != sslCred("require").cacheKey() {
		t.Fatal("unset and require resolve to the same transport but key differently")
	}
}

func TestRenewalMayNotChangeTheTransport(t *testing.T) {
	t.Setenv(envSSLMode, "")
	// A rollout that starts vending the field mid-task resolves to the same
	// effective mode: not a scope change.
	same := &rotatingDBProvider{credentials: []Credential{sslCred("require")}}
	cfg, err := createPoolConfig(sslCred(""), same)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.BeforeConnect(context.Background(), cfg.ConnConfig.Copy()); err != nil {
		t.Fatalf("unset -> require refused: %v", err)
	}
	downgrade := &rotatingDBProvider{credentials: []Credential{sslCred("disable")}}
	cfg, err = createPoolConfig(sslCred("require"), downgrade)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.BeforeConnect(context.Background(), cfg.ConnConfig.Copy()); err == nil {
		t.Fatal("a renewal that downgrades require -> disable was accepted")
	}
}
