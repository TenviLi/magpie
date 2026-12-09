package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The two SKILL.md files the Library below holds, as their bytes are: the
// digests and sizes an entry carries are of these, exactly.
const (
	deploySkillMD = "---\nname: deploy\ndescription: Ships  the site\nlicense: Apache-2.0\nmetadata:\n  author: acme\n  version: \"1.2\"\nallowed-tools: Bash(rsync:*)\n---\n\nRun scripts/ship.sh.\n"
	notesSkillMD  = "---\nname: release-notes\ndescription: Writes the release notes from the commits\n---\n\n# Release notes\n"
)

// skillsExtHub is fakeHub with a Library of skills that has one of each thing
// the extension must carry exactly and one of each it must leave out, and a
// count of the listings asked for.
type skillsExtHub struct {
	*skillsHub
	mu     sync.Mutex
	lists  int               // RemoteSkills calls: a fingerprint, no file read
	reads  int               // RemoteSkill calls: every file of one skill read
	prints map[string]string // a skill's fingerprint, when a test pins one
}

func (f *skillsExtHub) RemoteSkills(agent string) ([]RemoteSkill, error) {
	f.mu.Lock()
	f.lists++
	f.mu.Unlock()
	ks, err := f.skillsHub.RemoteSkills(agent)
	if err != nil {
		return nil, err
	}
	out := make([]RemoteSkill, len(ks))
	for i, k := range ks {
		k.Print = f.printOf(k.Name)
		out[i] = k
	}
	return out, nil
}

