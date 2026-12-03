package demo

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/entity"
	discdevice "github.com/samuelncui/yatm/internal/device/disc"
	"github.com/samuelncui/yatm/internal/library"
)

// discBurnedAt fixes the Demo Disc's filesystem UUID, derived like the UUID a real burn reports.
var discBurnedAt = time.Date(2026, time.August, 21, 14, 5, 33, 0, time.UTC)

// discFiles are existing Demo Files that also have a copy on the Disc. Two of them have a damaged or
// missing Volume copy, so the Disc is the healthy one.
var discFiles = map[string]bool{
	"featured/documents/vendor-contract.txt": true,
	"featured/photos/location-notes.txt":     true,
	"featured/projects/aurora/budget.csv":    true,
	"featured/projects/aurora/roadmap.md":    true,
}

// seedDisc registers one closed Disc holding copies of existing Demo Files. A Disc burn needs an optical
// drive, so the Demo makes the one Library call a Disc Archive ends in: CommitMedia with each File's
// ExpectedFile, which creates the Disc with the identity, label and type a burned disc reports and
// publishes a copy at each Position. fileIDs maps fixture paths to their Library Files.
func seedDisc(ctx context.Context, lib *library.Library, files []fixtureFile, fileIDs map[string]int64) error {
	_, identity := discdevice.BurnUUID(discBurnedAt)
	const name = "Review Disc 01"
	profile := entity.NewDiscProfile(name)
	profile.Type = "BD-R"

	// Positions are yielded in Media path order, which the sorted fixture list already follows.
	var physical []*library.MediaFile
	for _, item := range files {
		if !discFiles[item.path] {
			continue
		}
		fileID := fileIDs[item.path]
		if fileID == 0 {
			return fmt.Errorf("Demo Disc source File is missing, path=%q", item.path)
		}
		digest := sha256.Sum256(item.content)
		signature, err := entity.NewFileSignature(digest[:], int64(len(item.content)))
		if err != nil {
			return err
		}
		mtimeNS, err := entity.Nanoseconds(discBurnedAt)
		if err != nil {
			return fmt.Errorf("convert Demo Disc mtime failed, %w", err)
		}
		physical = append(physical, &library.MediaFile{
			Path: item.path, Size: int64(len(item.content)), Mode: fs.FileMode(0o444),
			ModTime: discBurnedAt, WriteTime: discBurnedAt, Hash: digest[:],
			Expected: &entity.ExpectedFile{FileId: fileID, Signature: signature,
				SizeBytes: int64(len(item.content)), Mode: 0o444, MtimeNs: mtimeNS},
		})
	}
	createdAtNS, err := entity.Nanoseconds(discBurnedAt)
	if err != nil {
		return fmt.Errorf("convert Demo Disc creation time failed, %w", err)
	}
	if _, err := lib.CommitMedia(ctx, &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: identity, Name: name, Profile: profile,
		CreatedAtNS: createdAtNS, CapacityBytes: 25_025_314_816,
	}, mediaFileSource(physical)); err != nil {
		return fmt.Errorf("register Demo Disc failed, %w", err)
	}
	return nil
}
