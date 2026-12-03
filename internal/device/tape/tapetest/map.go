package tapetest

import (
	"context"
	"encoding/binary"

	"github.com/samuelncui/yatm/internal/device/tape"
)

// MapDrive adds a configurable wrap endpoint report, and optionally a frozen cartridge-memory directory,
// to a ReportingDrive.
type MapDrive struct {
	*ReportingDrive
	Endpoints  []tape.WrapEndpoint
	CM         []byte
	CMCalls    int
	Partitions byte
}

func (p *MapDrive) Open(identity tape.Identity) (tape.Transport, error) {
	transport, err := p.ReportingDrive.Open(identity)
	if err != nil {
		return nil, err
	}
	return &tarReadMapHandle{Transport: transport, endpoints: p.Endpoints, provider: p}, nil
}

type tarReadMapHandle struct {
	tape.Transport
	endpoints []tape.WrapEndpoint
	provider  *MapDrive
}

func (h *tarReadMapHandle) Execute(ctx context.Context, command tape.Command) (tape.Response, error) {
	// CM tests hide only REOWP and supply a frozen directory; all record and control I/O stays real.
	if h.provider.CM != nil {
		if command.CDB[0] == 0x8c && command.CDB[1] == 3 && h.provider.Partitions != 0 {
			copy(command.Data, []byte{0, 2, 0, h.provider.Partitions})
			return tape.Response{Completed: true}, nil
		}
		if command.CDB[0] == 0x3c {
			h.provider.CMCalls++
			if command.CDB[1] == 3 {
				length := len(h.provider.CM)
				copy(command.Data, []byte{0, byte(length >> 16), byte(length >> 8), byte(length)})
			} else {
				offset := int(command.CDB[3])<<16 | int(command.CDB[4])<<8 | int(command.CDB[5])
				copy(command.Data, h.provider.CM[offset:])
			}
			return tape.Response{Completed: true}, nil
		}
		if command.CDB[0] == 0xa3 && command.CDB[1] == 0x1f {
			sense := Sense(5, 0, 0, 0)
			sense[12] = 0x24
			return tape.Response{Completed: true, Status: 2, Sense: sense}, nil
		}
		if command.CDB[0] == 0x12 && command.CDB[1] == 0 {
			response, err := h.Transport.Execute(ctx, command)
			copy(command.Data[8:16], "HP      ")
			copy(command.Data[16:32], "Ultrium 5-SCSI  ")
			return response, err
		}
	}

	// Reuse real passive parsing, navigation and controls; only reported endpoint observations are synthetic.
	if command.CDB[0] != 0xa3 || command.CDB[1] != 0x1f {
		return h.Transport.Execute(ctx, command)
	}
	data := make([]byte, 4+12*len(h.endpoints))
	binary.BigEndian.PutUint16(data, uint16(len(data)-2))
	for index, endpoint := range h.endpoints {
		descriptor := data[4+12*index:]
		binary.BigEndian.PutUint16(descriptor, uint16(endpoint.Wrap))
		binary.BigEndian.PutUint16(descriptor[2:], uint16(endpoint.Partition))
		object := endpoint.Object
		for offset := 11; offset >= 6; offset-- {
			descriptor[offset], object = byte(object), object>>8
		}
	}
	copy(command.Data, data)
	return tape.Response{Completed: true, Residual: int32(len(command.Data) - len(data))}, nil
}
