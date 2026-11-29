//go:build unit

package service

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const keepaliveTextDeltaFrame = `data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial"}` + "\n\n"

const keepaliveCompletedFrame = `data: {"type":"response.completed","response":{"id":"resp_pre","object":"response","model":"gpt-5.4","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}` + "\n\n"

// Events the Messages translation drops: they reach the gateway but put no
// byte on the client connection.
var keepaliveDroppedFrames = []string{
	`data: {"type":"keepalive"}` + "\n\n",
	`data: {"type":"response.in_progress","response":{"id":"resp_pre","object":"response","model":"gpt-5.4","status":"in_progress","output":[]}}` + "\n\n",
}

// writeFramesFor writes frames round-robin every step until d has elapsed.
func writeFramesFor(w io.Writer, frames []string, step, d time.Duration) {
	deadline := time.Now().Add(d)
	for i := 0; time.Now().Before(deadline); i++ {
		_, _ = io.WriteString(w, frames[i%len(frames)])
		time.Sleep(step)
	}
}

// After content went out, an upstream that keeps sending only dropped events
// (OpenAI reasoning) must not leave the client without bytes: a proxy in front
// of the gateway idles the connection out on client-side silence.
func TestForwardAsAnthropic_PingsAfterContentWhileUpstreamSendsOnlyDroppedEvents(t *testing.T) {
	cfg := rawChatCompletionsTestConfig()
	cfg.Gateway.StreamKeepaliveInterval = 1
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, preContentCreatedFrame+keepaliveTextDeltaFrame)
		writeFramesFor(pw, keepaliveDroppedFrames, 100*time.Millisecond, 3300*time.Millisecond)
		_, _ = io.WriteString(pw, keepaliveCompletedFrame)
		_ = pw.Close()
	}()
	rec, _, err := forwardPreContent(t, cfg, nil, pr)

	require.NoError(t, err)
	body := rec.Body.String()
	text := strings.Index(body, `"text":"partial"`)
	stop := strings.Index(body, "event: message_stop")
	require.True(t, text >= 0 && stop > text, "body: %q", body)
	pings := strings.Count(body[text:stop], "event: ping")
	require.GreaterOrEqual(t, pings, 2, "about one ping per second of client silence; body: %q", body)
	require.LessOrEqual(t, pings, 4, "body: %q", body)
}

// Pings fill client silence only: translated content flowing more often than
// the interval needs none.
func TestForwardAsAnthropic_NoPingWhileContentReachesClient(t *testing.T) {
	cfg := rawChatCompletionsTestConfig()
	cfg.Gateway.StreamKeepaliveInterval = 1
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, preContentCreatedFrame)
		writeFramesFor(pw, []string{keepaliveTextDeltaFrame}, 150*time.Millisecond, 2200*time.Millisecond)
		_, _ = io.WriteString(pw, keepaliveCompletedFrame)
		_ = pw.Close()
	}()
	rec, _, err := forwardPreContent(t, cfg, nil, pr)

	require.NoError(t, err)
	body := rec.Body.String()
	require.Contains(t, body, "event: message_stop")
	require.NotContains(t, body, "event: ping")
}
