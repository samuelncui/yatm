package executor

import (
	"context"
	"os"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestTapeFormatRecordsTheCapacityIdentificationReports(t *testing.T) {
	// A new Tape record takes the capacity the identification script reports; none leaves it unknown.
	ctx := context.Background()
	for _, test := range []struct {
		report string
		want   int64
	}{{`{"barcode":"ABC001","capacity_bytes":12000000000000}`, 12_000_000_000_000}, {`{"barcode":"ABC001"}`, 0}} {
		_, backend, fixture, _ := tarFactoryFixture(t)
		require.NoError(t, os.WriteFile(fixture.IdentityFile, []byte(test.report), 0o600))
		write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
		require.NoError(t, err)
		require.Equal(t, test.want, write.Media().CapacityBytes, test.report)
	}
}

func TestTarReadSessionReportsTheCapacityIdentificationReports(t *testing.T) {
	// A read Session carries the identified capacity for a Scan to record; none leaves it unknown.
	ctx := context.Background()
	for _, test := range []struct {
		report string
		want   int64
	}{{`{"barcode":"ABC001","capacity_bytes":12000000000000}`, 12_000_000_000_000}, {`{"barcode":"ABC001"}`, 0}} {
		exe, backend, fixture, jobID := tarFactoryFixture(t)
		stored := formatTarFixture(t, exe, backend, jobID)
		require.NoError(t, os.WriteFile(fixture.IdentityFile, []byte(test.report), 0o600))
		read, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
		require.NoError(t, err)
		require.Equal(t, test.want, read.Media().CapacityBytes, test.report)
		require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	}
}