// printOf is a skill folder's fingerprint as the Library walks it: of the files
// the fake Library holds, so that rewriting one changes it as a real folder's
// times and size would. A test that pins one (pin) models a folder whose change
// no walk can see.
func (f *skillsExtHub) printOf(name string) string {
	f.mu.Lock()
	pinned, isPinned := f.prints[name]
	f.mu.Unlock()
	if isPinned {
		return pinned
	}
	h := sha256.New()
	fs := f.skillsHub.files[name]
	for _, p := range slices.Sorted(maps.Keys(fs.Files)) {
		fmt.Fprintf(h, "%s\x00%d\x00", p, len(fs.Files[p]))
		h.Write(fs.Files[p])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pin fixes a skill's fingerprint, so that a test can change its files as a
// folder changes in a way no walk of its times and sizes shows.
func (f *skillsExtHub) pin(name, print string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prints == nil {
		f.prints = map[string]string{}
	}
	f.prints[name] = print
}

// listing is how many times the Library was asked for its fingerprint: the
// extension asks on every skills/list, and reads no file of any skill while the
// fingerprint is the one its snapshot was built from.
func (f *skillsExtHub) listing() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// reading is how many times one skill's files were read: a listing does that
// only when the fingerprint changed.
func (f *skillsExtHub) reading() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// RemoteSkill answers false when the Library can't be read, as the Library's
// own does: the extension has to tell that from a skill that isn't there.
func (f *skillsExtHub) RemoteSkill(agent, name string) (RemoteSkill, RemoteSkillFiles, bool) {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	if f.err != nil {
		return RemoteSkill{}, RemoteSkillFiles{}, false
	}
	k, fs, found := f.skillsHub.RemoteSkill(agent, name)
	if !found {
		return RemoteSkill{}, RemoteSkillFiles{}, false
	}
	k.Print = f.printOf(name)
	return k, fs, true
}

// skillsExtHubNew is the Library: two skills the extension serves, and the
// ones it can't — a name that isn't a skill name, a name that isn't the one
// the Library gives it, front matter that can't be given as written, no
// description, a file the Library leaves out, and a skill over each limit.
func skillsExtHubNew() *skillsExtHub {
	deploy := RemoteSkill{Name: "deploy", About: "Ships the site to production", Frontmatter: map[string]any{
		"name":          "deploy",
		"description":   "Ships  the site", // as written: About is the tidied one
		"license":       "Apache-2.0",
		"metadata":      map[string]any{"author": "acme", "version": "1.2"},
		"allowed-tools": "Bash(rsync:*)",
	}}
	notes := RemoteSkill{Name: "release-notes", About: "Writes the release notes from the commits", Frontmatter: map[string]any{
		"name":        "release-notes",
		"description": "Writes the release notes from the commits",
	}}
	// a name the Agent Skills specification doesn't allow, so no URI may end
	// in it
	upset := RemoteSkill{Name: "Upper-Case", About: "A name a skill may not have", Frontmatter: map[string]any{
		"name": "Upper-Case", "description": "A name a skill may not have",
	}}
	// the Library's name for it is fit for a file name; its own isn't that
	renamed := RemoteSkill{Name: "renamed", About: "Called something else", Frontmatter: map[string]any{
		"name": "other-name", "description": "Called something else",
	}}
	// front matter with a value JSON has no form for
	noFront := RemoteSkill{Name: "nofront", About: "Front matter that can't be given", Frontmatter: nil}
	noDesc := RemoteSkill{Name: "nodesc", About: "", Frontmatter: map[string]any{"name": "nodesc", "description": ""}}
	partial := RemoteSkill{Name: "partial", About: "A file the Library leaves out", Frontmatter: map[string]any{
		"name": "partial", "description": "A file the Library leaves out",
	}}
	big := RemoteSkill{Name: "big", About: "Too many files", Frontmatter: map[string]any{"name": "big", "description": "Too many files"}}
	huge := RemoteSkill{Name: "huge", About: "Too many bytes", Frontmatter: map[string]any{"name": "huge", "description": "Too many bytes"}}
	// a name with consecutive hyphens: the Agent Skills specification's fifth
	// name rule forbids them, so no entry may carry it
	dashed := RemoteSkill{Name: "my--skill", About: "A name with consecutive hyphens", Frontmatter: map[string]any{
		"name": "my--skill", "description": "A name with consecutive hyphens",
	}}

	bigFiles := map[string][]byte{"SKILL.md": []byte("---\nname: big\ndescription: Too many files\n---\n")}
	for i := 0; i <= hubSkillsExtMaxFiles; i++ {
		bigFiles[fmt.Sprintf("f/%d.txt", i)] = []byte("x")
	}

	// an agent given more skills than a page of skills/list holds, one of them
	// with more files than a page of resources/list holds, for the paginated
	// cases: the pages are hubSkillsExtSkillsPerPage and
	// hubSkillsExtResourcesPerPage
	bulk := make([]RemoteSkill, 0, hubSkillsExtSkillsPerPage+8)
	bulkFiles := make(map[string]RemoteSkillFiles, cap(bulk))
	for i := 0; i < hubSkillsExtSkillsPerPage+8; i++ {
		name := fmt.Sprintf("bulk-%02d", i)
		body := fmt.Sprintf("---\nname: %s\ndescription: One of many\n---\n", name)
		bulk = append(bulk, RemoteSkill{Name: name, About: "One of many", Frontmatter: map[string]any{
			"name": name, "description": "One of many",
		}})
		files := map[string][]byte{"SKILL.md": []byte(body)}
		if i == 0 {
			for j := 0; j < hubSkillsExtResourcesPerPage+44; j++ {
				files[fmt.Sprintf("ref/%03d.md", j)] = []byte(body)
			}
		}
		bulkFiles[name] = RemoteSkillFiles{Files: files}
	}

	h := &skillsExtHub{skillsHub: &skillsHub{
		fakeHub: &fakeHub{on: true},
		skills: map[string][]RemoteSkill{
			"":       {deploy, notes, upset, renamed, noFront, noDesc, partial, big, huge, dashed},
			"claude": {deploy},
		},
		files: map[string]RemoteSkillFiles{
			"deploy": {Files: map[string][]byte{
				"SKILL.md":           []byte(deploySkillMD),
				"scripts/ship.sh":    []byte("#!/bin/sh\necho shipped\n"),
				"references/a.md":    []byte("# A\n"),
				"docs/with space.md": []byte("spaced\n"),
				"assets/logo.png":    {0x89, 'P', 'N', 'G', 0, 0},
				"known.txt":          []byte("hello\n"),
			}, Exec: []string{"scripts/ship.sh"}},
			"release-notes": {Files: map[string][]byte{"SKILL.md": []byte(notesSkillMD)}},
			"Upper-Case":    {Files: map[string][]byte{"SKILL.md": []byte("---\nname: Upper-Case\ndescription: x\n---\n")}},
			"renamed":       {Files: map[string][]byte{"SKILL.md": []byte("---\nname: other-name\ndescription: x\n---\n")}},
			"nofront":       {Files: map[string][]byte{"SKILL.md": []byte("---\nwhen: 2026-01-01\n---\n")}},
			"nodesc":        {Files: map[string][]byte{"SKILL.md": []byte("---\nname: nodesc\ndescription: \"\"\n---\n")}},
			"partial": {Files: map[string][]byte{"SKILL.md": []byte("---\nname: partial\ndescription: x\n---\n")},
				Left: []string{"model.bin"}},
			"my--skill": {Files: map[string][]byte{"SKILL.md": []byte("---\nname: my--skill\ndescription: x\n---\n")}},
			"big":       {Files: bigFiles},
			"huge": {Files: map[string][]byte{
				"SKILL.md": []byte("---\nname: huge\ndescription: x\n---\n"),
				"blob.bin": make([]byte, hubSkillsExtMaxBytes+1),
			}},
		},
	}}
	for name, fs := range bulkFiles {
		h.skillsHub.files[name] = fs
	}
	h.skillsHub.skills["bulk"] = bulk
	return h
}

// skillsExtReply is a reply of the hub to one of the extension's calls.
type skillsExtReply struct {
	Result struct {
		Capabilities map[string]any
		ResultType   string
		TTLMs        *int   `json:"ttlMs"`
		CacheScope   string `json:"cacheScope"`
		NextCursor   string `json:"nextCursor"`
		Skills       []hubSkillsExtEntry
		Skill        *hubSkillsExtEntry
		Resources    []struct {
			URI      string
			Name     string
			MimeType string
			Size     int
		}
		Contents []struct {
			URI      string
			MimeType string
			Text     string
			Blob     string
		}
	}
	Error *struct {
		Code    int
		Message string
	}
}

// skillsExtSetup is a gateway with the Library, a caller on another computer
// that is given the skills, and its key.
func skillsExtSetup(t *testing.T) (http.Handler, *skillsExtHub, []string) {
	t.Helper()
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "")
	t.Setenv("MAGPIE_PUBLIC_URL", "")
	t.Setenv("MAGPIE_TRUST_PROXY", "")
	hubSkillsExtForget()
	t.Cleanup(hubSkillsExtForget)
	f := skillsExtHubNew()
	withHub(t, f)
	h := lanGuard(New().Handler())
	_, secrets := newCaller(t, "Laptop")
	return h, f, []string{"Authorization", "Bearer " + secrets[0]}
}

// skillsExtCall posts one of the extension's calls from another computer with
// the key, as an agent there does.
func skillsExtCall(t *testing.T, h http.Handler, agent, method, params string, hdr ...string) skillsExtReply {
	t.Helper()
	where := HubMCPAll
	if agent != "" {
		where = HubMCPPath + agent
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	w := hubPostAt(h, where, thereExt, body, hdr...)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", method, w.Code, w.Body)
	}
	var m skillsExtReply
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s: %v: %s", method, err, w.Body)
	}
	return m
}

