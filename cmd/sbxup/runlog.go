package main

// The run log (SBXT-026, GitHub #9). Every run writes one file with a line per step and per external
// command or GitHub call, with timings, so a slow or failed start can be analysed after the fact. It
// lives in the user cache, never in the repository or the sandbox.
//
// Secrets never reach the file: every value sbxup learns that must stay secret (a token, the Bitwarden
// password or session, a private key) is registered with logSecret, and the writer replaces each
// registered value, and anything shaped like a GitHub token or a PEM private key, before a line is
// written. Redaction is in the writer, not at the call sites, so a new call cannot leak by forgetting.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// keepLogs is how many run logs the log directory keeps.
	keepLogs = 20
	// maxLoggedOutput is how much of one command's stdout or stderr is kept.
	maxLoggedOutput = 2048
	// maxLoggedArg shortens long arguments (the scripts given to `sh -c`).
	maxLoggedArg = 160
)

// logNow is the clock of the log and of the progress lines; a variable for tests.
var logNow = time.Now

type runLog struct {
	mu       sync.Mutex
	start    time.Time
	pending  bytes.Buffer // lines written before the file is opened
	f        *os.File
	path     string
	dir      string // the directory of logs this run prunes; "" for --log-file
	closed   bool   // closeRunLog ran: later lines are dropped, a second close does nothing
	explicit string
}

// curLog is this run's log; nil means no log (tests, --no-log, --dry-run, --help, --version).
var curLog *runLog

var (
	secretsMu sync.Mutex
	secrets   []string
)

// tokenShapes are redacted even when nobody registered them: GitHub tokens of every kind and PEM keys.
var tokenShapes = []*regexp.Regexp{
	regexp.MustCompile(`\bgh[opsur]_[A-Za-z0-9_]{16,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`),
}

// logSecret registers a value that must never appear in the log. Values shorter than 4 characters are
// ignored: replacing them would mangle the log and they are no secret worth the name.
func logSecret(values ...string) {
	secretsMu.Lock()
	defer secretsMu.Unlock()
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) < 4 {
			continue
		}
		known := false
		for _, s := range secrets {
			if s == v {
				known = true
				break
			}
		}
		if !known {
			secrets = append(secrets, v)
		}
	}
	// The longest first, so a secret that contains another is replaced whole.
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
}

func redact(s string) string {
	secretsMu.Lock()
	for _, v := range secrets {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	secretsMu.Unlock()
	for _, re := range tokenShapes {
		s = re.ReplaceAllString(s, "[REDACTED]")
	}
	return s
}

// startRunLog begins this run's log. Lines are held in memory until openRunLog names the file, so the
// config and version checks that come before the sandbox name are logged too.
func startRunLog(explicit string, argv []string) {
	curLog = &runLog{start: logNow(), explicit: explicit}
	logf("sbxup %s %s/%s, started %s", version, runtime.GOOS, runtime.GOARCH, curLog.start.UTC().Format(time.RFC3339))
	logf("args: %s", quoteArgs(argv))
	if wd, err := os.Getwd(); err == nil {
		logf("dir: %s", wd)
	}
}

// openRunLog creates the file, named by the start time and the sandbox, writes what was held, and
// prunes the directory to keepLogs files. A failure is a warning: the run goes on without a log.
func openRunLog(sandbox string) {
	l := curLog
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.f != nil {
		l.mu.Unlock()
		return
	}
	path := l.explicit
	if path == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			l.mu.Unlock()
			curLog = nil
			warnf("no run log: %v", err)
			return
		}
		l.dir = filepath.Join(base, "sbxup", "logs")
		name := l.start.UTC().Format("20060102T150405Z")
		if sandbox != "" {
			name += "-" + sandbox
		}
		path = filepath.Join(l.dir, name+".log")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		l.mu.Unlock()
		curLog = nil
		warnf("no run log: %v", err)
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		l.mu.Unlock()
		curLog = nil
		warnf("no run log: %v", err)
		return
	}
	l.f, l.path = f, path
	_, _ = f.Write(l.pending.Bytes())
	l.pending.Reset()
	dir := l.dir
	l.mu.Unlock()
	if dir != "" {
		pruneLogs(dir, keepLogs)
	}
}

// closeRunLog writes the outcome and closes the file. A run that ended before the sandbox was named
// (a config error, --status) still gets its file, without the sandbox in the name.
func closeRunLog(err error) {
	l := curLog
	if l == nil {
		return
	}
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return
	}
	var se *sessionError
	switch {
	case errors.As(err, &se):
		logf("exit: ok, the session ended with exit status %d", se.code)
	case err != nil:
		logf("exit: error: %v", err)
	default:
		logf("exit: ok")
	}
	openRunLog("")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	l.closed = true
}

