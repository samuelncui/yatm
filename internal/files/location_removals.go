package files

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"

	"github.com/google/uuid"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/samuelncui/yatm/internal/usertext"
)

// LocationRemovals scopes one request to the Locations it declared up front. It removes regular
// files with Remove's physical guards; each batch moves to one new Trash container and publishes its
// removals in one Library transaction.
type LocationRemovals struct {
	service *service
	op      *operation
	// entries numbers the reported outcomes across the request's batches.
	entries int64
}

// WithLocationRemovals applies the declared Location scope to every bounded removal batch.
// The callback must not retain the session after returning.
func WithLocationRemovals(exe *executor.Executor, locationIDs []int64, run func(*LocationRemovals) error) error {
	declared := make(map[int64]bool, len(locationIDs))
	for _, id := range locationIDs {
		if id <= 0 {
			return fmt.Errorf("Location ID must be positive")
		}
		declared[id] = true
	}

	// A scoped service cannot silently admit additional sources during mutation.
	return run(&LocationRemovals{service: &service{exe: exe, declaredLocations: declared}, op: &operation{exe: exe}})
}

// RemoveFiles moves at most 1000 regular files of one declared Location into one new Trash
// container, numbering equal names inside it, and publishes their removals together. Every file
// and its ancestors pass Remove's guards first; a guard failure moves nothing and is returned before
// any outcome. emit then receives each file's outcome by its index in refs. A shutdown stops before
// the next file: the moved files are published and reported, and the shutdown error is returned.
func (r *LocationRemovals) RemoveFiles(ctx context.Context, refs []*entity.LocationEntryRef, emit func(int, *entity.FileOperationEntry) error) error {
	// Remove's preparation guards the Location, each source and every source's ancestors.
	sources := make([]*entity.FileOperationRef, 0, len(refs))
	for _, ref := range refs {
		sources = append(sources, &entity.FileOperationRef{Target: &entity.FileOperationRef_Location{Location: ref}})
	}
	spec, _, err := validateSpec(&entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: sources})
	if err != nil {
		return err
	}
	location, err := r.service.validateLocation(ctx, spec)
	if err != nil {
		return err
	}
	tree := &locationTree{op: r.op, location: location}
	nodes := make([]treeops.Node, 0, len(refs))
	for _, ref := range refs {
		node, err := tree.Stat(ctx, "path:"+ref.Path)
		if err != nil {
			return err
		}
		if !node.Exists || node.Parent == "" || node.Protected {
			return fmt.Errorf("source is missing or is a protected root")
		}
		if node.Directory {
			return fmt.Errorf("source %q is no longer a file", node.Path)
		}
		for parent := node.Parent; parent != ""; {
			ancestor, err := tree.Stat(ctx, parent)
			if err != nil {
				return err
			}
			parent = ancestor.Parent
		}
		nodes = append(nodes, node)
	}

	// An admitted file completes its move; a shutdown stops only before the next one.
	container, containerErr := tree.trashContainer(ctx, uuid.New())
	entries := make([]*entity.FileOperationEntry, 0, len(nodes))
	names := make(map[string]bool, len(nodes))
	var moved []string
	var stopped error
	for _, node := range nodes {
		if stopped = ctx.Err(); stopped != nil {
			break
		}
		r.entries++
		entry := &entity.FileOperationEntry{Id: r.entries, SourcePath: node.Path, SizeBytes: node.Size,
			Outcome: entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_SUCCEEDED}
		entries = append(entries, entry)
		if containerErr != nil {
			entry.Outcome, entry.Error = entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_FAILED, removalError(node.Path, containerErr)
			continue
		}
		// The filesystem decides which names are equal, as on a case-insensitive one: a name it
		// already holds is taken, and the next numbered name is tried.
		var err error
		for attempt := 0; ; attempt++ {
			name, _ := entity.ResolveName(path.Base(node.Path), func(candidate string) (bool, error) { return names[candidate], nil })
			names[name] = true
			item := &Item{SourcePath: node.Path, TargetPath: path.Join(container, name)}
			entry.TargetPath = item.TargetPath
			err = r.op.mutate(context.WithoutCancel(ctx), location, entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, item)
			if err == nil || !errors.Is(err, fs.ErrExist) || attempt >= len(nodes) {
				break
			}
		}
		if err != nil {
			entry.Outcome, entry.Error = entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_FAILED, removalError(node.Path, err)
			continue
		}
		moved = append(moved, node.Path)
	}

	// One Library transaction publishes the moved files; its failure leaves all of them pending.
	if len(moved) != 0 {
		if err := r.service.exe.Lib().PublishRemovals(context.WithoutCancel(ctx), location.ID, moved); err != nil {
			for _, entry := range entries {
				if entry.Outcome == entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_SUCCEEDED {
					entry.Outcome = entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_PUBLICATION_PENDING
					entry.Error = removalError(entry.SourcePath, usertext.With(fmt.Errorf("physical change completed; Library publication failed: %w", err), "YATM changed the files on the disk, but it could not update the Library. Do not do this operation again."))
				}
			}
		}
	}
	for index, entry := range entries {
		if err := emit(index, entry); err != nil {
			return err
		}
	}
	return stopped
}

// removalError reports a failed removal as Remove's executor does.
func removalError(source string, err error) string {
	return usertext.Describe(fmt.Errorf("%s %q failed: %w", treeops.Delete, source, err))
}

// admitLocation keeps one physical operation inside the Locations its caller declared.
func (s *service) admitLocation(id int64) error {
	if s.declaredLocations == nil {
		return nil
	}
	if !s.declaredLocations[id] {
		return fmt.Errorf("Location was not admitted for this operation")
	}
	return nil
}
