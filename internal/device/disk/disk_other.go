//go:build !linux

package disk

import "context"

type none struct{}

// New returns a provider that lists nothing, since hard disks are only found on Linux.
func New() Provider { return none{} }

func (none) List(context.Context) ([]Disk, error) { return nil, nil }

func (none) Signatures(ctx context.Context, device string) ([]Signature, error) {
	return nil, ErrNotFound
}

func (none) Check(_ context.Context, device string) (Disk, error) {
	return Disk{}, ErrNotFound
}
