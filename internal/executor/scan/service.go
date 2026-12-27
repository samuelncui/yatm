package scan

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

type service struct {
	entity.UnimplementedScanJobServiceServer
	exe *executor.Executor
}

func previewEnabled(policy entity.PreviewPolicy) bool {
	return policy == entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY ||
		policy == entity.PreviewPolicy_PREVIEW_POLICY_REGENERATE_ALL
}

func registerService(server grpc.ServiceRegistrar, exe *executor.Executor) {
	entity.RegisterScanJobServiceServer(server, &service{exe: exe})
}

// Create uses the public Scan contract for automatic collection and explicit user work alike.
func Create(ctx context.Context, exe *executor.Executor, req *entity.CreateScanJobRequest) (*entity.CreateScanJobResponse, error) {
	return (&service{exe: exe}).Create(ctx, req)
}

func validateSpec(spec *entity.ScanJobSpec) error {
	// Reject unknown policy values before source-specific validation or Job creation.
	if _, ok := entity.ScanSignaturePolicy_name[int32(spec.SignaturePolicy)]; !ok {
		return fmt.Errorf("invalid Scan signature policy")
	}
	if _, ok := entity.ScanResultPolicy_name[int32(spec.ResultPolicy)]; !ok {
		return fmt.Errorf("invalid Scan result policy")
	}
	if _, ok := entity.PreviewPolicy_name[int32(spec.PreviewPolicy)]; !ok {
		return fmt.Errorf("invalid Scan Preview policy")
	}

	// Name either one device or selections; FreezeSelections validates each selection root.
	if (spec.Target != nil) == (len(spec.Selections) > 0) {
		return fmt.Errorf("Scan requires a device or selections")
	}
	if spec.Target == nil {
		return nil
	}
	target, err := executor.CheckReadTarget(spec.Target, true)
	if err != nil {
		return err
	}
	spec.Target = target

	// A Media Scan applies its result after the read, and what it reads follows its device's Media.
	if spec.ResultPolicy != entity.ScanResultPolicy_SCAN_RESULT_POLICY_UNSPECIFIED {
		return usertext.With(fmt.Errorf("a Media Scan takes no result policy; its result is applied after the read"), "A scan of a device does not accept a result option. Remove that option.")
	}
	capabilities, err := deviceCapabilities(spec)
	if err != nil {
		return err
	}
	if !capabilities.SignatureCache && spec.SignaturePolicy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED {
		return usertext.With(fmt.Errorf("Media without a signature cache are read completely and take no signature policy"), "YATM always reads this Media completely. Remove the signature option.")
	}
	if previewEnabled(spec.PreviewPolicy) && capabilities.Read == mediapkg.AccessSequential {
		return usertext.With(fmt.Errorf("sequential Media does not support Preview generation"), "YATM cannot create previews while it scans a Tape. Start the scan without previews.")
	}
	return validateUnrecordedTape(spec.Target.GetProfile().GetTape())
}

// validateUnrecordedTape checks the values a Media Scan reads a Tape without a Library record with.
// Whether they are needed depends on the Tape the drive holds when the Scan identifies it, so only
// the values given are checked here.
func validateUnrecordedTape(given *entity.TapeProfile) error {
	if given == nil {
		return nil
	}
	switch given.FormatName() {
	case "":
		if given.EncryptionKey != "" {
			return usertext.With(fmt.Errorf("a Tape's record options and key are given with its format"), "You typed a key without a Tape format. Select the format too.")
		}
		return nil
	case entity.TapeFormatLTFSV1:
	case entity.TapeFormatTarPAXV1:
		if err := entity.ValidateTarProfile(given.GetTar()); err != nil {
			return err
		}
	}
	if given.EncryptionKey != "" {
		return devicepkg.ValidateTapeKey(given.EncryptionKey)
	}
	return nil
}

// deviceCapabilities are the capabilities of the Media a Scan's device holds, derived from the
// profile kind before the medium is identified; a Volume's type changes only its write access.
func deviceCapabilities(spec *entity.ScanJobSpec) (mediapkg.Capabilities, error) {
	var profile *entity.MediaProfile
	switch spec.GetTarget().GetKind() {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		profile = entity.NewTapeProfile(nil, "")
	case entity.MediaKind_MEDIA_KIND_DISC:
		profile = entity.NewDiscProfile("")
	case entity.MediaKind_MEDIA_KIND_VOLUME:
		profile = entity.NewVolumeProfile("", false)
	default:
		return mediapkg.Capabilities{}, fmt.Errorf("Scan device is unspecified")
	}
	return mediapkg.CapabilitiesForProfile(profile)
}

