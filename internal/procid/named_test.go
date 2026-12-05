package procid

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A program found by its name, from the system's own table: a copy of the
// test binary under another name, running and doing nothing else, is
// listed with its PID and start, and this process never is.
func TestAProcessIsFoundByItsProgramsName(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	child := filepath.Join(t.TempDir(), "procidnamed")
	in, err := os.Open(self)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.OpenFile(child, os.O_CREATE|os.O_WRONLY, 0o755)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())

	command := exec.Command(child, "-test.run=^TestNamedChild$")
	command.Env = append(os.Environ(), "PROCID_NAMED_CHILD=1")
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })

	var found []Process
	require.Eventually(t, func() bool {
		found, err = Named("procidnamed")
		return err == nil && len(found) == 1
	}, 10*time.Second, 50*time.Millisecond)
	start, err := Start(command.Process.Pid)
	require.NoError(t, err)
	require.Equal(t, []Process{{PID: command.Process.Pid, Start: start}}, found)

	mine, err := Self()
	require.NoError(t, err)
	all, err := Named(filepath.Base(self))
	require.NoError(t, err)
	require.False(t, slices.Contains(all, mine), "this process is never listed")
}

func TestNamedChild(t *testing.T) {
	if os.Getenv("PROCID_NAMED_CHILD") == "" {
		t.Skip("run by TestAProcessIsFoundByItsProgramsName")
	}
	time.Sleep(time.Minute)
}

// A program that has ended, its parent not yet having collected it, is no
// longer running, and isn't listed: the table keeps a zombie's name, and a
// migration's refusal named one ("kill 41817") that was gone when looked
// for (the v0.9.0-rc2 full stage's A5).
func TestAProgramThatEndedIsntListed(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	child := filepath.Join(t.TempDir(), "procidzombie")
	in, err := os.Open(self)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.OpenFile(child, os.O_CREATE|os.O_WRONLY, 0o755)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())

	// Started and left uncollected until the end: it exits at once.
	command := exec.Command(child, "-test.run=^$")
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = command.Wait() })
	require.Eventually(t, func() bool {
		found, err := Named("procidzombie")
		return err == nil && len(found) == 0 && isZombie(command.Process.Pid)
	}, 10*time.Second, 50*time.Millisecond, "an ended program, still in the table, isn't listed")
}

// isZombie reports whether ps says pid has ended and waits to be collected.
func isZombie(pid int) bool {
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}

// A child that hasn't yet exec'd its own program carries its parent's
// name, and isn't listed: a shell's subshell, forked and waiting on a
// read, beside the shell itself, which is. A dockhand's git between fork
// and exec was named in a migration's refusal (#371).
func TestAChildNotYetExecdIsntListed(t *testing.T) {
	if runtime.GOOS == "darwin" {
		// A copy of the system's shell is killed for its signature here;
		// the flag the kernel sets at exec is tested as read
		// (TestOnlyAProcessThatExecdRuns).
		t.Skip("a copied system shell doesn't run on macOS")
	}
	shell := filepath.Join(t.TempDir(), "procidfork")
	data, err := os.ReadFile("/bin/bash")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(shell, data, 0o755))
	command := exec.Command(shell, "-c", "( read line ); true")
	stdin, err := command.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = command.Wait() })

	// ps sees both, the shell and its forked subshell, by name.
	require.Eventually(t, func() bool {
		out, err := exec.Command("pgrep", "-x", "procidfork").Output()
		return err == nil && len(strings.Fields(string(out))) == 2
	}, 10*time.Second, 50*time.Millisecond)
	found, err := Named("procidfork")
	require.NoError(t, err)
	start, err := Start(command.Process.Pid)
	require.NoError(t, err)
	require.Equal(t, []Process{{PID: command.Process.Pid, Start: start}}, found, "only the shell, which exec'd")
}

// A process's arguments are read as it was started with them.
func TestAProcessesArgumentsAreRead(t *testing.T) {
	command := exec.Command("/bin/sleep", "30")
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
	require.Eventually(t, func() bool {
		args, err := Arguments(command.Process.Pid)
		return err == nil && slices.Equal(args, []string{"/bin/sleep", "30"})
	}, 10*time.Second, 50*time.Millisecond)
}
