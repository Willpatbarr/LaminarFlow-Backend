/*
╔═ mcp_files.go ════════════════════════════════════════════════════════════════════════
║  MCP tools for document folders, file uploads and review requests
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      registerMCPFiles          func
║      uploadGrants              struct    one-time upload addresses, in memory
║      attachmentUploadHandler   func      PUT /api/v1/attachment-uploads/{token}
║      findAnchor                func      anchor_text → character offsets
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      newMCPServer  →  registerMCPFiles
║      rawRoutes     →  attachmentUploadHandler
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/attachment"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/comment"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/document"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The app does three things an agent could not: make a folder, put an image in a document and
// ask someone to review part of one. The first and last are a service call each, like every
// other tool. The upload is different: a file does not fit in a tool's JSON arguments, and an
// agent writing a megabyte of base64 into a call is slow and error-prone. So
// prepare_attachment_upload hands out a one-time address instead, bound to the caller and the
// ticket or document, and the agent sends the bytes there with any HTTP client. The address
// is the credential: it is random, works once, lasts uploadGrantTTL, and lives only in this
// process's memory, so a restart forgets every address not yet used.

const (
	// AttachmentUploadPath is where a prepared upload is sent: PUT, the file as the body.
	AttachmentUploadPath = V1 + "/attachment-uploads/{token}"

	// CodeUploadNotFound is a 404 from the upload address: never issued, already used, or
	// expired. The agent prepares another.
	CodeUploadNotFound = "upload_not_found"

	// CodeAnchorNotFound is a 422 at arguments.anchor_text: the text is not in the field.
	CodeAnchorNotFound = "anchor_not_found"

	// CodeAnchorAmbiguous is a 422 at arguments.anchor_text: the text is in the field more
	// than once and no occurrence was named.
	CodeAnchorAmbiguous = "anchor_ambiguous"

	uploadGrantTTL = 10 * time.Minute
)

/*
┏━ uploadGrants ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃  the upload addresses prepare_attachment_upload issued and nobody used yet
┣━ attributes ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      m      token → uploadGrant
┣━ created by ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
┃      NewMux                          one per process
*/

type uploadGrants struct {
	mu  sync.Mutex
	m   map[string]uploadGrant
	now func() time.Time
}

type uploadGrant struct {
	accountID  string
	ticketID   *string
	documentID *string
	filename   string
	expires    time.Time
}

func newUploadGrants() *uploadGrants {
	return &uploadGrants{m: map[string]uploadGrant{}, now: time.Now}
}

// issue stores g under a new random token and returns the token. Expired grants are dropped
// on the way, so the map stays as small as the uploads actually in flight.
func (u *uploadGrants) issue(g uploadGrant) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("upload grant: %w", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(b)

	u.mu.Lock()
	defer u.mu.Unlock()

	now := u.now()
	for k, v := range u.m {
		if !now.Before(v.expires) {
			delete(u.m, k)
		}
	}
	g.expires = now.Add(uploadGrantTTL)
	u.m[tok] = g

	return tok, nil
}

// take removes and returns the grant for tok. A token works once whatever happens next: an
// upload refused for its size or type needs a new address.
func (u *uploadGrants) take(tok string) (uploadGrant, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()

	g, ok := u.m[tok]
	if !ok {
		return uploadGrant{}, false
	}
	delete(u.m, tok)

	return g, u.now().Before(g.expires)
}

type createFolderArgs struct {
	ProjectID string `json:"project_id" jsonschema:"the project whose documents the folder is for, from list_projects"`
	ParentID  string `json:"parent_id,omitempty" jsonschema:"make it inside this folder of the same project, from list_document_folders; omit for the project's top level"`
	Name      string `json:"name" jsonschema:"1 to 100 characters, on one line; need not be unique"`
}

type prepareUploadArgs struct {
	TicketID   string `json:"ticket_id,omitempty" jsonschema:"the ticket to attach the file to; send exactly one of ticket_id and document_id"`
	DocumentID string `json:"document_id,omitempty" jsonschema:"or the document to attach it to"`
	Filename   string `json:"filename" jsonschema:"what to call the file, for example roadmap.png; used only to name the download"`
}

