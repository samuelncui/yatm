package device

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"

	"github.com/samuelncui/yatm/internal/tools"
	"github.com/sirupsen/logrus"
)

// Report is the common JSON every identification script writes to OUT. Unknown keys are ignored. The
// pointer fields tell an absent key from an empty value.
type Report struct {
	Identity        *string `json:"identity"`
	Barcode         *string `json:"barcode"`
	Type            string  `json:"type"`
	SerialNumber    string  `json:"serial_number"`
	Label           string  `json:"label"`
	Format          string  `json:"format"`
	SequentialWrite bool    `json:"sequential_write"`
	CapacityBytes   int64   `json:"capacity_bytes"`
	Blank           bool    `json:"blank"`
}

// runIdentification runs one configured identification script with DEVICE and OUT and decodes its JSON.
// The script's output goes to logger, nil logs to the standard logger. work holds the OUT file.
func runIdentification(ctx context.Context, logger *logrus.Logger, work, script, name, device string) (*Report, error) {
	if logger == nil {
		logger = logrus.StandardLogger()
	}
	cmd := exec.CommandContext(ctx, script)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", device))
	data, err := tools.RunCmdWithReturn(logger, cmd, work)
	if err != nil {
		return nil, fmt.Errorf("read %s info failed, device=%q, %w", name, device, err)
	}
	report := new(Report)
	if err := json.Unmarshal(data, report); err != nil {
		return nil, fmt.Errorf("decode %s info failed, %w", name, err)
	}
	if report.CapacityBytes < 0 {
		return nil, fmt.Errorf("decode %s info failed, capacity_bytes is negative", name)
	}
	return report, nil
}

// Identification is what the report says about a medium whose identity the caller settled.
func (r *Report) Identification(identity string) *Identification {
	return &Identification{
		Identity: identity, Type: r.Type, SerialNumber: r.SerialNumber, Label: r.Label, Format: r.Format,
		SequentialWrite: r.SequentialWrite, CapacityBytes: r.CapacityBytes, Blank: r.Blank,
	}
}
