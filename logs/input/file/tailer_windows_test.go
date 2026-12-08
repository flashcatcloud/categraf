//go:build !no_logs && windows

package file

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"flashcat.cloud/categraf/logs/decoder"
	"flashcat.cloud/categraf/logs/parser"
)

func TestWindowsReadHandlesTruncationInPlace(t *testing.T) {
	for _, emptyPoll := range []bool{false, true} {
		name := "shorter rewrite"
		if emptyPoll {
			name = "empty poll before rewrite"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "truncate.log")
			before := "long-line-before-truncation\n"
			writeTestFile(t, path, []byte(before))
			src := newTestFileSource(path)
			// Drive reads synchronously without a polling goroutine. Buffer the
			// decoder output so truncation, reading, and rotation checks have an
			// explicit order independent of downstream scheduling.
			decoded := make(chan *decoder.Message, 1)
			handler := decoder.NewSingleLineHandler(decoded, 1024)
			lineParser := decoder.NewSingleLineParser(parser.NoopParser, handler)
			dec := decoder.New(make(chan *decoder.Input, 1), decoded, lineParser, 1024, &decoder.NewLineMatcher{}, &decoder.DetectedPattern{})
			dec.Start()
			defer dec.Stop()
			tailer := NewTailer(nil, NewFile(path, src, false), time.Millisecond, dec)
			defer tailer.Stop()
			decodedOffset := func() int64 {
				tailer.decodedOffsetMu.Lock()
				defer tailer.decodedOffsetMu.Unlock()
				return tailer.decodedOffset
			}
			if err := tailer.setup(int64(len(before)), io.SeekStart); err != nil {
				t.Fatal(err)
			}
			defer tailer.osFile.Close()

			if emptyPoll {
				writeTestFile(t, path, nil)
				if n, err := tailer.read(); n != 0 || err != nil {
					t.Fatalf("empty poll: n=%d err=%v", n, err)
				}
				if tailer.GetReadOffset() != 0 || decodedOffset() != 0 {
					t.Fatal("empty poll did not reset offsets")
				}
			}
			after := "after-trunc\n"
			writeTestFile(t, path, []byte(after))
			if !emptyPoll {
				rotated, err := DidRotate(tailer.osFile, tailer.GetReadOffset())
				if err != nil || !rotated {
					t.Fatalf("scan before read should detect truncation: rotated=%v err=%v", rotated, err)
				}
			}
			if n, err := tailer.read(); n != len(after) || err != nil {
				t.Fatalf("read shorter file: n=%d err=%v", n, err)
			}
			select {
			case output := <-dec.OutputChan:
				if string(output.Content) != "after-trunc" {
					t.Fatalf("unexpected decoded content: %q", output.Content)
				}
			case <-time.After(time.Second):
				t.Fatal("truncated file was not decoded")
			}
			if tailer.GetReadOffset() != int64(len(after)) || decodedOffset() != 0 {
				t.Fatal("read did not rewind offsets before handing off new content")
			}
			if rotated, err := DidRotate(tailer.osFile, tailer.GetReadOffset()); rotated || err != nil {
				t.Fatalf("scan after read should keep the same tailer: rotated=%v err=%v", rotated, err)
			}
		})
	}
}
