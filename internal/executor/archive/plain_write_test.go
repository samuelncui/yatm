package archive

import mediapkg "github.com/samuelncui/yatm/internal/media"

// plainWrite is the path naming and reservations of a fake write Session that names no taken path and
// reserves nothing.
type plainWrite struct{}

func (plainWrite) ReservePaths(func(path, relative string) (bool, error)) {}

func (plainWrite) Reservations() *mediapkg.Reservations { return new(mediapkg.Reservations) }
