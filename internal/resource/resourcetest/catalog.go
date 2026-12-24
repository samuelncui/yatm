// Package resourcetest opens disposable Catalog databases for tests.
package resourcetest

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// PostgresEnv names a PostgreSQL server as a URL, with a database to connect to while creating others.
// When it is set, every Catalog test database is a new database on that server instead of a SQLite
// file.
const PostgresEnv = "YATM_TEST_POSTGRES_DSN"

// Dialect reports the Catalog dialect OpenCatalog uses.
func Dialect() string {
	if os.Getenv(PostgresEnv) != "" {
		return "postgres"
	}
	return "sqlite"
}

// OpenCatalog opens an empty Catalog database owned by t through the production connection
// settings, and closes and removes it when t ends.
func OpenCatalog(t testing.TB) *gorm.DB {
	t.Helper()
	db, _ := OpenCatalogDSN(t)
	return db
}

// Reopen opens another connection pool to a database OpenCatalogDSN created.
func Reopen(t testing.TB, dsn string) *gorm.DB {
	t.Helper()
	db, err := resource.NewDBConn(Dialect(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	return db
}

// OpenCatalogDSN also returns the DSN, so a test can open more connections to the same database.
func OpenCatalogDSN(t testing.TB) (*gorm.DB, string) {
	t.Helper()
	dsn := NewCatalogDSN(t)
	open := resource.OpenSQLite
	if Dialect() != "sqlite" {
		open = func(dsn string) (*gorm.DB, error) { return resource.NewDBConn(Dialect(), dsn) }
	}
	db, err := open(dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	return db, dsn
}

// NewCatalogDSN prepares an empty Catalog database owned by t without opening it, for a test that
// hands the DSN to a separate process. A PostgreSQL database is dropped when t ends; its cleanup is
// registered first, so connections the test closes in later cleanups end before the drop.
func NewCatalogDSN(t testing.TB) string {
	t.Helper()
	if server := os.Getenv(PostgresEnv); server != "" {
		return newPostgresDSN(t, server)
	}
	return filepath.Join(t.TempDir(), "catalog.db")
}

// newPostgresDSN creates a database on the server and returns the server's URL naming it.
func newPostgresDSN(t testing.TB, server string) string {
	t.Helper()
	address, err := url.Parse(server)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, address.Scheme, PostgresEnv+" must be a URL")
	name := newDatabaseName(t)

	// The server's own database need not suit a Catalog, so it is not opened as one. FORCE ends the
	// connections a separate process may still hold.
	admin, err := gorm.Open(postgres.Open(server))
	require.NoError(t, err)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name+" "+resource.PostgresDatabaseOptions).Error)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
		_ = resource.CloseDB(admin)
	})
	address.Path = "/" + name
	return address.String()
}

func newDatabaseName(t testing.TB) string {
	t.Helper()
	suffix := make([]byte, 8)
	_, err := rand.Read(suffix)
	require.NoError(t, err)
	return "yatm_test_" + hex.EncodeToString(suffix)
}
