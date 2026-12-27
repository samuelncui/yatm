package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/samuelncui/yatm/internal/buildinfo"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/executor"
	legacy "github.com/samuelncui/yatm/internal/migrate/legacy"
	"github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

type installationReport struct {
	Schema          legacy.Schema      `json:"schema"`
	ServerURL       string             `json:"server_url"`
	BackupPaths     []string           `json:"backup_paths"`
	PreviewRoot     string             `json:"preview_root,omitempty"`
	Scripts         []configuredScript `json:"scripts"`
	Warnings        []string           `json:"warnings"`
	MigrationReport string             `json:"migration_report"`
}

// configuredScript is one configured adapter script: the Media kind and role it serves (the installer
// compares it with the bundled template of that kind) and its configured path.
type configuredScript struct {
	Kind string `json:"kind"`
	Role string `json:"role"`
	Path string `json:"path"`
}

func installedSchema(db *gorm.DB) (legacy.Schema, error) {
	if db == nil {
		return legacy.SchemaEmpty, nil
	}
	return legacy.DetectSchema(db)
}

func inspectFreshInstallation(conf *config.Config, root string) (*installationReport, error) {
	// Resolve the future installation paths without opening or creating service resources.
	report := &installationReport{Schema: legacy.SchemaEmpty, BackupPaths: []string{}, Scripts: []configuredScript{}, Warnings: []string{}}
	root, err := filepath.Abs(root)
	if err != nil {
		return report, err
	}
	if err := inspectUpgradeDirectory(filepath.Join(root, ".backup")); err != nil {
		return report, err
	}
	if conf.Paths.Source != "" || conf.Paths.Target != "" || len(conf.Preview.Generators) != 0 {
		return report, usertext.With(errors.New("fresh installation requires current configuration; review the release configuration template"), "A new installation needs the current config.yaml layout. Start from templates/config.example.yaml.")
	}
	if conf.Database.Dialect != "sqlite" {
		return report, usertext.With(fmt.Errorf("automatic installation requires SQLite"), "The automatic installation works only with SQLite. Install manually to use PostgreSQL.")
	}
	dbPath, _, err := sqliteFileAt(conf.Database.DSN, root)
	if err != nil {
		return report, err
	}
	if _, err := os.Lstat(dbPath); !errors.Is(err, fs.ErrNotExist) {
		return report, usertext.With(fmt.Errorf("new installation database must not already exist: %s", dbPath), "A database is already there. Upgrade that installation, or select an empty installation directory.")
	}
	work := conf.Paths.Work
	if !filepath.IsAbs(work) {
		work = filepath.Join(root, work)
	}
	for _, path := range []string{dbPath, work} {
		if !withinRoot(root, path) || withinRoot(filepath.Join(root, ".backup"), path) {
			return report, usertext.With(fmt.Errorf("new installation resource must fit inside the installation root: %s", path), "%q is outside the installation directory. Correct database.dsn or paths.work in config.yaml.", path)
		}
	}

	// Report the endpoint and manual device configuration separately from service readiness.
	report.ServerURL, err = localServerURL(conf.Listen)
	if err != nil {
		return report, err
	}
	report.MigrationReport = filepath.Join(work, "migration-report.json")
	if len(conf.TapeDevices) > 0 || len(conf.DiscDevices) > 0 {
		report.Warnings = append(report.Warnings, "Review configured devices and scripts before first use. Installation does not execute device scripts or validate physical readiness.")
	}
	return report, nil
}

func sqliteFile(dsn string) (string, url.Values, error) {
	return sqliteFileAt(dsn, ".")
}

