package procid

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Only a process that has exec'd its own program and hasn't ended runs:
// a forked child keeps its parent's name until it execs, without the flag
// the kernel then sets, as a shell's subshell shows (#371).
func TestOnlyAProcessThatExecdRuns(t *testing.T) {
	t.Parallel()
	process := func(flag int32, state int8) unix.KinfoProc {
		var info unix.KinfoProc
		info.Proc.P_flag, info.Proc.P_stat = flag, state
		return info
	}
	require.True(t, running(process(execd, 2)))
	require.False(t, running(process(0, 2)), "forked, not yet exec'd")
	require.False(t, running(process(execd, zombie)), "ended")
}
