package conversations

import (
	"bufio"
	"bytes"
	"io"
)

// lineReader yields the lines of r like bufio.Scanner with bufio.ScanLines
// (trailing "\n" and one "\r" removed; the slice is valid until the next
// Scan), except that a line longer than max is drained and skipped instead of
// ending the scan with bufio.ErrTooLong. It never holds more than max bytes of
// one line. Every JSONL reader in this package uses it, so one oversized
// record (a large base64 tool result, say) cannot fail a whole file.
type lineReader struct {
	br       *bufio.Reader
	max      int
	buf      []byte
	line     []byte
	consumed int64
	skipped  int
	err      error
	done     bool

	// OnSkip, when set, is called for each skipped line with the stream
	// offset just past it and whether it ended in "\n". An unterminated
	// skipped line is the last line of the stream, possibly still being
	// written.
	OnSkip func(offset int64, terminated bool)
}

func newLineReader(r io.Reader, max int) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, 64*1024), max: max}
}

// Scan advances to the next line within the cap, skipping any over it.
func (l *lineReader) Scan() bool {
	for !l.done {
		l.buf = l.buf[:0]
		over := false
		terminated := false
		for {
			frag, err := l.br.ReadSlice('\n')
			l.consumed += int64(len(frag))
			if !over {
				if len(l.buf)+len(bytes.TrimSuffix(frag, []byte("\n"))) > l.max {
					over = true
					l.buf = l.buf[:0]
				} else {
					l.buf = append(l.buf, frag...)
				}
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil {
				l.done = true
				if err != io.EOF {
					l.err = err
					return false
				}
			} else {
				terminated = true
			}
			break
		}
		if over {
			l.skipped++
			if l.OnSkip != nil {
				l.OnSkip(l.consumed, terminated)
			}
			continue
		}
		if l.done && len(l.buf) == 0 {
			return false
		}
		line := bytes.TrimSuffix(l.buf, []byte("\n"))
		l.line = bytes.TrimSuffix(line, []byte("\r"))
		return true
	}
	return false
}

// Bytes returns the current line without its terminator.
func (l *lineReader) Bytes() []byte { return l.line }

// Offset is the number of stream bytes consumed through the end of the
// current (or last skipped) line, terminator included.
func (l *lineReader) Offset() int64 { return l.consumed }

// Err returns the first read error other than io.EOF.
func (l *lineReader) Err() error { return l.err }

// Skipped is the number of lines skipped for exceeding the cap.
func (l *lineReader) Skipped() int { return l.skipped }
