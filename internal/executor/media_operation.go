package executor

import (
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/sirupsen/logrus"
)

// MediaOperationState is the live state of an Archive or Restore runner: indexing, then Media
// operations until every item settles.
type MediaOperationState uint8

const (
	MediaOperationUnspecified MediaOperationState = iota
	MediaOperationIndexing
	MediaOperationWaitingForMedia
	MediaOperationQueued
	MediaOperationPreparingMedia
	MediaOperationCopying
	MediaOperationFinalizingMedia
	MediaOperationCompleted

	// An Archive that writes a Media series member waits for the parity it carries or computes it before
	// it holds a device, and then writes it ahead of any file.
	MediaOperationWaitingForParity
	MediaOperationComputingParity
	MediaOperationWritingParity
)

// MediaOperationParams is what one kind's state machine differs by.
type MediaOperationParams struct {
	// Name labels the kind in transition errors and logs.
	Name string
	// CopyPhase is the live phase reported while copying.
	CopyPhase entity.JobPhase
	// IndexingCompletes lets indexing complete the Job directly when it leaves nothing pending.
	IndexingCompletes bool
}

var mediaOperationTransitions = map[[2]MediaOperationState]struct{}{
	{MediaOperationPreparingMedia, MediaOperationQueued}:          {},
	{MediaOperationQueued, MediaOperationPreparingMedia}:          {},
	{MediaOperationUnspecified, MediaOperationIndexing}:           {},
	{MediaOperationIndexing, MediaOperationUnspecified}:           {},
	{MediaOperationIndexing, MediaOperationWaitingForMedia}:       {},
	{MediaOperationWaitingForMedia, MediaOperationPreparingMedia}: {},
	{MediaOperationPreparingMedia, MediaOperationCopying}:         {},
	{MediaOperationPreparingMedia, MediaOperationWaitingForMedia}: {},
	// A Media operation can complete the Job before it opens the Media.
	{MediaOperationPreparingMedia, MediaOperationCompleted}:         {},
	{MediaOperationPreparingMedia, MediaOperationWaitingForParity}:  {},
	{MediaOperationWaitingForParity, MediaOperationPreparingMedia}:  {},
	{MediaOperationWaitingForParity, MediaOperationWaitingForMedia}: {},
	{MediaOperationPreparingMedia, MediaOperationComputingParity}:   {},
	{MediaOperationComputingParity, MediaOperationPreparingMedia}:   {},
	{MediaOperationComputingParity, MediaOperationWaitingForMedia}:  {},
	{MediaOperationPreparingMedia, MediaOperationWritingParity}:     {},
	{MediaOperationWritingParity, MediaOperationCopying}:            {},
	{MediaOperationWritingParity, MediaOperationFinalizingMedia}:    {},
	{MediaOperationWritingParity, MediaOperationWaitingForMedia}:    {},
	{MediaOperationCopying, MediaOperationFinalizingMedia}:          {},
	{MediaOperationCopying, MediaOperationWaitingForMedia}:          {},
	{MediaOperationFinalizingMedia, MediaOperationWaitingForMedia}:  {},
	{MediaOperationFinalizingMedia, MediaOperationCompleted}:        {},
	// Files that need no Media are copied after preparation and after a Media operation.
	{MediaOperationIndexing, MediaOperationCopying}:        {},
	{MediaOperationFinalizingMedia, MediaOperationCopying}: {},
	{MediaOperationCopying, MediaOperationCompleted}:       {},
	{MediaOperationCopying, MediaOperationUnspecified}:     {},
}

// MediaOperationMachine is the state machine of one Archive or Restore runner. The runner's lock
// guards it, so a progress reply reads the phase together with the counters and the stage window.
type MediaOperationMachine struct {
	params  MediaOperationParams
	lock    *sync.Mutex
	state   MediaOperationState
	changed func()
	logger  *logrus.Logger
}

// NewMediaOperationMachine starts from the Job's checkpoint. changed publishes each transition and
// is called outside the lock.
func NewMediaOperationMachine(
	params MediaOperationParams, lock *sync.Mutex, checkpoint entity.JobStatus, changed func(), logger *logrus.Logger,
) MediaOperationMachine {
	state := MediaOperationUnspecified
	switch checkpoint {
	case entity.JobStatus_JOB_STATUS_READY:
		state = MediaOperationWaitingForMedia
	case entity.JobStatus_JOB_STATUS_COMPLETED:
		state = MediaOperationCompleted
	}
	return MediaOperationMachine{params: params, lock: lock, state: state, changed: changed, logger: logger}
}

func (m *MediaOperationMachine) Transition(next MediaOperationState) error {
	m.lock.Lock()
	current := m.state
	if !m.allowed(current, next) {
		m.lock.Unlock()
		return fmt.Errorf("invalid %s state transition, from=%d to=%d", m.params.Name, current, next)
	}
	m.state = next
	m.lock.Unlock()
	m.changed()
	return nil
}

func (m *MediaOperationMachine) allowed(current, next MediaOperationState) bool {
	if current == MediaOperationIndexing && next == MediaOperationCompleted {
		return m.params.IndexingCompletes
	}
	_, allowed := mediaOperationTransitions[[2]MediaOperationState{current, next}]
	return allowed
}

