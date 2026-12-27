//go:build !windows

package link

import "os"

func sparse(*os.File) {} // every file is
