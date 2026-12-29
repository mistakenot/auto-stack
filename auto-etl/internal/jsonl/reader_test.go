package jsonl

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func readAll(t *testing.T, r io.Reader) []string {
	t.Helper()
	rd := NewReader(r)
	var out []string
	for {
		line, idx, err := rd.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if idx != len(out) {
			t.Fatalf("index %d, want %d", idx, len(out))
		}
		out = append(out, string(line))
	}
}

func TestReaderSplitsLines(t *testing.T) {
	got := readAll(t, strings.NewReader("a\r\n\nb\nc"))
	want := []string{"a", "", "b", "c"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReaderEmptyInput(t *testing.T) {
	if got := readAll(t, strings.NewReader("")); len(got) != 0 {
		t.Fatalf("got %q from empty input", got)
	}
	if got := readAll(t, strings.NewReader("\n")); len(got) != 1 || got[0] != "" {
		t.Fatalf("got %q from a lone newline, want one blank line", got)
	}
}

// A line far over the old 1 MB scanner cap comes back whole, and the lines
// around it are unaffected.
func TestReaderHasNoLineCap(t *testing.T) {
	long := strings.Repeat("x", 5*1024*1024)
	got := readAll(t, strings.NewReader("first\n"+long+"\nlast"))
	if len(got) != 3 || got[0] != "first" || got[1] != long || got[2] != "last" {
		t.Fatalf("got %d lines (lengths %v)", len(got), lengths(got))
	}
}

// One-byte reads exercise every buffer boundary.
func TestReaderOneByteReads(t *testing.T) {
	in := "alpha\n" + strings.Repeat("y", 70*1024) + "\r\nomega"
	got := readAll(t, iotest.OneByteReader(strings.NewReader(in)))
	if len(got) != 3 || got[0] != "alpha" || len(got[1]) != 70*1024 || got[2] != "omega" {
		t.Fatalf("got lengths %v", lengths(got))
	}
}

func TestReaderReturnsReadErrors(t *testing.T) {
	boom := errors.New("boom")
	rd := NewReader(io.MultiReader(strings.NewReader("ok\npartial"), iotest.ErrReader(boom)))
	if line, _, err := rd.Next(); err != nil || string(line) != "ok" {
		t.Fatalf("first line = %q, %v", line, err)
	}
	if _, _, err := rd.Next(); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}

func FuzzReader(f *testing.F) {
	f.Add([]byte("a\nb\r\n\nc"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, in []byte) {
		rd := NewReader(bytes.NewReader(in))
		var joined [][]byte
		for {
			line, _, err := rd.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			joined = append(joined, append([]byte(nil), line...))
		}
		// Joining the lines back gives the input, with CRLF read as LF and
		// one final newline dropped.
		want := bytes.ReplaceAll(in, []byte("\r\n"), []byte("\n"))
		want = bytes.TrimSuffix(want, []byte("\n"))
		if got := bytes.Join(joined, []byte("\n")); !bytes.Equal(got, want) {
			t.Fatalf("round trip: got %q, want %q", got, want)
		}
	})
}

func lengths(ss []string) []int {
	n := make([]int, len(ss))
	for i, s := range ss {
		n[i] = len(s)
	}
	return n
}