const thereExt = "172.17.0.1:40000"

func skillsExtList(t *testing.T, h http.Handler, agent string, hdr ...string) skillsExtReply {
	t.Helper()
	return skillsExtCall(t, h, agent, "skills/list", `{}`, hdr...)
}

func skillsExtRead(t *testing.T, h http.Handler, uri string, hdr ...string) skillsExtReply {
	t.Helper()
	return skillsExtCall(t, h, "", "resources/read", fmt.Sprintf(`{"uri":%q}`, uri), hdr...)
}

// entryNamed is the listing's entry for the skill called name.
func entryNamed(t *testing.T, m skillsExtReply, name string) hubSkillsExtEntry {
	t.Helper()
	for _, e := range m.Result.Skills {
		if n, _ := e.Frontmatter["name"].(string); n == name {
			return e
		}
	}
	t.Fatalf("no skill %q in %+v", name, m.Result.Skills)
	return hubSkillsExtEntry{}
}

// sha256Hex is a test's own SHA-256 of bytes, to check a digest against.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// The extension is declared in the hub's capabilities, with the resources
// capability it requires and directoryRead: true — which is the promise that
// resources/directory/read is answered for every directory of every skill the
// hub serves as individual files (SEP-2640, Directory Listing), and what
// TestHubSkillsExtDirectoryRoot and the rest of that file hold it to.
func TestHubSkillsExtCapabilities(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	w := hubPostAt(h, HubMCPAll, thereExt, skillsInit, key...)
	if w.Code != http.StatusOK {
		t.Fatalf("%d: %s", w.Code, w.Body)
	}
	var m skillsExtReply
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	ext, ok := m.Result.Capabilities["extensions"].(map[string]any)
	if !ok {
		t.Fatalf("no extensions in %+v", m.Result.Capabilities)
	}
	declared, ok := ext[hubSkillsExtension].(map[string]any)
	if !ok {
		t.Fatalf("the skills extension isn't declared: %+v", ext)
	}
	if declared["directoryRead"] != true {
		t.Errorf("the extension is declared with %+v, want directoryRead: true", declared)
	}
	if len(declared) != 1 {
		t.Errorf("the extension carries %+v, want only directoryRead", declared)
	}
	res, ok := m.Result.Capabilities["resources"].(map[string]any)
	if !ok {
		t.Fatalf("no resources capability in %+v", m.Result.Capabilities)
	}
	if changed, _ := res["listChanged"].(bool); changed {
		t.Errorf("resources says listChanged: %+v", res)
	}
	if _, still := m.Result.Capabilities["tools"]; !still {
		t.Errorf("the tools capability went: %+v", m.Result.Capabilities)
	}
}

// skills/list gives every skill the extension can serve, with its front matter
// as written and each file's digest of its bytes, and leaves out the ones it
// can't.
func TestHubSkillsExtList(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	m := skillsExtList(t, h, "", key...)
	if m.Error != nil {
		t.Fatalf("skills/list: %+v", m.Error)
	}
	if m.Result.ResultType != "complete" {
		t.Errorf("resultType = %q", m.Result.ResultType)
	}
	var names []string
	for _, e := range m.Result.Skills {
		n, _ := e.Frontmatter["name"].(string)
		names = append(names, n)
	}
	if want := []string{"deploy", "release-notes"}; !slices.Equal(names, want) {
		t.Fatalf("served %v, want %v", names, want)
	}

	deploy := entryNamed(t, m, "deploy")
	if deploy.URI != "skill://deploy/SKILL.md" {
		t.Errorf("uri = %q", deploy.URI)
	}
	// the front matter as written: every field, the description not tidied
	want := map[string]any{
		"name":          "deploy",
		"description":   "Ships  the site",
		"license":       "Apache-2.0",
		"metadata":      map[string]any{"author": "acme", "version": "1.2"},
		"allowed-tools": "Bash(rsync:*)",
	}
	if !reflect.DeepEqual(deploy.Frontmatter, want) {
		t.Errorf("frontmatter = %#v, want %#v", deploy.Frontmatter, want)
	}

	// SKILL.md first, then the rest by path, each with its bytes' digest
	var uris []string
	for _, r := range deploy.Resources {
		uris = append(uris, r.URI)
	}
	wantURIs := []string{
		"skill://deploy/SKILL.md",
		"skill://deploy/assets/logo.png",
		"skill://deploy/docs/with%20space.md",
		"skill://deploy/known.txt",
		"skill://deploy/references/a.md",
		"skill://deploy/scripts/ship.sh",
	}
	if !slices.Equal(uris, wantURIs) {
		t.Fatalf("resources = %v, want %v", uris, wantURIs)
	}
	digest := map[string]string{}
	size := map[string]int{}
	for _, r := range deploy.Resources {
		if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(r.Digest) {
			t.Errorf("%s: digest %q isn't sha256:<64 lowercase hex>", r.URI, r.Digest)
		}
		digest[r.URI], size[r.URI] = r.Digest, r.Size
	}
	// digests checked against bytes the test hashes on its own
	if got, want := digest["skill://deploy/known.txt"], "sha256:5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"; got != want {
		t.Errorf("known.txt digest = %q, want %q", got, want)
	}
	if got, want := digest["skill://deploy/SKILL.md"], "sha256:"+sha256Hex([]byte(deploySkillMD)); got != want {
		t.Errorf("SKILL.md digest = %q, want %q", got, want)
	}
	if got, want := size["skill://deploy/SKILL.md"], len(deploySkillMD); got != want {
		t.Errorf("SKILL.md size = %d, want %d", got, want)
	}
	if got, want := size["skill://deploy/known.txt"], len("hello\n"); got != want {
		t.Errorf("known.txt size = %d, want %d", got, want)
	}

	// the rest of the Library's skills are left out
	for _, name := range []string{"Upper-Case", "renamed", "nofront", "nodesc", "partial", "big", "huge"} {
		if slices.ContainsFunc(m.Result.Skills, func(e hubSkillsExtEntry) bool { return e.URI == "skill://"+name+"/SKILL.md" }) {
			t.Errorf("served %s, which the extension can't give exactly", name)
		}
	}
	if notes := entryNamed(t, m, "release-notes"); len(notes.Resources) != 1 || notes.URI != "skill://release-notes/SKILL.md" {
		t.Errorf("release-notes = %+v", notes)
	}
	// an agent given one skill lists one
	if one := skillsExtList(t, h, "claude", key...); len(one.Result.Skills) != 1 {
		t.Errorf("claude's skills = %+v", one.Result.Skills)
	}
}

