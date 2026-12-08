// Package sqlite implements the store contract on one SQLite database,
// dockhand v3's ~/.dockhand/dockhand.db.
//
// The database is opened in WAL mode with foreign keys on and full sync,
// through to the disk on macOS, and its planner's statistics kept. A
// write transaction begins IMMEDIATE, so writers queue on SQLite's lock
// instead of failing midway, and a commit whose outcome is unknown says so
// with store.ErrUncertain. The schema carries the rules it can check by
// itself: valid states, unique run numbers and snapshot numbers, final
// checkpoints, and lease generations that never decrease.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	sqlitedriver "modernc.org/sqlite"

	"github.com/herbygillot/dockhand/internal/buildinfo"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/store"
)

// schemas are the schema's versions in order; schemas[n-1] takes a
// database from version n-1 to n. A new database gets them all.
//
//go:embed schema/*.sql
var schemaFiles embed.FS

var schemas = func() []string {
	var all []string
	for n := 1; ; n++ {
		data, err := schemaFiles.ReadFile(fmt.Sprintf("schema/%03d.sql", n))
		if err != nil {
			return all
		}
		all = append(all, string(data))
	}
}()

// schemaVersion is the newest schema this build writes.
var schemaVersion = len(schemas)

// applicationID marks a dockhand v3 database ("DHN3"). v2's databases carry
// 0x44484e44 ("DHND") and are refused by name.
const (
	applicationID   = 0x44484e33
	v2ApplicationID = 0x44484e44
)

// journalSizeLimit is the most WAL file, in bytes, a checkpoint leaves.
const journalSizeLimit = 64 << 20

// Options tunes how the database is opened.
type Options struct {
	BusyTimeout      time.Duration
	OperationTimeout time.Duration
	// MigrateUnderLive migrates the schema though dockhand processes that
	// read the older one are working, a person's answer; otherwise such a
	// migration is refused (store.LiveUnderMigrationError).
	MigrateUnderLive bool
	// Build is this build's version, as buildinfo.Info.String gives it, and
	// MigrateRelease migrates a database a release last opened with a
	// build that isn't one, a person's answer or a copy they named, which
	// is otherwise refused (store.ReleaseUnderMigrationError).
	Build          string
	MigrateRelease bool
	// Default is the database being the default one, named neither by
	// --db nor DOCKHAND_DB, and MigrateDevelopment a person's consent, by
	// its own flag, to this build migrating it where it isn't a release
	// (store.DevelopmentMigrationError, #281).
	Default, MigrateDevelopment bool
	// LiveWithin is how recent a heartbeat says a process is working,
	// coord.DefaultHungAfter, which the engine gives; where it's zero,
	// every session not ended is working.
	LiveWithin time.Duration
	// Heartbeat is how often a working process records its heartbeat,
	// coord's, which the engine gives. Where it's set, a migration
	// refused for live processes counts only those whose heartbeat moves
	// in this file while it waits three beats: a copy of a database
	// carries its sessions, fresh, and the processes behind them work on
	// the original (field testing's .backup copy, 2026-10-29).
	Heartbeat time.Duration
	// Quiet lists the other dockhand processes on this Mac, which the
	// engine gives as procid.Named("dockhand"): a migration to the
	// publication record's schema waits until there are none
	// (store.QuietUnderMigrationError). Nil checks nothing, as a test's
	// store does.
	Quiet func() ([]store.QuietProcess, error)
	// Now is when a checkout is registered; time.Now where nil, as
	// everywhere but a test that holds the clock (#393).
	Now func() time.Time
}

// quietSchema is the latest schema whose migration waits for quiet, so a
// database before it migrates only while no other dockhand runs: the
// preparation record's (#194), which an older update paused between its
// files and its record would write past with no record explaining its
// files, as the publication record's (61) was for a paused submit; and the
// change request's (#195, 66), which an older build would save with its
// asks dropped.
const quietSchema = 66

// Store is a dockhand v3 database.
type Store struct {
	db      *sql.DB
	options Options
	path    string
	// migration is the migration Open made, if it made one.
	migration *Migration
	// keptNow is the copy keepBeforeMigrating made in this open, which a
	// migration refused takes away with it (#342).
	keptNow string
	// release is the release that last opened the database, which this
	// build, not one, migrates as MigrateRelease lets it.
	release string
	// still are the sessions that looked live and whose heartbeat didn't
	// move in this file while Open waited three beats, by repository and
	// ID: their processes work on another file. A session Open didn't
	// watch still counts.
	still map[string]bool
}

