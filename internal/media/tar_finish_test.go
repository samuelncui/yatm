package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/hashicorp/go-multierror"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

func TestTarReadFinalizeReleasesOnce(t *testing.T) {
	for _, outcome := range []string{"normal", "canceled", "read-failure", "active-reader", "release-failure"} {
		t.Run(outcome, func(t *testing.T) {
			// Produce real member framing and locators before testing the selected read lifecycle.
			device := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			options := tarTestOptions(t, false, 512)
			writer, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			payload := bytes.Repeat([]byte("content"), 64<<10) // several blocks, so a read can fail after Open
			writeTarTestMember(t, writer, "file", payload, nil)
			result, err := writer.Finalize(context.Background(), nil)
			require.NoError(t, err)
			files := tarTestCompleted(t, writer, result)
			require.Len(t, files, 1)
			releases := 0
			failure := errors.New("release failed")
			options.Release = func(context.Context) error {
				releases++
				if outcome == "release-failure" {
					return failure
				}
				return nil
			}
			session, err := newTarTestReadSession(device, options)
			require.NoError(t, err)
			ref, err := session.Source(files[0].request())
			require.NoError(t, err)
			reader, err := ref.Content.Open(context.Background())
			require.NoError(t, err)
			if outcome == "read-failure" {
				device.readErrorAt = device.cursor + 1
			}
			if outcome != "active-reader" {
				content, err := io.ReadAll(reader)
				if outcome == "read-failure" {
					require.Error(t, err)
					require.Error(t, reader.Close())
				} else {
					require.NoError(t, err)
					require.Equal(t, payload, content)
					require.NoError(t, reader.Close())
				}
			}

			// A missing caller cause cannot conceal a stored read failure or an unsettled source.
			var cause error
			if outcome == "canceled" {
				cause = context.Canceled
			}
			err = finalizeErr(session.Finalize(context.Background(), cause))
			if outcome == "release-failure" {
				require.ErrorIs(t, err, failure)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, releases)
			require.Error(t, finalizeErr(session.Finalize(context.Background(), nil)))
			require.Equal(t, 1, releases)
			if outcome == "active-reader" {
				require.ErrorIs(t, reader.Close(), io.ErrUnexpectedEOF)
			}
		})
	}
}

func TestTarWriteFinishSettlesWarningJoinedWithIndependentFailure(t *testing.T) {
	for _, extra := range []error{nil, context.Canceled, errors.New("independent failure")} {
		name := "safe-prefix"
		if extra != nil {
			name = extra.Error()
		}
		t.Run(name, func(t *testing.T) {
			// A physical EW in the next member's frames retains one complete earlier member.
			device := &tarTestDevice{warningAt: 6}
			options := tarTestOptions(t, false, 512)
			releases := 0
			options.Release = func(context.Context) error {
				releases++
				require.Equal(t, 1, device.marks, "the physical filemark must settle before unload")
				return nil
			}
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "first", 1)
			cause := stopTarTestSession(t, session)
			require.ErrorIs(t, cause, ErrTargetNoSpace)
			cause = fmt.Errorf("transfer stopped: %w", &multierror.Error{
				Errors: []error{cause, errors.Join(ErrCapacityBoundary, extra)},
			})

			// A cancellation or independent failure joined to the stop settles the same accepted member.
			result, err := session.Finalize(context.Background(), cause)
			require.NoError(t, err)
			require.Len(t, tarTestCompleted(t, session, result), 1)
			require.Equal(t, 1, releases)
			_, err = session.Finalize(context.Background(), nil)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.Equal(t, 1, releases)
		})
	}
}

func TestTarWriteFailedCompletionGateReleasesOnce(t *testing.T) {
	for _, gate := range []string{"filemark", "final-position"} {
		t.Run(gate, func(t *testing.T) {
			// A completed member alone cannot authorize unloading or usable publication.
			device := newTarWritePositionDevice()
			options := tarTestOptions(t, false, 512)
			options.Navigator = device
			failure := errors.New("injected completion gate failure")
			releases := 0
			options.Release = func(context.Context) error { releases++; return nil }
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "file", 1)
			switch gate {
			case "filemark":
				device.completionErr = failure
			case "final-position":
				device.observe = func(call int, position tape.Position) (tape.Position, error) {
					if call == 2 {
						return tape.Position{}, failure
					}
					return position, nil
				}
			}

			// Failed physical settlement releases exactly once and retains its failure.
			result, err := session.Finalize(context.Background(), nil)
			require.Nil(t, result)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.ErrorIs(t, err, failure)
			require.Equal(t, 1, releases)
			_, err = session.Finalize(context.Background(), nil)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.Equal(t, 1, releases)
		})
	}
}

func TestTarWriteNormalFinishRequiresSuccessfulRelease(t *testing.T) {
	for _, failure := range []error{nil, errors.New("normal release failed")} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			// A physically complete archive still depends on successful normal device release.
			device := &tarTestDevice{}
			options := tarTestOptions(t, false, 512)
			releases := 0
			options.Release = func(context.Context) error { releases++; return failure }
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "file", 1)
			result, err := session.Finalize(context.Background(), nil)
			if failure != nil {
				require.Nil(t, result)
				require.ErrorIs(t, err, ErrFinalizeUnusable)
				require.ErrorIs(t, err, failure)
			} else {
				require.NoError(t, err)
				require.Len(t, tarTestCompleted(t, session, result), 1)
			}
			require.Equal(t, 1, releases)
			_, err = session.Finalize(context.Background(), nil)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.Equal(t, 1, releases)
		})
	}
}

func TestTarStorageCutoffTracksOnlyCompletedMembers(t *testing.T) {
	// A member survives exactly when the drive accepted the record holding its last byte. The interrupted
	// one after it fills that record or does not, and is never confirmed itself.
	for _, filled := range []bool{false, true} {
		t.Run(fmt.Sprintf("filled=%t", filled), func(t *testing.T) {
			session, err := newTarTestWriteSession(&tarTestDevice{}, tarChoiceOptions(t, false, 4096, ""))
			require.NoError(t, err)
			first, writer, err := openTarTestMember(t, context.Background(), session, "first", 1)
			require.NoError(t, err)
			require.Nil(t, storageOf(first))
			_, err = writeContent(writer, make([]byte, 1))
			require.NoError(t, err)
			require.Nil(t, storageOf(first), "an unfinished member has no position")
			require.NoError(t, writer.Finish(nil, nil))
			require.EqualValues(t, tarRawSize(1), *storedOf(first))
			require.Zero(t, storageOf(first).Metadata.GetTar().OffsetBytes)
			require.Zero(t, session.tape().accepted, "the member's record is still being filled")

			// A full frame of the next member reaches the drive while that member is still open.
			later, active, err := openTarTestMember(t, context.Background(), session, "later", 8<<20)
			require.NoError(t, err)
			content := 1
			if filled {
				content = 6 << 20
			}
			_, err = writeContent(active, make([]byte, content))
			require.NoError(t, err)
			failure := errors.New("source stopped")
			require.ErrorIs(t, active.Finish(nil, failure), failure)
			require.Nil(t, storageOf(later))

			// The interruption drops what is still queued.
			result, err := session.Finalize(context.Background(), failure)
			require.NoError(t, err)
			completed := tarTestCompleted(t, session, result)
			if !filled {
				require.Empty(t, completed)
				return
			}
			require.Len(t, completed, 1)
			require.Equal(t, "first", completed[0].Path)
			require.LessOrEqual(t, completed[0].end(), session.tape().accepted)
		})
	}
}