func (s *service) Create(ctx context.Context, req *entity.CreateScanJobRequest) (*entity.CreateScanJobResponse, error) {
	// Validate all public option combinations before creating a durable Job or reserving resources.
	if req == nil {
		return nil, fmt.Errorf("Scan request is missing")
	}
	if req.Spec == nil {
		return nil, fmt.Errorf("Scan specification is missing")
	}
	spec := proto.Clone(req.Spec).(*entity.ScanJobSpec)
	if spec.SignaturePolicy == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED && spec.Target == nil {
		spec.SignaturePolicy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING
	}
	if spec.ResultPolicy == entity.ScanResultPolicy_SCAN_RESULT_POLICY_UNSPECIFIED && spec.Target == nil {
		spec.ResultPolicy = entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY
	}
	if spec.PreviewPolicy == entity.PreviewPolicy_PREVIEW_POLICY_UNSPECIFIED {
		spec.PreviewPolicy = entity.PreviewPolicy_PREVIEW_POLICY_NONE
	}
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	if spec.Target != nil {
		// A drive must be a configured device of its kind; a Hard disk is checked when the Scan reads it.
		if err := s.exe.CheckDeviceConfigured(spec.Target.Kind, spec.Target.Device); err != nil {
			return nil, err
		}
		capabilities, err := deviceCapabilities(spec)
		if err != nil {
			return nil, err
		}
		// A Media with a signature cache reuses valid entries unless the user asks otherwise.
		if capabilities.SignatureCache && spec.SignaturePolicy == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED {
			spec.SignaturePolicy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING
		}
	}
	if previewEnabled(spec.PreviewPolicy) && s.exe.Previews() == nil {
		return nil, usertext.With(fmt.Errorf("Preview module is not configured"), "Previews are not configured on this server. Start the scan without previews.")
	}
	if previewEnabled(spec.PreviewPolicy) {
		if err := s.exe.Previews().CheckGeneration(ctx); err != nil {
			return nil, err
		}
	}
	// Keep selection validation and Job publication within the identity admission boundary.
	config := &Config{ID: 1, Spec: spec}
	if len(config.Spec.Selections) > 0 {
		if err := s.exe.Lib().FreezeSelections(ctx, config.Spec.Selections); err != nil {
			return nil, err
		}
	}
	if err := s.exe.Lib().ValidateOriginalSelections(ctx, config.Spec.Selections); err != nil {
		return nil, err
	}
	if previewEnabled(spec.PreviewPolicy) {
		previewSettings, err := freezePreviewSettings(ctx, s.exe)
		if err != nil {
			return nil, err
		}
		config.PreviewJobSettings = previewSettings
	}

	// The complete typed bundle exists before asynchronous indexing starts or Create returns.
	job, err := s.exe.CreateJob(ctx, entity.JobKind_JOB_KIND_SCAN, req.Priority, func(db *gorm.DB) error {
		if err := prepareSchema(db); err != nil {
			return err
		}
		return db.Create(config).Error
	})
	if err != nil {
		return nil, err
	}
	return &entity.CreateScanJobResponse{Job: job.ToEntity()}, nil
}

func (s *service) GetProgress(ctx context.Context, req *entity.GetScanJobProgressRequest) (*entity.GetScanJobProgressResponse, error) {
	// Validate the request before locking its typed runner.
	if req == nil {
		return nil, fmt.Errorf("Scan progress request is missing")
	}

	// Read a consistent typed snapshot while excluding deletion and a new attempt.
	reply := &entity.GetScanJobProgressResponse{}
	err := s.useRunner(ctx, req.Id, func(r *runner) error {
		// The work path maintains the manifest's result counters; a request only reads them.
		r.lock.Lock()
		results, err := r.lockedResults(ctx)
		if err != nil {
			r.lock.Unlock()
			return err
		}
		changes, findings := results.changes, results.findings
		reply.AddedCount, reply.ChangedCount = changes[entity.ScanChange_SCAN_CHANGE_ADDED], changes[entity.ScanChange_SCAN_CHANGE_CHANGED]
		reply.RemovedCount, reply.UnchangedCount = changes[entity.ScanChange_SCAN_CHANGE_REMOVED], changes[entity.ScanChange_SCAN_CHANGE_UNCHANGED]
		reply.ProcessedBytes = results.bytes
		reply.MatchedCount, reply.DamagedCount = findings[entity.ScanFinding_SCAN_FINDING_MATCH], findings[entity.ScanFinding_SCAN_FINDING_MISMATCH]
		reply.MissingCount, reply.UnreadableCount = findings[entity.ScanFinding_SCAN_FINDING_MISSING], findings[entity.ScanFinding_SCAN_FINDING_UNREADABLE]
		reply.UnverifiableCount = findings[entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE]
		reply.MovedCount = changes[entity.ScanChange_SCAN_CHANGE_MOVED]
		unread, unreached := results.unread, results.unreached
		// Preview outcomes are the attempt's own, like its speed: a content's assets are the
		// store's answer, so the manifest holds only the entries whose Preview failed and why.
		reply.PreviewsReadyCount, reply.PreviewsSkippedCount, reply.PreviewsFailedCount = r.previewOutcomes.ready, r.previewOutcomes.skipped, results.previewFailures
		r.lock.Unlock()

		// A Media Scan reports the medium it identified, the record its result was applied to.
		var config Config
		if err := r.db.WithContext(ctx).Select("id", "spec", "media").First(&config, 1).Error; err != nil {
			return err
		}
		if media := config.Media; media != nil {
			reply.MediaKind, reply.MediaId, reply.MediaIdentity = media.Profile.MediaKind(), media.MediaId, media.Identity
			reply.Series = media.Series
			// Before the comparison every entry is still without a change; once the Scan applied its
			// result, those left are what its read did not reach.
			var record executor.JobRecord
			if err := r.db.WithContext(ctx).Select("id", "checkpoint").First(&record, 1).Error; err != nil {
				return err
			}
			if record.Checkpoint == entity.JobStatus_JOB_STATUS_COMPLETED {
				reply.UnreadCount, reply.Incomplete = unread, unreached > 0 || parityUnreached(&config)
			}
		}

		// Combine phase-local progress with the shared latest-attempt duration.
		progress, err := r.progressSnapshot(ctx)
		if err != nil {
			return err
		}
		reply.Progress = progress
		if err := s.exe.ApplyAttemptProgress(ctx, req.Id, reply.Progress); err != nil {
			return err
		}

		return nil
	})
	return reply, err
}

