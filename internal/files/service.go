package files

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

type service struct {
	exe *executor.Executor
	// declaredLocations restricts a scoped service to the Locations it announced.
	declaredLocations map[int64]bool
	// permanent deletes entries inside the Library Trash for good; it applies to nothing else.
	permanent bool
	// mergeFiles merges a moved Library file into the File holding its name; Location files never merge.
	mergeFiles bool
}

// ErrMergeFilesLocation refuses merging files in a Location, where a file never replaces another.
var ErrMergeFilesLocation = errors.New("merging files applies only to Library entries")

// ErrCopyLocation refuses copying in a Location: a copy is a new Library File.
var ErrCopyLocation = errors.New("copying applies only to Library entries")

// ErrNoSavedVersion refuses copying a File that has nothing to restore.
var ErrNoSavedVersion = errors.New("a File without a saved version cannot be copied, since there is nothing to restore")

// ResultStream exposes request-bound results without coupling the shared engine to an RPC method.
type ResultStream interface {
	Context() context.Context
	Send(*entity.FileOperationResult) error
}

// Mkdir creates directories through the shared organization engine.
func Mkdir(exe *executor.Executor, req *entity.MkdirFilesRequest, stream ResultStream) error {
	return (&service{exe: exe}).execute(&entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR,
		Destination: req.GetDestination(), Name: req.GetName()}, req.GetDryrun(), stream)
}

// Move moves or renames selected entries through the shared organization engine. With merge_files,
// a moved Library file merges into the File holding its name when they do not both have an original.
func Move(exe *executor.Executor, req *entity.MoveFilesRequest, stream ResultStream) error {
	return (&service{exe: exe, mergeFiles: req.GetMergeFiles()}).execute(&entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
		Sources: req.GetSources(), Destination: req.GetDestination(), Name: req.GetName()}, req.GetDryrun(), stream)
}

// Copy makes new Library Files and directories from the selected entries.
func Copy(exe *executor.Executor, req *entity.CopyFilesRequest, stream ResultStream) error {
	return (&service{exe: exe}).execute(&entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_COPY,
		Sources: req.GetSources(), Destination: req.GetDestination(), Name: req.GetName()}, req.GetDryrun(), stream)
}

// Remove moves selected entries to their source's recycle bin, or deletes entries inside the
// Library Trash for good when the request says permanent.
func Remove(exe *executor.Executor, req *entity.RemoveFilesRequest, stream ResultStream) error {
	return (&service{exe: exe, permanent: req.GetPermanent()}).execute(&entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE,
		Sources: req.GetSources()}, req.GetDryrun(), stream)
}

func (s *service) execute(input *entity.FileOperationSpec, dryRun bool, stream ResultStream) (returnErr error) {
	// Both scopes share intent validation and request-bound results, not separate public workflows.
	spec, logical, err := validateSpec(input)
	if err != nil {
		return err
	}
	if !logical && s.permanent {
		return usertext.With(fmt.Errorf("the permanent option applies only to entries inside the Library Trash"), "You can delete permanently only items in the Library Trash. Delete again without the permanent option.")
	}
	if !logical && s.mergeFiles {
		return ErrMergeFilesLocation
	}
	if !logical && spec.Kind == entity.FileOperationKind_FILE_OPERATION_KIND_COPY {
		return ErrCopyLocation
	}
	if logical {
		if err := s.admitLibrary(stream.Context(), spec); err != nil {
			return err
		}
	}
	return s.executeTree(spec, logical, dryRun, stream)
}

