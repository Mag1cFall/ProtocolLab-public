package main

import (
	"encoding/binary"
	"runtime"

	"golang.org/x/sync/errgroup"
)

// chunkSize 是新文件并行匹配的分块字节数，固定值使补丁与核数无关
const chunkSize = 8 << 20

// matchRecord 表示新文件 newPos 起的一段：addLen 字节与旧文件 oldPos 起的内容相近，其后 extraLen 字节照抄
type matchRecord struct {
	newPos, oldPos, addLen, extraLen int
}

// matchIndex 按八字节哈希索引旧文件的全部位置：head 为各哈希最后一次出现的位置加一，prev 为同一哈希上一次出现的位置加一，0 表示没有
type matchIndex struct {
	data []byte
	head []int32
	prev []int32
}

// matchDepth 是同一哈希下最多比较的位置数
const matchDepth = 64

func newMatchIndex(data []byte) *matchIndex {
	index := &matchIndex{data: data, head: make([]int32, 1<<24), prev: make([]int32, len(data)+1)}
	for i := range len(data) - 7 {
		slot := &index.head[hash8(data[i:])]
		index.prev[i+1] = *slot
		*slot = int32(i + 1)
	}
	return index
}

func hash8(b []byte) uint32 {
	return uint32(binary.LittleEndian.Uint64(b) * 0x9E3779B97F4A7C15 >> 40)
}

// longest 返回 target 在旧文件中最长匹配的长度与位置，不足八字节的匹配长度为 0
func (x *matchIndex) longest(target []byte) (length, pos int) {
	if len(target) < 8 {
		return 0, 0
	}
	next := x.head[hash8(target)]
	for range matchDepth {
		if next == 0 {
			break
		}
		at := int(next - 1)
		if n := commonPrefix(x.data[at:], target); n > length {
			length, pos = n, at
		}
		next = x.prev[next]
	}
	return length, pos
}

func commonPrefix(a, b []byte) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// matchRecords 按 bsdiff 的近似匹配把新文件切成首尾相接的记录
func matchRecords(index *matchIndex, newData []byte) []matchRecord {
	chunks := make([][]matchRecord, (len(newData)+chunkSize-1)/chunkSize)
	var group errgroup.Group
	group.SetLimit(runtime.GOMAXPROCS(0))
	for i := range chunks {
		group.Go(func() error {
			chunks[i] = matchChunk(index, newData, i*chunkSize, min((i+1)*chunkSize, len(newData)))
			return nil
		})
	}
	_ = group.Wait()
	var records []matchRecord
	for _, chunk := range chunks {
		records = append(records, chunk...)
	}
	return records
}

// matchChunk 对新文件 [start, end) 运行 bsdiff 扫描
func matchChunk(index *matchIndex, newData []byte, start, end int) []matchRecord {
	oldData := index.data
	same := func(newPos, oldPos int) bool {
		return oldPos >= 0 && oldPos < len(oldData) && oldData[oldPos] == newData[newPos]
	}
	var records []matchRecord
	scan, length, pos := start, 0, 0
	lastScan, lastPos, lastOffset := start, 0, -start
	for scan < end {
		score := 0
		scan += length
		for probe := scan; scan < end; scan++ {
			length, pos = index.longest(newData[scan:end])
			for ; probe < scan+length; probe++ {
				if same(probe, probe+lastOffset) {
					score++
				}
			}
			if (length == score && length != 0) || length > score+8 {
				break
			}
			if same(scan, scan+lastOffset) {
				score--
			}
		}
		if length == score && scan < end {
			continue
		}
		forward := extendForward(newData[lastScan:scan], oldData[lastPos:])
		backward := 0
		if scan < end {
			backward = extendBackward(newData[lastScan:scan], oldData[:pos])
		}
		if overlap := lastScan + forward - (scan - backward); overlap > 0 {
			best, score, keep := 0, 0, 0
			for i := range overlap {
				if same(scan-backward+i, lastPos+forward-overlap+i) {
					score++
				}
				if same(scan-backward+i, pos-backward+i) {
					score--
				}
				if score > best {
					best, keep = score, i+1
				}
			}
			forward += keep - overlap
			backward -= keep
		}
		records = append(records, matchRecord{newPos: lastScan, oldPos: lastPos, addLen: forward, extraLen: scan - backward - lastScan - forward})
		lastScan, lastPos, lastOffset = scan-backward, pos-backward, pos-scan
	}
	return records
}

// extendForward 返回从开头起使相同字节多于不同字节的最佳长度
func extendForward(a, b []byte) int {
	score, best, length := 0, 0, 0
	for i := range min(len(a), len(b)) {
		if a[i] == b[i] {
			score++
		}
		if score*2-(i+1) > best*2-length {
			best, length = score, i+1
		}
	}
	return length
}

// extendBackward 返回从末尾向前使相同字节多于不同字节的最佳长度
func extendBackward(a, b []byte) int {
	score, best, length := 0, 0, 0
	for i := 1; i <= min(len(a), len(b)); i++ {
		if a[len(a)-i] == b[len(b)-i] {
			score++
		}
		if score*2-i > best*2-length {
			best, length = score, i
		}
	}
	return length
}
