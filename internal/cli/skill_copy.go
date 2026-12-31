package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/crowdvm/crowdvm/internal/version"
	"github.com/crowdvm/crowdvm/skills"
	"github.com/spf13/cobra"
)

// skillStamp, in an installed copy of a skill, holds "<CLI version> <hash of
// the copy>": which CLI wrote it, and whether someone edited it since.
const skillStamp = ".crowdvm"

// releaseRe: only releases and nightlies refresh skills, never a build from a
// working copy.
var releaseRe = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-(nightly|rc)[.\d]*)?$`)

// refreshSkills brings the skill copies in the home folder up to this CLI: the
// first command after an update does it, however the CLI was updated. It only
// replaces what is installed, leaves edited copies alone, and never gets in the
// way of the command: what fails is tried again by the next one.
func (a *App) refreshSkills(cmd *cobra.Command) {
	if !releaseRe.MatchString(client.Version) || a.noUpdate || a.Getenv("CROWDVM_NO_UPDATE") == "1" ||
		a.Getenv("CROWDVM_AGENT_SETUP") == "0" || a.Getenv("CROWDVM_SANDBOX_ID") != "" || // there the guest does it
		strings.HasPrefix(cmd.Name(), "__complete") || cmd.HasParent() && cmd.Parent().Name() == "skill" {
		return
	}
	home := a.homeDir()
	if home == "" || len(staleSkills(home)) == 0 {
		return
	}
	lock := filepath.Join(a.configDir(), "skills.lock")
	if st, err := os.Stat(lock); err == nil && time.Since(st.ModTime()) < 30*time.Second {
		return // another crowdvm is at it
	}
	if err := os.MkdirAll(a.configDir(), 0o700); err != nil {
		return
	}
	unlock, err := lockFile(lock)
	if err != nil {
		return
	}
	defer unlock()
	n := 0
	say := func(format string, args ...any) {
		if isTerminal(a.Err) { // a closed pipe would end the command
			fmt.Fprintf(a.Err, format, args...)
		}
	}
	for _, dest := range staleSkills(home) { // again: another one may have been faster
		rules, err := dropRules(dest)
		for _, r := range rules {
			say("crowdvm: removed the old CrowdVM block from %s. The crowdvm skill replaces it.\n", r)
		}
		if err == nil && writeSkill(filepath.Base(dest), dest) == nil {
			n++
		}
	}
	if n > 0 {
		say("crowdvm: updated the crowdvm skill for your coding agents (%d copies).\n", n)
	}
}

// staleSkills are the copies in the home folder that an older CLI wrote and
// nobody edited: in ~/.claude, but also in ~/.claude-work or ~/.config/opencode.
func staleSkills(home string) (stale []string) {
	for _, base := range []string{home, filepath.Join(home, ".config")} {
		ents, _ := os.ReadDir(base)
		for _, e := range ents {
			if base == home && !strings.HasPrefix(e.Name(), ".") {
				continue
			}
			for _, name := range skills.Names() {
				if dest := filepath.Join(base, e.Name(), "skills", name); staleSkill(dest) {
					stale = append(stale, dest)
				}
			}
		}
	}
	return stale
}

// staleSkill: a copy with links in it is not ours. What they lead to is
// updated where it is installed.
func staleSkill(dest string) bool {
	if fi, err := os.Lstat(dest); err != nil || !fi.IsDir() {
		return false
	}
	if fi, err := os.Lstat(filepath.Join(dest, "SKILL.md")); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	b, err := os.ReadFile(filepath.Join(dest, skillStamp))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	by, sum, stamped := strings.Cut(strings.TrimSpace(string(b)), " ")
	if c, ok := version.Compare(client.Version, by); ok && c <= 0 {
		return false
	}
	_, now, plain := skillFiles(dest)
	return plain && (now == sum || !stamped) // without a stamp it is from before 0.1.17
}

// skillFiles lists the files of a copy (slash paths; names with a leading dot
// are not part of the skill) and hashes them. plain: files and folders only.
func skillFiles(dest string) (files []string, sum string, plain bool) {
	h := sha256.New()
	err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return err
		}
		if !d.Type().IsRegular() {
			return fs.ErrInvalid
		}
		rel, _ := filepath.Rel(dest, p)
		b, err := os.ReadFile(p)
		files = append(files, filepath.ToSlash(rel))
		fmt.Fprintf(h, "%s %d\n%s", filepath.ToSlash(rel), len(b), b)
		return err
	})
	return files, hex.EncodeToString(h.Sum(nil)), err == nil
}

// writeSkill makes dest a copy of the embedded skill name. Files are replaced
// whole, as an agent may read them right now; the stamp comes last.
func writeSkill(name, dest string) error {
	stamp := filepath.Join(dest, skillStamp)
	if err := os.Remove(stamp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var want []string
	for p, b := range skills.Files() {
		if rel, ok := strings.CutPrefix(p, name+"/"); ok {
			want = append(want, rel)
			if err := replaceFile(filepath.Join(dest, filepath.FromSlash(rel)), b, 0o644); err != nil {
				return err
			}
		}
	}
	have, _, _ := skillFiles(dest)
	for _, rel := range have {
		if !slices.Contains(want, rel) {
			_ = os.Remove(filepath.Join(dest, filepath.FromSlash(rel)))
		}
	}
	_, sum, _ := skillFiles(dest)
	return replaceFile(stamp, []byte(client.Version+" "+sum+"\n"), 0o644)
}

// ruleRe is the block that `skill setup` wrote into the agents' global
// instructions up to 0.1.16, with the empty line it put before it.
var ruleRe = regexp.MustCompile(`(?s)(^|\n)(\r?\n)?<!-- crowdvm:begin \(managed by crowdvm skill setup\) -->\r?\n## [^\n]*\(CrowdVM\)\r?\n.*?\n<!-- crowdvm:end -->(\r?\n|$)`)

// dropRules takes that block out of the instructions of the agent whose skill
// is in dest, and says from which files.
func dropRules(dest string) (from []string, err error) {
	for _, f := range []string{"CLAUDE.md", "AGENTS.md"} {
		p := filepath.Join(filepath.Dir(filepath.Dir(dest)), f)
		dropped, err := dropRule(p)
		if err != nil {
			return from, err
		}
		if dropped {
			from = append(from, p)
		}
	}
	return from, nil
}

// dropRule keeps every byte outside the block. What does not look exactly like
// one block stays.
func dropRule(path string) (bool, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, nil // no such file
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	old, err := os.ReadFile(path)
	if err != nil || bytes.Count(old, []byte("<!-- crowdvm:begin")) != 1 || bytes.Count(old, []byte("<!-- crowdvm:end")) != 1 {
		return false, err
	}
	next := ruleRe.ReplaceAll(old, []byte("$1"))
	if len(next) == len(old) {
		return false, nil
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, old) {
		return false, errors.Join(err, errors.New("someone is editing "+path))
	}
	return true, replaceFile(path, next, fi.Mode().Perm())
}

// replaceFile writes path in one step: a reader sees the old or the new file.
func replaceFile(path string, b []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".crowdvm-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err := errors.Join(err, f.Close(), os.Chmod(f.Name(), mode)); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
