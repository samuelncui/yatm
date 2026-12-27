// Package server runs the YATM service: the catalog, the Executor, the control interface and the
// release frontend behind one listener. Both yatm-httpd and the Demo serve through it.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/samuelncui/yatm/internal/device"
	_ "github.com/samuelncui/yatm/internal/executor/archive"
	_ "github.com/samuelncui/yatm/internal/executor/calibration"
	_ "github.com/samuelncui/yatm/internal/executor/restore"
	_ "github.com/samuelncui/yatm/internal/executor/scan"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/recovery"
	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

// Options selects what differs between the commands that serve.
type Options struct {
	// Frontend is the directory holding index.html and assets/; empty takes ./frontend.
	Frontend string

	// DiskProvider replaces the machine's Hard disks; the Demo offers made-up ones.
	DiskProvider disk.Provider
}

// Run serves the configured service until the process receives a shutdown signal.
func Run(conf *config.Config, options Options) {
	frontend := options.Frontend
	if frontend == "" {
		frontend = "./frontend"
	}
	if conf.DebugListen != "" {
		go tools.Wrap(context.Background(), func() { tools.NewDebugServer(conf.DebugListen) })
	}

	// Reject unsupported catalog and Job formats before any automatic schema writes.
	catalog, err := resource.OpenCatalog(conf.Database.Dialect, conf.Database.DSN, func(db *gorm.DB) error {
		return dataformat.CheckAdmission(db, conf.Paths.Work)
	})
	if err != nil {
		panic(usertext.Describe(err))
	}
	defer func() {
		if err := catalog.Close(); err != nil {
			log.Printf("close Catalog failed: %v", err)
		}
	}()

	// Initialize the validated catalog and server-owned Settings defaults.
	appSettings := settingspkg.NewWithCatalog(catalog.Write, catalog.Read, preview.SettingsDefinition())
	lib := library.NewWithCatalog(catalog.Write, catalog.Read, appSettings.LibraryReader)
	// Configure one disposable root and keep age-based cleanup within the service lifetime.
	if err := lib.PrepareTemporary(conf.Paths.Work); err != nil {
		panic(usertext.Describe(err))
	}
	stopTemporaryCleanup, err := resource.StartTemporaryCleanup(tools.ShutdownContext, conf.Paths.Work, func(err error) {
		logrus.WithError(err).Warn("clean stale temporary files failed")
	})
	if err != nil {
		panic(usertext.Describe(err))
	}
	defer stopTemporaryCleanup()
	if err := lib.AutoMigrate(); err != nil {
		panic(usertext.Describe(err))
	}
	if err := appSettings.AutoMigrate(); err != nil {
		panic(usertext.Describe(err))
	}

	previews, err := preview.NewWithSettings(context.Background(), conf.Preview.Root, conf.Paths.Work, appSettings.Preview.Current)
	if err != nil {
		panic(usertext.Describe(err))
	}
	exe := executor.NewWithCatalog(catalog.Write, catalog.Read, lib, appSettings, conf.TapeDevices, conf.DiscDevices, executorPaths(conf.Paths), executorScripts(conf.Scripts), previews)
	if options.DiskProvider != nil {
		exe.UseDiskProvider(options.DiskProvider)
	}
	if err := exe.AutoMigrate(); err != nil {
		panic(usertext.Describe(err))
	}
	if err := exe.ReconcileStorage(context.Background()); err != nil {
		panic(usertext.Describe(err))
	}
	if err := exe.ResumeSeries(context.Background()); err != nil {
		panic(usertext.Describe(err))
	}

	// Register typed handlers, recover request panics without terminating the service and map
	// domain errors to gRPC status codes for every service, including Executor-registered Jobs.
	grpcPanicRecoveryHandler := func(p any) (err error) {
		logrus.Errorf("recovered from panic, %v, stack= %s", p, debug.Stack())
		return status.Errorf(codes.Internal, "%s", p)
	}
	s := grpc.NewServer(
		grpc.ChainUnaryInterceptor(
			recovery.UnaryServerInterceptor(recovery.WithRecoveryHandler(grpcPanicRecoveryHandler)),
			apis.UnaryServerInterceptor,
		),
		grpc.ChainStreamInterceptor(
			recovery.StreamServerInterceptor(recovery.WithRecoveryHandler(grpcPanicRecoveryHandler)),
			apis.StreamServerInterceptor,
		),
	)
	api := apis.New(lib, exe, appSettings)
	entity.RegisterJobServiceServer(s, api)
	api.RegisterLocations(s)
	exe.RegisterJobServices(s)

	// Serve the control interface and release frontend from one listener.
	mux := http.NewServeMux()
	grpcWebServer := grpcweb.WrapServer(s, grpcweb.WithOriginFunc(func(origin string) bool { return true }))
	// Keep the leading slash required by the gRPC method path.
	mux.Handle("/services/", http.StripPrefix("/services", grpcWebServer))
	mux.Handle("/files/", http.StripPrefix("/files", api.Uploader()))

	fs := http.FileServer(http.Dir(filepath.Join(frontend, "assets")))
	mux.Handle("/assets/", http.StripPrefix("/assets/", fs))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		indexBuf, err := os.ReadFile(filepath.Join(frontend, "index.html"))
		if err != nil {
			panic(err)
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(bytes.ReplaceAll(indexBuf, []byte("%%API_BASE%%"), []byte(fmt.Sprintf("%s/services", conf.Domain))))
	})

	srv := &http.Server{
		Handler: mux,
		Addr:    conf.Listen,
	}

	// Drain active operations before stopping the HTTP listener.
	shutdownDone := make(chan struct{})
	go func() {
		<-tools.ShutdownContext.Done()
		logrus.Infof("Graceful shutdown, wait for working process")
		start := time.Now()
		tools.Wait()
		logrus.Infof("Graceful shutdown, wait done, duration= %s", time.Since(start))
		if err := srv.Shutdown(context.Background()); err != nil {
			logrus.Errorf("HTTP shutdown failed: %v", err)
		}
		s.GracefulStop()
		close(shutdownDone)
	}()

	// Start the configured listener after initialization has completed.
	log.Printf("http server listening at %v", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		if errors.Is(err, syscall.EADDRINUSE) {
			err = usertext.With(err, "Another program uses the address %q. Stop that program, or change listen in config.yaml.", srv.Addr)
		}
		log.Fatalf("failed to serve: %v", usertext.Describe(err))
	}
	<-shutdownDone
	if err := api.Close(); err != nil {
		log.Printf("close temporary Find results failed: %v", err)
	}
}

// executorPaths maps the configured directories onto the Executor's path settings.
func executorPaths(paths config.Paths) executor.Paths {
	access := make([]executor.AccessRange, len(paths.Access))
	for i, item := range paths.Access {
		access[i] = executor.AccessRange(item)
	}
	if paths.Access == nil {
		access = nil
	}
	return executor.Paths{
		Work: paths.Work, Access: access, Source: paths.Source, Target: paths.Target,
		DataShardScratch: paths.DataShardScratch, ParityShardScratch: paths.ParityShardScratch,
	}
}

// executorScripts maps the configured scripts onto the Executor's script settings.
func executorScripts(scripts config.Scripts) executor.Scripts {
	var groups []device.ScriptGroup
	for _, group := range scripts.Volume.Groups {
		groups = append(groups, device.ScriptGroup(group))
	}
	tape := scripts.Tape
	return executor.Scripts{
		Tapes:     device.TapeScripts{Encrypt: tape.Encrypt, Mkfs: tape.Format, Mount: tape.Mount, Umount: tape.Umount, ReadInfo: tape.Info},
		Discs:     device.DiscScripts(scripts.Disc),
		HardDisks: device.HardDiskScripts{Info: scripts.Volume.Info, Groups: groups},
	}
}
