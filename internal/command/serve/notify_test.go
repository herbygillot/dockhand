package serve

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// A notice that isn't posted is said once in serve's log, with osascript's
// error; the rest are quiet until one is posted, which is said, and a
// later failure is said again (#387).
func TestANoticeNotPostedIsSaidOnceUntilOneIs(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	var refuse bool
	n := &notifier{out: &out, post: func(string, string) error {
		if refuse {
			return errors.New("osascript: exit status 1:\nexecution error\n")
		}
		return nil
	}}
	n.Notify("first", "posted")
	require.Empty(t, out.String(), "a posted notice says nothing")
	refuse = true
	n.Notify("daily look", "3 ports outdated")
	n.Notify("check", "jq passed")
	// osascript's stderr is kept on the log's one line.
	require.Equal(t, "serve: the notice \"daily look\" wasn't posted: osascript: exit status 1: execution error; later notices that aren't posted go unsaid until one is\n", out.String())
	refuse = false
	out.Reset()
	n.Notify("check", "jq passed")
	n.Notify("check", "rg passed")
	require.Equal(t, "serve: notices are posted again, from \"check\"\n", out.String())
	refuse = true
	out.Reset()
	n.Notify("daily look", "none outdated")
	require.Contains(t, out.String(), "wasn't posted", "a failure after a posted notice is said again")
}
