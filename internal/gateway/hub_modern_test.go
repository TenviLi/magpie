package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// What the hub owes a 2026-07-28 client: the era is read from its
// MCP-Protocol-Version header (hub_modern.go), a request that doesn't carry
// the fields the revision requires is turned away with the revision's code and
// a 400, and the results it is given carry what the revision asks for — a
// resultType, and the cache fields on a list. A client of an earlier revision
// sends no header and is served exactly as it was.

// hubEraBody is a request of method, by id, whose params are p and whose _meta
// is meta: nil meta sends none at all, and nil p none.
func hubEraBody(id any, method string, p, meta map[string]any) string {
	params := map[string]any{}
	for k, v := range p {
		params[k] = v
	}
	if meta != nil {
		params["_meta"] = meta
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return string(b)
}

// hubEraMeta is the _meta a 2026-07-28 request carries: the version it
// speaks and the capabilities it declares (basic/index#_meta).
func hubEraMeta(version string) map[string]any {
	return map[string]any{
		mcpProtocolVersionMeta:    version,
		mcpClientCapabilitiesMeta: map[string]any{},
	}
}

// hubEraPost posts body to agent's hub with version in MCP-Protocol-Version;
// "" sends no header, which is a legacy client's request.
func hubEraPost(h http.Handler, agent, version, body string) *httptest.ResponseRecorder {
	if version == "" {
		return hubPost(h, agent, here, body)
	}
	return hubPost(h, agent, here, body, hubProtocolVersionHeader, version)
}

// hubErrReply is one of the revision's refusals: the JSON-RPC error a request
// is turned away with, and the status it came with (400 for every one of them,
// streamable-http's Server validation).
type hubErrReply struct {
	ID    json.RawMessage `json:"id"`
	Error *struct {
		Code    int                        `json:"code"`
		Message string                     `json:"message"`
		Data    map[string]json.RawMessage `json:"data"`
	} `json:"error"`
}

// hubRefused is the refusal of w, which must be one: its status and its error.
func hubRefused(t *testing.T, w *httptest.ResponseRecorder) (int, *hubErrReply) {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", w.Code, w.Body)
	}
	var reply hubErrReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if reply.Error == nil {
		t.Fatalf("no JSON-RPC error: %s", w.Body)
	}
	return w.Code, &reply
}

// A client of a revision before 2026-07-28 sends no MCP-Protocol-Version
// header, and is given the results it always was: no resultType, and no
// cache fields on a list's. That is what a request without the header is
// taken for (http.md: a server MAY treat one that omits it as 2025-03-26),
// even when its body carries a modern _meta.
func TestHubLegacyRequestsUnchanged(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())
	for _, c := range []struct{ method, params string }{
		{"initialize", `"protocolVersion":"2025-06-18"`},
		{"tools/list", ""},
		{"tools/call", `"name":"fs__read","arguments":{}`},
		// a modern body is one too while the header is missing
		{"tools/list", `_meta-placeholder`},
	} {
		body := hubRequestBody(3, c.method, c.params, "")
		if c.params == "_meta-placeholder" {
			body = hubEraBody(3, c.method, nil, hubEraMeta(mcpVersionModern))
		}
		fields := hubFieldsOf(t, hubPost(h, "claude", here, body))
		for _, f := range []string{"resultType", "ttlMs", "cacheScope"} {
			if v, ok := fields[f]; ok {
				t.Errorf("%s (legacy) carries %s: %s", c.method, f, v)
			}
		}
	}
}

