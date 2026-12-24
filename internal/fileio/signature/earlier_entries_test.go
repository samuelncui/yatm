package signature

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The fixture holds attribute values as ACP wrote them: plain and encoded are what ACP v0.3.0 put on
// a copy it wrote as is and through an encoder, and legacy is the fixed 56-byte layout of earlier
// releases. Entries already on Volumes and LTFS Tapes must still read as fresh.
func TestEntriesWrittenByEarlierReleasesReadAsFresh(t *testing.T) {
	requireSupport(t)
	data, err := os.ReadFile(filepath.Join("testdata", "earlier_entries.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		MtimeNS int64  `json:"mtime_ns"`
		Xattr   string `json:"xattr"`
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}

	plain := sha256.Sum256([]byte("YATM signature fixture content\n"))
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			// Recreate the file the entry describes and put the recorded attribute value on it.
			path := filepath.Join(t.TempDir(), "file.bin")
			if err := os.WriteFile(path, []byte(fixture.Content), 0o644); err != nil {
				t.Fatal(err)
			}
			at := time.Unix(0, fixture.MtimeNS)
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
			value, err := hex.DecodeString(fixture.Xattr)
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err := writeXattr(file, value); err != nil {
				t.Fatal(err)
			}

			entry, status, err := Read(path)
			if err != nil || status != Fresh || entry.Size != int64(len(fixture.Content)) || entry.MtimeNS != fixture.MtimeNS {
				t.Fatalf("Read = %#v, %v, %v; want a fresh entry of the file", entry, status, err)
			}
			want := plain
			if fixture.Name == "encoded" {
				want = sha256.Sum256([]byte(fixture.Content))
				if entry.Decoded == nil || entry.Decoded.Encoding != "zstd" || entry.Decoded.Size != 31 ||
					string(entry.Decoded.SHA256) != string(plain[:]) {
					t.Fatalf("decoded description = %#v", entry.Decoded)
				}
			} else if entry.Decoded != nil {
				t.Fatalf("a copy stored as is has a decoded description %#v", entry.Decoded)
			}
			if string(entry.SHA256) != string(want[:]) {
				t.Fatalf("SHA256 = %x, want %x", entry.SHA256, want)
			}
		})
	}
}
