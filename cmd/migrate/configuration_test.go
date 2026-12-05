package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestConfigurationPlanAppliesAfterLegacyMigrationCreatesEmptySettingsSchema(t *testing.T) {
	// Legacy review has no settings tables; catalog migration does not create preference rows.
	ctx, root := context.Background(), t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Mkdir("source", 0o755))
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	filename := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: ./source\n"), 0o640))
	plan, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.False(t, db.Migrator().HasTable(&library.Location{}))

	// Activating the catalog and creating empty tables must not invalidate user consent.
	require.NoError(t, dataformat.InitializeCatalog(db))
	require.NoError(t, applyConfigurationPlan(ctx, db, filename, plan))
	var locations []*library.Location
	require.NoError(t, db.Find(&locations).Error)
	require.Len(t, locations, 1)
	previewSettings, err := configurationSettings(db).Preview.Current(ctx)
	require.NoError(t, err)
	require.True(t, proto.Equal(plan.Preview, previewSettings))

	// The same conversion is now a no-op, with the reviewed YAML and permissions preserved.
	next, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.False(t, next.Changed)
	actual, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, plan.YAML, string(actual))
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm())
}

func TestConfigurationPlanConvertsLegacyPathsAndPreviewWithoutWriting(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.MkdirAll("source", 0o755))
	require.NoError(t, os.MkdirAll("restore", 0o755))
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	require.NoError(t, library.New(db).AutoMigrate())
	filename := filepath.Join(root, "config.yaml")
	original := "# keep this comment\nunknown: retained\npaths:\n  source: ./source\n  target: ./restore\npreview:\n  generators:\n    - kind: image\n      extensions: [jpg]\n      options:\n        max_width: 240\n        max_height: 200\n        quality: 60\n"
	require.NoError(t, os.WriteFile(filename, []byte(original), 0o640))

	plan, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.True(t, plan.Changed)
	require.True(t, plan.ImportLocations)
	require.NotNil(t, plan.Preview)
	require.EqualValues(t, 240, plan.Preview.Generators[0].GetImage().MaxWidth)
	require.Contains(t, plan.YAML, "# keep this comment")
	require.Contains(t, plan.YAML, "unknown: retained")
	require.NotContains(t, plan.YAML, "source:")
	require.NotContains(t, plan.YAML, "target:")
	require.NotContains(t, plan.YAML, "generators:")
	require.Contains(t, plan.YAML, "access:")
	require.Contains(t, plan.YAML, filepath.Join(root, "source"))
	require.Contains(t, plan.YAML, filepath.Join(root, "restore"))
	unchanged, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, original, string(unchanged), "planning is read-only")
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	require.NoError(t, checkConfigurationPlan(ctx, db, filename, plan))
	require.NoError(t, applyConfigurationPlan(ctx, db, filename, plan))
	updated, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, plan.YAML, string(updated))
	info, err = os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	next, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.False(t, next.Changed)
	previewSettings, err := configurationSettings(db).Preview.Current(ctx)
	require.NoError(t, err)
	require.True(t, proto.Equal(plan.Preview, previewSettings))
}

func TestConfigurationPlanRejectsStaleConfigurationAndSettings(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "source"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "restore"), 0o755))
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, configurationSettings(db).AutoMigrate())
	filename := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: "+filepath.Join(root, "source")+"\n  target: "+filepath.Join(root, "restore")+"\n"), 0o600))
	plan, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filename, []byte("unknown: changed\n"), 0o600))
	require.Error(t, checkConfigurationPlan(ctx, db, filename, plan))

	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: "+filepath.Join(root, "source")+"\n  target: "+filepath.Join(root, "restore")+"\n"), 0o600))
	plan, err = planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	settings, err := configurationSettings(db).Library.Current(ctx)
	require.NoError(t, err)
	settings.IncludeFilesWithoutVersions = false
	_, err = configurationSettings(db).Library.Save(ctx, settings)
	require.NoError(t, err)
	require.Error(t, checkConfigurationPlan(ctx, db, filename, plan))

	// A separately stored Job group participates in the same reviewed state.
	plan, err = planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	job, err := configurationSettings(db).Job.Current(ctx)
	require.NoError(t, err)
	job.Execution.ReadBatch++
	_, err = configurationSettings(db).Job.Save(ctx, job)
	require.NoError(t, err)
	require.Error(t, checkConfigurationPlan(ctx, db, filename, plan))
}

