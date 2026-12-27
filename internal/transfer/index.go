package transfer

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

type counter struct {
	bytes, files int64
}

// buildJob resolves one submitted item into a job. An item the engine cannot describe becomes a job
// that reports the failure through its own result, not a pipeline failure.
func (c *StreamCopyer) buildJob(item Item, order uint64) *baseJob {
	// A failed target description still evaluates the source once for its terminal result.
	targets, err := c.itemTargets(item)
	if err != nil {
		c.logf(logrus.ErrorLevel, "read item targets failed, err= %+v", err)
		job := c.namedFailureJob(item, order)
		job.itemError = err
		return job
	}

	// Record source facts only after both caller-owned descriptions are available.
	job := c.namedFailureJob(item, order)
	job.targets = targets
	if job.itemError == nil {
		job.itemError = c.indexItem(job)
	}
	if job.itemError != nil {
		c.logf(logrus.ErrorLevel, "read item failed, %+v", job.itemError)
	}
	return job
}

// namedFailureJob asks for the source exactly once, including when the caller panics.
func (c *StreamCopyer) namedFailureJob(item Item, order uint64) *baseJob {
	job := &baseJob{copyer: c, item: item, order: order, readMode: c.fromDevice.readMode}
	var sourceName string
	job.itemError = c.protectCall("Item.Source", func() { sourceName = item.Source() })
	if job.itemError == nil {
		job.path = sourceName
	}
	return job
}

// indexItem owns source facts and target decisions; later stages reuse them unchanged.
func (c *StreamCopyer) indexItem(job *baseJob) error {
	// Validate the read policy before acquiring file resources.
	if len(job.targets) > 0 && !c.hashPolicy.appliesToTransfer() {
		return fmt.Errorf(
			"check hash policy failed, policy= %s, source= %q: a copy always reads its source so it cannot reuse a stored hash",
			c.hashPolicy, job.path,
		)
	}
	if selected, ok := job.item.(ReadModeItem); ok {
		if err := c.protectCall("Item.ReadMode", func() { job.readMode = selected.ReadMode() }); err != nil {
			return err
		}
		if job.readMode != ReadBuffered && job.readMode != ReadMapped {
			return fmt.Errorf("unknown item read mode, mode= %s", job.readMode)
		}
	}

	// Resolve optional endpoints before treating any identifier as a native path.
	if item, ok := job.item.(ContentSourceItem); ok {
		if err := c.protectCall("Item.ContentSource", func() { job.contentSource = item.ContentSource() }); err != nil {
			return err
		}
	}
	if item, ok := job.item.(ContentTargetItem); ok {
		if err := c.protectCall("Item.ContentTargets", func() {
			job.contentTargets = append([]ContentTarget(nil), item.ContentTargets()...)
		}); err != nil {
			return err
		}
	}
	if len(job.contentTargets) != 0 && len(job.contentTargets) != len(job.targets) {
		return fmt.Errorf("content targets must align with target identifiers")
	}
	job.endpoints = job.contentSource != nil
	contentTargets := 0
	for _, target := range job.contentTargets {
		if target != nil && !c.toDevice.linear {
			return fmt.Errorf("content targets require a linear target device")
		}
		if target != nil {
			contentTargets++
		}
		job.endpoints = job.endpoints || target != nil
	}
	if contentTargets > 1 {
		return fmt.Errorf("an item supports at most one content target")
	}
	if job.contentSource != nil && !c.fromDevice.linear {
		return fmt.Errorf("content sources require a linear source device")
	}
	if job.contentSource != nil && job.readMode != ReadBuffered {
		return fmt.Errorf("content sources require buffered reads")
	}
	if job.contentSource == nil {
		job.path = filepath.Clean(job.path)
	}
	if item, ok := job.item.(TargetEncoderItem); ok {
		if err := c.protectCall("Item.TargetEncoder", func() { job.encodeEncoding, job.encode = item.TargetEncoder() }); err != nil {
			return err
		}
		if err := checkEncoding("target encoder", job.encodeEncoding, job.encode != nil); err != nil {
			return err
		}
	}
	var decodedSize int64
	if item, ok := job.item.(SourceDecoderItem); ok {
		if err := c.protectCall("Item.SourceDecoder", func() { job.decodeEncoding, job.decode, decodedSize = item.SourceDecoder() }); err != nil {
			return err
		}
		if err := checkEncoding("source decoder", job.decodeEncoding, job.decode != nil); err != nil {
			return err
		}
	}
	if job.decode != nil && job.endpoints {
		return fmt.Errorf("a source decoder requires a native source and native targets")
	}
	if job.decode != nil && decodedSize < 0 {
		return fmt.Errorf("decoded source size is negative, size= %d", decodedSize)
	}

	// Native items obtain their source snapshot here; a content source observes it when it opens.
	var info os.FileInfo
	if job.contentSource == nil {
		var err error
		info, err = os.Stat(job.path)
		if err != nil {
			return fmt.Errorf("get source stat failed, source= %q, %w", job.path, err)
		}
	}
	if info != nil && !info.Mode().IsRegular() {
		return usertext.With(fmt.Errorf("source is not a regular file, source= %q, mode= %s", job.path, info.Mode()), "%q is not a regular file. Remove it from the selection.", job.path)
	}
	var err error
	if info != nil {
		job.stat, err = newStatWithContent(job.path, info, job.endpoints)
	}
	if err != nil {
		return fmt.Errorf("read source stat failed, source= %q, %w", job.path, err)
	}
	if job.decode != nil {
		// Content stages count decoded plaintext; stat.info keeps the stored file's own facts.
		job.stat.size = decodedSize
	}

	// Snapshot already-captured native metadata for stream headers without listing attributes again.
	if job.endpoints && info != nil {
		job.metadata, err = snapshotContentMetadata(nativeContentMetadata(job.stat))
		if err != nil {
			return err
		}
	}

	job.outputs = make([]targetSpec, 0, len(job.targets))
	for i, name := range job.targets {
		if len(job.contentTargets) != 0 && job.contentTargets[i] != nil {
			job.outputs = append(job.outputs, targetSpec{name: name, content: job.contentTargets[i]})
			continue
		}
		target, err := c.indexTarget(name, info)
		if err != nil {
			job.fail(name, err)
			continue
		}
		job.outputs = append(job.outputs, target)
	}
	return nil
}

// checkEncoding requires a codec to name its encoding, which the managed signature entry records.
func checkEncoding(what, encoding string, present bool) error {
	if !present {
		return nil
	}
	if encoding == "" || len(encoding) > signature.MaxEncoding {
		return fmt.Errorf("%s needs an encoding name of 1 to %d bytes, encoding= %q", what, signature.MaxEncoding, encoding)
	}
	return nil
}

// itemTargets copies the targets the caller requested, turning a panic in the caller's code
// into an item failure.
func (c *StreamCopyer) itemTargets(item Item) ([]string, error) {
	var targets []string
	if err := c.protectCall("Item.Targets", func() { targets = item.Targets() }); err != nil {
		return nil, err
	}
	return append([]string(nil), targets...), nil
}
