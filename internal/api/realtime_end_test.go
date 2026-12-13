package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"

	"github.com/coder/websocket"
)

// LMFS-68. A socket ends when the credential it was opened with does: its account deleted,
// its session signed out, its token revoked. Each closes with 4401 and a reason the app
// can read, and no other socket is touched.

// closedWith reads until the socket closes and returns the close status and reason. Events
// in flight before the close are skipped.
func closedWith(t *testing.T, c *websocket.Conn) (websocket.StatusCode, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for {
		_, _, err := c.Read(ctx)
		if err == nil {
			continue
		}
		var ce websocket.CloseError
		if errors.As(err, &ce) {
			return ce.Code, ce.Reason
		}
		t.Fatalf("the socket did not close with a close frame: %v", err)
	}
}

// stillOpen checks a socket still gets events: a ticket made now reaches it.
func (f feed) stillOpen(t *testing.T, c *websocket.Conn) {
	t.Helper()

	f.create(t, f.willC, "still open?")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); err != nil {
		t.Errorf("a socket that should be open: %v", err)
	}
}

func TestDeletingAnAccountClosesItsSockets(t *testing.T) {
	f := newFeed(t)

	sarahs := f.open(t, f.cookie(f.sarahC))
	sarahsToken := f.open(t, http.Header{"Authorization": {"Bearer " + createToken(t, f.mux, f.sarahC, "ticket:read").Token}})
	wills := f.open(t, f.cookie(f.willC))

	if rec := call(t, f.mux, http.MethodDelete, V1+"/accounts/me", nil, f.sarahC); rec.Code != http.StatusOK {
		t.Fatalf("delete account: %d %s", rec.Code, rec.Body)
	}

	for name, c := range map[string]*websocket.Conn{"session": sarahs, "token": sarahsToken} {
		if code, reason := closedWith(t, c); code != realtime.StatusCredentialEnded || reason != realtime.ReasonAccountDeleted {
			t.Errorf("sarah's %s socket closed with %d %q, want 4401 %q", name, code, reason, realtime.ReasonAccountDeleted)
		}
	}
	f.stillOpen(t, wills)

	// And the credential cannot open a new one.
	if resp := f.refused(t, f.cookie(f.sarahC)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("reconnect after delete: %d, want 401", resp.StatusCode)
	}
}

func TestSigningOutClosesThatSessionsSocketOnly(t *testing.T) {
	f := newFeed(t)

	rec := call(t, f.mux, http.MethodPost, V1+"/auth/login", map[string]string{
		"email": "will@example.com", "password": "correct horse battery",
	}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second login: %d %s", rec.Code, rec.Body)
	}
	second := sessionCookieOf(t, rec)

	first := f.open(t, f.cookie(f.willC))
	other := f.open(t, f.cookie(second))

	if rec := call(t, f.mux, http.MethodPost, V1+"/auth/logout", nil, second); rec.Code >= 300 {
		t.Fatalf("logout: %d %s", rec.Code, rec.Body)
	}

	if code, reason := closedWith(t, other); code != realtime.StatusCredentialEnded || reason != realtime.ReasonSignedOut {
		t.Errorf("signed-out socket closed with %d %q, want 4401 %q", code, reason, realtime.ReasonSignedOut)
	}
	f.stillOpen(t, first)
}

func TestRevokingATokenClosesItsSocket(t *testing.T) {
	f := newFeed(t)

	tok := createToken(t, f.mux, f.willC, "ticket:read")
	c := f.open(t, http.Header{"Authorization": {"Bearer " + tok.Token}})
	session := f.open(t, f.cookie(f.willC))

	if rec := call(t, f.mux, http.MethodDelete, V1+"/auth/tokens/"+tok.ID, nil, f.willC); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}

	if code, reason := closedWith(t, c); code != realtime.StatusCredentialEnded || reason != realtime.ReasonTokenRevoked {
		t.Errorf("revoked token's socket closed with %d %q, want 4401 %q", code, reason, realtime.ReasonTokenRevoked)
	}
	f.stillOpen(t, session)
}
