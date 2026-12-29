package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/auth"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/realtime"
	"github.com/Willpatbarr/LaminarFlow-Backend/internal/ticket"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ADR 0009, the whole rule in one place: two teams with one person each, in the same
// workspace, and the outsider goes through every REST operation in the OpenAPI document,
// every MCP tool and every change-feed event type, and gets nothing of the other team.
//
// "Nothing" is checked three ways:
//
//   - Same as missing. A probe that names the other team's things is sent twice: once with
//     the real ids, once with ids that exist nowhere. Status, code and error locations must
//     match, and a success must be the same body - so the answer cannot tell "not yours"
//     from "not there".
//   - No trace. No response, tool result or frame the outsider receives contains the other
//     team's marker text or any of its ids (apart from ids the outsider itself sent).
//   - Nothing changed. Alice's export is byte-identical before and after Bob's probes.
//
// It is exhaustive by construction, like TestEveryEventTypeHasAReadPermission: an operation,
// tool or event type with no row here fails the test, and so does a row for one that is
// gone. A new endpoint is isolated or it does not ship.

const isoMark = "ALICEMARK"

// isoProbe is one REST call the outsider makes.
type isoProbe struct {
	method, path string
	body         any       // JSON, with {placeholders}; nil for none
	header       [2]string // one optional header
	// self: the call is about the caller's own things (or nobody's), so there is no missing
	// version to compare with. Still checked for traces of the other team.
	self bool
	// as names whose session makes the call when it is not Bob's: "dave" (an account in no
	// team, for deleting itself), "bob2" (a second session of Bob's, for logging out), "anon".
	as string
	// multipart: the body is an upload owned by the ticket named in owner.
	multipart bool
	owner     string
}

