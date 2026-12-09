package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// The MCP skills extension (SEP-2640) for the hub: a standard way to serve
// the Library's skills, alongside the get_skill tool that serves them to an
// agent on another computer (hub_skills.go). A host that knows the extension
// reads the skills the router gives it with skills/list, one at a time with
// skills/get, and their files with resources/read at skill://<name>/<path>,
// verifying each file against the digest its entry carries (a host's MUST: the
// server answers with the bytes the file has now).
//
// It serves a subset of what get_skill does, because an entry has to be
// exactly what the SKILL.md and its folder are, and a host refuses any that
// differ: a skill whose front matter can't be given as it was written
// (library.parseFront), whose name isn't one a skill may have or isn't the
// name the Library gives it, whose files the Library leaves some of out, or
// that is over the extension's two limits is left out of the listing and the
// reads, and said so in the log. get_skill is unchanged and still gives every
// skill, so a skill the extension leaves out is not lost to an agent — only
// absent from this standard surface.
//
// The extension's capabilities declare no directoryRead: an entry's resources
// array already lists every file of its skill, so a host has no need to ask
// what a folder holds, and declaring it would commit magpie to answering
// resources/directory/read as the extension requires.

// hubSkillsExtension is the extension's name in a server's capabilities.
const hubSkillsExtension = "io.modelcontextprotocol/skills"

// hubSkillURI is where a skill's files are addressed: skill://<name>/<path>.
const hubSkillURI = "skill://"

// hubSkillsExtMaxFiles and hubSkillsExtMaxBytes are the extension's two
// per-skill limits: at most 512 entries, and at most 16 MiB of files. Neither
// a host nor magpie must go past them, so a skill over either is not served.
const (
	hubSkillsExtMaxFiles = 512
	hubSkillsExtMaxBytes = 16 << 20
)

// hubSkillsExtTTLMs is how long a host MAY take a listing or an entry it was
// given as fresh: the extension's ttlMs, analogous to HTTP Cache-Control's
// max-age (SEP-2640, Enumeration via skills/list). It is a hint to the host,
// never this server's own freshness: a listing is built again the moment a
// skill's folder changes, not when 30s are up (hubSkillsExtListing).
const hubSkillsExtTTLMs = 30_000

// hubSkillsExtCacheScope is "private": a listing holds what this caller is
// given — skills/list gives an agent only the skills its Library gives it, and
// skills/get judges the same way — so no shared cache or proxy may answer
// another caller from one. "public" would let one agent's skills be served to
// another; the extension means HTTP Cache-Control's scopes by these two values.
const hubSkillsExtCacheScope = "private"

// hubSkillsExtSkillsPerPage and hubSkillsExtResourcesPerPage are how many
// entries a page of the extension's lists carries. A skill is the unit of
// skills/list's pagination, not its files: an entry's resources set is never
// split across pages (SEP-2640, Enumeration via skills/list).
const (
	hubSkillsExtSkillsPerPage    = 32
	hubSkillsExtResourcesPerPage = 256
)

// hubSkillsExtAgents is how many agents' listings are kept: an agent's id
// carries its project's key (HubProjectSep), so they would otherwise pile up
// for as long as magpie runs.
const hubSkillsExtAgents = 64

// hubSkillsExtEntry is a skill as skills/list and skills/get give it: the
// resource URI of its SKILL.md, its front matter as its author wrote it, and
// every file of its folder with the digest and size of its bytes.
type hubSkillsExtEntry struct {
	URI         string                 `json:"uri"`
	Frontmatter map[string]any         `json:"frontmatter"`
	Resources   []hubSkillsExtResource `json:"resources"`
}

// hubSkillsExtResource is one file of a skill, as its entry lists it.
type hubSkillsExtResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

// hubSkillsExtFile is where a file the extension serves is: the skill it is
// in, its path there, and its type. The bytes are read again on each
// resources/read, so that a read is of the file as it is now: the digest in the
// listing is what a host checks them against (SEP-2640, Integrity and
// verification), never something this server refuses bytes over.
type hubSkillsExtFile struct {
	skill, path, mime string
	size              int
}

// hubSkillsExtServed is a skill as the extension serves it: the entry it is
// listed and fetched by, its files by URI, and their bytes by path.
type hubSkillsExtServed struct {
	entry hubSkillsExtEntry
	files map[string]hubSkillsExtFile
	bytes map[string][]byte
}

