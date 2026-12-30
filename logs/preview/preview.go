//go:build !no_logs

// Package preview exercises log processing without starting an agent.
package preview

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/processor/pipeline"
	"flashcat.cloud/categraf/logs/spooling"
	"flashcat.cloud/categraf/pkg/cfg"
)

type discard struct{}

func (discard) HandleMessage(message.Message, []byte) {}

// Run is a standalone CLI entry point. Stdout contains only JSON events.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) (code int) {
	if len(args) == 0 || args[0] != "test" {
		_, _ = fmt.Fprintln(stderr, "usage: categraf logs test --configs DIR (--pipeline NAME | --item INDEX) --sample FILE|- [--verbose]")
		return 2
	}
	flags := flag.NewFlagSet("logs test", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("configs", "conf", "configuration directory")
	name := flags.String("pipeline", "", "named pipeline")
	index := flags.Int("item", -1, "zero-based logs.items index")
	sample := flags.String("sample", "-", "sample file or - for stdin")
	format := flags.String("format", "json", "output format (json)")
	verbose := flags.Bool("verbose", false, "show step results on stderr")
	if err := flags.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *format != "json" || (*name != "") == (*index >= 0) || *index < -1 {
		flags.Usage()
		return 2
	}
	fail := func(err error) int { _, _ = fmt.Fprintln(stderr, err); return 1 }
	c := &config.ConfigType{}
	if err := cfg.LoadMain(*dir, c, false); err != nil {
		// Decoder errors can quote credentials from malformed output blocks.
		return fail(fmt.Errorf("cannot read or decode logs configuration"))
	}
	l := c.Logs
	if err := l.Validate(); err != nil {
		return fail(err)
	}
	var item *logsconfig.LogsConfig
	label := "pipeline." + *name
	if *name != "" {
		item = &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: "sample.log", Pipeline: *name}
	} else {
		if *index >= len(l.Items) || l.Items[*index] == nil {
			return fail(fmt.Errorf("logs.items[%d] does not exist", *index))
		}
		item = l.Items[*index]
		label = fmt.Sprintf("logs.items[%d] (%s)", *index, item.StableID())
		for j, other := range l.Items {
			if j != *index && other != nil && other.StableID() == item.StableID() && (item.HasProcessors() || other.HasProcessors()) {
				return fail(fmt.Errorf("%s: duplicate source ID", label))
			}
		}
	}
	if err := logsconfig.ValidateProcessingRules(l.GlobalProcessingRules); err != nil {
		return fail(err)
	}
	if err := logsconfig.CompileProcessingRules(l.GlobalProcessingRules); err != nil {
		return fail(err)
	}
	if err := item.Validate(); err != nil {
		return fail(fmt.Errorf("%s: %w", label, err))
	}
	chains := l.CompilePipelines(false)
	if _, err := spooling.Compile(l, chains); err != nil {
		return fail(err)
	}
	chain, err := chains.Bind(item)
	if err != nil {
		return fail(fmt.Errorf("%s: %w", label, err))
	}
	if *sample != "-" {
		f, err := os.Open(*sample)
		if err != nil {
			return fail(err)
		}
		defer func() {
			if err := f.Close(); err != nil && code == 0 {
				code = fail(err)
			}
		}()
		stdin = f
	}
	// Resolve local identity without InitHostInfo's outbound probe or updater.
	prev, host := config.Config.Load(), config.HostInfo
	defer func() { config.Config.Store(prev); config.HostInfo = host }()
	config.HostInfo = &config.HostInfoCache{}
	hostname, _ := os.Hostname()
	config.HostInfo.SetHostname(hostname)
	ip := os.Getenv("HOSTIP")
	if ip == "" {
		ip = "127.0.0.1"
	}
	config.HostInfo.SetIP(ip)
	config.Config.Store(c)
	source := config.NewLogSourceWithGlobalTags(item.Name, item)
	source.Pipeline = chain
	proc := processor.New(nil, nil, l.GlobalProcessingRules, processor.NewJSONEncoder(l), discard{})
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 64<<10), max(16<<20, l.FrameSize))
	line := 0
	var trace pipeline.Trace
	var traceErr error
	if *verbose {
		trace = func(i int, _, kind, result string, fields int) {
			if traceErr == nil {
				_, traceErr = fmt.Fprintf(stderr, "line %d %s %s %s fields=%d\n", line, chain.StepPath(i), kind, result, fields)
			}
		}
	}
	for scanner.Scan() {
		line++
		m := message.NewMessageWithSource(scanner.Bytes(), "", source, time.Now().UnixNano())
		result := proc.Process(m, trace)
		if *verbose {
			if chain.HasDelivery() && !m.Dropped && (l.BatchMaxContentSize == 0 || len(m.Content) <= l.BatchMaxContentSize) {
				mask := chain.DeliveryMask(m.TargetTopic, m.DLQ != nil)
				if mask == 0 {
					return fail(fmt.Errorf("line %d: no authorized delivery output", line))
				}
				if _, err := fmt.Fprintf(stderr, "line %d outputs=%v\n", line, chains.Outputs.Names(mask)); err != nil {
					return 1
				}
			}
			if traceErr != nil {
				return 1
			}
			if _, err := fmt.Fprintf(stderr, "line %d result=%s dropped=%t dlq=%t\n", line, result, m.Dropped, m.DLQ != nil); err != nil {
				return 1
			}
		}
		if m.Dropped {
			continue
		}
		if _, err := fmt.Fprintln(stdout, string(m.Content)); err != nil {
			return fail(err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fail(fmt.Errorf("read sample at line %d: %w", line+1, err))
	}
	return 0
}
