//go:build !linux

package service

import "os"

// syncfsPath 在非 Linux 平台退化为对目录 fsync。
//
// 生产只在 Linux 容器里跑；保留这个实现是为了让本地 macOS/Windows 开发
// 也能编译通过。目录 fsync 不覆盖文件数据，这里只作尽力而为的兜底。
func syncfsPath(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
