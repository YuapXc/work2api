package protocol

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"work2api/internal/streamwatch"
)

func TestUsageOnStreamErrorSurvivesConversion(t *testing.T) {
	wire := "data: " + `{"choices":[{"delta":{"content":"ok"}}],"usage":{"prompt_tokens":7}}` + "\n\n" +
		"data: " + `{"error":{"message":"late failure"},"usage":{"completion_tokens":3}}` + "\n\n"
	_, u, known, err := CollapseChatStreamAs(t.Context(), strings.NewReader(wire), Responses, "m", nil)
	if err == nil || !known || u.Input != 7 || u.Output != 3 {
		t.Fatal(u, known, err)
	}
	w := httptest.NewRecorder()
	u, known, err = TranscodeStream(t.Context(), w, strings.NewReader(wire), Chat, Responses, "m")
	if err == nil || !known || u.Input != 7 || u.Output != 3 || !strings.Contains(w.Body.String(), "response.failed") {
		t.Fatal(u, known, err, w.Body.String())
	}
}

func TestZeroUsageDoesNotTurnInterruptionIntoRejection(t *testing.T) {
	wire := "data: " + `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\n"
	_, err := ReadStreamHead(bufio.NewReader(strings.NewReader(wire)), Chat)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
}

func TestReplyLimitsCoverRetainedArgumentsAndText(t *testing.T) {
	for _, target := range []Protocol{Responses, Chat, Anthropic} {
		w := httptest.NewRecorder()
		e := newBridgeStreamEmitter(io.Discard, w, target, "test")
		if err := e.kept.Keep(streamwatch.MaxReplyText-1, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := e.Emit(bridgeStreamEvent{Kind: "reasoning", Text: "a"}); err != nil {
			t.Fatal(err)
		}
		err := e.Emit(bridgeStreamEvent{Kind: "text", Text: "content"})
		if (target == Responses) != errors.Is(err, streamwatch.ErrReplyLimit) {
			t.Fatal(target, err)
		}
		if target == Responses && e.text.Len() != 0 {
			t.Fatal("retained rejected text")
		}
		if err = e.Emit(bridgeStreamEvent{Kind: "tool_delta", ToolKey: "0", Text: "{}"}); !errors.Is(err, streamwatch.ErrReplyLimit) {
			t.Fatal("unbounded unnamed arguments", target, err)
		}
	}
}

func TestOversizedReplyStopsBeforeTerminalAndKeepsUsage(t *testing.T) {
	var calls strings.Builder
	for i := range streamwatch.MaxReplyItems {
		fmt.Fprintf(&calls, `{"index":%d},`, i)
	}
	frame := `{"usage":{"prompt_tokens":7,"completion_tokens":3},"choices":[{"delta":{"tool_calls":[` + calls.String() + `{"index":65536}]}}]}`
	wire := "data: " + frame + "\n\ndata: [DONE]\n\n"
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		w := httptest.NewRecorder()
		var u Usage
		var known bool
		var err error
		if target == Chat {
			u, known, err = ForwardStream(t.Context(), w, strings.NewReader(wire), Chat, "m")
		} else {
			u, known, err = TranscodeStream(t.Context(), w, strings.NewReader(wire), Chat, target, "m")
		}
		if !errors.Is(err, streamwatch.ErrResponseTooLarge) || !known || u.Total != 10 || !strings.Contains(w.Body.String(), "response_too_large") || strings.Contains(w.Body.String(), "response.completed") || w.Body.Len() > 4096 {
			t.Fatalf("%s err=%v known=%t usage=%d len=%d", target, err, known, u.Total, w.Body.Len())
		}
	}
}