// Migration is a schema migration Open made, and where the database's
// form before it is kept: a build older than the migration can't open the
// database after it, and can open the copy.
type Migration struct {
	From, To int
	Copy     string
	// Release is the release that last opened the database, where this
	// build isn't one and migrated it as MigrateRelease let it: that
	// release can't open it after.
	Release string
}

// Migration is the migration Open made; nil where it made none.
func (s *Store) Migration() *Migration { return s.migration }

// keptCopies is how long the copies migrations keep are kept, beyond the
// newest one.
const keptCopies = 30 * 24 * time.Hour

// partialCopy marks a copy still being made, beside the copy it becomes:
// dockhand.db.schema-24.partial-123456. One is never a kept copy; one older
// than abandonedCopies was left by a process that ended before finishing
// it, since an open's copy is made within its operation timeout.
const (
	partialCopy     = ".partial-"
	abandonedCopies = time.Hour
)

var _ store.Store = (*Store)(nil)

// Open opens the database at path, creating it and its directory when
// absent, and refuses a file that is not a dockhand v3 database.
func Open(ctx context.Context, path string, options Options) (*Store, error) {
	s, err := openStore(ctx, path, options)
	if err != nil && corrupt(err) {
		// What's wrong, what dockhand did with it, which is nothing, and
		// what a person can do, rather than SQLite's words alone (the rc6
		// full stage, D-T5): never to delete it, which nothing restores.
		return nil, fmt.Errorf("%w: %s can't be read as dockhand's database (%v). Dockhand left the file unchanged. Put back a copy dockhand backup made%s (dockhand usage recovery says how), or move this file aside to start a new database. A new database has no record of this one's branches, checks, or kept archives", store.ErrUnavailable, path, err, keptCandidate(path))
	}
	return s, err
}

// keptCandidate names the newest copy a migration kept beside the
// database at path, as a candidate to put back, with its date and what
// putting it back loses; empty where there is none. Only a completed
// copy, dockhand.db.schema-<N>, is named, never one still being made; it
// isn't opened to find out more, since opening one migrates it (#214).
func keptCandidate(path string) string {
	copies, _ := filepath.Glob(path + ".schema-*")
	var newest string
	var at time.Time
	for _, copy := range copies {
		n := strings.TrimPrefix(copy, path+".schema-")
		if _, err := strconv.Atoi(n); err != nil {
			continue
		}
		info, err := os.Lstat(copy)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if newest == "" || info.ModTime().After(at) {
			newest, at = copy, info.ModTime()
		}
	}
	if newest == "" {
		return ""
	}
	return fmt.Sprintf(", or the copy kept before a migration, %s, from %s, which loses what was recorded since", newest, at.Local().Format("2006-01-02 15:04"))
}

// corrupt says whether SQLite found the file damaged, or not a database:
// SQLITE_CORRUPT, 11, or SQLITE_NOTADB, 26.
func corrupt(err error) bool {
	var sqliteErr *sqlitedriver.Error
	return errors.As(err, &sqliteErr) && (sqliteErr.Code()&255 == 11 || sqliteErr.Code()&255 == 26)
}

