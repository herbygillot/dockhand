package ship

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/command/cmdtest"
)

// A branch update already moved to the version ship would pick has its
// update stage complete, and ship goes on to commit and check it, the
// update left uncommitted or committed (field testing's note 109, #402).
func TestShipGoesOnFromABranchUpdateAlreadyMoved(t *testing.T) {
	t.Parallel()
	for _, committed := range []bool{false, true} {
		w := cmdtest.NewWorld(t)
		cmdtest.Versioned(t, w)
		cmdtest.WithBumper(t)
		cmdtest.WithScript(t, w, "passed")
		g := cmdtest.WithGitHub(t, w)
		g.Others = nil

		_, errs, err := cmdtest.Dockhand(t, "update", "jq", "1.8.1")
		require.NoError(t, err, errs)
		if committed {
			_, errs, err = cmdtest.Dockhand(t, "tidy", "-b", "jq-1.8.1", "--yes")
			require.NoError(t, err, errs)
		}
		out, errs, err := cmdtest.Dockhand(t, "ship", "jq", "--to", "check", "--yes")
		require.NoError(t, err, errs)
		require.Contains(t, out, "checked", out)
	}
}
