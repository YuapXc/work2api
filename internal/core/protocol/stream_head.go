package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"work2api/internal/streamwatch"
)

// StreamHeadError represents an upstream in-band rejection before downstream
// output. Unknown business errors remain 400, not speculative account retries.
type StreamHeadError struct {
	Status int
	Body   []byte
}

func (e *StreamHeadError) Error() string { return "upstream rejected stream before output" }

func (parser *bridgeStreamParser) interruptedHead(err error) error {
	if len(parser.usageSnapshot) == 0 || errors.Is(err, streamwatch.ErrResponseTooLarge) || !decodeUsage(parser.usageSnapshot, parser.protocol == Anthropic).Consumed() {
		return err
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": "upstream stream interrupted before output", "type": "upstream_error"},
		"usage": parser.usageSnapshot,
	})
	return &StreamHeadError{Status: 502, Body: body}
}

// ReadStreamHead retains all prefix bytes and waits for an answer or a true
// terminal event. It imposes no new time limit; the caller owns cancellation.
func ReadStreamHead(reader *bufio.Reader, from Protocol) ([]byte, error) {
	parser := &bridgeStreamParser{protocol: from, peekResponseTools: true, tools: map[string]bool{}, toolIDs: map[string]string{}, toolNames: map[string]string{}, responseArgs: map[string]bool{}, responseReasoning: map[string]bool{}}
	var prefix []byte
	lineStart := 0
	var event string
	var data []string
	for {
		part, err := reader.ReadSlice('\n')
		if len(prefix)+len(part) > streamwatch.DefaultMaxLineBytes {
			return nil, fmt.Errorf("upstream SSE prelude exceeds byte protection: %w", streamwatch.ErrResponseTooLarge)
		}
		prefix = append(prefix, part...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, parser.interruptedHead(err)
		}
		text := strings.TrimSuffix(string(prefix[lineStart:len(prefix)-1]), "\r")
		lineStart = len(prefix)
		if strings.HasPrefix(text, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(text, "event:"))
		}
		if strings.HasPrefix(text, "data:") {
			data = append(data, strings.TrimSpace(strings.TrimPrefix(text, "data:")))
		}
		if text != "" {
			continue
		}
		if len(data) == 0 {
			event = ""
			continue
		}
		payload := strings.Join(data, "\n")
		previous := parser.usageSnapshot
		events, err := parser.Parse(event, payload)
		if err != nil {
			return nil, parser.interruptedHead(err)
		}
		ready := false
		for _, ev := range events {
			if ev.Usage != nil && !ev.Usage.Consumed() && previous != nil && decodeUsage(previous, from == Anthropic).Consumed() {
				parser.usageSnapshot = previous
			}
			if ev.Kind == "error" {
				status := ev.ErrorStatus
				if status == 0 {
					status = 400
				}
				if ev.ErrorType == "empty_response" {
					status = 502
				}
				var raw map[string]any
				_ = json.Unmarshal([]byte(payload), &raw)
				detail := map[string]any{"message": ev.Error, "type": ev.ErrorType}
				if ev.ErrorCode != nil {
					detail["code"] = ev.ErrorCode
				}
				if ev.ErrorStatus != 0 {
					detail["status"] = ev.ErrorStatus
				}
				// Keep explicit business codes and correlation fields instead of
				// replacing a structured rejection with a generic message.
				if _, ok := raw["error"].(map[string]any); !ok {
					raw = map[string]any{"error": detail}
				}
				if len(parser.usageSnapshot) > 0 {
					raw["usage"] = parser.usageSnapshot
				}
				body, _ := json.Marshal(raw)
				return nil, &StreamHeadError{Status: status, Body: body}
			}
			if ev.Kind == "done" || visibleStreamContent(ev) || ev.Kind == "tool_start" && (ev.ToolName != "" || ev.ToolID != "") || ev.Kind == "tool_delta" && ev.Text != "" {
				ready = true
			}
		}
		if ready {
			return prefix, nil
		}
		event = ""
		data = data[:0]
	}
}

