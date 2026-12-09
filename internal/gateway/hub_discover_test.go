package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// MCP 2026-07-28 has no handshake: a client carries its version in each
// request's _meta, and asks what the server speaks with server/discover
// (2026-07-28 basic/versioning). The hub answers both eras, so a legacy
// client keeps initialize and its results, and a modern one gets the same
// hub with no initialize before it.

// hubElsewhere is a caller on another computer, as the tests that use it
// tell this computer's callers ("here", hub_mcp_test.go) from the rest.
const hubElsewhere = "192.0.2.7:4000"

// hubModernMeta is the _meta a 2026-07-28 client puts on every request: the
// revision it speaks, and who it is.
const hubModernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"conformance","version":"1.0.0"}}`

// hubDiscoverBody is a server/discover request of a modern client, which is
// the first request a modern client sends.
const hubDiscoverBody = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + hubModernMeta + `}}`

// hubRequestBody is a request of method and params, and whose _meta is
// meta: "" for a legacy client, which sends none.
func hubRequestBody(id int, method, params, meta string) string {
	if meta == "" {
		return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"method":"` + method + `","params":{` + params + `}}`
	}
	if params != "" {
		params += ","
	}
	return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"method":"` + method + `","params":{` + params + meta + `}}`
}

// hubResultOf is the result of a reply and the fields it has, so a test can
// look for a field that must not be there as well as one that must.
func hubResultOf(t *testing.T, w *httptest.ResponseRecorder) (json.RawMessage, map[string]json.RawMessage) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s: %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	var reply struct {
		Result json.RawMessage            `json:"result"`
		Error  map[string]json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if reply.Error != nil {
		t.Fatalf("error: %s", w.Body)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(reply.Result, &fields); err != nil {
		t.Fatalf("%v: %s", err, reply.Result)
	}
	return reply.Result, fields
}

// hubFieldsOf is the fields of a reply's result.
func hubFieldsOf(t *testing.T, w *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	_, fields := hubResultOf(t, w)
	return fields
}

// server/discover says what the hub speaks, what it can do and who it is:
// the five fields 2026-07-28 requires of a DiscoverResult — resultType,
// supportedVersions, capabilities, ttlMs, cacheScope — the instructions it
// would have given at initialize, and its identity in _meta, where a client
// that never initialized reads it (ResultMetaObject's
// io.modelcontextprotocol/serverInfo).
//
// supportedVersions names the modern revision first: it is the list a
// client picks from, and a dual-era client's STDIO probe reads it to decide
// whether to stay modern or fall back to initialize (2026-07-28
// basic/versioning, "Backward Compatibility with Initialization-Based
// Versions").
func TestHubDiscoverServesTheRevision(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "")
	t.Setenv("MAGPIE_PUBLIC_URL", "")
	f := &fakeHub{on: true,
		tools:   map[string][]HubTool{"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}}},
		servers: map[string][]HubServer{"claude": {{Name: "fs", About: "Reads and writes files.", Known: true}}},
	}
	withHub(t, f)
	h := lanGuard(New().Handler())

	result, _ := hubResultOf(t, hubPost(h, "claude", here, hubDiscoverBody))
	var got struct {
		ResultType        string         `json:"resultType"`
		SupportedVersions []string       `json:"supportedVersions"`
		Capabilities      map[string]any `json:"capabilities"`
		Instructions      string         `json:"instructions"`
		// an int64, so a ttlMs that isn't an integer doesn't decode
		TTLMs      int64  `json:"ttlMs"`
		CacheScope string `json:"cacheScope"`
		Meta       struct {
			ServerInfo struct{ Name, Title, Version string } `json:"io.modelcontextprotocol/serverInfo"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatalf("%v: %s", err, result)
	}
	if got.ResultType != "complete" {
		t.Errorf("resultType = %q, want complete", got.ResultType)
	}
	if want := []string{"2026-07-28", "2025-06-18", "2025-03-26", "2024-11-05"}; !slices.Equal(got.SupportedVersions, want) {
		t.Errorf("supportedVersions = %v, want %v", got.SupportedVersions, want)
	}
	// the capabilities initialize gives, by the names the schema has for them
	for _, c := range []string{"tools", "resources", "extensions", "logging"} {
		if _, ok := got.Capabilities[c]; !ok {
			t.Errorf("capabilities has no %q: %v", c, got.Capabilities)
		}
	}
	if got.TTLMs != hubDiscoverTTLMs || got.TTLMs < 0 {
		t.Errorf("ttlMs = %d, want %d", got.TTLMs, hubDiscoverTTLMs)
	}
	// private, not public: the result carries instructions read from this
	// caller, so a shared cache must not answer another caller from it
	if got.CacheScope != "private" {
		t.Errorf("cacheScope = %q, want private", got.CacheScope)
	}
	// the words initialize would have given: this agent's server, by name
	if !strings.Contains(got.Instructions, "- fs") {
		t.Errorf("instructions don't name the server: %q", got.Instructions)
	}
	if got.Meta.ServerInfo.Name != "magpie" || got.Meta.ServerInfo.Version != Version || got.Meta.ServerInfo.Title != "Magpie MCP hub" {
		t.Errorf("_meta serverInfo = %+v", got.Meta.ServerInfo)
	}
}

