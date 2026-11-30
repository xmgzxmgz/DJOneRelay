// mkmanifest —— 生成刷机载荷的 MANIFEST.json（size + sha256 清单）。
//
// 用法: mkmanifest [目录]   （默认当前目录）
// 输出: 目录下 MANIFEST.json
//
// 网页直刷会下载该清单，逐文件校验 sha256 后再推入模块，防传输损坏。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type fileEntry struct {
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

func main() {
	dir := "."
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	files := map[string]fileEntry{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || info.Name() == "MANIFEST.json" {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, ".") {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return err
		}
		files[rel] = fileEntry{Size: int(n), SHA256: hex.EncodeToString(h.Sum(nil))}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "walk:", err)
		os.Exit(1)
	}
	out := map[string]any{
		"kind":  "modemrelay-payload",
		"files": files,
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b, _ := json.MarshalIndent(out, "", " ")
	if err := os.WriteFile(filepath.Join(dir, "MANIFEST.json"), b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
	fmt.Println("MANIFEST.json written,", len(files), "files")
}
