package library

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestArchiveKeepsRecordedSignatureOnlyForTheSameContent(t *testing.T) {
	signature, other := []byte{1, 0, 255, 17}, []byte{1, 0, 255, 18}
	for _, test := range []struct {
		name     string
		expected *entity.ExpectedFile
		read     []byte
		keep     bool
	}{
		{name: "unknown content", expected: &entity.ExpectedFile{}, read: signature},
		{name: "same signature", expected: &entity.ExpectedFile{Signature: signature}, read: signature, keep: true},
		{name: "other signature", expected: &entity.ExpectedFile{Signature: signature}, read: other},
	} {
		require.Equal(t, test.keep, KeepsSignature(test.expected, test.read), test.name)
	}
}
