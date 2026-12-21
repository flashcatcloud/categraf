//go:build !no_logs && windows

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package file

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"flashcat.cloud/categraf/logs/decoder"
	"flashcat.cloud/categraf/pkg/logx"
)

// setup sets up the file tailer
func (t *Tailer) setup(offset int64, whence int) error {
	fullpath, err := filepath.Abs(t.file.Path)
	if err != nil {
		return err
	}
	t.fullpath = fullpath

	// adds metadata to enable users to filter logs by filename
	t.tags = t.buildTailerTags()

	logx.Debugf("Opening %v", t.fullpath)
	f, err := openFile(t.fullpath)
	if err != nil {
		return err
	}
	t.fileID = fileIDOf(f)
	offset = t.resumeOffset(f, offset, whence)
	filePos, err := f.Seek(offset, whence)
	if err != nil {
		f.Close()
		return err
	}

	// Keep this handle open for rotation detection and to drain the old file
	// after it has been renamed. Normal reads open the path briefly so they
	// keep following the current file.
	t.osFile = f
	t.fileID = fileIDOf(f)
	t.SetReadOffset(filePos)
	t.SetDecodedOffset(filePos)

	return nil
}

func (t *Tailer) readAvailable() (int, error) {
	if t.shouldStopReading() {
		return 0, errTailerStopped
	}
	if t.IsRotated() && t.osFile != nil {
		return t.readFromFile(t.osFile, false)
	}

	f, err := openFile(t.fullpath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	return t.readFromFile(f, true)
}

func (t *Tailer) readFromFile(f *os.File, resetOffsetOnTruncate bool) (int, error) {
	st, err := f.Stat()
	if err != nil {
		logx.Warnf("Error stat()ing file %v", err)
		return 0, err
	}

	sz := st.Size()
	offset := t.GetReadOffset()
	if resetOffsetOnTruncate && sz == 0 {
		logx.Debug("File size now zero, resetting offset")
		t.SetReadOffset(0)
		t.SetDecodedOffset(0)
	} else if resetOffsetOnTruncate && sz < offset {
		logx.Debug("Offset off end of file, resetting")
		t.SetReadOffset(0)
		t.SetDecodedOffset(0)
	}
	if _, err := f.Seek(t.GetReadOffset(), io.SeekStart); err != nil {
		logx.Warnf("Error seeking file %v", err)
		return 0, err
	}
	handedBytes := 0

	for {
		if t.shouldStopReading() {
			return handedBytes, errTailerStopped
		}
		inBuf := make([]byte, 4096)
		n, err := f.Read(inBuf)
		if n > 0 {
			if t.forceStopCtx.Err() != nil {
				t.recordUnhandedBytes(int64(n))
				return handedBytes, errTailerStopped
			}
			select {
			case t.decoder.InputChan <- decoder.NewInput(inBuf[:n]):
				t.incrementReadOffset(n)
				handedBytes += n
			case <-t.forceStopCtx.Done():
				t.recordUnhandedBytes(int64(n))
				return handedBytes, errTailerStopped
			}
		}
		if err != nil {
			return handedBytes, err
		}
		if n == 0 {
			return handedBytes, nil
		}
	}
}

// read lets the tailer tail the content of a file until it is closed. The
// windows version open and close the file between each call to 'read'. This is
// needed in order not to block the file and prevent the user from renaming it.
func (t *Tailer) read() (int, error) {
	n, err := t.readAvailable()
	if errors.Is(err, errTailerStopped) {
		return n, errTailerStopped
	}
	if err == io.EOF || os.IsNotExist(err) {
		return n, nil
	} else if err != nil {
		if source := t.source.Load(); source != nil {
			source.Status.Error(err)
		}
		return n, fmt.Errorf("Err: %s", err)
	}
	return n, nil
}
