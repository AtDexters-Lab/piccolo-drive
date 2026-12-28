//go:build !windows

package link

import "os"

func sparse(*os.File) {} // every file is

// openLoosely opens a file to read it, without standing in anybody's way.
func openLoosely(name string) (*os.File, error) { return os.Open(name) }
