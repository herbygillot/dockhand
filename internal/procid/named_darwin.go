package procid

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strconv"

	"golang.org/x/sys/unix"
)

// Named lists the processes on this Mac, other than this one, whose program
// is named name, from the system's own process table (kern.proc.all). The
// kernel keeps a program's name to its first 16 bytes, so name is compared
// to that much of it. A program that has ended but whose parent hasn't yet
// collected it (a zombie) is still in the table, under its name, and isn't
// listed: it runs nothing, holds nothing, and can't be ended by a kill.
// Nor is a child that hasn't yet exec'd its own program, which carries its
// parent's name until it does: a dockhand's git, between fork and exec,
// was named in a migration's refusal and gone when looked for (#371).
const (
	// zombie is the process state of a program that has ended and waits
	// for its parent to collect it (SZOMB, in sys/proc.h).
	zombie = 5
	// execd is the flag the kernel sets on a process once it has called
	// exec, as every program started by name has (P_EXEC, in sys/proc.h).
	execd = 0x4000
)

func Named(name string) ([]Process, error) {
	infos, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	want := []byte(name)
	if len(want) > 16 {
		want = want[:16]
	}
	self := unix.Getpid()
	var named []Process
	for _, info := range infos {
		comm := info.Proc.P_comm[:]
		if end := bytes.IndexByte(comm, 0); end >= 0 {
			comm = comm[:end]
		}
		pid := int(info.Proc.P_pid)
		if pid == self || !running(info) || !bytes.Equal(comm, want) {
			continue
		}
		start := info.Proc.P_starttime
		named = append(named, Process{PID: pid, Start: "darwin:" + strconv.FormatInt(int64(start.Sec), 10) + "." + strconv.FormatInt(int64(start.Usec), 10)})
	}
	return named, nil
}

// running says whether a process in the table runs a program of its own:
// it hasn't ended, and it has exec'd.
func running(info unix.KinfoProc) bool {
	return info.Proc.P_stat != zombie && info.Proc.P_flag&execd != 0
}

// Arguments are the command line a process was started with, its program
// first, from the kernel (kern.procargs2): a count of the arguments, the
// executable's path, padding, and then each argument. Another user's
// process isn't readable.
func Arguments(pid int) ([]string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 {
		return nil, errors.New("procid: short process arguments")
	}
	count := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	// The executable's path, then the NULs padding it.
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return nil, errors.New("procid: malformed process arguments")
	}
	rest = bytes.TrimLeft(rest[end:], "\x00")
	args := make([]string, 0, count)
	for len(args) < count {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			return nil, errors.New("procid: malformed process arguments")
		}
		args = append(args, string(rest[:end]))
		rest = rest[end+1:]
	}
	return args, nil
}