func openStore(ctx context.Context, path string, options Options) (*Store, error) {
	if path == "" || path == ":memory:" || options.BusyTimeout < 0 || options.OperationTimeout < 0 {
		return nil, fmt.Errorf("%w: database path %q", store.ErrUnavailable, path)
	}
	if options.BusyTimeout == 0 {
		options.BusyTimeout = 5 * time.Second
	}
	if options.OperationTimeout == 0 {
		options.OperationTimeout = 30 * time.Second
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("%w: %w", store.ErrUnavailable, err)
	}
	// fullfsync and checkpoint_fullfsync make a sync reach the disk on
	// macOS, whose fsync leaves writes in the drive's cache. A checkpoint
	// is recorded as prepared before its Git change, and must outlast a
	// power loss that the change outlasts (docs/reviews/2026-09-28-sql-
	// review.md, finding 7). journal_size_limit returns the WAL file's
	// space once a large transaction is checkpointed.
	params := url.Values{"_pragma": {
		"foreign_keys(1)",
		"busy_timeout(" + strconv.FormatInt(max(1, options.BusyTimeout.Milliseconds()), 10) + ")",
		"synchronous(FULL)",
		"fullfsync(1)",
		"checkpoint_fullfsync(1)",
		"journal_size_limit(" + strconv.Itoa(journalSizeLimit) + ")",
	}}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, storageError(err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	s := &Store{db: db, options: options, path: path}
	if err := s.initialize(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) initialize(ctx context.Context) error {
	// The heartbeat watch's three beats come on top of the operation's
	// time.
	ctx, cancel := context.WithTimeout(ctx, s.options.OperationTimeout+3*max(0, s.options.Heartbeat))
	defer cancel()
	var mode string
	deadline := time.Now().Add(s.options.BusyTimeout)
	for {
		err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode)
		if err == nil {
			break
		}
		if !busy(err) || time.Now().After(deadline) {
			return fmt.Errorf("WAL setup: %w", storageError(err))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if mode != "wal" {
		return fmt.Errorf("%w: WAL mode required, got %q", store.ErrUnavailable, mode)
	}
	if err := s.watchHeartbeats(ctx); err != nil {
		return err
	}
	if err := s.refuseReleaseMigration(ctx); err != nil {
		return err
	}
	if err := s.refuseDevelopmentMigration(ctx); err != nil {
		return err
	}
	if err := s.keepBeforeMigrating(ctx); err != nil {
		return err
	}
	if err := s.prepareSchema(ctx); err != nil {
		// A migration refused for the processes on the older schema
		// migrated nothing, so the copy made for it goes: an upgrade
		// refused while an older serve runs, which records on, kept a copy
		// the next attempt found and kept, lacking what was recorded in
		// between (#342). One found there is left as it was, and so is one
		// another process's migration in between may go back to.
		if s.keptNow != "" && (errors.As(err, new(*store.LiveUnderMigrationError)) || errors.As(err, new(*store.QuietUnderMigrationError))) {
			_ = os.Remove(s.keptNow)
			s.migration = nil
		}
		return err
	}
	// The planner chooses among indexes by statistics kept in the database;
	// without them it can walk a whole table to spare itself a sort, as it
	// did for the queued runs serve polls for. Those are a few among many,
	// which only sampled values (sqlite_stat4) show: an average says each
	// state holds half the runs. analysis_limit would skip the samples, so
	// it stays unset. optimize analyzes a table again only once it has
	// grown many times over, so most opens do nothing.
	if _, err := s.db.ExecContext(ctx, "PRAGMA optimize=0x10002"); err != nil {
		return fmt.Errorf("planner statistics: %w", storageError(err))
	}
	return nil
}

// watchHeartbeats finds, before a migration, which of the sessions that
// look live aren't working on this file: those whose heartbeat doesn't
// move in it within three beats. It looks only where a migration is due,
// a heartbeat is given, and a session looks live, and stops looking once
// every one has moved.
func (s *Store) watchHeartbeats(ctx context.Context) error {
	if s.options.Heartbeat <= 0 || s.options.MigrateUnderLive {
		return nil
	}
	version, app, err := schemaOf(ctx, s.db)
	if err != nil {
		return err
	}
	if app != applicationID || version == 0 || version >= schemaVersion {
		return nil
	}
	read := func() (map[string]int64, error) {
		since := int64(0)
		if s.options.LiveWithin > 0 {
			since = millis(time.Now().Add(-s.options.LiveWithin))
		}
		rows, err := s.db.QueryContext(ctx, "SELECT repository_id, id, heartbeat_at FROM sessions WHERE ended_at IS NULL AND kind<>'observer' AND heartbeat_at>=?", since)
		if err != nil {
			return nil, storageError(err)
		}
		defer rows.Close()
		beats := map[string]int64{}
		for rows.Next() {
			var repository, id string
			var at int64
			if err := rows.Scan(&repository, &id, &at); err != nil {
				return nil, storageError(err)
			}
			beats[repository+"/"+id] = at
		}
		return beats, rows.Err()
	}
	before, err := read()
	if err != nil || len(before) == 0 {
		return err
	}
	still := maps.Clone(before)
	deadline := time.Now().Add(3 * s.options.Heartbeat)
	for len(still) > 0 && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(time.Second, s.options.Heartbeat)):
		}
		now, err := read()
		if err != nil {
			return err
		}
		for session, was := range still {
			if at, ok := now[session]; !ok || at > was {
				delete(still, session)
			}
		}
	}
	s.still = map[string]bool{}
	for session := range still {
		s.still[session] = true
	}
	return nil
}

