package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestTapeDriveOpenReportsProgressToTheGivenWriter(t *testing.T) {
	// readinfo reads the barcode from stdout, so opening progress must follow the caller's writer.
	var progress bytes.Buffer
	if _, err := TapeDriveNewFake(&progress); err != nil {
		t.Fatal(err)
	}
	if progress.String() != "Will use a fake tape drive\n" {
		t.Fatalf("progress = %q", progress.String())
	}
}

func TestMain(m *testing.M) {
	// A child process runs the real command line, so the exit status is observable.
	if os.Getenv("YATM_LTO_INFO_CHILD") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestJSONReport(t *testing.T) {
	// The mocked drive reports its barcode as unreadable, so give it one and read the rest from the mock.
	drive, err := TapeDriveNewFake(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	drive.CmList.Barcode.MockStr = "ABC001L5"
	report, err := jsonReport(drive)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"identity":"ABC001L5","type":"LTO-2","serial_number":"123456789","capacity_bytes":210184962048}`
	if string(report) != want {
		t.Fatalf("report = %s, want %s", report, want)
	}

	// An empty barcode is unassigned and still reported; an unreadable one fails and reports nothing.
	drive.CmList.Barcode.MockStr = ""
	if report, err = jsonReport(drive); err != nil || !strings.HasPrefix(string(report), `{"identity":"",`) {
		t.Fatalf("report = %s, err = %v", report, err)
	}
	drive.CmList.Barcode.MockStr = "err"
	if report, err = jsonReport(drive); err == nil || report != nil {
		t.Fatalf("report = %s, err = %v", report, err)
	}
}

func TestJSONFlagFailsOnAnUnreadableBarcode(t *testing.T) {
	// --mock cannot read the barcode, so --json exits nonzero with nothing on stdout, as --barcode does.
	for _, flag := range []string{"--json", "--barcode"} {
		cmd := exec.Command(os.Args[0], "--mock", flag)
		cmd.Env = append(os.Environ(), "YATM_LTO_INFO_CHILD=1")
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err == nil || stdout.Len() != 0 {
			t.Fatalf("%s: err = %v, stdout = %q", flag, err, stdout.String())
		}
	}
}

// scriptedDrive answers READ ATTRIBUTE from attributes[partition][identifier] and the partition list
// with len(attributes) partitions. A missing attribute is answered by absent: the next attribute,
// an empty reply or the given check condition.
func scriptedDrive(attributes []map[uint16][]byte, absent func(reply, sense []byte)) *TapeDrive {
	drive := &TapeDrive{DeviceName: "/dev/null", CmList: CmNew()}
	drive.exec = func(cdb, reply, sense []byte) (error, error) {
		if cdb[1] == 3 {
			copy(reply, []byte{0, 2, 0, byte(len(attributes))})
			return nil, nil
		}
		id := uint16(cdb[8])<<8 | uint16(cdb[9])
		value, ok := attributes[cdb[7]][id]
		if !ok {
			absent(reply, sense)
			if sense[0] != 0 {
				return errors.New("check condition"), nil
			}
			return nil, nil
		}
		reply[3] = byte(5 + len(value))
		reply[4], reply[5], reply[7], reply[8] = byte(id>>8), byte(id), 0, byte(len(value))
		copy(reply[9:], value)
		return nil, nil
	}
	return drive
}

func mib(v uint64) []byte {
	b := make([]byte, 8)
	for i := range b {
		b[7-i] = byte(v >> (8 * i))
	}
	return b
}

func TestJSONReportWithoutBarcodeIsUnassigned(t *testing.T) {
	attributes := []map[uint16][]byte{{0x0001: mib(100)}}
	senseWith := func(key, asc, ascq byte) func(reply, sense []byte) {
		return func(reply, sense []byte) { sense[0], sense[2], sense[12], sense[13] = 0x70, key, asc, ascq }
	}
	absences := map[string]func(reply, sense []byte){
		"empty reply":                    func(reply, sense []byte) {},
		"next attribute":                 func(reply, sense []byte) { copy(reply, []byte{0, 0, 0, 14, 0x08, 0x07, 0, 0, 3, 'a', 'b', 'c'}) },
		"invalid field in CDB":           senseWith(5, 0x24, 0),
		"invalid command operation code": senseWith(5, 0x20, 0),
	}
	for name, absent := range absences {
		report, err := jsonReport(scriptedDrive(attributes, absent))
		want := `{"identity":"","capacity_bytes":104857600}`
		if err != nil || string(report) != want {
			t.Errorf("%s: report = %s, err = %v, want %s", name, report, err, want)
		}
	}

	// Another failed command is an unreadable barcode, not an unassigned one.
	if report, err := jsonReport(scriptedDrive(attributes, senseWith(3, 0x11, 0))); err == nil || report != nil {
		t.Fatalf("medium error: report = %s, err = %v", report, err)
	}
	if report, err := jsonReport(scriptedDrive(attributes, senseWith(5, 0x24, 1))); err == nil || report != nil {
		t.Fatalf("other ASCQ: report = %s, err = %v", report, err)
	}
}

func TestGetAttributeIgnoresAnotherAttributeAndKeepsTheBarcode(t *testing.T) {
	drive := scriptedDrive([]map[uint16][]byte{{0x0806: []byte("ABC001L5    ")}}, func(reply, sense []byte) {})
	if err := drive.GetAttribute(drive.CmList.Barcode); err != nil || drive.CmList.Barcode.DataStr != "ABC001L5" {
		t.Fatalf("barcode = %q, err = %v", drive.CmList.Barcode.DataStr, err)
	}
	if err := drive.GetAttribute(drive.CmList.SerialNo); !errors.Is(err, errAttributeAbsent) || drive.CmList.SerialNo.IsValid {
		t.Fatalf("serial number valid = %v, err = %v", drive.CmList.SerialNo.IsValid, err)
	}
}

func TestJSONReportSumsEveryPartitionCapacity(t *testing.T) {
	drive := scriptedDrive([]map[uint16][]byte{
		{0x0806: []byte("ABC001L5    "), 0x0001: mib(100)},
		{0x0001: mib(900)},
	}, func(reply, sense []byte) {})
	report, err := jsonReport(drive)
	want := `{"identity":"ABC001L5","capacity_bytes":1048576000}`
	if err != nil || string(report) != want {
		t.Fatalf("report = %s, err = %v, want %s", report, err, want)
	}

	// A partition without a reported capacity leaves the capacity out rather than understating it.
	drive = scriptedDrive([]map[uint16][]byte{{0x0806: []byte("ABC001L5    "), 0x0001: mib(100)}, {}}, func(reply, sense []byte) {})
	if report, err = jsonReport(drive); err != nil || string(report) != `{"identity":"ABC001L5"}` {
		t.Fatalf("report = %s, err = %v", report, err)
	}
}
