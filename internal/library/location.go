package library

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/ignore"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrLocationConflict   = errors.New("Location changed; reload and retry")
	ErrLocationUnverified = errors.New("Location root is not usable for access")
	// ErrLocationRootTaken marks a root path that another Location of the same executor has.
	ErrLocationRootTaken = errors.New("another Location has this root path")
)

// LocationTrashDirectory is the reserved, browsable recycle bin of a Location.
const LocationTrashDirectory = ".trash"

// IsLocationTrashPath identifies content excluded from collection and business selections.
// It must not be used as a filesystem access exclusion: browsing and moving out are allowed.
func IsLocationTrashPath(relative string) bool {
	return relative == LocationTrashDirectory || strings.HasPrefix(relative, LocationTrashDirectory+"/")
}

// IsLocationTrashContent distinguishes payload from the managed root and batch containers.
func IsLocationTrashContent(relative string) bool {
	parts := strings.SplitN(relative, "/", 3)
	if len(parts) != 3 || parts[0] != LocationTrashDirectory || parts[2] == "" {
		return false
	}
	_, err := uuid.Parse(parts[1])
	return err == nil
}

type Location struct {
	ID            int64                  `gorm:"primaryKey;autoIncrement" json:"id"`
	Name          string                 `gorm:"type:varchar(256);not null" json:"name"`
	ExecutorID    string                 `gorm:"type:varchar(128);not null" json:"executor_id"`
	RootPath      string                 `gorm:"type:varchar(4096);not null" json:"root_path"`
	Config        *entity.LocationConfig `gorm:"type:bytes" json:"config"`
	RestoreTarget bool                   `json:"restore_target"`
	CreatedAtNS   int64                  `gorm:"autoCreateTime:nano" json:"created_at_ns,string"`
	// Revision is the time of the last change, kept strictly increasing; edits check it, and the
	// API's updated time reads it.
	Revision int64 `gorm:"not null" json:"revision"`
	matcher  *ignore.Matcher
}

func (s *Location) CatalogEntity() *entity.Location {
	config := new(entity.LocationConfig)
	if s.Config != nil {
		config = proto.Clone(s.Config).(*entity.LocationConfig)
	}
	return &entity.Location{Id: s.ID, Name: s.Name, ExecutorId: s.ExecutorID, RootPath: s.RootPath,
		Config:   config,
		Revision: s.Revision, CreatedAtNs: s.CreatedAtNS, UpdatedAtNs: s.Revision,
		RestoreTarget: s.RestoreTarget}
}

// BeforeSave invalidates cursors through the same GORM path as every catalog mutation.
func (s *Location) BeforeSave(*gorm.DB) error {
	s.Revision = maxLocationRevision(s.Revision, time.Now().UnixNano())
	s.matcher = compileLocationIgnore(s.Config.GetIgnore())
	return nil
}

// AfterFind compiles the Ignore rules that every save already validated.
func (s *Location) AfterFind(*gorm.DB) error {
	s.matcher = compileLocationIgnore(s.Config.GetIgnore())
	return nil
}

// Ignored applies this Location's user Ignore rules to one relative path.
func (s *Location) Ignored(value string, directory bool) bool {
	return s.ignoreMatcher().Match(value, directory)
}

// IgnoreScope resolves the user Ignore decision of one directory once; every entry of
// that directory is then decided by name, independently of path depth.
func (s *Location) IgnoreScope(relative string) *ignore.Scope {
	return s.ignoreMatcher().Scope(relative)
}

// ignoreMatcher returns the compiled user Ignore matcher, compiling on demand for a
// Location that was constructed without a catalog read.
func (s *Location) ignoreMatcher() *ignore.Matcher {
	if s.matcher != nil {
		return s.matcher
	}
	return compileLocationIgnore(s.Config.GetIgnore())
}

func compileLocationIgnore(value *entity.IgnoreRules) *ignore.Matcher {
	return ignore.Compile(value.GetText())
}

func maxLocationRevision(previous, now int64) int64 {
	if now > previous {
		return now
	}
	return previous + 1
}

// checkLocationRoot refuses a root path that another Location of the same executor has. No index
// holds this: PostgreSQL limits an index entry to less than a root path may take. A caller that
// writes concurrently holds locationRoots from this check through its write.
func checkLocationRoot(db *gorm.DB, s *Location) error {
	var others int64
	if err := db.Model(&Location{}).Where("executor_id = ? AND root_path = ? AND id <> ?", s.ExecutorID, s.RootPath, s.ID).
		Count(&others).Error; err != nil {
		return fmt.Errorf("check Location root failed, root_path=%q, %w", s.RootPath, err)
	}
	if others > 0 {
		return usertext.With(fmt.Errorf("%w, root_path=%q", ErrLocationRootTaken, s.RootPath), "Another Location uses this directory. Select another directory.")
	}
	return nil
}

