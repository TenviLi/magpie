package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// A 2026-07-28 request says which revision it speaks twice: in its
// MCP-Protocol-Version header and in its body's _meta, and the two MUST agree
// (2026-07-28 basic/transports/streamable-http, Protocol Version Header). The
// header is where this file reads the era from, not the body: a modern request
// that forgot its _meta is still a modern request and is turned away as one,
// where reading the body alone would have taken it for a 2025-03-26 client's
// and served it. A request with no header is one of those legacy clients' and
// is served exactly as it was, which http.md allows ("a server that supports
// clients implementing protocol versions earlier than 2025-06-18 ... MAY treat
// a request that omits the header as protocol version 2025-03-26").
const (
	// hubProtocolVersionHeader is the header a 2026-07-28 client puts this
	// request's protocol version in.
	hubProtocolVersionHeader = "MCP-Protocol-Version"

	// mcpProtocolVersionMeta is the same version in the body's _meta
	// (io.modelcontextprotocol/protocolVersion, basic/index#_meta).
	mcpProtocolVersionMeta = "io.modelcontextprotocol/protocolVersion"

	// mcpClientCapabilitiesMeta is the other _meta field a modern request
	// must carry (io.modelcontextprotocol/clientCapabilities): a server MUST
	// NOT rely on a capability the client hasn't declared (basic/index#_meta).
	mcpClientCapabilitiesMeta = "io.modelcontextprotocol/clientCapabilities"
)

// modernOf is whether r comes from a 2026-07-28 or later client: it carries
// the revision in MCP-Protocol-Version, which no legacy revision sends (the
// header was defined in 2025-06-18, streamable-http's Protocol Version
// Header).
func modernOf(r *http.Request) bool {
	return r.Header.Get(hubProtocolVersionHeader) != ""
}

// mcpRequestMeta is the _meta of a request's params, nil when it has none:
// every field a modern request must carry is in there (basic/index#_meta).
func mcpRequestMeta(m mcpMessage) map[string]json.RawMessage {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return nil
	}
	return p.Meta
}

// hubModernAnswer is why a modern request isn't served, nil when it is: the
// JSON-RPC error it is turned away with, and the 400 its answer is written
// with (streamable-http, Server validation: every one of these failures MUST
// be `400 Bad Request`). The checks run in the order the revision can answer
// them in — the required fields first, since a request missing one is
// malformed before any version can be weighed (basic/index#_meta: "a request
// missing any required field is malformed; the server MUST reject it with
// JSON-RPC error code -32602"), then whether the header and the body say the
// same version, and only then whether that version is one the hub speaks: two
// values that disagree make the request self-contradicting, which is a
// different fault from one both halves agree on but this server does not
// serve, and the spec gives each its own error (header mismatch, -32020;
// unsupported version, -32022).
func hubModernAnswer(r *http.Request, m mcpMessage) map[string]any {
	if !modernOf(r) {
		// a legacy request carries no version header, and the revision's
		// rules are not its own: it is served exactly as it always was
		return nil
	}
	header := strings.TrimSpace(r.Header.Get(hubProtocolVersionHeader))
	meta := mcpRequestMeta(m)
	var version string
	if meta == nil || json.Unmarshal(meta[mcpProtocolVersionMeta], &version) != nil || version == "" {
		return hubRefuse(r, http.StatusBadRequest, -32602, "Invalid params: the request's params._meta has no "+mcpProtocolVersionMeta, nil)
	}
	if _, ok := meta[mcpClientCapabilitiesMeta]; !ok {
		return hubRefuse(r, http.StatusBadRequest, -32602, "Invalid params: the request's params._meta has no "+mcpClientCapabilitiesMeta, nil)
	}
	if header != version {
		return hubRefuse(r, http.StatusBadRequest, -32020, "Header mismatch: "+hubProtocolVersionHeader+" header value '"+header+"' does not match body value '"+version+"'", nil)
	}
	if !slices.Contains(hubMCPVersions, version) {
		return hubRefuse(r, http.StatusBadRequest, -32022, "Unsupported protocol version", map[string]any{
			"supported": hubMCPVersions,
			"requested": version,
		})
	}
	return nil
}

// hubUnknownMethod is why a method isn't served here: -32601, and the status
// the revision answers one with. A 2026-07-28 request gets the 404 the
// transport asks for — "if the server does not implement the requested RPC
// method, it MUST respond with 404 Not Found and a JSON-RPC error with code
// -32601" (streamable-http, Protocol Version Header) — which is what a method
// this hub has no case for is: resources/subscribe, prompts/list and the rest
// magpie never advertised. A legacy request keeps the 200 it always had.
func hubUnknownMethod(r *http.Request, m mcpMessage) map[string]any {
	if modernOf(r) {
		hubStatus(r, http.StatusNotFound)
	}
	return map[string]any{"code": -32601, "message": "method not found: " + m.Method}
}

// hubRefuse is the JSON-RPC error a request the revision turns away is answered
// with, and the status its answer is written with (hubStatus).
func hubRefuse(r *http.Request, status, code int, message string, data any) map[string]any {
	hubStatus(r, status)
	e := map[string]any{"code": code, "message": message}
	if data != nil {
		e["data"] = data
	}
	return e
}

// hubStatus is the HTTP status the answer to r is written with. serveMCP takes
// one from the call's POST (mcpExchange.status) where it used to write the 200
// a result is written with, so a request the revision turns away is a 400 and
// one whose method isn't here a 404 — written by serveMCP like any other
// answer, with the id the request had and no wrapper around the writer.
func hubStatus(r *http.Request, status int) {
	if x, _ := r.Context().Value(mcpExchangeKey{}).(*mcpExchange); x != nil {
		x.status = status
	}
}

// withResultType is result as a 2026-07-28 client reads it: the revision
// requires resultType on every result, and a client of an earlier one reads a
// result without it as "complete" (2026-07-28 Key Changes 8). A result that
// isn't a JSON object is left as it is: no method of the hub's returns one.
func withResultType(result any) any {
	switch v := result.(type) {
	case map[string]any:
		v["resultType"] = mcpResultType
		return v
	case json.RawMessage:
		// a Library server's own result, which the hub passes on as it was
		// given: each value is kept as the bytes it came in, and only the
		// object's keys are written again, so nothing but the field changes
		var fields map[string]json.RawMessage
		if json.Unmarshal(v, &fields) != nil || fields == nil {
			return result
		}
		fields["resultType"] = json.RawMessage(`"` + mcpResultType + `"`)
		return fields
	}
	return result
}

// withCachingAttributes is result as a 2026-07-28 client may cache it: the
// ttlMs and cacheScope every list result carries (SEP-2549). "private", not
// "public": the hub's tools/list is this caller's — the servers behind it are
// the ones the caller's gateway key may use (hubServersOf), not every server
// in the Library (hubSkillsExtCacheScope is "private" for the same reason).
// The ttl is the extension's 30s: a server ticked, switched off or edited in
// the Library is what the list follows, and an agent that holds it longer
// lists the tools it had a minute ago.
func withCachingAttributes(result any) any {
	if m, ok := result.(map[string]any); ok {
		m["ttlMs"] = hubSkillsExtTTLMs
		m["cacheScope"] = hubSkillsExtCacheScope
	}
	return result
}
