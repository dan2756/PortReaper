package main

import (
	"bytes"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dan2756/portkill/internal/sockets"
)

// fakeSystem is a Backend plus a kill function: processes go away (and
// release their ports) when signalled, unless told otherwise.
type fakeSystem struct {
	mu        sync.Mutex
	listeners []sockets.Listener
	sent      []string     // "pid SIGNAME" in order
	stubborn  map[int]bool // ignore everything but SIGKILL
	denied    map[int]bool // kill fails with EPERM
	fail      map[int]error
	vanished  map[int]bool             // still listed, but gone before the signal
	successor map[int]sockets.Listener // replaces the process when it is signalled
	hides     bool                     // other users' sockets are invisible
	euid      int                      // who portkill runs as; root unless set
	self      int                      // portkill's own pid
}

func (f *fakeSystem) Name() string { return "fake" }

func (f *fakeSystem) HidesOtherUsers() bool { return f.hides }

func (f *fakeSystem) Listeners(sockets.Options) ([]sockets.Listener, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sockets.Listener(nil), f.listeners...), nil
}

func (f *fakeSystem) kill(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denied[pid] {
		return syscall.EPERM
	}
	if err := f.fail[pid]; err != nil {
		return err
	}
	if f.vanished[pid] {
		f.dropLocked(pid)
		return syscall.ESRCH
	}
	alive := false
	for _, l := range f.listeners {
		alive = alive || l.PID == pid
	}
	if !alive {
		return syscall.ESRCH
	}
	f.sent = append(f.sent, strings.Join([]string{strconv.Itoa(pid), signalName(sig)}, " "))
	if sig != syscall.SIGKILL && f.stubborn[pid] {
		return nil
	}
	next, replaced := f.successor[pid]
	f.dropLocked(pid)
	if replaced && sig != syscall.SIGKILL {
		f.listeners = append(f.listeners, next)
	}
	return nil
}

func (f *fakeSystem) dropLocked(pid int) {
	kept := f.listeners[:0]
	for _, l := range f.listeners {
		if l.PID != pid {
			kept = append(kept, l)
		}
	}
	f.listeners = kept
}

type result struct {
	code           int
	stdout, stderr string
	sent           []string
}

func runFake(t *testing.T, f *fakeSystem, stdin string, interactive bool, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	a := &app{
		backend:     f,
		stdin:       strings.NewReader(stdin),
		stdout:      &stdout,
		stderr:      &stderr,
		interactive: interactive,
		kill:        f.kill,
		// Listeners in these tests can carry a start time. Keep that path
		// on the fake, or signalIfSame would signal a real pid.
		signalChecked: func(pid int, _ uint64, sig syscall.Signal) error {
			return f.kill(pid, sig)
		},
		poll: time.Millisecond,
		self: f.self,
		euid: f.euid,
	}
	code := a.run(args)
	return result{code, stdout.String(), stderr.String(), f.sent}
}

func node(pid, port int) sockets.Listener {
	return sockets.Listener{
		Proto: "tcp", Addr: "127.0.0.1:" + strconv.Itoa(port), Port: port,
		PID: pid, UID: 1000, User: "dj", Name: "node", Command: "node server.js",
	}
}

func (r result) expect(t *testing.T, code int, sent []string, stdout ...string) {
	t.Helper()
	if r.code != code {
		t.Errorf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", r.code, code, r.stdout, r.stderr)
	}
	if strings.Join(r.sent, ", ") != strings.Join(sent, ", ") {
		t.Errorf("signals sent = %v, want %v", r.sent, sent)
	}
	for _, s := range stdout {
		if !strings.Contains(r.stdout+r.stderr, s) {
			t.Errorf("output doesn't mention %q:\n%s%s", s, r.stdout, r.stderr)
		}
	}
}

func TestHelpExitStatus(t *testing.T) {
	r := runFake(t, &fakeSystem{}, "", false, "--help")
	if r.code != exitOK {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	for _, s := range []string{
		"--wait 0 (without --force)",
		"--json and --dry-run",
		"stdin isn't a terminal",
		"required when stdin isn't a terminal",
	} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("help missing %q\n%s", s, r.stdout)
		}
	}
}

func TestKillFreesPort(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000), node(200, 8080)}}
	runFake(t, f, "", false, "-y", "3000").
		expect(t, exitOK, []string{"100 SIGTERM"}, "sent SIGTERM to 100 (node)", "port 3000 is free")
}

