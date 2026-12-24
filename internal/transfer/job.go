package transfer

import (
	"io"
	"os"
	"sync"
	"time"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/sirupsen/logrus"
)

type baseJob struct {
	copyer         *StreamCopyer
	item           Item
	path           string
	stat           *stat
	order          uint64
	readMode       ReadMode
	contentSource  ContentSource
	contentTargets []ContentTarget
	endpoints      bool
	metadata       ContentMetadata
	encode         func(io.Writer) (io.WriteCloser, error)
	decode         func(io.Reader) (io.ReadCloser, error)
	encodeEncoding string
	decodeEncoding string

	// itemError reports an item the engine could not process at all, instead of a completion.
	itemError error

	lock      sync.Mutex
	writeTime time.Time

	targets       []string
	outputs       []targetSpec
	cachedEntry   *signature.Entry
	stored        map[string]storedFacts
	failedTargets map[string]error
	hash          []byte
	cacheHit      bool
	hashValid     bool
}

// startWrite records when the copy stage took the item, which is the write time of every
// target outcome.
func (j *baseJob) startWrite() {
	j.lock.Lock()
	defer j.lock.Unlock()

	j.writeTime = time.Now()
}

func (j *baseJob) setHash(h []byte) {
	j.lock.Lock()
	defer j.lock.Unlock()

	j.hash = h
}

func (j *baseJob) setCachedHash(h []byte) {
	j.lock.Lock()
	defer j.lock.Unlock()

	j.hash = h
	j.cacheHit = true
	j.hashValid = true
}

func (j *baseJob) validateHash() {
	j.lock.Lock()
	j.hashValid = true
	j.lock.Unlock()
}

// computedHash returns the hash this run computed from the whole source, which is the only hash a
// refresh may publish. A reused stored hash and a read that stopped early are not such a hash.
func (j *baseJob) computedHash() ([]byte, bool) {
	j.lock.Lock()
	defer j.lock.Unlock()

	if !j.hashValid || j.cacheHit {
		return nil, false
	}
	return j.hash, true
}

// storedFacts describes the bytes a written native target stores: their size and, when the
// transfer hashed its content, their SHA-256.
type storedFacts struct {
	size   int64
	sha256 []byte
}

func (j *baseJob) success(path string, stored int64, storedHash []byte) {
	j.lock.Lock()
	defer j.lock.Unlock()

	if j.stored == nil {
		j.stored = make(map[string]storedFacts, len(j.targets))
	}
	j.stored[path] = storedFacts{size: stored, sha256: storedHash}
}

func (j *baseJob) fail(path string, err error) {
	// One failed target is an item outcome, not a pipeline failure: the caller classifies
	// target errors and decides whether the operation continues.
	j.copyer.logf(logrus.ErrorLevel, "copy failed, source= %q target= %q, %+v", j.path, path, err)
	j.lock.Lock()
	defer j.lock.Unlock()

	if j.failedTargets == nil {
		j.failedTargets = make(map[string]error, 1)
	}

	j.failedTargets[path] = err
}

// result reports the content facts of a finished job, one outcome per requested target in
// request order, and the item's own error. A job the engine could not describe has neither a resolved
// stat nor target outcomes, so both are reported only when they exist.
func (j *baseJob) result() Result {
	j.lock.Lock()
	defer j.lock.Unlock()

	result := Result{
		Job:               j.item,
		Err:               j.itemError,
		WriteTime:         j.writeTime,
		SHA256:            append([]byte(nil), j.hash...),
		SignatureCacheHit: j.cacheHit,
		Targets:           make([]TargetResult, 0, len(j.targets)),
	}
	if j.stat != nil {
		result.Size, result.Mode, result.ModTime = j.stat.size, j.stat.mode, j.stat.modTime
	}
	for _, target := range j.targets {
		outcome := TargetResult{Path: target}
		switch err, failed := j.failedTargets[target]; {
		case failed:
			outcome.Err = err
		case j.itemError != nil:
			// The item never reached this target, so its outcome is the item error instead of
			// a write that never happened.
			outcome.Err = j.itemError
		default:
			stored := j.stored[target]
			outcome.StoredSize, outcome.StoredSHA256 = stored.size, append([]byte(nil), stored.sha256...)
		}
		result.Targets = append(result.Targets, outcome)
	}

	return result
}

type writeJob struct {
	*baseJob
	reader io.ReadCloser

	release  func()
	slotOnce sync.Once

	// source is the descriptor this item owns: the reader that closes it, and the file the item
	// reads its stored hash through. Computed cache publication can follow Close by path. It is nil for a job
	// that opened no source.
	source     *os.File
	sourcePath string

	sourceOnce sync.Once
	sourceErr  error

	// skipContent marks an item whose policy never reads the source content.
	skipContent bool
}

func newWriteJob(job *baseJob, src io.ReadCloser) *writeJob {
	return &writeJob{baseJob: job, reader: src}
}

func (wj *writeJob) finishSource() error {
	// Clear descriptor ownership and close exactly once, independently of the data lane.
	wj.sourceOnce.Do(func() {
		reader := wj.reader
		wj.reader = nil
		wj.source = nil
		if reader != nil {
			wj.sourceErr = reader.Close()
		}
	})
	return wj.sourceErr
}

func (wj *writeJob) releaseSlot() {
	wj.slotOnce.Do(func() {
		if wj.release != nil {
			wj.release()
		}
	})
}
