package signature

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// textTag starts the text form of an entry.
const textTag = "yatm.signature"

// The keys of the text form, each followed by "=" and its value.
const (
	textSize    = "size"
	textMtimeNS = "mtime_ns"
	textSHA256  = "sha256"
)

// FormatText returns the text form of an entry:
//
//	yatm.signature size=<decimal> mtime_ns=<decimal> sha256=<64 lower-case hex digits>
//
// An entry with an unknown hash has no sha256 token. An owner of the text may append " key=value" tokens
// of its own, which ParseText ignores. The form cannot express a Decoded description and refuses it.
func FormatText(entry Entry) (string, error) {
	if err := validate(entry); err != nil {
		return "", fmt.Errorf("format signature text failed, %w", err)
	}
	if entry.Decoded != nil {
		return "", errors.New("format signature text failed, the entry describes an encoded file")
	}
	text := fmt.Sprintf("%s %s=%d %s=%d", textTag, textSize, entry.Size, textMtimeNS, entry.MtimeNS)
	if len(entry.SHA256) != 0 {
		text += fmt.Sprintf(" %s=%x", textSHA256, entry.SHA256)
	}
	return text, nil
}

// ParseText returns the entry a text form holds. A text without the leading tag is not a signature:
// found is false and there is no error. Unknown tokens are ignored; a missing size or mtime and a
// repeated or malformed known token are errors.
func ParseText(text string) (entry Entry, found bool, err error) {
	// The tag is the whole first token.
	tag, rest, _ := strings.Cut(text, " ")
	if tag != textTag {
		return Entry{}, false, nil
	}

	// Decode each known token once.
	seen := make(map[string]bool, 3)
	for token := range strings.SplitSeq(rest, " ") {
		key, value, _ := strings.Cut(token, "=")
		switch key {
		case textSize:
			entry.Size, err = parseDecimal(value)
		case textMtimeNS:
			entry.MtimeNS, err = parseDecimal(value)
		case textSHA256:
			entry.SHA256, err = hex.DecodeString(value)
			if err == nil && (len(entry.SHA256) == 0 || hex.EncodeToString(entry.SHA256) != value) {
				err = errors.New("not lower-case hex")
			}
		default:
			continue
		}
		if err == nil && seen[key] {
			err = errors.New("repeated token")
		}
		if err != nil {
			return Entry{}, true, fmt.Errorf("parse signature text failed, token=%q, %w", token, err)
		}
		seen[key] = true
	}

	// The facts must satisfy every stored entry's rules.
	if !seen[textSize] || !seen[textMtimeNS] {
		return Entry{}, true, errors.New("parse signature text failed, size or mtime_ns is missing")
	}
	if err := validate(entry); err != nil {
		return Entry{}, true, fmt.Errorf("parse signature text failed, %w", err)
	}
	return entry, true, nil
}

// parseDecimal parses the one decimal spelling FormatText writes for a value.
func parseDecimal(text string) (int64, error) {
	value, err := strconv.ParseInt(text, 10, 64)
	if err == nil && strconv.FormatInt(value, 10) != text {
		return 0, errors.New("not a plain decimal")
	}
	return value, err
}
