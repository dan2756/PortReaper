package sockets

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Proc finds listening sockets by reading a Linux procfs: the socket tables
// in /proc/net, then every /proc/<pid>/fd to see which process owns which
// socket inode.
type Proc struct {
	Root  string           // procfs mount point; "/proc" when empty
	Order binary.ByteOrder // byte order of /proc/net addresses; the host's when nil
}

// Name implements Backend.
func (p *Proc) Name() string { return "/proc" }

type procTable struct {
	file     string
	proto    string
	udp      bool
	optional bool // the IPv6 tables are missing when IPv6 is disabled
}

var procTables = []procTable{
	{"net/tcp", "tcp", false, false},
	{"net/tcp6", "tcp6", false, true},
	{"net/udp", "udp", true, false},
	{"net/udp6", "udp6", true, true},
}

type tableSocket struct {
	procSocket
	proto string
}

// Listeners implements Backend.
func (p *Proc) Listeners(opts Options) ([]Listener, error) {
	socks, err := p.readTables(opts)
	if err != nil || len(socks) == 0 {
		return nil, err
	}
	want := make(map[uint64]bool)
	for _, s := range socks {
		if s.inode != 0 {
			want[s.inode] = true
		}
	}

	owners := p.socketOwners(want)
	socks = p.dropClosed(socks, opts)
	users := userCache{}
	procs := map[int]procInfo{}
	gone := map[int]bool{}
	var out []Listener
	for _, s := range socks {
		base := Listener{
			Proto: s.proto,
			Addr:  s.addr.String(),
			Port:  int(s.addr.Port()),
			UID:   s.uid,
		}
		pids := owners[s.inode]
		if len(pids) == 0 {
			// The socket exists but its owner's fds aren't readable
			// (another user's process and we aren't root).
			base.User = users.name(s.uid)
			out = append(out, base)
			continue
		}
		for _, pid := range pids {
			if gone[pid] {
				continue
			}
			info, ok := procs[pid]
			if !ok {
				var alive bool
				info, alive = p.process(pid)
				if !alive {
					// The process exited, or the pid was reused, while we
					// read it. Keeping the pid would let a later kill hit
					// whatever has that number now.
					gone[pid] = true
					continue
				}
				procs[pid] = info
			}
			l := base
			l.PID = pid
			l.PPID = info.ppid
			l.Name = info.name
			l.Command = info.cmdline
			if l.Command == "" {
				l.Command = info.name
			}
			if info.uid >= 0 {
				l.UID = info.uid
			}
			l.User = users.name(l.UID)
			l.StartTicks = info.start
			l.HasStart = info.hasStart
			out = append(out, l)
		}
	}
	return out, nil
}