func TestKillSeveralPorts(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000), node(200, 8001), node(200, 8002)}}
	r := runFake(t, f, "", false, "-y", "3000", "8000-8010")
	r.expect(t, exitOK, []string{"100 SIGTERM", "200 SIGTERM"},
		"port 3000 is free", "port 8001 is free", "port 8002 is free")
	if strings.Contains(r.stdout, "8000") {
		t.Errorf("ports that were already free shouldn't be reported:\n%s", r.stdout)
	}
}

func TestStillBusyWithoutForce(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}, stubborn: map[int]bool{100: true}}
	runFake(t, f, "", false, "-y", "--wait", "20ms", "3000").
		expect(t, exitFailed, []string{"100 SIGTERM"}, "port 3000 is still in use by 100 (node)")
}

func TestForceEscalatesToKill(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}, stubborn: map[int]bool{100: true}}
	runFake(t, f, "", false, "-yf", "-w", "20ms", "3000").
		expect(t, exitOK, []string{"100 SIGTERM", "100 SIGKILL"}, "still holds port 3000", "port 3000 is free")
}

func TestSignalFlags(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}}
	runFake(t, f, "", false, "-y9", "3000").expect(t, exitOK, []string{"100 SIGKILL"})

	f = &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}}
	runFake(t, f, "", false, "-y", "--signal", "int", "3000").expect(t, exitOK, []string{"100 SIGINT"})
}

func TestNoWait(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}, stubborn: map[int]bool{100: true}}
	r := runFake(t, f, "", false, "-y", "--wait", "0", "3000")
	r.expect(t, exitOK, []string{"100 SIGTERM"})
	if strings.Contains(r.stdout, "port 3000") {
		t.Errorf("--wait 0 shouldn't check the port:\n%s", r.stdout)
	}
}

func TestPermissionDenied(t *testing.T) {
	l := node(100, 22)
	l.User, l.Name = "root", "sshd"
	f := &fakeSystem{listeners: []sockets.Listener{l}, denied: map[int]bool{100: true}}
	runFake(t, f, "", false, "-y", "22").
		expect(t, exitFailed, nil, "permission denied sending SIGTERM to 100 (sshd, owned by root); try again with sudo")
}

func TestNothingListening(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}}
	runFake(t, f, "", false, "-y", "4000", "5000-5002").
		expect(t, exitNotFound, nil, "nothing listening on ports 4000 and 5000-5002")
}

func TestRefusesWithoutTerminal(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}}
	runFake(t, f, "y\n", false, "3000").expect(t, exitUsage, nil, "pass -y")
}

func TestPrompt(t *testing.T) {
	for answer, want := range map[string]int{"y\n": exitOK, "YES\n": exitOK, "n\n": exitFailed, "\n": exitFailed, "": exitFailed} {
		f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000), node(101, 3000)}}
		r := runFake(t, f, answer, true, "3000")
		if r.code != want {
			t.Errorf("answer %q: exit code %d, want %d", answer, r.code, want)
		}
		if !strings.Contains(r.stderr, "kill 2 processes? [y/N]") {
			t.Errorf("answer %q: no prompt in %q", answer, r.stderr)
		}
		if killed := len(r.sent) > 0; killed != (want == exitOK) {
			t.Errorf("answer %q: sent %v", answer, r.sent)
		}
	}
}

func TestRefusesPID1AndSelf(t *testing.T) {
	initd := node(1, 631)
	initd.Name, initd.UID, initd.User = "systemd", 0, "root"
	f := &fakeSystem{listeners: []sockets.Listener{initd, node(4242, 631), node(100, 631)}, self: 4242}
	r := runFake(t, f, "", false, "-y", "-w", "20ms", "631")
	r.expect(t, exitFailed, []string{"100 SIGTERM"},
		"refusing to kill pid 1 (systemd)", "refusing to kill portkill itself (pid 4242)",
		"port 631 is still in use by 1 (systemd, which portkill won't signal), 4242 (node, which portkill won't signal)")
	if strings.Contains(r.stderr, "new process") {
		t.Errorf("refused processes aren't new:\n%s", r.stderr)
	}

	f = &fakeSystem{listeners: []sockets.Listener{initd}}
	runFake(t, f, "", false, "-y", "631").expect(t, exitFailed, nil, "refusing to kill pid 1", "no process to kill")
}

