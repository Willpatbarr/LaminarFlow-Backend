/*
╔═ context.go ══════════════════════════════════════════════════════════════════════════
║  auth · identity on the request context
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      NewContext     func
║      FromContext    func
║      Via            func
║      WithVia        func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      internal/api middleware  →  writes
║      every authenticated handler  →  reads
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package auth

import "context"

// contextKey is unexported so no other package can write an Identity onto a
// context. Only the middleware puts one there, which is what lets a handler
// treat its presence as proof rather than as a hint.
type contextKey struct{}

/*
┌─ auth ──────────────────────────────────────────
│  attaches a resolved identity to a context
├─ in ────────────────────────────────────────────
│      ctx    context.Context
│      id     Identity
├─ out ───────────────────────────────────────────
│      context.Context
*/

func NewContext(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, contextKey{}, id)
}

/*
┌─ auth ──────────────────────────────────────────
│  reads the identity the middleware resolved
├─ in ────────────────────────────────────────────
│      ctx    context.Context
├─ out ───────────────────────────────────────────
│      Identity           zero when unauthenticated
│      bool               false when unauthenticated
├─ example ───────────────────────────────────────
│      after middleware  →  Identity{…}, true
*/

func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	return id, ok
}

/*
┌─ auth ──────────────────────────────────────────
│  the API token a request was made with, if any
├─ in ────────────────────────────────────────────
│      ctx    context.Context
├─ out ───────────────────────────────────────────
│      id, label    *string    both nil for a session or no identity
├─ example ───────────────────────────────────────
│      token request    →  "5d1f…", "CI deploy key"
│      browser session  →  nil, nil
*/

// viaKey holds what the server itself is acting through, set by WithVia.
type viaKey struct{}

// WithVia marks writes the server makes on an account's behalf with no request behind them:
// GitHub polling. They carry the label and no token id, which readers already show, since a
// token whose row is gone looks the same.
func WithVia(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, viaKey{}, label)
}

// Via is what internal/activity and internal/comment store as via_token_id and
// via_token_label (LFW-109): which token made a write, so a change an agent made with a
// person's own token can be told apart from one the person made by hand. Only the id and
// the label, never the prefix or any part of the secret.
func Via(ctx context.Context) (id, label *string) {
	if l, ok := ctx.Value(viaKey{}).(string); ok {
		return nil, &l
	}

	who, ok := FromContext(ctx)
	if !ok || who.TokenID == "" {
		return nil, nil
	}
	tid, tlabel := who.TokenID, who.TokenLabel

	return &tid, &tlabel
}
