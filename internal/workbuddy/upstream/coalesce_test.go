package upstream

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"work2api/internal/taskguard"
)

type brokenStream struct{ closed bool }

func (*brokenStream) Read([]byte) (int, error) { panic("private fixture") }
func (b *brokenStream) Close() error           { b.closed = true; return nil }

func TestCoalescedWorkerPanicSignalsWaiter(t *testing.T) {
	body := &brokenStream{}
	resp := &http.Response{Request: httptest.NewRequest("POST", "/", nil), Body: body}
	err := coalescedSSE(resp, func(string) error { t.Fatal("unexpected output"); return nil }, &PreparedStreamBody{})
	if !errors.Is(err, taskguard.ErrPanic) || !body.closed {
		t.Fatal(err, body.closed)
	}
}