// refuseReleaseMigration refuses, unasked, a development or rc build's
// migration of a database a release last opened, as the newest session
// recorded says: it would lock that release out, where a release's own
// migration is the port's upgrade. Unknown is no release, and a store
// opened with no build named, as a test's, refuses nothing.
func (s *Store) refuseReleaseMigration(ctx context.Context) error {
	if s.options.Build == "" {
		return nil
	}
	if _, release := buildinfo.Released(s.options.Build); release {
		return nil
	}
	version, app, err := schemaOf(ctx, s.db)
	if err != nil {
		return err
	}
	if app != applicationID || version == 0 || version >= schemaVersion {
		return nil
	}
	last, _, ok := lastBuild(ctx, s.db)
	release, released := buildinfo.Released(last)
	if !ok || !released {
		return nil
	}
	if s.options.MigrateRelease {
		s.release = release
		return nil
	}
	return &store.ReleaseUnderMigrationError{Release: release, Copy: fmt.Sprintf("%s.schema-%d", s.path, version), From: version, To: schemaVersion, Live: s.liveProcesses(ctx, s.db, s.options.LiveWithin)}
}

// refuseDevelopmentMigration refuses a build that isn't a release, a
// release candidate included, migrating the default database, unless the
// person consented by the flag or answered the release's question: a
// build of main tried once beside a release took its database with it
// (#281). A new database, one at this build's schema, and one named
// explicitly are left to the rules above.
func (s *Store) refuseDevelopmentMigration(ctx context.Context) error {
	if s.options.Build == "" || !s.options.Default || s.options.MigrateDevelopment || s.options.MigrateRelease {
		return nil
	}
	if _, release := buildinfo.Released(s.options.Build); release {
		return nil
	}
	version, app, err := schemaOf(ctx, s.db)
	if err != nil {
		return err
	}
	if app != applicationID || version == 0 || version >= schemaVersion {
		return nil
	}
	return &store.DevelopmentMigrationError{Build: s.options.Build, Copy: fmt.Sprintf("%s.schema-%d", s.path, version), From: version, To: schemaVersion}
}

// schemaOf reads a database's schema version and application ID.
func schemaOf(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) (version, app int, err error) {
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, 0, storageError(err)
	}
	if err := q.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app); err != nil {
		return 0, 0, storageError(err)
	}
	return version, app, nil
}