// runLogPath is the file of this run's log, or "".
func runLogPath() string {
	if l := curLog; l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.path
	}
	return ""
}

// logDir is where the run logs are kept.
func logDir() string {
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "sbxup", "logs")
}

// pruneLogs keeps the newest keep logs; names start with the UTC time, so they sort by age.
func pruneLogs(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var logs []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".log") {
			logs = append(logs, e.Name())
		}
	}
	sort.Strings(logs)
	for i := 0; i < len(logs)-keep; i++ {
		_ = os.Remove(filepath.Join(dir, logs[i]))
	}
}

// logf writes one line, prefixed with the wall time and the time since the start, after redaction.
func logf(format string, a ...any) {
	l := curLog
	if l == nil {
		return
	}
	now := logNow()
	line := fmt.Sprintf("%s +%7.3fs %s", now.UTC().Format("15:04:05.000"), now.Sub(l.start).Seconds(),
		redact(fmt.Sprintf(format, a...)))
	line = strings.ReplaceAll(strings.TrimRight(line, "\n"), "\n", "\n    ") + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	if l.f != nil {
		_, _ = l.f.WriteString(line)
	} else {
		l.pending.WriteString(line)
	}
}

// quoteArgs renders a command line for the log: arguments with spaces or quotes are quoted, long ones
// shortened.
func quoteArgs(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if len(a) > maxLoggedArg {
			a = a[:maxLoggedArg] + fmt.Sprintf("…(%d chars)", len(a))
		}
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\$") {
			a = strconv.Quote(a)
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

func trimOutput(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > maxLoggedOutput {
		s = s[:maxLoggedOutput] + fmt.Sprintf("\n…(%d bytes)", len(s))
	}
	return s
}

// logCmd writes one command: its arguments, exit code and duration, then its output when there is any.
func logCmd(cmd *exec.Cmd, started time.Time, err error, stdout, stderr []byte) {
	if curLog == nil {
		return
	}
	exit := "0"
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		exit = strconv.Itoa(ee.ExitCode())
	case err != nil:
		exit = "error: " + err.Error()
	}
	logf("exec %s  exit=%s  %.3fs", quoteArgs(cmd.Args), exit, logNow().Sub(started).Seconds())
	if s := trimOutput(stdout); s != "" {
		logf("  stdout: %s", s)
	}
	if s := trimOutput(stderr); s != "" {
		logf("  stderr: %s", s)
	}
}

// outputOf runs cmd like cmd.Output and logs it, stdout included.
func outputOf(cmd *exec.Cmd) ([]byte, error) {
	return output(cmd, true)
}

// privateOutputOf runs cmd like cmd.Output and logs it without its stdout: for `bw`, whose output is a
// session key, a private key or a vault item.
func privateOutputOf(cmd *exec.Cmd) ([]byte, error) {
	return output(cmd, false)
}

func output(cmd *exec.Cmd, logStdout bool) ([]byte, error) {
	started := logNow()
	out, err := cmd.Output()
	var stderr []byte
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		stderr = ee.Stderr
	}
	if b, ok := cmd.Stderr.(*bytes.Buffer); ok {
		stderr = b.Bytes()
	}
	shown := out
	if !logStdout {
		shown = nil
	}
	logCmd(cmd, started, err, shown, stderr)
	return out, err
}

// combinedOf runs cmd like cmd.CombinedOutput and logs it.
func combinedOf(cmd *exec.Cmd) ([]byte, error) {
	started := logNow()
	out, err := cmd.CombinedOutput()
	logCmd(cmd, started, err, out, nil)
	return out, err
}

// runOf runs cmd with the stdio its caller attached (an interactive `sbx run`, a build) and logs its
// arguments, exit code and duration; the output went to the terminal.
func runOf(cmd *exec.Cmd) error {
	started := logNow()
	logf("start %s", quoteArgs(cmd.Args))
	err := cmd.Run()
	logCmd(cmd, started, err, nil, nil)
	return err
}

// loggingTransport logs each HTTP request: method, host and path (no query, no body), status, duration.
type loggingTransport struct{ next http.RoundTripper }

func (t loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	started := logNow()
	resp, err := t.next.RoundTrip(req)
	d := logNow().Sub(started).Seconds()
	if err != nil {
		logf("http %s %s%s  error: %v  %.3fs", req.Method, req.URL.Host, req.URL.Path, err, d)
	} else {
		logf("http %s %s%s  %d  %.3fs", req.Method, req.URL.Host, req.URL.Path, resp.StatusCode, d)
	}
	return resp, err
}

