package calibration

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/executor"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func init() {
	executor.RegisterJobType(entity.JobKind_JOB_KIND_CALIBRATION, executor.JobFacts{
		ConfigRequired: true,
		TargetName: func(ctx context.Context, _ *executor.Executor, bundle *gorm.DB) string {
			var config Config
			if err := bundle.WithContext(ctx).Select("id", "spec").First(&config, 1).Error; err != nil {
				return ""
			}
			return config.Spec.GetDevice()
		},
	}, newRunner, registerService)
}

// minimumMoveSeconds separates a LOCATE that moved the tape from one the drive answered without
// moving it; the sequence never revisits a target, so a faster move is unexpected.
const minimumMoveSeconds = 0.3

// Config is the bundle's frozen request and its result.
type Config struct {
	ID   int64                      `gorm:"primaryKey;autoIncrement:false;check:id = 1"`
	Spec *entity.CalibrationJobSpec `gorm:"type:blob;not null"`
	// TotalMoves grows when the threshold probes insert a return to the origin.
	TotalMoves uint32
	Parameters *entity.TapeReadParameters `gorm:"type:blob"`
}

func (Config) TableName() string { return "config" }

func prepareSchema(db *gorm.DB) error {
	return db.AutoMigrate(&Config{})
}

// drive is the native session the calibration moves: LOCATE, READ POSITION and the unloading release.
// Every failure tells the operator what to do next.
const (
	textUnevenWraps         = "The data on this Tape is not evenly distributed. Use a different Tape, or write test data to a spare Tape. Test data erases that Tape."
	textUnevenTestDataWraps = "The test data on this Tape is not evenly distributed. Use a different Tape. If the Calibration fails again, clean the drive."
	textUneven              = "The positioning times on this Tape are irregular. Its data is possibly not evenly distributed. Use a different Tape, or write test data to a spare Tape. Test data erases that Tape."
	textUnevenTestData      = "The positioning times on this Tape are irregular. Use a different Tape. If the Calibration fails again, clean the drive."
	textMove                = "The drive did not move the Tape correctly. Use a different Tape. If the Calibration fails again, check the drive."
)

type drive interface {
	Locate(ctx context.Context, object uint64) error
	Position(ctx context.Context) (uint64, error)
	Finish(ctx context.Context) error
}

// session is an opened drive with the facts its calibration needs.
type session struct {
	drive
	barcode   string
	serial    string
	density   *uint32
	endpoints []tape.WrapEndpoint
	wrapBytes float64
	builtin   *entity.TapeReadParameters
}

// openSession and now are replaced by tests: the drive by a simulated one and the clock by its
// simulated time, so no test moves hardware or sleeps.
var (
	openSession = func(ctx context.Context, exe *executor.Executor, jobID int64, spec *entity.CalibrationJobSpec, logger *logrus.Logger) (*session, error) {
		var opened *devicepkg.CalibrationDrive
		var err error
		if spec.WriteTestData {
			opened, err = exe.OpenCalibrationTestDrive(ctx, jobID, spec.Device, logger)
		} else {
			opened, err = exe.OpenCalibrationDrive(ctx, jobID, spec.Device, logger)
		}
		if err != nil {
			return nil, err
		}
		density := opened.Report.GetTape().DensityCode
		return &session{drive: opened, barcode: opened.Barcode(ctx), serial: opened.Serial(), density: density, endpoints: opened.Endpoints,
			wrapBytes: settingspkg.TapeNominalWrapBytes(density), builtin: settingspkg.BuiltinTapeReadParametersFor(density)}, nil
	}
	now = time.Now
)

type runner struct {
	exe     *executor.Executor
	job     *executor.Job
	db      *gorm.DB
	logFile *executor.JobLogWriter
	logger  *logrus.Logger

	lock  sync.Mutex
	phase entity.JobPhase
}