// rowsQueryer is a database or a connection, which liveProcesses reads
// with.
type rowsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// liveProcesses are the serve and foreground processes with a heartbeat
// within live, whichever repository, oldest first, each with whether it
// leads its queue and the checks it runs, read from the sessions, leases,
// and runs every schema has kept alike. It's what a refused migration
// names, so a read that fails names none, and the refusal stands.
func (s *Store) liveProcesses(ctx context.Context, q rowsQueryer, live time.Duration) []store.LiveProcess {
	since := int64(0)
	if live > 0 {
		since = millis(time.Now().Add(-live))
	}
	rows, err := q.QueryContext(ctx, `SELECT s.repository_id, s.id, s.kind, s.pid, s.version, s.started_at, l.resource, r.number
FROM sessions s
LEFT JOIN leases l ON l.repository_id=s.repository_id AND l.holder=s.id
LEFT JOIN runs r ON r.repository_id=l.repository_id AND l.resource='run:'||r.id
WHERE s.ended_at IS NULL AND s.kind<>'observer' AND s.heartbeat_at>=?
ORDER BY s.started_at, s.rowid, r.number`, since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var found []store.LiveProcess
	last := ""
	for rows.Next() {
		var repository, id, kind, build string
		var pid int
		var started int64
		var resource sql.NullString
		var number sql.NullInt64
		if rows.Scan(&repository, &id, &kind, &pid, &build, &started, &resource, &number) != nil {
			return nil
		}
		key := repository + "/" + id
		if s.still[key] {
			continue
		}
		if key != last {
			last = key
			found = append(found, store.LiveProcess{Kind: kind, PID: pid, Build: build, Started: fromMillis(started)})
		}
		process := &found[len(found)-1]
		switch {
		case resource.String == "leader":
			process.Leads = true
		case number.Valid:
			process.Checks = append(process.Checks, int(number.Int64))
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return found
}

// queryer is a database or a connection, which lastBuild reads with.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lastBuild is the build of the newest session the database records, and
// when it started: the sessions table is every schema's alike.
func lastBuild(ctx context.Context, q queryer) (string, time.Time, bool) {
	var build string
	var started int64
	if err := q.QueryRowContext(ctx, "SELECT version, started_at FROM sessions ORDER BY started_at DESC LIMIT 1").Scan(&build, &started); err != nil {
		return "", time.Time{}, false
	}
	return build, time.UnixMilli(started), true
}

// newerSchema is the refusal of a database whose schema is newer than
// this build's: it names the build that last opened it, and when, the way
// to that build, and the copy a migration kept at this build's schema, with
// what's lost if it's put back. The installed v0.4.0's "use a newer build"
// named neither (the exiv2 session's notes, and the gnome-voice session's
// note 4, 2026-10-24).
func (s *Store) newerSchema(ctx context.Context, q queryer, version int) error {
	words := fmt.Sprintf("%s has schema %d, newer than this dockhand supports (%d)", s.path, version, schemaVersion)
	if build, started, ok := lastBuild(ctx, q); ok {
		words += fmt.Sprintf("; dockhand %s opened it last, at %s", build, started.Local().Format("2006-01-02 15:04"))
		if way := buildinfo.Way(build); way != "" {
			words += ", and " + way
		}
	} else {
		words += "; use a newer build"
	}
	if copy := fmt.Sprintf("%s.schema-%d", s.path, schemaVersion); fileExists(copy) {
		words += fmt.Sprintf(". A schema %d backup is kept at %s; restoring it loses changes recorded after that backup was made", schemaVersion, copy)
	}
	return fmt.Errorf("%w: %s", store.ErrSchema, words)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// keepBeforeMigrating copies a database this build would migrate, as it is,
// beside itself, dockhand.db.schema-24, before the migration, and prunes
// the copies earlier migrations kept once they're old. VACUUM INTO makes a
// consistent copy, as SQLite documents, and runs outside a transaction, so
// it comes before prepareSchema's; another process may migrate between the
// two, which leaves a copy of the older form, as intended. Where the copy
// can't be made, nothing is migrated.
func (s *Store) keepBeforeMigrating(ctx context.Context) error {
	version, app, err := schemaOf(ctx, s.db)
	if err != nil {
		return err
	}
	if app != applicationID || version >= schemaVersion {
		return nil
	}
	copy := fmt.Sprintf("%s.schema-%d", s.path, version)
	if _, err := os.Lstat(copy); errors.Is(err, os.ErrNotExist) {
		if err := s.keepCopy(ctx, copy); err != nil {
			return fmt.Errorf("%w: keeping a copy of %s before migrating it from schema %d to %d: %w; nothing was migrated", store.ErrUnavailable, s.path, version, schemaVersion, err)
		}
		s.keptNow = copy
	}
	// Whatever holds the copy's name, made now or found there, is the copy
	// the migration goes back to, so it has to be one: an empty file, a
	// directory, or a link there stood as the copy (#214).
	if err := usableCopy(ctx, copy, version); err != nil {
		return fmt.Errorf("%w: %s, the copy of %s kept before migrating it from schema %d to %d, isn't usable: %v. Dockhand left it as it is, and nothing was migrated; move it aside and run the command again", store.ErrUnavailable, copy, s.path, version, schemaVersion, err)
	}
	s.migration = &Migration{From: version, To: schemaVersion, Copy: copy, Release: s.release}
	earlier, _ := filepath.Glob(s.path + ".schema-*")
	for _, path := range earlier {
		kept := keptCopies
		if strings.Contains(strings.TrimPrefix(path, s.path), partialCopy) {
			kept = abandonedCopies
		}
		if info, err := os.Stat(path); err == nil && path != copy && time.Since(info.ModTime()) > kept {
			_ = os.Remove(path)
		}
	}
	return nil
}

// usableCopy checks that copy is a migration's copy of a database at
// version: a regular file, not a link or a directory, that reads as a
// dockhand database at that schema and passes SQLite's integrity check.
// It is opened read-only and immutable, so nothing of it changes.
func usableCopy(ctx context.Context, copy string, version int) error {
	info, err := os.Lstat(copy)
	switch {
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		return errors.New("it is a link, not a file")
	case info.IsDir():
		return errors.New("it is a directory, not a file")
	case !info.Mode().IsRegular():
		return errors.New("it is not a regular file")
	}
	params := url.Values{"mode": {"ro"}, "immutable": {"1"}}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: copy, RawQuery: params.Encode()}).String())
	if err != nil {
		return storageError(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	kept, app, err := schemaOf(ctx, db)
	switch {
	case err != nil:
		return err
	case app != applicationID:
		return errors.New("it is not a dockhand database")
	case kept != version:
		return fmt.Errorf("it has schema %d, not %d", kept, version)
	}
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return storageError(err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return storageError(err)
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return storageError(err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("SQLite's integrity check found it damaged (%s)", problems[0])
	}
	return nil
}

// keepCopy copies the database to copy whole, or not at all
// (copyWhole). Where another process's copy is in place first, it stays
// and this one goes: that one was made before any migration from this
// form, and this one may have been made after. One put in place between
// the check and the rename is replaced by this one, finished before that
// process migrated.
func (s *Store) keepCopy(ctx context.Context, copy string) error {
	_, err := copyWhole(ctx, s.db, copy)
	return err
}

// copyWhole copies a database to target whole, or not at all, the way the
// migration's copy and dockhand backup make theirs. VACUUM INTO writes its
// file as it goes, and one cut short, by a timeout or the process's end,
// left part of a database, or an empty file, under the copy's name, which
// the next open took for the copy and migrated past; two processes opening
// the database at once each copied it to that one name, which VACUUM INTO
// refuses once it holds a database, failing the later open (the SQL
// review's rescan). So the copy is made under a name of its own beside
// target's, readable only by its owner, synced, and renamed into place
// once whole. Where target is there by then, the copy is removed and
// placed is false; target is never replaced.
func copyWhole(ctx context.Context, db *sql.DB, target string) (placed bool, err error) {
	// VACUUM INTO writes into an empty file as into a new one, so the
	// file CreateTemp makes, readable only by its owner, takes the copy.
	partial, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+partialCopy+"*")
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = partial.Close()
			_ = os.Remove(partial.Name())
		}
	}()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", partial.Name()); err != nil {
		return false, storageError(err)
	}
	// A rename can reach the disk before the copy it names, which a power
	// loss would leave as part of a database under the copy's name again.
	if err := partial.Sync(); err != nil {
		return false, err
	}
	if err := partial.Close(); err != nil {
		return false, err
	}
	if _, err := os.Stat(target); err == nil {
		return false, os.Remove(partial.Name())
	}
	// A link takes the name only where nothing holds it, as rename
	// wouldn't: another copy put in place since the check stays. A file
	// system without links, such as a FAT drive's, takes the rename.
	if err := os.Link(partial.Name(), target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, os.Remove(partial.Name())
		}
		return true, os.Rename(partial.Name(), target)
	}
	return true, os.Remove(partial.Name())
}