type uploadPrepared struct {
	UploadURL  string    `json:"upload_url" jsonschema:"where to send the file; absolute when the server could tell its own address, otherwise a path on the MCP server's host"`
	UploadPath string    `json:"upload_path" jsonschema:"the same address as a path"`
	Method     string    `json:"method"`
	ExpiresAt  time.Time `json:"expires_at"`
	MaxBytes   int64     `json:"max_bytes"`
	How        string    `json:"how"`
}

type createReviewArgs struct {
	DocumentID     string   `json:"document_id" jsonschema:"the document to review"`
	AnchorText     string   `json:"anchor_text,omitempty" jsonschema:"the exact text to anchor the request to, as it appears in the document's Markdown (get_document shows it); send this or region_start and region_end"`
	Occurrence     int      `json:"occurrence,omitempty" jsonschema:"which match of anchor_text to use when it appears more than once, counting from 1"`
	RegionStart    *int     `json:"region_start,omitempty" jsonschema:"or the range's start: a character (Unicode code point) offset into the field's Markdown"`
	RegionEnd      *int     `json:"region_end,omitempty" jsonschema:"the range's end, exclusive"`
	FieldID        string   `json:"field_id,omitempty" jsonschema:"for an aspect document: the field the range is in; omit for a normal document"`
	Body           string   `json:"body" jsonschema:"the note to the reviewers, Markdown, up to 50000 characters"`
	ReviewerIDs    []string `json:"reviewer_ids" jsonschema:"the accounts asked to review, from list_members; at least one"`
	IdempotencyKey string   `json:"idempotency_key,omitempty" jsonschema:"makes a retry safe: the same key creates the request once"`
}

type mcpOriginKey struct{}

// withMCPOrigin remembers the scheme and host the MCP request came in on, so a tool can hand
// back an absolute address on the same host. Behind a proxy that sets X-Forwarded-Proto the
// scheme is the proxy's.
func withMCPOrigin(r *http.Request) context.Context {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "https" || p == "http" {
		scheme = p
	}
	if r.Host == "" {
		return r.Context()
	}

	return context.WithValue(r.Context(), mcpOriginKey{}, scheme+"://"+r.Host)
}

/*
┌─ api ───────────────────────────────────────────
│  registers the folder, upload and review request tools
├─ in ────────────────────────────────────────────
│      s       *mcp.Server
│      perms   map[string]auth.Permission
│      d       *mcpDeps
*/

