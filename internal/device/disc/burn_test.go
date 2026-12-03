package disc

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBurnUUIDMatchesLinuxISOUUID(t *testing.T) {
	// xorriso writes the digits as the volume times in GMT; libblkid shows them with dashes.
	at := time.Date(2026, 11, 23, 16, 15, 42, 79_000_000, time.FixedZone("CST", 8*3600))
	digits, uuid := BurnUUID(at)
	require.Equal(t, "2026112308154207", digits)
	require.Equal(t, "2026-11-23-08-15-42-07", uuid)
}

func TestWritePathListEscapesTheNamesOfAwkwardFiles(t *testing.T) {
	var out strings.Builder
	require.NoError(t, WritePathList(&out, []PathListEntry{
		{DiscPath: "dir/a b.txt", Source: "/src/a b.txt"},
		{DiscPath: "名前/日本語.txt", Source: "/源/日本語.txt"},
		{DiscPath: "new\nline", Source: "/src/new\nline"},
		{DiscPath: "tab\there\rcr", Source: "/src/tab\there\rcr"},
		{DiscPath: `back\slash\n`, Source: `/src/back\slash\n`},
		{DiscPath: `quote"s'`, Source: `/src/quote"s'`},
	}))
	require.Equal(t, "dir/a b.txt\t/src/a b.txt\n"+
		"名前/日本語.txt\t/源/日本語.txt\n"+
		`new\nline`+"\t"+`/src/new\nline`+"\n"+
		`tab\there\rcr`+"\t"+`/src/tab\there\rcr`+"\n"+
		`back\\slash\\n`+"\t"+`/src/back\\slash\\n`+"\n"+
		`quote"s'`+"\t"+`/src/quote"s'`+"\n", out.String())
	require.Equal(t, 6, strings.Count(out.String(), "\n"), "a record never spans lines")
}
