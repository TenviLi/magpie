package library

import (
	"slices"
	"strings"

	"github.com/yetone/magpie/internal/gateway"
)

// The skills the MCP router gives an agent on another computer
// (gateway/hub_skills.go, Michaelfpqc on X): an agent of a computer with
// no magpie, served by one in Docker or elsewhere. They are read from the
// Library as it is, on each ask: no list of the agents here (Targets) is
// made for them. Whether the router is on, and who is given them, is the
// gateway's (remoteSkillsFor): the pull script is given them with it off.

// remoteSkill says whether the agent agentID on another computer is given
// s: for "" (the address any app is given) every skill on here; for an
// agent, one ticked for it, or ticked for no agent at all (a magpie in
// Docker ticks none: it has no agent to tick). One taken from another
// magpie (Borrow) isn't passed on, as Shared leaves it out.
func (l *Library) remoteSkill(s *Skill, agentID string) bool {
	if s == nil || s.OffHere || s.Dangling || l.borrowedSkill(s.Name) {
		return false
	}
	id, _, _ := strings.Cut(agentID, gateway.HubProjectSep)
	return id == "" || len(s.Agents) == 0 || slices.Contains(s.Agents, id)
}

func (theHub) RemoteSkills(agentID string) ([]gateway.RemoteSkill, error) {
	mu.Lock()
	l, err := load()
	mu.Unlock()
	if err != nil {
		return nil, err
	}
	var out []gateway.RemoteSkill
	for _, s := range l.Skills {
		if !l.remoteSkill(s, agentID) {
			continue
		}
		dir := realDir(skillDir(s.Name))
		m, ok := readMeta(dir)
		if !ok {
			continue // no SKILL.md: nothing for an agent to read
		}
		out = append(out, gateway.RemoteSkill{Name: s.Name, About: m.Description, Manual: m.Manual, Print: skillPrint(dir)})
	}
	slices.SortFunc(out, func(a, b gateway.RemoteSkill) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (theHub) RemoteSkill(agentID, name string) (gateway.RemoteSkill, gateway.RemoteSkillFiles, bool) {
	mu.Lock()
	l, err := load()
	mu.Unlock()
	if err != nil {
		return gateway.RemoteSkill{}, gateway.RemoteSkillFiles{}, false
	}
	s := l.skill(name)
	if !l.remoteSkill(s, agentID) {
		return gateway.RemoteSkill{}, gateway.RemoteSkillFiles{}, false
	}
	dir := realDir(skillDir(s.Name))
	m, ok := readMeta(dir)
	if !ok {
		return gateway.RemoteSkill{}, gateway.RemoteSkillFiles{}, false
	}
	// the print is taken before the files are read: a print taken after them
	// could name a state newer than the bytes, and the extension would keep a
	// snapshot that isn't the folder's (gateway.hubSkillsExtListing)
	print := skillPrint(dir)
	c := readSkillsMax([]string{dir}, maxSharedFile, maxSharedAll)[0]
	// the front matter as written, for the MCP skills extension (SEP-2640):
	// from the bytes already read, so it is the SKILL.md the files carry
	front, _ := parseFront(c.Files["SKILL.md"])
	return gateway.RemoteSkill{Name: s.Name, About: m.Description, Manual: m.Manual, Frontmatter: front, Print: print},
		gateway.RemoteSkillFiles{Files: c.Files, Exec: c.Exec, Left: c.Left}, true
}

// skillPrint is a folder's state as a walk that opens no file sees it: each
// file's place, size and time summed (treememo.go's stamp). The MCP skills
// extension (SEP-2640) compares it with the one its snapshot was built from,
// so that a listing is built again when the folder changed and kept when it
// didn't — a stat of every file of a skill, where a listing that took no such
// print would read every byte of it on each poll.
//
// leaveBuilt is the level readSkillsMax reads at, so the print covers the files
// the extension serves and not what installing a skill's dependencies writes.
// A folder that can't be walked is "" — unknown, never "unchanged".
func skillPrint(dir string) string {
	_, stamp, _, ok := hashWalk(dir, leaveBuilt, false)
	if !ok {
		return ""
	}
	return stamp
}
