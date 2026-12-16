//go:build !no_logs && !windows

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package file

import (
	"fmt"
	"io"
	"log"
	"path/filepath"

	"flashcat.cloud/categraf/logs/decoder"
	"flashcat.cloud/categraf/logs/util"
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

	if util.Debug() {
		log.Println("I! Opening", t.file.Path, "for tailer key", t.file.GetScanKey())
	}
	f, err := openFile(fullpath)
	if err != nil {
		return err
	}

	t.osFile = f
	t.fileID = fileIDOf(f)
	offset = t.resumeOffset(f, offset, whence)
	ret, _ := f.Seek(offset, whence)
	t.SetReadOffset(ret)
	t.SetDecodedOffset(ret)

	return nil
}

// read lets the tailer tail the content of a file
// until it is closed or the tailer is stopped.
func (t *Tailer) read() (int, error) {
	if t.shouldStopReading() {
		return 0, errTailerStopped
	}
	// keep reading data from file
	inBuf := make([]byte, 4096)
	n, err := t.osFile.Read(inBuf)
	if n > 0 {
		if t.forceStopCtx.Err() != nil {
			t.recordUnhandedBytes(int64(n))
			return 0, errTailerStopped
		}
		select {
		case t.decoder.InputChan <- decoder.NewInput(inBuf[:n]):
			t.incrementReadOffset(n)
		case <-t.forceStopCtx.Done():
			t.recordUnhandedBytes(int64(n))
			return 0, errTailerStopped
		}
	}
	if err != nil && err != io.EOF {
		// an unexpected error occurred, stop the tailer
		if source := t.source.Load(); source != nil {
			source.Status.Error(err)
		}
		return n, fmt.Errorf("unexpected error occurred while reading file: %v", err)
	}
	return n, nil
}