// hubSkillsExtMemo is the snapshot of the Library each agent was last served,
// with the fingerprint it was built from.
type hubSkillsExtMemo struct {
	mu      sync.Mutex
	byAgent map[string]*hubSkillsExtKept
}

// hubSkillsExtKept is a snapshot of what the extension serves an agent: the
// entries and files as they were when print was the Library's fingerprint.
//
// It is not timed. The snapshot is used while the fingerprint is the same and
// built again when it isn't, so a skill that changes is in the very next
// listing: the digest a host holds has to stop matching as soon as the bytes
// change, or a content-bound approval would outlive the content it was given
// for (SEP-2640, Integrity and verification). A TTL that silently rebuilt
// would do exactly that, which is why there is none.
type hubSkillsExtKept struct {
	print   string
	entries []hubSkillsExtEntry
	files   map[string]hubSkillsExtFile
	why     map[string]string // skill name -> why it isn't served
}

var hubSkillsExtListed = hubSkillsExtMemo{}

// hubSkillsExtForget drops every snapshot: a test gives its Library its own
// skills, and a snapshot outlives the test that made it.
func hubSkillsExtForget() {
	hubSkillsExtListed.mu.Lock()
	hubSkillsExtListed.byAgent = nil
	hubSkillsExtListed.mu.Unlock()
}

// hubSkillsExtListing is what the extension serves agent: each skill's entry,
// every file of them it serves by URI, and why a skill it leaves out isn't
// served. The snapshot is used while the Library's fingerprint is the one it
// was built from, and built now when it isn't, so a poll that finds nothing
// changed reads no file of any skill.
func hubSkillsExtListing(agent string) ([]hubSkillsExtEntry, map[string]hubSkillsExtFile, map[string]string, error) {
	h := hubRemoteSkills()
	ks, err := h.RemoteSkills(agent)
	if err != nil {
		return nil, nil, nil, err
	}
	// the fingerprint is taken before the files are read: a change made while
	// they are read must show up on the next call, never be kept as the state
	// this snapshot describes
	print := hubSkillsExtPrint(ks)
	hubSkillsExtListed.mu.Lock()
	if kept := hubSkillsExtListed.byAgent[agent]; kept != nil && print != "" && kept.print == print {
		entries, files, why := kept.entries, kept.files, kept.why
		hubSkillsExtListed.mu.Unlock()
		return entries, files, why, nil
	}
	hubSkillsExtListed.mu.Unlock()
	// the Library is read outside the lock: a build reads every file of every
	// skill, and nothing waits on the memo for it
	entries, files, why, err := hubSkillsExtBuild(agent, ks)
	if err != nil {
		return nil, nil, nil, err
	}
	hubSkillsExtListed.mu.Lock()
	if hubSkillsExtListed.byAgent == nil || len(hubSkillsExtListed.byAgent) >= hubSkillsExtAgents {
		hubSkillsExtListed.byAgent = map[string]*hubSkillsExtKept{}
	}
	hubSkillsExtListed.byAgent[agent] = &hubSkillsExtKept{print: print, entries: entries, files: files, why: why}
	hubSkillsExtListed.mu.Unlock()
	return entries, files, why, nil
}

