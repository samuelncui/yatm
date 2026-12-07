package apis

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime/debug"

	"github.com/gin-gonic/gin"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/sirupsen/logrus"
)

func (api *API) Uploader() *gin.Engine {
	// Apply one recovery boundary to all file-transfer endpoints.
	r := gin.New()
	r.Use(gin.Logger())
	r.Use(func(ctx *gin.Context) {
		// Keep transport aborts outside the ordinary JSON error response boundary.
		defer func() {
			err := recover()
			if err == nil {
				return
			}
			if err == http.ErrAbortHandler {
				panic(err)
			}

			// Retain the existing diagnostic context for unexpected handler failures.
			method := ctx.Request.Method
			path := ctx.Request.URL.Path
			status := 500
			remoteAddr := ctx.Request.RemoteAddr
			clientIP := ctx.ClientIP()
			var e error
			switch v := err.(type) {
			case error:
				e = v
			default:
				e = fmt.Errorf("%v", v)
			}
			logrus.WithContext(ctx).
				WithError(e).WithField("stack", string(debug.Stack())).
				Errorf(
					"panic recover: method= %s path= %s status= %d remote_addr= %s client_ip= %s",
					method, path, status, remoteAddr, clientIP,
				)

			// A started response cannot be replaced by a JSON error body.
			if ctx.Writer.Written() {
				panic(http.ErrAbortHandler)
			}
			ctx.Header("Content-Disposition", "")
			ctx.Header("Content-Type", "")
			ctx.AbortWithStatusJSON(status, gin.H{"reason": e.Error()})
		}()

		// Run every file-transfer handler through this recovery boundary.
		ctx.Next()
	})

	// Register the health endpoint separately from Library data transfer.
	r.GET("/ping", func(ctx *gin.Context) {
		ctx.JSON(http.StatusOK, gin.H{"result": "pong"})
	})
	upgrade := r.Group("/_upgrade")
	upgrade.Use(func(ctx *gin.Context) {
		host, _, err := net.SplitHostPort(ctx.Request.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() || ctx.GetHeader("X-Forwarded-For") != "" {
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
		ctx.Next()
	})
	upgrade.GET("/status", func(ctx *gin.Context) {
		ctx.JSON(http.StatusOK, gin.H{"process_id": os.Getpid(), "running_job_ids": api.exe.RunningJobIDs()})
	})
	upgrade.POST("/quiesce", func(ctx *gin.Context) {
		ids, ready := api.exe.TryQuiesce()
		if !ready {
			ctx.JSON(http.StatusConflict, gin.H{"process_id": os.Getpid(), "running_job_ids": ids})
			return
		}
		ctx.JSON(http.StatusOK, gin.H{"process_id": os.Getpid(), "running_job_ids": ids})
	})

	// Stream complete Library snapshots directly between the database and HTTP clients.
	r.GET("/library/_export", func(ctx *gin.Context) {
		// Keep streaming on every HTTP version; JSONL's end record identifies a complete snapshot.
		ctx.Header("Content-Type", library.JSONLContentType)
		ctx.Header("Content-Disposition", `attachment; filename="library.jsonl"`)
		if err := api.lib.Export(ctx, ctx.Writer, []entity.LibraryEntityType{
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA,
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE,
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION,
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION,
		}); err != nil {
			logrus.WithContext(ctx).WithError(err).Error("export library failed")
			if ctx.Writer.Written() {
				panic(http.ErrAbortHandler)
			}
			ctx.Header("Content-Disposition", "")
			ctx.Header("Content-Type", "")
			ctx.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"reason": err.Error()})
		}
	})
	r.POST("/library/_import", func(ctx *gin.Context) {
		// A dry run validates the snapshot in a disposable staging Catalog without the writer. The
		// import runs on the request's context, which the gin context does not carry, so its one
		// transaction stops and rolls back with its caller.
		dryRun := ctx.Query("dryrun") == "true"
		defer ctx.Request.Body.Close()
		if err := api.lib.Import(ctx.Request.Context(), ctx.Request.Body, dryRun); err != nil && !errors.Is(err, library.ErrImportDryRun) {
			logrus.WithContext(ctx).WithError(err).Error("import library failed")
			ctx.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"reason": err.Error()})
			return
		}

		ctx.JSON(http.StatusOK, gin.H{"result": "ok", "dryrun": dryRun})
	})

	r.GET("/preview", api.servePreview)

	return r
}
