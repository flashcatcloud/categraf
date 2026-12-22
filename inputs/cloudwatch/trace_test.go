package cloudwatch

import (
	"log/slog"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwClient "github.com/aws/aws-sdk-go-v2/service/cloudwatch"

	"flashcat.cloud/categraf/pkg/logx"
)

// debug_mode traces are requested only while the process log is at debug.
func TestTraceOptionsFollowLevel(t *testing.T) {
	prev := logx.GetLevel()
	t.Cleanup(func() { logx.SetLevel(prev) })
	ins := &Instance{logMode: aws.LogRequestWithBody | aws.LogResponseWithBody}
	for _, tc := range []struct {
		level slog.Level
		want  aws.ClientLogMode
	}{{slog.LevelInfo, 0}, {slog.LevelDebug, ins.logMode}, {slog.LevelInfo, 0}} {
		logx.SetLevel(tc.level)
		var o cwClient.Options
		ins.traceOptions(&o)
		if o.ClientLogMode != tc.want {
			t.Fatalf("level %v: log mode %v, want %v", tc.level, o.ClientLogMode, tc.want)
		}
	}
}
