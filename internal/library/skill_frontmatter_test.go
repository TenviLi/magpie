package library

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// An unquoted colon in a plain description is invalid YAML. Keep the skill
// visible by its folder name and expose the parse failure in the Library
// view, while a neighboring hand-authored valid skill keeps its metadata.
func TestMalformedSkillFrontMatterStaysVisible(t *testing.T) {
	sandbox(t)
	src := filepath.Join(t.TempDir(), "skills")
	write(t, filepath.Join(src, "broken", "SKILL.md"), "---\nname: vendor-name\ndisable-model-invocation: true\ndescription: Use it when: something\n---\n\nInstructions remain available.\n")
	write(t, filepath.Join(src, "space skill", "SKILL.md"), "---\nname: vendor-space-name\ndescription: Use it when: something\n---\n\nInstructions remain available.\n")
	write(t, filepath.Join(src, "valid", "SKILL.md"), "---\nname: valid-skill\ndescription: 'Use it when: something'\ndisable-model-invocation: true\n---\n\nHand-written instructions.\n")

	p, err := ProbeSkills(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Candidates) != 3 {
		t.Fatalf("candidates: %+v", p.Candidates)
	}
	candidates := map[string]Candidate{}
	for _, candidate := range p.Candidates {
		candidates[candidate.Path] = candidate
	}
	if malformed := candidates["broken"]; malformed.Name != "broken" || malformed.DisplayName != "broken" || malformed.Description != "" || malformed.FrontmatterError == "" {
		t.Fatalf("malformed repository candidate = %+v", malformed)
	}
	if spaced := candidates["space skill"]; spaced.Name != "space-skill" || spaced.DisplayName != "space skill" || spaced.FrontmatterError == "" {
		t.Fatalf("malformed candidate with a spaced folder name = %+v", spaced)
	}
	if valid := candidates["valid"]; valid.Name != "valid-skill" || valid.Description != "Use it when: something" || valid.FrontmatterError != "" {
		t.Fatalf("valid repository candidate = %+v", valid)
	}
	if err := func() error {
		_, err := InstallSkills(src, []string{"broken", "space skill", "valid"}, []string{"claude"})
		return err
	}(); err != nil {
		t.Fatal(err)
	}

	v, err := Read(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]SkillView{}
	for _, skill := range v.Skills {
		got[skill.Name] = skill
	}
	broken, ok := got["broken"]
	if !ok {
		t.Fatalf("malformed skill was not installed under its folder name: %+v", v.Skills)
	}
	if broken.Description != "" || broken.Manual {
		t.Errorf("malformed metadata was partly trusted: %+v", broken)
	}
	valid, ok := got["valid-skill"]
	if !ok || valid.Description != "Use it when: something" || !valid.Manual {
		t.Errorf("valid neighboring skill changed: %+v", valid)
	}
	spaced, ok := got["space-skill"]
	if !ok || spaced.FrontmatterError == "" || spaced.Description != "" || spaced.Manual {
		t.Errorf("malformed skill from a spaced folder lost its sanitized install name or warning: %+v", spaced)
	}

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"frontmatterError":`) || !strings.Contains(string(b), "mapping values are not allowed") {
		t.Errorf("Library view does not explain the malformed front matter: %s", b)
	}

	// An agent's own manually written skill follows the same visible fallback.
	write(t, filepath.Join(home(), ".claude", "skills", "own-broken", "SKILL.md"), "---\nname: other-name\ndisable-model-invocation: true\ndescription: Use it when: something\n---\n")
	v, err = Read(nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err = json.Marshal(v.FoundSkills)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"name":"own-broken"`) || !strings.Contains(string(b), `"frontmatterError":`) || !strings.Contains(string(b), "mapping values are not allowed") {
		t.Errorf("agent's own malformed skill is not named and explained: %s", b)
	}
}

// A value of the wrong type is not unreadable front matter: the rest of
// it is read as before, and no warning is shown (#7988)
func TestSkillFrontMatterWrongTypeKeepsTheRest(t *testing.T) {
	m := parseMeta([]byte("---\nname: kept\ndescription: Still read\ndisable-model-invocation: maybe\n---\n"))
	if m.Name != "kept" || m.Description != "Still read" || m.Manual || m.FrontmatterError != "" {
		t.Fatalf("wrong-typed field = %+v", m)
	}
	if n := nameFor("folder", m); n != "kept" {
		t.Fatalf("name = %q, want its own", n)
	}
}

// parseFront gives a SKILL.md's front matter as its author wrote it, for the
// MCP skills extension (SEP-2640): every field, its values as YAML resolved
// them, and nothing at all when JSON has no way to carry them unchanged — a
// host compares an entry against the SKILL.md it reads, field by field, and
// refuses the skill on any difference.
func TestParseFrontCarriesFrontMatterAsWritten(t *testing.T) {
	md := "---\n" +
		"name: pdf-processing\n" +
		"description: Extract, fill, and assemble PDF documents\n" +
		"license: Apache-2.0\n" +
		"compatibility: Needs python3\n" +
		"metadata:\n  author: example-org\n  version: \"2.1.0\"\n" +
		"allowed-tools: Read Write\n" +
		"retries: 3\n" +
		"enabled: true\n" +
		"empty:\n" +
		"tags: [pdf, forms]\n" +
		"---\n\n# PDF\n"
	got, ok := parseFront([]byte(md))
	if !ok {
		t.Fatal("front matter wasn't carried as written")
	}
	want := map[string]any{
		"name":          "pdf-processing",
		"description":   "Extract, fill, and assemble PDF documents",
		"license":       "Apache-2.0",
		"compatibility": "Needs python3",
		"metadata":      map[string]any{"author": "example-org", "version": "2.1.0"},
		"allowed-tools": "Read Write",
		"retries":       int64(3),
		"enabled":       true,
		"empty":         nil,
		"tags":          []any{"pdf", "forms"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("front matter = %#v, want %#v", got, want)
	}
	// a description with a colon, quoted as its author wrote it, and a
	// description YAML would read as one value: neither is tidied
	if got, ok := parseFront([]byte("---\nname: x\ndescription: 'Use it when: something'\n---\n")); !ok || got["description"] != "Use it when: something" {
		t.Errorf("a quoted description = %v %v", got, ok)
	}
	for what, md := range map[string]string{
		"a timestamp":                 "---\nname: x\nwhen: 2026-01-01\n---\n",
		"binary":                      "---\nname: x\nblob: !!binary aGVsbG8=\n---\n",
		"a key that isn't a string":   "---\n1: x\n---\n",
		"a key twice":                 "---\nname: x\nname: y\n---\n",
		"an alias of a map":           "---\nbase: &b\n  x: 1\nname: *b\n---\n",
		"a merge key":                 "---\nbase: &b\n  x: 1\nname: y\n<<: *b\n---\n",
		"a document that isn't a map": "- a\n- b\n",
		"YAML that doesn't parse":     "---\nname: x\ndescription: Use it when: something\n---\n",
		"no front matter":             "# only a body\n",
	} {
		if m, ok := parseFront([]byte(md)); ok {
			t.Errorf("%s was carried as %v", what, m)
		}
	}
}