func TestConfigurationPlanRejectsAmbiguousLegacyYAML(t *testing.T) {
	ctx := context.Background()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "catalog.db"))
	require.NoError(t, err)
	require.NoError(t, library.New(db).AutoMigrate())
	filename := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: one\n  source: two\n"), 0o600))
	_, err = planConfiguration(ctx, db, filename)
	require.Error(t, err)
}

func TestConfigurationPlanPreservesExplicitAccessAndSavedPreferences(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	source, target := filepath.Join(root, "source"), filepath.Join(root, "restore")
	require.NoError(t, os.Mkdir(source, 0o755))
	require.NoError(t, os.Mkdir(target, 0o755))
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, configurationSettings(db).AutoMigrate())
	preview, err := configurationSettings(db).Preview.Current(ctx)
	require.NoError(t, err)
	preview.Generators = []*entity.PreviewGeneratorSettings{{Enabled: true, Extensions: []*entity.PreviewExtension{{Name: "jpg", Enabled: true}}, Options: &entity.PreviewGeneratorSettings_Image{Image: &entity.ImagePreviewSettings{MaxWidth: 99, MaxHeight: 99, Format: "png", Quality: 80}}}}
	_, err = configurationSettings(db).Preview.Save(ctx, preview)
	require.NoError(t, err)
	filename := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: "+source+"\n  target: "+target+"\n  access: []\npreview:\n  generators: []\n"), 0o600))

	plan, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.True(t, plan.ImportLocations, "explicit offline conversion imports the remaining legacy paths")
	require.Nil(t, plan.Preview)
	require.Contains(t, plan.YAML, "access: []")
	require.Contains(t, plan.Settings, "Preserve saved Preview preferences.")
	require.NoError(t, applyConfigurationPlan(ctx, db, filename, plan))
	require.False(t, db.Migrator().HasTable("location_migrations"))
	var locations []library.Location
	require.NoError(t, db.Find(&locations).Error)
	require.Len(t, locations, 2)

	// Removing converted YAML keys is the completion marker; later edits do not recreate deleted roots.
	require.NoError(t, db.Delete(&locations[0]).Error)
	next, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.False(t, next.ImportLocations)
	require.False(t, next.Changed)
}

func TestConfigurationPlanTreatsEqualLegacyRootsAsOneLocation(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	var err error
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)
	shared := filepath.Join(root, "shared")
	require.NoError(t, os.Mkdir(shared, 0o755))
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	require.NoError(t, library.New(db).AutoMigrate())
	filename := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: "+shared+"\n  target: "+shared+"\n"), 0o600))
	plan, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.True(t, plan.ImportLocations)
	require.Len(t, plan.Settings, 2, "one Location import plus Preview settings")
	require.Contains(t, plan.Settings[0], "preferred restore target: true")
	require.NoError(t, applyConfigurationPlan(ctx, db, filename, plan))
	var locations []*library.Location
	require.NoError(t, db.Order("id").Find(&locations).Error)
	require.Len(t, locations, 1)
	require.Equal(t, shared, locations[0].RootPath)
	require.True(t, locations[0].RestoreTarget)
}