// A client may ask server/discover before it sends anything else
// (2026-07-28 basic/versioning: clients MAY call it before sending any other
// request), so the hub answers it with no initialize behind it and hands out
// no session: nothing of a handshake is required, and the request after it
// needs none either.
func TestHubDiscoverNeedsNoHandshake(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "")
	t.Setenv("MAGPIE_PUBLIC_URL", "")
	f := &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}}
	withHub(t, f)
	// a server nothing has been asked yet
	h := lanGuard(New().Handler())

	// no initialize, no Mcp-Session-Id, and no _meta is needed for the
	// answer itself to be a DiscoverResult
	w := hubPost(h, "claude", here, hubDiscoverBody)
	if sid := w.Header().Get("Mcp-Session-Id"); sid != "" {
		t.Errorf("server/discover was given a session: %q", sid)
	}
	if fields := hubFieldsOf(t, w); string(fields["resultType"]) != `"complete"` {
		t.Errorf("resultType = %s", fields["resultType"])
	}
	// and the tools are there with no handshake before them
	fields := hubFieldsOf(t, hubPost(h, "claude", here, toolsList))
	if !strings.Contains(string(fields["tools"]), "fs__read") {
		t.Errorf("tools = %s", fields["tools"])
	}

	// an agent on another computer is met by server/discover too, as it
	// was by initialize: the Library gives it servers only once it knows
	// the agent is there (hubMeet)
	_, secrets := newCaller(t, "Laptop")
	if w := hubPost(h, "claude", hubElsewhere, hubDiscoverBody, "Authorization", "Bearer "+secrets[0]); w.Code != http.StatusOK {
		t.Fatalf("another computer: %d %s", w.Code, w.Body)
	}
	if got := f.metAgents(); !slices.Contains(got, "claude") {
		t.Errorf("met %q, want claude", got)
	}
}

// initialize and server/discover answer with one set of capabilities and one
// set of instructions: they are one function each (hubCapabilities,
// hubInstructions), so a capability or a line added for one reaches the
// other, and a modern client with no initialize is told what a legacy one is.
func TestHubDiscoverSharesTheInitializeAnswer(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "")
	t.Setenv("MAGPIE_PUBLIC_URL", "")
	f := &fakeHub{on: true,
		tools:   map[string][]HubTool{"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}}},
		servers: map[string][]HubServer{"claude": {{Name: "fs", About: "Reads and writes files.", Known: true}}},
	}
	withHub(t, f)
	h := lanGuard(New().Handler())

	init := hubFieldsOf(t, hubPost(h, "claude", here, hubRequestBody(1, "initialize", `"protocolVersion":"2025-06-18"`, "")))
	disc := hubFieldsOf(t, hubPost(h, "claude", here, hubDiscoverBody))
	for _, field := range []string{"capabilities", "instructions"} {
		var a, b any
		json.Unmarshal(init[field], &a)
		json.Unmarshal(disc[field], &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s differs:\ninitialize: %s\nserver/discover: %s", field, init[field], disc[field])
		}
	}
	// the identity initialize gives as serverInfo, server/discover gives in
	// the result's _meta, which is where a client without initialize reads
	// it (ResultMetaObject's io.modelcontextprotocol/serverInfo)
	var meta struct {
		ServerInfo any `json:"io.modelcontextprotocol/serverInfo"`
	}
	if err := json.Unmarshal(disc["_meta"], &meta); err != nil {
		t.Fatalf("%v: %s", err, disc["_meta"])
	}
	var serverInfo any
	json.Unmarshal(init["serverInfo"], &serverInfo)
	if !reflect.DeepEqual(meta.ServerInfo, serverInfo) {
		t.Errorf("serverInfo differs:\ninitialize: %s\nserver/discover: %s", init["serverInfo"], meta.ServerInfo)
	}
}

