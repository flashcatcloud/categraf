package manager

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
	cms "github.com/alibabacloud-go/cms-20190101/v8/client"
	"github.com/alibabacloud-go/tea/tea"
)

// The request log runs for every request, before its error is checked, so
// missing fields must not panic.
func TestRequestDebugLogMissingFields(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	m := &Manager{}
	m.requestDebugLog(&cms.DescribeMetricListRequest{}, nil, 1, time.Millisecond)
	m.requestDebugLog(&cms.DescribeMetricListRequest{}, &cms.DescribeMetricListResponse{}, 2, time.Millisecond)
	m.requestDebugLog(&cms.DescribeMetricListRequest{Namespace: tea.String("acs_ecs_dashboard"), MetricName: tea.String("CPUUtilization")},
		&cms.DescribeMetricListResponse{Body: &cms.DescribeMetricListResponseBody{RequestId: tea.String("req-1")}}, 3, time.Millisecond)

	out := buf.String()
	for _, want := range []string{"page:1", "page:2", "namespace:acs_ecs_dashboard, metric name:CPUUtilization, page:3, request id:req-1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log does not contain %q: %s", want, out)
		}
	}
}