func (s *service) executeTree(spec *entity.FileOperationSpec, logical, dryRun bool, stream ResultStream) (returnErr error) {
	// Only construction differs; both namespaces run the same planner and executor.
	ctx := stream.Context()
	var store treeops.Store
	var location *library.Location
	var err error
	options := treeops.Options{Purge: s.permanent, MergeFiles: s.mergeFiles}
	if logical {
		store = s.exe.Lib().FileTree()
	} else {
		location, err = s.validateLocation(ctx, spec)
	}
	if err != nil {
		return err
	}
	op, err := newOperation(ctx, s.exe)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, op.Close()) }()
	if !logical {
		store = &locationTree{op: op, location: location, operationID: uuid.New()}
	}
	engine, err := treeops.New(ctx, op.DB, store, options)
	if err != nil {
		return err
	}
	ref := func(value *entity.FileOperationRef) string {
		if logical {
			return strconv.FormatInt(value.GetFileId(), 10)
		}
		return "path:" + value.GetLocation().GetPath()
	}
	request := treeops.Request{Name: spec.Name}
	switch spec.Kind {
	case entity.FileOperationKind_FILE_OPERATION_KIND_MOVE:
		request.Kind = treeops.Move
	case entity.FileOperationKind_FILE_OPERATION_KIND_COPY:
		request.Kind = treeops.Copy
	case entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR:
		request.Kind = treeops.Mkdir
	case entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE:
		request.Kind = treeops.Delete
	}
	for _, source := range spec.Sources {
		request.Sources = append(request.Sources, ref(source))
	}
	if spec.Destination != nil {
		request.Destination = ref(spec.Destination)
	}
	// The confirmation of a permanent Remove needs only the selected roots and their subtrees' counts.
	counting := dryRun && s.permanent
	prepare := engine.Prepare
	if counting {
		prepare = engine.Select
	}
	if err := prepare(ctx, request); err != nil {
		return err
	}
	count, size, err := engine.Totals(ctx)
	if err != nil {
		return err
	}
	unsaved, existing, err := engine.Skipped(ctx)
	if err != nil {
		return err
	}
	summary := &entity.FileOperationSummary{TotalItemCount: count, UnprocessedCount: count, TotalBytes: size, Dryrun: dryRun,
		UnsavedCount: unsaved, ExistingCount: existing}
	if s.permanent {
		if err := s.countPermanent(ctx, engine, summary); err != nil {
			return err
		}
	}
	if err := stream.Send(&entity.FileOperationResult{Summary: summary}); err != nil {
		return err
	}

	// A dry run reports the resolved plan per planned entry and changes nothing.
	if dryRun {
		return reportPlan(ctx, engine, summary, stream)
	}

	// Every primitive exposes its actual paths, including untouched entries after a partial failure.
	if err := engine.Run(ctx, func(root treeops.Result) error {
		entry := &entity.FileOperationEntry{Id: root.ID, SourcePath: root.Source.Path, TargetPath: root.Target.Path,
			Directory: root.Source.Directory || root.Target.Directory, SizeBytes: root.Source.Size, Error: root.Error,
			Outcome: entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_SUCCEEDED}
		if root.FileID != 0 {
			entry.FileId = &root.FileID
		}
		switch root.Outcome {
		case treeops.PublicationPending:
			entry.Outcome = entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_PUBLICATION_PENDING
			summary.PublicationPendingCount++
		case treeops.Failed:
			entry.Outcome = entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_FAILED
			summary.FailedCount++
		case treeops.Succeeded:
			summary.SucceededCount++
		default:
			entry.Outcome = entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_UNPROCESSED
		}
		if entry.Outcome != entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_UNPROCESSED {
			summary.UnprocessedCount--
		}
		return stream.Send(&entity.FileOperationResult{Entry: entry, Summary: summary})
	}); err != nil {
		return err
	}
	// A permanent Remove counts its total before it walks; entries added to a selected subtree in
	// the meantime raise the total rather than leave a negative remainder.
	if summary.UnprocessedCount < 0 {
		summary.TotalItemCount -= summary.UnprocessedCount
		summary.UnprocessedCount = 0
	}
	summary.Completed = true
	return stream.Send(&entity.FileOperationResult{Summary: summary})
}

// countPermanent counts the Files and directories of the selected subtrees, each one entry of a
// permanent Remove, which plans none of them. Its dry run also states those counts and the saved
// versions of the Files.
func (s *service) countPermanent(ctx context.Context, engine *treeops.Engine, summary *entity.FileOperationSummary) error {
	roots, err := engine.Roots(ctx)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(roots))
	for _, root := range roots {
		if root.Error == "" {
			ids = append(ids, root.Source.FileID)
		}
	}
	files, directories, versions, err := s.exe.Lib().CountPermanentRemoval(ctx, ids)
	if err != nil {
		return err
	}
	summary.TotalItemCount += files + directories
	summary.UnprocessedCount = summary.TotalItemCount
	if summary.Dryrun {
		summary.FileCount, summary.DirectoryCount, summary.VersionCount = files, directories, versions
	}
	return nil
}