func TestDryRun(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000), node(101, 3000)}}
	r := runFake(t, f, "", false, "--dry-run", "-f", "3000")
	r.expect(t, exitOK, nil, "would send SIGTERM to 100 (node)", "would send SIGTERM to 101 (node)", "and SIGKILL")
	if strings.Contains(r.stderr, "not a terminal") {
		t.Errorf("--dry-run shouldn't need a terminal:\n%s", r.stderr)
	}

	f = &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}}
	runFake(t, f, "", false, "-n9", "3000").expect(t, exitOK, nil, "would send SIGKILL to 100 (node)")
}

func TestWarnsAboutOtherUsers(t *testing.T) {
	sshd := node(812, 22)
	sshd.Name, sshd.UID, sshd.User = "sshd", 0, "root"
	f := &fakeSystem{listeners: []sockets.Listener{sshd, node(100, 3000)}, euid: 1000}
	r := runFake(t, f, "", false, "-n", "22", "3000")
	r.expect(t, exitOK, nil, "warning: 812 (sshd) belongs to root; you'll probably need sudo")
	if strings.Contains(r.stderr, "100 (node) belongs") {
		t.Errorf("own process flagged:\n%s", r.stderr)
	}

	// root can signal anything, so there's nothing to warn about.
	f = &fakeSystem{listeners: []sockets.Listener{sshd}}
	if r := runFake(t, f, "", false, "-n", "22"); strings.Contains(r.stderr, "warning") {
		t.Errorf("unexpected warning for root:\n%s", r.stderr)
	}
}

func TestHiddenOwner(t *testing.T) {
	hidden := sockets.Listener{Proto: "tcp", Addr: "0.0.0.0:22", Port: 22, UID: 0, User: "root"}
	f := &fakeSystem{listeners: []sockets.Listener{hidden}, euid: 1000}
	r := runFake(t, f, "", false, "-y", "22")
	r.expect(t, exitFailed, nil, "port 22 is held by a process of root that only root can see; try again with sudo")
	if !strings.Contains(r.stdout, "(owner not visible)") {
		t.Errorf("table should mark the hidden owner:\n%s", r.stdout)
	}

	f = &fakeSystem{listeners: []sockets.Listener{hidden}}
	r = runFake(t, f, "", false, "-y", "22")
	if strings.Contains(r.stderr, "sudo") || !strings.Contains(r.stderr, "another pid namespace") {
		t.Errorf("as root, don't suggest sudo:\n%s", r.stderr)
	}

	f = &fakeSystem{listeners: []sockets.Listener{hidden, node(100, 3000)}, euid: 1000}
	runFake(t, f, "", false, "--list").expect(t, exitOK, nil, "run with sudo to see who owns them")
}

func TestHiddenOwnersDifferentUsers(t *testing.T) {
	root := sockets.Listener{Proto: "tcp", Addr: "0.0.0.0:22", Port: 22, UID: 0, User: "root"}
	pg := sockets.Listener{Proto: "tcp", Addr: "127.0.0.1:5432", Port: 5432, UID: 105, User: "postgres"}
	f := &fakeSystem{listeners: []sockets.Listener{root, pg}, euid: 1000}
	r := runFake(t, f, "", false, "-n", "22", "5432")
	r.expect(t, exitFailed, nil, "ports 22 and 5432 are held by other users' processes that only root can see")
	if strings.Contains(r.stderr, "process of root") || strings.Contains(r.stderr, "process of postgres") {
		t.Errorf("warning named one of the users:\n%s", r.stderr)
	}

	// Same user on two sockets keeps the name.
	v6 := root
	v6.Proto, v6.Addr = "tcp6", "[::]:22"
	f = &fakeSystem{listeners: []sockets.Listener{root, v6}, euid: 1000}
	r = runFake(t, f, "", false, "-n", "22")
	if !strings.Contains(r.stderr, "port 22 is held by a process of root that only root can see") {
		t.Errorf("same user should be named:\n%s", r.stderr)
	}

	// As root, still don't pick the first user when they differ.
	f = &fakeSystem{listeners: []sockets.Listener{root, pg}}
	r = runFake(t, f, "", false, "-n", "22", "5432")
	if !strings.Contains(r.stderr, "owned by other users") || strings.Contains(r.stderr, "owned by root") {
		t.Errorf("root warning:\n%s", r.stderr)
	}
}

