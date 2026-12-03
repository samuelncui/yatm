package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// ltfsReadFacts are the facts of a mounted LTFS that read ordering depends on.
type ltfsReadFacts struct {
	blockBytes      uint32
	partitions      map[string]uint32
	partitionSource string
	indexSymbol     string
	dataSymbol      string
}

// readLTFSReadFacts reads the mounted LTFS facts through read and applies the LTFS partition
// convention. It never opens the raw device while LTFS owns it.
func readLTFSReadFacts(ctx context.Context, read func(string, int) ([]byte, error)) (*ltfsReadFacts, error) {
	// These values come from the volume label/index; the current drive DCE does not establish history.
	values := make(map[string]string, 3)
	for _, name := range []string{"volumeBlocksize", "volumeCompression", "partitionMap"} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := read("ltfs."+name, 1024)
		if err != nil {
			return nil, err
		}
		values[name] = string(value)
	}
	blockBytes, err := strconv.ParseUint(values["volumeBlocksize"], 10, 32)
	if err != nil || blockBytes == 0 {
		return nil, fmt.Errorf("LTFS volume block size is unavailable")
	}
	if values["volumeCompression"] != "false" {
		return nil, fmt.Errorf("LTFS volume-label compression is enabled or unknown")
	}

	// Every known formatter makes index partition a physical 0 and data partition b physical 1.
	// A different map keeps the read LOGICAL; a wrong convention can only make extents unknown.
	if values["partitionMap"] != "I:a,D:b" {
		return nil, fmt.Errorf("LTFS partition map %q does not follow the a=0, b=1 convention", values["partitionMap"])
	}
	return &ltfsReadFacts{blockBytes: uint32(blockBytes),
		partitions: map[string]uint32{"a": 0, "b": 1}, partitionSource: "LTFS convention a=0, b=1",
		indexSymbol: "a", dataSymbol: "b"}, nil
}

// mountedLTFSAttribute reads one virtual attribute LTFS reports for a mounted path.
func mountedLTFSAttribute(root, name string, limit int) ([]byte, error) {
	// Linux namespaces its virtual attributes; Darwin exposes their unprefixed LTFS names.
	if runtime.GOOS != "darwin" {
		name = "user." + name
	}
	value := make([]byte, limit)
	n, err := unix.Getxattr(root, name, value)
	if err != nil {
		return nil, fmt.Errorf("read LTFS attribute failed, path=%q, name=%q, %w", root, name, err)
	}
	if n <= 0 || n > len(value) {
		return nil, fmt.Errorf("LTFS attribute exceeds its observation bound, path=%q, name=%q", root, name)
	}
	return value[:n], nil
}

// ltfsStartOrder returns the order key of a mounted LTFS file's first block, in the form
// entity.StorageOrder gives a recorded copy, from the partition and start block LTFS reports for it
// through its ltfs.partition and ltfs.startblock attributes; ltfs_ordered_copy orders its reads by
// the same pair. LTFS reports neither for an empty file, which occupies no block, so its key is
// empty and it reads first. A missing or inaccessible path, an I/O error and a path that is no longer
// a regular file keep their own error, which belongs to that copy alone. Any other failure, such as a
// nonempty file without the attributes on a mount that is not LTFS, makes the read unavailable.
func ltfsStartOrder(filename string) ([]byte, error) {
	partition, err := mountedLTFSAttribute(filename, "ltfs.partition", 8)
	var block []byte
	if err == nil {
		block, err = mountedLTFSAttribute(filename, "ltfs.startblock", 32)
	}
	if err != nil {
		return ltfsStartUnread(filename, err)
	}
	start, err := strconv.ParseUint(string(block), 10, 64)
	if err != nil || len(partition) != 1 {
		return nil, fmt.Errorf("%w: the mounted Tape reports an invalid LTFS start, path=%q partition=%q startblock=%q",
			ErrReadUnavailable, filename, partition, block)
	}
	return entity.StorageOrder((&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{
		{Partition: string(partition), StartBlock: start},
	}}).Pack()), nil
}