// skills/get gives one skill's entry by its SKILL.md URI, read from the
// Library then; a URI that names no skill the extension serves is -32602, and
// get_skill still gives every skill.
func TestHubSkillsExtGet(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	m := skillsExtCall(t, h, "", "skills/get", `{"uri":"skill://deploy/SKILL.md"}`, key...)
	if m.Error != nil {
		t.Fatalf("skills/get: %+v", m.Error)
	}
	if m.Result.ResultType != "complete" || m.Result.Skill == nil {
		t.Fatalf("result = %+v", m.Result)
	}
	if m.Result.Skill.URI != "skill://deploy/SKILL.md" || len(m.Result.Skill.Resources) != 6 {
		t.Errorf("skill = %+v", m.Result.Skill)
	}
	for _, c := range []struct {
		what, params string
	}{
		{"no such skill", `{"uri":"skill://nope/SKILL.md"}`},
		{"a skill over a limit", `{"uri":"skill://huge/SKILL.md"}`},
		{"a skill whose name isn't one", `{"uri":"skill://Upper-Case/SKILL.md"}`},
		{"a file, not the SKILL.md", `{"uri":"skill://deploy/scripts/ship.sh"}`},
		{"another scheme", `{"uri":"file:///etc/passwd"}`},
		{"no uri", `{}`},
		{"params that aren't an object", `[]`},
	} {
		if m := skillsExtCall(t, h, "", "skills/get", c.params, key...); m.Error == nil || m.Error.Code != -32602 {
			t.Errorf("%s: %+v", c.what, m.Error)
		}
	}
	// a skill that is given, but not to this agent
	if m := skillsExtCall(t, h, "codex", "skills/get", `{"uri":"skill://deploy/SKILL.md"}`, key...); m.Error == nil || m.Error.Code != -32602 {
		t.Errorf("a skill another agent is given: %+v", m.Error)
	}
	// get_skill still gives a skill the extension leaves out
	if m := readHubSkills(t, hubPostAt(h, HubMCPAll, thereExt, toolsCall(hubSkillTool, `{"name":"partial"}`), key...)); m.Result.IsError {
		t.Errorf("get_skill no longer gives a skill the extension leaves out: %+v", m)
	}
}

