// Package auth authenticates API callers with static API keys and roles.
//
//	submitter — the onboarding platform's backend: create applications, upload documents, read status
//	reviewer  — onboarding agents: review queue, decisions, re-verify, view documents
//	admin     — everything
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
)

type Role string

const (
	Submitter Role = "submitter"
	Reviewer  Role = "reviewer"
	Admin     Role = "admin"
)

type Principal struct {
	Name string `json:"name"`
	Role Role   `json:"role"`
}

type entry struct {
	hash [32]byte
	p    Principal
}

type Keys struct {
	entries  []entry
	disabled bool
}

// Parse reads "name:role:key" entries separated by commas.
func Parse(spec string) (*Keys, error) {
	k := &Keys{}
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.SplitN(item, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("API key entry must be name:role:key")
		}
		role := Role(parts[1])
		if role != Submitter && role != Reviewer && role != Admin {
			return nil, fmt.Errorf("API key %q: unknown role %q", parts[0], role)
		}
		if len(parts[2]) < 24 {
			return nil, fmt.Errorf("API key %q: key must be at least 24 characters", parts[0])
		}
		k.entries = append(k.entries, entry{sha256.Sum256([]byte(parts[2])), Principal{parts[0], role}})
	}
	if len(k.entries) == 0 {
		return nil, fmt.Errorf("no API keys configured")
	}
	return k, nil
}

// Disabled accepts every request as an admin named "dev". Local use only.
func Disabled() *Keys { return &Keys{disabled: true} }

func (k *Keys) lookup(key string) (Principal, bool) {
	h := sha256.Sum256([]byte(key))
	var found Principal
	ok := 0
	for _, e := range k.entries { // constant-time over all entries
		if subtle.ConstantTimeCompare(h[:], e.hash[:]) == 1 {
			found, ok = e.p, 1
		}
	}
	return found, ok == 1
}

type ctxKey struct{}

func From(ctx context.Context) Principal {
	p, _ := ctx.Value(ctxKey{}).(Principal)
	return p
}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// Require wraps h so only the listed roles (and admin) may call it.
func (k *Keys) Require(h http.HandlerFunc, roles ...Role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p Principal
		if k.disabled {
			p = Principal{Name: "dev", Role: Admin}
		} else {
			key := r.Header.Get("X-API-Key")
			if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				key = b
			}
			var found bool
			if p, found = k.lookup(key); key == "" || !found {
				w.Header().Set("WWW-Authenticate", `Bearer realm="verifiedpoc"`)
				http.Error(w, `{"error":"missing or invalid API key"}`, http.StatusUnauthorized)
				return
			}
		}
		allowed := p.Role == Admin
		for _, r := range roles {
			allowed = allowed || p.Role == r
		}
		if !allowed {
			http.Error(w, `{"error":"this API key's role may not call this endpoint"}`, http.StatusForbidden)
			return
		}
		h(w, r.WithContext(WithPrincipal(r.Context(), p)))
	}
}
