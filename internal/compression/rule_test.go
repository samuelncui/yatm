package compression

import (
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
)

func TestFileExtension(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{name: "docs/report.txt", want: "txt", ok: true},
		{name: "IMG_0001.JPG", want: "jpg", ok: true},
		{name: "archive.tar.gz", want: "gz", ok: true},
		{name: "dir.d/README", ok: false},
		{name: ".bashrc", ok: false},
		{name: "trailing.", ok: false},
		{name: "photo.JPÉ", want: "jpé", ok: true},
		{name: "a/.hidden.PNG", want: "png", ok: true},
	} {
		got, ok := fileExtension(tc.name)
		if got != tc.want || ok != tc.ok {
			t.Errorf("fileExtension(%q) = %q, %t; want %q, %t", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRuleContent(t *testing.T) {
	rule := NewRule(Zstd, true, BuiltinExclusions(), nil)
	for _, tc := range []struct {
		name string
		size int64
		want bool
	}{
		{name: "notes.txt", size: MinContentBytes, want: true},
		{name: "notes.txt", size: MinContentBytes - 1, want: false},
		{name: "IMG_0001.JPG", size: 1 << 20, want: false},
		{name: "archive.tar.gz", size: 1 << 20, want: false},
		{name: "Makefile", size: 1 << 20, want: true},
		{name: "photo.jpé", size: 1 << 20, want: true},
		{name: "copy.yatm.zst", size: 1 << 20, want: false},
	} {
		if got := rule.Content(tc.name, tc.size); got != tc.want {
			t.Errorf("Content(%q, %d) = %t; want %t", tc.name, tc.size, got, tc.want)
		}
	}

	// A disabled switch and a replaced list decide independently of the built-in table.
	if NewRule(Zstd, false, nil, nil).Content("notes.txt", 1<<20) {
		t.Fatal("disabled rule compressed content")
	}
	custom := NewRule(Zstd, true, []string{"TXT"}, nil)
	if custom.Content("notes.txt", 1<<20) || !custom.Content("photo.jpg", 1<<20) {
		t.Fatal("custom exclusions did not replace the built-in list")
	}

	// A non-empty only list compresses just its extensions, matched case-insensitively, and the
	// excluded list wins when both name one.
	only := NewRule(Zstd, true, []string{"log"}, []string{"TXT", "log", "csv"})
	for name, want := range map[string]bool{
		"notes.txt": true, "NOTES.TXT": true, "table.csv": true,
		"server.log": false, "photo.jpg": false, "Makefile": false,
	} {
		if got := only.Content(name, 1<<20); got != want {
			t.Errorf("only list: Content(%q) = %t; want %t", name, got, want)
		}
	}
	if only.Content("notes.txt", MinContentBytes-1) {
		t.Error("only list compressed a file below the minimum size")
	}
}

func TestRuleSuffixed(t *testing.T) {
	for _, tc := range []struct {
		algorithm Algorithm
		suffix    string
	}{{Zstd, ".yatm.zst"}, {LZ4, ".yatm.lz4"}} {
		t.Run(string(tc.algorithm), func(t *testing.T) {
			if Suffix(tc.algorithm) != tc.suffix {
				t.Fatalf("Suffix = %q, want %q", Suffix(tc.algorithm), tc.suffix)
			}
			rule := NewRule(tc.algorithm, true, BuiltinExclusions(), nil)
			longest := strings.Repeat("n", entity.MaxNameBytes-len(tc.suffix)-len(".txt")) + ".txt"
			for _, tc := range []struct {
				name string
				want bool
			}{
				{name: "dir/notes.txt", want: true},
				{name: "dir/" + longest, want: true},
				{name: "dir/n" + longest, want: false},
				{name: "dir/already.yatm.zst", want: false},
				{name: "dir/already.yatm.lz4", want: false},
				{name: "dir/ALREADY.YATM.ZST", want: false},
				{name: "dir/ALREADY.YATM.LZ4", want: false},
			} {
				if got := rule.Suffixed(tc.name, 1<<20); got != tc.want {
					t.Errorf("Suffixed(%q) = %t; want %t", tc.name, got, tc.want)
				}
			}
		})
	}

	// No name decides what a copy is: an original that carries a copy's name is suffixed like any other
	// when the excluded list does not name its extension, and the built-in list does name both.
	custom := NewRule(LZ4, true, nil, nil)
	if !custom.Suffixed("dir/named.yatm.zst", 1<<20) {
		t.Error("an original named like a copy was left as is by its name")
	}
}

func TestBuiltinExclusionsNormalized(t *testing.T) {
	seen := make(map[string]struct{})
	for _, extension := range BuiltinExclusions() {
		if extension == "" || extension != strings.ToLower(extension) || strings.ContainsAny(extension, ". ") {
			t.Errorf("built-in exclusion %q is not a lowercase extension without dots", extension)
		}
		if _, duplicate := seen[extension]; duplicate {
			t.Errorf("built-in exclusion %q is listed twice", extension)
		}
		seen[extension] = struct{}{}
	}
}

func TestWireMappingCoversEverySetValue(t *testing.T) {
	for _, want := range []Algorithm{Zstd, LZ4} {
		if got, ok := ParseAlgorithm(string(want)); !ok || got != want {
			t.Errorf("ParseAlgorithm(%q) = %q, %v", want, got, ok)
		}
	}
	for wire, want := range map[entity.CompressionLevel]Level{
		entity.CompressionLevel_COMPRESSION_LEVEL_FASTEST: LevelFastest,
		entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT: LevelDefault,
		entity.CompressionLevel_COMPRESSION_LEVEL_BETTER:  LevelBetter,
		entity.CompressionLevel_COMPRESSION_LEVEL_BEST:    LevelBest,
	} {
		if got, ok := LevelOf(wire); !ok || got != want {
			t.Errorf("LevelOf(%v) = %d, %v", wire, got, ok)
		}
	}
	for _, name := range []string{"", "ZSTD", "zst", "gzip"} {
		if _, ok := ParseAlgorithm(name); ok {
			t.Errorf("ParseAlgorithm(%q) must state no algorithm", name)
		}
	}
	if _, ok := LevelOf(entity.CompressionLevel_COMPRESSION_LEVEL_UNSPECIFIED); ok {
		t.Error("an unspecified level must not map")
	}
}
