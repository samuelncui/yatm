package resource

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

// catalogCacheSize is the SQLite page cache of each Catalog connection, as a negative KiB count
// (64 MiB). Bulk publication rewrites random index pages; the default 2 MiB cache made those writes
// read pages back repeatedly, and 64 MiB measured 25-33% faster inserts while 256 MiB gained nothing.
const catalogCacheSize = "-65536"

const catalogReaders = 4

// The texts for DSN options that the Catalog sets itself.
const (
	journalModeText = "The value of database.dsn in config.yaml sets a journal mode that YATM cannot use. Remove that option."
	synchronousText = "The value of database.dsn in config.yaml sets a synchronous mode that YATM cannot use. Remove that option."
)

// Catalog owns the configured database connections. Job and temporary databases
// retain their independent, single-connection lifetime.
type Catalog struct {
	Write *gorm.DB
	Read  *gorm.DB
}

// OpenCatalog validates the existing format before changing journal mode. The
// validator also owns application-specific checks, such as Job bundle admission.
func OpenCatalog(dialect, dsn string, validate func(*gorm.DB) error) (_ *Catalog, rerr error) {
	// Reject contradictory configuration before opening or changing any database.
	if validate == nil {
		return nil, errors.New("Catalog format validation is required")
	}
	if dialect == "sqlite" {
		var err error
		dsn, err = catalogSQLiteDSN(dsn)
		if err != nil {
			return nil, err
		}
	}

	// Keep partial construction owned until both the writer and readers are ready.
	write, err := NewDBConn(dialect, dsn)
	if err != nil {
		if dialect == "sqlite" {
			err = usertext.With(err, "YATM cannot open the SQLite database. Check database.dsn in config.yaml and the directory permissions.")
		}
		return nil, err
	}
	catalog := &Catalog{Write: write, Read: write}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, catalog.Close())
		}
	}()
	if err := validate(write); err != nil {
		return nil, err
	}
	if dialect != "sqlite" {
		return catalog, nil
	}

	// The SQLite Catalog always uses WAL, selected only after format admission.
	var actual string
	if err := write.Raw("PRAGMA journal_mode=WAL").Scan(&actual).Error; err != nil {
		return nil, fmt.Errorf("set Catalog journal mode to WAL failed, %w", err)
	}
	if !strings.EqualFold(actual, "WAL") {
		return nil, fmt.Errorf("Catalog journal mode is %s, expected WAL", actual)
	}

	// Separate read-only connections permit reads during the sole writer's transaction.
	readDSN, err := withSQLiteMode(dsn, "ro")
	if err != nil {
		return nil, err
	}
	read, err := NewDBConn("sqlite", readDSN)
	if err != nil {
		return nil, fmt.Errorf("open Catalog readers failed, %w", err)
	}
	catalog.Read = read
	connections, err := read.DB()
	if err != nil {
		return nil, err
	}
	connections.SetMaxOpenConns(catalogReaders)
	connections.SetMaxIdleConns(catalogReaders)
	return catalog, nil
}

// OpenExistingCatalog opens one connection to the configured Catalog for a tool that only uses a Catalog the
// service has created. SQLite refuses a missing file here instead of creating it.
func OpenExistingCatalog(dialect, dsn string) (*gorm.DB, error) {
	if dialect == "sqlite" {
		uri, err := catalogSQLiteDSN(dsn)
		if err != nil {
			return nil, err
		}
		if dsn, err = withSQLiteMode(uri, "rw"); err != nil {
			return nil, err
		}
	}
	db, err := NewDBConn(dialect, dsn)
	if err != nil && dialect == "sqlite" {
		return nil, usertext.With(err, "YATM cannot open the SQLite database of database.dsn. Run the command in the installation directory.")
	}
	return db, err
}

// Close releases readers before the writer so SQLite owns final checkpoint cleanup.
func (c *Catalog) Close() error {
	var result error
	if c.Read != nil && c.Read != c.Write {
		result = errors.Join(result, CloseDB(c.Read))
	}
	if c.Write != nil {
		result = errors.Join(result, CloseDB(c.Write))
	}
	return result
}

