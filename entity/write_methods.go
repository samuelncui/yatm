package entity

// WriteMethods are the RPCs that change persistent state. The server runs an accepted write to
// completion even when its caller disconnects, and the CLI waits for one unless its timeout is set.
// Every other RPC is a read and stops with its caller.
var WriteMethods = map[string]bool{
	ArchiveJobService_Create_FullMethodName:        true,
	ArchiveJobService_WriteMedia_FullMethodName:    true,
	CalibrationJobService_Create_FullMethodName:    true,
	FilesService_ImportPositions_FullMethodName:    true,
	FilesService_KeepIdentical_FullMethodName:      true,
	FilesService_MergeIdentical_FullMethodName:     true,
	FilesService_Mkdir_FullMethodName:              true,
	FilesService_Move_FullMethodName:               true,
	FilesService_Copy_FullMethodName:               true,
	FilesService_RelocateOriginal_FullMethodName:   true,
	FilesService_Remove_FullMethodName:             true,
	FilesService_RemoveVersion_FullMethodName:      true,
	FilesService_UpdateMetadata_FullMethodName:     true,
	JobService_Cancel_FullMethodName:               true,
	JobService_Delete_FullMethodName:               true,
	LibraryService_Trim_FullMethodName:             true,
	LocationService_Create_FullMethodName:          true,
	LocationService_Delete_FullMethodName:          true,
	LocationService_Update_FullMethodName:          true,
	MediaService_CreateSeries_FullMethodName:       true,
	MediaService_Delete_FullMethodName:             true,
	MediaService_DeleteSeries_FullMethodName:       true,
	MediaService_Rename_FullMethodName:             true,
	MediaService_ResolveDifferences_FullMethodName: true,
	RestoreJobService_Create_FullMethodName:        true,
	RestoreJobService_RestoreMedia_FullMethodName:  true,
	ScanJobService_Create_FullMethodName:           true,
	SettingsService_Update_FullMethodName:          true,
}
