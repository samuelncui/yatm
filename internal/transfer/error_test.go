package transfer

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

// TestMappingErrorIdentities pins the identity of every mapped target failure. An I/O error
// describes one target, not a device that turned read-only, so it must not abort the target.
func TestMappingErrorIdentities(t *testing.T) {
	tests := []struct {
		name      string
		from      error
		want      error
		wantAbort bool
	}{
		{name: "no space", from: syscall.ENOSPC, want: ErrTargetNoSpace, wantAbort: true},
		{name: "read-only device", from: syscall.EROFS, want: ErrTargetDropToReadonly, wantAbort: true},
		{name: "io error", from: syscall.EIO, want: errTargetIO, wantAbort: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped := mappingError(tt.from)
			if !errors.Is(mapped, tt.want) {
				t.Fatalf("mappingError(%v) = %v, want %v", tt.from, mapped, tt.want)
			}
			if got := checkErrorAbort(mapped); got != tt.wantAbort {
				t.Fatalf("checkErrorAbort(%v) = %t, want %t", mapped, got, tt.wantAbort)
			}
		})
	}

	// A target I/O error must never be classified as a device that dropped to read-only.
	if errors.Is(mappingError(syscall.EIO), ErrTargetDropToReadonly) {
		t.Fatal("an I/O error is still classified as a read-only device")
	}
	if err := mappingError(nil); err != nil {
		t.Fatalf("mappingError(nil) = %v, want nil", err)
	}
}

func TestSourceFailureIsNotATargetIOError(t *testing.T) {
	// The EIO of an original's disk is reported through the target the file was copied to, and says nothing
	// about that target. A target failure joined to it by the cleanup still does.
	source := fmt.Errorf("%w, %w", ErrSourceRead, syscall.EIO)
	if err := mappingError(source); err != source {
		t.Errorf("source failure = %q, want it unchanged", err)
	}
	for from, want := range map[error]error{syscall.ENOSPC: ErrTargetNoSpace, syscall.EROFS: ErrTargetDropToReadonly} {
		err := mappingError(errors.Join(source, fmt.Errorf("close target failed, %w", from)))
		if !errors.Is(err, want) || errors.Is(err, errTargetIO) {
			t.Errorf("source failure beside %v = %q, want %v", from, err, want)
		}
	}
}
