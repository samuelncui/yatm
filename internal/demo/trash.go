package demo

import (
	"context"
	"fmt"
	"path"
	"strconv"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/treeops"
)

// retiredDirectory is the Library directory the Demo moves to Trash, so a reviewer can open Trash and
// try a permanent Delete right after setup.
const retiredDirectory = "campaign-2024"

// seedTrash archives a small retired directory on the Hard disk Volume, with one File that has two
// saved versions, and removes it from the Library through the Files service's Remove operation.
func seedTrash(ctx context.Context, lib *library.Library, volume *seededVolume, work string) error {
	// Each File gets an ordinary Library record before its content is published with its Volume copy.
	parentPath := path.Join("Unforged", volume.media.Name, retiredDirectory)
	ids := make(map[string]int64)
	create := func(name string) (int64, error) {
		parent, err := lib.MkdirAll(ctx, library.Root.ID, path.Join(parentPath, path.Dir(name)), defaultPerm)
		if err != nil {
			return 0, fmt.Errorf("create Demo retired parent failed, path=%q, %w", name, err)
		}
		file := &library.File{ParentID: parent.ID, Name: path.Base(name), Kind: entity.FileKind_FILE_KIND_REGULAR}
		if err := lib.SaveFile(ctx, file); err != nil {
			return 0, fmt.Errorf("create Demo retired File failed, path=%q, %w", name, err)
		}
		return file.ID, nil
	}
	publish := func(name, diskPath, content string) error {
		id := ids[name]
		if id == 0 {
			var err error
			if id, err = create(name); err != nil {
				return err
			}
			ids[name] = id
		}
		copies, err := writeFixtureFiles(volume.root, []fixtureFile{{path: path.Join(retiredDirectory, diskPath), content: []byte(content)}})
		if err != nil {
			return err
		}
		copy := copies[0]
		signature, err := entity.NewFileSignature(copy.Hash, copy.Size)
		if err != nil {
			return err
		}
		mtimeNS, err := entity.Nanoseconds(copy.ModTime)
		if err != nil {
			return fmt.Errorf("convert Demo retired mtime failed, %w", err)
		}
		copy.Expected = &entity.ExpectedFile{FileId: id, Signature: signature,
			SizeBytes: copy.Size, Mode: uint32(copy.Mode), MtimeNs: mtimeNS}
		if _, err := lib.CommitMedia(ctx, volume.media, mediaFileSource(copies)); err != nil {
			return fmt.Errorf("publish Demo retired File failed, path=%q, %w", diskPath, err)
		}
		return nil
	}

	// brief.txt takes a second saved version from a later copy under another path, as the saved
	// image history does.
	for _, item := range []struct{ name, diskPath, content string }{
		{"assets/banner.txt", "assets/banner.txt", "Banner copy for the 2024 campaign\n"},
		{"brief.txt", "brief.txt", "2024 campaign brief, first draft\n"},
		{"notes.txt", "notes.txt", "Retired campaign notes\n"},
		{"brief.txt", "brief-revised.txt", "2024 campaign brief, final revision\n"},
	} {
		if err := publish(item.name, item.diskPath, item.content); err != nil {
			return err
		}
	}

	// Remove the directory exactly as the Files service does, so it lands in the Library Trash.
	directory, err := lib.GetByPath(ctx, library.Root.ID, parentPath)
	if err != nil {
		return fmt.Errorf("read Demo retired directory failed, %w", err)
	}
	if directory == nil {
		return fmt.Errorf("Demo retired directory is missing, path=%q", parentPath)
	}
	return trashFile(ctx, lib, work, directory.ID)
}

// trashFile runs the shared logical Remove operation the Files service uses.
func trashFile(ctx context.Context, lib *library.Library, work string, id int64) (returnErr error) {
	temporary, err := resource.OpenTemporaryDB(work, "yatm-demo-remove-")
	if err != nil {
		return fmt.Errorf("open Demo Remove state failed, %w", err)
	}
	defer func() {
		if err := temporary.Close(); err != nil {
			returnErr = fmt.Errorf("close Demo Remove state failed, %w", err)
		}
	}()
	engine, err := treeops.New(ctx, temporary.DB, lib.FileTree(), treeops.Options{}, lib.FileTreeTransaction)
	if err != nil {
		return fmt.Errorf("create Demo Remove failed, %w", err)
	}
	if err := engine.Prepare(ctx, treeops.Request{Kind: treeops.Delete, Sources: []string{strconv.FormatInt(id, 10)}}); err != nil {
		return fmt.Errorf("prepare Demo Remove failed, id=%d, %w", id, err)
	}
	return engine.Run(ctx, func(result treeops.Result) error {
		if result.Outcome != treeops.Succeeded {
			return fmt.Errorf("Demo Remove failed, id=%d, outcome=%v, %s", id, result.Outcome, result.Error)
		}
		return nil
	})
}
