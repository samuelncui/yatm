package device

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// Report is the common JSON every identification script writes to OUT. Unknown keys are ignored. The
// pointer fields tell an absent key from an empty value.
type Report struct {
	Identity     *string `json:"identity"`
	Barcode      *string `json:"barcode"`
	Type         string  `json:"type"`
	SerialNumber string  `json:"serial_number"`
	// Name is optional: the name a new Media record takes when the user gives none. Absent or empty
	// keeps the kind's current default (a Tape's barcode; a Disc's or a Volume's identity).
	Name            string `json:"name"`
	Label           string `json:"label"`
	Format          string `json:"format"`
	SequentialWrite bool   `json:"sequential_write"`
	CapacityBytes   int64  `json:"capacity_bytes"`
	Blank           bool   `json:"blank"`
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
		return nil, usertext.With(fmt.Errorf("read %s info failed, device=%q, %w", name, device, err), "YATM cannot identify the medium in this device. Make sure that a medium is loaded and that the device is ready.")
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

// Identification is what the report says about a medium whose identity the caller settled. A
// suggested name the Library would refuse as a Media name is no suggestion, so the caller's
// DefaultName falls back to the kind's own default.
func (r *Report) Identification(identity string) *Identification {
	name := strings.TrimSpace(r.Name)
	if name != "" && entity.ValidatePathComponent(name) != nil {
		name = ""
	}
	return &Identification{
		Identity: identity, Type: r.Type, SerialNumber: r.SerialNumber, Name: name, Label: r.Label, Format: r.Format,
		SequentialWrite: r.SequentialWrite, CapacityBytes: r.CapacityBytes, Blank: r.Blank,
	}
}
