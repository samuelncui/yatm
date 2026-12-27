package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

type RestoreOutcome string

const (
	RestoreReconnected RestoreOutcome = "reconnected"
	RestoreNewFile     RestoreOutcome = "new_file"
	RestoreIgnored     RestoreOutcome = "ignored"
	RestoreDamaged     RestoreOutcome = "damaged"
)

// ErrRestoreRefused marks a restored output that the Library does not take because of what the output or the
// Library holds. Other outputs are not affected, unlike by an error of the Library itself.
var ErrRestoreRefused = errors.New("the Library refuses the restored output")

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

// PublishRestore publishes the results of restored outputs of one Location, all or none, in one metadata
// commit and returns them in the same order. ErrRestoreRefused reports that it does not take one of them.
func (l *Library) PublishRestore(ctx context.Context, publications ...*RestorePublication) ([]*RestoreResult, error) {
	for _, publication := range publications {
		if err := publication.validate(); err != nil {
			return nil, err
		}
		if publication.Result.LocationID != publications[0].Result.LocationID {
			return nil, fmt.Errorf("Restore outputs of several Locations cannot be published together")
		}
	}
	if len(publications) == 0 {
		return nil, nil
	}
	var results []*RestoreResult
	err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		location := new(Location)
		if err := lockRow(tx).First(location, publications[0].Result.LocationID).Error; err != nil {
			return err
		}
		page, err := readRestorePage(tx, location, publications)
		if err != nil {
			return err
		}
		results = make([]*RestoreResult, 0, len(publications))
		for _, publication := range publications {
			result, err := page.publish(publication)
			if err != nil {
				return err
			}
			results = append(results, result)
		}
		return page.settle()
	})
	if err != nil {
		return nil, fmt.Errorf("publish Restore result failed, %w", err)
	}
	return results, nil
}

// validate rejects incomplete caller facts before Library organization changes.
func (publication *RestorePublication) validate() error {
	if publication == nil {
		return fmt.Errorf("Restore publication is missing")
	}
	result := publication.Result
	if result.SourceFileID <= 0 || result.SourceVersionID <= 0 || result.LocationID <= 0 {
		return fmt.Errorf("Restore publication identities are invalid")
	}
	if len(result.Signature) == 0 || len(result.ActualSignature) == 0 || result.ExpectedSize < 0 || result.ActualSize < 0 {
		return fmt.Errorf("Restore publication content facts are incomplete")
	}
	return entity.ValidateRelativePath(result.Path)
}

// restorePage publishes the outputs of one call in its transaction. What they ask of the Catalog is read once for
// all of them, and what they add is inserted together at the end.
type restorePage struct {
	tx       *gorm.DB
	location *Location
	tree     *pathTree
	// owners are the originals at the paths of the outputs and of the directories above them, by path, with those
	// that the page has published so far.
	owners map[string]*FileLocation
	// versions are the source versions that still exist, by ID, bound the Files that have an original, and
	// parents the Library directories of new Files.
	versions map[int64]*FileVersion
	bound    map[int64]bool
	parents  map[int64]*File

	restored []*restoredOriginal
}

// restoredOriginal is one output that becomes the original of its source File, or of the new File created with the
// others of the page, which version is saved to.
type restoredOriginal struct {
	result   *RestoreResult
	original *FileLocation
	tracking []*FileTrackingKey
	created  *File
	version  *FileVersion
}

func readRestorePage(tx *gorm.DB, location *Location, publications []*RestorePublication) (*restorePage, error) {
	page := &restorePage{tx: tx, location: location, tree: newPathTree(tx, originalTable, location.ID),
		versions: make(map[int64]*FileVersion), bound: make(map[int64]bool)}
	paths := make(map[string]bool)
	files, sources, parents := make([]int64, 0, len(publications)), make([]int64, 0, len(publications)), make([]int64, 0, len(publications))
	for _, publication := range publications {
		for above := publication.Result.Path; above != "." && !paths[above]; above = path.Dir(above) {
			paths[above] = true
		}
		files, sources = append(files, publication.Result.SourceFileID), append(sources, publication.Result.SourceVersionID)
		parents = append(parents, publication.ParentID)
	}
	var err error
	if page.owners, err = originalsAt(page.tree, slices.Collect(maps.Keys(paths))); err != nil {
		return nil, err
	}
	var versions []*FileVersion
	if err := tx.Select(versionDatesSelect).Where("id IN ?", sources).Find(&versions).Error; err != nil {
		return nil, fmt.Errorf("read the versions of restored files failed, %w", err)
	}
	for _, version := range versions {
		page.versions[version.ID] = version
	}
	var originals []*FileLocation
	if err := tx.Select("id", "file_id").Where("file_id IN ?", files).Find(&originals).Error; err != nil {
		return nil, fmt.Errorf("read the originals of restored files failed, %w", err)
	}
	for _, original := range originals {
		page.bound[original.FileID] = true
	}
	page.parents, err = (&Library{db: tx}).ReadFileRows(tx.Statement.Context, parents)
	return page, err
}

