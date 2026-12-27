package main

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/samuelncui/yatm/internal/lto"
	"github.com/samuelncui/yatm/internal/usertext"
)

// driveJSON is what --json prints for the identification script: the cartridge memory barcode as the
// identity, and the facts shown with it when the cartridge reports them.
type driveJSON struct {
	Identity      string `json:"identity"`
	Type          string `json:"type,omitempty"`
	SerialNumber  string `json:"serial_number,omitempty"`
	CapacityBytes int64  `json:"capacity_bytes,omitempty"`
}

// jsonReport reads the attributes it reports through the open drive. An unreadable barcode is an
// error; an empty or absent one is an unassigned barcode. Another attribute the cartridge does not report is left out.
func jsonReport(drive *TapeDrive) ([]byte, error) {
	cm := drive.CmList
	report := driveJSON{}
	switch err := drive.GetAttribute(cm.Barcode); {
	case err == nil && cm.Barcode.IsValid:
		report.Identity = cm.Barcode.DataStr
	case !errors.Is(err, errAttributeAbsent):
		return nil, usertext.With(errors.New("Barcode is unavailable"), "YATM cannot read the barcode of the cartridge. Check the cartridge and the drive, then try again.")
	}

	// The medium density names the generation (LTO-N); an unknown code is left out.
	if drive.GetAttribute(cm.MediumDensity) == nil {
		if format := lto.ByDensity(uint32(cm.MediumDensity.DataInt)); format != nil {
			report.Type = format.Name
		}
	}
	if drive.GetAttribute(cm.SerialNo) == nil {
		report.SerialNumber = cm.SerialNo.DataStr
	}

	// The cartridge capacity is the sum of every partition's maximum capacity, in MiB; LTFS keeps its index
	// on the first partition, so one partition alone understates it. A partition that cannot be read leaves it out.
	report.CapacityBytes = totalCapacity(drive)
	return json.Marshal(report)
}

func totalCapacity(drive *TapeDrive) int64 {
	count, err := drive.PartitionCount()
	if err != nil {
		return 0
	}
	var mib uint64
	for partition := 0; partition < count; partition++ {
		attr := *drive.CmList.PartCapMax
		if drive.readAttribute(&attr, uint8(partition)) != nil || attr.DataInt > math.MaxInt64>>20-mib {
			return 0
		}
		mib += attr.DataInt
	}
	return int64(mib) << 20
}
