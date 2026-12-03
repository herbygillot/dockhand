package local

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/buildenv"
	"github.com/herbygillot/dockhand/internal/buildenv/starter"
	"github.com/herbygillot/dockhand/internal/filelock"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

// A root build's guest killed by a signal dockhand didn't send isn't tried
// again, whichever process the kill reached and however the sudo between
// the guest and the starter said it: as its command's signal raised
// again, or, as a sudo in a terminal's session did, as a status of 128
// and the signal's number; in either launch, a session of the starter's
// own or a group in the terminal's (architecture's ruling on rc3's G9,
// 2026-12-03). The guest leads a group of its own, as G9's did. What a
// real sudo does with the terminal's pty, only the M1's G9 shows, under a
// rule that asks the password and under NOPASSWD.
func TestARootGuestKilledAnyWayIsntTriedAgain(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/usr/bin/perl"); err != nil {
		t.Skip("perl makes the guest's group")
	}
	sudos := map[string]string{
		"raises the signal": "#!/bin/sh\nshift\n\"$@\"\nstatus=$?\n[ \"$status\" -gt 128 ] && kill -$((status - 128)) $$\nexit $status\n",
		"says a status":     "#!/bin/sh\nshift\n\"$@\"\nexit $?\n",
	}
	type target struct {
		name   string
		signal syscall.Signal
	}
	targets := []target{
		{"the guest", syscall.SIGKILL}, {"the guest's group", syscall.SIGKILL}, {"the sudo", syscall.SIGKILL},
		{"the starter", syscall.SIGKILL}, {"the starter's group", syscall.SIGKILL},
		{"the guest", syscall.SIGTERM}, {"the guest's group", syscall.SIGTERM}, {"the sudo", syscall.SIGTERM},
	}
	for _, group := range []bool{false, true} {
		for sudoName, sudoScript := range sudos {
			for _, kill := range targets {
				name := fmt.Sprintf("in session %v, a sudo that %s, %s sent %v", group, sudoName, kill.name, kill.signal)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					run, guest := rootGuest(t, group, sudoScript)
					pid := map[string]int{
						"the guest": guest, "the guest's group": -guest,
						"the sudo": childOf(t, run.starter.Process.Pid), "the starter": run.starter.Process.Pid,
						"the starter's group": -run.starter.Process.Pid,
					}[kill.name]
					require.NoError(t, syscall.Kill(pid, kill.signal))
					run.err = run.starter.Wait()
					err := run.ended("/opt/local")
					require.Error(t, err)
					require.True(t, buildenv.SaysWhyNotTried(err), "%v", err)
					require.Contains(t, err.Error(), "was killed by a signal dockhand didn't send")
				})
			}
		}
	}
}

// A root build's guest that ended with a status no kill explains isn't
// tried again either: root is tried again only for a cause known to be
// the environment's. As the person, a crash is tried again; a stop another
// dockhand asked of the starter is its own.
func TestARootGuestsUnexplainedEndIsntTriedAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, starter.EndName), []byte(`{"exit":1}`), 0o644))
	crashed := exec.Command("/bin/sh", "-c", "exit 1").Run()
	err := (&localRun{err: crashed, dir: dir, root: true}).ended("/opt/local")
	require.True(t, buildenv.SaysWhyNotTried(err), "%v", err)
	require.EqualError(t, err, "the guest program in /opt/local ran as root and ended before it finished, with no cause dockhand can name (its sudo exited with status 1); as root, no other attempt is made without one, and dockhand check runs it again")
	require.NoError(t, (&localRun{err: crashed, dir: dir}).ended("/opt/local"), "as the person, a crash is tried again")

	none := (&localRun{err: crashed, dir: t.TempDir(), root: true}).ended("/opt/local")
	require.True(t, buildenv.SaysWhyNotTried(none), "%v", none)
	require.Contains(t, none.Error(), "its starter recorded no end, and ended with exit status 1")

	// A record that can't be read isn't none: the starter's own signal
	// isn't taken for another's.
	unreadable := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(unreadable, starter.EndName), []byte(`{`), 0o644))
	signaled := exec.Command("/bin/sh", "-c", "kill -9 $$").Run()
	require.NoError(t, (&localRun{err: signaled, dir: unreadable}).ended("/opt/local"))
	err = (&localRun{err: signaled, dir: unreadable, root: true}).ended("/opt/local")
	require.True(t, buildenv.SaysWhyNotTried(err), "%v", err)
	require.Contains(t, err.Error(), "ran as root and ended before it finished, with no cause dockhand can name (the starter's record of its build's end")

	// A starter that couldn't record itself started nothing: the
	// environment's, tried again as root too.
	unrecorded := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(unrecorded, "runner.log"), []byte("dockhand: the starter couldn't record itself, so nothing was started: no space left on device\n"), 0o644))
	exited70 := exec.Command("/bin/sh", "-c", "exit 70").Run()
	require.NoError(t, (&localRun{err: exited70, dir: unrecorded, root: true}).ended("/opt/local"))

	stopped := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stopped, starter.EndName), []byte(`{"exit":0,"stopped":true}`), 0o644))
	err = (&localRun{err: crashed, dir: stopped}).ended("/opt/local")
	require.True(t, buildenv.SaysWhyNotTried(err), "%v", err)
	require.Contains(t, err.Error(), "which another dockhand asked to stop it")
}

// rootGuest starts a guest through the starter as a root build is, its
// sudo the stand-in script, its command leading a group of its own; it
// returns the run and the guest's PID once the guest has said it.
func rootGuest(t *testing.T, group bool, sudoScript string) (*localRun, int) {
	t.Helper()
	dir := t.TempDir()
	sudo := filepath.Join(t.TempDir(), "sudo")
	testsupport.WriteExecutable(t, sudo, sudoScript)
	file, err := filelock.Acquire(t.Context(), filepath.Join(t.TempDir(), "attempt.lock"), filelock.Exclusive)
	require.NoError(t, err)
	program, err := starter.Self()
	require.NoError(t, err)
	said := filepath.Join(dir, "guest.pid")
	started, err := starter.Start(starter.Spec{Program: program, Directory: dir, Signal: syscall.SIGTERM, Grace: time.Second, Lock: file, StdinLock: true, Group: group,
		Command: []string{sudo, "-n", "/usr/bin/perl", "-e", "setpgrp(0,0); exec @ARGV", "/bin/sh", "-c", "echo $$ > " + said + ".tmp && mv " + said + ".tmp " + said + "; exec /bin/sleep 60"}})
	require.NoError(t, err)
	require.NoError(t, file.Close(), "the starter holds the lock")
	var guest int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(said)
		guest, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && guest > 0
	}, testsupport.Settle, 10*time.Millisecond)
	t.Cleanup(func() {
		_ = syscall.Kill(-guest, syscall.SIGKILL)
		_ = syscall.Kill(-started.Process.Pid, syscall.SIGKILL)
		if started.ProcessState == nil {
			_ = started.Wait()
		}
	})
	return &localRun{starter: started, dir: dir, root: true}, guest
}

// childOf is a process's one child, its sudo.
func childOf(t *testing.T, parent int) int {
	t.Helper()
	listed, err := exec.Command("/usr/bin/pgrep", "-P", strconv.Itoa(parent)).Output()
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(listed)))
	require.NoError(t, err)
	return child
}
