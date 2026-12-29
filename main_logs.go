//go:build !no_logs

package main

import (
	"os"

	"flashcat.cloud/categraf/logs/preview"
)

func runLogs(args []string) int { return preview.Run(args, os.Stdin, os.Stdout, os.Stderr) }