// isoProbes is every operation of the OpenAPI document. {x} is Alice's x; {b_x} is Bob's.
func isoProbes() map[string]isoProbe {
	list := map[string]any{"limit": 50}
	filterEq := func(field, v string) map[string]any {
		return map[string]any{"limit": 50, "filter": map[string]any{"op": "and",
			"conditions": []any{map[string]any{"field": field, "op": "eq", "value": v}}}}
	}
	ticketPut := map[string]any{"title": "x", "description": "x", "status_id": nil, "assignee_id": nil}

	return map[string]isoProbe{
		"DELETE " + V1 + "/accounts/me": {self: true, as: "dave"},
		"POST " + V1 + "/activity/list": {body: map[string]any{"limit": 50, "filter": map[string]any{"op": "and", "conditions": []any{
			map[string]any{"field": "entity_type", "op": "eq", "value": "ticket"},
			map[string]any{"field": "entity_id", "op": "eq", "value": "{ticket}"}}}}},

		"GET " + V1 + "/aspect-types?team_id={team}":                {},
		"POST " + V1 + "/aspect-types":                              {body: map[string]any{"team_id": "{team}", "name": "x"}},
		"POST " + V1 + "/aspect-types/import":                       {body: map[string]any{"team_id": "{team}", "format_version": 1, "name": "x", "fields": []any{map[string]any{"label": "a", "position": 1}}}},
		"DELETE " + V1 + "/aspect-types/{aspect}":                   {},
		"GET " + V1 + "/aspect-types/{aspect}":                      {},
		"PUT " + V1 + "/aspect-types/{aspect}":                      {body: map[string]any{"name": "x"}},
		"GET " + V1 + "/aspect-types/{aspect}/export":               {},
		"POST " + V1 + "/aspect-types/{aspect}/fields":              {body: map[string]any{"label": "x"}},
		"DELETE " + V1 + "/aspect-types/{aspect}/fields/{field}":    {},
		"PUT " + V1 + "/aspect-types/{aspect}/fields/{field}":       {body: map[string]any{"label": "x"}},
		"GET " + V1 + "/aspect-types/{aspect}/fields/{field}/usage": {},
		"POST " + V1 + "/aspect-types/{aspect}/reorder":             {body: map[string]any{"field_ids": []string{"{field}"}}},
		"GET " + V1 + "/aspect-types/{aspect}/usage":                {},

		"POST " + V1 + "/attachments":                {multipart: true, owner: "{ticket}"},
		"POST " + V1 + "/attachments/list":           {body: filterEq("ticket_id", "{ticket}")},
		"DELETE " + V1 + "/attachments/{attachment}": {},
		"GET " + V1 + "/attachments/{attachment}":    {},

		"POST " + V1 + "/auth/login":            {self: true, as: "anon", body: map[string]any{"email": "bob@example.com", "password": "correct horse battery"}},
		"POST " + V1 + "/auth/logout":           {self: true, as: "bob2"},
		"GET " + V1 + "/auth/me":                {self: true},
		"POST " + V1 + "/auth/register":         {self: true, as: "anon", body: map[string]any{"email": "erin@example.com", "password": "correct horse battery", "display_name": "Erin"}},
		"POST " + V1 + "/auth/tokens":           {self: true, body: map[string]any{"label": "x", "scopes": []string{"ticket:read"}}},
		"POST " + V1 + "/auth/tokens/list":      {self: true},
		"DELETE " + V1 + "/auth/tokens/{token}": {},

		"POST " + V1 + "/boards/list":                             {body: map[string]any{"project_id": "{project}"}},
		"DELETE " + V1 + "/boards/{board}":                        {},
		"GET " + V1 + "/boards/{board}":                           {},
		"PUT " + V1 + "/boards/{board}":                           {body: map[string]any{"name": "x"}},
		"POST " + V1 + "/boards/{board}/columns":                  {body: map[string]any{"name": "x"}},
		"POST " + V1 + "/boards/{board}/columns/reorder":          {body: map[string]any{"column_ids": []string{"{column}"}}},
		"DELETE " + V1 + "/boards/{board}/columns/{column}":       {},
		"PUT " + V1 + "/boards/{board}/columns/{column}":          {body: map[string]any{"name": "x"}},
		"PUT " + V1 + "/boards/{board}/columns/{column}/statuses": {body: map[string]any{"status_ids": []string{"{status}"}}},

		"POST " + V1 + "/comments":             {body: map[string]any{"ticket_id": "{ticket}", "body": "x"}},
		"POST " + V1 + "/comments/list":        {body: filterEq("ticket_id", "{ticket}")},
		"DELETE " + V1 + "/comments/{comment}": {},
		"PUT " + V1 + "/comments/{comment}":    {body: map[string]any{"body": "x"}},

		"GET " + V1 + "/dashboard":          {self: true},
		"POST " + V1 + "/dashboard/changes": {self: true, body: map[string]any{"changes": []any{map[string]any{"do": "add_project", "project_id": "{project}"}}}},

		"POST " + V1 + "/document-folders":            {body: map[string]any{"project_id": "{project}", "name": "x"}},
		"POST " + V1 + "/document-folders/list":       {body: map[string]any{"project_id": "{project}"}},
		"DELETE " + V1 + "/document-folders/{folder}": {},
		"GET " + V1 + "/document-folders/{folder}":    {},
		"PUT " + V1 + "/document-folders/{folder}":    {body: map[string]any{"name": "x"}},

		"POST " + V1 + "/documents":                 {body: map[string]any{"title": "x", "project_id": "{project}"}},
		"POST " + V1 + "/documents/list":            {body: map[string]any{"limit": 50, "project_id": "{project}"}},
		"DELETE " + V1 + "/documents/{doc}":         {},
		"GET " + V1 + "/documents/{doc}":            {},
		"PUT " + V1 + "/documents/{doc}":            {body: map[string]any{"title": "x", "body": map[string]string{"content": "x"}}, header: [2]string{"If-Match", `"1"`}},
		"POST " + V1 + "/documents/{doc}/unarchive": {},

		"POST " + V1 + "/epics":          {body: map[string]any{"project_id": "{project}", "name": "x"}},
		"POST " + V1 + "/epics/list":     {body: map[string]any{"project_id": "{project}"}},
		"DELETE " + V1 + "/epics/{epic}": {},
		"GET " + V1 + "/epics/{epic}":    {},
		"PUT " + V1 + "/epics/{epic}":    {body: map[string]any{"name": "x"}},

		"POST " + V1 + "/export": {self: true},

		"POST " + V1 + "/labels":           {body: map[string]any{"team_id": "{team}", "name": "x", "color": "blue"}},
		"POST " + V1 + "/labels/list":      {body: map[string]any{"team_id": "{team}"}},
		"DELETE " + V1 + "/labels/{label}": {},
		"GET " + V1 + "/labels/{label}":    {},
		"PUT " + V1 + "/labels/{label}":    {body: map[string]any{"name": "x"}},

		"POST " + V1 + "/members/list": {body: filterEq("team", "{team}")},

		"POST " + V1 + "/milestones":               {body: map[string]any{"project_id": "{project}", "name": "x"}},
		"POST " + V1 + "/milestones/list":          {body: map[string]any{"project_id": "{project}"}},
		"DELETE " + V1 + "/milestones/{milestone}": {},
		"GET " + V1 + "/milestones/{milestone}":    {},
		"PUT " + V1 + "/milestones/{milestone}":    {body: map[string]any{"name": "x"}},

		"GET " + V1 + "/ping": {self: true, as: "anon"},

		"POST " + V1 + "/projects":                         {body: map[string]any{"team_id": "{team}", "name": "x"}},
		"POST " + V1 + "/projects/list":                    {body: filterEq("team", "{team}")},
		"DELETE " + V1 + "/projects/{project}":             {},
		"GET " + V1 + "/projects/{project}":                {},
		"GET " + V1 + "/projects/{project}/delete-preview": {},
		"GET " + V1 + "/projects/{project}/github":         {},
		"PUT " + V1 + "/projects/{project}":                {body: map[string]any{"name": "x"}},
		"POST " + V1 + "/projects/{project}/boards":        {body: map[string]any{"name": "x"}},

		"POST " + V1 + "/review-requests":         {body: map[string]any{"document_id": "{doc}", "region_start": 0, "region_end": 1, "body": "x", "reviewer_ids": []string{"{b_account}"}}},
		"POST " + V1 + "/review-requests/list":    {body: filterEq("document_id", "{doc}")},
		"PUT " + V1 + "/review-requests/{review}": {body: map[string]any{"review_status": "approved"}},

		"POST " + V1 + "/saved-views":          {body: map[string]any{"team_id": "{team}", "name": "x", "layout": "list"}},
		"POST " + V1 + "/saved-views/list":     {body: map[string]any{"team_id": "{team}"}},
		"DELETE " + V1 + "/saved-views/{view}": {},
		"GET " + V1 + "/saved-views/{view}":    {},
		"PUT " + V1 + "/saved-views/{view}":    {body: map[string]any{"name": "x"}},

		// A word both teams' documents hold: Bob's hit is fine, Alice's would carry the marker.
		"POST " + V1 + "/search/list": {self: true, body: map[string]any{"q": "content"}},

		"GET " + V1 + "/settings?scope=team&target_id={team}":                       {},
		"DELETE " + V1 + "/settings/sprint.length_days?scope=team&target_id={team}": {},
		"GET " + V1 + "/settings/sprint.length_days?scope=team&target_id={team}":    {},
		"PUT " + V1 + "/settings/sprint.length_days?scope=team&target_id={team}":    {body: map[string]any{"value": 7}},

		"POST " + V1 + "/sprints":                             {body: map[string]any{"project_id": "{project}", "name": "x"}},
		"POST " + V1 + "/sprints/list":                        {body: map[string]any{"project_id": "{project}"}},
		"DELETE " + V1 + "/sprints/{sprint}":                  {},
		"GET " + V1 + "/sprints/{sprint}":                     {},
		"PUT " + V1 + "/sprints/{sprint}":                     {body: map[string]any{"name": "x"}},
		"POST " + V1 + "/sprints/{sprint}/tickets":            {body: map[string]any{"ticket_id": "{ticket}"}},
		"DELETE " + V1 + "/sprints/{sprint}/tickets/{ticket}": {},

		"POST " + V1 + "/teams":                            {self: true, body: map[string]any{"workspace_id": "{workspace}", "name": "Bob's second"}},
		"POST " + V1 + "/teams/list":                       {self: true, body: list},
		"GET " + V1 + "/teams/{team}":                      {},
		"PUT " + V1 + "/teams/{team}":                      {body: map[string]any{"name": "x"}},
		"GET " + V1 + "/teams/{team}/board-columns":        {},
		"PUT " + V1 + "/teams/{team}/board-columns":        {body: map[string]any{"version": 0, "columns": []any{}}},
		"GET " + V1 + "/teams/{team}/github-log":           {},
		"GET " + V1 + "/teams/{team}/github-rules":         {},
		"PUT " + V1 + "/teams/{team}/github-rules":         {body: map[string]any{"mode": "live", "version": 0, "rules": []any{}}},
		"GET " + V1 + "/teams/{team}/invite-code":          {},
		"POST " + V1 + "/teams/{team}/invite-code/replace": {},
		// A wrong code: the right one would join Bob, which is the feature, not a leak.
		"POST " + V1 + "/teams/join":                       {self: true, body: map[string]any{"code": "ZZZZZ-ZZZZZ"}},
		"POST " + V1 + "/teams/{team}/statuses":            {body: map[string]any{"name": "x", "color": "blue", "category": "done"}},
		"POST " + V1 + "/teams/{team}/statuses/reorder":    {body: map[string]any{"status_ids": []string{"{status}"}}},
		"DELETE " + V1 + "/teams/{team}/statuses/{status}": {},
		"PUT " + V1 + "/teams/{team}/statuses/{status}":    {body: map[string]any{"name": "x"}},

		// Alice made her ticket with this key; Bob's key space is his own.
		"POST " + V1 + "/tickets":                            {body: map[string]any{"project_id": "{project}", "title": "x"}, header: [2]string{"Idempotency-Key", "alice-key"}},
		"POST " + V1 + "/tickets/list":                       {body: filterEq("project", "{project}")},
		"DELETE " + V1 + "/tickets/{ticket}":                 {},
		"GET " + V1 + "/tickets/{ticket}":                    {},
		"PUT " + V1 + "/tickets/{ticket}":                    {body: ticketPut, header: [2]string{"If-Match", `"1"`}},
		"POST " + V1 + "/tickets/{ticket}/documents":         {body: map[string]any{"document_id": "{b_doc}"}},
		"DELETE " + V1 + "/tickets/{ticket}/documents/{doc}": {},
		"GET " + V1 + "/tickets/{ticket}/github":             {},
		"POST " + V1 + "/tickets/{ticket}/move":              {body: map[string]any{"status_id": "{status}"}},
		"POST " + V1 + "/tickets/{ticket}/unarchive":         {},
	}
}