// CloseDB closes the connection pool behind a GORM handle.
func CloseDB(db *gorm.DB) error {
	connections, err := db.DB()
	if err != nil {
		return err
	}
	return connections.Close()
}

// withSQLiteMode sets the access mode of a SQLite URI.
func withSQLiteMode(dsn, mode string) (string, error) {
	base, query, _ := strings.Cut(dsn, "?")
	options, err := url.ParseQuery(query)
	if err != nil {
		return "", fmt.Errorf("parse Catalog connection options failed, %w", err)
	}
	options.Set("mode", mode)
	return base + "?" + options.Encode(), nil
}

func catalogSQLiteDSN(dsn string) (string, error) {
	// A URI is needed for read-only readers; preserve caller-supplied URI options.
	base, query, _ := strings.Cut(dsn, "?")
	options, err := url.ParseQuery(query)
	if err != nil {
		return "", errors.New("invalid SQLite Catalog connection options")
	}
	if base == "" || base == ":memory:" || base == "file::memory:" || options.Get("mode") == "memory" {
		return "", usertext.With(errors.New("the SQLite Catalog must be file-backed"), "The value of database.dsn in config.yaml names a database in memory. Set it to a file path.")
	}
	if mode := options.Get("mode"); mode == "ro" || options.Get("immutable") == "1" {
		return "", usertext.With(errors.New("the service Catalog must be writable"), "The value of database.dsn in config.yaml opens the database as read-only. Remove mode=ro or immutable=1.")
	}

	// Journal configuration belongs to the Catalog and is applied only after format admission.
	const wanted = "wal"
	for key, values := range options {
		switch strings.ToLower(key) {
		case "_journal", "_journal_mode":
			for _, value := range values {
				if !strings.EqualFold(value, wanted) {
					return "", usertext.With(errors.New("SQLite DSN journal mode conflicts with the Catalog WAL journal mode"), journalModeText)
				}
			}
			delete(options, key)
		case "_sync", "_synchronous":
			for _, value := range values {
				if !strings.EqualFold(value, "FULL") && value != "2" {
					return "", usertext.With(errors.New("the Catalog requires SQLite synchronous=FULL"), synchronousText)
				}
			}
			delete(options, key)
		case "_busy_timeout", "_timeout":
			delete(options, key)
		case "_pragma":
			kept := make([]string, 0, len(values))
			for _, value := range values {
				parts := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return r == '(' || r == ')' || r == '=' || r == ' ' })
				if len(parts) == 0 {
					return "", errors.New("empty SQLite Catalog pragma")
				}
				switch parts[0] {
				case "journal_mode":
					if len(parts) != 2 || parts[1] != wanted {
						return "", usertext.With(errors.New("SQLite DSN journal mode conflicts with the Catalog WAL journal mode"), journalModeText)
					}
				case "synchronous":
					if len(parts) != 2 || (parts[1] != "full" && parts[1] != "2") {
						return "", usertext.With(errors.New("the Catalog requires SQLite synchronous=FULL"), synchronousText)
					}
				case "busy_timeout":
					// One bounded wait policy applies to every replacement connection.
				default:
					kept = append(kept, value)
				}
			}
			options[key] = kept
		}
	}

	// Connection-local settings must also apply when database/sql opens a replacement.
	for key, values := range sqliteConnectionOptions() {
		options[key] = append(options[key], values...)
	}
	for key, values := range catalogCacheOptions() {
		options[key] = append(options[key], values...)
	}
	// Keep slash-absolute paths in the URI path and relative names directly after file:.
	if base != "" && base != ":memory:" && !strings.HasPrefix(base, "file:") {
		base = (&url.URL{Scheme: "file", OmitHost: !strings.HasPrefix(base, "/"), Path: base}).String()
	}
	return base + "?" + options.Encode(), nil
}
