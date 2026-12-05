package procid

import (
	"os"
	"strconv"
	"strings"
)

// Named lists the processes, other than this one, whose program is named
// name, from /proc. The kernel keeps a program's name to its first 15
// bytes, so name is compared to that much of it. A program that has ended
// but whose parent hasn't yet collected it (state Z) isn't listed; nor, as
// near as /proc tells, is a child that hasn't yet exec'd its own program:
// the kernel flags one until it execs (#371).
func Named(name string) ([]Process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	if len(name) > 15 {
		name = name[:15]
	}
	self := os.Getpid()
	var named []Process
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		comm, err := os.ReadFile("/proc/" + entry.Name() + "/comm")
		if err != nil || strings.TrimSuffix(string(comm), "\n") != name {
			continue
		}
		if ended(pid) || unexeced(pid) {
			continue
		}
		start, err := Start(pid)
		if err != nil {
			continue
		}
		named = append(named, Process{PID: pid, Start: start})
	}
	return named, nil
}

// ended says whether the process has ended and waits for its parent to
// collect it: state Z, the field after the parenthesized name in
// /proc/<pid>/stat. A process gone already has ended too.
func ended(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	text := string(stat)
	end := strings.LastIndexByte(text, ')')
	fields := strings.Fields(text[end+1:])
	return end < 0 || len(fields) == 0 || fields[0] == "Z"
}

// unexeced says whether a process hasn't yet exec'd its own program, by
// the kernel's PF_FORKNOEXEC flag, the flags field of /proc/<pid>/stat.
func unexeced(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	text := string(stat)
	end := strings.LastIndexByte(text, ')')
	if end < 0 {
		return false
	}
	// state, ppid, pgrp, session, tty_nr, tpgid, flags.
	fields := strings.Fields(text[end+1:])
	if len(fields) < 7 {
		return false
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	return err == nil && flags&forkNoExec != 0
}

// forkNoExec is PF_FORKNOEXEC, set on a forked process until it execs
// (include/linux/sched.h).
const forkNoExec = 0x00000040

// Arguments are the command line a process was started with, its program
// first, from /proc/<pid>/cmdline.
func Arguments(pid int) ([]string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), nil
}
