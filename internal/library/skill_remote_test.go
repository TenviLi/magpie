package library

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/yetone/magpie/internal/gateway"
)

// An agent on another computer is given, through the MCP router, the
// skills ticked for it and those ticked for no agent (a magpie in Docker
// ticks none), every one at the address any app is given; not one turned
// off here, one taken from another magpie, or any while the router is
// off. A skill's files are its folder's, without what readSkills leaves
// out, the ones that run marked, and its SKILL.md's
// disable-model-invocation read as Manual.
func TestRemoteSkills(t *testing.T) {
	h := sandbox(t)
	src := filepath.Join(h, "src")
	skill(t, filepath.Join(src, "deploy"), "deploy", "Ships the site")
	write(t, filepath.Join(src, "deploy", "scripts", "ship.sh"), "#!/bin/sh\necho shipped\n")
	if err := os.Chmod(filepath.Join(src, "deploy", "scripts", "ship.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "deploy", "node_modules", "x", "index.js"), "module.exports = 1\n")
	skill(t, filepath.Join(src, "everyone"), "everyone", "For any agent")
	skill(t, filepath.Join(src, "theirs"), "theirs", "Codex's")
	skill(t, filepath.Join(src, "resting"), "resting", "Off here")
	skill(t, filepath.Join(src, "lent"), "lent", "From another magpie")
	write(t, filepath.Join(src, "wipe", "SKILL.md"), "---\nname: wipe\ndescription: Wipes the cache\ndisable-model-invocation: true\n---\nWipe it.\n")
	ok(t)(InstallSkills(src, []string{"deploy", "resting", "lent", "wipe"}, []string{"claude"}))
	ok(t)(InstallSkills(src, []string{"theirs"}, []string{"codex"}))
	ok(t)(InstallSkills(src, []string{"everyone"}, []string{}))
	ok(t)(SkillHere("resting", false))
	ok(t)(change(func(l *Library) error {
		if l.Borrowed == nil {
			l.Borrowed = map[string]*Borrowed{}
		}
		l.Borrowed["http://nas:3425"] = &Borrowed{Name: "nas", Skills: map[string]string{"lent": "x"}}
		return nil
	}))

	names := func(ks []gateway.RemoteSkill) []string {
		var out []string
		for _, k := range ks {
			out = append(out, k.Name)
		}
		return out
	}
	// the router's switch is the gateway's to read (hubSkillsFor): the
	// pull script is given the skills with it off
	remote := func(agent string) []gateway.RemoteSkill {
		t.Helper()
		ks, err := theHub{}.RemoteSkills(agent)
		if err != nil {
			t.Fatal(err)
		}
		return ks
	}
	if got := names(remote("claude")); !slices.Equal(got, []string{"deploy", "everyone", "wipe"}) {
		t.Fatalf("claude's: %v", got)
	}
	if got := names(remote("claude" + gateway.HubProjectSep + "p1")); !slices.Equal(got, []string{"deploy", "everyone", "wipe"}) {
		t.Fatalf("claude's in a project: %v", got)
	}
	if got := names(remote("")); !slices.Equal(got, []string{"deploy", "everyone", "theirs", "wipe"}) {
		t.Fatalf("any app's: %v", got)
	}
	all := remote("")
	if i := slices.IndexFunc(all, func(k gateway.RemoteSkill) bool { return k.Name == "wipe" }); !all[i].Manual || all[0].Manual || all[0].About != "Ships the site" {
		t.Fatalf("meta: %+v", all)
	}
	k, fs, found := theHub{}.RemoteSkill("claude", "deploy")
	if !found || k.About != "Ships the site" || string(fs.Files["scripts/ship.sh"]) != "#!/bin/sh\necho shipped\n" || !slices.Equal(fs.Exec, []string{"scripts/ship.sh"}) {
		t.Fatalf("deploy: %+v %+v", k, fs)
	}
	if _, ok := fs.Files["SKILL.md"]; !ok {
		t.Fatalf("no SKILL.md: %v", fs.Files)
	}
	for f := range fs.Files {
		if filepath.Base(filepath.Dir(f)) == "x" {
			t.Fatalf("installed dependencies given: %v", f)
		}
	}
	for _, name := range []string{"theirs", "resting", "lent", "nope"} {
		if _, _, found := (theHub{}).RemoteSkill("claude", name); found {
			t.Errorf("claude given %s", name)
		}
	}
}

// RemoteSkill carries the SKILL.md's front matter as its author wrote it, for
// the MCP skills extension (SEP-2640), and nil for a skill whose front matter
// JSON can't carry unchanged: that skill is still given, and the extension
// alone leaves it out.
func TestRemoteSkillCarriesItsFrontMatterAsWritten(t *testing.T) {
	h := sandbox(t)
	src := filepath.Join(h, "src")
	write(t, filepath.Join(src, "deploy", "SKILL.md"), "---\nname: deploy\ndescription: Ships  the site\nlicense: Apache-2.0\n---\n\nRun it.\n")
	write(t, filepath.Join(src, "dated", "SKILL.md"), "---\nname: dated\ndescription: Read on a day\nwhen: 2026-01-01\n---\n")
	ok(t)(InstallSkills(src, []string{"deploy", "dated"}, []string{"claude"}))

	k, _, found := (theHub{}).RemoteSkill("claude", "deploy")
	if !found {
		t.Fatal("deploy isn't given")
	}
	want := map[string]any{"name": "deploy", "description": "Ships  the site", "license": "Apache-2.0"}
	if !reflect.DeepEqual(k.Frontmatter, want) {
		t.Fatalf("deploy's front matter = %#v, want %#v", k.Frontmatter, want)
	}
	// the description the library reads of it is the tidied one, which the
	// extension must not use
	if k.About != "Ships the site" {
		t.Errorf("About = %q", k.About)
	}

	dated, _, found := (theHub{}).RemoteSkill("claude", "dated")
	if !found || dated.About != "Read on a day" {
		t.Fatalf("dated = %+v, %v", dated, found)
	}
	if dated.Frontmatter != nil {
		t.Errorf("dated's front matter was carried as %#v", dated.Frontmatter)
	}
}

// RemoteSkill's Print is the folder's state as a walk that opens no file sees
// it, which is what the MCP skills extension keeps its snapshot against: the
// same files print the same, and a file written again in the folder prints
// another, so that a listing is built again when the skill changed and kept
// while it didn't.
func TestRemoteSkillPrintFollowsTheFolder(t *testing.T) {
	h := sandbox(t)
	src := filepath.Join(h, "src")
	skill(t, filepath.Join(src, "deploy"), "deploy", "Ships the site")
	write(t, filepath.Join(src, "deploy", "refs", "a.md"), "# A\n")
	ok(t)(InstallSkills(src, []string{"deploy"}, []string{"claude"}))

	first, _, found := (theHub{}).RemoteSkill("claude", "deploy")
	if !found || first.Print == "" {
		t.Fatalf("deploy: %+v, %v", first, found)
	}
	// nothing written in the folder: the same state, read twice
	if again, _, _ := (theHub{}).RemoteSkill("claude", "deploy"); again.Print != first.Print {
		t.Errorf("the same folder printed %q and then %q", first.Print, again.Print)
	}
	if rs, err := (theHub{}).RemoteSkills("claude"); err != nil || len(rs) != 1 || rs[0].Print != first.Print {
		t.Fatalf("RemoteSkills: %+v, %v", rs, err)
	}

	// a file written again in the folder: another state, at once
	write(t, filepath.Join(skillDir("deploy"), "refs", "a.md"), "# A longer A\n")
	if changed, _, _ := (theHub{}).RemoteSkill("claude", "deploy"); changed.Print == first.Print {
		t.Errorf("a file written again printed the folder as it was: %q", changed.Print)
	}
	if rs, err := (theHub{}).RemoteSkills("claude"); err != nil || len(rs) != 1 || rs[0].Print == first.Print {
		t.Fatalf("RemoteSkills after the write: %+v, %v", rs, err)
	}
}
