package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
)

// sbxOutput runs `sbx` and returns its stdout only. Since sbx 0.48 results go to stdout and errors,
// warnings and hints to stderr, so stderr must not be parsed along with the result. A variable so
// tests never run a real `sbx` (TestMain makes it fail unless a test stubs it).
var sbxOutput = func(args ...string) ([]byte, error) {
	return outputOf(exec.Command("sbx", args...))
}

// foldName produces a comparison key ONLY — never pass it to `sbx`. It lowercases and drops
// every non-alphanumeric character so a name compares equal whatever casing and separators
// `sbx` picked: "claude-APP_Schedule", "claude-app-schedule" and "claude-AppSchedule" all
// fold to "claudeappschedule".
func foldName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sbxList returns the lines of the `sbx ls` table, for showing to the user (--status) and as the
// fallback when `sbx ls --json` cannot be read. Errors are swallowed: an unavailable or failing
// `sbx` simply means "no sandboxes known", which callers handle.
var sbxList = func() []string {
	out, err := sbxOutput("ls")
	if err != nil && len(out) == 0 {
		return nil
	}
	return strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
}

// sbxNames returns the names of the local sandboxes. It reads `sbx ls --json`, whose shape is
// documented (an array of objects with `name`), rather
// than the table, whose headings and status marks change between releases. Without usable JSON
// every word of the table counts as a candidate, which is what sbxup always did.
var sbxNames = func() []string {
	if out, err := sbxOutput("ls", "--json"); err == nil {
		if names, err := sandboxNamesJSON(out); err == nil {
			sbxLsJSON = out
			return names
		}
	}
	var words []string
	for _, line := range sbxList() {
		words = append(words, strings.Fields(line)...)
	}
	return words
}

// sbxLsJSON is the last `sbx ls --json` that sbxNames could read, so a later question about the same
// sandbox (its mounts) costs no second call.
var sbxLsJSON []byte

// sandboxMounts returns the mounts `sbx ls --json` lists for a sandbox (`HOST:TARGET[:ro]`, the
// workspace included), from the answer sbxNames already read. ok is false when that answer is missing
// or does not hold the sandbox with a `mounts` list, so a caller cannot tell what is mounted.
func sandboxMounts(name string) (mounts []string, ok bool) {
	var rows []struct {
		Name   string    `json:"name"`
		Mounts *[]string `json:"mounts"`
	}
	if len(sbxLsJSON) == 0 || json.Unmarshal(sbxLsJSON, &rows) != nil {
		return nil, false
	}
	for _, r := range rows {
		if r.Name == name && r.Mounts != nil {
			return *r.Mounts, true
		}
	}
	return nil, false
}

// sandboxNamesJSON reads `sbx ls --json`: an array of objects with `name`.
func sandboxNamesJSON(data []byte) ([]string, error) {
	type row struct {
		Name string `json:"name"`
	}
	var rows []row
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, errors.New("not a list of sandboxes")
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Name != "" {
			names = append(names, r.Name)
		}
	}
	if len(names) == 0 && len(rows) > 0 {
		return nil, errors.New("sandboxes without names")
	}
	return names, nil
}

// resolveSandboxName asks `sbx ls` for the real name of a sandbox.
//
// sbxup names every new sandbox itself (sandboxName), but names are compared folded, so the one
// `sbx ls` reports is returned exactly as spelled there, which is what `sbx run --name` and
// `sbx stop` need. Returns "" when nothing matches.
func resolveSandboxName(sandbox string) string {
	key := foldName(sandbox)
	for _, name := range sbxNames() {
		if name != "" && foldName(name) == key {
			return name
		}
	}
	return ""
}

// sandboxNameFor turns one part of a name (a folder, an agent) into letters, digits and single '-': every
// other character becomes '-', runs of '-' collapse and '-' is trimmed at both ends, so a part never holds
// the "--" that separates the parts. resolveSandboxName folds names, so a later start finds the sandbox
// under either spelling.
func sandboxNameFor(raw string) string {
	var b strings.Builder
	dash := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
		} else {
			dash = true
		}
	}
	return b.String()
}

// removeHint tells how to remove a sandbox. Since sbx 0.55 `sbx rm` refuses a running sandbox, so it is
// stopped first; `sbx rm --force` would do both but does not exist before 0.55.
func removeHint(name string) string {
	return fmt.Sprintf("'sbx stop %s' then 'sbx rm %s'", name, name)
}

// mountMovedHint is added when starting a sandbox for hide: fails with an error about a mount: since sbx
// 0.53/0.54 (CVE-2026-126139) a saved mount whose source now resolves to a different directory stops the
// start, and the fix is to remove that mount and mount the intended directory again. Not added to a failed
// `sbx run`: its exit status is also the agent's (exit status 1 when Claude Code is left), and sbx prints its
// own message there.
func mountMovedHint(sandbox string) string {
	return fmt.Sprintf("if sbx says a saved mount's source resolves to a different directory, remove it with "+
		"'sbx umount %s <source>:<target>' (sbxup mounts its hide: covers again on the next start) and run sbxup again", sandbox)
}

// sandboxNameSep separates the parts of a sandbox name. Only letters, digits and '-' are accepted both by
// `sbx create --name` (no '_') and by the scope of an approval rule (`sbx policy approval respond`: no '.'),
// so the separator is a doubled '-', which sandboxNameFor keeps out of every part.
const sandboxNameSep = "--"