// parityUnreached reports parity shards that the read should have checked and did not. KNOWN_ONLY reads no
// content, theirs included.
func parityUnreached(config *Config) bool {
	return config.Media.GetSeries().GetUnreadParityShardCount() > 0 &&
		config.Spec.GetSignaturePolicy() != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY
}

func (s *service) ListEntries(ctx context.Context, req *entity.ListScanJobEntriesRequest) (*entity.ListScanJobEntriesResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("Scan entries request is missing")
	}
	page, err := executor.NewJobResultPage(req.Limit, req.Cursor, req.Order, req.Offset, req.IncludeTotal)
	if err != nil {
		return nil, err
	}
	after, hasCursor, err := executor.JobResultCursorID(page.Cursor)
	if err != nil {
		return nil, err
	}
	reply := &entity.ListScanJobEntriesResponse{}
	err = s.useRunner(ctx, req.Id, func(r *runner) error {
		// The total spans the complete manifest, independent of this page position.
		if page.IncludeTotal {
			var total int64
			if err := r.db.WithContext(ctx).Model(&Entry{}).Count(&total).Error; err != nil {
				return err
			}
			reply.TotalEntryCount = proto.Int64(total)
		}
		query := r.db.WithContext(ctx)
		if hasCursor {
			query = query.Where("id "+page.Comparison()+" ?", after)
		}
		var entries []*Entry
		if err := query.Order("id " + page.Direction()).Limit(page.SentinelLimit()).Offset(int(page.Offset)).Find(&entries).Error; err != nil {
			return err
		}
		reply.HasMore = len(entries) > page.Limit
		if reply.HasMore {
			entries = entries[:page.Limit]
		}
		for _, entry := range entries {
			reply.Entries = append(reply.Entries, entry.ToEntity())
		}
		return r.describePreviews(ctx, reply.Entries)
	})
	return reply, err
}

// describePreviews states each returned row's Preview outcome without storing one. A recorded
// failure is the Job's own finding; otherwise the content store answers whether assets exist, and
// a requested Preview that has none was skipped. Only the returned page is asked, so the cost
// follows what is displayed rather than the size of the manifest.
func (r *runner) describePreviews(ctx context.Context, entries []*entity.ScanEntry) error {
	if len(entries) == 0 {
		return nil
	}
	var config Config
	if err := r.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return err
	}
	if !previewEnabled(config.Spec.GetPreviewPolicy()) {
		for _, entry := range entries {
			entry.Preview = entity.ScanPreviewOutcome_SCAN_PREVIEW_OUTCOME_NOT_REQUESTED
		}
		return nil
	}
	for _, entry := range entries {
		if entry.PreviewError != "" {
			entry.Preview = entity.ScanPreviewOutcome_SCAN_PREVIEW_OUTCOME_FAILED
			continue
		}
		entry.Preview = entity.ScanPreviewOutcome_SCAN_PREVIEW_OUTCOME_SKIPPED
		if len(signatureHash(entry.Signature)) != 32 {
			continue
		}
		exists, err := r.exe.Previews().Exists(entry.Signature)
		if err != nil {
			return err
		}
		if exists {
			entry.Preview = entity.ScanPreviewOutcome_SCAN_PREVIEW_OUTCOME_READY
		}
	}
	return nil
}

func (s *service) useRunner(ctx context.Context, id int64, use func(*runner) error) error {
	return executor.UseJobRunner(ctx, s.exe, id, entity.JobKind_JOB_KIND_SCAN, use)
}