// readTables reads the socket tables that opts asks for.
func (p *Proc) readTables(opts Options) ([]tableSocket, error) {
	var socks []tableSocket
	for _, t := range procTables {
		if t.udp && !opts.UDP {
			continue
		}
		ss, err := p.readTable(t.file, t.udp)
		if err != nil {
			if t.optional && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, s := range ss {
			socks = append(socks, tableSocket{s, t.proto})
		}
	}
	return socks, nil
}

// dropClosed reads the tables again and drops rows that are no longer the
// same socket. A process that exits while socketOwners walks /proc leaves
// its socket in the tables read before but no fd to find it by; that socket
// is being freed, not held by a process portkill can't see. An inode still
// in the table but bound to a different address was freed and reused, so
// the row from the first read is not that socket either, even when the
// walk found a process holding the reused inode. Keeping that row would
// report the new owner on the old port.
func (p *Proc) dropClosed(socks []tableSocket, opts Options) []tableSocket {
	again, err := p.readTables(opts)
	if err != nil {
		return socks
	}
	return stillBound(socks, again)
}

// stillBound keeps sockets from first that the second read still shows at
// the same inode, address and protocol. Inode 0 is not unique (the kernel
// uses it when the real inode is hidden), so identity has to include the
// address.
func stillBound(first, second []tableSocket) []tableSocket {
	type id struct {
		inode uint64
		addr  netip.AddrPort
		proto string
	}
	live := make(map[id]bool, len(second))
	for _, s := range second {
		live[id{s.inode, s.addr, s.proto}] = true
	}
	return slices.DeleteFunc(first, func(s tableSocket) bool {
		return !live[id{s.inode, s.addr, s.proto}]
	})
}

func (p *Proc) root() string {
	if p.Root == "" {
		return "/proc"
	}
	return p.Root
}

func (p *Proc) order() binary.ByteOrder {
	if p.Order == nil {
		return binary.NativeEndian
	}
	return p.Order
}

func (p *Proc) readTable(name string, udp bool) ([]procSocket, error) {
	f, err := os.Open(filepath.Join(p.root(), name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ss, err := parseProcNet(f, udp, p.order())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	return ss, nil
}

// socketOwners walks /proc/<pid>/fd and returns, for every wanted socket
// inode, the pids that have it open. Processes whose fds we can't read are
// skipped.
func (p *Proc) socketOwners(want map[uint64]bool) map[uint64][]int {
	owners := make(map[uint64][]int)
	entries, err := os.ReadDir(p.root())
	if err != nil {
		return owners
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		fdDir := filepath.Join(p.root(), e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue // exited, or not ours to look at
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			inode, ok := socketInode(link)
			if !ok || !want[inode] {
				continue
			}
			pids := owners[inode]
			if len(pids) > 0 && pids[len(pids)-1] == pid {
				continue // same socket on another fd of this process
			}
			owners[inode] = append(pids, pid)
		}
	}
	return owners
}

// socketInode extracts the inode from an fd link such as "socket:[41234]".
func socketInode(link string) (uint64, bool) {
	s, ok := strings.CutPrefix(link, "socket:[")
	if !ok {
		return 0, false
	}
	s, ok = strings.CutSuffix(s, "]")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

type procInfo struct {
	name     string
	cmdline  string
	ppid     int
	uid      int
	start    uint64
	hasStart bool
}

// process reads one process. alive is false when the process exited during
// the read or its pid was taken by someone else. A live process always has
// status, cmdline and stat; a permission error is not "gone".
func (p *Proc) process(pid int) (info procInfo, alive bool) {
	dir := filepath.Join(p.root(), strconv.Itoa(pid))
	statPath := filepath.Join(dir, "stat")
	// stat is read twice, around the other files, so a pid recycled in
	// between shows up as two different start times.
	stat1, stat1Err := os.ReadFile(statPath)

	info.uid = -1
	f, statusErr := os.Open(filepath.Join(dir, "status"))
	if statusErr == nil {
		info = parseStatus(f)
		f.Close()
	}

	cmdline, cmdlineErr := os.ReadFile(filepath.Join(dir, "cmdline"))
	if cmdlineErr == nil {
		info.cmdline = parseCmdline(cmdline)
	}

	stat2, stat2Err := os.ReadFile(statPath)
	start, hasStart, alive := checkedProc(stat1, stat1Err, stat2, stat2Err, statusErr, cmdlineErr)
	if !alive {
		return procInfo{}, false
	}
	info.start = start
	info.hasStart = hasStart
	return info, true
}

// checkedProc reports whether the process those reads describe is still the
// one the read started on. A file that disappeared means it exited. Two
// different start times mean the pid was reused. A permission error leaves
// the process in the result, without a start time when stat could not be read.
func checkedProc(stat1 []byte, stat1Err error, stat2 []byte, stat2Err error, statusErr, cmdlineErr error) (start uint64, hasStart, alive bool) {
	for _, err := range []error{stat1Err, stat2Err, statusErr, cmdlineErr} {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, false
		}
	}
	var s1, s2 uint64
	var ok1, ok2 bool
	if stat1Err == nil {
		s1, ok1 = ParseProcStatStart(stat1)
	}
	if stat2Err == nil {
		s2, ok2 = ParseProcStatStart(stat2)
	}
	if ok1 && ok2 && s1 != s2 {
		return 0, false, false
	}
	if ok2 {
		return s2, true, true
	}
	if ok1 {
		return s1, true, true
	}
	return 0, false, true
}

// ParseProcStatStart returns the starttime field of a /proc/<pid>/stat
// file, in clock ticks since boot. The comm field is wrapped in parentheses
// and may itself contain spaces and parentheses, so the fields after the
// last ")" are what count: the first of those is state (field 3) and
// starttime is field 22.
func ParseProcStatStart(b []byte) (uint64, bool) {
	r := bytes.LastIndexByte(b, ')')
	if r < 0 || r+2 >= len(b) {
		return 0, false
	}
	fields := bytes.Fields(b[r+2:])
	const startIndex = 22 - 3 // field 22, with field 3 at index 0
	if len(fields) <= startIndex {
		return 0, false
	}
	n, err := strconv.ParseUint(string(fields[startIndex]), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// parseStatus pulls the process name, parent pid and effective uid out of
// /proc/<pid>/status.
func parseStatus(r io.Reader) procInfo {
	info := procInfo{uid: -1}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "Name":
			info.name = printable(val)
		case "PPid":
			info.ppid, _ = strconv.Atoi(val)
		case "Uid":
			// real, effective, saved, filesystem
			if f := strings.Fields(val); len(f) >= 2 {
				if uid, err := strconv.Atoi(f[1]); err == nil {
					info.uid = uid
				}
			}
		}
	}
	return info
}

// parseCmdline turns the NUL-separated /proc/<pid>/cmdline into a single
// space-separated string, with anything that doesn't print escaped. Kernel
// threads have an empty cmdline.
func parseCmdline(b []byte) string {
	b = bytes.TrimRight(b, "\x00")
	return printable(strings.TrimSpace(string(bytes.ReplaceAll(b, []byte{0}, []byte{' '}))))
}