// isoRule is a GitHub rule list of one, moving tickets from a status to another.
func isoRule(to, from string) map[string]any {
	return map[string]any{"mode": "test", "version": 0, "rules": []any{map[string]any{"trigger": "landed", "from": "listed",
		"from_status_ids": []string{from}, "closing_only": false, "repo": "", "to_status_id": to, "enabled": true}}}
}

// isoSecondObjects are writes on Bob's own things that name one of Alice's: each must be
// refused exactly as a missing id is. They are extra rows, not operations, so the
// exhaustiveness check does not count them.
func isoSecondObjects() map[string]isoProbe {
	ticketPut := func(extra map[string]any) map[string]any {
		b := map[string]any{"title": "x", "description": "x", "status_id": nil, "assignee_id": nil}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}

	return map[string]isoProbe{
		"ticket status":    {method: http.MethodPut, path: V1 + "/tickets/{b_ticket}", body: ticketPut(map[string]any{"status_id": "{status}"})},
		"ticket assignee":  {method: http.MethodPut, path: V1 + "/tickets/{b_ticket}", body: ticketPut(map[string]any{"assignee_id": "{alice}"})},
		"ticket label":     {method: http.MethodPut, path: V1 + "/tickets/{b_ticket}", body: ticketPut(map[string]any{"label_ids": []string{"{label}"}})},
		"ticket epic":      {method: http.MethodPut, path: V1 + "/tickets/{b_ticket}", body: ticketPut(map[string]any{"epic_id": "{epic}"})},
		"ticket milestone": {method: http.MethodPut, path: V1 + "/tickets/{b_ticket}", body: ticketPut(map[string]any{"milestone_id": "{milestone}"})},
		"create assignee":  {method: http.MethodPost, path: V1 + "/tickets", body: map[string]any{"project_id": "{b_project}", "title": "x", "assignee_id": "{alice}"}},
		"create label":     {method: http.MethodPost, path: V1 + "/tickets", body: map[string]any{"project_id": "{b_project}", "title": "x", "label_ids": []string{"{label}"}}},
		"team column status": {method: http.MethodPut, path: V1 + "/teams/{b_team}/board-columns", body: map[string]any{"version": 0,
			"columns": []any{map[string]any{"id": nil, "name": "x", "is_visible": true, "status_ids": []string{"{status}"}}}}},
		"github rule to":    {method: http.MethodPut, path: V1 + "/teams/{b_team}/github-rules", body: isoRule("{status}", "{b_status}")},
		"github rule from":  {method: http.MethodPut, path: V1 + "/teams/{b_team}/github-rules", body: isoRule("{b_status}", "{status}")},
		"move to status":    {method: http.MethodPost, path: V1 + "/tickets/{b_ticket}/move", body: map[string]any{"status_id": "{status}"}},
		"move near ticket":  {method: http.MethodPost, path: V1 + "/tickets/{b_ticket}/move", body: map[string]any{"status_id": "{b_status}", "before_id": "{ticket}"}},
		"link doc":          {method: http.MethodPost, path: V1 + "/tickets/{b_ticket}/documents", body: map[string]any{"document_id": "{doc}"}},
		"link team doc":     {method: http.MethodPost, path: V1 + "/tickets/{b_ticket}/documents", body: map[string]any{"document_id": "{teamdoc}"}},
		"link ws doc":       {method: http.MethodPost, path: V1 + "/tickets/{b_ticket}/documents", body: map[string]any{"document_id": "{wsdoc}"}},
		"sprint ticket":     {method: http.MethodPost, path: V1 + "/sprints/{b_sprint}/tickets", body: map[string]any{"ticket_id": "{ticket}"}},
		"doc to project":    {method: http.MethodPut, path: V1 + "/documents/{b_doc}", body: map[string]any{"title": "x", "project_id": "{project}", "body": map[string]string{"content": "x"}}},
		"doc in folder":     {method: http.MethodPost, path: V1 + "/documents", body: map[string]any{"title": "x", "project_id": "{b_project}", "folder_id": "{folder}"}},
		"doc of type":       {method: http.MethodPost, path: V1 + "/documents", body: map[string]any{"title": "x", "type": "aspect", "aspect_type_id": "{aspect}", "team_id": "{b_team}"}},
		"doc in team":       {method: http.MethodPost, path: V1 + "/documents", body: map[string]any{"title": "x", "team_id": "{team}"}},
		"reviewer":          {method: http.MethodPost, path: V1 + "/review-requests", body: map[string]any{"document_id": "{b_doc}", "region_start": 0, "region_end": 1, "body": "x", "reviewer_ids": []string{"{alice}"}}},
		"column status":     {method: http.MethodPut, path: V1 + "/boards/{b_board}/columns/{b_column}/statuses", body: map[string]any{"status_ids": []string{"{status}"}}},
		"view project":      {method: http.MethodPost, path: V1 + "/saved-views", body: map[string]any{"team_id": "{b_team}", "project_id": "{project}", "name": "x", "layout": "list"}},
		"view board":        {method: http.MethodPost, path: V1 + "/saved-views", body: map[string]any{"team_id": "{b_team}", "board_id": "{board}", "name": "x", "layout": "board"}},
		"folder parent":     {method: http.MethodPost, path: V1 + "/document-folders", body: map[string]any{"project_id": "{b_project}", "parent_id": "{folder}", "name": "x"}},
		"comment on ws doc": {method: http.MethodPost, path: V1 + "/comments", body: map[string]any{"document_id": "{wsdoc}", "body": "x"}},
		"ws doc read":       {method: http.MethodGet, path: V1 + "/documents/{wsdoc}"},
		"team doc read":     {method: http.MethodGet, path: V1 + "/documents/{teamdoc}"},
		"doc comment edit":  {method: http.MethodPut, path: V1 + "/comments/{doccomment}", body: map[string]any{"body": "x"}},
		"ticket list labels": {method: http.MethodPost, path: V1 + "/tickets/list", body: map[string]any{"limit": 50, "filter": map[string]any{"op": "and",
			"conditions": []any{map[string]any{"field": "label", "op": "eq", "value": "{label}"}}}}},
		"docs of team":    {method: http.MethodPost, path: V1 + "/documents/list", body: map[string]any{"limit": 50, "team_id": "{team}"}},
		"docs of type":    {method: http.MethodPost, path: V1 + "/documents/list", body: map[string]any{"limit": 50, "aspect_type_id": "{aspect}"}},
		"attachments doc": {method: http.MethodPost, path: V1 + "/attachments/list", body: map[string]any{"limit": 50, "filter": map[string]any{"op": "and", "conditions": []any{map[string]any{"field": "document_id", "op": "eq", "value": "{doc}"}}}}},
		"upload to doc":   {method: http.MethodPost, path: V1 + "/attachments", multipart: true, owner: "{wsdoc}"},
		"comments of doc": {method: http.MethodPost, path: V1 + "/comments/list", body: map[string]any{"limit": 50, "filter": map[string]any{"op": "and", "conditions": []any{map[string]any{"field": "document_id", "op": "eq", "value": "{wsdoc}"}}}}},
		"activity of doc": {method: http.MethodPost, path: V1 + "/activity/list", body: map[string]any{"limit": 50, "filter": map[string]any{"op": "and", "conditions": []any{
			map[string]any{"field": "entity_type", "op": "eq", "value": "document"}, map[string]any{"field": "entity_id", "op": "eq", "value": "{wsdoc}"}}}}},
	}
}

