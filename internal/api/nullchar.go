/*
╔═ nullchar.go ═════════════════════════════════════════════════════════════════════════
║  input guard · no null character in any text
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      rejectNullCharacters    huma middleware, every REST operation
║      nullArgumentsError      the same check for an MCP tool's arguments
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      NewHumaAPI    →  api.UseMiddleware
║      addMCPTool    →  before a tool runs
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
)

// LMRBE-66. Postgres refuses U+0000 in a text column (SQLSTATE 22021), so a null character
// that reached a write was a 500. It is refused here instead, once for every input, as a 422
// `unprocessable_entity` at the location of the first string holding one: body.<field>
// (body.body.content for a nested value, body.items[2] in an array), query.<name>, or path.
// A check per field would miss the next field someone adds; this one cannot.

const nullMessage = "must not contain a null character"

// nullEscape is how a null character is written in JSON. A raw NUL byte is not valid JSON
// at all, so huma already refuses it as a body that does not parse; only the escape can
// reach a string. Seeing it is a cheap first test, not the answer: `\\u0000` is a
// backslash followed by text, so the decoded value decides.
var nullEscape = []byte(`\u0000`)

func nullFieldError(location string) *Error {
	return newFieldError(defaultCode(http.StatusUnprocessableEntity), "the text was not accepted", location, nullMessage)
}

// rejectNullCharacters checks the path, the query and a JSON body before huma reads them.
// The body is read up to the operation's own limit and put back for huma; a larger body is
// left for huma to refuse as too large, unchecked. A body that is not JSON (an upload) is
// not read here.
func rejectNullCharacters(api huma.API) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		r, _ := humago.Unwrap(ctx)

		if loc, ok := nullInRequestLine(r); ok {
			_ = huma.WriteErr(api, ctx, http.StatusUnprocessableEntity, "the text was not accepted",
				&huma.ErrorDetail{Location: loc, Message: nullMessage})
			return
		}

		if r.Body != nil && r.Body != http.NoBody && isJSON(r.Header.Get("Content-Type")) {
			limit := int64(-1)
			if op := ctx.Operation(); op != nil {
				limit = op.MaxBodyBytes
			}

			src := io.Reader(r.Body)
			if limit > 0 {
				src = io.LimitReader(r.Body, limit+1)
			}
			buf, err := io.ReadAll(src)
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(buf), r.Body), r.Body}

			if err == nil && (limit <= 0 || int64(len(buf)) <= limit) {
				if loc, ok := nullInJSON(buf, "body"); ok {
					_ = huma.WriteErr(api, ctx, http.StatusUnprocessableEntity, "the text was not accepted",
						&huma.ErrorDetail{Location: loc, Message: nullMessage})
					return
				}
			}
		}

		next(ctx)
	}
}

// nullArgumentsError is the MCP side: an error for toolFailure when a tool's arguments hold
// a null character anywhere, located as the REST field would be (body.<field>).
func nullArgumentsError(raw json.RawMessage) *Error {
	if loc, ok := nullInJSON(raw, "body"); ok {
		return nullFieldError(loc)
	}

	return nil
}

func isJSON(contentType string) bool {
	// huma falls back to JSON when there is no Content-Type.
	return contentType == "" || strings.Contains(strings.ToLower(contentType), "json")
}

func nullInRequestLine(r *http.Request) (string, bool) {
	if strings.ContainsRune(r.URL.Path, 0) {
		return "path", true
	}

	q := r.URL.Query()
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if strings.ContainsRune(k, 0) {
			return "query", true
		}
		for _, v := range q[k] {
			if strings.ContainsRune(v, 0) {
				return "query." + k, true
			}
		}
	}

	return "", false
}

// nullInJSON reports where the first string holding U+0000 is, keys visited in sorted
// order so the answer is the same every time. Text that does not parse is no answer: the
// caller's own parser reports that.
func nullInJSON(raw []byte, root string) (string, bool) {
	if !bytes.Contains(raw, nullEscape) {
		return "", false
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}

	return nullIn(v, root)
}

func nullIn(v any, at string) (string, bool) {
	switch x := v.(type) {
	case string:
		return at, strings.ContainsRune(x, 0)
	case []any:
		for i, e := range x {
			if loc, ok := nullIn(e, at+"["+strconv.Itoa(i)+"]"); ok {
				return loc, true
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.ContainsRune(k, 0) {
				// The key itself; its text cannot go in the location.
				return at, true
			}
			if loc, ok := nullIn(x[k], at+"."+k); ok {
				return loc, true
			}
		}
	}

	return "", false
}
