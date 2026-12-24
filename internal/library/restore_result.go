package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

type RestoreOutcome string

const (
	RestoreReconnected RestoreOutcome = "reconnected"
	RestoreNewFile     RestoreOutcome = "new_file"
	RestoreIgnored     RestoreOutcome = "ignored"
	RestoreDamaged     RestoreOutcome = "damaged"
)

// RestoreResult is the outcome returned by a successful Library publication.
type RestoreResult struct {
	SourceFileID    int64  `json:"source_file_id"`
	SourceVersionID int64  `json:"source_version_id"`
	ResultFileID    int64  `json:"result_file_id"`
	LocationID      int64  `json:"location_id"`
	Path            string `json:"path"`
	Signature       []byte `json:"signature"`
	ExpectedSize    int64  `json:"expected_size"`
	// ActualSignature names the content the written output holds.
	ActualSignature []byte         `json:"actual_signature"`
	ActualSize      int64          `json:"actual_size"`
	Outcome         RestoreOutcome `json:"outcome"`
}

// RestorePublication supplies verified filesystem observations; the caller holds the destination gate.
type RestorePublication struct {
	Result    RestoreResult
	ParentID  int64
	Name      string
	Reconnect bool
	Original  *FileLocation
	Tracking  []*FileTrackingKey
	// Version is the trusted immutable Job snapshot, never supplied by an API caller.
	Version *FileVersion
}

func (l *Library) PublishRestore(ctx context.Context, publication *RestorePublication) (*RestoreResult, error) {
	// Reject incomplete caller facts before changing Library organization.
	if publication == nil {
		return nil, fmt.Errorf("Restore publication is missing")
	}
	result := publication.Result
	if result.SourceFileID <= 0 || result.SourceVersionID <= 0 || result.LocationID <= 0 {
		return nil, fmt.Errorf("Restore publication identities are invalid")
	}
	if len(result.Signature) == 0 || len(result.ActualSignature) == 0 || result.ExpectedSize < 0 || result.ActualSize < 0 {
		return nil, fmt.Errorf("Restore publication content facts are incomplete")
	}
	if err := entity.ValidateRelativePath(result.Path); err != nil {
		return nil, err
	}

	// Publish the restored original and any new logical File in one metadata commit.
	initial := result
	err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		result = initial
		var location Location
		if err := lockRow(tx).First(&location, result.LocationID).Error; err != nil {
			return err
		}
		tree := newPathTree(tx, originalTable, location.ID)

		// A frozen Job remains authoritative after catalog history is merged or removed.
		// Saved content facts are immutable, and the Job froze this version's identity; only its presence is read.
		var version FileVersion
		err := tx.Select(versionDatesSelect).Where("id = ? AND file_id = ?", result.SourceVersionID, result.SourceFileID).First(&version).Error
		sourceExists := err == nil
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if publication.Version != nil {
			version = *publication.Version
		} else if !sourceExists {
			return err
		}

		// Damaged and ignored outputs return their outcome without creating original associations.
		matched := bytes.Equal(result.Signature, result.ActualSignature)
		if !matched {
			if result.Outcome != RestoreDamaged {
				return fmt.Errorf("Restore output does not match the selected version")
			}
			result.ResultFileID = 0
			return nil
		}
		if location.Ignored(result.Path, false) {
			result.Outcome, result.ResultFileID = RestoreIgnored, 0
			return nil
		}
		if publication.Original == nil || !fs.FileMode(publication.Original.Mode).IsRegular() ||
			publication.Original.Size != result.ActualSize || !bytes.Equal(publication.Original.Signature, result.ActualSignature) {
			return fmt.Errorf("Restore output observation is incomplete")
		}

		// Even a stale index owns its path; content equality does not authorize taking another File's slot.
		paths := []string{result.Path}
		for parent := path.Dir(result.Path); parent != "."; parent = path.Dir(parent) {
			paths = append(paths, parent)
		}
		owners, err := originalsAt(tree, paths)
		if err != nil {
			return err
		}
		if owner := owners[result.Path]; owner != nil {
			return fmt.Errorf("Restore output is already linked to File %d", owner.FileID)
		}
		for _, parent := range paths[1:] {
			if owners[parent] != nil {
				return fmt.Errorf("Restore output parent is an indexed file: %q", parent)
			}
		}
		var original FileLocation
		if err := tx.Where("file_id = ?", version.FileID).Limit(1).Find(&original).Error; err != nil {
			return err
		}
		result.ResultFileID, result.Outcome = version.FileID, RestoreReconnected
		if !publication.Reconnect || !sourceExists || original.FileID != 0 {
			file, err := newRestoredFile(tx, publication.ParentID, publication.Name)
			if err != nil {
				return err
			}
			result.ResultFileID, result.Outcome = file.ID, RestoreNewFile
			version.ID, version.FileID = 0, file.ID
			if err := recordRegularVersions(tx, &version); err != nil {
				return err
			}
		}

		// Publish only this output, with the directories above it.
		if err := tree.ensure([]string{result.Path}); err != nil {
			return err
		}
		observation := *publication.Original
		observation.FileID, observation.LocationID = result.ResultFileID, location.ID
		observation.Path = result.Path
		observation.ParentID, observation.Name = tree.place(result.Path)
		observation.Signature = result.Signature
		if err := tx.Create(&observation).Error; err != nil {
			return err
		}
		if err := replaceTrackingKeys(tx, result.ResultFileID, publication.Tracking); err != nil {
			return err
		}
		if err := tx.Save(&location).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("publish Restore result failed, %w", err)
	}
	return &result, nil
}

func newRestoredFile(tx *gorm.DB, parentID int64, name string) (*File, error) {
	// Freeze the source's logical parent; never guess another placement after it disappears.
	if parentID != 0 {
		var parent fileRow
		if err := tx.First(&parent, parentID).Error; err != nil {
			return nil, err
		}
		if parent.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
			return nil, fmt.Errorf("Restore Library parent is not a directory")
		}
	}
	if err := entity.ValidatePathComponent(name); err != nil {
		return nil, fmt.Errorf("Restore Library filename is invalid, %w", err)
	}

	// Only a new name is numbered; existing organization and annotations are untouched.
	candidate, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		stored, err := storedChild(tx, parentID, candidate)
		return stored != nil, err
	})
	if err != nil {
		return nil, err
	}
	file := &File{ParentID: parentID, Name: candidate, Kind: entity.FileKind_FILE_KIND_REGULAR}
	if err := createFileRow(tx, file); err != nil {
		return nil, err
	}
	return file, nil
}
