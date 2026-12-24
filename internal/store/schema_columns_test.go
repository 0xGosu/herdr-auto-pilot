package store

import (
	"path/filepath"
	"testing"
)

// TestSchemaCurrentAgreesAcrossItsTwoReadings: libsql reads every column in one
// statement and the other engines ask per column. Whatever one misses, a node on
// that engine would never be given.
func TestSchemaCurrentAgreesAcrossItsTwoReadings(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "hap.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	check := func(want bool, when string) {
		t.Helper()
		for _, engine := range []Engine{EngineSQLite, EngineLibSQL} {
			s.engine = engine
			if got, err := s.SchemaCurrent(ctx); err != nil || got != want {
				t.Errorf("%s, %s: SchemaCurrent = %v, %v; want %v", when, engine, got, err, want)
			}
		}
		s.engine = EngineSQLite
	}
	check(true, "migrated")
	for _, c := range requiredColumns() {
		if _, err := s.db.Exec(`ALTER TABLE ` + c[0] + ` RENAME COLUMN ` + c[1] + ` TO hidden_for_test`); err != nil {
			t.Fatalf("%v: %v", c, err)
		}
		check(false, "without "+c[0]+"."+c[1])
		if _, err := s.db.Exec(`ALTER TABLE ` + c[0] + ` RENAME COLUMN hidden_for_test TO ` + c[1]); err != nil {
			t.Fatalf("%v: %v", c, err)
		}
	}
	check(true, "restored")
}