// publish decides what becomes of one restored output; settle carries it out for all of them.
func (p *restorePage) publish(publication *RestorePublication) (*RestoreResult, error) {
	result := publication.Result

	// A frozen Job remains authoritative after catalog history is merged or removed.
	// Saved content facts are immutable, and the Job froze this version's identity; only its presence is read.
	version := p.versions[result.SourceVersionID]
	sourceExists := version != nil && version.FileID == result.SourceFileID
	if publication.Version != nil {
		version = publication.Version
	} else if !sourceExists {
		return nil, gorm.ErrRecordNotFound
	}

	// Damaged and ignored outputs return their outcome without creating original associations.
	matched := bytes.Equal(result.Signature, result.ActualSignature)
	if !matched {
		if result.Outcome != RestoreDamaged {
			return nil, fmt.Errorf("%w: it does not match the selected version", ErrRestoreRefused)
		}
		result.ResultFileID = 0
		return &result, nil
	}
	if p.location.Ignored(result.Path, false) {
		result.Outcome, result.ResultFileID = RestoreIgnored, 0
		return &result, nil
	}
	if publication.Original == nil || !fs.FileMode(publication.Original.Mode).IsRegular() ||
		publication.Original.Size != result.ActualSize || !bytes.Equal(publication.Original.Signature, result.ActualSignature) {
		return nil, fmt.Errorf("%w: its observation is incomplete", ErrRestoreRefused)
	}

	// Even a stale index owns its path; content equality does not authorize taking another File's slot.
	if owner := p.owners[result.Path]; owner != nil {
		return nil, usertext.With(fmt.Errorf("%w: its path is already linked to File %d", ErrRestoreRefused, owner.FileID), "Another File in the Library has the path of this restored file. Restore to a different directory.")
	}
	for parent := path.Dir(result.Path); parent != "."; parent = path.Dir(parent) {
		if p.owners[parent] != nil {
			return nil, usertext.With(fmt.Errorf("%w: its parent is an indexed file: %q", ErrRestoreRefused, parent), "The Library has a file where this restore needs a directory. Restore to a different directory.")
		}
	}
	// Only this output becomes an original.
	original := *publication.Original
	original.LocationID, original.Path, original.Signature = p.location.ID, result.Path, result.Signature
	restored := &restoredOriginal{result: &result, original: &original, tracking: publication.Tracking}
	result.ResultFileID, result.Outcome = result.SourceFileID, RestoreReconnected
	if !publication.Reconnect || !sourceExists || p.bound[result.SourceFileID] {
		file, err := p.newFile(publication.ParentID, publication.Name)
		if err != nil {
			return nil, err
		}
		result.ResultFileID, result.Outcome = 0, RestoreNewFile
		restored.created, restored.version = file, version
	}
	p.restored, p.owners[original.Path] = append(p.restored, restored), &original
	if restored.created == nil {
		p.bound[result.SourceFileID] = true
	}
	return &result, nil
}

// settle inserts what the outputs add and records the new state of the Location when one became an original.
func (p *restorePage) settle() error {
	if len(p.restored) == 0 {
		return nil
	}
	paths, created := make([]string, 0, len(p.restored)), make([]*File, 0, len(p.restored))
	for _, restored := range p.restored {
		paths = append(paths, restored.original.Path)
		if restored.created != nil {
			created = append(created, restored.created)
		}
	}
	if err := p.tree.ensure(paths); err != nil {
		return err
	}
	if err := createNumberedFiles(p.tx, created); err != nil {
		return err
	}

	originals := make([]*FileLocation, 0, len(p.restored))
	var versions []*FileVersion
	var evidence []*FileTrackingKey
	for _, restored := range p.restored {
		original := restored.original
		original.ParentID, original.Name = p.tree.place(original.Path)
		original.FileID, originals = restored.result.SourceFileID, append(originals, original)
		if restored.created == nil {
			// Evidence of a File that is reconnected can be left from before.
			if err := replaceTrackingKeys(p.tx, original.FileID, restored.tracking); err != nil {
				return err
			}
			continue
		}
		original.FileID, restored.result.ResultFileID = restored.created.ID, restored.created.ID
		saved := *restored.version
		saved.ID, saved.FileID = 0, original.FileID
		versions, evidence = append(versions, &saved), append(evidence, trackingKeysOf(original.FileID, restored.tracking)...)
	}
	if err := recordRegularVersions(p.tx, versions...); err != nil {
		return err
	}
	if err := insertOriginals(p.tx, originals, evidence); err != nil {
		return err
	}
	return p.tx.Save(p.location).Error
}

// newFile returns the logical File that an output needs, for settle to create. Only its name is numbered then;
// existing organization and annotations are untouched.
func (p *restorePage) newFile(parentID int64, name string) (*File, error) {
	// Freeze the source's logical parent; never guess another placement after it disappears.
	if parentID != 0 {
		parent := p.parents[parentID]
		if parent == nil {
			return nil, fmt.Errorf("%w: the Library directory of its File is gone", ErrRestoreRefused)
		}
		if parent.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
			return nil, fmt.Errorf("%w: the Library parent of its File is not a directory", ErrRestoreRefused)
		}
	}
	if err := entity.ValidatePathComponent(name); err != nil {
		return nil, fmt.Errorf("%w: its Library filename is invalid, %w", ErrRestoreRefused, err)
	}
	return &File{ParentID: parentID, Name: name, Kind: entity.FileKind_FILE_KIND_REGULAR}, nil
}