// resources/list is every file of every served skill, and resources/read is a
// file's bytes: text for text, and the bytes themselves for anything else.
func TestHubSkillsExtResources(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	m := skillsExtCall(t, h, "", "resources/list", `{}`, key...)
	if m.Error != nil {
		t.Fatalf("resources/list: %+v", m.Error)
	}
	byURI := map[string]struct {
		Name, Mime string
		Size       int
	}{}
	for _, r := range m.Result.Resources {
		byURI[r.URI] = struct {
			Name, Mime string
			Size       int
		}{r.Name, r.MimeType, r.Size}
	}
	if len(byURI) != 7 { // deploy's six files and release-notes' SKILL.md
		t.Fatalf("resources = %+v", m.Result.Resources)
	}
	for uri, want := range map[string]struct {
		Name, Mime string
		Size       int
	}{
		"skill://deploy/SKILL.md":             {"SKILL.md", "text/markdown", len(deploySkillMD)},
		"skill://deploy/references/a.md":      {"a.md", "text/markdown", len("# A\n")},
		"skill://deploy/scripts/ship.sh":      {"ship.sh", "text/x-shellscript", len("#!/bin/sh\necho shipped\n")},
		"skill://deploy/assets/logo.png":      {"logo.png", "image/png", 6},
		"skill://deploy/docs/with%20space.md": {"with space.md", "text/markdown", len("spaced\n")},
		"skill://release-notes/SKILL.md":      {"SKILL.md", "text/markdown", len(notesSkillMD)},
	} {
		got, ok := byURI[uri]
		if !ok || got != want {
			t.Errorf("%s = %+v, want %+v", uri, got, want)
		}
	}

	m = skillsExtRead(t, h, "skill://deploy/scripts/ship.sh", key...)
	if m.Error != nil || len(m.Result.Contents) != 1 {
		t.Fatalf("a script: %+v %+v", m.Error, m.Result.Contents)
	}
	if c := m.Result.Contents[0]; c.Text != "#!/bin/sh\necho shipped\n" || c.MimeType != "text/x-shellscript" || c.URI != "skill://deploy/scripts/ship.sh" {
		t.Errorf("a script = %+v", c)
	}
	// a file whose name has a space, asked for as the listing writes it
	if m := skillsExtRead(t, h, "skill://deploy/docs/with%20space.md", key...); m.Error != nil || m.Result.Contents[0].Text != "spaced\n" {
		t.Errorf("a path with a space: %+v %+v", m.Error, m.Result.Contents)
	}
	// bytes that aren't text come back as the bytes, base64
	m = skillsExtRead(t, h, "skill://deploy/assets/logo.png", key...)
	if m.Error != nil || len(m.Result.Contents) != 1 {
		t.Fatalf("an image: %+v %+v", m.Error, m.Result.Contents)
	}
	c := m.Result.Contents[0]
	if c.Text != "" || c.MimeType != "image/png" {
		t.Errorf("an image = %+v", c)
	}
	if b, err := base64.StdEncoding.DecodeString(c.Blob); err != nil || !slices.Equal(b, []byte{0x89, 'P', 'N', 'G', 0, 0}) {
		t.Errorf("an image's bytes = %v (%v)", b, err)
	}
	// every digest the listing carries is the digest of what a read gives
	for _, r := range entryNamed(t, skillsExtList(t, h, "", key...), "deploy").Resources {
		m := skillsExtRead(t, h, r.URI, key...)
		if m.Error != nil || len(m.Result.Contents) != 1 {
			t.Errorf("%s: %+v %+v", r.URI, m.Error, m.Result.Contents)
			continue
		}
		c := m.Result.Contents[0]
		b := []byte(c.Text)
		if c.Blob != "" {
			var err error
			if b, err = base64.StdEncoding.DecodeString(c.Blob); err != nil {
				t.Errorf("%s: %v", r.URI, err)
				continue
			}
		}
		if got := "sha256:" + sha256Hex(b); got != r.Digest || len(b) != r.Size {
			t.Errorf("%s: a read is %d bytes with digest %s, its entry says %d bytes with %s", r.URI, len(b), got, r.Size, r.Digest)
		}
	}
	for _, uri := range []string{
		"skill://deploy/no-such-file.md",
		"skill://nope/SKILL.md",
		"skill://deploy/../deploy/SKILL.md",
		"skill://deploy/%2e%2e/SKILL.md",
		"skill://deploy/",
		"skill://huge/SKILL.md",
		"https://example.com/x",
	} {
		if m := skillsExtRead(t, h, uri, key...); m.Error == nil || m.Error.Code != -32002 {
			t.Errorf("%s: %+v, want -32002, the base protocol's code for a resource that isn't there", uri, m.Error)
		}
	}
}

// A Library that can't be read is an error, never an empty listing: a host
// that took one for "no skills" would drop every skill it has.
func TestHubSkillsExtUnreadableLibraryIsAnError(t *testing.T) {
	h, f, key := skillsExtSetup(t)
	f.err = errors.New("library.json: unexpected end of JSON input")
	for _, c := range []struct{ method, params string }{
		{"skills/list", `{}`},
		{"skills/get", `{"uri":"skill://deploy/SKILL.md"}`},
		{"resources/list", `{}`},
		{"resources/read", `{"uri":"skill://deploy/SKILL.md"}`},
	} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, c.method, c.params)
		w := hubPostAt(h, HubMCPAll, thereExt, body, key...)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.method, w.Code, w.Body)
		}
		var m skillsExtReply
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if m.Error == nil || m.Error.Code != -32603 || !strings.Contains(m.Error.Message, "couldn't read its Library") {
			t.Errorf("%s: %+v, want a -32603 that names the failed read", c.method, m.Error)
		}
		if b := w.Body.String(); strings.Contains(b, `"skills":[]`) || strings.Contains(b, `"resources":[]`) {
			t.Errorf("%s: an unreadable Library was told as an empty listing: %s", c.method, b)
		}
	}
}

// A caller that isn't given the Library's skills gets none of them through the
// extension: an agent on this computer, or another magpie's router. The
// callers are the tool's own (hubSkillsFor), which
// TestHubSkillsOnlyWithAKeyFromThere lists.
func TestHubSkillsExtOnlyForACallerGivenSkills(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	for _, c := range []struct {
		what, addr string
		hdr        []string
	}{
		// this computer's agents have the skills in their own folders
		{"an agent on this computer", here, nil},
		// a router takes the Library whole (borrow.go), and gets no skills here
		{"another magpie's router", thereExt, []string{RouterHeader, "1", key[0], key[1]}},
	} {
		w := hubPostAt(h, HubMCPAll, c.addr, `{"jsonrpc":"2.0","id":1,"method":"skills/list","params":{}}`, c.hdr...)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.what, w.Code, w.Body)
		}
		var m skillsExtReply
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if m.Error == nil {
			t.Errorf("%s was given skills/list: %+v", c.what, m.Result.Skills)
		}
		if strings.Contains(w.Body.String(), "skill://") {
			t.Errorf("%s: a skill URI went out: %s", c.what, w.Body)
		}
	}
}