// isoTools is every MCP tool, with arguments naming Alice's things.
func isoTools() map[string]struct {
	args map[string]any
	self bool
} {
	// self here also covers the dashboard tools that act on Bob's own dashboard.
	type row = struct {
		args map[string]any
		self bool
	}
	return map[string]row{
		"search":                    {args: map[string]any{"q": "content"}, self: true},
		"list_tickets":              {args: map[string]any{"project_id": "{project}"}},
		"get_ticket":                {args: map[string]any{"id": "{ticket}"}},
		"list_comments":             {args: map[string]any{"ticket_id": "{ticket}"}},
		"get_document":              {args: map[string]any{"id": "{wsdoc}"}},
		"list_teams":                {args: map[string]any{}, self: true},
		"list_statuses":             {args: map[string]any{"team_id": "{team}"}},
		"list_projects":             {args: map[string]any{}, self: true},
		"list_sprints":              {args: map[string]any{"project_id": "{project}"}},
		"list_labels":               {args: map[string]any{"team_id": "{team}"}},
		"list_members":              {args: map[string]any{}, self: true},
		"create_ticket":             {args: map[string]any{"project_id": "{project}", "title": "x"}},
		"update_ticket":             {args: map[string]any{"id": "{ticket}", "title": "x"}},
		"move_ticket":               {args: map[string]any{"id": "{ticket}", "status": "Done"}},
		"add_comment":               {args: map[string]any{"document_id": "{doc}", "body": "x"}},
		"save_document":             {args: map[string]any{"id": "{teamdoc}", "content": "x"}},
		"create_team":               {args: map[string]any{"name": "Bob's MCP team"}, self: true},
		"update_project":            {args: map[string]any{"id": "{project}", "name": "x"}},
		"create_project":            {args: map[string]any{"team_id": "{team}", "name": "x"}},
		"list_milestones":           {args: map[string]any{"project_id": "{project}"}},
		"list_epics":                {args: map[string]any{"project_id": "{project}"}},
		"list_document_folders":     {args: map[string]any{"project_id": "{project}"}},
		"create_document_folder":    {args: map[string]any{"project_id": "{project}", "name": "x"}},
		"prepare_attachment_upload": {args: map[string]any{"document_id": "{doc}", "filename": "x.png"}},
		"create_review_request":     {args: map[string]any{"document_id": "{doc}", "anchor_text": "content", "body": "x", "reviewer_ids": []string{"{alice}"}}},
		"list_views":                {args: map[string]any{"team_id": "{team}"}},
		"get_dashboard":             {args: map[string]any{}, self: true},
		"save_dashboard_project":    {args: map[string]any{"project_id": "{project}"}},
		"remove_dashboard_project":  {args: map[string]any{"project_id": "{project}"}, self: true},
		"save_dashboard_piece":      {args: map[string]any{"project_id": "{project}", "kind": "count", "status": "Done"}},
		"remove_dashboard_piece":    {args: map[string]any{"id": "{ticket}"}},
		"undo_dashboard":            {args: map[string]any{}, self: true},
	}
}

type isoWorld struct {
	f                    feed
	aliceC, bobC, daveC  string
	bob2C                string
	alice, bob           registered
	ids, own             map[string]string // Alice's, Bob's
	fake                 map[string]string // Alice's placeholder -> an id that exists nowhere
	aliceToken, bobToken string
}

func randomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// isoID reads "id" from a 2xx JSON response.
func isoID(t *testing.T, rec *httptest.ResponseRecorder, what string) string {
	t.Helper()

	if rec.Code/100 != 2 {
		t.Fatalf("setup %s: %d %.400s", what, rec.Code, rec.Body)
	}
	var v struct {
		ID string `json:"id"`
	}
	decode(t, rec, &v)
	if v.ID == "" {
		t.Fatalf("setup %s: no id in %.300s", what, rec.Body)
	}

	return v.ID
}

