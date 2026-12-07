package library

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestFileListRejectsOtherOperationCursors(t *testing.T) {
	// Equal bound text must not let another operation's cursor act as a directory continuation.
	_, l := newTestLibrary(t)
	for _, kind := range []byte{tagCursorKind, identicalMemberCursorKind} {
		cursor := encodePageCursor(kind, "0/1", "61", 0)
		_, err := l.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, false, "", cursor, 1)
		require.Error(t, err, "cursor kind %d", kind)
	}
}

func TestPageCursorRejectionsAreInvalidPages(t *testing.T) {
	// Every reason to refuse a cursor is the caller's to correct; the cursor's own request reads it.
	valid := encodePageCursor(tagCursorKind, "prefix", "tag", 7)
	raw, err := base64.RawURLEncoding.DecodeString(valid)
	require.NoError(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	for name, test := range map[string]struct {
		cursor string
		kind   byte
		input  string
	}{
		"too long":          {strings.Repeat("A", maxPageCursorSize+1), tagCursorKind, "prefix"},
		"not base64":        {"!", tagCursorKind, "prefix"},
		"truncated":         {encode(raw[:pageCursorPrefix-1]), tagCursorKind, "prefix"},
		"other version":     {encode(append([]byte{pageCursorVersion + 1}, raw[1:]...)), tagCursorKind, "prefix"},
		"another operation": {valid, fileListCursorKind, "prefix"},
		"another query":     {valid, tagCursorKind, "other"},
		"invalid UTF-8 key": {encode(append(raw[:pageCursorPrefix:pageCursorPrefix], 0xff)), tagCursorKind, "prefix"},
	} {
		_, _, _, err := decodePageCursor(test.cursor, test.kind, test.input)
		require.ErrorIs(t, err, ErrInvalidPage, name)
	}
	key, id, present, err := decodePageCursor(valid, tagCursorKind, "prefix")
	require.NoError(t, err)
	require.Equal(t, []any{"tag", int64(7), true}, []any{key, id, present})
}
