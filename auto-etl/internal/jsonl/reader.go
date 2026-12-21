// Package jsonl reads newline-delimited records with no line-length cap.
//
// Session files written by coding agents can hold a single line of many
// megabytes (a large file read inline, a long tool output). A bufio.Scanner
// with a fixed buffer stops at such a line with bufio.ErrTooLong, which used to
// drop the whole file. Reader grows its buffer to fit any line instead, so the
// only limit is memory.
//
// Every parser that reads a JSONL Session file (Claude, Codex) uses this
// reader, so the behaviour on long, torn and unterminated lines is the same
// everywhere.
package jsonl

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// Reader returns one line at a time from an io.Reader.
//
// A line is the bytes up to a '\n', without it and without a '\r' just before it.
// A last line with no trailing newline is returned like any other. Blank lines
// are returned too (as empty slices): the caller decides what they mean, and
// line indexes stay equal to the file's line numbers minus one.
type Reader struct {
	r     *bufio.Reader
	buf   []byte
	index int // index of the next line to return
}

// NewReader returns a Reader over r.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 64*1024), index: 0}
}

// Next returns the next line and its 0-based index in the input. At the end of
// the input it returns io.EOF. Any other error is a read error from the
// underlying reader; the line read so far is not returned with it.
//
// The returned slice is only valid until the next call to Next.
func (r *Reader) Next() (line []byte, index int, err error) {
	r.buf = r.buf[:0]
	for {
		chunk, err := r.r.ReadSlice('\n')
		r.buf = append(r.buf, chunk...)
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue // a line longer than the buffer: keep reading it
		}
		if errors.Is(err, io.EOF) {
			if len(r.buf) == 0 {
				return nil, r.index, io.EOF
			}
			break // last line, no trailing newline
		}
		return nil, r.index, err
	}
	line = r.buf
	if bytes.HasSuffix(line, []byte{'\n'}) {
		line = bytes.TrimSuffix(line[:len(line)-1], []byte{'\r'})
	}
	index = r.index
	r.index++
	return line, index, nil
}
