package demo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	restorejob "github.com/samuelncui/yatm/internal/executor/restore"
	scanjob "github.com/samuelncui/yatm/internal/executor/scan"
)

func seedRecoveryAndIntegrity(ctx context.Context, exe *executor.Executor, volume *seededVolume, locationID, versionID int64) error {
	// An existing identical output exercises the ordinary Restore adoption/publication workflow.
	data, err := os.ReadFile(filepath.Join(volume.root, "featured/research/query-examples.txt"))
	if err != nil {
		return err
	}
	output := filepath.Join(exe.Paths().Target, "Recovered sample", "Research", "query-examples.txt")
	if err := os.MkdirAll(filepath.Dir(output), defaultPerm); err != nil {
		return err
	}
	if err := os.WriteFile(output, data, 0644); err != nil {
		return err
	}
	job, err := restorejob.Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{versionID},
		Destination: &entity.RestoreDestination{LocationId: locationID, Path: "Recovered sample"}})
	if err != nil {
		return fmt.Errorf("create Demo adopted Restore failed, %w", err)
	}
	if err := waitForStatus(ctx, exe, job.ID, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
		return err
	}

	// External drift leaves recoverable history intact and gives a Media Scan real negative findings.
	// Other bytes behind an unchanged size and mtime are damage the Scan records directly; a removed
	// copy, like the edits mutateVolumeForScan made, is a pending difference the user resolves.
	if err := damageKeepingStat(filepath.Join(volume.root, "featured/photos/location-notes.txt")); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(volume.root, "featured/documents/vendor-contract.txt")); err != nil {
		return err
	}
	check, err := scanjob.Create(ctx, exe, &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{
		Target:          &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: volume.device},
		SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ,
	}})
	if err != nil {
		return fmt.Errorf("create Demo integrity check failed, %w", err)
	}
	return waitForStatus(ctx, exe, check.Job.Id, entity.JobStatus_JOB_STATUS_COMPLETED)
}

// damageKeepingStat overwrites part of a file with zero bytes and restores its mtime, so its size
// and mtime still match its record while its content does not.
func damageKeepingStat(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	copy(data[len(data)/2:], "\x00\x00\x00\x00")
	if err := os.WriteFile(path, data, info.Mode()); err != nil {
		return err
	}
	return os.Chtimes(path, info.ModTime(), info.ModTime())
}
