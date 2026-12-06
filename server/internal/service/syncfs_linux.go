//go:build linux

package service

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncfsPath 把 dir 所在文件系统的脏页一次性刷盘。
//
// 用 syncfs 而不是对目录 fsync：目录 fsync 只保证目录项持久化，不刷文件
// 数据；syncfs 覆盖整个文件系统上的数据与元数据，正好对应「一批上传一起刷」。
func syncfsPath(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}