// GetLocationForJob reads the Location a Job is about to admit.
func (l *Library) GetLocationForJob(ctx context.Context, id int64) (*Location, error) {
	var source Location
	if err := l.readDB().WithContext(ctx).First(&source, id).Error; err != nil {
		return nil, err
	}
	return &source, nil
}

// NormalizeIgnoreRules validates configured gitignore text without rewriting its rules.
func NormalizeIgnoreRules(value *entity.IgnoreRules) (*entity.IgnoreRules, error) {
	// Absent configuration means no user exclusions, not another encoding.
	if value == nil {
		return &entity.IgnoreRules{Format: "gitignore"}, nil
	}
	if value.Format != "gitignore" {
		return nil, fmt.Errorf("unsupported Ignore format %q", value.Format)
	}
	if !utf8.ValidString(value.Text) || strings.ContainsRune(value.Text, 0) {
		return nil, fmt.Errorf("Ignore text must be valid UTF-8 without NUL")
	}
	return proto.Clone(value).(*entity.IgnoreRules), nil
}

func validateLocation(s *Location) error {
	// A display name is also one safe logical import-directory component.
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 200 {
		return usertext.With(fmt.Errorf("invalid Location name %q", s.Name), "Give the Location a name of 1 to 200 bytes.")
	}
	if err := entity.ValidatePathComponent(s.Name); err != nil {
		return usertext.With(fmt.Errorf("invalid Location name, %w", err), "A Location name cannot be \".\" or \"..\", and cannot contain \"/\". Change the name.")
	}

	// Filesystem admission belongs to the Executor; persistence still rejects malformed paths.
	if s.ExecutorID == "" || !filepath.IsAbs(s.RootPath) || filepath.Clean(s.RootPath) != s.RootPath || strings.ContainsRune(s.RootPath, 0) ||
		len(s.RootPath) > entity.MaxPathBytes {
		return fmt.Errorf("invalid Location root path %q", s.RootPath)
	}
	if s.Config == nil {
		s.Config = new(entity.LocationConfig)
	}
	exclusions, err := NormalizeIgnoreRules(s.Config.Ignore)
	if err != nil {
		return err
	}
	s.Config.Ignore = exclusions
	return nil
}

func (l *Library) CreateLocation(ctx context.Context, s *Location) error {
	// Validate the registration before looking at others.
	if err := validateLocation(s); err != nil {
		return err
	}

	// New registrations start from the default YATM entry rules; the text stays editable.
	s.Config.Ignore = WithDefaultLocationIgnore(s.Config.Ignore)

	// Registration records the path, but does not claim a complete directory observation.
	s.ID = 0
	l.locationRoots.Lock()
	defer l.locationRoots.Unlock()
	db := l.db.WithContext(ctx)
	if err := checkLocationRoot(db, s); err != nil {
		return err
	}
	if err := db.Create(s).Error; err != nil {
		return fmt.Errorf("register Location failed, %w", err)
	}
	return nil
}

func (l *Library) GetLocation(ctx context.Context, id int64) (*Location, error) {
	if id <= 0 {
		return nil, fmt.Errorf("invalid Location ID %d", id)
	}
	var source Location
	if err := l.readDB().WithContext(ctx).First(&source, id).Error; err != nil {
		return nil, fmt.Errorf("get Location failed, %w", err)
	}
	return &source, nil
}

// LocationListFilter constrains an ID-ordered page of registered directories.
type LocationListFilter struct {
	AfterID       int64
	Limit         int
	RestoreTarget *bool
	Query         string
}