// newHTTPClient is the client for every GitHub call sbxup makes, logged.
func newHTTPClient() *http.Client {
	return &http.Client{Timeout: httpClient, Transport: loggingTransport{http.DefaultTransport}}
}

// stepMinShown is how long a step must take before its duration is printed.
var stepMinShown = time.Second

// slowStep is how long a step may take before sbxup adds sbx's own log to the run log (SBXT-026): the run
// log says how long sbx took, the daemon's log says what it was doing meanwhile.
var slowStep = 15 * time.Second

// daemonLogLines is how far back `sbx daemon logs --tail` reads. It must cover the whole slow step, not
// only its end: 100 lines held just the last 1.3 s of a 67 s start (SBXT-026, logs/lg2), since booting the
// VM alone writes about 60. What lies before the step is dropped again by daemonLinesSince.
const daemonLogLines = "5000"

// daemonLogMargin is how long before the step the daemon's lines are kept, for a request sent just before.
const daemonLogMargin = 2 * time.Second

// daemonLogMax caps what one slow step adds to the run log; the start and the end of the window are kept.
const daemonLogMax = 128 << 10

// sbxDaemonLogs reads the last lines of the sbx daemon's log (`sbx daemon logs`, sbx 0.55+). A variable
// for tests. Not through outputOf: its output is kept whole here, not trimmed to maxLoggedOutput.
var sbxDaemonLogs = func() ([]byte, error) {
	return exec.Command("sbx", "daemon", "logs", "--tail", daemonLogLines).Output()
}

// daemonVersionField is the sbx version the daemon repeats on every line; the run log has it once already.
var daemonVersionField = regexp.MustCompile(`,"version":"[^"]*"|"version":"[^"]*",`)

// daemonLinesSince keeps the daemon's lines from since on. A line is one JSON object whose "time" is
// RFC 3339 in the host's zone (`"2026-12-02T08:13:53.69+07:00"`); a line without a readable time belongs
// to the line before it. oldest is the time of the first line read, so the log can say whether the tail
// reached back to the start of the step.
func daemonLinesSince(out string, since time.Time) (kept []string, total int, oldest time.Time) {
	keep := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		total++
		var rec struct {
			Time string `json:"time"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil {
			if t, err := time.Parse(time.RFC3339Nano, rec.Time); err == nil {
				if oldest.IsZero() {
					oldest = t
				}
				keep = !t.Before(since)
			}
		}
		if keep {
			kept = append(kept, daemonVersionField.ReplaceAllString(line, ""))
		}
	}
	return kept, total, oldest
}

// logDaemonAfterSlow adds the daemon's log lines written during what just ended to the run log, when it
// took slowStep or longer. Only with a run log and sbx 0.55+; nothing is printed on the screen, and a
// failure is a log line.
func logDaemonAfterSlow(what string, d time.Duration) {
	if curLog == nil || d < slowStep || !sbxAtLeast([3]int{0, 55, 0}) {
		return
	}
	started := logNow()
	since := started.Add(-d - daemonLogMargin)
	out, err := sbxDaemonLogs()
	if err != nil {
		logf("sbx daemon logs after %q (%.1fs): %v", what, d.Seconds(), err)
		return
	}
	kept, total, oldest := daemonLinesSince(string(out), since)
	reach := "the tail starts before the step"
	if oldest.IsZero() {
		reach = "no line with a time"
	} else if oldest.After(since) {
		reach = fmt.Sprintf("the tail starts %.1fs into the step, the beginning is missing", oldest.Sub(since).Seconds())
	}
	s := strings.Join(kept, "\n")
	if len(s) > daemonLogMax {
		s = s[:daemonLogMax/2] + "\n…(" + strconv.Itoa(len(s)-daemonLogMax) + " bytes left out)…\n" + s[len(s)-daemonLogMax/2:]
	}
	logf("sbx daemon logs after %q took %.1fs (read in %.3fs): %d of %d lines since %s; %s:\n%s", what,
		d.Seconds(), logNow().Sub(started).Seconds(), len(kept), total, since.Format("15:04:05.000Z07:00"), reach, s)
}

// step prints what sbxup is about to do, so a slow step is not a frozen screen, and returns the
// function that ends it: it logs the duration and, when the step took stepMinShown or longer, prints it.
func step(label string) func() {
	fmt.Printf("%s…\n", label)
	logf("step: %s", label)
	started := logNow()
	return func() {
		d := logNow().Sub(started)
		logf("step: %s: %.3fs", label, d.Seconds())
		if d >= stepMinShown {
			fmt.Printf("%s: done (%.1fs)\n", label, d.Seconds())
		}
		logDaemonAfterSlow(label, d)
	}
}
