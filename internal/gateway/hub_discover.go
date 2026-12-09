package gateway

import (
	"encoding/json"
	"net/http"
)

// MCP 2026-07-28 removed the `initialize` handshake: every request carries
// its own version and capabilities in _meta, and `server/discover` is what a
// client asks first for the server's versions, capabilities and identity
// (2026-07-28 basic/versioning, "Protocol Version Negotiation"). A server
// that also answers `initialize` is what that page calls Dual-era, and the
// hub is one: legacy clients keep the handshake they have, a modern client
// gets the same hub without one. Nothing here changes what a legacy client
// is sent.

// mcpVersionModern is the first revision that carries the version, identity
// and capabilities per request instead of at a handshake: 2026-07-28
// basic/versioning calls those Modern, and 2025-11-25 and earlier Legacy.
const mcpVersionModern = "2026-07-28"

// mcpProtocolVersionMeta is the _meta key a modern request carries its
// protocol version in (io.modelcontextprotocol/protocolVersion, 2026-07-28
// basic/index#_meta). A legacy request never sends it: it is what tells the
// two eras' requests apart.
const mcpProtocolVersionMeta = "io.modelcontextprotocol/protocolVersion"

// mcpServerInfoMeta is the _meta key a server identifies itself in on each
// of its results (io.modelcontextprotocol/serverInfo, 2026-07-28 Key Changes
// 2). A modern client has no initialize to read serverInfo from, so
// server/discover's result says it here instead.
const mcpServerInfoMeta = "io.modelcontextprotocol/serverInfo"

// mcpResultType is what an ordinary result of the 2026-07-28 revision
// carries: "complete", against "input_required" for the interim result of a
// multi round-trip request, which magpie never returns (2026-07-28 Key
// Changes 8, SEP-2322).
const mcpResultType = "complete"

// hubDiscoverTTLMs is how long a client MAY take what server/discover told
// it as fresh. The versions, capabilities and instructions change only with
// the servers ticked for an agent, a magpie upgrade or the skills extension,
// so an hour of a stale copy costs a client little. It is a hint to the
// client, analogous to HTTP Cache-Control's max-age (2026-07-28 Key Changes
// 5, SEP-2549), never this server's own freshness: the next call is answered
// from what magpie has then.
const hubDiscoverTTLMs = 3_600_000

// hubDiscoverCacheScope is "private", the same as skills/list's
// (hubSkillsExtCacheScope). Only supportedVersions, capabilities and the
// identity are the same for every caller: the result also carries
// instructions, and those are read from the caller — what its gateway key is
// given of the hub ("Not given to this caller: …" names the servers it is kept
// from) and which skills it gets. The schema's "public" is for a result with
// no user-specific data, which that is not; marked "public" a shared cache or
// proxy could hand one caller's instructions to another, and tell it what some
// other key was refused (2026-07-28 Key Changes 5, SEP-2549).
const hubDiscoverCacheScope = "private"

// hubMCPVersions are the protocol versions the hub answers: the modern
// revision first, then the legacy ones it answers `initialize` in
// (searchMCPVersions), newest first as server/discover's supportedVersions
// is read. A client picks one of these; the hub serves a legacy client in
// the revision it asked for, and a modern one statelessly as it asked.
var hubMCPVersions = append([]string{mcpVersionModern}, searchMCPVersions...)

// modernOf is whether m comes from a 2026-07-28 or later client: it carries
// the version in _meta, which the legacy revisions never send.
func modernOf(m mcpMessage) bool {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return false
	}
	var version string
	if json.Unmarshal(p.Meta[mcpProtocolVersionMeta], &version) != nil {
		return false
	}
	// the versions are ISO dates (YYYY-MM-DD), which sort as strings
	return version >= mcpVersionModern
}

// withResultType is result as a 2026-07-28 client reads it: the revision
// requires resultType on every result, and a client of an earlier one reads
// a result without it as "complete" (2026-07-28 Key Changes 8). A result
// that isn't a JSON object is left as it is: no method of the hub's returns
// one.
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