// fill makes one of everything in a team, as cookie, named with mark, into ids.
func (w *isoWorld) fill(t *testing.T, cookie, mark, account string, ids map[string]string) {
	t.Helper()
	mux := w.f.mux
	do := func(method, path string, body any, header ...string) *httptest.ResponseRecorder {
		return call(t, mux, method, path, body, cookie, header...)
	}

	tm := createTeam(t, mux, cookie, w.f.will.WorkspaceID, mark+" Team")
	ids["team"] = tm.ID
	ids["b_status_seed"] = tm.Statuses[0].ID

	var pr struct {
		ID      string  `json:"id"`
		BoardID *string `json:"board_id"`
		Columns []struct {
			ID string `json:"id"`
		} `json:"columns"`
	}
	decode(t, do(http.MethodPost, V1+"/projects", map[string]any{"team_id": tm.ID, "name": mark + " Project"}), &pr)
	ids["project"], ids["board"], ids["column"] = pr.ID, *pr.BoardID, pr.Columns[0].ID
	ids["status"] = isoID(t, do(http.MethodPost, V1+"/teams/"+tm.ID+"/statuses", map[string]any{"name": mark + " Status", "color": "blue", "category": "in_progress"}), "status")
	ids["label"] = isoID(t, do(http.MethodPost, V1+"/labels", map[string]any{"team_id": tm.ID, "name": mark + " Label", "color": "blue"}), "label")
	ids["epic"] = isoID(t, do(http.MethodPost, V1+"/epics", map[string]any{"project_id": pr.ID, "name": mark + " Epic"}), "epic")
	ids["sprint"] = isoID(t, do(http.MethodPost, V1+"/sprints", map[string]any{"project_id": pr.ID, "name": mark + " Sprint"}), "sprint")
	ids["milestone"] = isoID(t, do(http.MethodPost, V1+"/milestones", map[string]any{"project_id": pr.ID, "name": mark + " Milestone"}), "milestone")
	ids["ticket"] = isoID(t, do(http.MethodPost, V1+"/tickets", map[string]any{"project_id": pr.ID, "title": mark + " Ticket",
		"description": mark + " description", "label_ids": []string{ids["label"]}, "epic_id": ids["epic"], "milestone_id": ids["milestone"],
		"assignee_id": account}, "Idempotency-Key", mark+"-key"), "ticket")
	if rec := do(http.MethodPost, V1+"/sprints/"+ids["sprint"]+"/tickets", map[string]any{"ticket_id": ids["ticket"]}); rec.Code/100 != 2 {
		t.Fatalf("setup sprint ticket: %d %s", rec.Code, rec.Body)
	}
	ids["doc"] = isoID(t, do(http.MethodPost, V1+"/documents", map[string]any{"title": mark + " Doc", "project_id": pr.ID, "body": map[string]string{"content": mark + " content"}}), "doc")
	ids["teamdoc"] = isoID(t, do(http.MethodPost, V1+"/documents", map[string]any{"title": mark + " Team Doc", "team_id": tm.ID, "body": map[string]string{"content": mark + " team content"}}), "team doc")
	ids["wsdoc"] = isoID(t, do(http.MethodPost, V1+"/documents", map[string]any{"title": mark + " Workspace Doc", "body": map[string]string{"content": mark + " workspace content"}}), "workspace doc")
	ids["folder"] = isoID(t, do(http.MethodPost, V1+"/document-folders", map[string]any{"project_id": pr.ID, "name": mark + " Folder"}), "folder")
	ids["comment"] = isoID(t, do(http.MethodPost, V1+"/comments", map[string]any{"ticket_id": ids["ticket"], "body": mark + " comment"}), "comment")
	ids["doccomment"] = isoID(t, do(http.MethodPost, V1+"/comments", map[string]any{"document_id": ids["wsdoc"], "body": mark + " doc comment"}), "doc comment")
	ids["review"] = isoID(t, do(http.MethodPost, V1+"/review-requests", map[string]any{"document_id": ids["doc"], "region_start": 0, "region_end": 4,
		"body": mark + " review", "reviewer_ids": []string{account}}), "review")
	ids["view"] = isoID(t, do(http.MethodPost, V1+"/saved-views", map[string]any{"team_id": tm.ID, "name": mark + " View", "layout": "list"}), "view")
	ids["aspect"] = isoID(t, do(http.MethodPost, V1+"/aspect-types", map[string]any{"team_id": tm.ID, "name": mark + " Type"}), "aspect type")
	ids["field"] = isoID(t, do(http.MethodPost, V1+"/aspect-types/"+ids["aspect"]+"/fields", map[string]any{"label": mark + " Field"}), "field")
	if rec := do(http.MethodPut, V1+"/settings/sprint.length_days?scope=team&target_id="+tm.ID, map[string]any{"value": 9}); rec.Code/100 != 2 {
		t.Fatalf("setup setting: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, V1+"/tickets/"+ids["ticket"]+"/documents", map[string]any{"document_id": ids["doc"]}); rec.Code/100 != 2 {
		t.Fatalf("setup link: %d %s", rec.Code, rec.Body)
	}

	up := httptest.NewRecorder()
	mux.ServeHTTP(up, upload{fields: ownedBy(ids["ticket"]), filename: mark + ".png", data: tinyPNG}.request(t, cookie))
	ids["attachment"] = isoID(t, up, "attachment")

	inviteCode(t, mux, cookie, tm.ID)
}

func newIsoWorld(t *testing.T) *isoWorld {
	t.Helper()

	f := newFeed(t)
	w := &isoWorld{f: f, ids: map[string]string{}, own: map[string]string{}, fake: map[string]string{}}

	// Alice is Will; Bob is a new account in the same workspace, in a team of his own.
	w.alice, w.aliceC = f.will, f.willC
	w.bob, w.bobC = registerNamed(t, f.mux, "bob@example.com", "Bob Stone")
	_, w.daveC = registerNamed(t, f.mux, "dave@example.com", "Dave Nobody")
	rec := call(t, f.mux, http.MethodPost, V1+"/auth/login", map[string]any{"email": "bob@example.com", "password": "correct horse battery"}, "")
	w.bob2C = sessionCookieOf(t, rec)

	w.fill(t, w.aliceC, isoMark, w.alice.AccountID, w.ids)
	w.fill(t, w.bobC, "Bob", w.bob.AccountID, w.own)
	w.own["account"] = w.bob.AccountID
	w.ids["alice"] = w.alice.AccountID
	w.ids["workspace"] = w.alice.WorkspaceID

	tok, err := auth.NewService(f.pool).Issue(context.Background(), w.alice.AccountID, "alice", []auth.Scope{"ticket:read"}, nil)
	if err != nil {
		t.Fatalf("alice's token: %v", err)
	}
	w.aliceToken = tok
	var toks struct {
		Tokens []struct {
			ID string `json:"id"`
		} `json:"tokens"`
	}
	decode(t, call(t, f.mux, http.MethodPost, V1+"/auth/tokens/list", nil, w.aliceC), &toks)
	if len(toks.Tokens) != 1 {
		t.Fatalf("alice's tokens: %+v", toks)
	}
	w.ids["token"] = toks.Tokens[0].ID

	all := []auth.Scope{}
	for _, p := range auth.Permissions(auth.Identity{}) {
		all = append(all, auth.Scope(p))
	}
	if w.bobToken, err = auth.NewService(f.pool).Issue(context.Background(), w.bob.AccountID, "bob", all, nil); err != nil {
		t.Fatalf("bob's token: %v", err)
	}

	for k := range w.ids {
		if k != "workspace" && k != "b_status_seed" {
			w.fake[k] = randomUUID()
		}
	}
	w.fake["workspace"] = w.ids["workspace"]

	return w
}

// fillIn replaces {x} with Alice's x (or the fake for it) and {b_x} with Bob's x.
func (w *isoWorld) fillIn(s string, fake bool) string {
	for k, v := range w.own {
		s = strings.ReplaceAll(s, "{b_"+k+"}", v)
	}
	ids := w.ids
	if fake {
		ids = w.fake
	}
	for k, v := range ids {
		s = strings.ReplaceAll(s, "{"+k+"}", v)
	}

	return s
}

// secrets are what Bob must never be shown: the marker, and Alice's ids.
func (w *isoWorld) secrets() []string {
	out := []string{isoMark}
	for k, v := range w.ids {
		if k != "workspace" && k != "b_status_seed" {
			out = append(out, v)
		}
	}

	return out
}

// leak is the first secret in got that the request itself did not carry.
func (w *isoWorld) leak(got, sent string) string {
	for _, s := range w.secrets() {
		if strings.Contains(got, s) && !strings.Contains(sent, s) {
			return s
		}
	}

	return ""
}

type isoResult struct {
	status    int
	code      string
	locations []string
	body      string
	sent      string
}

func (w *isoWorld) run(t *testing.T, p isoProbe, fake bool) isoResult {
	t.Helper()

	path := w.fillIn(p.path, fake)
	var rec *httptest.ResponseRecorder
	sent := path

	cookie := w.bobC
	switch p.as {
	case "dave":
		cookie = w.daveC
	case "bob2":
		cookie = w.bob2C
	case "anon":
		cookie = ""
	}

	switch {
	case p.multipart:
		owner := w.fillIn(p.owner, fake)
		field := "ticket_id"
		if p.owner == "{wsdoc}" {
			field = "document_id"
		}
		sent += owner
		rec = httptest.NewRecorder()
		w.f.mux.ServeHTTP(rec, upload{fields: [][2]string{{field, owner}}, filename: "x.png", data: tinyPNG}.request(t, cookie))
	default:
		var body any
		if p.body != nil {
			raw, err := json.Marshal(p.body)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			filled := w.fillIn(string(raw), fake)
			sent += filled
			body = json.RawMessage(filled)
		}
		var header []string
		if p.header[0] != "" {
			header = []string{p.header[0], p.header[1]}
		}
		rec = call(t, w.f.mux, p.method, path, body, cookie, header...)
	}

	res := isoResult{status: rec.Code, body: rec.Body.String(), sent: sent}
	var e struct {
		Code   string `json:"code"`
		Errors []struct {
			Location string `json:"location"`
		} `json:"errors"`
	}
	if rec.Code >= 400 {
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		res.code = e.Code
		for _, l := range e.Errors {
			res.locations = append(res.locations, l.Location)
		}
	}

	return res
}

// check is the probe's verdict: no trace of Alice, and - unless self - the same answer as
// for ids that exist nowhere, and a refusal that is about the id, not about a malformed
// request (which would pass vacuously).
func (w *isoWorld) check(t *testing.T, name string, p isoProbe) {
	t.Helper()

	real := w.run(t, p, false)
	if real.status >= 500 {
		t.Errorf("%s: %d %.300s", name, real.status, real.body)
	}
	if s := w.leak(real.body, real.sent); s != "" {
		t.Errorf("%s: the response carries %q: %.400s", name, s, real.body)
	}
	t.Logf("%-70s %d %s %v", name, real.status, real.code, real.locations)
	if p.self {
		return
	}

	missing := w.run(t, p, true)
	if real.status != missing.status || real.code != missing.code || strings.Join(real.locations, ",") != strings.Join(missing.locations, ",") {
		t.Errorf("%s: Alice's ids answer %d %s %v, missing ids %d %s %v - the difference says the row exists",
			name, real.status, real.code, real.locations, missing.status, missing.code, missing.locations)
	}
	if real.status/100 == 2 {
		// The same body, once the ids Bob sent are put back the same way.
		norm := missing.body
		for k, v := range w.fake {
			norm = strings.ReplaceAll(norm, v, w.ids[k])
		}
		if norm != real.body {
			t.Errorf("%s: a success whose body differs from the missing-id one:\n%.300s\n%.300s", name, real.body, norm)
		}
		return
	}
	if real.code == defaultCode(http.StatusUnprocessableEntity) && len(real.locations) == 0 {
		t.Errorf("%s: refused as malformed, which proves nothing about isolation: %.300s", name, real.body)
	}
	if real.status != http.StatusNotFound && real.status != http.StatusUnprocessableEntity {
		t.Errorf("%s: %d %s, want the not-found answer a missing id gets", name, real.status, real.code)
	}
}

// exportFiles is the caller's export, file by file, without what changes on its own.
func (w *isoWorld) exportFiles(t *testing.T, cookie string) map[string]string {
	t.Helper()

	rec := call(t, w.f.mux, http.MethodPost, V1+"/export", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %.300s", rec.Code, rec.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("export zip: %v", err)
	}

	out := map[string]string{}
	for _, f := range zr.File {
		// manifest: exported_at. settings: a workspace setting is the workspace's to change.
		// dashboards and sessions: Alice's own, untouched by Bob but rewritten by nobody.
		if f.Name == "manifest.json" || f.Name == "settings.json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(b)
	}

	return out
}

func TestAnOutsiderGetsNothing(t *testing.T) {
	w := newIsoWorld(t)

	// Sockets first, so every event below has somewhere to go.
	bobSocket := w.f.open(t, w.f.cookie(w.bobC))
	bobTokenSocket := w.f.open(t, http.Header{"Authorization": {"Bearer " + w.bobToken}})

	before := w.exportFiles(t, w.aliceC)

	t.Run("every REST operation", func(t *testing.T) {
		probes := isoProbes()
		listed := map[string]bool{}
		for key := range probes {
			method, path, _ := strings.Cut(key, " ")
			path, _, _ = strings.Cut(path, "?")
			listed[method+" "+placeholdersToParams(path)] = true
		}
		for key := range operations(t) {
			if !listed[key] {
				t.Errorf("%s has no row in isoProbes: say how an outsider calls it, and what it must not show", key)
			}
		}
		for key := range listed {
			if _, ok := operations(t)[key]; !ok {
				t.Errorf("isoProbes has %s, which is not an operation", key)
			}
		}

		names := make([]string, 0, len(probes))
		for k := range probes {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, key := range names {
			p := probes[key]
			p.method, p.path, _ = strings.Cut(key, " ")
			w.check(t, key, p)
		}
	})

	t.Run("writes naming another team's things", func(t *testing.T) {
		rows := isoSecondObjects()
		names := make([]string, 0, len(rows))
		for k := range rows {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			w.check(t, name, rows[name])
		}
	})

	t.Run("every MCP tool", func(t *testing.T) {
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "iso", Version: "1"}, nil).Connect(testCtx(t),
			&mcp.StreamableClientTransport{
				Endpoint:   w.f.srv.URL + MCPPath,
				HTTPClient: &http.Client{Transport: mcpBearer{http.Header{"Authorization": {"Bearer " + w.bobToken}}}},
			}, nil)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer cs.Close()

		tools := isoTools()
		for _, name := range toolNames(t, cs) {
			if _, ok := tools[name]; !ok {
				t.Errorf("MCP tool %s has no row in isoTools", name)
			}
		}
		for name := range tools {
			found := false
			for _, n := range toolNames(t, cs) {
				found = found || n == name
			}
			if !found {
				t.Errorf("isoTools has %s, which is not a tool", name)
			}
		}

		names := make([]string, 0, len(tools))
		for k := range tools {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			row := tools[name]
			args := func(fake bool) (map[string]any, string) {
				raw, _ := json.Marshal(row.args)
				filled := w.fillIn(string(raw), fake)
				var m map[string]any
				_ = json.Unmarshal([]byte(filled), &m)
				return m, filled
			}
			realArgs, sent := args(false)
			text, isErr := mcpCall(t, cs, name, realArgs)
			if s := w.leak(text, sent); s != "" {
				t.Errorf("tool %s carries %q: %.400s", name, s, text)
			}
			t.Logf("tool %-26s error=%v %.120s", name, isErr, text)
			if row.self {
				continue
			}
			fakeArgs, _ := args(true)
			missText, missErr := mcpCall(t, cs, name, fakeArgs)
			switch {
			case isErr != missErr:
				t.Errorf("tool %s: Alice's ids error=%v, missing ids error=%v", name, isErr, missErr)
			case isErr && errorCode(t, text) != errorCode(t, missText):
				t.Errorf("tool %s: Alice's ids %s, missing ids %s", name, errorCode(t, text), errorCode(t, missText))
			case !isErr:
				norm := missText
				for k, v := range w.fake {
					norm = strings.ReplaceAll(norm, v, w.ids[k])
				}
				if norm != text {
					t.Errorf("tool %s: a success that differs from the missing-id one:\n%.300s\n%.300s", name, text, norm)
				}
			}
		}
	})

	for name, content := range w.exportFiles(t, w.bobC) {
		if s := w.leak(content, ""); s != "" {
			t.Errorf("Bob's export %s carries %q", name, s)
		}
	}

	if after := w.exportFiles(t, w.aliceC); !equalFiles(before, after) {
		for name := range before {
			if before[name] != after[name] {
				t.Errorf("Bob's probes changed Alice's %s", name)
			}
		}
	}

	// Bob made only his own changes above, and his sockets heard only those. Drain them, then
	// keep listening while Alice writes every kind of event.
	drain := func(c *websocket.Conn) []string {
		var got []string
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			_, data, err := c.Read(ctx)
			cancel()
			if err != nil {
				return got
			}
			got = append(got, string(data))
		}
	}
	// Reading past a deadline closes a coder/websocket connection, so Bob's first sockets are
	// checked here and fresh ones listen to Alice's writes.
	for _, frame := range append(drain(bobSocket), drain(bobTokenSocket)...) {
		if s := w.leak(frame, ""); s != "" {
			t.Errorf("Bob's socket got a frame carrying %q during the probes: %.300s", s, frame)
		}
	}

	t.Run("every event type", func(t *testing.T) {
		aliceSocket := w.f.open(t, w.f.cookie(w.aliceC))
		bobSocket := w.f.open(t, w.f.cookie(w.bobC))
		bobTokenSocket := w.f.open(t, http.Header{"Authorization": {"Bearer " + w.bobToken}})
		_, carolC := registerNamed(t, w.f.mux, "carol2@example.com", "Carol Two")
		carolSocket := w.f.open(t, w.f.cookie(carolC))

		w.everyEvent(t)
		joinTeam(t, w.f.mux, w.aliceC, w.ids["team"], carolC)

		seen := map[string]bool{}
		for _, frame := range drain(aliceSocket) {
			var ev struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal([]byte(frame), &ev)
			seen[ev.Type] = true
		}
		carolFrames := drain(carolSocket)
		if len(carolFrames) == 0 || !strings.Contains(carolFrames[0], `"type":"team.joined"`) {
			t.Errorf("carol's frames after joining: %v, want team.joined first", carolFrames)
		} else {
			seen["team.joined"] = true
		}

		for _, typ := range realtimeEventTypes(t) {
			if !seen[typ] {
				t.Errorf("event type %s was not produced by everyEvent: add the write that publishes it, so the outsider's silence covers it", typ)
			}
		}
		for _, c := range []*websocket.Conn{bobSocket, bobTokenSocket} {
			if frames := drain(c); len(frames) != 0 {
				t.Errorf("Bob heard %d frames of Alice's team, first %.300s", len(frames), frames[0])
			}
		}
	})
}

