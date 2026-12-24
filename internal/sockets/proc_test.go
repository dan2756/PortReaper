package sockets

import (
	"encoding/binary"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeProc builds a procfs tree in a temp dir: the socket tables from
// testdata plus a few processes whose fds point at the sockets.
func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fds := func(pid int, links ...string) {
		t.Helper()
		dir := filepath.Join(root, fmt.Sprint(pid), "fd")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for i, l := range links {
			if err := os.Symlink(l, filepath.Join(dir, fmt.Sprint(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	tcp, err := os.ReadFile("testdata/proc_net_tcp")
	if err != nil {
		t.Fatal(err)
	}
	write("net/tcp", string(tcp)) // no tcp6: IPv6 disabled
	write("net/udp", "   sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops\n")
	write("self/status", "Name:\tportkill\n") // not a pid; must be skipped

	// node holds 127.0.0.1:3000 on two fds, plus some unrelated files.
	write("48213/status", "Name:\tnode\nPPid:\t48190\nUid:\t1000\t1000\t1000\t1000\n")
	write("48213/cmdline", "node\x00server.js\x00--port\x003000\x00")
	// starttime is field 22. The comm is in parentheses; the token after the
	// last ")" is field 3, so 4242 sits at index 19 of what follows.
	write("48213/stat", "48213 (node) S 48190 48213 48213 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 4242\n")
	fds(48213, "/dev/null", "pipe:[99]", "socket:[418877]", "socket:[418877]", "socket:[419102]")

	// Two resolved processes sharing the same listening socket.
	for _, pid := range []int{900, 901} {
		write(fmt.Sprintf("%d/status", pid), "Name:\tsystemd-resolve\nPPid:\t1\nUid:\t101\t101\t101\t101\n")
		write(fmt.Sprintf("%d/cmdline", pid), "/lib/systemd/systemd-resolved\x00")
		write(fmt.Sprintf("%d/stat", pid), fmt.Sprintf("%d (systemd-resolve) S 1 %d %d 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d\n", pid, pid, pid, 1000+pid))
		fds(pid, "socket:[19873]")
	}

	// sshd's fd directory is missing, as if we weren't allowed to read it.
	write("812/status", "Name:\tsshd\nPPid:\t1\nUid:\t0\t0\t0\t0\n")
	return root
}

func TestProcBackend(t *testing.T) {
	p := &Proc{Root: fakeProc(t), Order: binary.LittleEndian}
	ls, err := p.Listeners(Options{UDP: true})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range ls {
		got = append(got, fmt.Sprintf("%s %s pid=%d ppid=%d uid=%d name=%s cmd=%q", l.Proto, l.Addr, l.PID, l.PPID, l.UID, l.Name, l.Command))
	}
	want := []string{
		`tcp 127.0.0.53:53 pid=900 ppid=1 uid=101 name=systemd-resolve cmd="/lib/systemd/systemd-resolved"`,
		`tcp 127.0.0.53:53 pid=901 ppid=1 uid=101 name=systemd-resolve cmd="/lib/systemd/systemd-resolved"`,
		`tcp 0.0.0.0:22 pid=0 ppid=0 uid=0 name= cmd=""`,
		`tcp 127.0.0.1:3000 pid=48213 ppid=48190 uid=1000 name=node cmd="node server.js --port 3000"`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, l := range ls {
		if l.UID == 0 && l.User != "root" {
			t.Errorf("uid 0 should resolve to root, got %q", l.User)
		}
		switch l.PID {
		case 48213:
			if !l.HasStart || l.StartTicks != 4242 {
				t.Errorf("node start = %d (known %v), want 4242", l.StartTicks, l.HasStart)
			}
		case 900, 901:
			if !l.HasStart || l.StartTicks != uint64(1000+l.PID) {
				t.Errorf("pid %d start = %d (known %v), want %d", l.PID, l.StartTicks, l.HasStart, 1000+l.PID)
			}
		}
	}
}

func TestParseProcStatStart(t *testing.T) {
	// 20 tokens after the comm: state is field 3, starttime is field 22.
	const after = "S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 424242"
	for _, in := range []string{
		"99 (node) " + after + "\n",
		"99 (node (worker)) " + after + " 999 extra\n",
		"99 (weird) name) " + after + "\n",
	} {
		got, ok := ParseProcStatStart([]byte(in))
		if !ok || got != 424242 {
			t.Errorf("ParseProcStatStart(%q) = %d, %v; want 424242, true", in, got, ok)
		}
	}
	for _, in := range []string{"", "99 node S 1", "99 (node) S 1 2\n", "99 (node) S " + "1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 no"} {
		if _, ok := ParseProcStatStart([]byte(in)); ok {
			t.Errorf("ParseProcStatStart(%q) should fail", in)
		}
	}
	// A start time of 0 is real (the process began at boot), not "unknown".
	got, ok := ParseProcStatStart([]byte("1 (init) S 0 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 0\n"))
	if !ok || got != 0 {
		t.Errorf("start time 0 = %d, %v; want 0, true", got, ok)
	}
}

func TestCheckedProc(t *testing.T) {
	stat := func(start uint64) []byte {
		return []byte(fmt.Sprintf("1 (node) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 %d\n", start))
	}
	gone := fs.ErrNotExist
	denied := fs.ErrPermission

	start, has, alive := checkedProc(stat(10), nil, stat(10), nil, nil, nil)
	if !alive || !has || start != 10 {
		t.Fatalf("stable process = %d, has %v, alive %v", start, has, alive)
	}
	// A start time of 0 means the process began at boot, not "unknown".
	start, has, alive = checkedProc(stat(0), nil, stat(0), nil, nil, nil)
	if !alive || !has || start != 0 {
		t.Fatalf("start time 0 = %d, has %v, alive %v", start, has, alive)
	}
	if _, _, alive := checkedProc(stat(10), nil, stat(99), nil, nil, nil); alive {
		t.Fatal("a pid whose start time changed was kept")
	}
	for _, tc := range []struct {
		name                                  string
		stat1Err, stat2Err, statusErr, cmdErr error
	}{
		{"stat gone", nil, gone, nil, nil},
		{"no stat", gone, gone, nil, nil},
		{"status gone", nil, nil, gone, nil},
		{"cmdline gone", nil, nil, nil, gone},
	} {
		if _, _, alive := checkedProc(stat(10), tc.stat1Err, stat(10), tc.stat2Err, tc.statusErr, tc.cmdErr); alive {
			t.Errorf("%s: process was kept", tc.name)
		}
	}
	start, has, alive = checkedProc(nil, denied, nil, denied, nil, nil)
	if !alive || has || start != 0 {
		t.Fatalf("unreadable stat = %d, has %v, alive %v; want kept without a start time", start, has, alive)
	}
}

func TestProcSkipsProcessMissingStat(t *testing.T) {
	root := fakeProc(t)
	if err := os.Remove(filepath.Join(root, "48213", "stat")); err != nil {
		t.Fatal(err)
	}
	ls, err := (&Proc{Root: root, Order: binary.LittleEndian}).Listeners(Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.PID == 48213 || l.Port == 3000 {
			t.Fatalf("process without stat was listed: %+v", l)
		}
	}
	var shared bool
	for _, l := range ls {
		if l.PID == 900 {
			shared = true
		}
	}
	if !shared {
		t.Fatal("a live process was dropped along with the one missing stat")
	}
}

func TestProcKeepsProcessWhenStatUnreadable(t *testing.T) {
	root := fakeProc(t)
	stat := filepath.Join(root, "48213", "stat")
	if err := os.Chmod(stat, 0); err != nil {
		t.Fatal(err)
	}
	ls, err := (&Proc{Root: root, Order: binary.LittleEndian}).Listeners(Options{})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, l := range ls {
		if l.PID != 48213 {
			continue
		}
		found = true
		if l.HasStart {
			t.Errorf("unreadable stat set a start time: %+v", l)
		}
		if l.Name != "node" || l.Command != "node server.js --port 3000" {
			t.Errorf("process identity = %+v", l)
		}
	}
	if !found {
		t.Fatal("process with an unreadable stat was dropped")
	}
}

func TestProcSkipsExitedProcess(t *testing.T) {
	root := fakeProc(t)
	// A listener whose only fd was seen, and whose process then exited
	// before its name or start time could be read. 0x1F90 is port 8080.
	extra := "   6: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 999001 1 0000000000000000 100 0 0 10 0\n"
	f, err := os.OpenFile(filepath.Join(root, "net/tcp"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(extra); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "5150", "fd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[999001]", filepath.Join(dir, "0")); err != nil {
		t.Fatal(err)
	}

	ls, err := (&Proc{Root: root, Order: binary.LittleEndian}).Listeners(Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.Port == 8080 || l.PID == 5150 {
			t.Fatalf("exited process was listed: %+v", l)
		}
	}
	var live bool
	for _, l := range ls {
		if l.PID == 48213 && l.HasStart {
			live = true
		}
	}
	if !live {
		t.Fatal("live process was dropped along with the exited one")
	}
}

func TestProcDropsClosedSockets(t *testing.T) {
	p := &Proc{Root: fakeProc(t), Order: binary.LittleEndian}
	socks, err := p.readTables(Options{})
	if err != nil {
		t.Fatal(err)
	}
	// A socket from an earlier read whose process has exited since: it has
	// no owner and is no longer in the table. sshd's socket has no visible
	// owner either, but it's still there.
	gone := tableSocket{procSocket{addr: netip.MustParseAddrPort("127.0.0.1:41220"), inode: 777}, "tcp"}
	var got []string
	for _, s := range p.dropClosed(append(socks, gone), Options{}) {
		got = append(got, s.addr.String())
	}
	if g, w := strings.Join(got, " "), "127.0.0.53:53 0.0.0.0:22 127.0.0.1:3000"; g != w {
		t.Errorf("kept %s, want %s", g, w)
	}
}

func TestProcDropsReusedInode(t *testing.T) {
	p := &Proc{Root: fakeProc(t), Order: binary.LittleEndian}
	socks, err := p.readTables(Options{})
	if err != nil {
		t.Fatal(err)
	}
	// inode 22140 is 0.0.0.0:22 and has no visible owner. A stale first
	// read can still hold that inode against another address or protocol
	// after the socket was freed and the inode reused.
	stale := []tableSocket{
		{procSocket{addr: netip.MustParseAddrPort("127.0.0.1:9"), inode: 22140}, "tcp"},
		{procSocket{addr: netip.MustParseAddrPort("0.0.0.0:22"), inode: 22140}, "udp"},
	}
	var got []string
	for _, s := range p.dropClosed(append(socks, stale...), Options{}) {
		got = append(got, s.proto+" "+s.addr.String())
	}
	if g, w := strings.Join(got, " "), "tcp 127.0.0.53:53 tcp 0.0.0.0:22 tcp 127.0.0.1:3000"; g != w {
		t.Errorf("kept %s, want %s", g, w)
	}
}

func TestProcDropsOwnedSocketWhenInodeMoves(t *testing.T) {
	root := fakeProc(t)
	p := &Proc{Root: root, Order: binary.LittleEndian}
	socks, err := p.readTables(Options{})
	if err != nil {
		t.Fatal(err)
	}
	// node still holds inode 418877, but the socket was rebound to another
	// port and the inode reused. The first read's 127.0.0.1:3000 row must
	// not keep that owner: a later kill of port 3000 would hit node.
	tcp := filepath.Join(root, "net/tcp")
	b, err := os.ReadFile(tcp)
	if err != nil {
		t.Fatal(err)
	}
	moved := strings.Replace(string(b), "0100007F:0BB8", "0100007F:0FA0", 1) // 3000 -> 4000
	if moved == string(b) {
		t.Fatal("fixture no longer has node on port 3000")
	}
	if err := os.WriteFile(tcp, []byte(moved), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range p.dropClosed(socks, Options{}) {
		got = append(got, s.addr.String())
	}
	if g, w := strings.Join(got, " "), "127.0.0.53:53 0.0.0.0:22"; g != w {
		t.Errorf("kept %s, want %s", g, w)
	}
}

func TestStillBoundKeepsDistinctInodeZeroSockets(t *testing.T) {
	a := tableSocket{procSocket{addr: netip.MustParseAddrPort("0.0.0.0:22"), inode: 0}, "tcp"}
	b := tableSocket{procSocket{addr: netip.MustParseAddrPort("0.0.0.0:80"), inode: 0}, "tcp"}
	got := stillBound([]tableSocket{a, b}, []tableSocket{a, b})
	if len(got) != 2 {
		t.Fatalf("kept %d inode-0 sockets, want 2: %+v", len(got), got)
	}
}

func TestProcBackendMissingTable(t *testing.T) {
	p := &Proc{Root: t.TempDir()}
	if _, err := p.Listeners(Options{}); err == nil {
		t.Fatal("expected an error without /proc/net/tcp")
	}
}
