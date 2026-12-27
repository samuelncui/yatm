package resource

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	postgresConnections = 16
	postgresConnLife    = 5 * time.Minute
)

func NewDBConn(dialect, dsn string) (*gorm.DB, error) {
	// Select the configured driver without publishing connection credentials.
	var dialector gorm.Dialector
	switch dialect {
	case "postgres":
		value, err := openPostgres(dsn)
		if err != nil {
			return nil, err
		}
		dialector = value
	case "sqlite":
		dialector = openSQLite(dsn)
	default:
		return nil, usertext.With(fmt.Errorf("unsupported database dialect %q", dialect), "YATM does not support the database type %q. Set database.dialect to sqlite or postgres.", dialect)
	}

	// Connection errors retain their cause but never append the full DSN.
	db, err := gorm.Open(dialector)
	if err != nil {
		err = fmt.Errorf("open %s database failed, %w", dialect, err)
		if dialect == "postgres" {
			err = usertext.With(err, "YATM cannot connect to PostgreSQL. Make sure that the server runs. Then check database.dsn in config.yaml.")
		}
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("configure %s database failed, %w", dialect, err)
	}
	switch dialect {
	case "sqlite":
		// Serialize SQLite writes to preserve the existing connection/locking contract.
		sqlDB.SetMaxOpenConns(1)
	case "postgres":
		// PostgreSQL reads and writes share one pool; concurrent write transactions repeat after a deadlock.
		sqlDB.SetMaxOpenConns(postgresConnections)
		sqlDB.SetMaxIdleConns(postgresConnections)
		sqlDB.SetConnMaxLifetime(postgresConnLife)
		if err := checkPostgres(db); err != nil {
			_ = sqlDB.Close()
			return nil, err
		}
	}
	return db, nil
}

// Standard output belongs to the programs: an export writes a backup there.
func init() { logger.Default = catalogLogger(os.Stderr) }

// catalogLogger is GORM's default logger except that it does not log a missing row: the caller reads
// it as an answer, which GORM would otherwise log as an error with the whole statement. Every
// connection opens with logger.Default, which a program may still silence before opening one.
func catalogLogger(out io.Writer) logger.Interface {
	return logger.New(log.New(out, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
		Colorful:                  true,
	})
}

func OpenSQLite(filename string) (*gorm.DB, error) {
	return NewDBConn("sqlite", filename)
}

// OpenJobSQLite opens a Job's writable SQLite file in WAL mode, so readers proceed alongside the writer,
// with synchronous=NORMAL, so no commit waits for the disk: SQLite flushes at its checkpoints. A power loss
// can take back the last commits, never the file's consistency. The mode persists in the file; its -wal
// and -shm sidecars belong to it.
func OpenJobSQLite(filename string) (*gorm.DB, error) {
	// The options are part of the DSN, because every connection of the pool needs them.
	db, err := OpenSQLite(filename + "?" + sqliteJobOptions)
	if err != nil {
		return nil, err
	}
	var mode string
	if err := db.Raw("PRAGMA journal_mode=WAL").Scan(&mode).Error; err != nil || !strings.EqualFold(mode, "wal") {
		_ = CloseDB(db)
		return nil, fmt.Errorf("set SQLite journal mode to WAL failed, mode=%q, %w", mode, err)
	}
	return db, nil
}
