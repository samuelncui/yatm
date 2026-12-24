//go:build cgo

package resource

import (
	"github.com/sirupsen/logrus"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openSQLite(dsn string) gorm.Dialector {
	logrus.Debug("use cgo sqlite driver")
	return sqlite.Open(dsn)
}

// catalogCacheOptions sizes each Catalog connection's page cache (see catalogCacheSize).
func catalogCacheOptions() map[string][]string {
	return map[string][]string{"_cache_size": {catalogCacheSize}}
}

// statementCacheSize is how many compiled statements each connection keeps. Work that goes file by file
// repeats a few dozen; compiling them again took an eighth of a Restore's CPU time.
const statementCacheSize = "64"

// sqliteJobOptions are the connection options of a Job database.
const sqliteJobOptions = "_synchronous=NORMAL&_stmt_cache_size=" + statementCacheSize

func sqliteConnectionOptions() map[string][]string {
	return map[string][]string{"_busy_timeout": {"5000"}, "_synchronous": {"FULL"}, "_stmt_cache_size": {statementCacheSize}}
}
