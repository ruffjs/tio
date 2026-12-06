package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestMySQLMigrateLockName(t *testing.T) {
	a1 := mysqlMigrateLockName("tio_schema_a")
	a2 := mysqlMigrateLockName("tio_schema_a")
	b := mysqlMigrateLockName("tio_schema_b")
	longName := mysqlMigrateLockName(strings.Repeat("very_long_schema_name_", 10))
	empty := mysqlMigrateLockName("")

	require.Equal(t, a1, a2)
	require.NotEqual(t, a1, b)
	require.LessOrEqual(t, len(a1), 64)
	require.LessOrEqual(t, len(b), 64)
	require.LessOrEqual(t, len(longName), 64)
	require.LessOrEqual(t, len(empty), 64)
	require.NotEmpty(t, empty)
}

// TestRunWithMySQLMigrateLockSchemaIsolation verifies against a real MySQL
// server (when TIO_TEST_MYSQL_DSN is set, e.g. user:pass@tcp(127.0.0.1:3306)/)
// that:
//  1. Concurrent callers targeting the SAME schema serialize cleanly.
//  2. Concurrent callers targeting DIFFERENT schemas do NOT block each other.
//  3. Releasing the lock returns no error and allows immediate re-acquisition.
func TestRunWithMySQLMigrateLockSchemaIsolation(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv("TIO_TEST_MYSQL_DSN"))
	if baseDSN == "" {
		t.Skip("TIO_TEST_MYSQL_DSN not set")
	}

	adminDB, err := gorm.Open(mysql.Open(baseDSN), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := adminDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminSQL.Close() })

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	schemaA := "tio_lock_a_" + suffix
	schemaB := "tio_lock_b_" + suffix
	require.NoError(t, adminDB.Exec("CREATE DATABASE "+schemaA).Error)
	require.NoError(t, adminDB.Exec("CREATE DATABASE "+schemaB).Error)
	t.Cleanup(func() {
		_ = adminDB.Exec("DROP DATABASE IF EXISTS " + schemaA).Error
		_ = adminDB.Exec("DROP DATABASE IF EXISTS " + schemaB).Error
	})

	openSchema := func(schema string) *gorm.DB {
		t.Helper()
		dsn := replaceDSNDatabase(baseDSN, schema)
		db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(4)
		t.Cleanup(func() { _ = sqlDB.Close() })
		return db
	}

	dbA := openSchema(schemaA)
	dbB := openSchema(schemaB)

	heldA := make(chan struct{})
	releaseA := make(chan struct{})
	errA1 := make(chan error, 1)
	go func() {
		errA1 <- runWithMySQLMigrateLock(dbA, 10, func(tx *gorm.DB) error {
			close(heldA)
			<-releaseA
			return nil
		})
	}()

	select {
	case <-heldA:
	case <-time.After(5 * time.Second):
		t.Fatal("first caller did not acquire schemaA lock")
	}

	// Different schema B must acquire immediately without being blocked by schema A!
	doneB := make(chan error, 1)
	go func() {
		doneB <- runWithMySQLMigrateLock(dbB, 1, func(tx *gorm.DB) error { return nil })
	}()
	select {
	case err := <-doneB:
		require.NoError(t, err, "different schema must not be blocked by schemaA lock")
	case <-time.After(2 * time.Second):
		t.Fatal("schemaB was unexpectedly blocked by schemaA lock")
	}

	// Same schema A must block until first caller releases, then succeed!
	enteredA2 := make(chan struct{})
	errA2 := make(chan error, 1)
	go func() {
		errA2 <- runWithMySQLMigrateLock(dbA, 10, func(tx *gorm.DB) error {
			close(enteredA2)
			return nil
		})
	}()
	select {
	case <-enteredA2:
		t.Fatal("second caller entered same schemaA concurrently while lock was held")
	case <-time.After(250 * time.Millisecond):
	}

	close(releaseA)
	require.NoError(t, <-errA1)
	select {
	case <-enteredA2:
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not acquire schemaA after first released")
	}
	require.NoError(t, <-errA2)
}

func replaceDSNDatabase(dsn, schema string) string {
	idx := strings.Index(dsn, "/")
	if idx < 0 {
		return dsn + "/" + schema
	}
	rest := dsn[idx+1:]
	if q := strings.Index(rest, "?"); q >= 0 {
		return dsn[:idx+1] + schema + rest[q:]
	}
	return dsn[:idx+1] + schema
}
