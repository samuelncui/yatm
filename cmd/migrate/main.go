package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/samuelncui/yatm/internal/buildinfo"
	"github.com/samuelncui/yatm/internal/config"
	legacy "github.com/samuelncui/yatm/internal/migrate/legacy"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	gormlogger "gorm.io/gorm/logger"
)

var (
	configPath     = flag.String("config", "./config.yaml", "config file path")
	phase          = flag.String("phase", "prepare", "schema, preflight, quiesce, frontend-check, config-plan, config-check, config-apply, prepare, commit, validate, abort, or cleanup")
	planFile       = flag.String("plan-file", "", "private reviewed configuration plan for config-plan, config-check and config-apply")
	confirm        = flag.Bool("confirm", false, "confirm a destructive commit, abort, or cleanup phase")
	serviceStopped = flag.Bool("service-stopped", false, "confirm the YATM service is already stopped during preflight")
	servicePID     = flag.Int("service-pid", 0, "systemd MainPID expected at the local upgrade endpoint")
	freshInstall   = flag.Bool("fresh-install", false, "inspect new-installation configuration without opening service resources")
	installRoot    = flag.String("install-root", "", "validate complete automatic-upgrade backup coverage under this directory")
	backupRoot     = flag.String("backup-root", "", "complete legacy installation backup for validate and cleanup")
	reportFile     = flag.String("report-file", "", "retain the Prepare or validation report at this independent path")
	jsonOutput     = flag.Bool("json", false, "print the preflight report as JSON")
	showVersion    = flag.Bool("version", false, "print the local program version and exit")
)

func main() {
	// Load the offline migration configuration and database.
	flag.Parse()
	if *showVersion {
		if err := buildinfo.Write(os.Stdout, "yatm-migrate"); err != nil {
			log.Fatal(err)
		}
		return
	}
	// Operators watch this output during an upgrade; query errors are already returned and reported.
	gormlogger.Default = gormlogger.Default.LogMode(gormlogger.Silent)
	if *phase == "commit" || *phase == "abort" || *phase == "cleanup" || *phase == "quiesce" || *phase == "config-apply" {
		requireConfirmation()
	}
	// A new installation starts from the current layout; an upgrade reads the installed one as config-apply
	// will write it.
	load := loadConfiguration
	if *freshInstall {
		load = config.Load
	}
	conf, err := load(*configPath)
	if err != nil {
		log.Fatal(usertext.Describe(err))
	}
	if *phase == "config-plan" || *phase == "config-check" || *phase == "config-apply" {
		if err := runConfigurationPhase(context.Background(), *phase, conf, *configPath, *planFile, *serviceStopped); err != nil {
			log.Fatal(usertext.Describe(err))
		}
		return
	}
	if *freshInstall {
		if *phase != "preflight" || *installRoot == "" {
			log.Fatal("-fresh-install requires -phase preflight and -install-root")
		}
		report, err := inspectFreshInstallation(conf, *installRoot)
		if report != nil {
			if encodeErr := json.NewEncoder(os.Stdout).Encode(report); encodeErr != nil {
				log.Fatal(encodeErr)
			}
		}
		if err != nil {
			log.Fatal(usertext.Describe(err))
		}
		return
	}
	if *phase == "frontend-check" {
		if err := checkFrontend(context.Background(), conf, "./frontend"); err != nil {
			log.Fatal(usertext.Describe(err))
		}
		return
	}
	if *installRoot != "" && conf.Database.Dialect != "sqlite" {
		log.Fatal(usertext.Describe(usertext.With(errors.New("automatic upgrade requires a complete local SQLite installation; use the manual migration guide"), "The automatic upgrade works only with SQLite. Follow the manual migration guide.")))
	}
	db, err := openMigrationDB(conf, *phase == "schema" || *phase == "preflight" || *phase == "quiesce" || *phase == "validate")
	if err != nil {
		log.Fatal(usertext.Describe(err))
	}
	if db != nil {
		defer resource.CloseDB(db)
	}

	// Run exactly one requested migration phase.
	switch *phase {
	case "schema":
		schema, err := installedSchema(db)
		if err != nil {
			log.Fatal(usertext.Describe(err))
		}
		fmt.Println(schema)
	case "preflight":
		report, err := inspectInstallation(
			context.Background(), db, conf, *configPath, *installRoot, *serviceStopped, *servicePID,
		)
		if report != nil {
			encoder := json.NewEncoder(os.Stdout)
			if !*jsonOutput {
				encoder.SetIndent("", "  ")
			}
			if encodeErr := encoder.Encode(report); encodeErr != nil {
				log.Fatal(encodeErr)
			}
		}
		if err != nil {
			log.Fatal(usertext.Describe(err))
		}
	case "quiesce":
		if _, err := inspectInstallation(
			context.Background(), db, conf, *configPath, *installRoot, *serviceStopped, *servicePID,
		); err != nil {
			log.Fatal(usertext.Describe(err))
		}
		schema, _ := installedSchema(db)
		if schema == legacy.SchemaCurrent && !*serviceStopped {
			ids, err := quiesceService(context.Background(), conf.Listen, *servicePID)
			if err != nil {
				log.Fatal(usertext.Describe(err))
			}
			if len(ids) != 0 {
				log.Fatal(usertext.Describe(usertext.With(fmt.Errorf("running Jobs must finish before upgrade, ids=%v", ids), "Jobs are running. Wait until they end, then start the upgrade again.")))
			}
		}
	case "prepare":
		indexRoot := legacy.LegacyLTFSIndexRoot(conf.Scripts.Tape.Mount, ".")
		report, err := legacy.PrepareWithLTFSIndex(context.Background(), db, conf.Paths.Work, indexRoot, conf.Paths.Target)
		if writeErr := writePhaseReport(report, *reportFile); writeErr != nil {
			log.Fatal(writeErr)
		}
		if err != nil {
			log.Fatal(usertext.Describe(err))
		}
	case "commit":
		if err := legacy.Commit(context.Background(), db, conf.Paths.Work); err != nil {
			log.Fatal(usertext.Describe(err))
		}
	case "validate", "cleanup":
		backup, err := migrationBackup(*installRoot, *backupRoot, *configPath)
		if err != nil {
			log.Fatal(usertext.Describe(err))
		}
		switch *phase {
		case "validate":
			report, err := legacy.Validate(context.Background(), db, conf.Paths.Work, backup)
			if writeErr := writePhaseReport(report, *reportFile); writeErr != nil {
				log.Fatal(writeErr)
			}
			if err != nil {
				log.Fatal(usertext.Describe(err))
			}
		case "cleanup":
			if err := legacy.Cleanup(context.Background(), db, conf.Paths.Work, backup); err != nil {
				log.Fatal(usertext.Describe(err))
			}
		}
	case "abort":
		if err := legacy.Abort(db, conf.Paths.Work); err != nil {
			log.Fatal(usertext.Describe(err))
		}
	default:
		log.Fatalf("unknown migration phase %q", *phase)
	}
}

func writePhaseReport(report *legacy.Report, filename string) error {
	// Publish the phase result even when the operation failed or the operator later aborts.
	if report == nil {
		return nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if _, err := fmt.Println(string(data)); err != nil {
		return err
	}

	// A retained report is separate from the migrator's disposable active-state marker.
	if filename == "" {
		return nil
	}
	return os.WriteFile(filename, append(data, '\n'), 0o600)
}

func requireConfirmation() {
	if !*confirm {
		log.Fatalf("phase %q requires --confirm", *phase)
	}
}