func newRunner(ctx context.Context, exe *executor.Executor, job *executor.Job) (executor.Runner, error) {
	files, err := exe.OpenRunnerFiles(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	return &runner{exe: exe, job: job, db: files.DB, logFile: files.Log, logger: files.Logger}, nil
}

// Index runs the Job's only attempt: prepare the drive, measure the sequence, fit and store.
func (r *runner) Index(ctx context.Context) (returnErr error) {
	r.setPhase(entity.JobPhase_JOB_PHASE_PREPARING_MEDIA)
	defer func() {
		if returnErr != nil {
			r.setPhase(entity.JobPhase_JOB_PHASE_UNSPECIFIED)
		}
	}()
	var config Config
	if err := r.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return err
	}
	spec := config.Spec

	// The device lease queues behind and excludes every other Job on this drive.
	err := r.exe.AcquireTapeDevice(ctx, r.job.ID, spec.Device, func() { r.setPhase(entity.JobPhase_JOB_PHASE_QUEUED) })
	r.setPhase(entity.JobPhase_JOB_PHASE_PREPARING_MEDIA)
	if err != nil {
		return err
	}
	opened, err := openSession(ctx, r.exe, r.job.ID, spec, r.logger)
	if err != nil {
		return err
	}
	// A failed or cancelled Calibration unloads the cartridge too, untimed.
	released := false
	defer func() {
		if !released {
			finishErr := opened.Finish(ctx)
			if finishErr == nil {
				r.logger.WithField("job_id", r.job.ID).Info("Calibration stopped and unloaded the cartridge")
			}
			returnErr = errors.Join(returnErr, finishErr)
		}
	}()
	layout, err := newPlan(opened)
	if err != nil {
		return err
	}
	if err := r.checkWraps(opened, spec.WriteTestData); err != nil {
		return err
	}

	// An idle drive repositions itself, so measuring starts right after preparation.
	r.setPhase(entity.JobPhase_JOB_PHASE_CALIBRATING)
	sequence, err := r.measure(ctx, opened, layout)
	if err != nil {
		return err
	}
	low, high := sequence.Threshold()
	result, err := Fit(sequence.Moves(), low, high)
	if err != nil {
		if spec.WriteTestData {
			return usertext.With(err, textUnevenTestData)
		}
		return usertext.With(err, textUneven)
	}
	r.logger.WithFields(logrus.Fields{
		"job_id": r.job.ID, "base_seconds": result.BaseSeconds, "seek_seconds_per_wrap": result.SeekSecondsPerWrap,
		"approach_reversal_seconds": result.ApproachReversalSeconds, "read_seconds_per_wrap": result.ReadSecondsPerWrap,
		"stream_spans": result.StreamSpans, "max_residual_seconds": result.MaxResidualSeconds,
	}).Info("Calibration fitted")

	// The timed unload prices the completion terms from the final position.
	started := now()
	released = true
	if err := opened.Finish(ctx); err != nil {
		return err
	}
	unloadSeconds := now().Sub(started).Seconds()
	parameters := layout.parameters(r.job.ID, result, unloadSeconds, sequence.at.U)
	r.logger.WithFields(logrus.Fields{"job_id": r.job.ID, "unload_seconds": unloadSeconds}).Info("Calibration unloaded the cartridge")

	// A cancellation that arrived during the unload ends the Job before anything is stored. From
	// here the stored set, the Job's copy of it and COMPLETED settle together, in that order, so
	// a failed or cancelled Calibration records no parameters.
	if err := ctx.Err(); err != nil {
		return err
	}
	settle := context.WithoutCancel(ctx)
	if err := r.exe.Settings().Device.ReplaceReadParameters(settle, spec.Device, parameters); err != nil {
		return err
	}
	if err := r.db.WithContext(settle).Model(&Config{}).Where("id = ?", 1).Update("parameters", parameters).Error; err != nil {
		return err
	}
	if err := r.exe.UpdateJobStatus(settle, r.job.ID, entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
		return err
	}
	r.setPhase(entity.JobPhase_JOB_PHASE_COMPLETED)
	return nil
}

