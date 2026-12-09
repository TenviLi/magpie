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
// verifying each file against the digest its entry carries.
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
// resources/read, so that a read is of the file as it is now: the digest in
// the listing is what a host checks them against.
type hubSkillsExtFile struct {
	skill, path, mime string
	size              int
	// digest is the file's as the snapshot listed it: a read checks the bytes
	// it got against this and against size, and answers an error when they
	// differ rather than bytes a host would take as the ones it approved
	digest string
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

// hubSkillsExtForgetAgent drops one agent's snapshot, so that the next call
// builds it again from the Library. A read whose bytes no longer match the
// snapshot drops it: standing, it would fail every read of that file, since
// only a build can take in bytes no fingerprint showed.
func hubSkillsExtForgetAgent(agent string) {
	hubSkillsExtListed.mu.Lock()
	delete(hubSkillsExtListed.byAgent, agent)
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
		return hubSkillsExtServed{}, "its name isn't one a skill may have: 64 at most of lowercase letters, digits and hyphens, no hyphen at either end", nil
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
		out.files[uri] = hubSkillsExtFile{skill: name, path: p, mime: hubSkillMIME(p), size: len(b), digest: digest}
	}
	return out, "", nil
}

// hubSkillsExtNameOK is whether n is a name the Agent Skills specification
// allows, and so one a skill's resource URI may end in: 1 to 64 of lowercase
// letters, digits and hyphens, not with a hyphen at either end.
func hubSkillsExtNameOK(n string) bool {
	if n == "" || len(n) > 64 || n[0] == '-' || n[len(n)-1] == '-' {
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
	segs := strings.Split(file, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return hubSkillURI + name + "/" + strings.Join(segs, "/")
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
	// the snapshot is brought up to date first: a host is here because a read
	// no longer matched the entry it held, and the read after this one has to
	// be under the entry this answers with
	if _, _, _, err := hubSkillsExtListing(agent); err != nil {
		return nil, map[string]any{"code": -32603, "message": "skills/get: magpie couldn't read its Library: " + err.Error()}
	}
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
	res := map[string]any{"resources": out}
	if next != "" {
		res["nextCursor"] = next
	}
	return res, nil
}

// hubSkillsExtResourcesRead answers resources/read for one file of a skill.
// The bytes are read again, and checked against the size and digest the
// snapshot holds: bytes that don't match are an error, never content a host
// would take as the ones its approval covers (SEP-2640, Integrity and
// verification). skills/get is what a host refreshes the entry with.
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
		return nil, hubSkillsExtNoResource(p.URI, "")
	}
	_, files, why, err := hubSkillsExtListing(agent)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "resources/read: magpie couldn't read its Library: " + err.Error()}
	}
	f, served := files[canonical]
	if !served {
		return nil, hubSkillsExtNoResource(p.URI, why[name])
	}
	s, not, err := hubSkillsExtSkill(agent, name)
	if err != nil {
		return nil, map[string]any{"code": -32603, "message": "resources/read: magpie couldn't read its Library: " + err.Error()}
	}
	b, still := s.bytes[f.path]
	if not != "" || !still {
		// the skill, or the file, went away under the snapshot: unknown for
		// this read, so the snapshot goes and the next call lists it again
		hubSkillsExtForgetAgent(agent)
		if not == "" {
			not = "the Library no longer gives it"
		}
		return nil, hubSkillsExtNoResource(p.URI, not)
	}
	if len(b) != f.size || hubSkillDigest(b) != f.digest {
		// the folder changed without a print that says so — a file written
		// again with the same size within what a file system's times tell
		// apart. The snapshot can't be read under any more, so it goes; the
		// next call builds it from the Library, and skills/get is what the
		// host refreshes the entry with meanwhile.
		hubSkillsExtForgetAgent(agent)
		return nil, map[string]any{"code": -32603, "message": "resources/read: " + canonical + " changed since it was listed: its bytes no longer match the digest its entry carries; skills/get " + hubSkillFileURI(name, "SKILL.md") + " gives the entry as it is now, and its files are read under that"}
	}
	c := map[string]any{"uri": canonical, "mimeType": f.mime}
	if hubSkillText(f.mime) && utf8.Valid(b) && !bytes.ContainsRune(b, 0) {
		c["text"] = string(b)
	} else {
		c["blob"] = base64.StdEncoding.EncodeToString(b)
	}
	return map[string]any{"contents": []any{c}}, nil
}

// hubSkillsExtNoResource is the error for a URI the extension serves nothing
// at, with why when the skill it names isn't served.
//
// -32002 is the base protocol's code for a resource that isn't there, which is
// what magpie answers with: the base protocol it speaks (2025-06-18) has that
// code, while the extension's own methods use -32602, as the SEP says. The base
// protocol changes this to -32602 from 2026-07-28 on, so magpie answers -32602
// here once it speaks that version, changed together with the rest of its
// resources/read errors.
func hubSkillsExtNoResource(uri, why string) map[string]any {
	say := "no resource is served at " + uri
	if why != "" {
		say += ": " + why
	}
	return map[string]any{"code": -32002, "message": say}
}