// The listing is kept while the Library's folders are as they are, and built
// again the moment one of them changes. What ttlMs says is how long a host MAY
// cache a listing, never that this server may answer with one older than the
// folders: a host reads a file under the entry it holds, so the digest a
// listing carries has to be the file's as it is now.
func TestHubSkillsExtListingFollowsTheLibrary(t *testing.T) {
	h, f, key := skillsExtSetup(t)
	before := entryNamed(t, skillsExtList(t, h, "", key...), "deploy")
	reads := f.reading()
	again := entryNamed(t, skillsExtList(t, h, "", key...), "deploy")
	if !slices.Equal(again.Resources, before.Resources) {
		t.Errorf("the listing changed while nothing did: %+v", again.Resources)
	}
	if n := f.reading() - reads; n != 0 {
		t.Errorf("the second listing read every skill's files again: %d reads", n)
	}
	if f.listing() < 2 {
		t.Errorf("the second listing didn't ask for the Library's fingerprint: %d asks", f.listing())
	}

	// a file changes behind the listing: the next one carries its digest at
	// once, where a listing rebuilt on a timer would carry the old one for up
	// to hubSkillsExtTTLMs
	f.skillsHub.files["deploy"].Files["known.txt"] = []byte("hello again\n")
	changed := entryNamed(t, skillsExtList(t, h, "", key...), "deploy")
	if slices.Equal(changed.Resources, before.Resources) {
		t.Errorf("the listing still carries the digest of the bytes that were: %+v", changed.Resources)
	}
	var known hubSkillsExtResource
	for _, r := range changed.Resources {
		if strings.HasSuffix(r.URI, "/known.txt") {
			known = r
		}
	}
	want := "sha256:" + sha256Hex([]byte("hello again\n"))
	if known.Digest != want || known.Size != len("hello again\n") {
		t.Errorf("known.txt = %+v, want %s", known, want)
	}
	// the read under that listing gives its bytes
	if m := skillsExtRead(t, h, "skill://deploy/known.txt", key...); m.Error != nil || m.Result.Contents[0].Text != "hello again\n" {
		t.Errorf("a read after the file changed: %+v %+v", m.Error, m.Result.Contents)
	}
	// skills/get answers with the same entry, and is how a host refreshes one
	m := skillsExtCall(t, h, "", "skills/get", `{"uri":"skill://deploy/SKILL.md"}`, key...)
	if m.Error != nil {
		t.Fatalf("skills/get: %+v", m.Error)
	}
	if !slices.ContainsFunc(m.Result.Skill.Resources, func(r hubSkillsExtResource) bool { return r == known }) {
		t.Errorf("skills/get's entry = %+v, the listing's for known.txt = %+v", m.Result.Skill.Resources, known)
	}
}

// A server answers resources/read with a resource's current bytes. Verifying
// them against the digest an entry carries is the host's MUST (SEP-2640,
// Integrity and verification), and a mismatch is where recovery starts: the host
// calls skills/get for the entry as it is now. A read that refused would say the
// resource isn't there when it is, and would leave the host no bytes to check —
// so no way to reach that recovery. The folder's print is pinned here, so the
// change below is one no walk of its times and sizes could show.
func TestHubSkillsExtReadGivesTheBytesItHas(t *testing.T) {
	h, f, key := skillsExtSetup(t)
	f.pin("deploy", "the folder as it was")
	if m := skillsExtRead(t, h, "skill://deploy/known.txt", key...); m.Error != nil || m.Result.Contents[0].Text != "hello\n" {
		t.Fatalf("a read of the file as it is listed: %+v %+v", m.Error, m.Result.Contents)
	}
	f.skillsHub.files["deploy"].Files["known.txt"] = []byte("HELLO\n") // the same length
	m := skillsExtRead(t, h, "skill://deploy/known.txt", key...)
	if m.Error != nil {
		t.Fatalf("a read after the file changed: %+v, want the bytes it has now", m.Error)
	}
	if len(m.Result.Contents) != 1 || m.Result.Contents[0].Text != "HELLO\n" {
		t.Fatalf("a read after the file changed = %+v, want the bytes it has now", m.Result.Contents)
	}
	// the entry the host would now verify against is the one skills/get gives
	g := skillsExtCall(t, h, "", "skills/get", `{"uri":"skill://deploy/SKILL.md"}`, key...)
	if g.Error != nil {
		t.Fatalf("skills/get: %+v", g.Error)
	}
	var known hubSkillsExtResource
	for _, r := range g.Result.Skill.Resources {
		if strings.HasSuffix(r.URI, "/known.txt") {
			known = r
		}
	}
	if want := "sha256:" + sha256Hex([]byte("HELLO\n")); known.Digest != want {
		t.Errorf("skills/get's known.txt = %+v, want %s", known, want)
	}
}

