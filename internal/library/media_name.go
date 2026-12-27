package library

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

// ErrInvalidMediaName marks a Media name the Library refuses.
var ErrInvalidMediaName = errors.New("invalid Media name")

// RenameMedia changes only the Library name of one Media; identity, profile and the medium itself stay as they are.
// The name is trimmed and follows the Volume name rule; an absent Media is gorm.ErrRecordNotFound.
func (l *Library) RenameMedia(ctx context.Context, id int64, name string) (*Media, error) {
	name = strings.TrimSpace(name)
	if err := entity.ValidatePathComponent(name); err != nil {
		return nil, usertext.With(fmt.Errorf("%w, %w", ErrInvalidMediaName, err), "Give the Media a name of 1 to 255 bytes without \"/\".")
	}

	db := l.db.WithContext(ctx)
	// GORM writes the new value into its model, so the shared one is not it.
	result := db.Model(&Media{}).Where("id = ?", id).Update("name", name)
	if result.Error != nil {
		return nil, fmt.Errorf("rename Media failed, id=%d, %w", id, result.Error)
	}

	// Read back the stored row, which also reports a Media that does not exist.
	stored := new(Media)
	if err := db.First(stored, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("Media does not exist, id=%d, %w", id, err)
		}
		return nil, fmt.Errorf("get renamed Media failed, id=%d, %w", id, err)
	}
	return stored, nil
}
