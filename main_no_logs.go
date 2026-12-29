//go:build no_logs

package main

import (
	"fmt"
	"os"
)

func runLogs([]string) int {
	fmt.Fprintln(os.Stderr, "log collection is disabled in this build")
	return 2
}