// ltfsStartUnread decides what a failed read of a file's start attributes means: the empty key of an
// empty file, an error of that file alone, or an unavailable read.
func ltfsStartUnread(filename string, err error) ([]byte, error) {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || IsReadIOError(err) {
		return nil, err
	}
	info, statErr := os.Lstat(filename)
	switch {
	case errors.Is(statErr, fs.ErrNotExist) || errors.Is(statErr, fs.ErrPermission) || IsReadIOError(statErr):
		return nil, statErr
	case statErr == nil && !info.Mode().IsRegular():
		return nil, fmt.Errorf("the mounted path is not a regular file, path=%q, mode=%s", filename, info.Mode().Type())
	case statErr == nil && info.Size() == 0:
		return []byte{}, nil
	}

	// The attribute failure names the path, so only the cause of a stat failure follows it.
	var pathErr *fs.PathError
	if errors.As(statErr, &pathErr) {
		statErr = pathErr.Err
	}
	return nil, fmt.Errorf("%w: the mounted Tape reports no LTFS start, %w", ErrReadUnavailable,
		errors.Join(err, statErr))
}

// ltfsWrapDeviation bounds how far a full wrap's object count may differ from the partition's median,
// as a fraction 1/ltfsWrapDeviation of that median. Interpolation places objects by count, and LTFS
// ends every file with a short block, so a wrap of many small files holds more objects and misplaces
// them. A deviation f misplaces an interior object by at most f of a span: 0.5% is 0.48 seconds at the
// built-in 96-second full-span seek, the held-out LTFS positioning error. Recorded HP LTO-5 maps
// deviate by at most 0.06%.
const ltfsWrapDeviation = 200

// ltfsUniformWraps reports whether every full-wrap object count lies within the deviation bound of
// their median; it sorts lengths.
func ltfsUniformWraps(lengths []uint64) bool {
	sort.Slice(lengths, func(i, j int) bool { return lengths[i] < lengths[j] })
	median := wrapMedian(lengths)
	for _, length := range lengths {
		if max(length, median)-min(length, median) > median/ltfsWrapDeviation {
			return false
		}
	}
	return true
}

// ltfsReadPositionMap derives a Session's map from the current reported wraps only; source names the
// observation that reported them.
func ltfsReadPositionMap(
	parameters *entity.TapeReadParameters, facts *ltfsReadFacts, endpoints []tape.WrapEndpoint, source string,
) (*tapePositionMap, string) {
	if len(endpoints) == 0 {
		return nil, "No current LTFS position map is available"
	}

	// The reported physical wrap numbers supply each partition's traversal under the same four-band model.
	layout := parameters.GetGeometry()
	if layout.GetNominalWraps() < 4 || layout.GetNominalWraps()%4 != 0 {
		return nil, "LTFS linear interpolation requires an explicit four-band nominal wrap count"
	}
	groups := make(map[uint32][]tape.WrapEndpoint, 2)
	for _, endpoint := range endpoints {
		if endpoint.Partition > 1 || endpoint.Wrap >= layout.GetNominalWraps() {
			return nil, "LTFS reported wraps fall outside the observed two-partition layout"
		}
		groups[endpoint.Partition] = append(groups[endpoint.Partition], endpoint)
	}
	value := &tapePositionMap{Source: source + "; " + facts.partitionSource, EOD: make(map[uint32]uint64, 2)}
	for _, partition := range []uint32{0, 1} {
		endpoints := groups[partition]
		if len(endpoints) == 0 {
			continue
		}
		if endpoints[0].Wrap%2 != 0 {
			return nil, "LTFS partition traversal does not begin on a forward wrap"
		}
		low := uint64(0)
		for index, endpoint := range endpoints {
			if index != 0 && endpoint.Wrap != endpoints[index-1].Wrap+1 {
				return nil, "LTFS reported partition traversal has missing or unordered wraps"
			}
			if endpoint.Object <= low {
				return nil, "LTFS reported boundaries are empty or reversed"
			}
			low = endpoint.Object
		}

		// A partition with no full reported wrap has no interpolation scale; retain that explicit gap.
		wraps, lengths := tapePartitionWraps(layout.GetNominalWraps(), endpoints)
		if len(lengths) != 0 && !ltfsUniformWraps(lengths) {
			return nil, "LTFS full wraps hold too unequal object counts for interpolation"
		}
		value.Wraps = append(value.Wraps, wraps...)
		value.EOD[partition] = low
	}
	return value, ""
}

