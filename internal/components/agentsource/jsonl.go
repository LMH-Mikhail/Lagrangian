package agentsource

import (
	"bufio"
	"io"
	"strings"
)

// ReadLinesBounded streams lines from r without aborting on oversized lines
// (such as embedded screenshots or compaction snapshots). Lines longer than
// maxLineBytes are drained safely and skipped so subsequent lines continue to parse.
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