func sqliteFileAt(dsn, root string) (string, url.Values, error) {
	// Inspection supports persistent SQLite files, never transient or remote stores.
	if dsn == "" || dsn == ":memory:" {
		return "", nil, usertext.With(errors.New("migration requires a persistent SQLite file"), "The value of database.dsn must name a SQLite file on disk. Correct it, or migrate manually.")
	}
	path, query, _ := strings.Cut(dsn, "?")
	if strings.HasPrefix(path, "file:") {
		path = strings.TrimPrefix(path, "file:")
		if strings.HasPrefix(path, "//") {
			return "", nil, errors.New("SQLite authority URLs require manual migration")
		}
		var err error
		path, err = url.PathUnescape(path)
		if err != nil {
			return "", nil, errors.New("invalid SQLite file URI")
		}
	}
	values, err := url.ParseQuery(query)
	if err != nil || path == "" || values.Get("mode") == "memory" {
		return "", nil, usertext.With(errors.New("migration requires a persistent SQLite file"), "The value of database.dsn must name a SQLite file on disk. Correct it, or migrate manually.")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	abs, err := filepath.Abs(path)
	return abs, values, err
}

func openMigrationDB(conf *config.Config, readOnly bool) (*gorm.DB, error) {
	// A read-only open must not create a missing database or accept an in-memory DSN.
	if conf.Database.Dialect != "sqlite" {
		return nil, errors.New("migration supports only a SQLite Catalog")
	}
	path, values, err := sqliteFile(conf.Database.DSN)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		if readOnly && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("migration database is unavailable: %w", err)
	}
	if !readOnly {
		return resource.NewDBConn("sqlite", conf.Database.DSN)
	}

	// mode=ro is understood by both supported SQLite drivers and preserves WAL visibility.
	values.Set("mode", "ro")
	values.Del("immutable")
	values.Del("_journal_mode")
	values.Del("_pragma")
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: values.Encode()}).String()
	return resource.NewDBConn("sqlite", dsn)
}

func inspectInstallation(
	ctx context.Context,
	db *gorm.DB,
	conf *config.Config,
	configPath, root string,
	stopped bool,
	servicePID int,
) (*installationReport, error) {
	// Report version and access information without changing service admission.
	report := &installationReport{BackupPaths: []string{}, Scripts: []configuredScript{}, Warnings: []string{}}
	report.MigrationReport, _ = filepath.Abs(filepath.Join(conf.Paths.Work, "migration-report.json"))
	var err error
	report.Schema, err = installedSchema(db)
	if err != nil {
		return report, err
	}
	report.ServerURL, err = localServerURL(conf.Listen)
	if err != nil {
		return report, err
	}
	if report.Schema == legacy.SchemaCurrent {
		if err := dataformat.CheckBundles(db, conf.Paths.Work); err != nil {
			return report, err
		}
	}
	if err := preflight(ctx, db, conf.Listen, stopped, servicePID); err != nil {
		return report, err
	}

	// Automatic replacement is limited to installations with one complete local backup.
	if root != "" {
		if err := inspectBackupScope(conf, configPath, root, report); err != nil {
			return report, err
		}
		if db != nil && db.Migrator().HasTable("locations") {
			var after int64
			for {
				var rows []struct {
					ID       int64
					RootPath string
				}
				if err := db.WithContext(ctx).Table("locations").Select("id", "root_path").
					Where("id > ?", after).Order("id").Limit(256).Find(&rows).Error; err != nil {
					return report, err
				}
				if len(rows) == 0 {
					break
				}
				for _, row := range rows {
					if err := inspectBusinessPath(root, row.RootPath); err != nil {
						return report, err
					}
					after = row.ID
				}
			}
		}
	}
	if len(conf.TapeDevices) > 0 {
		report.Warnings = append(report.Warnings,
			"Tape scripts must store current and final LTFS indexes under WORK_DIR (also passed as TAPE_DIR); unmount must finish device release before returning. No Tape script was executed by this check.")
	}
	return report, nil
}