func TestAlreadyExited(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}, vanished: map[int]bool{100: true}}
	runFake(t, f, "", false, "-y", "3000").
		expect(t, exitOK, nil, "100 (node) already exited", "port 3000 is free")
}

func TestForceDoesNotKillReusedPID(t *testing.T) {
	orig := node(100, 3000)
	orig.HasStart, orig.StartTicks = true, 10
	next := node(100, 3000)
	next.HasStart, next.StartTicks = true, 99
	next.Name = "nginx"
	f := &fakeSystem{
		listeners: []sockets.Listener{orig},
		successor: map[int]sockets.Listener{100: next},
	}
	r := runFake(t, f, "", false, "-yf", "-w", "20ms", "3000")
	r.expect(t, exitFailed, []string{"100 SIGTERM"},
		"port 3000 is still in use by 100 (nginx, a new process; is something restarting it?)")
	if strings.Contains(r.stdout+r.stderr, "SIGKILL") {
		t.Errorf("a recycled pid must not be signalled:\n%s%s", r.stdout, r.stderr)
	}
}

func TestForceKillsWhenStartTimeMatches(t *testing.T) {
	orig := node(100, 3000)
	orig.HasStart, orig.StartTicks = true, 10
	f := &fakeSystem{listeners: []sockets.Listener{orig}, stubborn: map[int]bool{100: true}}
	runFake(t, f, "", false, "-yf", "-w", "20ms", "3000").
		expect(t, exitOK, []string{"100 SIGTERM", "100 SIGKILL"}, "still holds port 3000", "port 3000 is free")
}

func TestRestartedProcessIsNotForceKilled(t *testing.T) {
	f := &fakeSystem{
		listeners: []sockets.Listener{node(100, 3000)},
		successor: map[int]sockets.Listener{100: node(200, 3000)},
	}
	r := runFake(t, f, "", false, "-yf", "-w", "20ms", "3000")
	r.expect(t, exitFailed, []string{"100 SIGTERM"},
		"port 3000 is still in use by 200 (node, a new process; is something restarting it?)")
	if strings.Contains(r.stdout+r.stderr, "SIGKILL") {
		t.Errorf("the new process should not be signalled:\n%s%s", r.stdout, r.stderr)
	}
}

func TestHiddenHolderStaysBusy(t *testing.T) {
	hidden := sockets.Listener{Proto: "tcp", Addr: "0.0.0.0:22", Port: 22, UID: 0, User: "root"}
	f := &fakeSystem{listeners: []sockets.Listener{hidden, node(100, 3000)}, euid: 1000}
	runFake(t, f, "", false, "-y", "-w", "20ms", "22", "3000").
		expect(t, exitFailed, []string{"100 SIGTERM"},
			"port 3000 is free", "port 22 is still in use by a process we can't see")
}

func TestHintsWhenBackendHidesOtherUsers(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}, euid: 1000, hides: true}
	runFake(t, f, "", false, "22").
		expect(t, exitNotFound, nil, "nothing listening on port 22",
			"other users' processes are only visible with sudo")

	f = &fakeSystem{hides: true} // root
	r := runFake(t, f, "", false, "22")
	if r.code != exitNotFound || strings.Contains(r.stderr, "sudo") {
		t.Errorf("root should not be sent to sudo:\n%s", r.stderr)
	}
}

func TestKillUnexpectedError(t *testing.T) {
	f := &fakeSystem{listeners: []sockets.Listener{node(100, 3000)}, fail: map[int]error{100: syscall.EINVAL}}
	runFake(t, f, "", false, "-y", "3000").
		expect(t, exitFailed, nil, "sending SIGTERM to 100 (node): invalid argument")
}

func TestParseSignal(t *testing.T) {
	for in, want := range map[string]syscall.Signal{
		"TERM": syscall.SIGTERM, "sigkill": syscall.SIGKILL, "Int": syscall.SIGINT,
		"HUP": syscall.SIGHUP, "9": syscall.SIGKILL, "15": syscall.SIGTERM,
	} {
		got, err := parseSignal(in)
		if err != nil || got != want {
			t.Errorf("parseSignal(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "SIG", "STOP", "99", "-9"} {
		if _, err := parseSignal(in); err == nil {
			t.Errorf("parseSignal(%q) should fail", in)
		}
	}
}
