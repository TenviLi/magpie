package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// resources/directory/read is the method directoryRead: true commits the hub to
// (SEP-2640, Directory Listing): the direct children of a directory in a skill
// it serves as individual files, as the Resource objects resources/list gives,
// and paged the same way. A skill's instructions name directories rather than
// files ("pick the template from templates/"), and resources/list can't answer
// for one subtree.

// skillsExtDirectory is one directory read of uri, from another computer with
// the key, by the agent whose set of skills is asked for.
func skillsExtDirectory(t *testing.T, h http.Handler, agent, uri string, hdr ...string) skillsExtReply {
	t.Helper()
	return skillsExtCall(t, h, agent, "resources/directory/read", fmt.Sprintf(`{"uri":%q}`, uri), hdr...)
}

// dirChildren is a directory read's children by URI, and their types, failing
// the test for an error reply.
func dirChildren(t *testing.T, m skillsExtReply) map[string]string {
	t.Helper()
	if m.Error != nil {
		t.Fatalf("directory read: %+v", m.Error)
	}
	out := map[string]string{}
	for _, r := range m.Result.Resources {
		out[r.URI] = r.MimeType
	}
	return out
}

// A skill's root is a directory resource: its direct children are the files at
// the root and one inode/directory resource for each subdirectory, so a client
// can descend. Nothing below a child is here — the listing is not recursive —
// and a directory has no size while a file has one.
func TestHubSkillsExtDirectoryRoot(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	m := skillsExtDirectory(t, h, "", "skill://deploy", key...)
	if m.Error != nil {
		t.Fatalf("%+v", m.Error)
	}
	// a 2026-07-28 result carries resultType and the cache attributes, as
	// resources/list's does (SEP-2549)
	if m.Result.ResultType != "complete" || m.Result.CacheScope != hubSkillsExtCacheScope || m.Result.TTLMs == nil || *m.Result.TTLMs != hubSkillsExtTTLMs {
		t.Errorf("result is %q / %v / %q", m.Result.ResultType, m.Result.TTLMs, m.Result.CacheScope)
	}
	want := map[string]string{
		"skill://deploy/SKILL.md":   "text/markdown",
		"skill://deploy/known.txt":  "text/plain",
		"skill://deploy/assets":     hubSkillsExtDirMIME,
		"skill://deploy/docs":       hubSkillsExtDirMIME,
		"skill://deploy/references": hubSkillsExtDirMIME,
		"skill://deploy/scripts":    hubSkillsExtDirMIME,
	}
	got := dirChildren(t, m)
	if len(got) != len(want) {
		t.Fatalf("children = %v, want %v", got, want)
	}
	for uri, mime := range want {
		if got[uri] != mime {
			t.Errorf("%s is %q, want %q", uri, got[uri], mime)
		}
	}
	for uri := range got {
		if strings.HasPrefix(uri, "skill://deploy/references/") {
			t.Errorf("a grandchild was listed: %s", uri)
		}
	}
	for _, r := range m.Result.Resources {
		if r.MimeType == hubSkillsExtDirMIME && r.Size != 0 {
			t.Errorf("%s is a directory with size %d", r.URI, r.Size)
		}
		if r.MimeType != hubSkillsExtDirMIME && r.Size == 0 {
			t.Errorf("%s is a file with no size", r.URI)
		}
	}
}

// A subdirectory is a directory resource of its own, and its children are the
// files under it: a client descends one level at a time.
func TestHubSkillsExtDirectorySub(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	got := dirChildren(t, skillsExtDirectory(t, h, "", "skill://deploy/references", key...))
	if len(got) != 1 || got["skill://deploy/references/a.md"] != "text/markdown" {
		t.Errorf("references/ = %v", got)
	}
	// a path with a space is escaped in the URI, and given back that way
	got = dirChildren(t, skillsExtDirectory(t, h, "", "skill://deploy/docs", key...))
	if len(got) != 1 || got["skill://deploy/docs/with%20space.md"] != "text/markdown" {
		t.Errorf("docs/ = %v", got)
	}
}