// A modern request that doesn't carry what the revision requires is turned
// away before any method runs: -32602 for a required field that isn't there
// (basic/index#_meta), -32022 for a version the hub doesn't speak, -32020 for
// a header and a body that disagree — every one of them a 400, and in that
// order (nothing can be weighed for a version before both are known).
func TestHubModernRequestRefused(t *testing.T) {
	fresh(t)
	f := &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}}
	withHub(t, f)
	h := lanGuard(New().Handler())
	const v = mcpVersionModern

	for _, c := range []struct {
		why, method, header string
		meta                map[string]any
		code                int
	}{
		{why: "no _meta at all", method: "server/discover", header: v, code: -32602},
		{why: "no protocolVersion", method: "server/discover", header: v,
			meta: map[string]any{mcpClientCapabilitiesMeta: map[string]any{}}, code: -32602},
		{why: "no clientCapabilities", method: "server/discover", header: v,
			meta: map[string]any{mcpProtocolVersionMeta: v}, code: -32602},
		// the check is the request's, not server/discover's
		{why: "no _meta at all", method: "tools/list", header: v, code: -32602},
		{why: "a version the hub doesn't speak", method: "server/discover", header: "1900-01-01",
			meta: hubEraMeta("1900-01-01"), code: -32022},
		{why: "a header and a body that disagree", method: "server/discover", header: "2025-06-18",
			meta: hubEraMeta(v), code: -32020},
	} {
		w := hubEraPost(h, "claude", c.header, hubEraBody(1, c.method, nil, c.meta))
		_, reply := hubRefused(t, w)
		if reply.Error.Code != c.code {
			t.Errorf("%s (%s): code %d, want %d: %s", c.why, c.method, reply.Error.Code, c.code, w.Body)
		}
		if c.code == -32022 {
			var supported []string
			json.Unmarshal(reply.Error.Data["supported"], &supported)
			var requested string
			json.Unmarshal(reply.Error.Data["requested"], &requested)
			if !slices.Contains(supported, mcpVersionModern) || requested != "1900-01-01" {
				t.Errorf("unsupported version: supported %v, requested %q", supported, requested)
			}
		}
		if c.code == -32020 && !strings.Contains(reply.Error.Message, "MCP-Protocol-Version") {
			t.Errorf("header mismatch names no header: %s", reply.Error.Message)
		}
	}
	// a tools/call turned away runs no tool
	if len(f.ran()) != 0 {
		t.Errorf("a refused request ran %q", f.ran())
	}
}

// A modern request carrying what the revision requires is served, and its
// result is a 2026-07-28 one.
func TestHubModernRequestServed(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())
	w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(1, "tools/list", nil, hubEraMeta(mcpVersionModern)))
	result, fields := hubResultOf(t, w)
	if string(fields["resultType"]) != `"complete"` {
		t.Errorf("resultType = %s, want \"complete\": %s", fields["resultType"], result)
	}
	if !strings.Contains(string(fields["tools"]), "fs__read") {
		t.Errorf("tools = %s", fields["tools"])
	}
}

// The id a modern request is turned away with is the one it sent, whatever
// kind it is: a client matches an error to its request by it
// (basic/index#_meta: error responses MUST carry the request's id).
func TestHubModernErrorKeepsTheID(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())
	for _, id := range []any{1, "disc-1", 42} {
		w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(id, "server/discover", nil, nil))
		_, reply := hubRefused(t, w)
		want, _ := json.Marshal(id)
		if string(reply.ID) != string(want) {
			t.Errorf("id %s echoed as %s: %s", want, reply.ID, w.Body)
		}
	}
}