// prepareSchema checks that the database is dockhand v3's, and brings its
// schema up to this build's, or makes it for an empty file.
func (s *Store) prepareSchema(ctx context.Context) error {
	return s.transaction(ctx, true, "", func(t *tx) error {
		version, app, err := schemaOf(ctx, t.conn)
		if err != nil {
			return err
		}
		var tables int
		switch {
		case app == applicationID && version == schemaVersion:
			return nil
		case app == applicationID && version > 0 && version < schemaVersion:
			// Read once, under the writer lock this transaction holds
			// through the commit, so a dockhand that starts after the
			// reading can't open the database until the migration has
			// committed, and then refuses its newer schema.
			if version < quietSchema && schemaVersion >= quietSchema && s.options.Quiet != nil {
				processes, err := s.options.Quiet()
				switch {
				case err != nil:
					return &store.QuietUnderMigrationError{From: version, To: schemaVersion, Unreadable: err}
				case len(processes) > 0:
					return &store.QuietUnderMigrationError{From: version, To: schemaVersion, Processes: processes}
				}
			}
			if !s.options.MigrateUnderLive {
				if err := t.refuseUnderLive(ctx, s, version, s.options.LiveWithin); err != nil {
					return err
				}
			}
			return t.migrate(ctx, version)
		case app == applicationID && version > schemaVersion:
			return s.newerSchema(ctx, t.conn, version)
		case app == v2ApplicationID:
			return fmt.Errorf("%w: %s is a dockhand v2 database; v3 keeps its records in its own file and never reads v2's", store.ErrSchema, s.path)
		case app != 0 || version != 0:
			return fmt.Errorf("%w: %s is not a dockhand database", store.ErrSchema, s.path)
		}
		if err := t.conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil {
			return storageError(err)
		}
		if tables != 0 {
			return fmt.Errorf("%w: %s holds tables but is not a dockhand database", store.ErrSchema, s.path)
		}
		if _, err := t.conn.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id=%d;", applicationID)); err != nil {
			return storageError(err)
		}
		return t.migrate(ctx, 0)
	})
}

