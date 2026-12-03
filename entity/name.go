package entity

import (
	"path"
	"strconv"
	"unicode/utf8"
)

// NumberedName returns name for number 0 (shortened only when it exceeds the limit) and otherwise inserts ".<number>" before the last
// extension: name.ext becomes name.1.ext and a.tar.gz becomes a.tar.1.gz. A name that starts with a
// dot and has no other dot has no extension. The result stays within MaxNameBytes by shortening the
// part before the number at a UTF-8 boundary.
func NumberedName(name string, number int) string {
	marker := ""
	if number > 0 {
		marker = "." + strconv.Itoa(number)
	} else if len(name) <= MaxNameBytes {
		return name
	}
	extension := path.Ext(name)
	stem := name[:len(name)-len(extension)]
	if stem == "" || len(extension)+len(marker) >= MaxNameBytes {
		stem, extension = name, ""
	}
	limit := MaxNameBytes - len(marker) - len(extension)
	if len(stem) > limit {
		for limit > 0 && !utf8.RuneStart(stem[limit]) {
			limit--
		}
		stem = stem[:limit]
	}
	return stem + marker + extension
}

// ResolveName is the one naming function for every name YATM chooses. It returns the first of
// name, name.1.ext, name.2.ext and so on that taken does not report as taken.
func ResolveName(name string, taken func(candidate string) (bool, error)) (string, error) {
	resolved, _, err := ResolveNameFrom(name, 0, taken)
	return resolved, err
}

// ResolveNameFrom is ResolveName that starts at number first, which a caller that already knows
// the lower numbers are taken passes to avoid probing them again. It also returns the number it chose.
func ResolveNameFrom(name string, first int, taken func(candidate string) (bool, error)) (string, int, error) {
	for number := max(first, 0); ; number++ {
		candidate := NumberedName(name, number)
		used, err := taken(candidate)
		if err != nil {
			return "", 0, err
		}
		if !used {
			return candidate, number, nil
		}
	}
}
