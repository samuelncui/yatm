package library

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// positionBatchSize bounds the Positions one publication INSERT writes. Its 14 columns per row stay
// well below the bound parameters SQLite (32,766) and PostgreSQL (65,535) accept in one statement.
const positionBatchSize = 1000

// mediaCommitBatchSize bounds the files one CommitMedia transaction publishes and holds in memory.
// Each commit writes again every index page its batch changed, and new signatures land on random pages
// of an index that spans every Media, so a smaller batch rewrites the same pages more often; the
// development performance guide records the measurement. Statements stay at positionBatchSize.
const mediaCommitBatchSize = 200 * positionBatchSize

// CommitMedia publishes one ordered set of new physical files, creating the Media when requested has
// no ID. It commits the files in batches of mediaCommitBatchSize, each with the files' Positions and
// selected versions, the directories above them, the Media totals and the versions of the
// originals whose content they cover, so every commit leaves a valid Library. A failure keeps the
// committed batches, and a repeat of the same files continues after the copies the Media holds.
// A new Media's ID reaches requested when its first batch commits, also when a later batch fails;
// requested keeps no ID while nothing is committed. A Media series member that is lost takes no copies.
func (l *Library) CommitMedia(
	ctx context.Context,
	requested *Media,
	source MediaFileSource,
) (*Media, error) {
	return l.commitMedia(ctx, requested, source, mediaCommitBatchSize)
}

// commitMedia is CommitMedia with batches of batch files.
func (l *Library) commitMedia(ctx context.Context, requested *Media, source MediaFileSource, batch int) (*Media, error) {
	// Reject incomplete publication inputs before reading the source.
	if err := validateMedia(requested); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, fmt.Errorf("commit Media failed, file source is nil")
	}

	// Validate the ordered files outside the Catalog and publish each full batch in its own transaction.
	commit := &mediaCommit{db: l.db.WithContext(ctx), requested: requested, batch: batch}
	if err := source(ctx, commit.add); err != nil {
		return nil, fmt.Errorf("commit Media files failed, identity=%q, %w", requested.Identity, err)
	}

	// The last batch also registers a new Media without files and updates the totals of one that gained none.
	if len(commit.pending) > 0 || commit.state.media == nil {
		if err := commit.flush(); err != nil {
			return nil, err
		}
	}
	return commit.state.media, nil
}

// mediaCommit carries one CommitMedia from batch to batch.
type mediaCommit struct {
	db        *gorm.DB
	requested *Media
	batch     int
	state     mediaCommitState
	previous  string
	pending   []mediaCommitFile
}

// mediaCommitState is what the committed batches established.
type mediaCommitState struct {
	// media is the published Media with its totals, nil before the first commit.
	media *Media
	// repeating reports that the Media may hold copies of these files from an interrupted commit; the
	// first file it does not hold ends the check.
	repeating bool
}

// mediaCommitFile is one validated file as its batch holds it until the transaction: the facts of its
// Position, in a compact form because a batch holds many files, and the version an Archive selected
// for it, if any.
type mediaCommitFile struct {
	path                   string
	signature              []byte
	size                   int64
	storedSize             *int64
	mode                   uint32
	mtimeNS, writtenAtNS   int64
	checkedAtNS, healthJob int64
	storage                *entity.StorageMetadata
	version                *FileVersion
}

// occupied is the bytes the copy occupies on its Media: its stored size when it has one, else its size.
func (f *mediaCommitFile) occupied() int64 {
	if f.storedSize != nil {
		return *f.storedSize
	}
	return f.size
}

// position is the file's new Position on the Media. Physical inventory has no File owner; verified
// versions resolve it by content. A copy just written has nothing to compare with and is healthy.
func (f *mediaCommitFile) position(mediaID int64) *Position {
	return &Position{
		Signature: f.signature,
		MediaID:   mediaID, Path: f.path, WrittenAtNS: f.writtenAtNS, Size: f.size, StoredSize: f.storedSize,
		Mode: f.mode, MtimeNS: f.mtimeNS,
		StorageMetadata: f.storage,
		HealthStatus:    entity.PositionHealth_POSITION_HEALTH_HEALTHY,
		HealthDetail:    &entity.PositionHealthDetail{CheckedAtNs: f.checkedAtNS, JobId: f.healthJob},
	}
}