// refuseUnderLive refuses a migration from version while a serve or a
// foreground process, whose sessions every schema has kept alike, has a
// heartbeat within live: each reads this schema, and couldn't record its
// work after the migration. Observers only read, and stop.
func (t *tx) refuseUnderLive(ctx context.Context, s *Store, version int, live time.Duration) error {
	since := int64(0)
	if live > 0 {
		since = millis(time.Now().Add(-live))
	}
	rows, err := t.conn.QueryContext(ctx, "SELECT repository_id, id, version FROM sessions WHERE ended_at IS NULL AND kind<>'observer' AND heartbeat_at>=?", since)
	if err != nil {
		return storageError(err)
	}
	defer rows.Close()
	refused := &store.LiveUnderMigrationError{From: version, To: schemaVersion, Live: s.liveProcesses(ctx, t.conn, live)}
	for rows.Next() {
		var repository, id, build string
		if err := rows.Scan(&repository, &id, &build); err != nil {
			return storageError(err)
		}
		if s.still[repository+"/"+id] {
			continue
		}
		refused.Processes++
		if !slices.Contains(refused.Builds, build) {
			refused.Builds = append(refused.Builds, build)
		}
	}
	if err := rows.Err(); err != nil {
		return storageError(err)
	}
	if refused.Processes > 0 {
		return refused
	}
	return nil
}

// migrate brings the schema from version up to schemaVersion, within the
// caller's transaction.
func (t *tx) migrate(ctx context.Context, version int) error {
	for n := version; n < schemaVersion; n++ {
		if _, err := t.conn.ExecContext(ctx, schemas[n]+fmt.Sprintf("PRAGMA user_version=%d;", n+1)); err != nil {
			return fmt.Errorf("schema %d: %w", n+1, storageError(err))
		}
	}
	return nil
}

// Register records the repository for a Git common directory.
func (s *Store) Register(ctx context.Context, commonDir string) (model.RepositoryID, error) {
	if commonDir == "" || !filepath.IsAbs(commonDir) {
		return "", fmt.Errorf("%w: repository directory must be absolute, got %q", model.ErrInvalid, commonDir)
	}
	var id model.RepositoryID
	err := s.transaction(ctx, true, "", func(t *tx) error {
		err := t.conn.QueryRowContext(t.ctx, "SELECT id FROM repositories WHERE common_dir=?", commonDir).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return storageError(err)
		}
		id = model.RepositoryID(store.NewID("repo"))
		now := time.Now
		if s.options.Now != nil {
			now = s.options.Now
		}
		_, err = t.conn.ExecContext(t.ctx, "INSERT INTO repositories(id, common_dir, created_at) VALUES(?,?,?)", id, commonDir, millis(now()))
		return storageError(err)
	})
	return id, err
}

// Repositories lists the registered Git common directories, oldest first.
func (s *Store) Repositories(ctx context.Context) ([]string, error) {
	var dirs []string
	err := s.transaction(ctx, false, "", func(t *tx) error {
		rows, err := t.conn.QueryContext(t.ctx, "SELECT common_dir FROM repositories ORDER BY created_at, rowid")
		if err != nil {
			return storageError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var dir string
			if err := rows.Scan(&dir); err != nil {
				return storageError(err)
			}
			dirs = append(dirs, dir)
		}
		return storageError(rows.Err())
	})
	return dirs, err
}

// View runs fn in a read transaction bound to the repository.
func (s *Store) View(ctx context.Context, repository model.RepositoryID, fn func(store.Reader) error) error {
	if repository == "" || fn == nil {
		return fmt.Errorf("%w: a transaction needs a repository and a function", model.ErrInvalid)
	}
	return s.transaction(ctx, false, repository, func(t *tx) error { return fn(t) })
}

