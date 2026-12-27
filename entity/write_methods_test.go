package entity

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// readMethods are the RPCs that change no persistent state. A FindIdentical result and its Close
// are disposable process state.
var readMethods = map[string]bool{
	ArchiveJobService_Estimate_FullMethodName:            true,
	ArchiveJobService_GetCreation_FullMethodName:         true,
	ArchiveJobService_GetProgress_FullMethodName:         true,
	ArchiveJobService_ListFiles_FullMethodName:           true,
	CalibrationJobService_GetProgress_FullMethodName:     true,
	FilesService_CloseIdenticalResult_FullMethodName:     true,
	FilesService_FindIdentical_FullMethodName:            true,
	FilesService_Get_FullMethodName:                      true,
	FilesService_GetVersion_FullMethodName:               true,
	FilesService_List_FullMethodName:                     true,
	FilesService_ListCopies_FullMethodName:               true,
	FilesService_ListDuplicates_FullMethodName:           true,
	FilesService_ListIdenticalRows_FullMethodName:        true,
	FilesService_ListVersions_FullMethodName:             true,
	FilesService_LookupIdenticalPositions_FullMethodName: true,
	FilesService_Measure_FullMethodName:                  true,
	FilesService_Search_FullMethodName:                   true,
	JobService_Get_FullMethodName:                        true,
	JobService_List_FullMethodName:                       true,
	JobService_ListLogLines_FullMethodName:               true,
	LibraryService_ListTags_FullMethodName:               true,
	LocationService_BrowsePaths_FullMethodName:           true,
	LocationService_Get_FullMethodName:                   true,
	LocationService_GetAccess_FullMethodName:             true,
	LocationService_List_FullMethodName:                  true,
	MediaService_Inspect_FullMethodName:                  true,
	MediaService_InspectDevice_FullMethodName:            true,
	MediaService_InspectSeries_FullMethodName:            true,
	MediaService_List_FullMethodName:                     true,
	MediaService_ListDevices_FullMethodName:              true,
	MediaService_ListPositions_FullMethodName:            true,
	MediaService_ListSeries_FullMethodName:               true,
	MediaService_ListTapeWrites_FullMethodName:           true,
	PreviewService_Get_FullMethodName:                    true,
	PreviewService_GetCapabilities_FullMethodName:        true,
	RestoreJobService_Estimate_FullMethodName:            true,
	RestoreJobService_GetCreation_FullMethodName:         true,
	RestoreJobService_GetProgress_FullMethodName:         true,
	RestoreJobService_ListFiles_FullMethodName:           true,
	RestoreJobService_ListMedia_FullMethodName:           true,
	ScanJobService_GetCreation_FullMethodName:            true,
	ScanJobService_GetProgress_FullMethodName:            true,
	ScanJobService_ListEntries_FullMethodName:            true,
	SettingsService_Get_FullMethodName:                   true,
}

// TestEveryMethodIsClassified keeps a new RPC from shipping without deciding whether its caller's
// disconnect may stop it.
func TestEveryMethodIsClassified(t *testing.T) {
	seen := map[string]bool{}
	protoregistry.GlobalFiles.RangeFilesByPackage("yatm.v1", func(file protoreflect.FileDescriptor) bool {
		services := file.Services()
		for i := range services.Len() {
			service := services.Get(i)
			methods := service.Methods()
			for j := range methods.Len() {
				name := fmt.Sprintf("/%s/%s", service.FullName(), methods.Get(j).Name())
				seen[name] = true
				if WriteMethods[name] == readMethods[name] {
					t.Errorf("method %s must be in exactly one of WriteMethods and readMethods", name)
				}
			}
		}
		return true
	})
	for name := range WriteMethods {
		if !seen[name] {
			t.Errorf("WriteMethods names an unknown method %s", name)
		}
	}
	for name := range readMethods {
		if !seen[name] {
			t.Errorf("readMethods names an unknown method %s", name)
		}
	}
}
