package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/crowdvm/crowdvm/skills"
)

func setupHome(t *testing.T, e *env, agentDirs ...string) string {
	t.Helper()
	home := t.TempDir()
	e.vars["HOME"] = home
	for _, d := range agentDirs {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func withTTY(t *testing.T) {
	old := stdinIsTerminal
	stdinIsTerminal = func(*App) bool { return true }
	t.Cleanup(func() { stdinIsTerminal = old })
}

// oldRule is what `skill setup` up to 0.1.16 added to CLAUDE.md.
const (
	ruleBegin = "<!-- crowdvm:begin (managed by crowdvm skill setup) -->"
	ruleEnd   = "<!-- crowdvm:end -->"
	oldRule   = ruleBegin + "\n## Remote sandboxes (CrowdVM)\n\n- use it\n" + ruleEnd
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSkillSetupYesWritesOnlyTheSkill(t *testing.T) {
	e := newEnv(t)
	home := setupHome(t, e, ".claude", ".codex")
	claudeMD := filepath.Join(home, ".claude/CLAUDE.md")
	write(t, claudeMD, "# Mine\nkeep me\n\n"+oldRule+"\n")
	r := e.mustRun("skill", "setup", "--yes", "--json=false")
	if !strings.Contains(r.out, "removed the old CrowdVM block: "+claudeMD) || !strings.Contains(r.out, "Restart running agent sessions") {
		t.Fatalf("%s", r.out)
	}
	for _, p := range []string{".claude/skills/crowdvm/SKILL.md", ".codex/skills/crowdvm/SKILL.md"} {
		if !exists(filepath.Join(home, p)) {
			t.Fatalf("%s not installed", p)
		}
	}
	if exists(filepath.Join(home, ".config/opencode")) || exists(filepath.Join(home, ".codex/AGENTS.md")) {
		t.Fatal("touched an agent that is not installed, or its instructions")
	}
	if got := readFile(t, claudeMD); got != "# Mine\nkeep me\n" {
		t.Fatalf("CLAUDE.md: %q", got)
	}
}

func TestDropRule(t *testing.T) {
	p := filepath.Join(t.TempDir(), "CLAUDE.md")
	crlf := strings.ReplaceAll(oldRule, "\n", "\r\n")
	for _, c := range []struct{ in, out string }{
		{"a\n\n" + oldRule + "\n", "a\n"},
		{"a\n\n" + oldRule + "\n\nb\n", "a\n\nb\n"},
		{"a\n" + oldRule, "a\n"},
		{oldRule + "\n\nb", "\nb"},
		{oldRule + "\n", ""},
		{"a \r\n\r\n\r\n" + crlf + "\r\n\r\nb\r\n\r\n", "a \r\n\r\n\r\nb\r\n\r\n"},
		// not exactly one block: hands off
		{"a\n" + ruleBegin + "\nb\n", "="},
		{"a\n" + ruleEnd + "\n" + ruleBegin + "\n", "="},
		{oldRule + "\nmine\n" + oldRule, "="},
		{"It writes `" + ruleBegin + "` before and `" + ruleEnd + "` after.\n", "="},
		{ruleBegin + "\nmy own text\n" + ruleEnd + "\n", "="},
		{"## Remote sandboxes (CrowdVM)\npasted\n", "="},
	} {
		write(t, p, c.in)
		want, drops := c.out, c.out != "="
		if !drops {
			want = c.in
		}
		if dropped, err := dropRule(p); err != nil || dropped != drops || readFile(t, p) != want {
			t.Errorf("%q: %v %v, left %q, want %q", c.in, dropped, err, readFile(t, p), want)
		}
		if fi, _ := os.Stat(p); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode())
		}
	}
}

// After an update the next command, whatever it is, brings the skills along.
func TestSkillsFollowTheCLI(t *testing.T) {
	e := newEnv(t)
	home := setupHome(t, e, "[x]/.codex") + "/[x]" // no pattern
	e.vars["HOME"] = home
	at := func(p string) string { return filepath.Join(home, p) }
	const md = "/skills/crowdvm/SKILL.md"
	shipped := string(skills.Files()["crowdvm/SKILL.md"])
	old := client.Version
	t.Cleanup(func() { client.Version = old })

	write(t, at(".claude"+md), "from 0.1.16")
	write(t, at(".claude/skills/crowdvm/references/gone.md"), "x")
	write(t, at(".claude/CLAUDE.md"), "mine\n\n"+oldRule+"\n")
	write(t, at(".claude2"+md), "from 0.1.16") // a second profile
	write(t, at(".config/opencode"+md), "from 0.1.16")
	write(t, at("src/crowdvm"+md), "a checkout")
	if runtime.GOOS != "windows" {
		os.MkdirAll(at(".cursor/skills"), 0o755)
		write(t, at(".linked"+md), "with a link in it")
		for to, link := range map[string]string{"src/crowdvm/skills/crowdvm": ".cursor/skills/crowdvm", "src/crowdvm": ".linked/skills/crowdvm/references"} {
			if err := os.Symlink(at(to), at(link)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, v := range []string{"dev", "0.1.17-4-gabc1234", "0.1.17-dirty"} { // not a release
		client.Version = v
		if r := e.mustRun("version"); r.err != "" || readFile(t, at(".claude"+md)) != "from 0.1.16" {
			t.Fatalf("%s wrote skills: %s", v, r.err)
		}
	}
	client.Version = "0.1.17"
	for _, k := range []string{"CROWDVM_SANDBOX_ID=bx_1", "CROWDVM_AGENT_SETUP=0", "CROWDVM_NO_UPDATE=1"} {
		n, v, _ := strings.Cut(k, "=")
		e.vars[n] = v
		if e.mustRun("version"); readFile(t, at(".claude"+md)) != "from 0.1.16" {
			t.Fatalf("%s did not turn it off", k)
		}
		delete(e.vars, n)
	}
	r := e.mustRun("version")
	if r.err != "" { // not a terminal: not a word
		t.Fatalf("stderr: %s", r.err)
	}
	for _, d := range []string{".claude", ".claude2", ".config/opencode"} {
		if readFile(t, at(d+md)) != shipped {
			t.Errorf("%s: not updated", d)
		}
	}
	if readFile(t, at(".claude/CLAUDE.md")) != "mine\n" || exists(at(".claude/skills/crowdvm/references/gone.md")) {
		t.Error("the old rule or a dropped file is still there")
	}
	if exists(at(".codex/skills")) || readFile(t, at("src/crowdvm"+md)) != "a checkout" || exists(at("src/crowdvm/cli.md")) {
		t.Error("wrote where the skill is not installed")
	}
	if l := staleSkills(home); len(l) > 0 {
		t.Errorf("still stale: %v", l)
	}

	// The next version leaves an edited copy alone, an older one all of them.
	write(t, at(".claude2"+md), "my own")
	client.Version = "0.1.16"
	if l := staleSkills(home); len(l) > 0 {
		t.Errorf("an older CLI would replace %v", l)
	}
	client.Version = "0.1.18"
	if l := staleSkills(home); len(l) != 2 {
		t.Errorf("without the edited one: %v", l)
	}
	if e.mustRun("version"); readFile(t, at(".claude2"+md)) != "my own" {
		t.Error("replaced an edited copy")
	}
	client.Version = "0.1.19"
	var wg sync.WaitGroup // agents run many commands at once
	for range 8 {
		wg.Go(func() { e.run("version") })
	}
	wg.Wait()
	if dest := at(".claude/skills/crowdvm"); staleSkill(dest) || readFile(t, at(".claude"+md)) != shipped || !strings.HasPrefix(readFile(t, filepath.Join(dest, skillStamp)), "0.1.19 ") {
		t.Error("eight at once broke the copy")
	}
}

func TestSkillSetupNonInteractivePrintsCommand(t *testing.T) {
	e := newEnv(t)
	home := setupHome(t, e, ".claude", ".cursor")
	r := e.mustRun("skill", "setup", "--json=false")
	for _, want := range []string{"Coding agents found: Claude Code, Cursor.", "Recommended: crowdvm skill setup --yes"} {
		if !strings.Contains(r.out, want) {
			t.Fatalf("missing %q in:\n%s", want, r.out)
		}
	}
	if exists(filepath.Join(home, ".claude/skills")) {
		t.Fatal("wrote without a yes")
	}
	withTTY(t)
	e.vars["CI"] = "true" // CI never prompts, even with a terminal
	if r := e.mustRun("skill", "setup", "--json=false"); !strings.Contains(r.out, "Recommended:") || strings.Contains(r.out, "[Y/n]") {
		t.Fatalf("CI prompted:\n%s", r.out)
	}
}

func TestSkillSetupInteractive(t *testing.T) {
	withTTY(t)
	e := newEnv(t)
	home := setupHome(t, e, ".claude", ".codex", ".config/opencode")
	r := e.runIn("n\n", "skill", "setup", "--json=false")
	if !strings.Contains(r.out, "Set up Claude Code, Codex and OpenCode to use CrowdVM? [Y/n] ") || !strings.Contains(r.out, "Skipped.") {
		t.Fatalf("%s", r.out)
	}
	if exists(filepath.Join(home, ".claude/skills")) {
		t.Fatal("wrote after no")
	}
	if r := e.runIn("", "skill", "setup", "--json=false"); !strings.Contains(r.out, "Skipped.") { // EOF is no
		t.Fatalf("%s", r.out)
	}
	r = e.runIn("\n", "skill", "setup", "--json=false") // Enter = yes
	if r.code != 0 || !strings.Contains(r.out, "Restart running") {
		t.Fatalf("%d %s %s", r.code, r.out, r.err)
	}
	for _, p := range []string{".claude/skills/crowdvm/SKILL.md", ".codex/skills/crowdvm/SKILL.md", ".config/opencode/skills/crowdvm/SKILL.md"} {
		if !exists(filepath.Join(home, p)) {
			t.Fatalf("%s missing", p)
		}
	}
}

func TestSkillSetupEnvAndNoAgents(t *testing.T) {
	withTTY(t)
	e := newEnv(t)
	home := setupHome(t, e)
	if r := e.mustRun("skill", "setup", "--json=false"); !strings.Contains(r.out, "No coding agent found") || strings.Contains(r.out, "[Y/n]") {
		t.Fatalf("%s", r.out)
	}
	os.MkdirAll(filepath.Join(home, ".codex"), 0o755)
	e.vars["CROWDVM_AGENT_SETUP"] = "0"
	if r := e.mustRun("skill", "setup", "--json=false"); r.out != "" || exists(filepath.Join(home, ".codex/skills")) {
		t.Fatalf("CROWDVM_AGENT_SETUP=0 did something: %q", r.out)
	}
	e.vars["CROWDVM_AGENT_SETUP"] = "1"
	if r := e.mustRun("skill", "setup", "--json=false"); strings.Contains(r.out, "[Y/n]") || !exists(filepath.Join(home, ".codex/skills")) {
		t.Fatalf("CROWDVM_AGENT_SETUP=1 did not set up: %q", r.out)
	}
}
