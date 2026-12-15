package jsfmt

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

// JSON returns JSON text byte-identical to JS JSON.stringify for the values the
// service hashes (strings, numbers, booleans, null and arrays of them).
// encoding/json escapes <, >, & and U+2028/U+2029; JSON.stringify does not,
// so a fingerprint computed with it would differ from the JavaScript one and an
// Idempotency-Key claimed by an earlier JavaScript deploy would answer 422 here (X17). Go 1.27's
// json/v2 with both escape options off writes them raw, with no textual
// post-processing (a string replace would corrupt the literal text " ").
// Numbers use the ES6 shortest form, like JS.
func JSON(v any) ([]byte, error) {
	return jsonv2.Marshal(v, jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false))
}
