//go:build windows

package apistate

import "os"

// Windows 上不设置也不校验 NTFS DACL（已知限制，见包注释）。
func restrictFile(*os.File) error { return nil }

func checkFilePerm(os.FileInfo) error { return nil }

func syncDir(string) {}
