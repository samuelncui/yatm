package archive

import (
	"context"

	"github.com/samuelncui/yatm/entity"
	scanjob "github.com/samuelncui/yatm/internal/executor/scan"
	"github.com/samuelncui/yatm/internal/usertext"
)

func (a *jobArchiveRunner) createCompanionPreview(ctx context.Context) {
	// Prepare the child only after every item is archived, from the content facts the copies read
	// rather than rewalking roots or reading the originals again for their hashes.
	config := new(Config)
	if err := a.db.WithContext(ctx).First(config, 1).Error; err != nil {
		a.logger.WithError(err).Error("read archive job config for companion Preview failed")
		return
	}
	if config.CompanionPreview.GetSpec() == nil || config.CompanionPreview.GetJobId() != 0 {
		return
	}
	job, err := scanjob.CreateIndexed(ctx, a.exe, a.job.Priority, config.CompanionPreview.GetSpec(),
		func(ctx context.Context, yield func(string, *entity.ExpectedFile) error) error {
			var after int64
			for {
				var items []*Item
				if err := a.db.WithContext(ctx).Where("id > ?", after).Order("id").Limit(batchSize).Find(&items).Error; err != nil {
					return err
				}
				if len(items) == 0 {
					return nil
				}
				for _, item := range items {
					if err := yield(item.Data.SourcePath, item.expected()); err != nil {
						return err
					}
				}
				after = items[len(items)-1].ID
			}
		})

	// Companion failure never rolls back Archive preparation or changes its success state.
	result := &entity.ArchiveCompanionPreview{Spec: config.CompanionPreview.GetSpec()}
	if err != nil {
		result.Error = usertext.Describe(err)
		a.logger.WithError(err).Error("create companion Preview failed")
	} else {
		result.JobId = job.ID
	}
	if err := a.db.WithContext(ctx).Model(&Config{}).Where("id = ?", 1).Update("companion_preview", result).Error; err != nil {
		a.logger.WithError(err).Error("record companion Preview result failed")
	}
}
