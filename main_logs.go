//go:build !no_logs

package main

import (
	"flashcat.cloud/categraf/logs/preview"
	"os"
)

func runLogs(args []string) int { return preview.Run(args, os.Stdin, os.Stdout, os.Stderr) }
