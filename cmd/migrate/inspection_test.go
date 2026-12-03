package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/buildinfo"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

func TestReadOnlyInspectionDoesNotCreateOrWriteDatabase(t *testing.T) {
	dir := t.TempDir()
	conf := &config.Config{}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(dir, "catalog.db")
	db, err := openMigrationDB(conf, true)
	require.NoError(t, err)
	require.Nil(t, db)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)

	writable, err := resource.OpenSQLite(conf.Database.DSN)
	require.NoError(t, err)
	require.NoError(t, writable.Exec("CREATE TABLE original (id INTEGER)").Error)
	sqlDB, err := writable.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	before, err := os.ReadFile(conf.Database.DSN)
	require.NoError(t, err)
	sidecars := make(map[string][]byte)
	for _, suffix := range []string{"-wal", "-shm"} {
		data, readErr := os.ReadFile(conf.Database.DSN + suffix)
		if readErr == nil {
			sidecars[suffix] = data
		} else {
			require.ErrorIs(t, readErr, os.ErrNotExist)
		}
	}
	db, err = openMigrationDB(conf, true)
	require.NoError(t, err)
	require.Error(t, db.Exec("INSERT INTO original VALUES (1)").Error)
	sqlDB, err = db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	after, err := os.ReadFile(conf.Database.DSN)
	require.NoError(t, err)
	require.Equal(t, before, after)
	for _, suffix := range []string{"-wal", "-shm"} {
		data, readErr := os.ReadFile(conf.Database.DSN + suffix)
		if expected, existed := sidecars[suffix]; existed {
			require.NoError(t, readErr)
			require.Equal(t, expected, data)
		} else {
			require.ErrorIs(t, readErr, os.ErrNotExist, "read-only inspection must not create SQLite sidecars")
		}
	}
}

func TestInspectionRequiresCompleteCurrentBundles(t *testing.T) {
	// A current catalog with missing bundles must be recovered, not admitted as a resumable upgrade.
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "catalog.db"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, dataformat.MarkCatalog(db))
	require.NoError(t, db.Exec(`CREATE TABLE jobs (
		id INTEGER PRIMARY KEY,
		created_at_ns INTEGER NOT NULL DEFAULT 0,
		updated_at_ns INTEGER NOT NULL DEFAULT 0,
		deleted_at_ns INTEGER NOT NULL DEFAULT 0
	)`).Error)
	require.NoError(t, db.Exec("INSERT INTO jobs (id) VALUES (1)").Error)

	// Every normal inspection enforces the complete current storage contract.
	conf := &config.Config{Listen: ":8080"}
	conf.Paths.Work = t.TempDir()
	_, err = inspectInstallation(context.Background(), db, conf, "", "", true, 0)
	require.ErrorIs(t, err, dataformat.ErrBundleMissing)
}

func TestInspectionRequiresCompleteBackupScope(t *testing.T) {
	// Contained deployment resources fit in the complete installation archive.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	conf.Preview.Root = filepath.Join(root, "previews")
	report, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:8080", report.ServerURL)
	require.NotEmpty(t, report.BackupPaths)

	// An external work root requires a coordinated manual backup.
	conf.Paths.Work = t.TempDir()
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "complete backup")

	// Required resources cannot live in the subtree intentionally excluded from backups.
	conf.Paths.Work = filepath.Join(root, ".backup", "jobs")
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "complete backup")
}

func TestBackupScopeRejectsExternalSymlink(t *testing.T) {
	// Links retain their names in tar, but cannot stand in for required external contents.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, "jobs")))
	_, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "external or unresolved link")
}

func TestBackupScopeRejectsAbsoluteInternalSymlinkWithoutWrites(t *testing.T) {
	// An absolute link works in the installation but still points there after backup extraction.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	require.NoError(t, os.Mkdir(filepath.Join(root, "storage"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "storage", "keep"), []byte("original"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(root, "storage"), filepath.Join(root, "jobs")))

	// Read-only preflight must reject this before a backup or any migration work is created.
	_, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "absolute link")
	require.NoFileExists(t, conf.Database.DSN)
	require.NoDirExists(t, filepath.Join(root, ".backup"))
	data, err := os.ReadFile(filepath.Join(root, "jobs", "keep"))
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
}

func TestBackupScopeAcceptsRelativeContainedSymlinkChain(t *testing.T) {
	// Relative links remain inside the installation when its complete archive is relocated.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = filepath.Join(root, "jobs")
	require.NoError(t, os.Mkdir(filepath.Join(root, "storage"), 0o700))
	require.NoError(t, os.Symlink("storage", filepath.Join(root, "current")))
	require.NoError(t, os.Symlink("current", conf.Paths.Work))

	// Previously retained backups remain outside active-resource inspection.
	require.NoError(t, os.Mkdir(filepath.Join(root, ".backup"), 0o700))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, ".backup", "old-link")))
	_, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)

	// A relative link into an excluded backup is not contained in the new archive.
	require.NoError(t, os.Symlink(".backup", filepath.Join(root, "excluded")))
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "excluded backup directory")
}