// add validates one streamed file against the previous path and publishes the batch it completes.
func (c *mediaCommit) add(file *MediaFile) error {
	entry, err := newMediaCommitFile(c.requested, file, c.previous)
	if err != nil {
		return err
	}
	c.previous = file.Path
	c.pending = append(c.pending, entry)
	if len(c.pending) < c.batch {
		return nil
	}
	return c.flush()
}

// flush publishes the pending files in one transaction and keeps what it established once it commits.
func (c *mediaCommit) flush() error {
	var next mediaCommitState
	if err := resource.WriteTransaction(c.db, func(tx *gorm.DB) error {
		// The first batch resolves the Media; a repeated transaction starts again from the committed state.
		next = c.state
		adopted, stored := false, new(Media)
		if next.media == nil {
			var err error
			if adopted, err = next.resolve(tx, c.requested); err != nil {
				return err
			}
			stored = next.media
		} else if err := lockRow(tx).Select("id", "profile").First(stored, next.media.ID).Error; err != nil {
			return fmt.Errorf("lock Media for commit failed, media_id=%d, %w", next.media.ID, err)
		}

		// The copies of a lost member are missing, so it takes no new ones.
		if stored.Profile.GetSeries().GetLost() {
			return fmt.Errorf("%w, Media %d is lost and takes no copies", ErrInvalidSeries, stored.ID)
		}

		// A repeat continues after the copies an interrupted commit published. A new Media whose
		// identity is registered continues only when it already holds the first copy.
		files := c.pending
		if next.repeating {
			held, repeating, err := publishedMediaFiles(tx, next.media.ID, files)
			if err != nil {
				return err
			}
			if adopted && held == 0 {
				return fmt.Errorf("Media identity is already registered, kind=%s identity=%q", c.requested.Kind, c.requested.Identity)
			}
			files, next.repeating = files[held:], repeating
		}

		// Publish the batch with the totals it adds.
		written, err := publishMediaFiles(tx, next.media.ID, files)
		if err != nil {
			return err
		}
		next.media, err = updateMediaTotals(tx, next.media, c.requested.CapacityBytes, written)
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	c.state = next
	c.pending = c.pending[:0]
	// Like a GORM Create, the committed record's identity reaches the caller's Media, so a later
	// publication to the same value appends to it.
	if c.requested.ID == 0 {
		c.requested.ID, c.requested.CreatedAtNS = next.media.ID, next.media.CreatedAtNS
	}
	return nil
}

// resolve reads the requested Media, or creates a new one. Admission already resolved an existing
// Media's identity and immutable profile. A new Media whose identity is registered with the same
// profile is the one an interrupted commit created; the caller requires the first copy as proof.
func (s *mediaCommitState) resolve(tx *gorm.DB, requested *Media) (bool, error) {
	// Read the current totals of an existing Media; every later batch keeps them in memory.
	if requested.ID != 0 {
		stored := new(Media)
		if err := lockRow(tx).First(stored, requested.ID).Error; err != nil {
			return false, fmt.Errorf("read Media for commit failed, media_id=%d, %w", requested.ID, err)
		}
		s.media, s.repeating = stored, true
		return false, nil
	}

	// A registered identity is either this publication's own or taken by another Media.
	stored := new(Media)
	found := lockRow(tx).Where("kind = ? AND identity = ?", requested.Kind, requested.Identity).Limit(1).Find(stored)
	if found.Error != nil {
		return false, fmt.Errorf("read Media for commit failed, identity=%q, %w", requested.Identity, found.Error)
	}
	if found.RowsAffected != 0 {
		if !stored.Profile.EqualExceptSeries(requested.Profile) {
			return false, fmt.Errorf("Media identity is already registered, kind=%s identity=%q", requested.Kind, requested.Identity)
		}
		s.media, s.repeating = stored, true
		return true, nil
	}

	// First publication establishes the new identity and its creation instant.
	created := *requested
	if created.CreatedAtNS == 0 {
		created.CreatedAtNS = time.Now().UnixNano()
	}
	if err := tx.Create(&created).Error; err != nil {
		return false, fmt.Errorf("create Media for commit failed, identity=%q, %w", requested.Identity, err)
	}
	s.media = &created
	return false, nil
}

// publishedMediaFiles counts the leading files whose copies the Media already holds, and reports
// whether every file was held, so the next batch checks again. The copies an interrupted commit
// published are a prefix of the same ordered files. A held path with other content is another copy,
// which this publication cannot replace.
func publishedMediaFiles(tx *gorm.DB, mediaID int64, files []mediaCommitFile) (int, bool, error) {
	tree := newPathTree(tx, positionTable, mediaID)
	for start := 0; start < len(files); start += positionBatchSize {
		chunk := files[start:min(start+positionBatchSize, len(files))]
		paths := make([]string, 0, len(chunk))
		for _, file := range chunk {
			paths = append(paths, file.path)
		}
		held, err := entriesAt[Position](tree, "entry.path, entry.signature, entry.size", paths, false)
		if err != nil {
			return 0, false, fmt.Errorf("read published Media copies failed, %w", err)
		}
		byPath := make(map[string]*Position, len(held))
		for _, position := range held {
			byPath[position.Path] = position
		}
		for index, file := range chunk {
			stored, ok := byPath[file.path]
			if !ok {
				return start + index, false, nil
			}
			if stored.Size != file.size || !bytes.Equal(stored.Signature, file.signature) {
				return 0, false, fmt.Errorf("Media holds another copy at path, media_id=%d path=%q", mediaID, file.path)
			}
		}
	}
	return len(files), true, nil
}

// publishMediaFiles writes one batch of new files and returns the bytes they occupy: their
// Positions, the directories above them, the versions an Archive selected and the versions of the
// originals whose content they cover.
func publishMediaFiles(tx *gorm.DB, mediaID int64, files []mediaCommitFile) (int64, error) {
	if len(files) == 0 {
		return 0, nil
	}
	if err := requireSelectedFiles(tx, files); err != nil {
		return 0, err
	}

	// Create the directories that the Media does not have yet, since the files refer to them.
	paths := make([]string, 0, len(files))
	for index := range files {
		paths = append(paths, files[index].path)
	}
	tree := newPathTree(tx, positionTable, mediaID)
	if err := tree.ensure(paths); err != nil {
		return 0, err
	}

	// Insert the files in bounded statements.
	var written, first, last int64
	for chunk := range slices.Chunk(files, positionBatchSize) {
		positions := make([]*Position, 0, len(chunk))
		for index := range chunk {
			written += chunk[index].occupied()
			position := chunk[index].position(mediaID)
			position.ParentID, position.Name = tree.place(position.Path)
			positions = append(positions, position)
		}
		if err := tx.Create(positions).Error; err != nil {
			return 0, fmt.Errorf("create Media positions failed, media_id=%d, %w", mediaID, err)
		}
		for _, position := range positions {
			if first == 0 || position.ID < first {
				first = position.ID
			}
			last = max(last, position.ID)
		}
	}

	// Record each selected File's version before covered originals, so an Archive keeps the facts it chose.
	versions := make([]*FileVersion, 0, len(files))
	for index := range files {
		if files[index].version != nil {
			versions = append(versions, files[index].version)
		}
	}
	if err := recordRegularVersions(tx, versions...); err != nil {
		return 0, err
	}

	// The batch's own copies, the IDs it just inserted, scope the covered originals. The Media is no condition,
	// because an index of the Media could be read for all of its copies.
	copies := tx.Model(ModelPosition).Select("signature").Where("id BETWEEN ? AND ?", first, last)
	if err := reconcileCoveredVersions(tx, tx.Where("file_locations.signature IN (?)", copies)); err != nil {
		return 0, err
	}
	return written, nil
}

// requireSelectedFiles fails the batch when a File an Archive selected is no longer a regular File, for
// example the raw input of a running Archive that Trim removed: its version would name no File.
func requireSelectedFiles(tx *gorm.DB, files []mediaCommitFile) error {
	selected := make(map[int64]bool)
	for index := range files {
		if version := files[index].version; version != nil {
			selected[version.FileID] = false
		}
	}
	ids := slices.Sorted(maps.Keys(selected))
	for chunk := range slices.Chunk(ids, positionBatchSize) {
		var found []int64
		if err := tx.Model(ModelFile).Where("id IN ? AND kind = ?", chunk, entity.FileKind_FILE_KIND_REGULAR).
			Pluck("id", &found).Error; err != nil {
			return fmt.Errorf("read selected Archive Files failed, %w", err)
		}
		for _, id := range found {
			selected[id] = true
		}
	}
	for _, id := range ids {
		if !selected[id] {
			return fmt.Errorf("selected Archive File is missing or not regular, file_id=%d", id)
		}
	}
	return nil
}

// updateMediaTotals adds a batch's written bytes to the Media: a requested capacity replaces the stored
// one, and a Tape's capacity is at least what it holds. It returns the updated Media as a new value.
func updateMediaTotals(tx *gorm.DB, stored *Media, capacity, written int64) (*Media, error) {
	media := *stored
	media.WrittenBytes += written
	if capacity > 0 {
		media.CapacityBytes = capacity
	}
	if media.Kind == entity.MediaKind_MEDIA_KIND_TAPE && media.CapacityBytes < media.WrittenBytes {
		media.CapacityBytes = media.WrittenBytes
	}
	if err := tx.Model(&Media{ID: media.ID}).Updates(map[string]any{
		"written_bytes": media.WrittenBytes, "capacity_bytes": media.CapacityBytes,
	}).Error; err != nil {
		return nil, fmt.Errorf("update Media totals failed, media_id=%d, %w", media.ID, err)
	}
	return &media, nil
}

// newMediaCommitFile validates one streamed file and derives its Position facts and selected version.
func newMediaCommitFile(media *Media, file *MediaFile, previous string) (mediaCommitFile, error) {
	// Validate physical facts before deriving any explicitly selected logical identity.
	if err := validateMediaFile(media, file, previous); err != nil {
		return mediaCommitFile{}, err
	}
	mtimeNS, err := entity.Nanoseconds(file.ModTime)
	if err != nil {
		return mediaCommitFile{}, fmt.Errorf("convert Media file mtime, path=%q: %w", file.Path, err)
	}
	writtenAtNS, err := entity.Nanoseconds(file.WriteTime)
	if err != nil {
		return mediaCommitFile{}, fmt.Errorf("convert Media file write time, path=%q: %w", file.Path, err)
	}
	var signature []byte
	if len(file.Hash) > 0 {
		signature, err = entity.NewFileSignature(file.Hash, file.Size)
		if err != nil {
			return mediaCommitFile{}, err
		}
	}

	// An Archive saves the content of the File it selected; its preparation admitted a regular File.
	var version *FileVersion
	if expected := file.Expected; expected != nil {
		if expected.FileId <= 0 {
			return mediaCommitFile{}, fmt.Errorf("selected Archive File identity is missing")
		}
		mode, versionMtimeNS := uint32(file.Mode), mtimeNS
		// A recorded identity survives unless the copy read other content; unknown content takes the copy's facts.
		if KeepsSignature(expected, signature) {
			signature = expected.Signature
			mode, versionMtimeNS = expected.Mode, expected.MtimeNs
		}
		now := time.Now().UnixNano()
		version = &FileVersion{FileID: expected.FileId, Signature: signature, Size: file.Size,
			Mode: mode, MtimeNS: versionMtimeNS, FirstArchivedAtNS: &now, LastArchivedAtNS: &now}
	}

	// A copy just written is checked when it was written.
	checkedAtNS := file.CheckedAtNS
	if checkedAtNS == 0 {
		checkedAtNS = writtenAtNS
	}
	return mediaCommitFile{
		path: file.Path, signature: nullableSignature(signature), size: file.Size, storedSize: file.StoredSize,
		mode: uint32(file.Mode), mtimeNS: mtimeNS, writtenAtNS: writtenAtNS,
		checkedAtNS: checkedAtNS, healthJob: file.HealthJobID, storage: file.StorageMetadata, version: version,
	}, nil
}

func validateMediaFile(media *Media, file *MediaFile, previous string) error {
	// Validate portable file facts before checking format-specific placement.
	if file == nil {
		return fmt.Errorf("Media file is nil")
	}
	if err := entity.ValidateRelativePath(file.Path); err != nil {
		return err
	}
	if file.Size < 0 {
		return fmt.Errorf("Media file size is invalid, path=%q size=%d", file.Path, file.Size)
	}
	if previous != "" && file.Path <= previous {
		return fmt.Errorf("Media files are not strictly ordered, previous=%q path=%q", previous, file.Path)
	}

	// Immutable cartridge facts select the required physical placement representation.
	if err := validateStorageMetadata(media.Profile, file.StorageMetadata, file.StoredSize); err != nil {
		return fmt.Errorf("Media storage position is invalid, path=%q, %w", file.Path, err)
	}
	return nil
}
