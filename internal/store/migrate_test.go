package store

import (
	"strings"
	"testing"

	"github.com/superade/superade/migrations"
)

func TestEmbedHasInitMigrations(t *testing.T) {
	files, err := Files(migrations.Dir(), ".")
	if err != nil {
		t.Fatal(err)
	}
	var up, down bool
	for _, f := range files {
		if strings.HasSuffix(f, "0001_init.up.sql") {
			up = true
		}
		if strings.HasSuffix(f, "0001_init.down.sql") {
			down = true
		}
	}
	if !up || !down {
		t.Fatalf("expected up+down init, got %v", files)
	}
}

func TestUpDefinesExpectedTables(t *testing.T) {
	b, err := migrations.Dir().ReadFile("0001_init.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"CREATE TABLE run", "CREATE TABLE event", "CREATE TABLE chain_head", "CREATE TABLE agent_reach_policy", "CREATE TABLE model_price"} {
		if !strings.Contains(string(b), tbl) {
			t.Errorf("migration missing %q", tbl)
		}
	}
	if strings.Contains(string(b), "CREATE TABLE squad") {
		t.Error("migration must not use squad (self-coined team) — clean-room")
	}
}
