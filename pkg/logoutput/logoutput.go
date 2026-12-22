// Package logoutput owns the destination and the level of the process log so
// that a configuration reload can replace them.
package logoutput

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
)

var state struct {
	sync.Mutex
	initialized bool
	active      config.Log
	closer      io.Closer
	fallback    string
}

// SetFileFallback makes stdout, stderr and an empty file name write to name,
// for a Windows service without a console. Call it before Init.
func SetFileFallback(name string) {
	state.Lock()
	defer state.Unlock()
	state.fallback = name
}

// Init directs the process log according to c. The level is set at startup
// by the caller, which knows about --debug.
func Init(c config.Log) {
	state.Lock()
	defer state.Unlock()
	state.initialized = true
	apply(destination(c))
}

// destination drops the fields that do not select or rotate the file.
func destination(c config.Log) config.Log {
	c.Level = ""
	return c
}

func target(c config.Log) string {
	switch c.FileName {
	case "", "stdout", "stderr":
		if state.fallback != "" {
			return state.fallback
		}
	}
	return c.FileName
}

func apply(c config.Log) {
	var w io.Writer
	var closer io.Closer
	switch name := target(c); name {
	case "", "stdout":
		w = os.Stdout
	case "stderr":
		w = os.Stderr
	default:
		l := &lumberjack.Logger{
			Filename:   name,
			MaxSize:    c.MaxSize,
			MaxAge:     c.MaxAge,
			MaxBackups: c.MaxBackups,
			LocalTime:  c.LocalTime,
			Compress:   c.Compress,
		}
		w, closer = l, l
	}
	logx.SetOutput(w)
	if state.closer != nil {
		_ = state.closer.Close()
	}
	state.active, state.closer = c, closer
}

// Prepare checks that the log file of next can be created. commit switches the
// process log to it and to level; an unchanged destination keeps the open
// file. Before Init, for example in tests or in a Windows console, only the
// level changes.
func Prepare(next config.Log, level slog.Level) (commit func(), err error) {
	next = destination(next)
	state.Lock()
	keep := !state.initialized || state.active == next
	name := target(next)
	state.Unlock()
	if keep {
		return func() { logx.SetLevel(level) }, nil
	}
	if name != "stdout" && name != "stderr" && name != "" {
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return nil, fmt.Errorf("cannot create the directory of log.file_name: %w", err)
		}
		f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return nil, fmt.Errorf("cannot open log.file_name: %w", err)
		}
		_ = f.Close()
	}
	return func() {
		state.Lock()
		defer state.Unlock()
		if prev := target(state.active); prev != name {
			logx.Infof("process log continues in %s", name)
		}
		apply(next)
		logx.SetLevel(level)
	}, nil
}
