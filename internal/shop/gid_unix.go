//go:build unix

package shop

import (
	"os"
	"strconv"
	"syscall"
)

func fileGID(p string) (string, bool) {
	st, err := os.Stat(p)
	if err != nil {
		return "", false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return strconv.FormatUint(uint64(sys.Gid), 10), true
}
