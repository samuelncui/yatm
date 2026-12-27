package apis

import (
	"context"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *filesService) Measure(req *entity.MeasureFilesRequest, stream entity.FilesService_MeasureServer) error {
	// Validate selection before opening the pure-read lifetime; no Job or admission is created.
	ctx := stream.Context()
	if req.GetDirectory().GetTarget() == nil {
		return status.Error(codes.InvalidArgument, "directory reference is required")
	}
	query := strings.TrimSpace(req.Query)
	compiled, err := s.api.lib.CompileFilesQuery(query)
	if err != nil {
		return status.Error(codes.InvalidArgument, usertext.Describe(err))
	}
	scope, err := s.api.lib.ResolveFileScope(ctx, req.Scope)
	if err != nil {
		return err
	}
	send := func(item *entity.FilesMeasurement) error {
		return stream.Send(&entity.MeasureFilesResponse{Result: &entity.MeasureFilesResponse_Item{Item: item}})
	}

	// Each provider walks once; selected ancestor contents are accumulated only once in the summary.
	var summary *entity.FilesMeasurement
	switch source := req.Directory.Target.(type) {
	case *entity.FileOperationRef_FileId:
		if err := s.api.lib.CheckFileDirectory(ctx, source.FileId); err != nil {
			return err
		}
		summary, err = s.measureLibraryDirectory(ctx, source.FileId, scope, compiled, req.Recursive, send)
	case *entity.FileOperationRef_Location:
		if source.Location == nil || req.Recursive {
			return status.Error(codes.InvalidArgument, "Location measurement requires a single directory scope")
		}
		measurement, prepareErr := s.api.exe.PrepareLocationMeasurement(ctx, source.Location)
		if prepareErr != nil {
			return prepareErr
		}
		summary, err = s.measureLocationDirectory(ctx, measurement, source.Location.Path, compiled, false, 0, send)
	default:
		return status.Error(codes.InvalidArgument, "unsupported Files source")
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return stream.Send(&entity.MeasureFilesResponse{Result: &entity.MeasureFilesResponse_Summary{Summary: summary}})
}

func mergeMeasurement(total, item *entity.FilesMeasurement) {
	total.KnownBytes += item.KnownBytes
	if !item.Complete {
		total.Complete = false
		if total.Error == "" {
			total.Error = item.Error
		}
	}
}

// measureLibraryDirectory sends the size of every entry that the query selects, a directory with all it holds, and
// returns the size of all of them together.
func (s *filesService) measureLibraryDirectory(ctx context.Context, parent int64, scope entity.FileScope, query *library.FilesQuery,
	recursive bool, send func(*entity.FilesMeasurement) error) (*entity.FilesMeasurement, error) {
	directories, err := s.api.lib.MeasureDirectories(ctx, parent)
	if err != nil {
		return nil, err
	}
	if scope, err = s.api.lib.ResolveFileScope(ctx, scope); err != nil {
		return nil, err
	}

	// Measure each selected entry, and keep what the selected Files of one directory add up to.
	selected := make(map[int64]bool)
	files := make(map[int64]*library.DirectoryContent)
	// Below a directory, a recursive listing would find everything under it again for every page.
	parents := []int64{parent}
	if recursive && parent != 0 {
		parents, recursive = slices.Sorted(maps.Keys(directories)), false
	}
	cursor := ""
	for len(parents) > 0 {
		page, err := s.api.lib.ListFileQueryRows(ctx, parents[0], scope, recursive, query, cursor, 256)
		if err != nil {
			return nil, err
		}
		entries, _, facts, err := s.libraryEntries(ctx, page.Files, filesProjection{entity.FilesInclude_FILES_INCLUDE_ATTRIBUTES: true}, false)
		if err != nil {
			return nil, err
		}
		for index, file := range page.Files {
			content := directories[file.ID]
			switch {
			case file.Kind != entity.FileKind_FILE_KIND_DIRECTORY:
				content = &library.DirectoryContent{Unknown: 1}
				if known := facts[file.ID]; known != nil && known.Size != nil {
					content = &library.DirectoryContent{Bytes: *known.Size}
				}
				if files[file.ParentID] == nil {
					files[file.ParentID] = new(library.DirectoryContent)
				}
				files[file.ParentID].Bytes += content.Bytes
				files[file.ParentID].Unknown += content.Unknown
			case content == nil:
				// The directory was created after the measurement.
				content = new(library.DirectoryContent)
			default:
				selected[file.ID] = true
			}
			if err := send(contentMeasurement(entries[index].Reference, content)); err != nil {
				return nil, err
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			parents = parents[1:]
		}
	}

	// What lies below a selected directory counts with that directory alone.
	covered := func(id int64) bool {
		for ; id != parent && directories[id] != nil; id = directories[id].ParentID {
			if selected[id] {
				return true
			}
		}
		return false
	}
	total := new(library.DirectoryContent)
	for id := range selected {
		if !covered(directories[id].ParentID) {
			total.Bytes += directories[id].Bytes
			total.Unknown += directories[id].Unknown
		}
	}
	for id, content := range files {
		if !covered(id) {
			total.Bytes += content.Bytes
			total.Unknown += content.Unknown
		}
	}
	return contentMeasurement(nil, total), nil
}

func contentMeasurement(reference *entity.FileOperationRef, content *library.DirectoryContent) *entity.FilesMeasurement {
	measurement := &entity.FilesMeasurement{Reference: reference, KnownBytes: content.Bytes, Complete: content.Unknown == 0}
	if !measurement.Complete {
		measurement.Error = "size is unknown"
	}
	return measurement
}

func (s *filesService) measureLocationDirectory(ctx context.Context, measurement *executor.LocationMeasurement, relative string, query *library.FilesQuery,
	included bool, depth int, send func(*entity.FilesMeasurement) error) (*entity.FilesMeasurement, error) {
	// Preserve mount and registration ownership without following symbolic links.
	total := &entity.FilesMeasurement{Complete: true}
	if depth > 512 {
		total.Complete, total.Error = false, "directory depth exceeds measurement limit"
		return total, nil
	}
	location := measurement.Location
	var sendErr error
	err := measurement.ReadDirectory(ctx, relative, func(rows []*entity.LocationEntry, infos map[string]os.FileInfo) error {
		// Only selection roots use the query; every accessible descendant contributes to selected folders.
		matches := make(map[int]bool, len(rows))
		if !included {
			projection := filesProjection{entity.FilesInclude_FILES_INCLUDE_ATTRIBUTES: true, entity.FilesInclude_FILES_INCLUDE_OPERATIONS: query.Catalog, entity.FilesInclude_FILES_INCLUDE_STATUS: query.Content}
			entries, facts, observations, err := s.locationEntriesObserved(ctx, rows, projection, location, infos)
			if err != nil {
				return err
			}
			indexes, err := s.matchLocationRows(ctx, query, rows, entries, facts, observations)
			if err != nil {
				return err
			}
			for _, index := range indexes {
				matches[index] = true
			}
		}
		for index, row := range rows {
			if !included && !matches[index] {
				continue
			}
			entry := basicLocationEntry(row, filesProjection{entity.FilesInclude_FILES_INCLUDE_ATTRIBUTES: true})
			item := &entity.FilesMeasurement{Reference: entry.Reference, Complete: true}
			if row.Directory {
				nested, err := s.measureLocationDirectory(ctx, measurement, row.Path, query, true, depth+1, send)
				if err != nil {
					return err
				}
				mergeMeasurement(item, nested)
			} else if entry.SizeBytes != nil {
				item.KnownBytes = *entry.SizeBytes
			}
			mergeMeasurement(total, item)
			if !included {
				if err := send(item); err != nil {
					sendErr = err
					return err
				}
			}
		}
		return nil
	})
	if sendErr != nil {
		return nil, sendErr
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		total.Complete, total.Error = false, err.Error()
	}
	return total, nil
}
