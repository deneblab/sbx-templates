package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// withRunLog starts a run log written to a file in a temporary directory and returns a function that
// closes it and returns its text. The cache directory is a temporary one too.
func withRunLog(t *testing.T) func() string {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LocalAppData", cache)
	path := filepath.Join(t.TempDir(), "run.log")
	t.Cleanup(func() { curLog = nil })
	startRunLog(path, []string{"--dry"})
	openRunLog("test-sandbox")
	return func() string {
		closeRunLog(nil)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func TestRunLogHoldsLinesUntilOpened(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LocalAppData", cache)
	t.Setenv("HOME", cache) // darwin: ~/Library/Caches
	t.Cleanup(func() { curLog = nil })
	startRunLog("", []string{"--template", "dotnet10"})
	logf("before the file")
	openRunLog("deneblab--sbx-templates--claude")
	logf("after the file")
	closeRunLog(errors.New("boom"))

	path := runLogPath()
	if filepath.Dir(path) != logDir() || !strings.HasSuffix(path, "-deneblab--sbx-templates--claude.log") {
		t.Fatalf("path = %s (log dir %s)", path, logDir())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, want := range []string{"sbxup ", "args: --template dotnet10", "before the file", "after the file", "exit: error: boom"} {
		if !strings.Contains(text, want) {
			t.Errorf("log lacks %q:\n%s", want, text)
		}
	}
	if strings.Index(text, "before the file") > strings.Index(text, "after the file") {
		t.Errorf("lines out of order:\n%s", text)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v", fi.Mode().Perm())
		}
	}
}

func TestRunLogWithoutSandboxStillWritten(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LocalAppData", cache)
	t.Setenv("HOME", cache)
	t.Cleanup(func() { curLog = nil })
	startRunLog("", nil)
	closeRunLog(errors.New("config file not found"))
	if p := runLogPath(); p == "" || !strings.HasSuffix(p, "Z.log") {
		t.Fatalf("path = %q", p)
	}
}

func TestNoRunLogWritesNothing(t *testing.T) {
	curLog = nil
	logf("nothing")
	logCmd(exec.Command("true"), time.Now(), nil, []byte("x"), nil)
	closeRunLog(nil)
	if runLogPath() != "" {
		t.Fatal("a path without a log")
	}
}

func TestPruneLogsKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("202612%02dT000000Z-s.log", i+1)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600)
	pruneLogs(dir, keepLogs)
	entries, _ := os.ReadDir(dir)
	var logs []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".log") {
			logs = append(logs, e.Name())
		}
	}
	if len(logs) != keepLogs || logs[0] != "20261206T000000Z-s.log" {
		t.Fatalf("kept %d, first %v", len(logs), logs)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatal("pruned a file that is not a log")
	}
}

func TestRedactRegisteredAndShapedSecrets(t *testing.T) {
	logSecret("s3cret-value", "ab") // too short to register
	in := "a s3cret-value b ghs_" + strings.Repeat("x", 36) + " github_pat_" + strings.Repeat("Y", 30) +
		"\n-----BEGIN RSA PRIVATE KEY-----\nMIIabc\n-----END RSA PRIVATE KEY-----\n ab"
	got := redact(in)
	for _, leak := range []string{"s3cret-value", "ghs_x", "github_pat_Y", "MIIabc", "BEGIN RSA"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q left in %q", leak, got)
		}
	}
	if !strings.HasSuffix(got, " ab") {
		t.Errorf("a short value was redacted: %q", got)
	}
}

func TestQuoteArgsAndTrimOutput(t *testing.T) {
	long := strings.Repeat("z", maxLoggedArg+40)
	got := quoteArgs([]string{"sbx", "exec", "s", "sh", "-c", "echo $HOME", long})
	if !strings.Contains(got, `"echo $HOME"`) || !strings.Contains(got, fmt.Sprintf("(%d chars)", len(long))) {
		t.Fatalf("quoteArgs = %s", got)
	}
	big := strings.Repeat("o", maxLoggedOutput+10)
	if s := trimOutput([]byte(big)); len(s) > maxLoggedOutput+40 || !strings.Contains(s, "bytes)") {
		t.Fatalf("trimOutput kept %d bytes", len(s))
	}
}

func TestLogCmdRecordsExitCodeAndOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	read := withRunLog(t)
	if _, err := combinedOf(exec.Command("sh", "-c", "echo out; echo err >&2; exit 3")); err == nil {
		t.Fatal("exit 3 reported as success")
	}
	if _, err := outputOf(exec.Command("sh", "-c", "echo fine")); err != nil {
		t.Fatal(err)
	}
	text := read()
	for _, want := range []string{"exit=3", "stdout: out", "err", "exit=0", "stdout: fine"} {
		if !strings.Contains(text, want) {
			t.Errorf("log lacks %q:\n%s", want, text)
		}
	}
}

