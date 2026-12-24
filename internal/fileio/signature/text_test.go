package signature

import (
	"math"
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	hash := strings.Repeat("0123456789abcdef", 4)
	known := Entry{Size: 42, MtimeNS: -123456789, SHA256: []byte(strings.Repeat("\x01\x23\x45\x67\x89\xab\xcd\xef", 4))}
	for _, tc := range []struct {
		name  string
		entry Entry
		text  string
	}{
		{"known hash", known, "yatm.signature size=42 mtime_ns=-123456789 sha256=" + hash},
		{"unknown hash", Entry{Size: 0, MtimeNS: 1700000000123456789}, "yatm.signature size=0 mtime_ns=1700000000123456789"},
		{"limits", Entry{Size: math.MaxInt64, MtimeNS: math.MinInt64},
			"yatm.signature size=9223372036854775807 mtime_ns=-9223372036854775808"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := FormatText(tc.entry)
			if err != nil || text != tc.text {
				t.Fatalf("FormatText = %q, %v, want %q", text, err, tc.text)
			}

			// The text and the xattr hold the same entry, and either converts into the other.
			fromText, found, err := ParseText(text)
			if err != nil || !found || !fromText.Equal(tc.entry) {
				t.Fatalf("ParseText = %+v, %t, %v", fromText, found, err)
			}
			stored, err := encode(fromText)
			if err != nil {
				t.Fatal(err)
			}
			fromXattr, err := decode(stored)
			if err != nil || !fromXattr.Equal(tc.entry) {
				t.Fatalf("decoded xattr = %+v, %v", fromXattr, err)
			}
			if again, err := FormatText(fromXattr); err != nil || again != text {
				t.Fatalf("FormatText of the xattr entry = %q, %v", again, err)
			}
		})
	}

	// An entry the text cannot hold is refused.
	for name, entry := range map[string]Entry{
		"negative size": {Size: -1}, "short hash": {SHA256: []byte("short")},
		"encoded file": {Size: 1, Decoded: &Decoded{Encoding: "zstd", Size: 2}},
	} {
		if text, err := FormatText(entry); err == nil {
			t.Errorf("%s: FormatText = %q", name, text)
		}
	}
}

func TestParseText(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	const tag = "yatm.signature"

	// Unknown tokens are ignored wherever they stand.
	for _, text := range []string{
		tag + " size=1 mtime_ns=2 sha256=" + hash + " void=1",
		tag + " later=x sha256=" + hash + " word mtime_ns=2  size=1 empty= a=b=c",
	} {
		if entry, found, err := ParseText(text); err != nil || !found || !entry.Equal(Entry{Size: 1, MtimeNS: 2, SHA256: []byte(strings.Repeat("\xab", 32))}) {
			t.Errorf("ParseText(%q) = %+v, %t, %v", text, entry, found, err)
		}
	}

	// A text without the whole tag as its first token is another program's.
	for _, text := range []string{"", "4f1d0c", "yatm.signature2 size=1 mtime_ns=2", " " + tag + " size=1 mtime_ns=2", "yatm.signaturesize=1",
		tag + "\tsize=1 mtime_ns=2"} {
		if entry, found, err := ParseText(text); err != nil || found {
			t.Errorf("ParseText(%q) = %+v, %t, %v, want a foreign text", text, entry, found, err)
		}
	}

	// Known tokens have one spelling, appear once and, except the hash, are required.
	for _, text := range []string{
		tag, tag + " size=1", tag + " mtime_ns=2", tag + " size mtime_ns=2", tag + " size= mtime_ns=2",
		tag + " size=-1 mtime_ns=2", tag + " size=+1 mtime_ns=2", tag + " size=01 mtime_ns=2", tag + " size=0x1 mtime_ns=2",
		tag + " size=9223372036854775808 mtime_ns=2", tag + " size=1 mtime_ns=-0", tag + " size=1 mtime_ns=2.5",
		tag + " size=1 size=1 mtime_ns=2", tag + " size=1 mtime_ns=2 sha256=", tag + " size=1 mtime_ns=2 sha256=" + hash[2:],
		tag + " size=1 mtime_ns=2 sha256=" + hash[1:], tag + " size=1 mtime_ns=2 sha256=" + strings.ToUpper(hash),
		tag + " size=1 mtime_ns=2 sha256=" + hash + "ab", tag + " size=1 mtime_ns=2 sha256=" + hash + " sha256=" + hash,
	} {
		entry, found, err := ParseText(text)
		if err == nil || !found {
			t.Errorf("ParseText(%q) = %+v, %t, %v, want an error", text, entry, found, err)
		}
	}
}