// reportPlan streams the planned roots as a report, never as completed work.
func reportPlan(ctx context.Context, engine *treeops.Engine, summary *entity.FileOperationSummary, stream ResultStream) error {
	roots, err := engine.Roots(ctx)
	if err != nil {
		return err
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := &entity.FileOperationEntry{Id: root.ID, SourcePath: root.Source.Path, TargetPath: root.Target.Path,
			Directory: root.Source.Directory || root.Target.Directory, SizeBytes: root.Source.Size, Error: root.Error,
			Outcome: entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_UNPROCESSED}
		if err := stream.Send(&entity.FileOperationResult{Entry: entry, Summary: summary}); err != nil {
			return err
		}
	}
	summary.Completed = true
	return stream.Send(&entity.FileOperationResult{Summary: summary})
}

func validateSpec(input *entity.FileOperationSpec) (*entity.FileOperationSpec, bool, error) {
	// Validate explicit intent before acquiring resources or performing filesystem mutations.
	if input == nil {
		return nil, false, fmt.Errorf("file operation specification is missing")
	}
	spec := proto.Clone(input).(*entity.FileOperationSpec)
	if len(spec.Sources) > 1000 {
		return nil, false, usertext.With(fmt.Errorf("select at most 1000 operation roots"), "You selected more than 1000 items. Select 1000 items or fewer.")
	}
	switch spec.Kind {
	case entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, entity.FileOperationKind_FILE_OPERATION_KIND_COPY:
		if len(spec.Sources) == 0 || spec.Destination == nil {
			return nil, false, fmt.Errorf("sources and destination are required")
		}
		if spec.Name != "" && len(spec.Sources) != 1 {
			return nil, false, fmt.Errorf("a replacement name requires one source")
		}
	case entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR:
		if len(spec.Sources) != 0 || spec.Name == "" || spec.Destination == nil {
			return nil, false, fmt.Errorf("mkdir requires a destination and name, without sources")
		}
	case entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE:
		if len(spec.Sources) == 0 || spec.Destination != nil || spec.Name != "" {
			return nil, false, fmt.Errorf("delete requires sources only")
		}
	default:
		return nil, false, fmt.Errorf("unsupported file operation")
	}

	// Validate every reference before dispatch; mixed selections must never mutate either store.
	refs := append([]*entity.FileOperationRef{}, spec.Sources...)
	if spec.Destination != nil {
		refs = append(refs, spec.Destination)
	}
	logical, err := libraryReference(refs[0])
	if err != nil {
		return nil, false, err
	}
	for _, ref := range refs {
		isLibrary, err := libraryReference(ref)
		if err != nil {
			return nil, false, err
		}
		if isLibrary != logical {
			return nil, false, fmt.Errorf("file operations cannot mix Library and Location references")
		}
	}
	return spec, logical, nil
}

func libraryReference(ref *entity.FileOperationRef) (bool, error) {
	// Missing oneof values are not Library root references.
	switch target := ref.GetTarget().(type) {
	case *entity.FileOperationRef_FileId:
		if target != nil {
			return true, nil
		}
	case *entity.FileOperationRef_Location:
		if target != nil && target.Location != nil {
			return false, nil
		}
	}
	return false, fmt.Errorf("file operation reference is missing")
}

func (s *service) validateLocation(ctx context.Context, request *entity.FileOperationSpec) (*library.Location, error) {
	// One confirmed Location owns all sources and the destination for this entire request.
	destination := request.Destination.GetLocation()
	ref := destination
	if ref == nil {
		ref = request.Sources[0].GetLocation()
	}
	if err := s.admitLocation(ref.GetLocationId()); err != nil {
		return nil, err
	}
	location, _, info, err := s.exe.ResolveLocationEntry(ctx, ref)
	if err != nil {
		return nil, err
	}
	if destination != nil {
		if err := admitLocationDestination(destination.Path, info); err != nil {
			return nil, err
		}
	}
	for _, ref := range request.Sources {
		source := ref.GetLocation()
		if source.GetLocationId() != location.ID {
			return nil, fmt.Errorf("operations must stay within one Location")
		}
		if source.Path == "" {
			return nil, usertext.With(fmt.Errorf("Location roots cannot be moved or removed"), "You cannot move or delete the root directory of a Location. Select items in it.")
		}
		_, _, sourceInfo, err := s.exe.ResolveLocationEntry(ctx, source)
		if err != nil {
			return nil, err
		}
		if err := admitLocationSource(request.Kind, source.Path, sourceInfo); err != nil {
			return nil, err
		}
		if library.IsLocationTrashPath(source.Path) {
			if err := validateTrash(location.RootPath); err != nil {
				return nil, err
			}
		}
	}
	return location, nil
}