// A modern list result carries the cache fields SEP-2549 requires: a ttlMs
// and a cacheScope, "private" because what the hub lists is the caller's —
// the servers its gateway key may use. Both of tools/list's returns carry
// them, the whole list and the two tools given on demand.
func TestHubToolsListCacheFields(t *testing.T) {
	for _, c := range []struct {
		why   string
		agent string
		hub   *fakeHub
	}{
		{why: "the whole list", agent: "claude", hub: &fakeHub{on: true, tools: map[string][]HubTool{
			"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
		}}},
		{why: "the tools given on demand", agent: "opencode", hub: &fakeHub{on: true,
			tools: map[string][]HubTool{"opencode": manyHubTools(hubOnDemandOver + 2)}}},
	} {
		t.Run(c.why, func(t *testing.T) {
			fresh(t)
			withHub(t, c.hub)
			h := lanGuard(New().Handler())
			_, fields := hubResultOf(t, hubEraPost(h, c.agent, mcpVersionModern, hubEraBody(1, "tools/list", nil, hubEraMeta(mcpVersionModern))))
			var ttl int64
			if err := json.Unmarshal(fields["ttlMs"], &ttl); err != nil {
				t.Fatalf("ttlMs %s: %v", fields["ttlMs"], err)
			}
			if ttl < 0 || ttl != hubSkillsExtTTLMs {
				t.Errorf("ttlMs = %d, want %d", ttl, hubSkillsExtTTLMs)
			}
			if string(fields["cacheScope"]) != `"private"` {
				t.Errorf("cacheScope = %s, want private", fields["cacheScope"])
			}
		})
	}
}

// The era is the header's to say, not the body's: a request carrying
// MCP-Protocol-Version is a modern one whatever its body holds — including one
// naming a legacy revision — and one without it is a legacy one even when its
// body carries a modern _meta (hub_modern.go, and http.md's "MAY treat a
// request that omits the header as protocol version 2025-03-26").
func TestHubEraOfRequest(t *testing.T) {
	for _, c := range []struct {
		header, why string
		want        bool
	}{
		{"", "no header", false},
		{"2026-07-28", "the modern revision", true},
		{"2025-06-18", "a legacy revision, in the header", true},
		{"2027-01-01", "a revision past it", true},
	} {
		r := httptest.NewRequest(http.MethodPost, HubMCPPath+"claude", strings.NewReader(`{}`))
		if c.header != "" {
			r.Header.Set(hubProtocolVersionHeader, c.header)
		}
		if got := modernOf(r); got != c.want {
			t.Errorf("%s: modernOf = %v, want %v", c.why, got, c.want)
		}
	}
}

// A method the hub has no case for is answered with the 404 this revision asks
// for: "if the server does not implement the requested RPC method, it MUST
// respond with 404 Not Found and a JSON-RPC error with code -32601"
// (streamable-http, Protocol Version Header). That is resources/subscribe,
// prompts/list and subscriptions/listen as much as a method nobody has — the
// hub advertises none of those capabilities — while the methods a dual-era
// server must keep answering (initialize, ping, logging/setLevel) stay served.
// A legacy request keeps the 200 it always had.
func TestHubUnknownMethodStatus(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())

	for _, method := range []string{"unknown/method", "resources/subscribe", "resources/unsubscribe", "prompts/list", "subscriptions/listen"} {
		w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(5, method, nil, hubEraMeta(mcpVersionModern)))
		var reply hubErrReply
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("%s: %v: %s", method, err, w.Body)
		}
		if w.Code != http.StatusNotFound || reply.Error == nil || reply.Error.Code != -32601 {
			t.Errorf("%s (modern): status %d %s", method, w.Code, w.Body)
		}
		if string(reply.ID) != "5" {
			t.Errorf("%s (modern): id %s", method, reply.ID)
		}
		// a legacy request is answered as it always was: 200 and -32601
		if lw := hubPost(h, "claude", here, hubRequestBody(5, method, "", "")); lw.Code != http.StatusOK || !strings.Contains(lw.Body.String(), `"code":-32601`) {
			t.Errorf("%s (legacy): %d %s", method, lw.Code, lw.Body)
		}
	}
	// the dual-era methods a legacy client needs stay served to a modern
	// request too: dual-era means both eras' methods, not one
	for _, c := range []struct {
		method string
		p      map[string]any
	}{
		{"initialize", map[string]any{"protocolVersion": "2025-06-18"}},
		{"ping", nil},
		{"logging/setLevel", map[string]any{"level": "info"}},
	} {
		w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(5, c.method, c.p, hubEraMeta(mcpVersionModern)))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("%s: status %d %s", c.method, w.Code, w.Body)
		}
	}
}