func TestConfigurationPlanPreservesRegisteredRootAndAccessMeaning(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	var err error
	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)
	source, target := filepath.Join(root, "source"), filepath.Join(root, "restore")
	require.NoError(t, os.Mkdir(source, 0o755))
	require.NoError(t, os.Mkdir(target, 0o755))
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	registered := &library.Location{Name: "Kept name", ExecutorID: "local", RootPath: source, RestoreTarget: false,
		Config: &entity.LocationConfig{Ignore: &entity.IgnoreRules{Format: "gitignore", Text: "private/\n"}}}
	require.NoError(t, lib.CreateLocation(ctx, registered))
	filename := filepath.Join(root, "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("paths:\n  source: "+source+"\n  target: "+target+"\n  access:\n    - root: /already-explicit\n"), 0o600))
	plan, err := planConfiguration(ctx, db, filename)
	require.NoError(t, err)
	require.Contains(t, plan.YAML, "root: /already-explicit")
	require.NoError(t, applyConfigurationPlan(ctx, db, filename, plan))
	kept, err := lib.GetLocation(ctx, registered.ID)
	require.NoError(t, err)
	require.Equal(t, "Kept name", kept.Name)
	require.False(t, kept.RestoreTarget)
	require.Equal(t, "private/\n", kept.Config.GetIgnore().GetText())

	// Null retains the legacy derived-access meaning and is made explicit from both old roots.
	nullFile := filepath.Join(root, "null-access.yaml")
	require.NoError(t, os.WriteFile(nullFile, []byte("paths:\n  source: "+source+"\n  target: "+target+"\n  access: null\n"), 0o600))
	nullPlan, err := planConfiguration(ctx, db, nullFile)
	require.NoError(t, err)
	require.Contains(t, nullPlan.YAML, "root: "+source)
	require.Contains(t, nullPlan.YAML, "root: "+target)
}

// v01Configuration is the v0.1.21 configuration template, with its flat Tape scripts and legacy paths.
const v01Configuration = `# domain used by user interface
domain: http://127.0.0.1:8080
# http service binding
listen: 127.0.0.1:8080
database:
  dialect: sqlite
  dsn: ./tapes.db
tape_devices:
  - /dev/tape/by-id/scsi-HUJ0000000
paths:
  work: ./
  source: ./source
  target: ./restore
# those scripts interact with external software, you may need to change them for your use cases.
scripts:
  # enable hardware encryption on tape driver
  encrypt: ./scripts/encrypt
  # format ltfs on lto tape, may need to be changed for different ltfs software.
  mkfs: ./scripts/mkfs
  # mount ltfs to specified path, may need to be changed for different ltfs software.
  mount: ./scripts/mount
  # umount ltfs path
  umount: ./scripts/umount
  # read tape barcode for restore jobs
  read_info: ./scripts/readinfo
`

// flatV1Configuration is a pre-stable v1 configuration with the flat Disc and Volume keys and no access
// list, which must stay absent.
const flatV1Configuration = `listen: 127.0.0.1:8080
disc_devices: [/dev/sr0]
paths:
  work: ./
scripts:
  encrypt: ./scripts/encrypt
  mkfs: ./scripts/mkfs
  mount: ./scripts/mount.openltfs.local
  umount: ./scripts/umount
  read_info: ./scripts/readinfo
  # optical discs
  disc_mount: ./scripts/disc_mount
  disc_umount: ./scripts/disc_umount
  disc_info: ./scripts/disc_info
  disc_burn: /usr/local/lib/yatm/burn
  volume_info: ./scripts/volume_info
  volume_groups:
    - name: ext4
      types: [HDD, SSD]
      mount: ./scripts/volume_mount
      umount: ./scripts/volume_umount
      format: ./scripts/volume_format
    - name: btrfs-zoned
      types: [HM-SMR]
      mount: ./scripts/volume_mount
      umount: ./scripts/volume_umount
      format: ./scripts/volume_format.btrfs-zoned
`

