package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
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
	// a 2026-07-28 request names its method, and the tool or resource it acts
	// on, in headers that MUST agree with the body (streamable-http, Standard
	// Request Headers)
	var m struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"params"`
	}
	json.Unmarshal([]byte(body), &m)
	hdr := []string{hubProtocolVersionHeader, version, hubMethodHeader, m.Method}
	if m.Params.Name != "" {
		hdr = append(hdr, hubNameHeader, m.Params.Name)
	} else if m.Params.URI != "" {
		hdr = append(hdr, hubNameHeader, m.Params.URI)
	}
	return hubPost(h, agent, here, body, hdr...)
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
// prompts/list and a method nobody has — the hub advertises none of those
// capabilities. A legacy request keeps the 200 it always had.
func TestHubUnknownMethodStatus(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())

	for _, method := range []string{"unknown/method", "resources/subscribe", "resources/unsubscribe", "prompts/list"} {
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
}

// A method the 2026-07-28 revision removed is answered 404 for a modern request
// and still served to a legacy one: initialize, ping and logging/setLevel were
// replaced by per-request _meta (Key Changes 2 and 5), so a modern client that
// sends one is told there is no such method, and a legacy client keeps all
// three — which is what a dual-era server is for.
func TestHubModernRemovedMethods(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())

	for _, c := range []struct {
		method string
		p      map[string]any
	}{
		{"initialize", map[string]any{"protocolVersion": "2025-06-18"}},
		{"ping", nil},
		{"logging/setLevel", map[string]any{"level": "info"}},
	} {
		w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(5, c.method, c.p, hubEraMeta(mcpVersionModern)))
		var reply hubErrReply
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("%s: %v: %s", c.method, err, w.Body)
		}
		if w.Code != http.StatusNotFound || reply.Error == nil || reply.Error.Code != -32601 {
			t.Errorf("%s (modern): status %d %s", c.method, w.Code, w.Body)
		}
		// the same method, from a legacy client, is served as it always was
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 5, "method": c.method, "params": c.p})
		if lw := hubPost(h, "claude", here, string(body)); lw.Code != http.StatusOK || strings.Contains(lw.Body.String(), `"error"`) {
			t.Errorf("%s (legacy): %d %s", c.method, lw.Code, lw.Body)
		}
	}
}

// hubStreamFrames is an SSE body's JSON messages, in the order they were
// written.
func hubStreamFrames(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var frames []map[string]any
	for _, line := range strings.Split(w.Body.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
			t.Fatalf("%v: %q", err, line)
		}
		frames = append(frames, m)
	}
	return frames
}

// subscriptionIDOf is the subscription id a frame (in params._meta) or a result
// (in result._meta) carries.
func subscriptionIDOf(m map[string]any) string {
	for _, k := range []string{"params", "result"} {
		inner, _ := m[k].(map[string]any)
		meta, _ := inner["_meta"].(map[string]any)
		if id, _ := meta[mcpSubscriptionIdMeta].(string); id != "" {
			return id
		}
	}
	return ""
}

// subscriptions/listen is answered as an event stream whose first message is
// the acknowledgment, tagged with a subscription id, and whose last is the
// result that closes a subscription the server ended
// (SubscriptionsListenResult); nothing is sent between them, since nothing on
// the hub's lists changes while a stream is open. A legacy client has no such
// method and is answered method-not-found as before.
func TestHubSubscriptionsListen(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())

	w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(5, "subscriptions/listen",
		map[string]any{"notifications": map[string]any{"toolsListChanged": true}}, hubEraMeta(mcpVersionModern)))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type %q", ct)
	}
	frames := hubStreamFrames(t, w)
	if len(frames) != 2 {
		t.Fatalf("%d frames, want the acknowledgment and the result: %s", len(frames), w.Body)
	}
	ack := frames[0]
	if ack["method"] != "notifications/subscriptions/acknowledged" {
		t.Fatalf("first frame is %v, want the acknowledgment", ack)
	}
	id := subscriptionIDOf(ack)
	if id == "" {
		t.Fatalf("the acknowledgment carries no %s: %v", mcpSubscriptionIdMeta, ack)
	}
	// the schema requires the filter the server agreed to honor, which here is
	// empty: none of the types asked for will be sent
	if _, ok := ack["params"].(map[string]any)["notifications"]; !ok {
		t.Errorf("the acknowledgment carries no notifications: %v", ack)
	}
	res := frames[1]
	result, _ := res["result"].(map[string]any)
	if result["resultType"] != "complete" || subscriptionIDOf(res) != id {
		t.Errorf("the closing result is %v, want resultType complete and the same subscriptionId %q", res, id)
	}
	// nothing was sent but the acknowledgment: a notification the client didn't
	// ask for, or a list change it never triggered, would be here
	for _, f := range frames {
		if m, _ := f["method"].(string); strings.HasPrefix(m, "notifications/") && m != "notifications/subscriptions/acknowledged" {
			t.Errorf("a notification was sent: %v", f)
		}
	}

	// a legacy client has no subscriptions/listen: it is answered as before
	if lw := hubPost(h, "claude", here, `{"jsonrpc":"2.0","id":5,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`); lw.Code != http.StatusOK || !strings.Contains(lw.Body.String(), `"code":-32601`) {
		t.Errorf("legacy: %d %s", lw.Code, lw.Body)
	}
}

// The capabilities describe what this caller is served: a 2026-07-28 client is
// told nothing of logging, which that revision deprecated (SEP-2577) and whose
// setLevel it is answered 404 for, while a legacy client is told of it and
// served it — what is declared and what is served agree in both eras.
func TestHubCapabilitiesByEra(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())

	for _, c := range []struct {
		why     string
		version string
	}{
		{"modern", mcpVersionModern},
		{"legacy", ""},
	} {
		var body string
		if c.version == "" {
			body = hubEraBody(5, "server/discover", nil, nil)
		} else {
			body = hubEraBody(5, "server/discover", nil, hubEraMeta(c.version))
		}
		w := hubPost(h, "claude", here, body)
		if c.version != "" {
			w = hubEraPost(h, "claude", c.version, body)
		}
		_, fields := hubResultOf(t, w)
		var caps map[string]json.RawMessage
		if err := json.Unmarshal(fields["capabilities"], &caps); err != nil {
			t.Fatalf("%s: %v: %s", c.why, err, fields["capabilities"])
		}
		if _, ok := caps["logging"]; ok != (c.version == "") {
			t.Errorf("%s: logging declared = %v, want %v: %s", c.why, ok, c.version == "", fields["capabilities"])
		}
	}
}

// A 2026-07-28 request names its method, and the tool or resource it acts on,
// in the standard request headers, which are REQUIRED and MUST agree with the
// body: a missing or disagreeing one is -32020 and a 400 (streamable-http,
// Standard Request Headers and Server Validation). A legacy request carries no
// such header and is not checked.
func TestHubModernStandardHeaders(t *testing.T) {
	fresh(t)
	withHub(t, &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}})
	h := lanGuard(New().Handler())
	body := hubRequestBody(5, "tools/call", `"name":"fs__read","arguments":{}`, hubModernMeta)
	meta := []string{hubProtocolVersionHeader, mcpVersionModern}

	for _, c := range []struct {
		why string
		hdr []string
	}{
		{"no Mcp-Method", meta},
		{"another method", append(append([]string{}, meta...), hubMethodHeader, "tools/list", hubNameHeader, "fs__read")},
		{"no Mcp-Name", append(append([]string{}, meta...), hubMethodHeader, "tools/call")},
		{"another name", append(append([]string{}, meta...), hubMethodHeader, "tools/call", hubNameHeader, "fs__write")},
	} {
		w := hubPost(h, "claude", here, body, c.hdr...)
		var reply hubErrReply
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("%s: %v: %s", c.why, err, w.Body)
		}
		if w.Code != http.StatusBadRequest || reply.Error == nil || reply.Error.Code != -32020 {
			t.Errorf("%s: status %d %s", c.why, w.Code, w.Body)
		}
	}

	// a name a client had to encode is carried as the Base64 sentinel, which a
	// server MUST decode before comparing it to the body (Value Encoding): the
	// headers agree here, so the answer is the resource's, not -32020
	uri := "skill://deploy/docs/with space.md"
	hdr := append(append([]string{}, meta...), hubMethodHeader, "resources/read", hubNameHeader,
		"=?base64?"+base64.StdEncoding.EncodeToString([]byte(uri))+"?=")
	w := hubPost(h, "claude", here, hubRequestBody(9, "resources/read", fmt.Sprintf(`"uri":%q`, uri), hubModernMeta), hdr...)
	var reply hubErrReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if reply.Error != nil && reply.Error.Code == -32020 {
		t.Errorf("an encoded Mcp-Name was not decoded: %s", w.Body)
	}

	// a legacy request carries neither header and is not held to them
	if lw := hubPost(h, "claude", here, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"fs__read","arguments":{}}}`); lw.Code != http.StatusOK {
		t.Errorf("legacy: %d %s", lw.Code, lw.Body)
	}
}