func inspectBackupScope(conf *config.Config, configPath, root string, report *installationReport) error {
	// main admits only SQLite installations to automatic upgrade.
	dbPath, _, err := sqliteFile(conf.Database.DSN)
	if err != nil {
		return err
	}
	tape, disc, volume := conf.Scripts.Tape, conf.Scripts.Disc, conf.Scripts.Volume
	paths := []string{configPath, dbPath, conf.Paths.Work, legacy.LegacyLTFSIndexRoot(tape.Mount, ".")}
	// Tape and Disc scripts are always kept and read for earlier input names; Volume scripts matter only
	// with a Script group. A script must be executable once a device of its kind is configured.
	scripts := []configuredScript{
		{"tape", "encrypt", tape.Encrypt}, {"tape", "format", tape.Format}, {"tape", "mount", tape.Mount},
		{"tape", "umount", tape.Umount}, {"tape", "info", tape.Info},
	}
	scripts = append(scripts, configuredScript{"disc", "mount", disc.Mount}, configuredScript{"disc", "umount", disc.Umount},
		configuredScript{"disc", "info", disc.Info}, configuredScript{"disc", "burn", disc.Burn})
	if len(volume.Groups) > 0 {
		scripts = append(scripts, configuredScript{"volume", "info", volume.Info})
		for _, group := range volume.Groups {
			scripts = append(scripts, configuredScript{"volume", "mount", group.Mount}, configuredScript{"volume", "umount", group.Umount},
				configuredScript{"volume", "format", group.Format})
		}
	}
	// A path shared by roles of different kinds is checked and reported once per kind.
	type reportedScript struct{ kind, path string }
	reported := make(map[reportedScript]bool)
	for _, script := range scripts {
		if script.Path == "" || reported[reportedScript{script.Kind, script.Path}] {
			continue
		}
		reported[reportedScript{script.Kind, script.Path}] = true
		report.Scripts = append(report.Scripts, script)
		paths = append(paths, script.Path)
		if script.Kind == "tape" && len(conf.TapeDevices) == 0 || script.Kind == "disc" && len(conf.DiscDevices) == 0 {
			continue
		}
		info, err := os.Stat(script.Path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return usertext.With(fmt.Errorf("configured script must be an executable file: %s", script.Path), "The script %q is missing or not executable. Correct its path or its permissions.", script.Path)
		}
	}
	if len(conf.TapeDevices) > 0 {
		if err := inspectLegacyScripts(conf, report); err != nil {
			return err
		}
	}
	if err := inspectRemovedScriptInputs(report); err != nil {
		return err
	}

	// Resolve existing ancestors as well as missing future directories without creating them.
	canonicalRoot, err := executor.CanonicalConfiguredPath(root)
	if err != nil {
		return err
	}
	for _, business := range []string{conf.Paths.Source, conf.Paths.Target} {
		if err := inspectBusinessPath(canonicalRoot, business); err != nil {
			return err
		}
	}
	for _, path := range paths {
		canonical, err := executor.CanonicalConfiguredPath(path)
		if err != nil {
			return err
		}
		if !withinRoot(canonicalRoot, canonical) || withinRoot(filepath.Join(canonicalRoot, ".backup"), canonical) {
			return usertext.With(fmt.Errorf("complete backup does not include required resource %s; use the manual upgrade guide", path), "%q is outside the automatic backup of the installation. Follow the manual upgrade guide.", path)
		}
		report.BackupPaths = append(report.BackupPaths, canonical)
	}

	// Previews are regenerable derivatives; an installation backup leaves them in place.
	previewRoot, err := executor.CanonicalConfiguredPath(preview.ResolveRoot(conf.Preview.Root, conf.Paths.Work))
	if err != nil {
		return err
	}
	if withinRoot(previewRoot, canonicalRoot) || withinRoot(filepath.Join(canonicalRoot, ".backup"), previewRoot) {
		return usertext.With(fmt.Errorf("Preview root must be a separate directory outside .backup: %s", previewRoot), "The Preview directory overlaps files that the backup needs. Set preview.root to a separate directory.")
	}
	for _, path := range report.BackupPaths {
		if withinRoot(previewRoot, path) {
			return usertext.With(fmt.Errorf("required resource %s is inside the Preview root, which backups exclude", path), "The Preview directory overlaps files that the backup needs. Set preview.root to a separate directory.")
		}
	}
	if withinRoot(canonicalRoot, previewRoot) {
		report.PreviewRoot, err = filepath.Rel(canonicalRoot, previewRoot)
		if err != nil {
			return err
		}
	}

	// Archives preserve links, not their external contents; reject incomplete backup layouts.
	return filepath.WalkDir(canonicalRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == filepath.Join(canonicalRoot, ".backup") {
			if err := inspectUpgradeDirectory(path); err != nil {
				return err
			}
			return filepath.SkipDir
		}
		if report.PreviewRoot != "" && path == previewRoot && entry.IsDir() {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSocket != 0 {
			return usertext.With(fmt.Errorf("installation contains a socket that cannot be archived: %s", path), "The automatic backup cannot keep a link or socket in the installation. Upgrade manually.")
		}
		if entry.Type()&os.ModeSymlink == 0 {
			return nil
		}
		target, err := executor.CanonicalConfiguredPath(path)
		if err == nil && target == previewRoot {
			return nil
		}
		if err != nil || !withinRoot(canonicalRoot, target) {
			return usertext.With(fmt.Errorf("installation contains an external or unresolved link %s; use a complete manual backup", path), "The automatic backup cannot keep a link or socket in the installation. Upgrade manually.")
		}
		if withinRoot(filepath.Join(canonicalRoot, ".backup"), target) {
			return usertext.With(fmt.Errorf("installation link %s points into the excluded backup directory; use a complete manual backup", path), "The automatic backup cannot keep a link or socket in the installation. Upgrade manually.")
		}
		link, err := os.Readlink(path)
		if err != nil {
			return fmt.Errorf("read installation link %s failed, %w", path, err)
		}
		if filepath.IsAbs(link) {
			return usertext.With(fmt.Errorf("installation contains an absolute link %s that cannot relocate with its backup; use a complete manual backup", path), "The automatic backup cannot keep a link or socket in the installation. Upgrade manually.")
		}
		return nil
	})
}

