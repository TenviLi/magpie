package gateway

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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
	// mcpSubscriptionIdMeta is the _meta key a subscriptions/listen stream
	// tags every message of it with (io.modelcontextprotocol/subscriptionId,
	// basic/index#_meta): the acknowledgment that opens the stream and the
	// result that closes it both carry it, so a client can tell two
	// subscriptions apart.
	mcpSubscriptionIdMeta = "io.modelcontextprotocol/subscriptionId"
	// hubMethodHeader and hubNameHeader are the standard request headers of
	// 2026-07-28: the method, and the name or URI the request acts on
	// (streamable-http, Standard Request Headers). They are REQUIRED, and MUST
	// agree with the body, so an intermediary routing on one of them and a
	// server acting on the other can't disagree (Server Validation).
	hubMethodHeader = "Mcp-Method"
	hubNameHeader   = "Mcp-Name"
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
	// the standard request headers are REQUIRED of a modern request, and MUST
	// agree with the body: a missing or disagreeing one is -32020 and a 400
	// (streamable-http, Standard Request Headers and Server Validation)
	if got := hubHeaderValue(r.Header.Get(hubMethodHeader)); got != m.Method {
		return hubRefuse(r, http.StatusBadRequest, -32020, "Header mismatch: "+hubMethodHeader+" header value '"+got+"' does not match body value '"+m.Method+"'", nil)
	}
	if name, named := mcpHeaderName(m); named {
		if got := hubHeaderValue(r.Header.Get(hubNameHeader)); got != name {
			return hubRefuse(r, http.StatusBadRequest, -32020, "Header mismatch: "+hubNameHeader+" header value '"+got+"' does not match body value '"+name+"'", nil)
		}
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

// hubRemovedInModern is whether the 2026-07-28 revision removed method: the
// handshake it replaced with per-request _meta, and the two RPCs it replaced
// with _meta.logLevel (2026-07-28 Key Changes 2 and 5). They stay served to a
// legacy client, which is how a dual-era server keeps one era and serves the
// other at the same address.
func hubRemovedInModern(method string) bool {
	switch method {
	case "initialize", "ping", "logging/setLevel":
		return true
	}
	return false
}

// hubListen answers subscriptions/listen, which 2026-07-28 put in place of the
// HTTP GET stream and resources/subscribe (Key Changes 4). The hub's lists are
// the Library's and don't change while a stream is open, so it acknowledges the
// subscription with the empty set of notification types it will honor, then
// closes it with the result the revision defines for a subscription the server
// ends (SubscriptionsListenResult). A client that wants the next change
// subscribes again rather than holding a stream nothing will write to.
func hubListen(r *http.Request) (any, map[string]any) {
	x, _ := r.Context().Value(mcpExchangeKey{}).(*mcpExchange)
	if x == nil || !x.canStream {
		// this method's answer is an event stream, and the request takes none
		// back: there is nothing to write it as
		return nil, map[string]any{"code": -32601, "message": "subscriptions/listen is answered as an event stream: send Accept: text/event-stream"}
	}
	id := "magpie-" + rand.Text()
	// the acknowledgment is the first message on the stream, and carries the
	// id every message of this subscription is tagged with
	x.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/subscriptions/acknowledged",
		"params": map[string]any{
			"_meta": map[string]any{mcpSubscriptionIdMeta: id},
			// the empty subset: none of the types asked for is honored, since
			// nothing on the hub's lists changes while the stream is open
			"notifications": map[string]any{},
		},
	})
	// serveMCP sends this on the stream x.send began (x.streamed): the result
	// that closes a subscription the server ended, tagged with the same id
	return map[string]any{
		"resultType": mcpResultType,
		"_meta":      map[string]any{mcpSubscriptionIdMeta: id},
	}, nil
}

// hubHeaderValue is a standard header's value as the body value it must agree
// with: a client carries one outside the header-safe set as the Base64 sentinel
// =?base64?<value>?=, and a server MUST decode it before comparing it to the
// body (streamable-http, Value Encoding). A value without the sentinel, which
// is the common case, is compared as it came; one whose sentinel doesn't
// decode is left alone, and so doesn't match, which is -32020.
func hubHeaderValue(v string) string {
	rest, ok := strings.CutPrefix(v, "=?base64?")
	if !ok {
		return v
	}
	b64, ok := strings.CutSuffix(rest, "?=")
	if !ok {
		return v
	}
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return v
	}
	return string(b)
}

// mcpHeaderName is the value Mcp-Name must carry for m: params.name for
// tools/call and params.uri for resources/read, and none for a method that
// names no resource (streamable-http's table has those three, and the third of
// them, prompts/get, is a method this hub doesn't serve).
func mcpHeaderName(m mcpMessage) (string, bool) {
	switch m.Method {
	case "tools/call", "resources/read":
	default:
		return "", false
	}
	var p struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return "", true
	}
	if m.Method == "resources/read" {
		return p.URI, true
	}
	return p.Name, true
}

type hubClientCapsKey struct{}

// withHubClientCapabilities is ctx carrying what a 2026-07-28 request declared
// it answers: its own _meta, per request, where a legacy client declared once
// at initialize.
func withHubClientCapabilities(ctx context.Context, caps map[string]bool) context.Context {
	return context.WithValue(ctx, hubClientCapsKey{}, caps)
}

// hubClientCapabilitiesOf is what ctx's request declared, and whether it
// carried one at all: a modern request always does (its _meta), a legacy one
// never does, which is how the era reaches hub_ask.go without reading a header
// there.
func hubClientCapabilitiesOf(ctx context.Context) (map[string]bool, bool) {
	caps, ok := ctx.Value(hubClientCapsKey{}).(map[string]bool)
	return caps, ok
}

// mcpClientCapabilities is what a request declares it answers, from its _meta
// (io.modelcontextprotocol/clientCapabilities): the keys of that object. An
// empty object, which is a valid declaration of nothing, gives an empty set; a
// request with no such _meta gives nil.
func mcpClientCapabilities(m mcpMessage) map[string]bool {
	var caps map[string]json.RawMessage
	if json.Unmarshal(mcpRequestMeta(m)[mcpClientCapabilitiesMeta], &caps) != nil {
		return nil
	}
	declared := make(map[string]bool, len(caps))
	for k := range caps {
		declared[k] = true
	}
	return declared
}
