package resource

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	writeRetries = 3

	postgresSerializationFailure = "40001"
	postgresDeadlock             = "40P01"

	// writersLock is the key of the advisory lock, one in each PostgreSQL database, that every write
	// transaction shares and an exclusive one holds alone.
	writersLock = 0x7961746d
)

// Snapshot are the options of a transaction whose reads all see one state of the Catalog. A SQLite
// transaction always does, and its drivers ignore the isolation.
var Snapshot = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}

// WriteTransaction runs one Catalog write transaction. A PostgreSQL deadlock or serialization failure
// aborts the whole transaction, so it runs again from the start, at most writeRetries more times.
// fn must derive every result from what it reads through tx and reset captured outputs on entry.
// Inside an enclosing transaction it runs once: only the outermost transaction can be repeated.
// SQLite never reports these errors and keeps its single attempt.
func WriteTransaction(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return writeTransaction(db, "pg_advisory_xact_lock_shared", writeRetries, fn)
}

// ExclusiveTransaction is a WriteTransaction beside which no other one runs, as it is for all of them on
// SQLite. A transaction that deletes what rows of others can refer to needs it, a File or a saved version:
// no constraint ties these rows together, and on PostgreSQL neither transaction would see the other's.
func ExclusiveTransaction(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return writeTransaction(db, "pg_advisory_xact_lock", writeRetries, fn)
}

// ExclusiveTransactionOnce is an ExclusiveTransaction for a fn that cannot run again, because it consumes its
// input.
func ExclusiveTransactionOnce(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return writeTransaction(db, "pg_advisory_xact_lock", 0, fn)
}

func writeTransaction(db *gorm.DB, lock string, retries int, fn func(tx *gorm.DB) error) error {
	_, nested := db.Statement.ConnPool.(gorm.TxCommitter)
	for attempt := 0; ; attempt++ {
		err := db.Transaction(func(tx *gorm.DB) error {
			// The lock comes before every other one, so that no transaction waits for it while it holds up another.
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("SELECT "+lock+"(?)", writersLock).Error; err != nil {
					return fmt.Errorf("lock the Catalog for writing failed, %w", err)
				}
			}
			return fn(tx)
		})
		if nested || attempt == retries || !retryableWrite(err) {
			return err
		}
	}
}

func retryableWrite(err error) bool {
	var postgresErr *pgconn.PgError
	if !errors.As(err, &postgresErr) {
		return false
	}
	return postgresErr.Code == postgresSerializationFailure || postgresErr.Code == postgresDeadlock
}