func visibleStreamContent(ev bridgeStreamEvent) bool {
	return ev.Kind == "text" && strings.TrimSpace(ev.Text) != "" ||
		ev.Kind == "reasoning" && (ev.Text != "" || ev.Encrypted != "" || ev.NativeThinking != nil)
}

// EmptyReplyProbe delays only a bounded SSE prelude until output is known.
type EmptyReplyProbe struct {
	parser             *bridgeStreamParser
	line               []byte
	data               strings.Builder
	event              string
	stop               string
	blank              bool
	Done, Empty, Ready bool
}

func NewEmptyReplyProbe(from Protocol) *EmptyReplyProbe {
	return &EmptyReplyProbe{parser: &bridgeStreamParser{protocol: from, tools: map[string]bool{}, toolIDs: map[string]string{}, toolNames: map[string]string{}, responseArgs: map[string]bool{}, responseReasoning: map[string]bool{}}}
}

func (p *EmptyReplyProbe) Usage() Usage {
	return decodeUsage(p.parser.usageSnapshot, p.parser.protocol == Anthropic)
}
func (p *EmptyReplyProbe) Observe(data []byte) {
	reasoning := false
	for len(data) > 0 && !p.Ready {
		line, rest, complete := bytes.Cut(data, []byte("\n"))
		if !complete {
			p.line = append(p.line, line...)
			break
		}
		data = rest
		if len(p.line) > 0 {
			line = append(p.line, line...)
			p.line = line[:0]
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		if bytes.HasPrefix(line, []byte("event:")) {
			p.event = string(bytes.TrimSpace(line[6:]))
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			if p.data.Len() != 0 {
				p.data.WriteByte('\n')
			}
			p.data.Write(bytes.TrimSpace(line[5:]))
		}
		if len(line) != 0 {
			continue
		}
		if p.data.Len() == 0 {
			p.event = ""
			continue
		}
		if p.parser.protocol == Responses {
			var terminal struct {
				Type     string          `json:"type"`
				Response json.RawMessage `json:"response"`
			}
			if json.Unmarshal([]byte(p.data.String()), &terminal) == nil && terminal.Type == "response.completed" {
				if !CompleteEmptyResponse(Responses, terminal.Response) {
					p.Ready = true
					return
				}
			}
		}
		events, err := p.parser.Parse(p.event, p.data.String())
		p.event = ""
		p.data.Reset()
		if err != nil {
			p.Ready = true
			return
		}
		for _, ev := range events {
			switch ev.Kind {
			case "reasoning":
				reasoning = reasoning || visibleStreamContent(ev)
				if ev.Encrypted != "" || ev.Signature != "" {
					p.Ready = true
				}
			case "text":
				if visibleStreamContent(ev) {
					p.Ready = true
				} else if ev.Kind == "text" && ev.Text != "" {
					p.blank = true
				}
			case "error":
				if ev.ErrorType == "empty_response" {
					p.Done, p.Empty = true, !p.Ready
					continue
				}
				p.Ready = true
			case "tool_start", "tool_delta":
				p.Ready = true
			case "finish":
				p.stop = ev.Stop
				if ev.Stop != "stop" {
					p.Ready = true
				}
			case "done":
				p.Done = true
				p.Empty = !p.Ready && !p.blank && p.stop == "stop"
				p.Ready = p.Ready || !p.Empty
			}
		}
	}
	// Reasoning is committed at the end of this write unless it already ended empty.
	if reasoning && p.stop != "stop" && !p.Done {
		p.Ready = true
	}
}
func CompleteEmptyResponse(from Protocol, body []byte) bool {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	if from == Responses && doc["status"] != "completed" {
		return false
	}
	r, err := decodeBridgeResponse(from, doc)
	for _, part := range r.Reasoning {
		if part.Encrypted != "" || part.NativeThinking != nil || part.Signature != "" {
			return false
		}
	}
	return err == nil && r.Stop == "stop" && r.Error == "" && r.Text == "" && len(r.Tools) == 0
}
