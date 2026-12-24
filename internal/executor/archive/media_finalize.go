package archive

import (
	"context"
	"errors"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

var errInvalidFinalInventory = errors.New("invalid final Media inventory")

func (a *jobArchiveRunner) reconcileWriteResult(ctx context.Context, result *mediapkg.WriteResult) error {
	// Incomplete physical results leave every candidate pending.
	if result == nil || result.Media == nil {
		resetErr := a.resetStagedItems(ctx)
		return errors.Join(mediapkg.ErrFinalizeUnusable, fmt.Errorf("Media write result is incomplete"), resetErr)
	}

	// Match physical evidence transactionally; missing individual files retain proven matches.
	var validationErr error
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		missing, err := finalizeStagedPaths(tx, result)
		if err != nil {
			return err
		}
		if result.Inventory == nil {
			if missing > 0 && result.Stop == nil {
				validationErr = fmt.Errorf("Media inventory is missing staged files, count=%d", missing)
			}
			return nil
		}
		if err := result.Inventory(ctx, func(entry *mediapkg.CompletedFile) error {
			return attachCompletedStorage(tx, entry)
		}); err != nil {
			return errors.Join(errInvalidFinalInventory, err)
		}
		unverified, err := resetUnverifiedItems(tx)
		missing += unverified
		if err != nil {
			return err
		}
		if missing > 0 && result.Stop == nil {
			validationErr = fmt.Errorf("Media inventory is missing staged files, count=%d", missing)
		}
		return nil
	})
	// A failed inventory invalidates the whole attempt; individual misses do not.
	if err == nil {
		return validationErr
	}
	resetErr := a.resetStagedItems(ctx)
	return errors.Join(mediapkg.ErrFinalizeUnusable, err, resetErr)
}

func finalizeStagedPaths(tx *gorm.DB, result *mediapkg.WriteResult) (int64, error) {
	// Every result reconciles storage; staged Media paths are final. Page by target path, the order that
	// the status index has.
	var cursor string
	var missing int64
	for {
		// Reuse the existing bounded path-update pass instead of a second inventory or per-file lookup.
		var items []*Item
		if err := tx.Select("id", "target_path", "media_path", "result").Where(
			"status = ? AND target_path > ?", entity.CopyStatus_COPY_STATUS_STAGED, cursor,
		).Order("target_path").Limit(batchSize).Find(&items).Error; err != nil {
			return 0, fmt.Errorf("query staged Archive paths failed, cursor=%q, %w", cursor, err)
		}
		if len(items) == 0 {
			return missing, nil
		}
		for _, item := range items {
			// Native nil positioning awaits Inventory; tar's private validator rejects missing evidence.
			cursor = item.TargetPath
			finalized, err := result.FinalizeStorage(storagePosition(item.Result.Storage), item.Result.StoredSizeBytes)
			if err != nil {
				return 0, errors.Join(errInvalidFinalInventory, err)
			}
			storage := finalized.GetMetadata()
			if item.Result.Storage != nil && storage == nil {
				if err := resetOneItem(tx, item.ID); err != nil {
					return 0, err
				}
				missing++
				continue
			}

			// A terminal anchor correction is an ordinary row update.
			if proto.Equal(storage, item.Result.Storage) {
				continue
			}
			item.Result.Storage = storage
			if err := tx.Model(&Item{}).Where("id = ?", item.ID).Update("result", item.Result).Error; err != nil {
				return 0, fmt.Errorf("finalize staged Archive path failed, id=%d, %w", item.ID, err)
			}
		}
	}
}