func TestBackupScopeExcludesOnlyBackupDirectory(t *testing.T) {
	// Previously retained backups do not enter active-resource checks or recursive backups.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	upgrades := filepath.Join(root, ".backup")
	require.NoError(t, os.Mkdir(upgrades, 0o700))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(upgrades, "old-link")))
	_, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)

	// Any other hidden directory is part of the full archive and is checked normally.
	old := filepath.Join(root, ".hidden")
	require.NoError(t, os.Mkdir(old, 0o700))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(old, "external")))
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "external or unresolved link")
	require.NoError(t, os.Remove(filepath.Join(old, "external")))

	// Original content mixed into the active installation needs explicit operator classification.
	conf.Paths.Source = filepath.Join(root, "originals")
	require.NoError(t, os.Mkdir(conf.Paths.Source, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(conf.Paths.Source, "important.txt"), []byte("keep"), 0o600))
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "business files are mixed")
}

func TestFreshInspectionChecksBackupDirectoryWithoutWrites(t *testing.T) {
	// Read-only inspection accepts a real backup directory, never a link or ordinary file.
	for _, kind := range []string{"directory", "file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			// Construct the reserved path without invoking installer mutations.
			root := t.TempDir()
			upgrades := filepath.Join(root, ".backup")
			switch kind {
			case "symlink":
				require.NoError(t, os.Symlink(t.TempDir(), upgrades))
			case "file":
				require.NoError(t, os.WriteFile(upgrades, []byte("keep"), 0600))
			default:
				require.NoError(t, os.Mkdir(upgrades, 0o700))
			}
			conf := &config.Config{Listen: ":9092"}
			conf.Database.Dialect = "sqlite"
			conf.Database.DSN = filepath.Join(root, "tapes.db")
			conf.Paths.Work = root

			// Read-only inspection neither creates a catalog nor repairs ownership metadata.
			_, err := inspectFreshInstallation(conf, root)
			if kind == "directory" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "reserved backup directory")
			}
			require.NoFileExists(t, conf.Database.DSN)
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Len(t, entries, 1)
		})
	}
}

func TestBackupScopeLeavesPreviewRootOutOfTheArchive(t *testing.T) {
	// Previews are regenerable; the installer excludes a contained root and accepts an external one.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	require.NoError(t, os.Mkdir(filepath.Join(root, "previews"), 0o700))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, "previews", "external-asset")))
	report, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.Equal(t, "previews", report.PreviewRoot)
	require.NoError(t, os.Remove(filepath.Join(root, "previews", "external-asset")))

	// An external Preview root, directly or through a contained link, needs no exclusion.
	external := t.TempDir()
	conf.Preview.Root = external
	report, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.Empty(t, report.PreviewRoot)
	require.NoError(t, os.Symlink(external, filepath.Join(root, "linked-previews")))
	conf.Preview.Root = "linked-previews"
	report, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.Empty(t, report.PreviewRoot)

	// Excluding the root itself or a required resource would leave the backup incomplete.
	conf.Preview.Root = "."
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "separate directory")
	conf.Preview.Root = "data"
	conf.Database.DSN = filepath.Join(root, "data", "catalog.db")
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "inside the Preview root")
}

func TestInspectionFlagsUnmodifiedLegacyTapeScripts(t *testing.T) {
	// Byte-identical v0.1.x templates hide failures; edited scripts remain the operator's to review.
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080", TapeDevices: []string{"/dev/nst0"}}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	conf.Scripts.Encrypt = filepath.Join(root, "encrypt")
	conf.Scripts.ReadInfo = filepath.Join(root, "readinfo")
	legacyEncrypt := "#!/usr/bin/env bash\nset -ex;\n\nmt -f ${DEVICE} load\nsleep 5\n\nfor i in {1..60}; do\n" +
		"    stenc -f ${DEVICE} -e on -k ${KEY_FILE} -kd ${TAPE_BARCODE} -a 1 --ckod && break || sleep 5;\ndone\n\nsleep 3\n"
	legacyReadInfo := "#!/usr/bin/env bash\nset -ex;\n\nmt -f ${DEVICE} load\n" +
		"BARCODE=`./yatm-lto-info -f ${DEVICE} | grep 'Barcode' | awk '{print $3}'`\n" +
		"echo \"{\\\"barcode\\\": \\\"$BARCODE\\\"}\" > $OUT\nsleep 3\n"
	require.NoError(t, os.WriteFile(conf.Scripts.Encrypt, []byte(legacyEncrypt), 0o700))
	require.NoError(t, os.WriteFile(conf.Scripts.ReadInfo, []byte(legacyReadInfo), 0o700))
	_, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "unmodified v0.1.x template")

	// A fixed encrypt script passes; the legacy readinfo is reported for replacement after upgrade.
	require.NoError(t, os.WriteFile(conf.Scripts.Encrypt, []byte(legacyEncrypt+"exit 1\n"), 0o700))
	report, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.Contains(t, strings.Join(report.Warnings, "\n"), "readinfo script")

	// Volume-only installations never run Tape scripts.
	conf.TapeDevices = nil
	require.NoError(t, os.WriteFile(conf.Scripts.Encrypt, []byte(legacyEncrypt), 0o700))
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
}

