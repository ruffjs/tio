package main

import (
	"testing"

	"ruff.io/tio/db/sqlite"
)

func TestAutoMigrateWithPinnedLockDoesNotPolluteTableName(t *testing.T) {
	db, err := sqlite.Connect(sqlite.Config{FilePath: ":memory:"})
	if err != nil {
		t.Fatalf("sqlite.Connect: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}

	if err := runAutoMigrateWithLock(db, "SELECT 1", nil, "SELECT 1", nil); err != nil {
		t.Fatalf("runAutoMigrateWithLock: %v", err)
	}

	for _, table := range []string{"thing", "shadow", "conn_status"} {
		if !db.Migrator().HasTable(table) {
			t.Fatalf("expected table %q to be created", table)
		}
	}
	if db.Migrator().HasTable("null_int64") {
		t.Fatal("unexpected table \"null_int64\" created due to polluted GORM statement")
	}
}