// hubSkillsExtPrint is a fingerprint of the skills ks: each one's name with the
// Library's print of its folder. A folder the Library couldn't walk prints "",
// and no fingerprint is taken from a set holding one: an unknown is never
// counted as unchanged, so the listing is built again (library.skillPrint).
func hubSkillsExtPrint(ks []RemoteSkill) string {
	prints := make([]string, 0, len(ks))
	for _, k := range ks {
		if k.Print == "" {
			return ""
		}
		prints = append(prints, k.Name+"\x00"+k.Print)
	}
	slices.Sort(prints)
	h := sha256.New()
	for _, p := range prints {
		fmt.Fprintf(h, "%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// hubSkillsExtBuild reads the Library for what the extension serves agent, ks
// being the skills it gives it. An error is a Library that couldn't be read,
// never a Library with no skills.
func hubSkillsExtBuild(agent string, ks []RemoteSkill) ([]hubSkillsExtEntry, map[string]hubSkillsExtFile, map[string]string, error) {
	entries := make([]hubSkillsExtEntry, 0, len(ks))
	files := make(map[string]hubSkillsExtFile)
	why := make(map[string]string)
	var left []string
	for _, k := range ks {
		s, not, err := hubSkillsExtSkill(agent, k.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		if not != "" {
			why[k.Name] = not
			left = append(left, k.Name+": "+not)
			continue
		}
		entries = append(entries, s.entry)
		maps.Copy(files, s.files)
	}
	// by URI: a page's cursor names the entry it ended on, which needs an
	// order this listing promises, not whatever one the Library returned
	slices.SortFunc(entries, func(a, b hubSkillsExtEntry) int { return strings.Compare(a.URI, b.URI) })
	if len(left) > 0 {
		say := strings.Join(left[:min(5, len(left))], "; ")
		if len(left) > 5 {
			say += fmt.Sprintf("; and %d more", len(left)-5)
		}
		log.Printf("skills/list: %d of %d skills aren't served over the MCP skills extension, get_skill still gives them: %s", len(left), len(ks), say)
	}
	return entries, files, why, nil
}

// hubSkillsExtSkill is the skill called name as the extension serves it, why
// it doesn't when it doesn't, and an error only for a Library that couldn't
// be read: a skill that isn't given, or isn't one the extension may serve, is
// why and no error.
func hubSkillsExtSkill(agent, name string) (hubSkillsExtServed, string, error) {
	h := hubRemoteSkills()
	k, fs, found := h.RemoteSkill(agent, name)
	if !found {
		// RemoteSkill answers false both for a skill this agent isn't given
		// and for a Library it couldn't read: the listing of them says which,
		// so a failed read is never told as a skill that isn't there
		if _, err := h.RemoteSkills(agent); err != nil {
			return hubSkillsExtServed{}, "", err
		}
		return hubSkillsExtServed{}, "no skill called " + name + " is given to this agent", nil
	}
	if _, ok := fs.Files["SKILL.md"]; !ok {
		return hubSkillsExtServed{}, "its SKILL.md couldn't be read", nil
	}
	front := k.Frontmatter
	if front == nil {
		return hubSkillsExtServed{}, "its SKILL.md's front matter can't be given as it was written", nil
	}
	declared, _ := front["name"].(string)
	if declared != name {
		return hubSkillsExtServed{}, fmt.Sprintf("its SKILL.md names it %q, not %q, and a skill's URI ends in its name", declared, name), nil
	}
	if !hubSkillsExtNameOK(declared) {
		return hubSkillsExtServed{}, "its name isn't one a skill may have: 64 at most of lowercase letters, digits and hyphens, no hyphen at either end and none in a row", nil
	}
	if desc, _ := front["description"].(string); strings.TrimSpace(desc) == "" {
		return hubSkillsExtServed{}, "its SKILL.md says no description, and a skill has one", nil
	}
	if len(fs.Left) > 0 {
		return hubSkillsExtServed{}, "the Library gives it without " + strings.Join(fs.Left, ", ") + ", and an entry lists every file", nil
	}
	if len(fs.Files) > hubSkillsExtMaxFiles {
		return hubSkillsExtServed{}, fmt.Sprintf("it has %d files, more than the %d a host must take", len(fs.Files), hubSkillsExtMaxFiles), nil
	}
	// int64: a skill's files could add up past what an int holds on a 32-bit
	// build, and the limit has to hold there too
	total := int64(0)
	for _, b := range fs.Files {
		total += int64(len(b))
	}
	if total > hubSkillsExtMaxBytes {
		return hubSkillsExtServed{}, fmt.Sprintf("its files come to %d bytes, more than the %d a host must take", total, int64(hubSkillsExtMaxBytes)), nil
	}
	out := hubSkillsExtServed{
		entry: hubSkillsExtEntry{
			URI:         hubSkillFileURI(name, "SKILL.md"),
			Frontmatter: front,
			Resources:   make([]hubSkillsExtResource, 0, len(fs.Files)),
		},
		files: make(map[string]hubSkillsExtFile, len(fs.Files)),
		bytes: fs.Files,
	}
	// SKILL.md first, then the rest by path: the same listing every time
	paths := append([]string{"SKILL.md"}, slices.DeleteFunc(slices.Sorted(maps.Keys(fs.Files)), func(p string) bool { return p == "SKILL.md" })...)
	for _, p := range paths {
		b := fs.Files[p]
		uri := hubSkillFileURI(name, p)
		digest := hubSkillDigest(b)
		out.entry.Resources = append(out.entry.Resources, hubSkillsExtResource{URI: uri, Digest: digest, Size: len(b)})
		out.files[uri] = hubSkillsExtFile{skill: name, path: p, mime: hubSkillMIME(p), size: len(b)}
	}
	return out, "", nil
}

// hubSkillsExtNameOK is whether n is a name the Agent Skills specification
// allows, and so one a skill's resource URI may end in: 1 to 64 of lowercase
// letters, digits and hyphens, not with a hyphen at either end and none in a row.
// The last is the specification's fifth rule ("Must not contain consecutive
// hyphens (--)"), and a skill whose name breaks it is not served: an entry
// carries the name, so serving it would put in an entry a name the extension's
// own Skill Format forbids.
func hubSkillsExtNameOK(n string) bool {
	if n == "" || len(n) > 64 || n[0] == '-' || n[len(n)-1] == '-' || strings.Contains(n, "--") {
		return false
	}
	for i := 0; i < len(n); i++ {
		if c := n[i]; c != '-' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// hubSkillFileURI is where a skill's file is: skill://<name>/<path>, each
// segment of the path escaped as a URI's is.
func hubSkillFileURI(name, file string) string {
	return hubSkillURI + name + "/" + hubSkillEscaped(file)
}

// hubSkillDirURI is where a skill's directory is: skill://<name> for its root,
// and skill://<name>/<path> under it, with no trailing slash (SEP-2640,
// Directory resources).
func hubSkillDirURI(name, dir string) string {
	if dir == "" {
		return hubSkillURI + name
	}
	return hubSkillURI + name + "/" + hubSkillEscaped(dir)
}

// hubSkillEscaped is a path inside a skill as a URI's: each segment escaped as
// a URI's is, the separators kept.
func hubSkillEscaped(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// hubSkillLocate is the skill and the file in it that uri names, with uri as
// this server writes it, so a host that sends back an escaping of its own is
// understood. A file is inside its skill's folder: no step up or out.
func hubSkillLocate(uri string) (name, file, canonical string, ok bool) {
	rest, ok := strings.CutPrefix(uri, hubSkillURI)
	if !ok {
		return "", "", "", false
	}
	name, escaped, ok := strings.Cut(rest, "/")
	if !ok || name == "" || escaped == "" {
		return "", "", "", false
	}
	segs := strings.Split(escaped, "/")
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || d == "." || d == ".." || strings.ContainsAny(d, "/\\") {
			return "", "", "", false
		}
		out = append(out, d)
	}
	file = strings.Join(out, "/")
	return name, file, hubSkillFileURI(name, file), true
}

// hubSkillDigest is a file's digest as the extension writes one: the bytes'
// SHA-256, sha256: and 64 lowercase hex digits.
func hubSkillDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// hubSkillMIME is a file's type, by its extension: markdown for a skill's
// prose, a plain type for the rest of what a skill holds, and
// application/octet-stream for anything else, so a host doesn't take bytes
// for text.
func hubSkillMIME(file string) string {
	switch strings.ToLower(path.Ext(file)) {
	case ".md", ".markdown":
		return "text/markdown"
	case ".txt":
		return "text/plain"
	case ".csv":
		return "text/csv"
	case ".html", ".htm":
		return "text/html"
	case ".css":
		return "text/css"
	case ".js", ".mjs", ".cjs":
		return "text/javascript"
	case ".py":
		return "text/x-python"
	case ".sh":
		return "text/x-shellscript"
	case ".json":
		return "application/json"
	case ".yaml", ".yml":
		return "application/yaml"
	case ".toml":
		return "application/toml"
	case ".sql":
		return "application/sql"
	case ".xml":
		return "application/xml"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".zip":
		return "application/zip"
	}
	return "application/octet-stream"
}

// hubSkillText is whether a file of the type mt is served as its text.
func hubSkillText(mt string) bool {
	return strings.HasPrefix(mt, "text/") || mt == "application/json" || mt == "application/yaml" ||
		mt == "application/toml" || mt == "application/sql" || mt == "application/xml" || mt == "image/svg+xml"
}

// hubSkillsExtGive is the error a call of the extension gets when this caller
// isn't given the Library's skills — the same callers get_skill gives them to
// (hubSkillsFor) — and nil when it is. The code is -32603, a server error, as
// a refusal has no code of its own in JSON-RPC: -32601 would say the method
// doesn't exist, and an empty listing would say there are no skills, which the
// extension's own rule is that a host must not read into one.
func hubSkillsExtGive(r *http.Request, method string) map[string]any {
	give, why := hubSkillsFor(r)
	if give {
		return nil
	}
	if why == "" {
		why = "this caller isn't given the skills in magpie's Library: an agent on this computer has them in its own folder, and another computer's request needs magpie shared on the local network and its gateway key"
	}
	return map[string]any{"code": -32603, "message": method + ": " + why}
}

// hubSkillsExtPage is one page of items, which are in key order, and the
// cursor of the page after. The cursor names the last item of the page before,
// and the next page starts after it: asking twice for the same page gives the
// same items, and none is listed twice.
//
// A cursor this server didn't write is an error, never a first page: a host
// that passed one on would start over without knowing it. So is one whose item
// is gone — the listing changed under the host, which restarts the pages rather
// than being given a page it can't place.
func hubSkillsExtPage[T any](items []T, key func(T) string, cursor string, size int) ([]T, string, error) {
	from := 0
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || !utf8.Valid(raw) {
			return nil, "", fmt.Errorf("%q is not a cursor this server gave out", cursor)
		}
		i, found := slices.BinarySearchFunc(items, string(raw), func(it T, k string) int { return strings.Compare(key(it), k) })
		if !found {
			return nil, "", fmt.Errorf("the cursor names %q, which this server doesn't list", raw)
		}
		from = i + 1
	}
	end := min(from+size, len(items))
	page := items[from:end]
	next := ""
	if end < len(items) {
		next = base64.RawURLEncoding.EncodeToString([]byte(key(items[end-1])))
	}
	return page, next, nil
}

// hubSkillsExtList answers skills/list: one page of the skills the extension
// serves this caller, each with its files' digests, and the cursor of the next
// page when there is one. A skill is what a page holds whole: its resources are
// listed with it, never spread over pages. A Library that can't be read is an
// error, never an empty listing.
func hubSkillsExtList(r *http.Request, agent string, params json.RawMessage) (any, map[string]any) {
	if e := hubSkillsExtGive(r, "skills/list"); e != nil {
		return nil, e
	}
	var p struct {
		Cursor string `json:"cursor"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, map[string]any{"code": -32602, "message": `skills/list takes {"cursor": "<the nextCursor of the page before>"}: ` + err.Error()}
		}
	}
	entries, _, _, err := hubSkillsExtListing(agent)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "skills/list: magpie couldn't read its Library: " + err.Error()}
	}
	page, next, err := hubSkillsExtPage(entries, func(e hubSkillsExtEntry) string { return e.URI }, p.Cursor, hubSkillsExtSkillsPerPage)
	if err != nil {
		return nil, map[string]any{"code": -32602, "message": "skills/list: " + err.Error()}
	}
	// resultType is what MCP 2026-07-28's results carry; a client of the
	// versions before it, which the hub answers, treats it as a field it
	// doesn't know. ttlMs and cacheScope are the extension's list-caching
	// attributes (SEP-2640): a hint for the host's cache, not the snapshot's
	// freshness, and "private" because the listing is this caller's.
	out := map[string]any{
		"resultType": "complete",
		"skills":     page,
		"ttlMs":      hubSkillsExtTTLMs,
		"cacheScope": hubSkillsExtCacheScope,
	}
	if next != "" {
		out["nextCursor"] = next
	}
	return out, nil
}

// hubSkillsExtGet answers skills/get for the skill whose SKILL.md is uri: its
// entry, read from the Library now, so this is how a host refreshes one
// skill's digests without listing them again.
func hubSkillsExtGet(r *http.Request, agent string, params json.RawMessage) (any, map[string]any) {
	if e := hubSkillsExtGive(r, "skills/get"); e != nil {
		return nil, e
	}
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, map[string]any{"code": -32602, "message": `skills/get takes {"uri": "skill://<name>/SKILL.md"}: ` + err.Error()}
	}
	name, file, _, ok := hubSkillLocate(p.URI)
	if !ok || file != "SKILL.md" {
		return nil, map[string]any{"code": -32602, "message": "skills/get: " + p.URI + " is not the SKILL.md of a skill; one is skill://<name>/SKILL.md"}
	}
	// the skill and no other is read: skills/get refreshes one entry "without
	// re-enumerating the catalog" (SEP-2640, Retrieval via skills/get), and the
	// listing call that stood here built the whole of it whenever any skill
	// changed — every file of every skill read to answer for one. Nothing needs
	// writing back either: a read is of the Library as it is now, not of the
	// snapshot (hubSkillsExtResourcesRead)
	s, why, err := hubSkillsExtSkill(agent, name)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "skills/get: magpie couldn't read its Library: " + err.Error()}
	}
	if why != "" {
		// -32602 is the extension's own code for a URI that names no skill
		// the server serves
		return nil, map[string]any{"code": -32602, "message": "skills/get: " + p.URI + " is no skill this router serves over the extension: " + why + "; get_skill still gives it"}
	}
	return map[string]any{
		"resultType": "complete",
		"skill":      s.entry,
		"ttlMs":      hubSkillsExtTTLMs,
		"cacheScope": hubSkillsExtCacheScope,
	}, nil
}

// hubSkillsExtResourcesList answers resources/list: one page of the files of
// the skills the extension serves this caller, by URI, the same files
// skills/list digests.
func hubSkillsExtResourcesList(r *http.Request, agent string, params json.RawMessage) (any, map[string]any) {
	if e := hubSkillsExtGive(r, "resources/list"); e != nil {
		return nil, e
	}
	var p struct {
		Cursor string `json:"cursor"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, map[string]any{"code": -32602, "message": `resources/list takes {"cursor": "<the nextCursor of the page before>"}: ` + err.Error()}
		}
	}
	_, files, _, err := hubSkillsExtListing(agent)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "resources/list: magpie couldn't read its Library: " + err.Error()}
	}
	page, next, err := hubSkillsExtPage(slices.Sorted(maps.Keys(files)), func(uri string) string { return uri }, p.Cursor, hubSkillsExtResourcesPerPage)
	if err != nil {
		return nil, map[string]any{"code": -32602, "message": "resources/list: " + err.Error()}
	}
	out := make([]map[string]any, 0, len(page))
	for _, uri := range page {
		f := files[uri]
		out = append(out, map[string]any{"uri": uri, "name": path.Base(f.path), "mimeType": f.mime, "size": f.size})
	}
	res := map[string]any{
		"resources": out,
		// required on a 2026-07-28 result (SEP-2549 caching attributes; the
		// base protocol's ListResourcesResult carries both from that
		// revision on): what this caller is given, so no shared cache may
		// answer another caller from it
		"ttlMs":      hubSkillsExtTTLMs,
		"cacheScope": hubSkillsExtCacheScope,
	}
	if next != "" {
		res["nextCursor"] = next
	}
	return res, nil
}

// hubSkillsExtResourcesRead answers resources/read for one file of a skill with
// the bytes it has now.
//
// It doesn't verify them against the digest its entry carries: that check is the
// host's MUST — "When a host retrieves a file listed in a skill's resources, it
// MUST verify the content against that entry's digest" (SEP-2640, Integrity and
// verification) — and a mismatch is where recovery starts, a host calling
// skills/get for the entry as it is now. A read that refused would be saying the
// resource isn't there when it is, and would leave the host no bytes to check
// and so no path to that recovery. Nothing here touches the snapshot either: a
// read is of the Library as it is now, never of a listing, which is also why a
// file whose bytes moved is not a reason to build the whole listing again.
func hubSkillsExtResourcesRead(r *http.Request, agent string, params json.RawMessage) (any, map[string]any) {
	if e := hubSkillsExtGive(r, "resources/read"); e != nil {
		return nil, e
	}
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, map[string]any{"code": -32602, "message": `resources/read takes {"uri": "skill://<name>/<file>"}: ` + err.Error()}
	}
	name, _, canonical, ok := hubSkillLocate(p.URI)
	if !ok {
		return nil, hubSkillsExtNoResource(r, p.URI, "")
	}
	s, why, err := hubSkillsExtSkill(agent, name)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "resources/read: magpie couldn't read its Library: " + err.Error()}
	}
	f, served := s.files[canonical]
	if why != "" || !served {
		return nil, hubSkillsExtNoResource(r, p.URI, why)
	}
	b, given := s.bytes[f.path]
	if !given {
		// the Library gives the skill without the file now: nothing is served at
		// its URI, which is what the era's not-found code says
		return nil, hubSkillsExtNoResource(r, p.URI, "the Library gives its skill without it")
	}
	c := map[string]any{"uri": canonical, "mimeType": f.mime}
	if hubSkillText(f.mime) && utf8.Valid(b) && !bytes.ContainsRune(b, 0) {
		c["text"] = string(b)
	} else {
		c["blob"] = base64.StdEncoding.EncodeToString(b)
	}
	// a 2026-07-28 result carries ttlMs and cacheScope (SEP-2549). ttlMs is 0
	// because these are the bytes as they are now: a host that kept them past
	// this moment would be holding content its entry's digest can no longer
	// vouch for, which is the one thing this result must not invite
	return map[string]any{
		"contents":   []any{c},
		"ttlMs":      0,
		"cacheScope": hubSkillsExtCacheScope,
	}, nil
}