func TestConfigurationPlanGroupsTheFlatScriptsKeys(t *testing.T) {
	v01 := config.Scripts{Tape: config.TapeScripts{
		Encrypt: "./scripts/encrypt", Format: "./scripts/mkfs", Mount: "./scripts/mount", Umount: "./scripts/umount", Info: "./scripts/readinfo",
	}}
	v1 := config.Scripts{
		Tape: config.TapeScripts{
			Encrypt: "./scripts/encrypt", Format: "./scripts/mkfs", Mount: "./scripts/mount.openltfs.local", Umount: "./scripts/umount", Info: "./scripts/readinfo",
		},
		Disc: config.DiscScripts{Info: "./scripts/disc_info", Mount: "./scripts/disc_mount", Umount: "./scripts/disc_umount", Burn: "/usr/local/lib/yatm/burn"},
		Volume: config.VolumeScripts{Info: "./scripts/volume_info", Groups: []config.VolumeGroup{
			{Name: "ext4", Types: []string{"HDD", "SSD"}, Mount: "./scripts/volume_mount", Umount: "./scripts/volume_umount", Format: "./scripts/volume_format"},
			{Name: "btrfs-zoned", Types: []string{"HM-SMR"}, Mount: "./scripts/volume_mount", Umount: "./scripts/volume_umount", Format: "./scripts/volume_format.btrfs-zoned"},
		}},
	}
	for _, test := range []struct {
		name, original, comment string
		want                    config.Scripts
		access                  int // access roots after the conversion; -1 keeps the absent list
	}{
		// v0.1.x source and target become the access list, as before.
		{name: "v0.1.x", original: v01Configuration, comment: "    # read tape barcode for restore jobs\n    info: ./scripts/readinfo\n", want: v01, access: 2},
		{name: "pre-stable v1", original: flatV1Configuration, comment: "  disc:\n    # optical discs\n    mount: ./scripts/disc_mount\n", want: v1, access: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, root := context.Background(), t.TempDir()
			t.Chdir(root)
			require.NoError(t, os.MkdirAll("source", 0o755))
			require.NoError(t, os.MkdirAll("restore", 0o755))
			db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			filename := filepath.Join(root, "config.yaml")
			require.NoError(t, os.WriteFile(filename, []byte(test.original), 0o640))

			// The service refuses the flat keys; the upgrade reads each at its grouped place.
			_, err = config.Load(filename)
			require.ErrorIs(t, err, config.ErrFlatScripts)
			conf, err := loadConfiguration(filename)
			require.NoError(t, err)
			require.Equal(t, test.want, conf.Scripts)

			// The read-only plan shows the rewrite: every path as configured, with its comments.
			plan, err := planConfiguration(ctx, db, filename)
			require.NoError(t, err)
			require.True(t, plan.Changed)
			require.Contains(t, plan.Diff, "+  tape:\n")
			require.Contains(t, plan.YAML, test.comment)
			grouped, err := config.Parse([]byte(plan.YAML))
			require.NoError(t, err)
			require.Equal(t, test.want, grouped.Scripts)
			if test.access < 0 {
				require.Nil(t, grouped.Paths.Access)
			} else {
				require.Len(t, grouped.Paths.Access, test.access)
			}
			unchanged, err := os.ReadFile(filename)
			require.NoError(t, err)
			require.Equal(t, test.original, string(unchanged), "planning is read-only")

			// config-apply writes the reviewed YAML in place, which the service then loads.
			require.NoError(t, dataformat.InitializeCatalog(db))
			require.NoError(t, applyConfigurationPlan(ctx, db, filename, plan))
			applied, err := config.Load(filename)
			require.NoError(t, err)
			require.Equal(t, test.want, applied.Scripts)
			info, err := os.Stat(filename)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o640), info.Mode().Perm())
			next, err := planConfiguration(ctx, db, filename)
			require.NoError(t, err)
			require.False(t, next.Changed)
		})
	}
}

func TestConfigurationRefusesAFlatKeyBesideItsGroupedKey(t *testing.T) {
	// Keeping one of two different paths would be a guess; the operator chooses.
	filename := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(filename, []byte("scripts:\n  mkfs: ./a\n  tape:\n    format: ./b\n"), 0o600))
	_, err := loadConfiguration(filename)
	require.ErrorContains(t, err, "configuration has both scripts.mkfs and scripts.tape.format; keep one")

	// A flat key joins the kind's mapping when its grouped key is not there yet.
	require.NoError(t, os.WriteFile(filename, []byte("scripts:\n  tape:\n    format: ./b\n  read_info: ./i\n  volume:\n"), 0o600))
	conf, err := loadConfiguration(filename)
	require.NoError(t, err)
	require.Equal(t, config.TapeScripts{Format: "./b", Info: "./i"}, conf.Scripts.Tape)
}
