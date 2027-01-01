package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The log lines of a kernel come from GET /admin/logs (scope log:read). The dashboard reads them only while
// someone views the logs page, keeps them in memory for 3 seconds, and never writes them to a database.
const (
	logLines    = 200
	logTimeout  = 2 * time.Second
	logCacheTTL = 3 * time.Second
)

// LogStatus says what the kernel answered to the read of its log lines.
type LogStatus int

const (
	LogsOK      LogStatus = iota // lines came
	LogsOff                      // 404: the kernel serves no lines (no buffer and no log file, or an older kernel)
	LogsNoScope                  // 403: the token has no scope log:read
	LogsFailed                   // any other answer, or no answer
)

// The sources of the lines in an answer of GET /admin/logs.
const (
	LogSourceBuffer = "buffer" // the memory buffer of a dev kernel; an answer without a source is this
	LogSourceFile   = "file"   // the end of the log file of a production kernel
)

// LogLine is one log line of a kernel. For lines from a log file, Seq is a byte offset and Level can be ""
// (a text-format log: the level is not known).
type LogLine struct {
	Seq       int64             `json:"seq"`
	Time      time.Time         `json:"time"`
	Level     string            `json:"level"`
	Msg       string            `json:"msg"`
	RequestID string            `json:"request_id,omitempty"`
	TraceID   string            `json:"trace_id,omitempty"`
	Attrs     map[string]string `json:"attrs,omitempty"`
}

// LogFeed is the log lines of one kernel, newest first, or the reason that there are none.
type LogFeed struct {
	Kernel  string
	Status  LogStatus
	Source  string // LogSourceBuffer or LogSourceFile, for LogsOK
	Lines   []LogLine
	Err     string   // for LogsFailed
	Reason  string   // for LogsOff: the message of the kernel, or "" when it sent none
	Missing []string // the features processes that did not give their lines
}

type logCache struct {
	mu   sync.Mutex // held during a read: viewers that come at the same time share one read
	at   time.Time
	feed LogFeed
}

// Logs reads the newest log lines of the kernel. Within 3 seconds of the last read it gives the same answer.
func (n *Node) Logs(ctx context.Context) LogFeed {
	c := &n.logs
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < logCacheTTL {
		return c.feed
	}
	feeds := make([]LogFeed, len(n.feature)+1)
	var wg sync.WaitGroup
	for i, p := range append([]*Node{n}, n.feature...) {
		wg.Add(1)
		go func() { defer wg.Done(); feeds[i] = p.readLogs(ctx) }()
	}
	wg.Wait()
	feed := feeds[0]
	for i, f := range feeds[1:] {
		if f.Status != LogsOK {
			feed.Missing = append(feed.Missing, n.feature[i].URL)
			continue
		}
		feed.Lines = append(feed.Lines, f.Lines...)
	}
	c.feed, c.at = feed, time.Now()
	return c.feed
}

func (n *Node) readLogs(ctx context.Context) LogFeed {
	feed := LogFeed{Kernel: n.Name}
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	b, err := n.Fetch(ctx, fmt.Sprintf("/admin/logs?limit=%d", logLines))
	var se *StatusError
	switch {
	case errors.As(err, &se) && se.Status == 404:
		feed.Status, feed.Reason = LogsOff, offReason(se.Msg)
	case errors.As(err, &se) && se.Status == 403:
		feed.Status = LogsNoScope
	case err != nil:
		feed.Status, feed.Err = LogsFailed, errText(err)
	default:
		var body struct {
			Source string    `json:"source"`
			Lines  []LogLine `json:"lines"`
		}
		if err := json.Unmarshal(b, &body); err != nil {
			feed.Status, feed.Err = LogsFailed, "the kernel sent log lines that the dashboard cannot read"
			break
		}
		feed.Source, feed.Lines = LogSourceBuffer, body.Lines
		if body.Source == LogSourceFile {
			feed.Source = LogSourceFile
		}
	}
	return feed
}

// offReason is the message of the kernel in a 404 answer, without the prefix that Fetch adds.
func offReason(msg string) string {
	_, after, ok := strings.Cut(msg, "the kernel answered 404: ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(after)
}

// Logs reads the log lines of all kernels at the same time, in the order of the kernels.
func (f *Fleet) Logs(ctx context.Context) []LogFeed {
	nodes := f.Nodes()
	out := make([]LogFeed, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() { defer wg.Done(); out[i] = n.Logs(ctx) }()
	}
	wg.Wait()
	return out
}
