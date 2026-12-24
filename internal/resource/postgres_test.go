package resource_test

import (
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestPostgresCatalogRejectsAnInvalidDSNWithoutItsContent(t *testing.T) {
	_, err := resource.NewDBConn("postgres", "postgres://yatm:secret@127.0.0.1:port/yatm")
	require.ErrorContains(t, err, "invalid PostgreSQL Catalog DSN")
	require.NotContains(t, err.Error(), "secret")
}

func TestPostgresCatalogSession(t *testing.T) {
	if os.Getenv(resourcetest.PostgresEnv) == "" {
		t.Skip(resourcetest.PostgresEnv + " is not set")
	}

	// A Catalog session reads committed rows, whatever the database sets for new sessions.
	dsn := resourcetest.NewCatalogDSN(t)
	name := strings.TrimPrefix(mustParse(t, dsn).Path, "/")
	admin := openAdmin(t)
	require.NoError(t, admin.Exec("ALTER DATABASE "+name+" SET default_transaction_isolation = 'serializable'").Error)
	db := resourcetest.Reopen(t, dsn)
	var isolation string
	require.NoError(t, db.Raw("SHOW transaction_isolation").Scan(&isolation).Error)
	require.Equal(t, "read committed", isolation)
	var plans string
	require.NoError(t, db.Raw("SHOW plan_cache_mode").Scan(&plans).Error)
	require.Equal(t, "force_custom_plan", plans)
}

func TestPostgresCatalogRequiresByteOrder(t *testing.T) {
	if os.Getenv(resourcetest.PostgresEnv) == "" {
		t.Skip(resourcetest.PostgresEnv + " is not set")
	}
	admin := openAdmin(t)
	for name, options := range map[string]string{
		"collation": "TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc LC_COLLATE 'C.UTF-8' LC_CTYPE 'C.UTF-8'",
		"encoding":  "TEMPLATE template0 ENCODING 'SQL_ASCII' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C'",
		"character": "TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C.UTF-8'",
	} {
		t.Run(name, func(t *testing.T) {
			// The refusal names how to create a suitable database, and nothing is created in this one.
			database := "yatm_test_refused_" + name
			require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+database).Error)
			require.NoError(t, admin.Exec("CREATE DATABASE "+database+" "+options).Error)
			t.Cleanup(func() { require.NoError(t, admin.Exec("DROP DATABASE "+database+" WITH (FORCE)").Error) })
			address := mustParse(t, os.Getenv(resourcetest.PostgresEnv))
			address.Path = "/" + database

			_, err := resource.NewDBConn("postgres", address.String())
			require.ErrorContains(t, err, resource.PostgresDatabaseOptions)
			require.NotContains(t, err.Error(), address.User.String())
		})
	}
}

func TestPostgresExclusiveTransactionRunsAlone(t *testing.T) {
	if os.Getenv(resourcetest.PostgresEnv) == "" {
		t.Skip(resourcetest.PostgresEnv + " is not set")
	}
	db := resourcetest.OpenCatalog(t)
	waiting := func(want int64) {
		t.Helper()
		require.Eventually(t, func() bool {
			var count int64
			require.NoError(t, db.Raw("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND "+
				"database = (SELECT oid FROM pg_database WHERE datname = current_database())").Scan(&count).Error)
			return count == want
		}, 10*time.Second, time.Millisecond)
	}

	// Two ordinary writers run together, and the exclusive one waits for both.
	first, second := db.Begin(), db.Begin()
	defer first.Rollback()
	defer second.Rollback()
	require.NoError(t, resource.WriteTransaction(first, func(*gorm.DB) error { return nil }))
	require.NoError(t, resource.WriteTransaction(second, func(*gorm.DB) error { return nil }))
	order := make(chan string, 2)
	var group errgroup.Group
	group.Go(func() error {
		return resource.ExclusiveTransaction(db, func(*gorm.DB) error { order <- "exclusive"; return nil })
	})
	waiting(1)
	require.NoError(t, first.Commit().Error)
	waiting(1)

	// A writer that comes later runs after it.
	group.Go(func() error {
		return resource.WriteTransaction(db, func(*gorm.DB) error { order <- "ordinary"; return nil })
	})
	waiting(2)
	require.Empty(t, order)
	require.NoError(t, second.Commit().Error)
	require.NoError(t, group.Wait())
	require.Equal(t, []string{"exclusive", "ordinary"}, []string{<-order, <-order})
}

func mustParse(t *testing.T, dsn string) *url.URL {
	t.Helper()
	address, err := url.Parse(dsn)
	require.NoError(t, err)
	return address
}

func openAdmin(t *testing.T) *gorm.DB {
	t.Helper()
	admin, err := gorm.Open(postgres.Open(os.Getenv(resourcetest.PostgresEnv)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(admin) })
	return admin
}