func TestMigrationGuideLinksTheBuildCommit(t *testing.T) {
	// A candidate's guide exists at its commit even before a release tag does.
	commit := buildinfo.Commit
	t.Cleanup(func() { buildinfo.Commit = commit })
	buildinfo.Commit = "unknown"
	require.Equal(t, "docs/operations/migration.md#tape-script-adaptation", migrationGuide("tape-script-adaptation"))
	buildinfo.Commit = "44402cfd571b3d554662860c25d3501d6decd608"
	require.Equal(t, "https://github.com/samuelncui/yatm/blob/44402cfd571b3d554662860c25d3501d6decd608/docs/operations/migration.md#tape-script-adaptation",
		migrationGuide("tape-script-adaptation"))
}

func TestWithinRootIsLexicallyLocal(t *testing.T) {
	// The root itself and dot-prefixed children are contained; parents and prefix-sharing siblings are not.
	root := filepath.Join(string(filepath.Separator), "srv", "yatm")
	for path, want := range map[string]bool{
		root: true, filepath.Join(root, "..child"): true, filepath.Join(root, "a", "b"): true,
		filepath.Dir(root): false, root + "x": false, filepath.Join(root, "..", "other"): false,
	} {
		require.Equal(t, want, withinRoot(root, path), path)
	}
}

func TestInspectionReportsDiscScriptsOnlyWithDiscDevices(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	conf.Scripts.DiscMount = filepath.Join(root, "disc_mount")
	conf.Scripts.DiscUmount = filepath.Join(root, "disc_umount")
	conf.Scripts.DiscInfo = filepath.Join(root, "disc_info")
	conf.Scripts.DiscBurn = filepath.Join(root, "disc_burn")

	// Without Disc devices the scripts are neither reported nor required.
	report, err := inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.NotContains(t, report.Scripts, conf.Scripts.DiscMount)

	conf.DiscDevices = []string{"/dev/sr0"}
	_, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.ErrorContains(t, err, "configured script must be an executable file")

	require.NoError(t, os.WriteFile(conf.Scripts.DiscMount, []byte("#!/bin/sh\n"), 0o700))
	require.NoError(t, os.WriteFile(conf.Scripts.DiscUmount, []byte("#!/bin/sh\n"), 0o700))
	require.NoError(t, os.WriteFile(conf.Scripts.DiscInfo, []byte("#!/bin/sh\n"), 0o700))
	require.NoError(t, os.WriteFile(conf.Scripts.DiscBurn, []byte("#!/bin/sh\n"), 0o700))
	report, err = inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	require.NoError(t, err)
	require.Equal(t, []string{conf.Scripts.DiscMount, conf.Scripts.DiscUmount, conf.Scripts.DiscInfo, conf.Scripts.DiscBurn}, report.Scripts[len(report.Scripts)-4:])
}

func TestInspectionRequiresVolumeScriptsOnlyWithGroups(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	conf := &config.Config{Listen: ":8080"}
	conf.Database.Dialect = "sqlite"
	conf.Database.DSN = filepath.Join(root, "catalog.db")
	conf.Paths.Work = root
	conf.Scripts.VolumeInfo = filepath.Join(root, "volume_info")
	inspect := func() (*installationReport, error) {
		return inspectInstallation(context.Background(), nil, conf, filepath.Join(root, "config.yaml"), root, true, 0)
	}

	// Without a group the scripts are neither reported nor required.
	report, err := inspect()
	require.NoError(t, err)
	require.NotContains(t, report.Scripts, conf.Scripts.VolumeInfo)

	// With a group, volume_info and the group's scripts must be executable; an unset format is skipped.
	conf.Scripts.VolumeGroups = []config.VolumeGroup{{Name: "ext4", Mount: filepath.Join(root, "volume_mount"), Umount: filepath.Join(root, "volume_umount")}}
	_, err = inspect()
	require.ErrorContains(t, err, "configured script must be an executable file")
	for _, name := range []string{"volume_info", "volume_mount"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\n"), 0o700))
	}
	_, err = inspect()
	require.ErrorContains(t, err, "volume_umount")
	require.NoError(t, os.WriteFile(filepath.Join(root, "volume_umount"), []byte("#!/bin/sh\n"), 0o700))
	report, err = inspect()
	require.NoError(t, err)
	require.Equal(t, []string{conf.Scripts.VolumeInfo, conf.Scripts.VolumeGroups[0].Mount, conf.Scripts.VolumeGroups[0].Umount}, report.Scripts[len(report.Scripts)-3:])

	// A format script is required once named.
	conf.Scripts.VolumeGroups[0].Format = filepath.Join(root, "volume_format")
	_, err = inspect()
	require.ErrorContains(t, err, "volume_format")
}
