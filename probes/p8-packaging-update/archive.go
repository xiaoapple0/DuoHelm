package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// 本文件是探针自己的“安装器”与“发布物扫描器”：它不复用产品里的解压器（internal/update）与验包脚本（packaging/verify-no-probes.mjs），
// 这样探针对安装与“不含 probes/”的结论是独立于被测实现的第二份判定。

const (
	maxExtractBytes   = 4 << 30 // 解压总字节上限
	maxExtractEntries = 200000
)

// forbiddenNames 是不得出现在发布物里的探针 / 发布方工具文件名（忽略大小写与一个 .exe 后缀）。
// 与 packaging/lib/validate.mjs 的 FORBIDDEN_NAMES 同源思路，但这里是探针自己维护的独立清单。
var forbiddenNames = map[string]bool{
	"check71": true, "check72": true, "check74": true, "mock-daemon": true, "duohelm-sign": true,
	"p1-local-ipc": true, "p2-process-tree": true, "p3-secret-store": true, "p6-gateway-sim": true,
	"p7-desktop-shell": true, "p8-packaging-update": true, "p9-cli-tui": true, "p10-remote-web": true,
}

// forbiddenPath 返回 name（归档条目名或相对路径）违规的原因，合规返回空串。
// 判定：任一路径段（两种分隔符、忽略大小写、忽略末尾的点与空格）等于 probes，或等于 forbiddenNames 里的名字（可带 .exe）。
func forbiddenPath(name string) string {
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		s := strings.ToLower(strings.TrimRight(seg, ". "))
		if s == "probes" {
			return "含 probes/ 路径段"
		}
		if forbiddenNames[strings.TrimSuffix(s, ".exe")] {
			return fmt.Sprintf("含探针或发布方工具名 %q", seg)
		}
	}
	return ""
}

// scanNames 对一组条目名逐条判定，返回违规描述与扫描过的条目数。
func scanNames(names []string) (violations []string, scanned int) {
	for _, n := range names {
		scanned++
		if why := forbiddenPath(n); why != "" {
			violations = append(violations, n+"："+why)
		}
	}
	return violations, scanned
}

// archiveNames 只读出压缩包（.tar.gz / .tgz / .zip）的全部条目名，不解压。
func archiveNames(src string) ([]string, error) {
	switch {
	case strings.HasSuffix(src, ".zip"):
		zr, err := zip.OpenReader(src)
		if err != nil {
			return nil, err
		}
		defer func() { _ = zr.Close() }()
		var out []string
		for _, f := range zr.File {
			out = append(out, f.Name)
		}
		return out, nil
	case strings.HasSuffix(src, ".tar.gz"), strings.HasSuffix(src, ".tgz"):
		f, err := os.Open(src)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		tr := tar.NewReader(gz)
		var out []string
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			if err != nil {
				return nil, err
			}
			out = append(out, h.Name)
		}
	}
	return nil, fmt.Errorf("不支持的压缩包格式 %q（只支持 .tar.gz 与 .zip）", filepath.Base(src))
}

// scanTree 扫描目录树（不跟随符号链接），返回违规与扫描过的条目数。
func scanTree(root string) (violations []string, scanned int, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		scanned++
		if why := forbiddenPath(filepath.ToSlash(rel)); why != "" {
			violations = append(violations, filepath.ToSlash(rel)+"："+why)
		}
		return nil
	})
	return violations, scanned, err
}

// safeEntryName 校验归档条目名：不得为空、绝对路径、含 .. 或反斜杠 / 冒号，返回清理后的相对路径（正斜杠）。
func safeEntryName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("条目名 %q 不合法", name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("条目名 %q 越出目标目录", name)
	}
	return clean, nil
}

// extractArchive 把压缩包解到 dst（必须不存在或为空目录），返回唯一的顶层目录名。
// 拒绝符号链接、硬链接、设备文件、路径穿越、多个顶层条目与超限；文件权限只保留“是否可执行”。
func extractArchive(src, dst string) (top string, err error) {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return "", err
	}
	var total int64
	entries := 0
	tops := map[string]bool{}
	place := func(name string, mode fs.FileMode, open func() (io.ReadCloser, error)) error {
		clean, err := safeEntryName(strings.TrimSuffix(name, "/"))
		if err != nil {
			return err
		}
		entries++
		if entries > maxExtractEntries {
			return fmt.Errorf("条目数超过 %d", maxExtractEntries)
		}
		tops[strings.SplitN(clean, "/", 2)[0]] = true
		target := filepath.Join(dst, filepath.FromSlash(clean))
		switch {
		case mode.IsDir():
			return os.MkdirAll(target, 0o755)
		case mode.IsRegular():
		default:
			return fmt.Errorf("条目 %q 不是普通文件或目录（%v）：拒绝符号链接、硬链接与设备文件", name, mode.Type())
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		perm := fs.FileMode(0o644)
		if mode&0o111 != 0 {
			perm = 0o755
		}
		rc, err := open()
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			return err
		}
		n, cerr := io.Copy(out, io.LimitReader(rc, maxExtractBytes-total+1))
		total += n
		if clerr := out.Close(); cerr == nil {
			cerr = clerr
		}
		if cerr != nil {
			return cerr
		}
		if total > maxExtractBytes {
			return fmt.Errorf("解压总字节超过 %d", int64(maxExtractBytes))
		}
		return os.Chmod(target, perm)
	}
	switch {
	case strings.HasSuffix(src, ".zip"):
		zr, err := zip.OpenReader(src)
		if err != nil {
			return "", err
		}
		defer func() { _ = zr.Close() }()
		for _, f := range zr.File {
			f := f
			if err := place(f.Name, f.Mode(), f.Open); err != nil {
				return "", err
			}
		}
	case strings.HasSuffix(src, ".tar.gz"), strings.HasSuffix(src, ".tgz"):
		f, err := os.Open(src)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", err
		}
		defer func() { _ = gz.Close() }()
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", err
			}
			mode := h.FileInfo().Mode()
			switch h.Typeflag {
			case tar.TypeReg, tar.TypeDir:
			default:
				return "", fmt.Errorf("条目 %q 类型 %q 不允许（符号链接、硬链接与设备文件一律拒绝）", h.Name, string(h.Typeflag))
			}
			if err := place(h.Name, mode, func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }); err != nil {
				return "", err
			}
		}
	default:
		return "", fmt.Errorf("不支持的压缩包格式 %q", filepath.Base(src))
	}
	if len(tops) != 1 {
		return "", fmt.Errorf("压缩包必须恰有一个顶层目录，实际 %d 个", len(tops))
	}
	for t := range tops {
		top = t
	}
	if st, err := os.Stat(filepath.Join(dst, top)); err != nil || !st.IsDir() {
		return "", fmt.Errorf("顶层条目 %q 不是目录", top)
	}
	return top, nil
}
