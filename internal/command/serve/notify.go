package serve

import (
	"fmt"
	"io"
	"strings"
	"sync"
)

// notifier posts serve's notices and says in serve's log when one wasn't
// posted, with what osascript said, so a notice that never reached the
// screen leaves a trace: rc4's B7 lost a daily look's notice, and nothing
// said why (#387). A notice macOS takes and then doesn't show, as under
// Focus, is posted as far as osascript knows, and isn't said. One failure
// is said, and the rest until a notice is posted again, so a Mac that never
// shows them doesn't fill the log; the first posted after is said too.
type notifier struct {
	mu     sync.Mutex
	post   func(title, text string) error
	out    io.Writer
	failed bool
}

func (n *notifier) Notify(title, text string) {
	err := n.post(title, text)
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case err != nil && !n.failed:
		n.failed = true
		fmt.Fprintf(n.out, "serve: the notice %q wasn't posted: %s; later notices that aren't posted go unsaid until one is\n", title, strings.Join(strings.Fields(err.Error()), " "))
	case err == nil && n.failed:
		n.failed = false
		fmt.Fprintf(n.out, "serve: notices are posted again, from %q\n", title)
	}
}
