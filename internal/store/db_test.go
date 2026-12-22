package store

import (
	"context"
	"testing"
)

func TestOpenRejectsEmptyDSN(t *testing.T) {
	if _, err := Open(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty dsn")
	}
}

func TestHealthRejectsNilPool(t *testing.T) {
	if err := Health(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil pool")
	}
}