func registerMCPFiles(s *mcp.Server, perms map[string]auth.Permission, d *mcpDeps) {
	addMCPTool(s, perms, "create_document_folder",
		"Creates a folder for a project's documents and returns it: {id, project_id, parent_id, name}. Give parent_id to make it inside "+
			"another folder of the project. File a document in it with save_document's folder_id. Open browsers show it live.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in createFolderArgs) (any, error) {
			if err := requireIDs("project_id", in.ProjectID); err != nil {
				return nil, err
			}
			if err := checkIDs("parent_id", in.ParentID); err != nil {
				return nil, err
			}

			f, err := d.documents.CreateFolder(ctx, me.AccountID, in.ProjectID, in.ParentID, in.Name)
			if err != nil {
				return nil, folderError(err)
			}

			d.feed.publishFolder(realtime.DocumentFolderCreated, me.AccountID, f)

			return asFolderBody(f), nil
		})

	addMCPTool(s, perms, "prepare_attachment_upload",
		"Prepares an upload of a file to a ticket or a document (exactly one of ticket_id and document_id) and returns a one-time address. "+
			"Send the file's bytes to it with PUT as the raw request body (for example: curl -T roadmap.png <upload_url>); no Authorization header "+
			"is needed, the address is the credential. It works once and expires in 10 minutes. The answer to the PUT is the attachment "+
			"{id, filename, content_type, size_bytes, url, markdown}. To show an image in a document, put its markdown in the document's content "+
			"with save_document. Images, pdf, text, csv, markdown, json, zip and Office files are accepted.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in prepareUploadArgs) (any, error) {
			if d.attachments == nil || d.uploads == nil {
				return nil, NewError(http.StatusServiceUnavailable, defaultCode(http.StatusServiceUnavailable), "this server keeps no files")
			}
			if (in.TicketID == "") == (in.DocumentID == "") {
				return nil, newFieldError(defaultCode(http.StatusUnprocessableEntity),
					"send exactly one of ticket_id and document_id", "arguments", "exactly one of ticket_id and document_id is required")
			}
			if err := checkIDs("ticket_id", in.TicketID, "document_id", in.DocumentID); err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Filename) == "" {
				return nil, badArgument("filename", "is required")
			}

			// The owner is checked now, so an agent hears about a wrong id before it sends the
			// file, and again when the file arrives, since it may be archived in between.
			if in.DocumentID != "" {
				if _, err := d.documents.Get(ctx, me.AccountID, in.DocumentID); err != nil {
					return nil, documentError(err)
				}
			} else if _, err := d.tickets.Get(ctx, me.AccountID, in.TicketID); err != nil {
				return nil, ticketError(ctx, d.accounts, err)
			}

			tok, err := d.uploads.issue(uploadGrant{accountID: me.AccountID, ticketID: optional(in.TicketID),
				documentID: optional(in.DocumentID), filename: in.Filename})
			if err != nil {
				return nil, err
			}

			path := strings.Replace(AttachmentUploadPath, "{token}", tok, 1)
			url := path
			if origin, ok := ctx.Value(mcpOriginKey{}).(string); ok {
				url = origin + path
			}

			return uploadPrepared{UploadURL: url, UploadPath: path, Method: http.MethodPut,
				ExpiresAt: time.Now().Add(uploadGrantTTL).UTC(), MaxBytes: d.attachments.MaxBytes(),
				How: "PUT the file as the raw request body to upload_url, once, within 10 minutes. No Authorization header."}, nil
		})

	addMCPTool(s, perms, "create_review_request",
		"Asks people to review part of a document and returns the request: {id, document_id, region_start, region_end, anchor_text, body, "+
			"review_status, reviewers}. Name the part with anchor_text, the exact text as it appears in the document's Markdown (add occurrence "+
			"when it appears more than once), or with region_start and region_end. The reviewers (account ids from list_members) see it under "+
			"Needs my review. Send idempotency_key to make a retry safe. Open browsers show it live.",
		auth.TicketWrite, true, func(ctx context.Context, me auth.Identity, in createReviewArgs) (any, error) {
			if err := requireIDs("document_id", in.DocumentID); err != nil {
				return nil, err
			}
			if err := checkIDs("field_id", in.FieldID); err != nil {
				return nil, err
			}
			for _, id := range in.ReviewerIDs {
				if err := requireIDs("reviewer_ids", resolveMe(me, id)); err != nil {
					return nil, err
				}
			}

			start, end := 0, 0
			switch {
			case in.AnchorText != "" && (in.RegionStart != nil || in.RegionEnd != nil):
				return nil, newFieldError(defaultCode(http.StatusUnprocessableEntity),
					"send anchor_text or region_start and region_end, not both", "arguments", "anchor_text and a region are mutually exclusive")
			case in.AnchorText != "":
				doc, err := d.documents.Get(ctx, me.AccountID, in.DocumentID)
				if err != nil {
					return nil, documentError(err)
				}
				key := document.ContentKey
				if in.FieldID != "" {
					key = in.FieldID
				}
				text, _ := doc.Body[key].(string)
				if start, end, err = findAnchor(text, in.AnchorText, in.Occurrence); err != nil {
					return nil, err
				}
			case in.RegionStart != nil && in.RegionEnd != nil:
				start, end = *in.RegionStart, *in.RegionEnd
			default:
				return nil, newFieldError(defaultCode(http.StatusUnprocessableEntity),
					"send anchor_text, or region_start and region_end", "arguments", "the part to review is required")
			}

			reviewers := make([]string, len(in.ReviewerIDs))
			for i, id := range in.ReviewerIDs {
				reviewers[i] = resolveMe(me, id)
			}

			r, replayed, err := d.comments.CreateReview(ctx, me.AccountID, comment.ReviewParams{
				DocumentID: in.DocumentID, FieldID: optional(in.FieldID), RegionStart: start, RegionEnd: end,
				Body: in.Body, ReviewerIDs: reviewers, IdempotencyKey: optional(in.IdempotencyKey),
			})
			if err != nil {
				return nil, reviewRequestError(err)
			}

			if !replayed {
				d.feed.publishReviewRequest(realtime.ReviewRequestCreated, me.AccountID, r)
			}

			return asReviewRequestBody(r), nil
		})
}

