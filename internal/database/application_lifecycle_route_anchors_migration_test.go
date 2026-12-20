package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplicationLifecycleRouteAnchorMigration(t *testing.T) {
	const file = "048_application_lifecycle_route_anchors.sql"
	embedded, err := migrations.ReadFile("migrations/" + file)
	if err != nil {
		t.Fatal(err)
	}
	public, err := os.ReadFile(filepath.Join("..", "..", "db", "migrations", file))
	if err != nil || string(public) != string(embedded) {
		t.Fatalf("route anchor migration mirror mismatch: %v", err)
	}
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatal(err)
	}
	if err := migrateFS(db, migrationSetBefore(t, "048_")); err != nil {
		t.Fatal(err)
	}
	guard := func(db *sql.DB) string {
		t.Helper()
		var body string
		if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type='trigger' AND name='application_lifecycle_operation_valid_insert'").Scan(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	previous := guard(db)
	unchanged, _, ok := strings.Cut(previous, "    OR json_type(NEW.pins_json,'$.route')")
	if !ok || unchanged == "" {
		t.Fatal("missing legacy operation guards")
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	current := guard(db)
	if !strings.HasPrefix(current, unchanged) || !strings.Contains(current, "$.route.selectedLineageJournalDigest") {
		t.Fatal("route migration weakened or omitted existing operation guards")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if guard(reopened) != current {
		t.Fatal("opening migrated database changed operation validation")
	}
	assertLifecycleOperationSchema(t, reopened)
	assertNoForeignKeyViolations(t, reopened)
}