// A URI that is no directory of a skill this extension serves is -32602, the
// code the extension's own methods use for a URI that names nothing they serve
// (SEP-2640, resources/directory/read): a file, an unknown skill, a skill that
// isn't served, and a URI that isn't one of this server's.
func TestHubSkillsExtDirectoryRefusals(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	for _, c := range []struct{ why, uri string }{
		{"a file, not a directory", "skill://deploy/SKILL.md"},
		{"a skill that isn't there", "skill://no-such-skill"},
		{"a skill the extension doesn't serve", "skill://nodesc"},
		{"not one of this server's URIs", "https://example.com/templates"},
		{"a path that steps out of the skill", "skill://deploy/../secrets"},
	} {
		if m := skillsExtDirectory(t, h, "", c.uri, key...); m.Error == nil || m.Error.Code != -32602 {
			t.Errorf("%s (%s): %+v", c.why, c.uri, m)
		}
	}
}

// A directory is paged by resources/list's contract: the nextCursor takes the
// next page on from the last child of the one before, and the last page has
// none.
func TestHubSkillsExtDirectoryPages(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	m := skillsExtDirectory(t, h, "bulk", "skill://bulk-00/ref", key...)
	if m.Error != nil {
		t.Fatalf("%+v", m.Error)
	}
	if len(m.Result.Resources) != hubSkillsExtResourcesPerPage || m.Result.NextCursor == "" {
		t.Fatalf("%d children, nextCursor %q", len(m.Result.Resources), m.Result.NextCursor)
	}
	next := skillsExtCall(t, h, "bulk", "resources/directory/read",
		fmt.Sprintf(`{"uri":"skill://bulk-00/ref","cursor":%q}`, m.Result.NextCursor), key...)
	if next.Error != nil {
		t.Fatalf("%+v", next.Error)
	}
	// bulk-00's ref/ holds a page and 44 more: the second page is those 44
	if len(next.Result.Resources) != 44 || next.Result.NextCursor != "" {
		t.Errorf("the page after = %d children, nextCursor %q", len(next.Result.Resources), next.Result.NextCursor)
	}
}

// The directory method is the extension's, so it is served to both eras; a
// 2026-07-28 client reaches it through that revision's checks like any other
// request, and reads the declaration from server/discover.
func TestHubSkillsExtDirectoryUnderTheModernRules(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	modern := fmt.Sprintf(`"_meta":{"io.modelcontextprotocol/protocolVersion":%q,"io.modelcontextprotocol/clientCapabilities":{}}`, mcpVersionModern)
	// each request names its own method (and, for resources/directory/read, the
	// directory) in the standard headers, which MUST agree with the body
	base := append(append([]string{}, key...), hubProtocolVersionHeader, mcpVersionModern)
	dirHdr := append(append([]string{}, base...), hubMethodHeader, "resources/directory/read", hubNameHeader, "skill://deploy")
	discHdr := append(append([]string{}, base...), hubMethodHeader, "server/discover")

	m := skillsExtCall(t, h, "", "resources/directory/read", `{"uri":"skill://deploy",`+modern+`}`, dirHdr...)
	if got := dirChildren(t, m); got["skill://deploy/scripts"] != hubSkillsExtDirMIME {
		t.Errorf("children = %v", got)
	}

	// the declaration a 2026-07-28 client reads, and the promise it makes
	d := skillsExtCall(t, h, "", "server/discover", `{`+modern+`}`, discHdr...)
	ext, ok := d.Result.Capabilities["extensions"].(map[string]any)
	if !ok {
		t.Fatalf("no extensions in %+v", d.Result.Capabilities)
	}
	declared, ok := ext[hubSkillsExtension].(map[string]any)
	if !ok || declared["directoryRead"] != true {
		t.Errorf("the skills extension is declared as %+v, want directoryRead: true", ext[hubSkillsExtension])
	}
}

// The not-found code is the era's: a 2026-07-28 request is answered -32602,
// which that revision requires and in which -32002 MUST NOT be emitted
// (basic/index, error codes), while a legacy request keeps -32002, the code of
// the revision it speaks.
func TestHubSkillsExtReadNotFoundByEra(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	const uri = "skill://deploy/gone.md"
	if m := skillsExtRead(t, h, uri, key...); m.Error == nil || m.Error.Code != -32002 {
		t.Errorf("legacy: %+v", m)
	}
	params := fmt.Sprintf(`{"uri":%q,"_meta":{"io.modelcontextprotocol/protocolVersion":%q,"io.modelcontextprotocol/clientCapabilities":{}}}`, uri, mcpVersionModern)
	hdr := append(append([]string{}, key...), hubProtocolVersionHeader, mcpVersionModern, hubMethodHeader, "resources/read", hubNameHeader, uri)
	if m := skillsExtCall(t, h, "", "resources/read", params, hdr...); m.Error == nil || m.Error.Code != -32602 {
		t.Errorf("modern: %+v", m)
	}
}