// Update runs fn in a write transaction bound to the repository.
func (s *Store) Update(ctx context.Context, repository model.RepositoryID, fn func(store.Tx) error) error {
	if repository == "" || fn == nil {
		return fmt.Errorf("%w: a transaction needs a repository and a function", model.ErrInvalid)
	}
	return s.transaction(ctx, true, repository, func(t *tx) error { return fn(t) })
}

type inTransaction struct{}

// tx is one transaction on one connection. Its methods are the store.Tx
// contract; a read-only transaction refuses writes.
type tx struct {
	ctx      context.Context
	conn     *sql.Conn
	repo     model.RepositoryID
	writable bool
}

func (s *Store) transaction(ctx context.Context, write bool, repo model.RepositoryID, fn func(*tx) error) error {
	if ctx.Value(inTransaction{}) != nil {
		return fmt.Errorf("%w: nested transaction", model.ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, s.options.OperationTimeout)
	defer cancel()
	ctx = context.WithValue(ctx, inTransaction{}, true)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return storageError(err)
	}
	defer conn.Close()
	begin := "BEGIN"
	if write {
		begin = "BEGIN IMMEDIATE"
	}
	if _, err := conn.ExecContext(ctx, begin); err != nil {
		// The driver reports a context canceled while a statement ran even
		// where the statement finished first, as modernc.org/sqlite does
		// once its interrupt fires: a BEGIN that took effect reads as
		// failed, and the connection went back to the pool inside the
		// transaction, where the next BEGIN on it failed with "cannot
		// start a transaction within a transaction" (CI's Intel run at
		// 90de4fc2). A connection whose BEGIN reports an error isn't
		// reused, whatever it holds.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return storageError(err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		rollback, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		if _, err := conn.ExecContext(rollback, "ROLLBACK"); err != nil {
			// A connection whose rollback failed must not be reused.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	// A newer build may have migrated the database since this one opened
	// it: a long-running serve went on with its own code against the newer
	// schema. Every transaction reads the version first, and a newer one
	// is refused as opening it would be, so serve stops and launchd starts
	// the new build (the person's question, 2026-10-06).
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return storageError(err)
	}
	if version > schemaVersion {
		return s.newerSchema(ctx, conn, version)
	}
	if repo != "" {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT 1 FROM repositories WHERE id=?", repo).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: repository %s is not registered", store.ErrNotFound, repo)
			}
			return storageError(err)
		}
	}
	if err := fn(&tx{ctx: ctx, conn: conn, repo: repo, writable: write}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		mapped := storageError(err)
		if errors.Is(mapped, store.ErrConflict) {
			return mapped
		}
		return fmt.Errorf("%w: %w", store.ErrUncertain, mapped)
	}
	committed = true
	return nil
}

func (t *tx) write() error {
	if !t.writable {
		return fmt.Errorf("%w: write in a read transaction", model.ErrInvalid)
	}
	return nil
}

func (t *tx) exec(query string, args ...any) (sql.Result, error) {
	if err := t.write(); err != nil {
		return nil, err
	}
	result, err := t.conn.ExecContext(t.ctx, query, args...)
	return result, storageError(err)
}

// update runs an UPDATE that must change exactly one row, reporting
// ErrNotFound when it changes none.
func (t *tx) update(what, query string, args ...any) error {
	result, err := t.exec(query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return storageError(err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", store.ErrNotFound, what)
	}
	return nil
}

// exists reports ErrNotFound unless the repository has the row a query
// selects by key: a reference checked without reading what it names.
func (t *tx) exists(query string, key any) error {
	var found int
	return storageError(t.conn.QueryRowContext(t.ctx, query, t.repo, key).Scan(&found))
}

func busy(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && (coded.Code()&255 == 5 || coded.Code()&255 == 6)
}

func storageError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var sqliteErr *sqlitedriver.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code()&255 == 19 {
		return fmt.Errorf("%w: %w", store.ErrConflict, err)
	}
	return fmt.Errorf("%w: %w", store.ErrUnavailable, err)
}

func millis(t time.Time) int64 { return t.UTC().UnixMilli() }
func fromMillis(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}
func nullableMillis(t *time.Time) any {
	if t == nil {
		return nil
	}
	return millis(*t)
}
func fromNullable(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMillis(v.Int64)
	return &t
}