// ListLocations searches registered metadata without accessing the filesystem.
func (l *Library) ListLocations(ctx context.Context, filter LocationListFilter) ([]*Location, bool, error) {
	// Reject invalid bounds before building the catalog query.
	if filter.Limit <= 0 || filter.Limit > 1000 {
		return nil, false, fmt.Errorf("%w, Location limit=%d", ErrInvalidPage, filter.Limit)
	}
	if filter.AfterID < 0 {
		return nil, false, fmt.Errorf("%w, Location after_id must not be negative", ErrInvalidPage)
	}

	// Apply literal search and preference filters before paging, including the sentinel row.
	query := l.readDB().WithContext(ctx).Where("id > ?", filter.AfterID)
	if filter.RestoreTarget != nil {
		query = query.Where("restore_target = ?", *filter.RestoreTarget)
	}
	if !validText(filter.Query) {
		return nil, false, fmt.Errorf("%w, Location query is not valid UTF-8 text", ErrInvalidPage)
	}
	if text := strings.TrimSpace(filter.Query); text != "" {
		query = query.Where(clause.Or(containsExpression("name", text), containsExpression("root_path", text)))
	}
	var rows []*Location
	if err := query.Order("id").Limit(filter.Limit + 1).Find(&rows).Error; err != nil {
		return nil, false, fmt.Errorf("list Locations failed, %w", err)
	}

	// Catalog ordering is identity-based; updates do not reorder a source.
	more := len(rows) > filter.Limit
	if more {
		rows = rows[:filter.Limit]
	}
	return rows, more, nil
}

func (l *Library) UpdateLocation(ctx context.Context, s *Location) (*Location, error) {
	// Validate the complete replacement before changing the registered Location.
	if err := validateLocation(s); err != nil {
		return nil, err
	}

	// A configuration change keeps every recorded association and its tracking evidence. Evidence
	// only ever confirms: a listing, a Preview read or a Scan match that observes a path must still
	// agree with it, so an entry whose root moved away simply stops confirming instead of being
	// assumed. Dropping it instead made an Ignore edit silently unconfirm every File of the
	// Location until an operator scanned the whole tree again.
	l.locationRoots.Lock()
	defer l.locationRoots.Unlock()
	db := l.db.WithContext(ctx)
	var stored Location
	if err := db.First(&stored, s.ID).Error; err != nil {
		return s, err
	}
	stored.Name, stored.RootPath, stored.Config = s.Name, s.RootPath, s.Config
	stored.RestoreTarget = s.RestoreTarget
	if err := checkLocationRoot(db, &stored); err != nil {
		return s, err
	}
	if err := db.Save(&stored).Error; err != nil {
		return s, err
	}
	*s = stored
	return s, nil
}

// LocationDeleteResult reports what one unregistration removes, or would remove under a dry run.
type LocationDeleteResult struct {
	Locations int64
	Originals int64
}

// DeleteLocation removes catalog references only, under the same source operation boundary.
// A dry run counts the same rows without deleting them.
func (l *Library) DeleteLocation(ctx context.Context, id int64, dryRun bool) (*LocationDeleteResult, error) {
	result := new(LocationDeleteResult)
	if dryRun {
		// A report only reads, so it stays off the write connection.
		db := l.readDB().WithContext(ctx)
		var stored Location
		if err := db.First(&stored, id).Error; err != nil {
			return nil, err
		}
		result.Locations = 1
		if err := db.Model(&FileLocation{}).Where("location_id = ? AND is_dir = ?", id, false).Count(&result.Originals).Error; err != nil {
			return nil, err
		}
		return result, nil
	}
	// Tracking keys and originals go in bounded batches, each one write with the directories it leaves empty,
	// then the Location; every batch leaves a valid state, so a repeat after a failure continues from it.
	db := l.db.WithContext(ctx)
	var stored Location
	if err := db.First(&stored, id).Error; err != nil {
		return nil, err
	}
	var after treeRow
	for more := true; more; {
		var originals []*FileLocation
		if err := resource.WriteTransaction(db, func(tx *gorm.DB) (err error) {
			if err := lockRow(tx).Select("id").First(&Location{}, id).Error; err != nil {
				return err
			}
			originals, err = filesAfter[FileLocation](newPathTree(tx, originalTable, id), after, deleteBatch)
			if err != nil || len(originals) == 0 {
				return err
			}
			fileIDs := make([]int64, 0, len(originals))
			for _, original := range originals {
				fileIDs = append(fileIDs, original.FileID)
			}
			if err := tx.Where("file_id IN ?", fileIDs).Delete(&FileTrackingKey{}).Error; err != nil {
				return err
			}
			return deleteOriginals(tx, originals)
		}); err != nil {
			return nil, err
		}
		result.Originals += int64(len(originals))
		if more = len(originals) == deleteBatch; more {
			after = originals[len(originals)-1].treeRow()
		}
	}
	if err := db.Delete(&stored).Error; err != nil {
		return nil, err
	}
	result.Locations = 1
	return result, nil
}
