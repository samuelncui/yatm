package apis_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

// cancelAtEOF ends its request's context once the server has read the whole body, as a caller that
// goes away after its upload does.
type cancelAtEOF struct {
	io.Reader
	cancel context.CancelFunc
}

func (r *cancelAtEOF) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.cancel()
	}
	return n, err
}

func TestLibraryHTTPImportStopsWithItsCaller(t *testing.T) {
	// An empty Library's snapshot replaces every File of the Library that imports it.
	_, empty := newExportLibrary(t)
	export := httptest.NewRecorder()
	apis.New(empty, nil, nil).Uploader().ServeHTTP(export, httptest.NewRequest(http.MethodGet, "/library/_export", nil))
	require.Equal(t, http.StatusOK, export.Code)
	snapshot := export.Body.Bytes()
	db, lib := newExportLibrary(t)
	require.NoError(t, lib.SaveFile(context.Background(), &library.File{Name: "kept"}))
	router := apis.New(lib, nil, nil).Uploader()
	files := func() int64 {
		t.Helper()
		var count int64
		require.NoError(t, db.Model(library.ModelFile).Count(&count).Error)
		return count
	}

	// The import's one transaction ends with the request: a caller gone once the snapshot is read
	// rolls the replacement back, and the Library keeps what it held.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := &cancelAtEOF{Reader: bytes.NewReader(snapshot), cancel: cancel}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/library/_import", body).WithContext(ctx))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Contains(t, response.Body.String(), context.Canceled.Error())
	require.EqualValues(t, 1, files())

	// A caller that stays gets the replacement.
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/library/_import", bytes.NewReader(snapshot)))
	require.Equal(t, http.StatusOK, response.Code)
	require.Zero(t, files())
}
