// Command delta 为一个平台目标生成 zstd 整包、来自历史版本的 AISBSD01 差分补丁与更新清单片段
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sync/errgroup"
)

type updateManifest struct {
	Tag     string                        `json:"tag"`
	Targets map[string]updateTargetAssets `json:"targets"`
}

type updateTargetAssets struct {
	Full   *updateFullAsset   `json:"full,omitempty"`
	Deltas []updateDeltaAsset `json:"deltas,omitempty"`
}

type updateFullAsset struct {
	Asset  string `json:"asset"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type updateDeltaAsset struct {
	From       string `json:"from"`
	FromSHA256 string `json:"from_sha256"`
	Asset      string `json:"asset"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

func main() {
	tag := flag.String("tag", "", "发行版本标签")
	target := flag.String("target", "", "平台目标，例如 windows-amd64")
	newPath := flag.String("new", "", "新版本可执行文件")
	fullPath := flag.String("full", "", "输出的 .zst 整包")
	level := flag.Int("level", 19, "zstd 级别")
	manifestPath := flag.String("manifest", "", "输出的更新清单片段")
	flag.Parse()
	if err := run(*tag, *target, *newPath, *fullPath, *level, *manifestPath, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run 并行生成整包与各历史版本的补丁，olds 每项为 <版本>=<可执行文件>，补丁写在整包所在目录
func run(tag, target, newPath, fullPath string, level int, manifestPath string, olds []string) error {
	newData, err := os.ReadFile(newPath)
	if err != nil {
		return err
	}
	assets := updateTargetAssets{Deltas: make([]updateDeltaAsset, len(olds))}
	var group errgroup.Group
	group.Go(func() error {
		packed, err := compressZstd(newData, level)
		if err != nil {
			return err
		}
		assets.Full = &updateFullAsset{Asset: filepath.Base(fullPath), SHA256: sha256Hex(newData), Size: int64(len(packed))}
		return writeAsset(fullPath, packed, len(newData))
	})
	for i, spec := range olds {
		group.Go(func() error {
			from, oldPath, _ := strings.Cut(spec, "=")
			oldData, err := os.ReadFile(oldPath)
			if err != nil {
				return err
			}
			patch, err := createBinaryDelta(oldData, newData, level)
			if err != nil {
				return err
			}
			name := fmt.Sprintf("aistudio2api-%s-to-%s-%s.bsz", from, tag, target)
			assets.Deltas[i] = updateDeltaAsset{From: from, FromSHA256: sha256Hex(oldData), Asset: name, SHA256: sha256Hex(patch), Size: int64(len(patch))}
			return writeAsset(filepath.Join(filepath.Dir(fullPath), name), patch, len(newData))
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(updateManifest{Tag: tag, Targets: map[string]updateTargetAssets{target: assets}}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(manifestPath, append(encoded, '\n'), 0o644)
}

func writeAsset(path string, data []byte, rawSize int) error {
	fmt.Printf("%s: %d -> %d B (%.1f%%)\n", filepath.Base(path), rawSize, len(data), float64(len(data))*100/float64(rawSize))
	return os.WriteFile(path, data, 0o644)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// createBinaryDelta 生成 AISBSD01 补丁：40 字节头后接 ctrl、diff、extra 三段 zstd 流
func createBinaryDelta(oldData, newData []byte, level int) ([]byte, error) {
	records := matchRecords(newMatchIndex(oldData), newData)
	var ctrl, diff, extra []byte
	for i, r := range records {
		next := r.oldPos + r.addLen
		if i+1 < len(records) {
			next = records[i+1].oldPos
		}
		ctrl = binary.LittleEndian.AppendUint64(ctrl, uint64(r.addLen))
		ctrl = binary.LittleEndian.AppendUint64(ctrl, uint64(r.extraLen))
		ctrl = binary.LittleEndian.AppendUint64(ctrl, uint64(next-r.oldPos-r.addLen))
		for j := range r.addLen {
			diff = append(diff, newData[r.newPos+j]-oldData[r.oldPos+j])
		}
		extra = append(extra, newData[r.newPos+r.addLen:r.newPos+r.addLen+r.extraLen]...)
	}
	streams := [3][]byte{ctrl, diff, extra}
	var group errgroup.Group
	for i := range streams {
		group.Go(func() (err error) {
			streams[i], err = compressZstd(streams[i], level)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	out := []byte("AISBSD01")
	out = binary.LittleEndian.AppendUint64(out, uint64(len(newData)))
	for _, stream := range streams {
		out = binary.LittleEndian.AppendUint64(out, uint64(len(stream)))
	}
	return append(out, bytes.Join(streams[:], nil)...), nil
}

// compressZstd 以系统 zstd 的全部核心压缩
func compressZstd(data []byte, level int) ([]byte, error) {
	cmd := exec.Command("zstd", fmt.Sprintf("-%d", level), "-T0", "-q", "-c")
	cmd.Stdin = bytes.NewReader(data)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("zstd -%d: %w (%s)", level, err, bytes.TrimSpace(errBuf.Bytes()))
	}
	return out.Bytes(), nil
}