func TestStepPrintsDurationOnlyWhenSlow(t *testing.T) {
	read := withRunLog(t)
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	orig := logNow
	t.Cleanup(func() { logNow = orig })
	logNow = func() time.Time { return clock }

	out := captureStdout(t, func() {
		end := step("Fast")
		clock = clock.Add(200 * time.Millisecond)
		end()
		end = step("Slow")
		clock = clock.Add(3200 * time.Millisecond)
		end()
	})
	if !strings.Contains(out, "Fast…\n") || strings.Contains(out, "Fast: done") {
		t.Errorf("fast step printed %q", out)
	}
	if !strings.Contains(out, "Slow…\n") || !strings.Contains(out, "Slow: done (3.2s)") {
		t.Errorf("slow step printed %q", out)
	}
	if text := read(); !strings.Contains(text, "step: Slow: 3.200s") {
		t.Errorf("log lacks the step's duration:\n%s", text)
	}
}

// TestRunLogKeepsSecretsOut runs the paths that carry a secret through the real command runners, with
// fake `sbx` and `bw` executables that echo everything they get to stdout and stderr, and a fake
// github.com for the login refresh, and checks that no token, key or password reaches the file.
func TestRunLogKeepsSecretsOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake executables are shell scripts")
	}
	const (
		password = "hunter2-master-password"
		session  = "SESSION-KEY-0123456789"
		token    = "ghs_installationTOKEN0123456789abcdef"
		keyBody  = "MIIEowIBAAKCAQEAsecretkeymaterial"
	)
	bin := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("sbx", `echo "sbx got: $*"; echo "sbx stderr: $*" >&2`+"\n")
	write("bw", `echo "pw=$BW_SBXUP_PASSWORD session=$BW_SESSION args=$*" >&2
case "$1" in
status) echo '{"status":"locked"}' ;;
unlock) echo "`+session+`" ;;
get) printf -- '-----BEGIN RSA PRIVATE KEY-----\n`+keyBody+`\n-----END RSA PRIVATE KEY-----\n' ;;
lock) ;;
esac
exit 0
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BW_SESSION", "")

	read := withRunLog(t)

	// Bitwarden: password via the environment, session from unlock, key from the attachment.
	origPw, origInt := readPassword, isInteractive
	t.Cleanup(func() { readPassword, isInteractive = origPw, origInt })
	readPassword = func(string) (string, error) { return password, nil }
	isInteractive = func() bool { return true }
	v, err := openVault()
	if err != nil {
		t.Fatalf("openVault: %v", err)
	}
	if _, err := bwRun(v.env(), "get", "attachment", "id", "--itemid", "item", "--raw"); err != nil {
		t.Fatal(err)
	}
	v.close()

	// The token in the arguments of `sbx secret set`, echoed back on stdout and stderr.
	logSecret(token)
	if err := sbxSecretSet("s", token); err != nil {
		t.Fatal(err)
	}
	// An unregistered token is still caught by its shape.
	if err := sbxSecretSet("s", "ghu_unregisteredUSERtoken0123456789"); err != nil {
		t.Fatal(err)
	}

	// The device-flow login: a refresh through the logged HTTP client.
	configHome(t)
	f := &fakeLogin{validRT: "ghr_oldRefreshToken"}
	f.server(t)
	saveLogin(t, "ghu_oldAccessToken", "ghr_oldRefreshToken", time.Minute)
	tok, err := currentUserToken(newHTTPClient(), testClientID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sbxSecretSet("s", tok.AccessToken); err != nil {
		t.Fatal(err)
	}

	text := read()
	for _, leak := range []string{password, session, token, keyBody, "ghu_unregistered", "ghu_oldAccessToken",
		"ghr_oldRefreshToken", tok.AccessToken, tok.RefreshToken} {
		if strings.Contains(text, leak) {
			t.Errorf("the log holds %q:\n%s", leak, text)
		}
	}
	for _, want := range []string{"exec bw status", "exec bw unlock", "exec sbx secret set", "http POST", "[REDACTED]"} {
		if !strings.Contains(text, want) {
			t.Errorf("the log lacks %q:\n%s", want, text)
		}
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()
	fn()
	w.Close()
	b := make([]byte, 64<<10)
	n, _ := r.Read(b)
	return string(b[:n])
}

func TestSessionExitStatusIsNotAnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	// What leaving Claude Code looks like to sbxup: `sbx run` exits with status 1.
	err := sessionExit(exec.Command("sh", "-c", "exit 1").Run())
	if code, report := exitCode(err); code != 1 || report {
		t.Fatalf("exit 1 of the session: code %d, reported %v", code, report)
	}
	if code, report := exitCode(sessionExit(exec.Command("sh", "-c", "exit 130").Run())); code != 130 || report {
		t.Fatalf("exit 130: code %d, reported %v", code, report)
	}
	if code, report := exitCode(sessionExit(nil)); code != 0 || report {
		t.Fatalf("success: code %d, reported %v", code, report)
	}
	// sbx missing, or any failure of sbxup itself, is still an error.
	if code, report := exitCode(sessionExit(exec.Command("no-such-sbx-binary").Run())); code != 1 || !report {
		t.Fatalf("missing sbx: code %d, reported %v", code, report)
	}
	if code, report := exitCode(errors.New("config file not found")); code != 1 || !report {
		t.Fatalf("sbxup error: code %d, reported %v", code, report)
	}

	read := withRunLog(t)
	closeRunLog(&sessionError{code: 1})
	if text := read(); !strings.Contains(text, "exit: ok, the session ended with exit status 1") {
		t.Fatalf("log:\n%s", text)
	}
}

func TestDaemonLogsAfterASlowStep(t *testing.T) {
	read := withRunLog(t)
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	origNow, origLogs, origVer := logNow, sbxDaemonLogs, sbxVersionSeen
	t.Cleanup(func() { logNow, sbxDaemonLogs, sbxVersionSeen = origNow, origLogs, origVer })
	logNow = func() time.Time { return clock }
	calls := 0
	sbxDaemonLogs = func() ([]byte, error) {
		calls++
		// The daemon writes in the host's zone; the step of 23 s ends at clock (12:00:00Z + 2 s + 23 s).
		return []byte(`{"time":"2026-12-01T18:59:59+07:00","msg":"an older line","version":"v0.55.0 x"}
{"time":"2026-12-01T19:00:01.5+07:00","msg":"daemon: starting backend","version":"v0.55.0 x"}
  continuation of the line before
{"time":"2026-12-01T19:00:20+07:00","msg":"daemon: token ghs_` + strings.Repeat("d", 36) + `"}
`), nil
	}
	run := func(d time.Duration) {
		captureStdout(t, func() {
			end := step("Starting the sandbox")
			clock = clock.Add(d)
			end()
		})
	}

	sbxVersionSeen = [3]int{0, 55, 0}
	run(2 * time.Second) // fast: nothing
	if calls != 0 {
		t.Fatalf("daemon logs read after a fast step")
	}
	run(23 * time.Second) // slow on 0.55: read once
	if calls != 1 {
		t.Fatalf("calls = %d after a slow step", calls)
	}
	sbxVersionSeen = [3]int{0, 54, 1}
	run(30 * time.Second) // slow, but sbx has no `daemon logs`
	sbxVersionSeen = [3]int{}
	run(30 * time.Second) // version unknown
	if calls != 1 {
		t.Fatalf("calls = %d with an sbx older than 0.55 or of unknown version", calls)
	}

	text := read()
	if !strings.Contains(text, `after "Starting the sandbox" took 23.0s`) || !strings.Contains(text, "daemon: starting backend") {
		t.Fatalf("log lacks the daemon's lines:\n%s", text)
	}
	if strings.Contains(text, "an older line") || !strings.Contains(text, "continuation of the line before") {
		t.Fatalf("the window of the step is wrong:\n%s", text)
	}
	if strings.Contains(text, "v0.55.0 x") || !strings.Contains(text, "3 of 4 lines") || strings.Contains(text, ",}") {
		t.Fatalf("version field kept or counts wrong:\n%s", text)
	}
	if !strings.Contains(text, "the tail starts before the step") {
		t.Fatalf("the log does not say the tail covers the step:\n%s", text)
	}
	if strings.Contains(text, "ghs_ddd") {
		t.Fatalf("a token from the daemon's log reached the run log:\n%s", text)
	}
}

func TestDaemonLinesSinceMissesTheStart(t *testing.T) {
	since := time.Date(2026, 12, 2, 1, 12, 47, 0, time.UTC)
	kept, total, oldest := daemonLinesSince(`{"time":"2026-12-02T08:13:53.69+07:00","msg":"a"}
{"time":"2026-12-02T08:13:55+07:00","msg":"b"}`, since)
	if len(kept) != 2 || total != 2 || !oldest.After(since) {
		t.Fatalf("kept %d of %d, oldest %v", len(kept), total, oldest)
	}
}

func TestSbxAtLeast(t *testing.T) {
	orig := sbxVersionSeen
	t.Cleanup(func() { sbxVersionSeen = orig })
	sbxVersionSeen = [3]int{}
	if sbxAtLeast([3]int{0, 53, 0}) {
		t.Fatal("an unknown version counts as new enough")
	}
	sbxVersionSeen = [3]int{0, 55, 0}
	if !sbxAtLeast([3]int{0, 55, 0}) || sbxAtLeast([3]int{0, 56, 0}) || !sbxAtLeast([3]int{0, 53, 0}) {
		t.Fatal("sbxAtLeast compares wrongly")
	}
}

func TestWantsRunLog(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{nil, true},
		{[]string{"--template", "dotnet10"}, true},
		{[]string{"--rebuild"}, true},
		{[]string{"--gh-token"}, true},
		{[]string{"--no-log"}, false},
		{[]string{"--dry-run"}, false},
		{[]string{"--status"}, false},
		{[]string{"--stop"}, false},
		{[]string{"--exec"}, false},
	} {
		o, err := parseArgs(tc.argv)
		if err != nil {
			t.Fatal(err)
		}
		if got := wantsRunLog(o); got != tc.want {
			t.Errorf("%v: wantsRunLog = %v, want %v", tc.argv, got, tc.want)
		}
	}
}
