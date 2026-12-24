package executor

import (
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestBuffersDivideTheBufferMemory(t *testing.T) {
	for _, settings := range []*entity.JobExecutionSettings{
		settingspkg.DefaultJobExecution(),
		{DiskTurnMib: 8, BufferMemoryMib: 32},
		{DiskTurnMib: 1024, BufferMemoryMib: 4096},
		{DiskTurnMib: 1, BufferMemoryMib: 65536},
	} {
		// However it is divided, the memory is the setting's, and the run keeps the two turns it needs.
		whole := NewBuffers(settings)
		memory := int64(settings.BufferMemoryMib) << 20
		for _, b := range []Buffers{whole, whole.Packed()} {
			require.Equal(t, memory, b.Transfer+b.Media)
			require.GreaterOrEqual(t, b.Transfer, 2*b.Turn)
			engine, err := transfer.NewStream(t.Context(), func([]transfer.Result) error { return nil }, transfer.WithBufferMemory(b.Transfer),
				transfer.WithDiskSchedule(transfer.DiskSchedule{Scheduler: transfer.NewScheduler(transfer.NewGrouper()), TurnBytes: b.Turn}))
			require.NoError(t, err)
			require.NoError(t, engine.Close())
		}
		require.GreaterOrEqual(t, whole.Packed().Media, 2*whole.Turn)
		for m := 1; m < 256; m++ {
			require.LessOrEqual(t, whole.Window(m)*int64(2*m+1), memory)
			require.LessOrEqual(t, whole.Window(m), whole.Turn)
			require.Positive(t, whole.Window(m))
		}
		require.Equal(t, whole.Packed(), SessionBuffers(settings, mediapkg.Capabilities{Buffered: true}))
		require.Equal(t, whole, SessionBuffers(settings, mediapkg.Capabilities{}))
	}
}

// TestBuffersAreSizedInOnePlace finds every size of 2 MiB to 1 GiB, in whole MiB, that the code between
// originals and Media writes down. A new one either belongs to Buffers or is no buffer against a disk or a
// Tape that falters, and then says here what it is.
func TestBuffersAreSizedInOnePlace(t *testing.T) {
	known := map[string]string{
		"compression.ChunkBytes":       "the frame size of a write that names none",
		"compression.MaxFrameBytes":    "the largest frame that is written or read",
		"compression.lz4BlockBytes":    "a block size of the LZ4 format",
		"fileio.MaxMetadataBytes":      "the most attributes one file may have",
		"fileio.prefetchMaxSize":       "the largest mapped original the kernel is told to fetch whole",
		"media.discFixedOverhead":      "the space a Disc's filesystem takes",
		"media.maxSeriesHeaderBytes":   "the longest header that is read",
		"media.minimumReserve":         "the space a write leaves on a filesystem",
		"media.parityFrameBytes":       "the frame size of a parity shard's payload",
		"restore.rebuildWindow":        "how much of a copy a rebuild computes at once",
		"restore.resultOverlap":        "the disk space of results that wait to be deleted",
		"transfer.MinBufferMemory":     "the least memory a run accepts from Buffers",
		"transfer.decodedReadBytes":    "how much one read of an encoded original asks for, within its turn",
		"transfer.defaultBufferMemory": "the memory of a run outside a Job, which has no settings",
	}
	found := make(map[string]bool)
	// Each system has files of its own, and Linux is the one that serves Tapes.
	for _, system := range []string{"linux", "darwin"} {
		for _, directory := range []string{".", "archive", "restore", "scan", "../transfer", "../transfer/framedtar", "../media", "../parity", "../compression", "../fileio"} {
			findSizes(t, system, directory, found)
		}
	}
	for size := range found {
		require.Contains(t, known, size, "a size outside Buffers")
	}
	for size := range known {
		require.Contains(t, found, size, "a size that is gone")
	}
}

// findSizes adds the sizes a package writes down: a named constant, or a number inside the code by its place.
func findSizes(t *testing.T, system, directory string, found map[string]bool) {
	t.Helper()
	context := build.Default
	context.GOOS = system
	source, err := context.ImportDir(directory, 0)
	require.NoError(t, err)
	files, fset := make([]*ast.File, 0, len(source.GoFiles)), token.NewFileSet()
	for _, name := range source.GoFiles {
		file, err := parser.ParseFile(fset, filepath.Join(directory, name), nil, 0)
		require.NoError(t, err)
		files = append(files, file)
	}

	// Imports are not resolved: a size is written down in its own package, so the errors do not matter.
	info := &types.Info{Types: make(map[ast.Expr]types.TypeAndValue), Defs: make(map[*ast.Ident]types.Object)}
	config := types.Config{Error: func(error) {}}
	_, _ = config.Check(source.Name, fset, files, info)
	isSize := func(value constant.Value) bool {
		if value == nil || value.Kind() != constant.Int {
			return false
		}
		bytes, exact := constant.Int64Val(value)
		return exact && bytes >= 2<<20 && bytes <= 1<<30 && bytes%(1<<20) == 0
	}

	for name, object := range info.Defs {
		if value, ok := object.(*types.Const); ok && isSize(value.Val()) {
			found[source.Name+"."+name.Name] = true
		}
	}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			if declaration, ok := node.(*ast.GenDecl); ok && declaration.Tok == token.CONST {
				return false
			}
			switch node.(type) {
			case *ast.BasicLit, *ast.BinaryExpr:
				if isSize(info.Types[node.(ast.Expr)].Value) {
					found[fset.Position(node.Pos()).String()] = true
					return false
				}
			}
			return true
		})
	}
}