// joinSandboxName joins the parts with sandboxNameSep, lowercased, into a name both `sbx create --name` and
// the scope of an approval rule accept: at least two characters, not starting or ending with '-', not "default". Parts
// that clean to nothing are dropped.
func joinSandboxName(parts ...string) string {
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if c := sandboxNameFor(p); c != "" {
			clean = append(clean, c)
		}
	}
	// Lowercase (GitHub #6): since sbx 0.53 a name that differs from an existing one only in case is refused,
	// so Deneblab/x and deneblab/x would otherwise compete for one name.
	name := strings.ToLower(strings.Join(clean, sandboxNameSep))
	if name == "" {
		name = "sbx"
	} else if len(name) < 2 || strings.EqualFold(name, "default") {
		name = "sbx-" + name
	}
	return name
}

// sandboxName is the name sbxup gives the project's sandbox: the config's `sandbox:` verbatim, or
// `<parent>--<folder>--<agent>` (deneblab--sbx-templates--claude), which tells apart two projects that
// share a folder name. A project at a filesystem or drive root has no parent: `<folder>--<agent>`.
// Not '.' (sbx refuses it in the scope of an approval rule) and not '_' (`sbx create --name` refuses it).
func sandboxName(cwd, agent, override string) string {
	if override != "" {
		return override
	}
	if dir := filepath.Dir(cwd); filepath.Dir(dir) != dir {
		return joinSandboxName(filepath.Base(dir), filepath.Base(cwd), agent)
	}
	return joinSandboxName(filepath.Base(cwd), agent)
}

// validSandboxName reports whether a name from the config is used unchanged: the same rules
// joinSandboxName enforces, checked instead of applied, because the user typed it.
func validSandboxName(name string) bool {
	if len(name) < 2 || strings.EqualFold(name, "default") || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return true
}

// runOnlyFlags are the `sbx run` flags `sbx create` does not take (sbx 0.48).
var runOnlyFlags = map[string]bool{"--detach": true, "-d": true, "--new": true, "--rm": true}

// splitRunArgs divides the extra arguments between `sbx create` and the `sbx run` that follows it:
// run-only flags and everything after "--" (the agent's own arguments) go to run, the rest to create.
func splitRunArgs(extra []string) (create, run []string) {
	for i := 0; i < len(extra); i++ {
		a := extra[i]
		switch {
		case a == "--":
			return create, append(run, extra[i:]...)
		case runOnlyFlags[a] || strings.HasPrefix(a, "--detach-keys="):
			run = append(run, a)
		case a == "--detach-keys":
			run = append(run, a)
			if i+1 < len(extra) {
				i++
				run = append(run, extra[i])
			}
		default:
			create = append(create, a)
		}
	}
	return create, run
}

// buildCreateArgs assembles the `sbx create` argument list, with the sandbox name sbxup chose, so policy
// rules and the GitHub token can be set before `sbx run --name` starts the agent. Kept free of side
// effects so tests can assert the exact command line, which is the cross-platform parity criterion.
//
// workspaces are the extra directories to mount (the cache, then the config's mounts), already in
// the form sbx takes: `path` or `path:ro`. The project itself always comes first, as ".": unlike
// `sbx run`, `sbx create` without a path makes a sandbox with no workspace at all.
func buildCreateArgs(template, agent, name string, clone bool, workspaces, extra []string) []string {
	args := []string{"create", "--name", name, "--template", template, agent}
	if clone {
		args = append(args, "--clone")
	}
	args = append(args, ".")
	args = append(args, workspaces...)
	return append(args, extra...)
}

// runSbx executes `sbx` with the current stdio attached, so interactive sessions work.
//
// While it runs, sbxup catches Ctrl+C instead of dying: the child gets the interrupt from the
// terminal itself and decides, and sbxup must outlive it to stop the token refresh and revoke the
// token. Notify rather than Ignore, because an ignored signal would be inherited by the child.
var runSbx = func(args ...string) error {
	cmd := exec.Command("sbx", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	return runOf(cmd)
}

func statusCmd(sandbox string) error {
	fmt.Printf("Sandboxes matching '%s':\n", sandbox)
	key := foldName(sandbox)
	found := false
	for _, line := range sbxList() {
		if line == "" {
			continue
		}
		if strings.Contains(foldName(line), key) {
			fmt.Printf("  %s\n", line)
			found = true
		}
	}
	if !found {
		fmt.Println("  (none found)")
	}
	if dir := logDir(); dir != "" {
		fmt.Printf("Run logs: %s\n", dir)
	}
	return nil
}

func stopCmd(sandbox string, dryRun bool) error {
	if dryRun {
		fmt.Printf("[dry-run] sbx stop %s\n", sandbox)
		return nil
	}
	target := resolveSandboxName(sandbox)
	if target == "" {
		warnf("No sandbox found matching '%s'.", sandbox)
		return nil
	}
	fmt.Printf("Stopping sandbox: %s\n", target)
	return runSbx("stop", target)
}

func execCmd(sandbox string, dryRun bool) error {
	if dryRun {
		fmt.Printf("[dry-run] sbx exec -it %s bash\n", sandbox)
		return nil
	}
	target := resolveSandboxName(sandbox)
	if target == "" {
		warnf("No sandbox found matching '%s'.", sandbox)
		return nil
	}
	fmt.Printf("Exec into: %s\n", target)
	return sessionExit(runSbx("exec", "-it", target, "bash"))
}
