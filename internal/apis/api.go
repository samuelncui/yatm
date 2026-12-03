package apis

import (
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
)

var (
	_ entity.JobServiceServer = (*API)(nil)
)

type API struct {
	entity.UnimplementedJobServiceServer

	lib              *library.Library
	settings         *settingspkg.Module
	exe              *executor.Executor
	identicalResults identicalResultManager
}

func New(lib *library.Library, exe *executor.Executor, settings *settingspkg.Module) *API {
	return &API{lib: lib, exe: exe, settings: settings, identicalResults: identicalResultManager{sessions: make(map[string]*identicalResult)}}
}
