package disc

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"time"
)

// BurnUUID returns the 16 digits xorriso's -volume_date uuid takes and the filesystem UUID Linux reports
// for them, which the burn script receives as MEDIA_IDENTITY. The digits are the UTC time to the
// hundredth of a second.
func BurnUUID(t time.Time) (digits, uuid string) {
	t = t.UTC()
	centiseconds := t.Nanosecond() / int(10*time.Millisecond)
	digits = fmt.Sprintf("%s%02d", t.Format("20060102150405"), centiseconds)
	uuid = fmt.Sprintf("%s-%02d", t.Format("2006-01-02-15-04-05"), centiseconds)
	return digits, uuid
}

// PathListEntry is one file of a burn: the path it takes on the disc and the file on disk the burn
// reads its bytes from.
type PathListEntry struct {
	DiscPath string
	Source   string
}

// WritePathList writes the file list `scripts.disc.burn` reads. A line is one entry: the path on the
// disc, a tab and the path of the source file. In both paths a backslash is written `\\`, a newline
// `\n`, a carriage return `\r` and a tab `\t`; every other byte stands for itself, so a name with
// spaces or non-ASCII characters needs no escaping and a record never spans lines.
func WritePathList(w io.Writer, entries []PathListEntry) error {
	escape := strings.NewReplacer("\\", `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	buffered := bufio.NewWriter(w)
	for _, entry := range entries {
		if _, err := buffered.WriteString(escape.Replace(entry.DiscPath) + "\t" + escape.Replace(entry.Source) + "\n"); err != nil {
			return err
		}
	}
	return buffered.Flush()
}