// hubSkillsExtNoResource is the error for a URI the extension serves nothing
// at, with why when the skill it names isn't served.
//
// The code is the era's. -32002 is what 2025-11-25 and earlier call a resource
// that isn't there; 2026-07-28 replaced it with -32602 and says an
// implementation of that revision MUST NOT emit -32002 (basic/index, error
// codes). So a request carrying that revision is answered -32602 — which is
// what this function's comment has promised since it was written — and a
// legacy one keeps -32002, the code of the revision it speaks.
func hubSkillsExtNoResource(r *http.Request, uri, why string) map[string]any {
	code := -32002
	if modernOf(r) {
		code = -32602
	}
	say := "no resource is served at " + uri
	if why != "" {
		say += ": " + why
	}
	return map[string]any{"code": code, "message": say}
}

// hubSkillsExtDirMIME is the type a directory resource has (SEP-2640, Directory
// resources): the one mark that tells a client a resource is a directory it may
// read with resources/directory/read.
const hubSkillsExtDirMIME = "inode/directory"

// hubSkillsExtChild is one direct child of a directory in a skill: a file with
// its type and size, or a subdirectory, whose size nothing states.
type hubSkillsExtChild struct {
	uri, name, mime string
	size            int
	isDir           bool
}

// hubSkillsExtDirOf is the directory a file's path is in, "" for the skill's
// own root.
func hubSkillsExtDirOf(file string) string {
	if i := strings.LastIndex(file, "/"); i >= 0 {
		return file[:i]
	}
	return ""
}

