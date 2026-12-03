package media

import (
	"math"
	"sort"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"google.golang.org/protobuf/proto"
)

// tapePositionMap is the derived geometry of the cartridge loaded for one read Session; it is never stored.
type tapePositionMap struct {
	Source string
	Wraps  []ReadModelWrap
	// EOD is each mapped partition's actual end of data.
	EOD map[uint32]uint64
}

// tapeReadCompletion is the Device parameters' completion terms, or nil when they are incomplete.
func tapeReadCompletion(parameters *entity.TapeReadParameters) *ReadCompletion {
	value := parameters.GetCompletion()
	if value == nil || value.FullSpanSeconds == nil || value.FixedSeconds == nil {
		return nil
	}
	return &ReadCompletion{FullSpanSeconds: value.GetFullSpanSeconds(), FixedSeconds: value.GetFixedSeconds(),
		LTFSUnmountSeconds: value.GetLtfsUnmountSeconds()}
}

// tapeReadCostModel prices the Session's map with the parameter terms; recordBytes is the Session's
// actual record or block size. floor is the minimum gain a reorder must reach: a configured base
// time of zero keeps it. The returned reason explains a nil model, or names the model it built.
func tapeReadCostModel(parameters *entity.TapeReadParameters, recordBytes uint32, value *tapePositionMap,
	valid func() bool, floor float64,
) (*ReadCostModel, string) {
	positioning := parameters.GetPositioning()
	if positioning == nil || positioning.BaseSeconds == nil || positioning.ApproachReversalSeconds == nil ||
		positioning.SeekSecondsPerWrap == nil {
		return nil, "Positioning parameters are incomplete"
	}
	// Reading-speed moves are priced from the record size and read rate, not a positioning term.
	readObjectSeconds, known := tapeReadObjectSeconds(parameters, recordBytes)
	if !known {
		return nil, "Reading speed requires record bytes and a read rate"
	}
	if value == nil || valid == nil || !valid() {
		return nil, "A current owned Tape position map is unavailable"
	}

	// The Session's traversal supplies spatial facts only; current Device parameters supply every elapsed-time term.
	bot := make(map[uint32]uint64, len(value.EOD))
	for partition := range value.EOD {
		bot[partition] = 0
	}
	model, err := NewReadCostModel(ReadModelProfile{
		ID: "tape:" + value.Source, SnapshotValid: valid,
		BOT: bot, Wraps: value.Wraps, ReadObjectSeconds: readObjectSeconds,
		StreamingObjects:   tapeStreamingObjects(parameters, recordBytes),
		MinimumGainSeconds: floor,
		Coefficients: ReadModelCoefficients{Base: positioning.GetBaseSeconds(),
			ApproachReversal: positioning.GetApproachReversalSeconds(), Seek: positioning.GetSeekSecondsPerWrap()},
	})
	if err != nil {
		return nil, err.Error()
	}
	if !model.Valid() {
		return nil, "Reported wrap intervals do not provide usable positioning coverage"
	}
	return model, "Uncompressed four-band linear interpolation"
}

// tapeStreamingObjects converts the streaming distance to whole logical objects of the Session's
// record size; an absent streaming distance or record size never applies.
func tapeStreamingObjects(parameters *entity.TapeReadParameters, recordBytes uint32) uint64 {
	if recordBytes == 0 {
		return 0
	}
	return parameters.GetPositioning().GetStreamingBytes() / uint64(recordBytes)
}

// tapeReadObjectSeconds is the time to pass one logical object at reading speed: the Session's
// record bytes divided by the read rate.
func tapeReadObjectSeconds(parameters *entity.TapeReadParameters, recordBytes uint32) (float64, bool) {
	rate := parameters.GetReading().GetBytesPerSecond()
	if recordBytes == 0 || rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0, false
	}
	return float64(recordBytes) / rate, true
}

// tarReadCostModel derives a tar Session's map from a current complete report only and prices it with
// the Device parameters for the Media's recorded tar format; floor is the minimum gain a reorder must
// reach. valid reports the Session's own lifetime; the report's lifetime is also required. The returned
// map reports its source even when elapsed-time inputs are incomplete.
func tarReadCostModel(parameters *entity.TapeReadParameters, profile *entity.TarFormat, geometry *tape.WrapMap,
	valid func() bool, floor float64,
) (*ReadCostModel, *tapePositionMap, string) {
	// The caller proves the validated frozen profile before accepting geometry into this session.
	if !geometry.Complete() {
		return nil, nil, "No current Tape position map is available"
	}
	observed, reason := deriveTarPositionMap(parameters, geometry)
	if observed == nil {
		return nil, nil, reason
	}

	// Linear interpolation needs the Media's written records of a known size; incomplete optional
	// inputs never deny ordinary reads.
	if parameters == nil || profile == nil ||
		profile.GetRecordMode() == entity.TapeRecordMode_TAPE_RECORD_MODE_UNSPECIFIED || profile.GetRecordBytes() == 0 {
		return nil, observed, "A known written record size is required for linear interpolation"
	}
	model, reason := tapeReadCostModel(parameters, profile.GetRecordBytes(), observed,
		func() bool { return valid() && geometry.Valid() }, floor)
	return model, observed, reason
}

