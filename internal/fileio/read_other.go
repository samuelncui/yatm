//go:build !linux

package fileio

// openNoAtime has no portable equivalent outside Linux; the flag is absent there.
const openNoAtime = 0