// hubSkillsExtIsDir is whether dir is a directory of a skill whose files are
// files: the skill's root, or a directory some file of it is under.
func hubSkillsExtIsDir(files map[string]hubSkillsExtFile, dir string) bool {
	if dir == "" {
		return true
	}
	for _, f := range files {
		for d := hubSkillsExtDirOf(f.path); d != ""; d = hubSkillsExtDirOf(d) {
			if d == dir {
				return true
			}
		}
	}
	return false
}

// hubSkillsExtChildren is the direct children of dir in skill name, by URI: the
// files whose path's directory is dir, and the subdirectories a file of the
// skill is under. It is not recursive — a client descends by asking again —
// and a directory is a resource whether or not resources/list lists it
// (SEP-2640, Directory resources).
func hubSkillsExtChildren(name string, files map[string]hubSkillsExtFile, dir string) []hubSkillsExtChild {
	var out []hubSkillsExtChild
	seen := map[string]bool{}
	for uri, f := range files {
		if hubSkillsExtDirOf(f.path) == dir {
			out = append(out, hubSkillsExtChild{uri: uri, name: path.Base(f.path), mime: f.mime, size: f.size})
		}
		for d := hubSkillsExtDirOf(f.path); d != ""; d = hubSkillsExtDirOf(d) {
			if hubSkillsExtDirOf(d) != dir || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, hubSkillsExtChild{uri: hubSkillDirURI(name, d), name: path.Base(d), mime: hubSkillsExtDirMIME, isDir: true})
		}
	}
	slices.SortFunc(out, func(a, b hubSkillsExtChild) int { return strings.Compare(a.uri, b.uri) })
	return out
}