// A folder no walk can read has an unknown fingerprint, and an unknown one is
// never the one a snapshot was built from: the listing is built again rather
// than answered from bytes nothing vouches for. Two listings are what tell the
// two apart — one that took "" for a value of its own would find the same ""
// on the second and keep the snapshot, which is the reading this test refuses.
func TestHubSkillsExtUnknownPrintIsNotAKeptListing(t *testing.T) {
	h, f, key := skillsExtSetup(t)
	skillsExtList(t, h, "", key...) // a snapshot built from known fingerprints
	reads := f.reading()
	// the same fingerprints again: the next listing reads no file of any skill
	skillsExtList(t, h, "", key...)
	if got := f.reading(); got != reads {
		t.Fatalf("a listing of an unchanged Library read %d skill(s), want none", got-reads)
	}
	// a skill's folder can no longer be walked: its fingerprint is unknown
	f.pin("deploy", "")
	reads = f.reading()
	skillsExtList(t, h, "", key...)
	if f.reading() == reads {
		t.Fatalf("a listing of a Library whose fingerprint is unknown was answered from the snapshot")
	}
	// and still unknown: the second listing must not settle on it either
	reads = f.reading()
	skillsExtList(t, h, "", key...)
	if got := f.reading(); got == reads {
		t.Errorf("an unknown fingerprint was taken for the snapshot's, so the listing was kept: %d skill(s) read", got-reads)
	}
}

// skills/list and skills/get carry the list-caching attributes the extension
// requires: ttlMs, a hint of at least 0, and cacheScope "private" — what a
// listing holds is what this caller is given, so no shared cache may answer
// another caller from one.
func TestHubSkillsExtCachingAttributes(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	for _, c := range []struct {
		what, method, params string
	}{
		{"skills/list", "skills/list", `{}`},
		{"skills/get", "skills/get", `{"uri":"skill://deploy/SKILL.md"}`},
	} {
		m := skillsExtCall(t, h, "", c.method, c.params, key...)
		if m.Error != nil {
			t.Fatalf("%s: %+v", c.what, m.Error)
		}
		if m.Result.TTLMs == nil {
			t.Errorf("%s carries no ttlMs", c.what)
		} else if *m.Result.TTLMs < 0 {
			t.Errorf("%s: ttlMs = %d, want a non-negative integer", c.what, *m.Result.TTLMs)
		}
		if m.Result.CacheScope != "private" {
			t.Errorf("%s: cacheScope = %q, want private: the listing is the caller's, not everyone's", c.what, m.Result.CacheScope)
		}
	}
}

// skills/list pages by skill: a skill's resources are listed with it and never
// split across pages, and the pages together are every skill once, in order.
func TestHubSkillsExtListPagesBySkill(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	want := hubSkillsExtSkillsPerPage + 8
	var names []string
	pages := 0
	m := skillsExtCall(t, h, "bulk", "skills/list", `{}`, key...)
	for {
		if m.Error != nil {
			t.Fatalf("page %d: %+v", pages+1, m.Error)
		}
		pages++
		if pages > 4 {
			t.Fatalf("the listing didn't end: %d pages", pages)
		}
		if got := min(hubSkillsExtSkillsPerPage, want-len(names)); len(m.Result.Skills) != got {
			t.Errorf("page %d carried %d skills, want %d", pages, len(m.Result.Skills), got)
		}
		for _, e := range m.Result.Skills {
			name, _ := e.Frontmatter["name"].(string)
			if slices.Contains(names, name) {
				t.Errorf("%s was served twice", name)
			}
			names = append(names, name)
			if len(e.Resources) == 0 {
				t.Errorf("%s came without the resources of its entry", name)
			}
		}
		if m.Result.NextCursor == "" {
			break
		}
		m = skillsExtCall(t, h, "bulk", "skills/list", fmt.Sprintf(`{"cursor":%q}`, m.Result.NextCursor), key...)
	}
	if len(names) != want {
		t.Errorf("the pages together served %d skills, want %d", len(names), want)
	}
	if !slices.IsSorted(names) {
		t.Errorf("the skills came out of order: %v", names)
	}
}

// resources/list pages by URI the same way, and its pages are every file once.
func TestHubSkillsExtResourcesListPagesByURI(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	want := hubSkillsExtSkillsPerPage + 8 + hubSkillsExtResourcesPerPage + 44
	var uris []string
	pages := 0
	m := skillsExtCall(t, h, "bulk", "resources/list", `{}`, key...)
	for {
		if m.Error != nil {
			t.Fatalf("page %d: %+v", pages+1, m.Error)
		}
		pages++
		if pages > 4 {
			t.Fatalf("the listing didn't end: %d pages", pages)
		}
		if got := min(hubSkillsExtResourcesPerPage, want-len(uris)); len(m.Result.Resources) != got {
			t.Errorf("page %d carried %d resources, want %d", pages, len(m.Result.Resources), got)
		}
		for _, r := range m.Result.Resources {
			if slices.Contains(uris, r.URI) {
				t.Errorf("%s was listed twice", r.URI)
			}
			uris = append(uris, r.URI)
		}
		if m.Result.NextCursor == "" {
			break
		}
		m = skillsExtCall(t, h, "bulk", "resources/list", fmt.Sprintf(`{"cursor":%q}`, m.Result.NextCursor), key...)
	}
	if len(uris) != want {
		t.Errorf("the pages together listed %d resources, want %d", len(uris), want)
	}
	if !slices.IsSorted(uris) {
		t.Errorf("the resources came out of order")
	}
}

