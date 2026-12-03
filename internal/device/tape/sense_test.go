package tape

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

func TestIsMediumErrorAcceptsOnlyTheQualifiedReadFailure(t *testing.T) {
	// Records qualifies a current MEDIUM ERROR on READ (records_test.go); a bare sense, the drive and
	// unknown outcomes describe something else.
	medium := &CommandError{Response: Response{Completed: true, Status: 2}, Sense: Sense{Key: 3, ASC: 0x11}}
	qualified := fmt.Errorf("%w, %w", ErrMediumError, medium)
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"qualified READ", qualified, true},
		{"wrapped qualified READ", fmt.Errorf("read record failed, %w", qualified), true},
		{"bare medium sense", medium, false},
		{"hardware", &CommandError{Sense: Sense{Key: 4, ASC: 0x44}}, false},
		{"uncertain medium", &UncertainError{Cause: medium}, false},
		{"not ready", &CommandError{Sense: Sense{Key: 2}}, false},
		{"errno", syscall.EIO, false},
		{"nil", nil, false},
		{"other", errors.New("other"), false},
	} {
		if got := IsMediumError(test.err); got != test.want {
			t.Errorf("%s: IsMediumError = %t, want %t", test.name, got, test.want)
		}
	}
}
