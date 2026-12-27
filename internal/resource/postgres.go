package resource

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// PostgresDatabaseOptions completes the CREATE DATABASE statement of a Catalog database. The C
// collation compares names and paths byte by byte, as SQLite does; a database with another one would
// order and page them differently. The C character type ignores the case of A to Z alone, as SQLite does.
const PostgresDatabaseOptions = "TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C'"

// postgresMinVersion is server_version_num of the oldest supported release, 15.
const postgresMinVersion = 150000

// openPostgres fixes the session options the Catalog depends on, whatever the server's defaults are: READ
// COMMITTED isolation, and no compilation of queries, which takes longer than the queries themselves. Every
// execution is planned anew: a plan that is kept from the start of a first Scan, when the tables were empty, makes
// every batch take longer than the one before until the server gathers statistics.
func openPostgres(dsn string) (gorm.Dialector, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, usertext.With(errors.New("invalid PostgreSQL Catalog DSN"), "The value of database.dsn in config.yaml is not a valid PostgreSQL address. Correct it.")
	}
	cfg.RuntimeParams["default_transaction_isolation"] = "read committed"
	cfg.RuntimeParams["jit"] = "off"
	cfg.RuntimeParams["plan_cache_mode"] = "force_custom_plan"
	return postgresDialector{postgres.Dialector{Config: &postgres.Config{Conn: stdlib.OpenDB(*cfg)}}}, nil
}

// postgresDialector stores the binary columns that the models declare by their SQLite name as bytea.
type postgresDialector struct{ postgres.Dialector }

func (d postgresDialector) DataTypeOf(field *schema.Field) string {
	if strings.HasPrefix(string(field.DataType), "varbinary(") {
		return "bytea"
	}
	return d.Dialector.DataTypeOf(field)
}

// Migrator makes the driver's migrator ask this dialector for column types.
func (d postgresDialector) Migrator(db *gorm.DB) gorm.Migrator {
	migrator := d.Dialector.Migrator(db).(postgres.Migrator)
	migrator.Migrator.Dialector = d
	return migrator
}

// checkPostgres refuses a server or database that cannot hold a Catalog, before anything is created.
func checkPostgres(db *gorm.DB) error {
	var version int
	if err := db.Raw("SELECT current_setting('server_version_num')::int").Scan(&version).Error; err != nil {
		return fmt.Errorf("read PostgreSQL version failed, %w", err)
	}
	if version < postgresMinVersion {
		return usertext.With(fmt.Errorf("PostgreSQL 15 or later is required, server_version_num=%d", version), "YATM needs PostgreSQL 15 or later. Upgrade the PostgreSQL server.")
	}

	var database struct{ Name, Encoding, Provider, Collation, CharacterType string }
	if err := db.Raw("SELECT datname AS name, pg_encoding_to_char(encoding) AS encoding, datlocprovider::text AS provider, " +
		"datcollate AS collation, datctype AS character_type FROM pg_database WHERE datname = current_database()").Scan(&database).Error; err != nil {
		return fmt.Errorf("read PostgreSQL database encoding and collation failed, %w", err)
	}
	if database.Encoding == "UTF8" && database.Provider == "c" && database.Collation == "C" && database.CharacterType == "C" {
		return nil
	}
	err := fmt.Errorf("the PostgreSQL Catalog database %q has encoding %s, collation %s and character type %s of provider %q, "+
		"create it with: CREATE DATABASE <name> %s",
		database.Name, database.Encoding, database.Collation, database.CharacterType, database.Provider, PostgresDatabaseOptions)
	return usertext.With(err, "The PostgreSQL database has the wrong encoding or collation. Create a new database as Details shows.")
}

// ContinueSequences makes the database give IDs behind the largest one of each table, after rows were
// inserted with IDs of their own. SQLite does so by itself; a PostgreSQL sequence is moved, never back.
func ContinueSequences(tx *gorm.DB, tables ...string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	for _, table := range tables {
		statement := fmt.Sprintf("SELECT setval(pg_get_serial_sequence('%[1]s', 'id'), "+
			"GREATEST((SELECT MAX(id) FROM %[1]s), nextval(pg_get_serial_sequence('%[1]s', 'id'))))", table)
		if err := tx.Exec(statement).Error; err != nil {
			return fmt.Errorf("continue ID sequence failed, table=%s, %w", table, err)
		}
	}
	return nil
}