// hubSkillDirLocate is the skill and the directory in it that uri names, with
// uri as this server writes it: the skill's root (skill://<name>) or a path
// under it. Whether that path is a directory at all is the caller's to check:
// one that names a file is no directory, and is answered the same -32602 an
// unknown one is (hubSkillsExtDirectoryRead).
func hubSkillDirLocate(uri string) (name, dir, canonical string, ok bool) {
	rest, ok := strings.CutPrefix(uri, hubSkillURI)
	if !ok {
		return "", "", "", false
	}
	name, escaped, _ := strings.Cut(rest, "/")
	if name == "" {
		return "", "", "", false
	}
	if escaped == "" {
		return name, "", hubSkillURI + name, true
	}
	segs := strings.Split(escaped, "/")
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || d == "." || d == ".." || strings.ContainsAny(d, "/\\") {
			return "", "", "", false
		}
		out = append(out, d)
	}
	dir = strings.Join(out, "/")
	return name, dir, hubSkillDirURI(name, dir), true
}

// hubSkillsExtNoDirectory is the error for a URI that is no directory of a
// skill this extension serves. -32602 is the extension's code for a URI that
// names nothing it serves, and the one resources/directory/read gives both for
// a URI that doesn't exist and for one that exists but is not a directory
// (SEP-2640, resources/directory/read).
func hubSkillsExtNoDirectory(uri, why string) map[string]any {
	say := "no directory is served at " + uri
	if why != "" {
		say += ": " + why
	}
	return map[string]any{"code": -32602, "message": say}
}