// deriveTarPositionMap derives a tar Session's map from a current complete report. The reported
// wraps must form a contiguous, increasing partition-zero traversal.
func deriveTarPositionMap(parameters *entity.TapeReadParameters, geometry *tape.WrapMap) (*tapePositionMap, string) {
	if reason := tarReportedWrapsReason(geometry); reason != "" {
		return nil, reason
	}
	// Assigning bands requires the explicit four-band layout rather than the number of populated wraps.
	layout := parameters.GetGeometry()
	if layout.GetNominalWraps() < 4 || layout.GetNominalWraps()%4 != 0 {
		return nil, "The four-band interpolation layout requires an explicit nominal wrap count"
	}
	if len(geometry.Endpoints) < 2 || uint64(len(geometry.Endpoints)) > uint64(layout.GetNominalWraps()) {
		return nil, "A current complete reported-wrap map with a full interval is unavailable"
	}
	wraps, _ := tapePartitionWraps(layout.GetNominalWraps(), geometry.Endpoints)
	return &tapePositionMap{Source: geometry.Source, Wraps: wraps,
		EOD: map[uint32]uint64{0: geometry.Endpoints[len(wraps)-1].Object}}, ""
}

// tarReportedWrapsReason qualifies the current report's contiguous, increasing partition-zero traversal.
func tarReportedWrapsReason(geometry *tape.WrapMap) string {
	low := uint64(0)
	for index, endpoint := range geometry.Endpoints {
		if endpoint.Partition != 0 || endpoint.Wrap != uint32(index) {
			return "Linear interpolation requires contiguous partition-zero wraps beginning at zero"
		}
		if endpoint.Object <= low {
			return "Reported wrap boundaries are empty or reversed"
		}
		low = endpoint.Object
	}
	return ""
}

// tapePartitionWraps lays one partition's consecutive reported endpoints out under the four-band
// model. Reported logical addresses remain exact; the layout supplies only orientation and bands.
// It returns the full-wrap object counts; with at least one, the final wrap's interpolation
// denominator is the greater of its observed length and their median, never extending actual EOD.
func tapePartitionWraps(nominalWraps uint32, endpoints []tape.WrapEndpoint) ([]ReadModelWrap, []uint64) {
	wraps := make([]ReadModelWrap, len(endpoints))
	lengths := make([]uint64, 0, len(endpoints)-1)
	low := uint64(0)
	for index, endpoint := range endpoints {
		last := index == len(endpoints)-1
		band, direction := tapeWrapLayout(endpoint.Wrap, nominalWraps)
		wraps[index] = ReadModelWrap{Partition: endpoint.Partition, Wrap: endpoint.Wrap, Band: band,
			Direction: direction, Full: !last, Endpoint: proto.Uint64(endpoint.Object)}
		if !last {
			lengths = append(lengths, endpoint.Object-low)
			low = endpoint.Object
		}
	}
	if len(lengths) != 0 {
		sort.Slice(lengths, func(i, j int) bool { return lengths[i] < lengths[j] })
		eod := endpoints[len(endpoints)-1].Object
		wraps[len(wraps)-1].EstimatedSpanObjects = proto.Uint64(max(eod-low, wrapMedian(lengths)))
	}
	return wraps, lengths
}

// wrapMedian returns the median of sorted, nonempty full-wrap object counts.
func wrapMedian(lengths []uint64) uint64 {
	median := lengths[len(lengths)/2]
	if len(lengths)%2 == 0 {
		before := lengths[len(lengths)/2-1]
		median = before + (median-before)/2
	}
	return median
}

// tapeWrapLayout derives a wrap's band and direction from the generation's nominal wrap count:
// four equal bands, and even wraps written forward. Callers ensure at least four nominal wraps.
func tapeWrapLayout(wrap, nominalWraps uint32) (uint32, ReadWrapDirection) {
	if wrap%2 != 0 {
		return wrap / (nominalWraps / 4), ReadWrapReverse
	}
	return wrap / (nominalWraps / 4), ReadWrapForward
}

// newTapePreparedRead starts the record of one Tape read Session's preparation, with the logical
// order in effect and no parameters; the caller fills in what it prepared.
func newTapePreparedRead(jobID int64, media *Descriptor, requested entity.TapeReadOrder, coverage string) *entity.TapePreparedRead {
	return &entity.TapePreparedRead{
		PreparedAtNs: time.Now().UnixNano(), JobId: jobID, MediaId: media.ID, Identity: media.Identity,
		RequestedOrder: requested.String(), EffectiveOrder: entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL.String(),
		ParametersSource: "unavailable", CoverageDetail: coverage,
	}
}
