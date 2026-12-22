// 文件职责：提供面向 Agent 对话日志（JSONL/NDJSON）的有界流式按行读取工具，
// 防止日志中混入超大单行（如内嵌 Base64 截图或上下文压缩快照）导致扫描器报 ErrTooLong 并中断整份会话解析。
package agentsource

import (
	"bufio"
	"io"
	"strings"
)

// ReadLinesBounded 以固定上界（默认 8 MiB）流式读取 r 中的每一行并回调 fn。
// 之所以不使用 bufio.Scanner，是因为单行超限时 Scanner 会直接终止读取；
// 本函数通过 ReadSlice('\n') 配合 tooLong 状态安全排空超长行，确保后续有效 JSONL 记录可继续解析。
func ReadLinesBounded(r io.Reader, maxLineBytes int, fn func(line string)) {
	if maxLineBytes <= 0 {
		maxLineBytes = 8 * 1024 * 1024
	}
	br := bufio.NewReaderSize(r, 64*1024)
	var buf []byte
	tooLong := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(chunk) > maxLineBytes {
				tooLong = true
				buf = buf[:0]
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == nil {
			if !tooLong {
				if s := strings.TrimSpace(string(buf)); s != "" {
					fn(s)
				}
			}
			buf = buf[:0]
			tooLong = false
			continue
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if !tooLong && len(buf) > 0 {
				if s := strings.TrimSpace(string(buf)); s != "" {
					fn(s)
				}
			}
			return
		}
		return
	}
}
