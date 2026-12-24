package adapter

import (
	"bufio"
	"io"
)

// maxAdapterLineBytes caps any single JSON-RPC / JSONL stdout line retained in memory.
// Lines larger than this limit (e.g. runaway command dumps) are drained and skipped
// instead of OOMing the daemon or aborting a successful turn.
const maxAdapterLineBytes = 16 << 20 // 16 MiB

// maxRetainedLineBufCap bounds the reusable scratch buffer kept between calls
// so a single large line does not pin megabytes of heap for the rest of the session.
const maxRetainedLineBufCap = 256 << 10 // 256 KiB

type boundedLineReader struct {
	br      *bufio.Reader
	maxLine int
	buf     []byte
}

func newBoundedLineReader(r io.Reader, maxLine int) *boundedLineReader {
	if maxLine <= 0 {
		maxLine = maxAdapterLineBytes
	}
	return &boundedLineReader{
		br:      bufio.NewReaderSize(r, 64*1024),
		maxLine: maxLine,
	}
}

// readLine returns the next newline-delimited line (or final line at EOF).
// The returned slice is only valid until the next call to readLine.
// When a line exceeds maxLine, readLine drains through the next '\n' (or EOF)
// without retaining the bytes and returns (nil, true, err).
func (r *boundedLineReader) readLine() ([]byte, bool, error) {
	if cap(r.buf) > maxRetainedLineBufCap {
		r.buf = nil
	}

	frag, err := r.br.ReadSlice('\n')
	if err == nil {
		if len(frag) > r.maxLine {
			return nil, true, nil
		}
		return frag, false, nil
	}
	if err == io.EOF {
		if len(frag) > r.maxLine {
			return nil, true, io.EOF
		}
		return frag, false, io.EOF
	}
	if err != bufio.ErrBufferFull {
		return frag, false, err
	}

	r.buf = r.buf[:0]
	for {
		if len(r.buf)+len(frag) > r.maxLine {
			r.buf = nil
			for err == bufio.ErrBufferFull {
				_, err = r.br.ReadSlice('\n')
			}
			return nil, true, err
		}
		r.buf = append(r.buf, frag...)
		if err != bufio.ErrBufferFull {
			return r.buf, false, err
		}
		frag, err = r.br.ReadSlice('\n')
	}
}
