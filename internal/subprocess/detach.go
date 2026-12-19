package subprocess

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// Detach starts command in a session of its own, which outlives this
// process, and lets it go, returning its process's ID. The worker starts
// with its standard input, output and error and its ExtraFiles, nothing
// else: a descriptor this process inherited open across exec, as a
// wrapper's lock held through `flock <file> dockhand ...` is, is marked
// close-on-exec first, so the lock ends with the command and not with the
// worker it detached (#396). The files a caller hands a child on purpose
// go as ExtraFiles, which exec gives it whatever their flag.
func Detach(command *exec.Cmd) (int, error) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setsid = true
	if err := closeInheritedOnExec(); err != nil {
		return 0, err
	}
	if err := command.Start(); err != nil {
		return 0, err
	}
	pid := command.Process.Pid
	return pid, command.Process.Release()
}

// closeInheritedOnExec marks close-on-exec every descriptor above
// standard error that isn't. Go opens its own so; one that isn't came from
// the process that started this one. The listing is read by name alone: a
// stat of each entry fails on a kqueue's descriptor on macOS. Forks wait
// while it runs, so none takes the listing's own descriptor before Go
// marks it. A process whose descriptors can't be listed starts no worker,
// which would hold them.
func closeInheritedOnExec() error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	var dir *os.File
	var err error
	for _, path := range []string{"/proc/self/fd", "/dev/fd"} {
		if dir, err = os.Open(path); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("listing this process's descriptors: %w", err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("listing this process's descriptors: %w", err)
	}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil || fd <= 2 || fd == int(dir.Fd()) {
			continue
		}
		// Only an inheritable descriptor is touched: the files dockhand
		// opens itself, a carried launch lock among them, are already
		// close-on-exec and reach a child as its ExtraFiles.
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
		if errno != 0 || flags&syscall.FD_CLOEXEC != 0 {
			continue
		}
		syscall.CloseOnExec(fd)
	}
	return nil
}
