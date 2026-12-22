//go:build windows || plan9 || js

package main

import "os"

// fileID 在无 inode 的平台上退化为 0（仅依赖 size/mtime 判断变化）。
func fileID(fi os.FileInfo) uint64 { return 0 }
