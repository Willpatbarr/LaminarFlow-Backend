package realtime

import "github.com/coder/websocket"

// Kept out of hub.go, whose string constants are the event types a test reads.

// StatusCredentialEnded is the close code a connection gets when the credential it was
// opened with stops being valid while it is open (LMFS-68): its account was deleted, its
// session signed out, or its token revoked. 4401 is in the range RFC 6455 leaves to
// applications, and echoes HTTP 401: reconnecting with the same credential is refused with
// a 401 before the upgrade, so the client should sign in again rather than retry. The
// close reason is one of the Reason* constants.
const StatusCredentialEnded websocket.StatusCode = 4401

const (
	ReasonAccountDeleted = "account_deleted"
	ReasonSignedOut      = "signed_out"
	ReasonTokenRevoked   = "token_revoked"
)
