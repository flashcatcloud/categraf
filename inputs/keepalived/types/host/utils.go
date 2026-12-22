package host

import (
	"bytes"
	"encoding/json"

	"flashcat.cloud/categraf/pkg/logx"
)

func parseSigNum(sigNum bytes.Buffer, sigString string) int64 {
	var signum int64
	if err := json.Unmarshal(sigNum.Bytes(), &signum); err != nil {
		logx.Error("Error parsing signum result",
			"signal", sigString,
			"signum", sigNum.String(),
			"error", err,
		)
		return -1
	}

	return signum
}
