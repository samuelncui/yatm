package disk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
)

// Signature is one signature wipefs finds on a disk or on one of its partitions.
type Signature struct {
	Device string `json:"device"`
	Offset string `json:"offset"`
	Type   string `json:"type"`
	UUID   string `json:"uuid"`
	Label  string `json:"label"`
}

// ListSignatures lists, without changing anything, every signature on the disk and on each of its
// partitions: wipefs reports only a device's own signatures, so a filesystem inside a partition shows
// only when the partition is probed itself.
func ListSignatures(ctx context.Context, device string) ([]Signature, error) {
	// List the disk's partitions.
	devices := []string{device}
	out, err := runProbe(ctx, "lsblk", "--json", "--paths", "--output", "NAME,TYPE", device)
	if err != nil {
		return nil, err
	}
	var tree struct {
		BlockDevices []lsblkPartitions `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &tree); err != nil {
		return nil, fmt.Errorf("parse lsblk output failed, %w", err)
	}
	for _, node := range tree.BlockDevices {
		devices = append(devices, node.partitions()...)
	}

	// Read the signatures of the disk and of each partition.
	var signatures []Signature
	for _, name := range devices {
		out, err := runProbe(ctx, "wipefs", "--no-act", "--json", name)
		if err != nil {
			return nil, err
		}
		// A device without signatures may print nothing at all.
		if len(bytes.TrimSpace(out)) == 0 {
			continue
		}
		var listed struct {
			Signatures []Signature `json:"signatures"`
		}
		if err := json.Unmarshal(out, &listed); err != nil {
			return nil, fmt.Errorf("parse wipefs output failed, device=%q, %w", name, err)
		}
		signatures = append(signatures, listed.Signatures...)
	}
	return signatures, nil
}

type lsblkPartitions struct {
	Name     string            `json:"name"`
	Type     string            `json:"type"`
	Children []lsblkPartitions `json:"children"`
}

// partitions returns the partitions below the node.
func (n lsblkPartitions) partitions() []string {
	var names []string
	for _, child := range n.Children {
		if child.Type == "part" {
			names = append(names, child.Name)
		}
		names = append(names, child.partitions()...)
	}
	return names
}

func runProbe(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("run %s failed, %w: %s", name, err, bytes.TrimSpace(exitErr.Stderr))
		}
		return nil, fmt.Errorf("run %s failed, %w", name, err)
	}
	return out, nil
}