func (m *MediaOperationMachine) Phase() entity.JobPhase {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.PhaseLocked()
}

// PhaseLocked reports the live phase while the caller holds the runner's lock.
func (m *MediaOperationMachine) PhaseLocked() entity.JobPhase {
	switch m.state {
	case MediaOperationIndexing:
		return entity.JobPhase_JOB_PHASE_INDEXING
	case MediaOperationQueued:
		return entity.JobPhase_JOB_PHASE_QUEUED
	case MediaOperationPreparingMedia:
		return entity.JobPhase_JOB_PHASE_PREPARING_MEDIA
	case MediaOperationWaitingForParity:
		return entity.JobPhase_JOB_PHASE_WAITING_FOR_PARITY
	case MediaOperationComputingParity:
		return entity.JobPhase_JOB_PHASE_COMPUTING_PARITY
	case MediaOperationWritingParity:
		return entity.JobPhase_JOB_PHASE_WRITING_PARITY
	case MediaOperationCopying:
		return m.params.CopyPhase
	case MediaOperationFinalizingMedia:
		return entity.JobPhase_JOB_PHASE_FINALIZING_MEDIA
	case MediaOperationCompleted:
		return entity.JobPhase_JOB_PHASE_COMPLETED
	default:
		return entity.JobPhase_JOB_PHASE_UNSPECIFIED
	}
}

// MediaWait reports waiting for a shared Media resource while the physical session is prepared.
func (m *MediaOperationMachine) MediaWait(waiting bool) {
	next := MediaOperationPreparingMedia
	if waiting {
		next = MediaOperationQueued
	}
	m.lock.Lock()
	current := m.state
	m.lock.Unlock()
	if current == next {
		return
	}
	if err := m.Transition(next); err != nil {
		m.logger.WithError(err).Warn(m.params.Name + " Media wait phase transition failed")
	}
}

// MediaOperationProgress holds the copy counters of an Archive or Restore runner. It builds them on
// first use from the kind's durable totals and is dropped whenever those totals must be read again.
// The runner's lock guards it, like the state machine.
type MediaOperationProgress struct {
	lock     *sync.Mutex
	totals   func() (total, copied Counts)
	progress *Progress
	// stage is the work of the current phase when that is not the manifest's.
	stage StageInput
}

// NewMediaOperationProgress reads the manifest's totals and its durably completed work through totals.
func NewMediaOperationProgress(lock *sync.Mutex, totals func() (total, copied Counts)) MediaOperationProgress {
	return MediaOperationProgress{lock: lock, totals: totals}
}

func (p *MediaOperationProgress) Get() *Progress {
	p.lock.Lock()
	defer p.lock.Unlock()
	return p.locked()
}

func (p *MediaOperationProgress) locked() *Progress {
	if p.progress != nil {
		return p.progress
	}

	// Reconstruct frozen totals without exposing a partially initialized runtime counter.
	p.progress = NewProgress()
	total, copied := p.totals()
	p.progress.SetGlobalTotal(total.Bytes, total.Files)
	p.progress.SetGlobalCopied(copied.Bytes, copied.Files)
	return p.progress
}

func (p *MediaOperationProgress) Drop() {
	p.lock.Lock()
	p.progress = nil
	p.lock.Unlock()
}

// ReportLocked assembles a progress reply for the phase and stage window the caller observed while
// holding the runner's lock.
func (p *MediaOperationProgress) ReportLocked(phase entity.JobPhase, stageKey string) *entity.Progress {
	progress := p.locked()
	if parityPhase(phase) {
		stage := p.stage
		if stage.Phase != phase {
			stage = StageInput{Phase: phase} // the phase has reported no work yet
		}
		return progress.StageReport(stage)
	}
	return progress.StageReport(progress.CopyStageInput(phase, stageKey))
}

// SampleParity records how many bytes of total a parity phase has read and written, and one sample of
// that work. A phase that begins again starts a new window.
func (p *MediaOperationProgress) SampleParity(phase entity.JobPhase, done, total int64) {
	p.lock.Lock()
	if p.stage.Phase != phase || done < p.stage.Completed.Bytes {
		p.stage = StageInput{Key: phase.String() + "/" + strconv.FormatInt(time.Now().UnixNano(), 10), Phase: phase}
	}
	p.stage.Completed, p.stage.Work, p.stage.Total = Counts{Bytes: done}, Counts{Bytes: done}, &Counts{Bytes: total}
	stage, progress := p.stage, p.locked()
	p.lock.Unlock()
	progress.ObserveStage(stage)
}

// Sample records one copy work sample for the phase this attempt is in. The engine work path calls it
// next to the counter update, so a progress request only reads the recorded window and a hidden Job
// card can no longer freeze the estimate or change it with its polling cadence.
func (p *MediaOperationProgress) Sample(phase entity.JobPhase, stageKey string) {
	progress := p.Get()
	progress.ObserveStage(progress.CopyStageInput(phase, stageKey))
}
