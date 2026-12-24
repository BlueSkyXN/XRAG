package adapters

import (
	"io/fs"
	"syscall"
	"time"
)

func localChangeTime(info fs.FileInfo) time.Time {
	stamp := info.Sys().(*syscall.Stat_t).Ctim
	return time.Unix(stamp.Unix())
}
