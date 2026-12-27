package executor

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// statementLog collects the statements of a database that are not queries.
type statementLog struct {
	logger.Interface
	changes []string
}

var changesDatabase = regexp.MustCompile(`(?i)^\s*(create|alter|drop|insert|update|delete|replace|vacuum|reindex)\b`)

func (l *statementLog) LogMode(logger.LogLevel) logger.Interface { return l }

func (l *statementLog) Trace(_ context.Context, _ time.Time, statement func() (string, int64), _ error) {
	if sql, _ := statement(); changesDatabase.MatchString(sql) {
		l.changes = append(l.changes, sql)
	}
}

// TestOpeningACurrentCatalogChangesNothing opens one Catalog as a restarted service does: tables that are up to
// date are neither rebuilt nor altered.
func TestOpeningACurrentCatalogChangesNothing(t *testing.T) {
	db := resourcetest.OpenCatalog(t)
	open := func(db *gorm.DB) {
		settings := settingspkg.New(db, settingspkg.PreviewDefinition{})
		lib := library.NewWithSettings(db, settings.LibraryReader)
		require.NoError(t, lib.AutoMigrate())
		require.NoError(t, settings.AutoMigrate())
		require.NoError(t, New(db, lib, settings, nil, Paths{Work: t.TempDir()}, Scripts{}, nil).AutoMigrate())
	}
	statements := &statementLog{Interface: logger.Discard}
	recorded := db.Session(&gorm.Session{Logger: statements})
	open(recorded)
	require.NotEmpty(t, statements.changes, "the first opening creates the tables")

	statements.changes = nil
	open(recorded)
	require.Empty(t, statements.changes)
}