// findAnchor finds needle in text and returns its range in characters (Unicode code points),
// the unit review offsets count in. occurrence counts from 1; 0 means the text must appear
// exactly once.
func findAnchor(text, needle string, occurrence int) (int, int, error) {
	var hits []int
	for from := 0; from <= len(text); {
		i := strings.Index(text[from:], needle)
		if i < 0 {
			break
		}
		hits = append(hits, from+i)
		from += i + len(needle)
	}

	switch {
	case len(hits) == 0:
		return 0, 0, newFieldError(CodeAnchorNotFound, "anchor_text is not in the document",
			"arguments.anchor_text", "not found in the field's Markdown; get_document shows the text as stored")
	case occurrence < 0 || occurrence > len(hits):
		return 0, 0, newFieldError(CodeAnchorNotFound, fmt.Sprintf("anchor_text appears %d times", len(hits)),
			"arguments.occurrence", fmt.Sprintf("must be between 1 and %d", len(hits)))
	case occurrence == 0 && len(hits) > 1:
		return 0, 0, newFieldError(CodeAnchorAmbiguous, fmt.Sprintf("anchor_text appears %d times", len(hits)),
			"arguments.anchor_text", fmt.Sprintf("appears %d times; send occurrence to pick one", len(hits)))
	}

	at := hits[0]
	if occurrence > 0 {
		at = hits[occurrence-1]
	}
	start := utf8.RuneCountInString(text[:at])

	return start, start + utf8.RuneCountInString(needle), nil
}

type uploadedBody struct {
	attachmentBody
	Markdown string `json:"markdown"`
}

/*
┌─ api ───────────────────────────────────────────
│  takes a prepared upload: the file is the request body
├─ in ────────────────────────────────────────────
│      d    *mcpDeps    its attachments and uploads
├─ out ───────────────────────────────────────────
│      http.Handler    201 with the attachment · 404 upload_not_found
*/

func attachmentUploadHandler(d *mcpDeps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d == nil || d.uploads == nil || d.attachments == nil {
			writeError(w, NewError(http.StatusNotFound, CodeUploadNotFound, "no such upload"))
			return
		}

		g, ok := d.uploads.take(r.PathValue("token"))
		if !ok {
			writeError(w, NewError(http.StatusNotFound, CodeUploadNotFound,
				"no such upload: it was never prepared, was used already, or expired; prepare another"))
			return
		}

		// A declared length over the limit is refused before reading; anything else is
		// caught by the limit the service enforces while it reads.
		if r.ContentLength > d.attachments.MaxBytes() {
			writeStatusError(w, tooLarge(d.attachments.MaxBytes()))
			return
		}

		a, _, err := d.attachments.Create(r.Context(), g.accountID, attachment.CreateParams{
			TicketID: g.ticketID, DocumentID: g.documentID, Filename: g.filename,
			DeclaredType: r.Header.Get("Content-Type"), File: r.Body,
		})
		if err != nil {
			writeStatusError(w, attachmentError(d.attachments, err))
			return
		}
		d.feed.publishAttachment(realtime.AttachmentCreated, g.accountID, a)

		body := uploadedBody{attachmentBody: asAttachmentBody(a)}
		if strings.HasPrefix(a.ContentType, "image/") {
			body.Markdown = "![" + markdownAlt(a.Filename) + "](" + body.URL + ")"
		} else {
			body.Markdown = "[" + markdownAlt(a.Filename) + "](" + body.URL + ")"
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(body)
	})
}

// markdownAlt keeps a filename from closing the brackets it sits in.
func markdownAlt(s string) string {
	return strings.NewReplacer("[", "(", "]", ")", "\n", " ").Replace(s)
}

// writeStatusError writes any error huma could have answered with, in the error envelope.
func writeStatusError(w http.ResponseWriter, err error) {
	var e *Error
	if errors.As(err, &e) {
		writeError(w, e)
		return
	}

	var se huma.StatusError
	if errors.As(err, &se) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(se.GetStatus())
		_ = json.NewEncoder(w).Encode(se)

		return
	}

	writeError(w, NewError(http.StatusInternalServerError, defaultCode(http.StatusInternalServerError), "unexpected error occurred"))
}