// A 2026-07-28 request that needs a client capability its _meta didn't declare
// is turned away with -32021 and a 400 (basic/index, _meta: a server MUST NOT
// rely on a capability the client hasn't declared), whatever the call did with
// the refusal — an upstream that was waiting on that answer had nothing left to
// finish with. One that declares elicitation is asked as a legacy client that
// said so at initialize is, and a legacy request never gets -32021 from this.
func TestHubModernMissingClientCapability(t *testing.T) {
	fresh(t)
	f := &fakeHub{on: true,
		tools: map[string][]HubTool{"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}}},
		call: func(ctx context.Context, server, tool string) (json.RawMessage, error) {
			state := "not asked"
			if ask := HubAskOf(ctx); ask != nil {
				state = "asked"
				if _, _, err := ask(ctx, "elicitation/create", json.RawMessage(`{"message":"confirm?"}`)); err != nil {
					state = "asked, refused: " + err.Error()
				}
			}
			b, _ := json.Marshal(map[string]any{
				"content": []any{map[string]any{"type": "text", "text": state}},
				"isError": state != "asked",
			})
			return b, nil
		},
	}
	withHub(t, f)
	h := lanGuard(New().Handler())
	// a question nobody answers would be waited on for hubAskWait: the test's
	// is short, so a client that declared elicitation fails at the ask rather
	// than holding the test
	old := hubAskWait
	hubAskWait = time.Millisecond
	t.Cleanup(func() { hubAskWait = old })

	// _meta.clientCapabilities: {} — elicitation is not declared
	w := hubEraPost(h, "claude", mcpVersionModern, hubEraBody(5, "tools/call",
		map[string]any{"name": "fs__read", "arguments": map[string]any{}}, hubEraMeta(mcpVersionModern)))
	var reply hubErrReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if w.Code != http.StatusBadRequest || reply.Error == nil || reply.Error.Code != -32021 {
		t.Fatalf("modern without elicitation: %d %s", w.Code, w.Body)
	}
	// requiredCapabilities is an object, and it names the capability
	var required map[string]json.RawMessage
	if err := json.Unmarshal(reply.Error.Data["requiredCapabilities"], &required); err != nil {
		t.Fatalf("%v: %s", err, reply.Error.Data["requiredCapabilities"])
	}
	if _, ok := required["elicitation"]; !ok || len(required) != 1 {
		t.Errorf("requiredCapabilities = %v, want just elicitation", required)
	}

	// declaring elicitation: asked, and no -32021
	meta := map[string]any{
		mcpProtocolVersionMeta:    mcpVersionModern,
		mcpClientCapabilitiesMeta: map[string]any{"elicitation": map[string]any{}},
	}
	w = hubEraPost(h, "claude", mcpVersionModern, hubEraBody(6, "tools/call",
		map[string]any{"name": "fs__read", "arguments": map[string]any{}}, meta))
	if strings.Contains(w.Body.String(), `"code":-32021`) {
		t.Errorf("a client that declared elicitation was refused: %s", w.Body)
	}
	if !strings.Contains(w.Body.String(), "asked") {
		t.Errorf("the server was not asked: %s", w.Body)
	}

	// a legacy request: never -32021, and the server is told what it always
	// was: that the agent didn't say at initialize that it answers it
	lw := hubPost(h, "claude", here, toolsCall("fs__read", `{}`))
	if strings.Contains(lw.Body.String(), `"code":-32021`) {
		t.Errorf("a legacy request was refused with -32021: %s", lw.Body)
	}
	if !strings.Contains(lw.Body.String(), "the agent didn't say at initialize that it answers it") {
		t.Errorf("legacy: %s", lw.Body)
	}
}