func attachCompletedStorage(tx *gorm.DB, entry *mediapkg.CompletedFile) error {
	// Unique logical targets make each staged Media path unique.
	var items []*Item
	if err := tx.Select("id", "result").Where(
		"status = ? AND media_path = ?", entity.CopyStatus_COPY_STATUS_STAGED, entry.Path,
	).Limit(1).Find(&items).Error; err != nil {
		return fmt.Errorf("query staged Archive item failed, path=%q, %w", entry.Path, err)
	}
	if len(items) == 0 {
		return nil
	}
	item := items[0]
	if item.Result.Storage.GetBackend() != nil {
		return errors.Join(errInvalidFinalInventory, fmt.Errorf("Media inventory contains duplicate path, path=%q", entry.Path))
	}
	// A compressed copy occupies its stored size; any other copy its transferred size.
	size := item.Result.SizeBytes
	if item.Result.StoredSizeBytes != nil {
		size = *item.Result.StoredSizeBytes
	}
	if size != entry.Size {
		return nil
	}
	// Attach storage only when the confirmed physical size matches the transferred content; a compressed
	// copy keeps the algorithm it was written with.
	recorded := item.Result.Storage
	item.Result.Storage = entity.WithCompression(entry.Storage.GetMetadata(), recorded.GetCompression())
	if len(recorded.GetStoredSignature()) != 0 {
		item.Result.Storage.StoredSignature = recorded.GetStoredSignature()
	}
	updated := tx.Model(&Item{}).Where(
		"id = ? AND status = ?", item.ID, entity.CopyStatus_COPY_STATUS_STAGED,
	).Update("result", item.Result)
	if updated.Error != nil || updated.RowsAffected != 1 {
		return fmt.Errorf(
			"store completed Media position failed, path=%q affected=%d, %w", entry.Path, updated.RowsAffected, updated.Error,
		)
	}
	return nil
}

func resetUnverifiedItems(tx *gorm.DB) (int64, error) {
	var cursor string
	var reset int64
	for {
		var items []*Item
		if err := tx.Where("status = ? AND target_path > ?", entity.CopyStatus_COPY_STATUS_STAGED, cursor).
			Order("target_path").Limit(batchSize).Find(&items).Error; err != nil {
			return 0, fmt.Errorf("query staged Archive verification failed, cursor=%q, %w", cursor, err)
		}
		if len(items) == 0 {
			return reset, nil
		}
		for _, item := range items {
			cursor = item.TargetPath
			if item.Result.GetStorage().GetBackend() != nil {
				continue
			}
			if err := resetOneItem(tx, item.ID); err != nil {
				return 0, err
			}
			reset++
		}
	}
}

func resetOneItem(tx *gorm.DB, id int64) error {
	updated := tx.Model(&Item{}).Where(
		"id = ? AND status = ?", id, entity.CopyStatus_COPY_STATUS_STAGED,
	).Updates(map[string]any{
		"status": entity.CopyStatus_COPY_STATUS_PENDING, "media_path": "", "media_id": nil, "result": nil,
	})
	if updated.Error != nil || updated.RowsAffected != 1 {
		return fmt.Errorf(
			"reset Archive item failed, id=%d affected=%d, %w", id, updated.RowsAffected, updated.Error,
		)
	}
	return nil
}

func targetNoSpaceError(err error) error {
	if mediapkg.IsTargetNoSpace(err) {
		return mediapkg.ErrTargetNoSpace
	}
	return nil
}

func libraryMedia(value *mediapkg.Descriptor) (*library.Media, error) {
	// Check runtime instants before admitting the session's metadata into the Library.
	created, err := entity.Nanoseconds(value.CreateTime)
	if err != nil {
		return nil, err
	}
	return &library.Media{
		ID: value.ID, Kind: value.Kind, Identity: value.Identity, Name: value.Name, Profile: value.Profile,
		CreatedAtNS:   created,
		CapacityBytes: value.CapacityBytes, WrittenBytes: value.WrittenBytes,
	}, nil
}

// storagePosition states a stored placement as the read request the Media layer finalizes.
func storagePosition(metadata *entity.StorageMetadata) *entity.StoragePosition {
	if metadata == nil {
		return nil
	}
	return &entity.StoragePosition{Order: entity.StorageOrder(metadata), Metadata: metadata}
}