// Unmodified v0.1.x templates hide failures: encrypt exits 0 after every stenc attempt fails,
// and readinfo reports an empty barcode when the probe fails.
var (
	legacyEncryptTemplates = map[string]bool{
		"df4a78a905fa52fbb41e63f51c99ffc40d5a336f13cd44e4ef38c58fe4493838": true, // v0.1.0-v0.1.7
		"4614df3ae2b6f0d1d1ad62bcc42306440f16f1a16a81e4e380aa1d3b1c31d1b6": true, // v0.1.8-v0.1.21
	}
	legacyReadInfoTemplates = map[string]bool{
		"269b3d66e515a0ccb91b6d178ad107d880a669dd398bf962cc00eb8e95996817": true, // v0.1.0-v0.1.7
		"0c87d122cf0978cab3cfd4f7e1df039bcc6f1909141b8a5a07e52ff44010e9f4": true, // v0.1.8-v0.1.21
	}
)

func inspectLegacyScripts(conf *config.Config, report *installationReport) error {
	// Encryption must be fixed before upgrade; the readinfo template needs v1 lto-info, so it follows the upgrade.
	tape := conf.Scripts.Tape
	if tape.Encrypt != "" {
		sum, err := fileSHA256(tape.Encrypt)
		if err != nil {
			return err
		}
		if legacyEncryptTemplates[sum] {
			err := fmt.Errorf("configured encrypt script %s is the unmodified v0.1.x template, which exits successfully when every stenc attempt fails; "+
				"make it exit nonzero as shown in %s, then rerun", tape.Encrypt, migrationGuide("tape-script-adaptation"))
			return usertext.With(err, "The encrypt script is the old v0.1.x version, which hides failures. Change it as Details shows.")
		}
	}
	if tape.Info == "" {
		return nil
	}
	sum, err := fileSHA256(tape.Info)
	if err != nil {
		return err
	}
	if legacyReadInfoTemplates[sum] {
		report.Warnings = append(report.Warnings, fmt.Sprintf("after upgrading, replace the configured readinfo script %s with templates/scripts/tape/info before the first Tape Job; "+
			"it is the unmodified v0.1.x template, which reports an empty barcode when the probe fails (%s)", tape.Info, migrationGuide("tape-script-adaptation")))
	}
	return nil
}

