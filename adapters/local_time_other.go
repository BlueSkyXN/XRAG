//go:build !darwin && !linux

package adapters

import (
	"io/fs"
	"time"
)

func localChangeTime(fs.FileInfo) time.Time { return time.Time{} }
