// Package mirrorstack is the Go SDK for building modules on MirrorStack.
//
// Use Init() + Start() for the convenience API, or New() for testing and advanced use.
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/mirrorstack-ai/app-module-sdk/httpx"
	"github.com/mirrorstack-ai/app-module-sdk/internal/contributions"
	"github.com/mirrorstack-ai/app-module-sdk/internal/httputil"
)

// This file holds contribution slots: declaring them, and reading what others registered.
//
// Split out of a single 1069-line module.go — the SDK's own version of the
// catch-all this codebase tells module authors not to write.

// built once at the call site and the Module just stores the
// resulting Slot.
func (m *Module) ProvideSlot(slot contributions.Slot) {
	if err := m.contribReg.Define(slot); err != nil {
		panic("mirrorstack: Provide: " + err.Error())
	}
}

// NewContributionSlot builds a Slot whose validator first unmarshals into T
// with DisallowUnknownFields, then validates against the same JSON Schema
// published in the manifest. Strict decoding rejects undeclared fields and
// trailing values; schema validation also enforces required keys that Go's
// decoder would otherwise silently replace with zero values. Schema tag is the
// Go type name, surfaced on the manifest.
func NewContributionSlot[T any](key string) contributions.Slot {
	var zero T
	schemaTag := fmt.Sprintf("%T", zero)
	payloadSchema, err := derivePayloadSchema[T]()
	if err != nil {
		panic("mirrorstack: Provide(" + key + ") payload schema derivation failed: " + err.Error())
	}
	validateSchema, err := contributions.CompilePayloadValidator(payloadSchema)
	if err != nil {
		panic("mirrorstack: Provide(" + key + ") payload schema compilation failed: " + err.Error())
	}
	return contributions.NewSlot(key, schemaTag, payloadSchema, func(data json.RawMessage) error {
		var v T
		if err := httpx.UnmarshalStrict(data, &v); err != nil {
			return err
		}
		return validateSchema(data)
	})
}

// Provide is the top-level entry point modules call from
// main.go to declare an extension slot others contribute to:
//
//	ms.Provide[ProviderContribution]("providers")
//
// Builds the type-aware Slot and stores it on the default module.
// Panics on duplicate key or before ms.Init — matches the existing
// RegisterUI / RequirePermission startup-error conventions.
func Provide[T any](key string) {
	mustDefault("Provide").ProvideSlot(NewContributionSlot[T](key))
}

// Contributions returns every contribution slot the default module
// has declared. Surfaced for the manifest builder + tests.
func Contributions() []contributions.SlotInfo {
	if defaultModule == nil {
		return nil
	}
	return defaultModule.contribReg.List()
}

// StoredContributions returns the contributions OTHER modules have registered
// into one of THIS module's slots (slot key as declared via Provide),
// newest first. It reads the SDK-managed <moduleID>_contributions store — the
// canonical registry the platform's install-time auto-register writes to. Each
// entry's OwnerModuleID is the contributing module's canonical UUID, which a
// host can use to address that module. ID remains populated as a compatibility
// alias. Use this on the HOST side to consume contributions (e.g. oauth-core
// listing its registered auth providers).
//
// A host installed before the SDK provisioned this store on install has no
// table for the app yet; the first read creates it (see Storage.WithTable) and
// returns empty, instead of failing the host with a missing-relation error it
// has no way to act on.
func (m *Module) StoredContributions(ctx context.Context, slot string) ([]contributions.Contribution, error) {
	// m.DB, not the package-level DB: that one resolves through the DEFAULT
	// module, so a non-default *Module would read another module's pool.
	q, release, err := m.DB(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var out []contributions.Contribution
	if err := m.contribStorage.WithTable(ctx, q, func() error {
		var listErr error
		out, listErr = m.contribStorage.List(ctx, q, slot)
		return listErr
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// StoredContributions reads stored contributions for a slot on the default
// module. Panics if Init has not been called. See Module.StoredContributions.
func StoredContributions(ctx context.Context, slot string) ([]contributions.Contribution, error) {
	return mustDefault("StoredContributions").StoredContributions(ctx, slot)
}

// localDevCORS answers cross-origin requests from localhost and the MirrorStack
// consoles, preflights included, and refuses every other Origin. A request
// without an Origin header passes. Unless MS_LOCAL_LISTEN_ALL=1, a request that
// arrived at a server must also name this computer in its Host; an in-process
// call (a unit test, the Lambda envelope) never crossed the network. Installed on the module router only when no
// platform-secret source is configured (auth.SecretConfigured() == false) —
// gated parallel to the auth/proxy-guard bypasses so it is never active in
// tunnel/prod, regardless of which secret env var carries the token.
func localDevCORS(next http.Handler) http.Handler {
	anyHost := os.Getenv(localListenAllEnv) == "1"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// net/http sets this key on every request a server accepted.
		served := r.Context().Value(http.LocalAddrContextKey) != nil
		if served && !anyHost && !isLocalHost(r.Host) {
			httputil.JSON(w, http.StatusForbidden, httputil.ErrorResponse{Error: "host not allowed in local development"})
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			w.Header().Add("Vary", "Origin")
			if !isLocalDevOrigin(origin) {
				httputil.JSON(w, http.StatusForbidden, httputil.ErrorResponse{Error: "origin not allowed in local development"})
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-MS-Internal-Secret")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLocalHost reports whether a Host header names this computer: localhost,
// 127.0.0.1 or [::1], with any port.
func isLocalHost(host string) bool {
	switch strings.ToLower((&url.URL{Host: host}).Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// consoleOrigins are the MirrorStack consoles that may call a local module.
var consoleOrigins = map[string]bool{
	"https://apps.mirrorstack.ai":          true,
	"https://account.mirrorstack.ai":       true,
	"https://apps.alpha.mirrorstack.ai":    true,
	"https://account.alpha.mirrorstack.ai": true,
}

func isLocalDevOrigin(origin string) bool {
	if consoleOrigins[origin] {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