// A cursor this server didn't write is -32602, never a first page: a host that
// passed one on would start over without knowing it.
func TestHubSkillsExtBadCursor(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	nothing := base64.RawURLEncoding.EncodeToString([]byte("skill://nowhere/SKILL.md"))
	for _, c := range []struct {
		what, method, params string
	}{
		{"not base64", "skills/list", `{"cursor":"%%%"}`},
		{"a cursor that names nothing", "skills/list", fmt.Sprintf(`{"cursor":%q}`, nothing)},
		{"a skills cursor on resources/list", "resources/list", fmt.Sprintf(`{"cursor":%q}`, nothing)},
		{"params that aren't an object", "skills/list", `[]`},
	} {
		if m := skillsExtCall(t, h, "", c.method, c.params, key...); m.Error == nil || m.Error.Code != -32602 {
			t.Errorf("%s: %+v, want -32602", c.what, m.Error)
		}
	}
}

// A skill the Library gives without one of its files (RemoteSkillFiles.Left:
// too big to give, or a file that couldn't be read) is served by no part of the
// extension, rather than with an entry whose resources leave that file out: an
// entry must list every file of its skill (SEP-2640), and a host can't tell a
// missing file from one the skill never had. get_skill still gives the skill
// and its other files, and says the file isn't given.
func TestHubSkillsExtAFileLeftOutKeepsTheSkillOut(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	for _, e := range skillsExtList(t, h, "", key...).Result.Skills {
		if e.URI == "skill://partial/SKILL.md" {
			t.Fatalf("a skill with a file left out was listed: %+v", e)
		}
	}
	if m := skillsExtCall(t, h, "", "skills/get", `{"uri":"skill://partial/SKILL.md"}`, key...); m.Error == nil || m.Error.Code != -32602 {
		t.Errorf("skills/get on it: %+v", m.Error)
	}
	if m := skillsExtRead(t, h, "skill://partial/SKILL.md", key...); m.Error == nil || m.Error.Code != -32002 {
		t.Errorf("resources/read on it: %+v", m.Error)
	}
	m := readHubSkills(t, hubPostAt(h, HubMCPAll, thereExt, toolsCall(hubSkillTool, `{"name":"partial","file":"model.bin"}`), key...))
	if !m.Result.IsError || !strings.Contains(m.text(), "isn't given here: it is too big, or it couldn't be read") {
		t.Errorf("get_skill on the file left out: %+v", m)
	}
	// the skill's SKILL.md is still given, and the file it has without one
	if m := readHubSkills(t, hubPostAt(h, HubMCPAll, thereExt, toolsCall(hubSkillTool, `{"name":"partial"}`), key...)); m.Result.IsError || !strings.Contains(m.text(), "Not given: model.bin") {
		t.Errorf("get_skill on the skill: %+v", m)
	}
}

// skills/get refreshes one skill's entry "without re-enumerating the catalog"
// (SEP-2640): it reads that skill and no other, where building the listing reads
// every file of every skill.
func TestHubSkillsExtGetReadsOnlyItsOwnSkill(t *testing.T) {
	h, f, key := skillsExtSetup(t)
	if m := skillsExtList(t, h, "", key...); m.Error != nil {
		t.Fatalf("skills/list: %+v", m.Error)
	}
	// two skills change, so a listing built from the fingerprint would read both
	f.skillsHub.files["deploy"].Files["known.txt"] = []byte("hello again\n")
	f.skillsHub.files["release-notes"].Files["SKILL.md"] = []byte(notesSkillMD + "More.\n")
	reads := f.reading()
	m := skillsExtCall(t, h, "", "skills/get", `{"uri":"skill://deploy/SKILL.md"}`, key...)
	if m.Error != nil {
		t.Fatalf("skills/get: %+v", m.Error)
	}
	if n := f.reading() - reads; n != 1 {
		t.Errorf("skills/get read %d skills' files, want 1: it refreshes one skill and never enumerates the catalog", n)
	}
	// and the entry it answered is the Library's as it is now
	var known hubSkillsExtResource
	for _, r := range m.Result.Skill.Resources {
		if strings.HasSuffix(r.URI, "/known.txt") {
			known = r
		}
	}
	if want := "sha256:" + sha256Hex([]byte("hello again\n")); known.Digest != want {
		t.Errorf("known.txt = %+v, want %s", known, want)
	}
}

// A name with consecutive hyphens is one the Agent Skills specification doesn't
// allow, so no entry may carry it: the skill is left out of the listing and of
// the reads, while get_skill still gives it.
func TestHubSkillsExtNameWithConsecutiveHyphensIsNotServed(t *testing.T) {
	h, _, key := skillsExtSetup(t)
	for _, e := range skillsExtList(t, h, "", key...).Result.Skills {
		if e.URI == "skill://my--skill/SKILL.md" {
			t.Fatalf("a skill whose name has consecutive hyphens was listed: %+v", e)
		}
	}
	if m := skillsExtCall(t, h, "", "skills/get", `{"uri":"skill://my--skill/SKILL.md"}`, key...); m.Error == nil || m.Error.Code != -32602 {
		t.Errorf("skills/get on it: %+v, want -32602", m.Error)
	}
	if m := skillsExtRead(t, h, "skill://my--skill/SKILL.md", key...); m.Error == nil || m.Error.Code != -32002 {
		t.Errorf("resources/read on it: %+v, want -32002", m.Error)
	}
	// get_skill still gives it: the extension is the narrower surface
	if m := readHubSkills(t, hubPostAt(h, HubMCPAll, thereExt, toolsCall(hubSkillTool, `{"name":"my--skill"}`), key...)); m.Result.IsError {
		t.Errorf("get_skill no longer gives it: %+v", m)
	}
}
