// Package taskguard isolates failures at worker boundaries.
package taskguard

import (
	"errors"
	"log/slog"
	"runtime"
	"strings"
)

var ErrPanic = errors.New("网关子任务异常结束")

// Recover must be deferred in the worker itself. Never log the panic payload.
func Recover(operation string, failed func(error)) {
	if recover() == nil {
		return
	}
	var pcs [16]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	var trace []string
	for {
		frame, more := frames.Next()
		trace = append(trace, frame.Function)
		if !more {
			break
		}
	}
	slog.Error("gateway worker panic", "operation", operation, "stack", strings.Join(trace, " <- "))
	if failed != nil {
		failed(ErrPanic)
	}
}