// hubSkillsExtDirectoryRead answers resources/directory/read: the direct
// children of a directory in a skill the extension serves, as the Resource
// objects resources/list gives them, paged by the same contract. It is here
// because a skill's instructions name directories rather than files ("pick the
// template from templates/"), and resources/list can't answer for one subtree
// (SEP-2640, Directory Listing). Declaring directoryRead commits the server to
// answering it for every directory of the skills it serves as individual files
// — every level a served skill's files are under, listed in resources/list or
// not.
func hubSkillsExtDirectoryRead(r *http.Request, agent string, params json.RawMessage) (any, map[string]any) {
	if e := hubSkillsExtGive(r, "resources/directory/read"); e != nil {
		return nil, e
	}
	var p struct {
		URI    string `json:"uri"`
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, map[string]any{"code": -32602, "message": `resources/directory/read takes {"uri": "skill://<name>[/<directory>]", "cursor": "<the nextCursor of the page before>"}: ` + err.Error()}
	}
	name, dir, _, ok := hubSkillDirLocate(p.URI)
	if !ok {
		return nil, hubSkillsExtNoDirectory(p.URI, "")
	}
	s, why, err := hubSkillsExtSkill(agent, name)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "resources/directory/read: magpie couldn't read its Library: " + err.Error()}
	}
	if why != "" {
		return nil, hubSkillsExtNoDirectory(p.URI, why)
	}
	if !hubSkillsExtIsDir(s.files, dir) {
		return nil, hubSkillsExtNoDirectory(p.URI, "it names no directory of "+name+": a file is there, and only a directory can be read this way")
	}
	page, next, err := hubSkillsExtPage(hubSkillsExtChildren(name, s.files, dir), func(c hubSkillsExtChild) string { return c.uri }, p.Cursor, hubSkillsExtResourcesPerPage)
	if err != nil {
		return nil, map[string]any{"code": -32602, "message": "resources/directory/read: " + err.Error()}
	}
	out := make([]map[string]any, 0, len(page))
	for _, c := range page {
		res := map[string]any{"uri": c.uri, "name": c.name, "mimeType": c.mime}
		if !c.isDir {
			res["size"] = c.size
		}
		out = append(out, res)
	}
	res := map[string]any{
		"resultType": "complete",
		"resources":  out,
		// the cache attributes resources/list carries, for the same reason:
		// the children are what this caller is given (SEP-2549)
		"ttlMs":      hubSkillsExtTTLMs,
		"cacheScope": hubSkillsExtCacheScope,
	}
	if next != "" {
		res["nextCursor"] = next
	}
	return res, nil
}