// checkWraps refuses a cartridge whose wraps hold unequal amounts of data before any time is measured:
// the sequence places its targets by interpolation, so every one of them would lie elsewhere on the tape.
func (r *runner) checkWraps(opened *session, testData bool) error {
	// The Job log keeps what the drive reported, so that a failure can be explained without the cartridge.
	lengths := tape.FullWraps(opened.endpoints)
	r.logger.WithFields(logrus.Fields{"job_id": r.job.ID, "barcode": opened.barcode, "full_wraps": fmt.Sprint(lengths)}).
		Info("Calibration read the logical objects of every full wrap")

	uneven := tape.UnevenWrap(lengths)
	if uneven < 0 {
		return nil
	}
	err := fmt.Errorf("wrap %d holds %d logical objects, the median of %d full wraps is %d",
		opened.endpoints[uneven].Wrap, lengths[uneven], len(lengths), tape.MedianWrap(lengths))
	if testData {
		return usertext.With(err, textUnevenTestDataWraps)
	}
	return usertext.With(err, textUnevenWraps)
}

// measure drives the sequence, timing exactly each LOCATE and checking where it arrived.
func (r *runner) measure(ctx context.Context, d drive, layout *plan) (*Sequence, error) {
	sequence := NewSequence(Point{})
	for first := true; ; first = false {
		target, ok := sequence.Next()
		if !ok {
			return sequence, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		object := layout.object(target)
		started := now()
		if err := d.Locate(ctx, object); err != nil {
			return nil, fmt.Errorf("LOCATE to wrap %d at span %.3f failed, %w", target.Wrap, target.U, err)
		}
		seconds := now().Sub(started).Seconds()

		// A completed LOCATE is checked and recorded even when cancellation arrived during it.
		settle := context.WithoutCancel(ctx)
		position, err := d.Position(settle)
		if err != nil {
			return nil, fmt.Errorf("READ POSITION after LOCATE failed, %w", err)
		}
		if position != object {
			return nil, usertext.With(fmt.Errorf("Tape position after LOCATE is logical object %d, not the target %d", position, object), textMove)
		}
		if seconds < minimumMoveSeconds {
			return nil, usertext.With(fmt.Errorf("LOCATE to wrap %d at span %.3f took %.2f s and did not move the tape",
				target.Wrap, target.U, seconds), textMove)
		}

		// The first LOCATE only leaves the load point and is not fitted.
		from := sequence.at
		sequence.Record(target, seconds)
		if first {
			r.logger.WithFields(logrus.Fields{"job_id": r.job.ID, "to_wrap": target.Wrap, "to_span": target.U, "seconds": seconds}).
				Info("Calibration reached its origin")
			continue
		}
		move := &entity.CalibrationMove{FromWrap: from.Wrap, FromSpan: from.U, ToWrap: target.Wrap, ToSpan: target.U, Seconds: seconds}
		if err := r.recordMove(settle, move, sequence.total()); err != nil {
			return nil, err
		}
	}
}

func (r *runner) recordMove(ctx context.Context, move *entity.CalibrationMove, total int) error {
	filename, err := r.movesPath(ctx)
	if err == nil {
		err = appendMove(filename, move)
	}
	if err == nil {
		err = r.db.WithContext(ctx).Model(&Config{}).Where("id = ?", 1).Update("total_moves", total).Error
	}
	if err != nil {
		return fmt.Errorf("record calibration move failed, %w", err)
	}
	r.logger.WithFields(logrus.Fields{
		"job_id": r.job.ID, "from_wrap": move.FromWrap, "from_span": move.FromSpan,
		"to_wrap": move.ToWrap, "to_span": move.ToSpan, "seconds": move.Seconds, "total_moves": total,
	}).Info("Calibration move")
	return nil
}

// total is the number of fitted moves of the run, including the returns to the origin inserted
// between threshold probes so far.
func (s *Sequence) total() int {
	return len(forward) + len(back) + probes + s.returns + 1 + len(cross)
}

// plan converts sequence targets to logical objects of the loaded cartridge and its results to read
// parameters.
type plan struct {
	// low and high bound the logical objects of wraps 0 and 1.
	low, high [2]uint64
	wrapBytes float64
	density   uint32
	serial    string
	builtin   *entity.TapeReadParameters
}

func newPlan(s *session) (*plan, error) {
	if s.density == nil {
		return nil, usertext.With(errors.New("the drive does not report the recorded density of the cartridge"), devicepkg.CalibrationUnsupported)
	}
	if s.builtin.GetGeometry().GetNominalWraps() == 0 || s.wrapBytes <= 0 {
		return nil, usertext.With(fmt.Errorf("Calibration has no built-in layout for density code %d", *s.density), devicepkg.CalibrationUnsupported)
	}
	if len(s.endpoints) == 0 {
		return nil, usertext.With(errors.New("the drive's current wrap endpoint map is unavailable"), devicepkg.CalibrationUnsupported)
	}

	// The last endpoint is EOD inside a partial wrap, so wraps 0 and 1 are complete only before a third.
	if len(s.endpoints) < 3 {
		return nil, usertext.With(errors.New("the cartridge holds less than two full wraps of data"),
			"This Tape does not contain sufficient data for a Calibration. Use a Tape that contains %.0f GB of data or more, or write test data to a spare Tape. Test data erases that Tape.", 2*s.wrapBytes/1e9)
	}
	return &plan{
		low: [2]uint64{0, s.endpoints[0].Object}, high: [2]uint64{s.endpoints[0].Object, s.endpoints[1].Object},
		wrapBytes: s.wrapBytes, density: *s.density, serial: s.serial, builtin: s.builtin,
	}, nil
}

// object interpolates a target linearly inside its wrap's endpoint interval; even wraps run toward
// increasing span, odd wraps back toward the beginning of tape.
func (p *plan) object(target Point) uint64 {
	low, high := p.low[target.Wrap], p.high[target.Wrap]
	fraction := target.U
	if target.Wrap%2 == 1 {
		fraction = 1 - fraction
	}
	offset := uint64(math.Round(fraction * float64(high-low)))
	return min(low+offset, high-1)
}

// parameters builds a complete read parameter set: measured terms, the geometry and LTFS unmount
// time of the built-in values for this density, and completion from the timed unload.
func (p *plan) parameters(jobID int64, result *Result, unloadSeconds, finalSpan float64) *entity.TapeReadParameters {
	wrapBytes := p.wrapBytes
	applies := &entity.TapeReadApplicability{DensityCode: proto.Uint32(p.density)}
	if p.serial != "" {
		applies.DriveSerial = proto.String(p.serial)
	}
	completion := &entity.TapeReadCompletion{
		FullSpanSeconds: seconds(result.SeekSecondsPerWrap),
		FixedSeconds:    seconds(max(0, unloadSeconds-result.SeekSecondsPerWrap*finalSpan)),
	}
	if value := p.builtin.GetCompletion().LtfsUnmountSeconds; value != nil {
		completion.LtfsUnmountSeconds = proto.Float64(*value)
	}
	return &entity.TapeReadParameters{
		AppliesTo: applies,
		Geometry:  proto.Clone(p.builtin.GetGeometry()).(*entity.TapeReadGeometry),
		Positioning: &entity.TapeReadPositioning{
			BaseSeconds: seconds(result.BaseSeconds), SeekSecondsPerWrap: seconds(result.SeekSecondsPerWrap),
			ApproachReversalSeconds: seconds(result.ApproachReversalSeconds),
			StreamingBytes:          proto.Uint64(uint64(math.Round(result.StreamSpans * wrapBytes))),
		},
		Reading:         &entity.TapeReadTiming{BytesPerSecond: proto.Float64(math.Round(wrapBytes / result.ReadSecondsPerWrap))},
		Completion:      completion,
		SourceReference: fmt.Sprintf("Calibration Job %d", jobID),
	}
}

func seconds(value float64) *float64 { return proto.Float64(math.Round(value*100) / 100) }

func (r *runner) setPhase(phase entity.JobPhase) {
	r.lock.Lock()
	previous := r.phase
	r.phase = phase
	r.lock.Unlock()
	if previous == phase {
		return
	}
	r.logger.WithFields(logrus.Fields{"job_id": r.job.ID, "phase": phase.String()}).Info("Calibration phase started")
	r.exe.TouchJob(r.job.ID)
}

func (r *runner) Phase() entity.JobPhase { r.lock.Lock(); defer r.lock.Unlock(); return r.phase }
func (r *runner) Logger() *logrus.Logger { return r.logger }
func (r *runner) SetActive(active bool) error {
	return executor.SetRunnerFilesActive(r.db, r.logFile, active)
}
func (r *runner) Close() error { return executor.CloseRunnerFiles(r.db, r.logFile) }
