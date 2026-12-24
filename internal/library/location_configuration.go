package library

import (
	"context"
	"errors"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

func (l *Library) ImportLocationPaths(ctx context.Context, executorID, source, target string) error {
	// Explicit configuration conversion creates missing registrations without overwriting existing preferences.
	// Each lookup and its creation exclude other registrations of the same root.
	l.locationRoots.Lock()
	defer l.locationRoots.Unlock()
	db := l.db.WithContext(ctx)
	for _, item := range []struct {
		name, root string
		target     bool
	}{
		{"Source", source, source == target}, {"Restore", target, true},
	} {
		if item.root == "" {
			continue
		}
		// Merge identical canonical roots and retain existing names, rules and organization.
		var location Location
		err := db.Where("executor_id = ? AND root_path = ?", executorID, item.root).First(&location).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			location = Location{Name: item.name, ExecutorID: executorID, RootPath: item.root, RestoreTarget: item.target,
				Config: &entity.LocationConfig{Ignore: &entity.IgnoreRules{Format: "gitignore"}}}
			if err := db.Create(&location).Error; err != nil {
				return fmt.Errorf("migrate %s directory failed, %w", item.name, err)
			}
			continue
		}
		if err != nil {
			return err
		}
		// Existing registrations are user configuration, even before the import checkpoint exists.
	}
	return nil
}
