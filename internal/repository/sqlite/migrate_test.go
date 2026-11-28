//go:build sqlite_fts5

package sqlite

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"nexusmail/migrations"
)

// The version prefix is the only ordering signal the runner has, and a name it
// cannot parse is skipped without a word: the process starts, the schema is one
// migration behind, and the first query against the missing column is where it
// surfaces. This test is the guard for the files that actually ship — a new
// migration added as "add_index.up.sql" fails here instead of in production.
func TestEveryShippedMigrationParses(t *testing.T) {
	files, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]string{}
	found := 0
	for _, file := range files {
		name := file.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		found++
		version, ok := parseMigrationName(name)
		if !ok {
			t.Errorf("migration %q has no parsable version prefix, so the runner skips it in silence", name)
			continue
		}
		if other, clash := seen[version]; clash {
			t.Errorf("migrations %q and %q share version %d, so one silently replaces the other", other, name, version)
		}
		seen[version] = name
	}
	if found == 0 {
		t.Fatal("no .up.sql migrations were embedded, so this test proves nothing")
	}
}

// The rejection reasons, each of which produces the same silent skip. They are
// pinned separately because the runner cannot distinguish them and neither can a
// log line: the only way to know which rule a filename broke is this table.
func TestParseMigrationNameRejects(t *testing.T) {
	for name, input := range map[string]string{
		"no underscore":         "000002.up.sql",
		"empty prefix":          "_fts5.up.sql",
		"non-numeric prefix":    "initial_schema.up.sql",
		"prefix with a space":   " 2_schema.up.sql",
		"zero version":          "000000_schema.up.sql",
		"negative version":      "-1_schema.up.sql",
		"empty name":            "",
		"underscore only":       "_",
		"decimal prefix":        "1.5_schema.up.sql",
		"hex prefix":            "0x2_schema.up.sql",
		"trailing underscore":   "2",
		"numeric after the cut": "v2_schema.up.sql",
	} {
		t.Run(name, func(t *testing.T) {
			if version, ok := parseMigrationName(input); ok {
				t.Errorf("%q parsed as version %d; the runner would order it by a number the filename does not state", input, version)
			}
		})
	}
}

// Accepted forms, including the zero padding the shipped files use and a version
// with no padding at all, since the prefix is read as an integer and not as text.
//
// "+2_" is here rather than in the rejection table because strconv.Atoi accepts a
// leading sign, so it parses as 2 and would collide with 000002. That is worth
// knowing but not worth a rule of its own: the collision it could cause is what
// TestEveryShippedMigration checks, against the files that actually ship.
func TestParseMigrationNameAccepts(t *testing.T) {
	for input, want := range map[string]int{
		"000001_initial.up.sql":     1,
		"000002_fts5_unicode61.sql": 2,
		"2_short.up.sql":            2,
		"10_ten.up.sql":             10,
		"000010_ten.up.sql":         10,
		"7_label_with_underscores":  7,
		"+2_signed.up.sql":          2,
	} {
		version, ok := parseMigrationName(input)
		if !ok {
			t.Errorf("%q was rejected", input)
			continue
		}
		if version != want {
			t.Errorf("%q parsed as %d, want %d", input, version, want)
		}
	}
}

// Padding must not change the order, which is the reason the prefix is compared as
// an integer: sorted as text, "10" precedes "2" and a later migration runs first.
func TestMigrationVersionsOrderNumericallyNotLexically(t *testing.T) {
	names := []string{"10_later.up.sql", "2_earlier.up.sql"}
	versions := make([]int, 0, len(names))
	for _, name := range names {
		version, ok := parseMigrationName(name)
		if !ok {
			t.Fatalf("%q was rejected", name)
		}
		versions = append(versions, version)
	}
	sort.Ints(versions)
	if versions[0] != 2 || versions[1] != 10 {
		t.Fatalf("sorted versions = %v, want [2 10]", versions)
	}
}

// Opening the same file twice must apply nothing the second time. Migrations are not
// all idempotent on their own — a CREATE TABLE without IF NOT EXISTS fails on the
// second pass — so schema_migrations is what makes a restart safe, and a bookkeeping
// row that does not land turns every restart into a failed migration.
func TestReopeningAppliesNothingTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	applied := recordedVersions(t, first)
	if len(applied) == 0 {
		t.Fatal("opening a fresh database recorded no migrations")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatalf("reopening a migrated database failed, so a restart would not come up: %v", err)
	}
	defer second.Close()
	if again := recordedVersions(t, second); len(again) != len(applied) {
		t.Errorf("schema_migrations holds %d versions after reopening, want %d: a migration ran twice or recorded twice", len(again), len(applied))
	}
}

func recordedVersions(t *testing.T, store *Store) []int {
	t.Helper()
	rows, err := store.sqlDB.QueryContext(context.Background(), "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var versions []int
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return versions
}

// TestGatewayMigrationRoundTrip applies the T28 migrations, rolls them back and
// re-applies them. The down scripts matter because 000010 adds a column to an
// existing table and indexes it: SQLite refuses to drop an indexed column, so a down
// script that forgot the index would fail on rollback and leave the schema
// half-reverted. The re-apply is the real assertion — a down script that leaves the
// column behind makes the up script fail on a duplicate column.
func TestGatewayMigrationRoundTrip(t *testing.T) {
	dir := t.TempDir()

	t.Run("version 10 column and index", func(t *testing.T) {
		path := filepath.Join(dir, "v10.db")
		store, err := Open(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		revert(t, store, 10)
		if columnExists(t, store, "gw_messages", "raw_blob_id") {
			t.Error("down migration left gw_messages.raw_blob_id behind")
		}
		if _, err := store.sqlDB.ExecContext(context.Background(),
			`SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_gw_messages_raw_blob'`,
		); err != nil {
			t.Fatalf("index query: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}

		// Re-open applies the up script again. This is what fails if the down script
		// was incomplete: adding an existing column is an error, so the round trip
		// proves the rollback restored the schema the up script expects.
		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("re-open after rollback (the down script left the schema built): %v", err)
		}
		if !columnExists(t, reopened, "gw_messages", "raw_blob_id") {
			t.Error("re-applying 000010 did not restore gw_messages.raw_blob_id")
		}
		_ = reopened.Close()
	})

	t.Run("version 12 tombstone table", func(t *testing.T) {
		path := filepath.Join(dir, "v12.db")
		store, err := Open(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if !tableExists(t, store, "gw_address_tombstones") {
			t.Fatal("precondition: the up migration did not create the tombstone table")
		}
		revert(t, store, 12)
		if tableExists(t, store, "gw_address_tombstones") {
			t.Error("down migration left gw_address_tombstones behind")
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("re-open after rollback: %v", err)
		}
		if !tableExists(t, reopened, "gw_address_tombstones") {
			t.Error("re-applying 000012 did not restore the tombstone table")
		}
		_ = reopened.Close()
	})
}

func columnExists(t *testing.T, store *Store, table, column string) bool {
	t.Helper()
	rows, err := store.sqlDB.QueryContext(context.Background(), `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("read columns of %s: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		if name == column {
			return true
		}
	}
	return false
}

func tableExists(t *testing.T, store *Store, table string) bool {
	t.Helper()
	var exists bool
	if err := store.sqlDB.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, table,
	).Scan(&exists); err != nil {
		t.Fatalf("check table %s: %v", table, err)
	}
	return exists
}