// 2026-07-28 requires resultType on every result, and a client of the
// versions before it reads a result without one as "complete" (2026-07-28
// Key Changes 8, SEP-2322). A modern request's results carry it, both the
// hub's own and a Library server's passed through as it came.
func TestHubModernResultsCarryResultType(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "")
	t.Setenv("MAGPIE_PUBLIC_URL", "")
	f := &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}}
	withHub(t, f)
	h := lanGuard(New().Handler())

	for _, c := range []struct{ method, params string }{
		{"tools/list", ""},
		{"tools/call", `"name":"fs__read","arguments":{}`},
		{"server/discover", ""},
	} {
		w := hubPost(h, "claude", here, hubRequestBody(3, c.method, c.params, hubModernMeta))
		result, fields := hubResultOf(t, w)
		if string(fields["resultType"]) != `"complete"` {
			t.Errorf("%s: resultType = %s, want \"complete\": %s", c.method, fields["resultType"], result)
		}
	}
	// a Library server's result is passed through with the field added, not
	// rewritten: what it said is still there
	result, _ := hubResultOf(t, hubPost(h, "claude", here, hubRequestBody(4, "tools/call", `"name":"fs__read","arguments":{}`, hubModernMeta)))
	if !strings.Contains(string(result), "ran fs read") {
		t.Errorf("the server's result lost: %s", result)
	}
}

// A legacy request's results are the shape they always were: no resultType,
// so nothing changes for a client of 2025-11-25 or earlier that already
// reads them, and the era is decided per request, from its _meta alone.
func TestHubLegacyResultsAreUnchanged(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "")
	t.Setenv("MAGPIE_PUBLIC_URL", "")
	f := &fakeHub{on: true, tools: map[string][]HubTool{
		"claude": {{Server: "fs", Tool: "read", Spec: hubSpec("read")}},
	}}
	withHub(t, f)
	h := lanGuard(New().Handler())

	for _, c := range []struct{ method, params string }{
		{"initialize", `"protocolVersion":"2025-06-18"`},
		{"tools/list", ""},
		{"tools/call", `"name":"fs__read","arguments":{}`},
	} {
		fields := hubFieldsOf(t, hubPost(h, "claude", here, hubRequestBody(3, c.method, c.params, "")))
		if _, ok := fields["resultType"]; ok {
			t.Errorf("%s (legacy) has resultType: %v", c.method, fields)
		}
	}
}

// The era is read from the version a request carries in _meta, which a
// legacy revision never sends: a revision past 2026-07-28 is modern too, and
// a request without the key is a legacy one whatever else its _meta holds.
func TestDiscoverEraDetection(t *testing.T) {
	for _, c := range []struct {
		params, why string
		want        bool
	}{
		{``, "no params at all", false},
		{`{"_meta":{}}`, "an empty _meta", false},
		{`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-11-25"}}`, "the newest legacy revision", false},
		{`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`, "the modern revision", true},
		{`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2027-01-01"}}`, "a revision past it", true},
		{`{"_meta":"not an object"}`, "a _meta that isn't an object", false},
	} {
		if got := modernOf(mcpMessage{Params: json.RawMessage(c.params)}); got != c.want {
			t.Errorf("%s: modernOf = %v, want %v", c.why, got, c.want)
		}
	}
}