// hubCapabilities is what the hub says it can do: the 2026-07-28 schema's
// ServerCapabilities. `initialize` and `server/discover` both advertise this
// one answer, so a modern client, which has no `initialize`, is told what a
// legacy one is, and a capability added for one is there for the other.
func hubCapabilities() map[string]any {
	return map[string]any{
		"tools": map[string]any{"listChanged": true},
		// logging: the servers' log lines are relayed during a call
		// (hub_notes.go), at the level the client sets
		"logging": map[string]any{},
		// the skills extension, and the resources capability it requires
		// (hub_skills_extension.go: no directoryRead, and why)
		"resources":  map[string]any{"listChanged": false},
		"extensions": map[string]any{hubSkillsExtension: map[string]any{}},
	}
}

// hubServerInfo is the hub as it names itself: `initialize`'s serverInfo,
// and the same object in server/discover's _meta, which is the only place a
// modern client is told who answered it.
func hubServerInfo(r *http.Request) map[string]any {
	return map[string]any{"name": "magpie", "title": hubTitle(r), "version": Version}
}

// hubTitle is the hub's title: "Magpie MCP hub", and where it is once it has
// a name to tell two routers' tools apart by (hubWhere).
func hubTitle(r *http.Request) string {
	title := "Magpie MCP hub"
	if w := hubWhere(r); w != "" {
		title += " · " + w
	}
	return title
}

// hubHere is the instructions' line saying where this router is, for an
// agent given the same tools by two of them (hubWhere): "" when it has no
// name to tell them by.
func hubHere(r *http.Request) string {
	w := hubWhere(r)
	if w == "" {
		return ""
	}
	return "This router: " + w + ". Each of its tools' descriptions starts with [" + w + "]; when another MCP server gives the same tools, choose between them by this."
}

// hubInstructions is what the hub says of itself to an agent: the line
// naming the servers and their tools (hubAbout), what this caller is given
// and what it isn't, and the skills line. `initialize` returns it as
// `instructions`, and server/discover too, so a modern client that never
// sends `initialize` is given the same words as a legacy one.
func hubInstructions(r *http.Request, agent string) string {
	say := "The tools of the MCP servers in magpie's Library that are switched on for this agent, each named <server>__<tool>. Add servers, or switch them on for an agent, in magpie's Library → MCP."
	if agent == "" {
		say = "The tools of every MCP server in magpie's Library, each named <server>__<tool>. Add servers in magpie's Library → MCP."
	}
	var ss []HubServer
	if MCPHub != nil {
		ss = hubServersFor(r.Context(), agent)
	}
	if hubOnDemand(agent, hubToolCount(ss), hubAsksOnDemand(r)) {
		say += hubOnDemandSay
	}
	if hubCodeOn(hubToolCount(ss)) {
		say += hubCodeSay
	}
	// what this caller isn't given, and why, so a key that sees fewer
	// tools than the computer does isn't left to guess
	if held := hubHeldOf(r.Context(), agent).say(); held != "" {
		say += "\n" + held
	}
	say = hubAbout(ss, hubHere(r), say)
	// the Library's skills, for an agent on another computer
	// (hub_skills.go): a line of their own, past hubSayMax
	if give, why := hubSkillsFor(r); give {
		if line := hubSkillsLineFor(hubSkillsOfAgent(agent)); line != "" {
			say += "\n" + line
		}
	} else if why != "" {
		say += "\n" + why
	}
	if MCPHub == nil || !MCPHub.On() {
		say = errHubOff
	}
	return say
}

// hubDiscover answers server/discover: the versions the hub speaks, what it
// can do, the words it would have given at `initialize`, and how long a
// client may hold them (2026-07-28 server/discover, and the CacheableResult
// its result is). It reads nothing an `initialize` would have left behind —
// the hub keeps no session — so a client's first request may be this one.
func hubDiscover(r *http.Request, agent string) map[string]any {
	return map[string]any{
		// the schema requires it of this result, whatever era asked: a
		// legacy client is sent it too, and reads it as a field it doesn't
		// know
		"resultType":        mcpResultType,
		"supportedVersions": hubMCPVersions,
		"capabilities":      hubCapabilities(),
		"instructions":      hubInstructions(r, agent),
		"ttlMs":             hubDiscoverTTLMs,
		"cacheScope":        hubDiscoverCacheScope,
		"_meta":             map[string]any{mcpServerInfoMeta: hubServerInfo(r)},
	}
}