// removedScriptInputs are the pre-stable Disc and Volume input names no script receives any more, each
// with the name that replaced it.
var removedScriptInputs = []struct {
	name, replacement, note string
}{
	{"DISC_FS", "MEDIA_FORMAT", ""},
	{"VOLUME_FS", "MEDIA_FORMAT", ""},
	{"VOLUME_LABEL", "MEDIA_NAME", ""},
	{"VOLUME_ID", "MEDIA_NAME", ""},
	{"VOLUME_UUID", "MEDIA_IDENTITY", " (the UUID with its dashes, such as 2024-03-04-05-06-07-08; remove them where xorriso takes 16 digits, as templates/scripts/disc/burn does)"},
}

var removedScriptInput = regexp.MustCompile(`\b(?:DISC_FS|VOLUME_FS|VOLUME_LABEL|VOLUME_ID|VOLUME_UUID)\b`)

// inspectRemovedScriptInputs names each configured Disc or Volume script that still reads a removed input
// and the variable to rename; Tape scripts keep their v0.1.x names.
func inspectRemovedScriptInputs(report *installationReport) error {
	for _, script := range report.Scripts {
		if script.Kind == "tape" {
			continue
		}
		data, err := os.ReadFile(script.Path)
		if errors.Is(err, fs.ErrNotExist) {
			// A script of a kind without devices need not exist; one with devices failed its check already.
			continue
		}
		if err != nil {
			return err
		}
		found := make(map[string]bool)
		for _, name := range removedScriptInput.FindAllString(string(data), -1) {
			found[name] = true
		}
		var renames []string
		for _, input := range removedScriptInputs {
			if found[input.name] {
				renames = append(renames, fmt.Sprintf("%s to %s%s", input.name, input.replacement, input.note))
			}
		}
		if len(renames) > 0 {
			report.Warnings = append(report.Warnings, fmt.Sprintf("configured %s script %s reads input names this release no longer passes; before its first use, rename %s (%s)",
				strings.ToUpper(script.Kind[:1])+script.Kind[1:], script.Path, strings.Join(renames, ", "), operationsGuide("upgrade", "disc-and-volume-script-inputs")))
		}
	}
	return nil
}

// migrationGuide links the v0.1.x upgrade guide of this build's commit.
func migrationGuide(anchor string) string { return operationsGuide("migration", anchor) }

// operationsGuide links an operations guide of this build's commit, which also covers unreleased
// candidates; the installed copy does not exist yet during preflight.
func operationsGuide(name, anchor string) string {
	path := "docs/operations/" + name + ".md#" + anchor
	if buildinfo.Commit == "unknown" {
		return path
	}
	return "https://github.com/samuelncui/yatm/blob/" + buildinfo.Commit + "/" + path
}

func fileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func inspectUpgradeDirectory(path string) error {
	// Backups are excluded from recursive archiving, but cannot redirect outside the installation.
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("reserved backup directory is not a directory: %s", path)
	}
	return nil
}

func inspectBusinessPath(root, path string) error {
	// Registered originals and restore output remain outside software replacement.
	if path == "" {
		return nil
	}
	canonicalRoot, err := executor.CanonicalConfiguredPath(root)
	if err != nil {
		return err
	}
	canonical, err := executor.CanonicalConfiguredPath(path)
	if err != nil {
		return err
	}
	if !withinRoot(canonicalRoot, canonical) {
		return nil
	}
	entries, err := os.ReadDir(canonical)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || len(entries) > 0 {
		return usertext.With(fmt.Errorf("business files are mixed into the installation at %s; use a reviewed manual backup and upgrade", path), "The installation directory contains your own files in %q. Move them out, or upgrade manually.", path)
	}
	return nil
}

func withinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}