// ltfsReadDataEnd returns the data partition's end of data bound to the mounted Index.
func ltfsReadDataEnd(facts *ltfsReadFacts, value *tapePositionMap,
	read func(string, int) ([]byte, error),
) (*entity.TapeBytePosition, string) {
	// Normal closed LTFS starts from its Index-partition Index; dirty completion appends at DP EOD.
	// indexLocation is a stored Index pointer, never the mounted head or a dirty-state probe.
	location, err := read("ltfs.indexLocation", 128)
	if err != nil {
		return nil, "LTFS current Index location is unavailable"
	}
	parts := strings.Split(string(location), ":")
	if len(parts) != 2 || len(facts.indexSymbol) != 1 || parts[0] != facts.indexSymbol {
		return nil, "LTFS current Index is not on the Index partition"
	}
	if block, err := strconv.ParseUint(parts[1], 10, 64); err != nil || block == 0 {
		return nil, "LTFS current Index location is invalid"
	}
	partition, known := facts.partitions[facts.dataSymbol]
	if !known {
		return nil, "LTFS data partition end is not bound to the mounted Index"
	}
	if eod := value.EOD[partition]; eod != 0 {
		return &entity.TapeBytePosition{Partition: partition, LogicalObject: eod}, ""
	}
	return nil, "LTFS data partition EOD is unavailable"
}

// ltfsReadOrderInput is what a mounted LTFS Session supplies to plan its read order: values only, so
// the Device settings and the raw Tape observation stay with their owners.
type ltfsReadOrderInput struct {
	Facts      *ltfsReadFacts
	Parameters *entity.TapeReadParameters
	// Endpoints and Source are the wraps the pre-mount observation reported and its provenance.
	Endpoints []tape.WrapEndpoint
	Source    string
	// Read reads one virtual attribute of the mounted root.
	Read func(string, int) ([]byte, error)
	// Valid reports whether the Session still owns its map.
	Valid func() bool
	// Floor is the minimum gain a reorder must reach; PlanningBudget bounds one planning pass.
	Floor          float64
	PlanningBudget time.Duration
}

// ltfsReadOrder is the outcome of planning a mounted LTFS's read order.
type ltfsReadOrder struct {
	// Provider is nil when the Session keeps the logical order, and Reason then says why.
	Provider ReadOrderProvider
	Reason   string
	// PositionSource names the map the Session derived, even when a later step refused it.
	PositionSource string
	// Coverage describes the route comparison the Provider supports.
	Coverage string
}

// planLTFSReadOrder derives the position map and cost model of a mounted LTFS and builds its read
// order provider. A failed optional step leaves the provider nil with its reason; only cancellation
// is an error.
func planLTFSReadOrder(ctx context.Context, in ltfsReadOrderInput) (ltfsReadOrder, error) {
	var plan ltfsReadOrder
	value, reason := ltfsReadPositionMap(in.Parameters, in.Facts, in.Endpoints, in.Source)
	if value == nil {
		plan.Reason = reason
		return plan, nil
	}
	plan.PositionSource = value.Source
	model, reason := tapeReadCostModel(in.Parameters, in.Facts.blockBytes, value, in.Valid, in.Floor)
	if model == nil {
		plan.Reason = reason
		return plan, nil
	}
	dataEnd, reason := ltfsReadDataEnd(in.Facts, value, in.Read)
	if dataEnd == nil {
		plan.Reason = reason
		return plan, ctx.Err()
	}
	plan.Provider, plan.Reason = NewLTFSReadOrderProvider(LTFSReadOptions{
		BlockBytes: in.Facts.blockBytes, Compression: proto.Bool(false), Partitions: in.Facts.partitions,
		Model: model, PlanningBudget: in.PlanningBudget,
		Completion: tapeReadCompletion(in.Parameters), DataEnd: dataEnd,
	})
	if plan.Provider == nil {
		return plan, nil
	}
	initial := "common initial access is unquoted"
	if _, assumed, _ := plan.Provider.Current(ctx); assumed {
		initial = "initial access is priced from the assumed post-mount Data partition start"
	}
	plan.Coverage = fmt.Sprintf("%d partition maps, %d reported wraps; route comparison assumes no Index rewrite and includes rewind/unload; mounted read-only and clean state are not observed; %s; cross-partition routes retain LOGICAL order; native Tape timing estimates do not validate LTFS whole-file latency",
		len(value.EOD), len(value.Wraps), initial)
	return plan, ctx.Err()
}