func equalFiles(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}

	return true
}

// placeholdersToParams turns /tickets/{ticket}/documents/{doc} into the OpenAPI path,
// /tickets/{id}/documents/{document_id}: the first placeholder is {id}, a later one is
// named by the operation. Only the shapes this file uses.
func placeholdersToParams(path string) string {
	segs := strings.Split(path, "/")
	n := 0
	for i, s := range segs {
		if !strings.HasPrefix(s, "{") {
			continue
		}
		n++
		if n == 1 {
			segs[i] = "{id}"
			continue
		}
		switch segs[i-1] {
		case "fields":
			segs[i] = "{field_id}"
		case "columns":
			segs[i] = "{column_id}"
		case "documents":
			segs[i] = "{document_id}"
		case "tickets":
			segs[i] = "{ticket_id}"
		case "statuses":
			segs[i] = "{status_id}"
		}
	}
	out := strings.Join(segs, "/")
	// The settings routes take a key, not an id.
	out = strings.Replace(out, "/settings/sprint.length_days", "/settings/{key}", 1)

	return out
}

// everyEvent makes Alice publish at least one event of every type, in her own team.
func (w *isoWorld) everyEvent(t *testing.T) {
	t.Helper()
	mux, c, ids := w.f.mux, w.aliceC, w.ids
	ok := func(rec *httptest.ResponseRecorder, what string) *httptest.ResponseRecorder {
		t.Helper()
		if rec.Code/100 != 2 {
			t.Fatalf("event script %s: %d %.300s", what, rec.Code, rec.Body)
		}
		return rec
	}
	do := func(method, path string, body any, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		return ok(call(t, mux, method, path, body, c, header...), method+" "+path)
	}

	// ticket.*, activity.created
	tk := isoID(t, do(http.MethodPost, V1+"/tickets", map[string]any{"project_id": ids["project"], "title": isoMark + " events"}), "ticket")
	do(http.MethodPut, V1+"/tickets/"+tk, map[string]any{"title": isoMark + " e2", "description": "", "status_id": nil, "assignee_id": nil})
	do(http.MethodDelete, V1+"/tickets/"+tk, nil)
	do(http.MethodPost, V1+"/tickets/"+tk+"/unarchive", nil)
	// ticket.github_updated, which the poller publishes
	hub, _ := muxHubs.Load(mux)
	NewGitHubAnnouncer(w.f.pool, hub.(*realtime.Hub)).GitHubUpdated(context.Background(), w.alice.AccountID,
		ticket.Ticket{ID: tk, ProjectID: ids["project"]})
	// ticket.document_linked / _unlinked
	do(http.MethodPost, V1+"/tickets/"+tk+"/documents", map[string]any{"document_id": ids["teamdoc"]})
	do(http.MethodDelete, V1+"/tickets/"+tk+"/documents/"+ids["teamdoc"], nil)
	// status.*, board.column.updated
	st := isoID(t, do(http.MethodPost, V1+"/teams/"+ids["team"]+"/statuses", map[string]any{"name": isoMark + " S2", "color": "blue", "category": "done"}), "status")
	do(http.MethodPut, V1+"/teams/"+ids["team"]+"/statuses/"+st, map[string]any{"name": isoMark + " S3"})
	do(http.MethodDelete, V1+"/teams/"+ids["team"]+"/statuses/"+st, nil)
	// team.updated, project.updated, project.deleted
	do(http.MethodPut, V1+"/teams/"+ids["team"], map[string]any{"name": isoMark + " Team"})
	do(http.MethodPut, V1+"/projects/"+ids["project"], map[string]any{"name": isoMark + " Project"})
	spare := isoID(t, do(http.MethodPost, V1+"/projects", map[string]any{"team_id": ids["team"], "name": isoMark + " Spare"}), "project")
	do(http.MethodDelete, V1+"/projects/"+spare, nil)
	// board.*
	b := isoID(t, do(http.MethodPost, V1+"/projects/"+ids["project"]+"/boards", map[string]any{"name": isoMark + " B"}), "board")
	do(http.MethodPut, V1+"/boards/"+b, map[string]any{"name": isoMark + " B2"})
	do(http.MethodPost, V1+"/boards/"+b+"/columns", map[string]any{"name": isoMark + " C"})
	do(http.MethodDelete, V1+"/boards/"+b, nil)
	// epic, sprint, milestone, label
	for _, r := range []struct{ path, parent, parentID string }{
		{"epics", "project_id", ids["project"]}, {"sprints", "project_id", ids["project"]},
		{"milestones", "project_id", ids["project"]}, {"labels", "team_id", ids["team"]},
	} {
		body := map[string]any{r.parent: r.parentID, "name": isoMark + " " + r.path}
		if r.path == "labels" {
			body["color"] = "blue"
		}
		id := isoID(t, do(http.MethodPost, V1+"/"+r.path, body), r.path)
		do(http.MethodPut, V1+"/"+r.path+"/"+id, map[string]any{"name": isoMark + " renamed " + r.path})
		do(http.MethodDelete, V1+"/"+r.path+"/"+id, nil)
	}
	// document.*, document_folder.*
	d := isoID(t, do(http.MethodPost, V1+"/documents", map[string]any{"title": isoMark + " D", "project_id": ids["project"]}), "document")
	do(http.MethodPut, V1+"/documents/"+d, map[string]any{"title": isoMark + " D2", "body": map[string]string{"content": isoMark + " text"}})
	do(http.MethodDelete, V1+"/documents/"+d, nil)
	do(http.MethodPost, V1+"/documents/"+d+"/unarchive", nil)
	fo := isoID(t, do(http.MethodPost, V1+"/document-folders", map[string]any{"project_id": ids["project"], "name": isoMark + " F"}), "folder")
	do(http.MethodPut, V1+"/document-folders/"+fo, map[string]any{"name": isoMark + " F2"})
	do(http.MethodDelete, V1+"/document-folders/"+fo, nil)
	// comment.*
	cm := isoID(t, do(http.MethodPost, V1+"/comments", map[string]any{"ticket_id": tk, "body": isoMark + " c"}), "comment")
	do(http.MethodPut, V1+"/comments/"+cm, map[string]any{"body": isoMark + " c2"})
	do(http.MethodDelete, V1+"/comments/"+cm, nil)
	// saved_view.* (LFS-77), shared so the team is its audience
	sv := isoID(t, do(http.MethodPost, V1+"/saved-views", map[string]any{"team_id": ids["team"], "name": isoMark + " V", "layout": "list", "is_shared": true}), "saved view")
	do(http.MethodPut, V1+"/saved-views/"+sv, map[string]any{"name": isoMark + " V2"})
	do(http.MethodDelete, V1+"/saved-views/"+sv, nil)
	// attachment.* (LFW-102)
	up := httptest.NewRecorder()
	mux.ServeHTTP(up, upload{fields: ownedBy(tk), filename: "iso.png", contentType: "image/png", data: tinyPNG}.request(t, c))
	at := isoID(t, ok(up, "POST /attachments"), "attachment")
	do(http.MethodDelete, V1+"/attachments/"+at, nil)
	// review_request.*
	rr := isoID(t, do(http.MethodPost, V1+"/review-requests", map[string]any{"document_id": d, "region_start": 0, "region_end": 2,
		"body": isoMark + " r", "reviewer_ids": []string{w.alice.AccountID}}), "review request")
	do(http.MethodPut, V1+"/review-requests/"+rr, map[string]any{"review_status": "approved"})
	// dashboard.updated (Alice's own)
	do(http.MethodPost, V1+"/dashboard/changes", map[string]any{"changes": []any{map[string]any{"do": "add_project", "project_id": ids["project"]}}})
}
