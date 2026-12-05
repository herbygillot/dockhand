//go:build darwin || linux

package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/herbygillot/dockhand/internal/engine"
)

// startCleanup starts dockhand clean --automatic on the same checkout and
// database, in a session of its own, writing to cleanup.log beside the
// database; the command that starts it exits without waiting.
func startCleanup(options engine.Options) error {
	_, err := startDetached(options, cleanupArgs(options), "cleanup.log")
	return err
}

// cleanupArgs are the daily cleanup's arguments, which a migration's
// refusal reads as dockhand's own work (engine.BackgroundWork).
func cleanupArgs(options engine.Options) []string {
	args := []string{"clean", "--automatic", "--db", options.Database, "--tree", options.Tree}
	return append(args, options.ToolArgs()...)
}

// startDrain starts dockhand serve --drain on the same checkout and
// database, notifying nobody, in a session of its own, writing to
// drain.log beside the database, as startCleanup starts cleanup; it
// returns its process's ID, and the command that starts it exits without
// waiting.
func startDrain(options engine.Options) (int, error) {
	return startDetached(options, drainArgs(options), "drain.log")
}

// drainArgs are the drain's arguments, which a migration's refusal reads
// as dockhand's own work (engine.BackgroundWork).
func drainArgs(options engine.Options) []string {
	args := []string{"serve", "--drain", "--no-notify", "--db", options.Database, "--tree", options.Tree}
	return append(args, options.ToolArgs()...)
}

// startDetached launches dockhand in a new session, logging beside its database.
func startDetached(options engine.Options, args []string, logName string) (int, error) {
	executable, err := os.Executable()
	if err != nil {
		return 0, err
	}
	log, err := os.OpenFile(filepath.Join(filepath.Dir(options.Database), logName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	defer log.Close()
	command := exec.Command(executable, args...)
	command.Env = options.Env
	command.Stdout, command.Stderr = log, log
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return 0, err
	}
	pid := command.Process.Pid
	return pid, command.Process.Release()
}
