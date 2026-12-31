package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"work2api/internal/core/protocol"
	"work2api/internal/streamwatch"
)

type dispatchRecheckError struct{ error }

func (e *dispatchRecheckError) Unwrap() error { return e.error }

type attemptError struct {
	err   error
	phase string
}

var errProxyUnavailable = errors.New("proxy route unavailable")

type proxyRouteError struct{ err error }

func (e *proxyRouteError) Error() string   { return "proxy route unavailable" }
func (e *proxyRouteError) Unwrap() []error { return []error{errProxyUnavailable, e.err} }
func classifyProxyRoute(proxy *proxyTransport, err error) error {
	if err == nil || proxy == nil || proxy.name == "direct" {
		return err
	}
	var attempt *attemptError
	var op *net.OpError
	if errors.As(err, &attempt) && attempt.phase == "dial" || errors.As(err, &op) && (op.Op == "proxyconnect" || strings.HasPrefix(op.Op, "socks")) {
		return &proxyRouteError{err}
	}
	return err
}

func (e *attemptError) Error() string { return fmt.Sprintf("%v [phase=%s]", e.err, e.phase) }
func (e *attemptError) Unwrap() error { return e.err }

type relayKey struct {
	scheme, host, path, model string
	protocol                  protocol.Protocol
}

func requestWithBody(req *http.Request, body []byte) *http.Request {
	retry := req.Clone(req.Context())
	retry.ContentLength = int64(len(body))
	retry.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	retry.Body, _ = retry.GetBody()
	return retry
}

func relayedRefusal(resp *http.Response) bool {
	if resp == nil || (resp.StatusCode != 400 && resp.StatusCode != 422) {
		return false
	}
	b, ok := resp.Body.(*bufferedErrorBody)
	if !ok || !bytes.Contains(b.Bytes(), []byte("call_id")) {
		return false
	}
	var fail struct {
		Error struct {
			Message                         string
			Usage, Output, Content, Choices json.RawMessage
		}
		Usage, Output, Content, Choices, Response json.RawMessage
	}
	if json.Unmarshal(b.Bytes(), &fail) != nil || !protocol.RelayedCallIDRefusal(fail.Error.Message) {
		return false
	}
	for _, field := range []json.RawMessage{fail.Usage, fail.Output, fail.Content, fail.Choices, fail.Response, fail.Error.Usage, fail.Error.Output, fail.Error.Content, fail.Error.Choices} {
		if len(field) > 0 && !bytes.Equal(field, []byte("null")) {
			return false
		}
	}
	return true
}

// A Chat/Messages relay can be backed by Responses. Learn its limit only
// after a successful correction, scoped to this runtime, endpoint and model.
func (rt *Runtime) relayAttempt(client *http.Client, req *http.Request, from protocol.Protocol, model string, body []byte, attempts *int, limit int, recheck func() error, subscription bool) (*http.Response, error) {
	timeout := time.Duration(rt.cfg.Performance.AttemptTimeoutSeconds) * time.Second
	start := time.Now()
	key := relayKey{req.URL.Scheme, req.URL.Host, req.URL.Path, model, from}
	chat := from == protocol.Chat || from == protocol.Anthropic
	learned := false
	if chat {
		rt.relayMu.RLock()
		learned = rt.relayIDs[key]
		rt.relayMu.RUnlock()
		if learned {
			if fixed, changed := protocol.BoundHistoryCallIDs(from, body); changed {
				req = requestWithBody(req, fixed)
			}
		}
	}
	var resp *http.Response
	var err error
	initial := *attempts
	if subscription || initial >= limit {
		resp, err = doInferenceAttempt(client, req, from, timeout)
	} else {
		resp, err = doCompatibleInferenceAttempt(client, req, from, timeout, func() error {
			if err := recheck(); err != nil {
				return err
			}
			*attempts++
			return nil
		})
	}
	if !chat || learned || err != nil || *attempts != initial || *attempts >= limit || req.Context().Err() != nil || !relayedRefusal(resp) || resp.Request != nil && resp.Request.URL.Path != req.URL.Path {
		return resp, err
	}
	corrected, changed := protocol.BoundHistoryCallIDs(from, body)
	if !changed {
		return resp, nil
	}
	if err := recheck(); err != nil {
		_ = resp.Body.Close()
		return nil, &dispatchRecheckError{err}
	}
	if timeout > 0 {
		timeout -= time.Since(start)
		if timeout <= 0 {
			return resp, nil
		}
	}
	*attempts++
	streamwatch.StartAttempt(req.Context())
	next, err := doInferenceAttempt(client, requestWithBody(req, corrected), from, timeout)
	if err != nil && req.Context().Err() == nil && !errors.Is(err, streamwatch.ErrResponseTooLarge) {
		return resp, nil
	}
	_ = resp.Body.Close()
	if err == nil && next != nil && next.StatusCode/100 == 2 {
		rt.relayMu.Lock()
		if rt.relayIDs == nil || len(rt.relayIDs) >= 512 {
			rt.relayIDs = make(map[relayKey]bool)
		}
		rt.relayIDs[key] = true
		rt.relayMu.Unlock()
	}
	return next, err
}

// Only a missing official 2.1 route can fall back to its 2.0 equivalent.
// Reuse the identity, body and remaining first-event budget; never replay a
// generated response or interpret an authentication/payload error as a route miss.
func doCompatibleInferenceAttempt(client *http.Client, req *http.Request, from protocol.Protocol, timeout time.Duration, recheck ...func() error) (*http.Response, error) {
	start := time.Now()
	resp, err := doInferenceAttempt(client, req, from, timeout)
	if rejectionConsumed(resp) {
		return resp, err
	}
	if from == protocol.Responses && err == nil && resp != nil && (resp.StatusCode == 400 || resp.StatusCode == 404 || resp.StatusCode == 422) && req.GetBody != nil && req.Context().Err() == nil {
		saved := resp
		rejected, errBody := readErrorBody(saved.Body, 1<<20)
		if errBody == nil && protocol.IsResponseIDRejection(rejected, saved.StatusCode) {
			original, readErr := req.GetBody()
			if readErr != nil {
				return saved, nil
			}
			raw, readErr := io.ReadAll(original)
			_ = original.Close()
			if readErr == nil {
				if corrected, changed := protocol.RecoverResponseIDs(raw, rejected, saved.StatusCode); changed {
					remaining := timeout
					if timeout > 0 {
						remaining -= time.Since(start)
					}
					if timeout <= 0 || remaining > 0 {
						if len(recheck) > 0 {
							if e := recheck[0](); e != nil {
								_ = saved.Body.Close()
								return nil, &dispatchRecheckError{e}
							}
						}
						retry := requestWithBody(req, corrected)

						streamwatch.StartAttempt(req.Context())
						next, e := doInferenceAttempt(client, retry, from, remaining)
						if e == nil {
							_ = saved.Body.Close()
							return next, nil
						}
						if errors.Is(e, streamwatch.ErrResponseTooLarge) {
							_ = saved.Body.Close()
							return nil, e
						}
						if req.Context().Err() != nil {
							_ = saved.Body.Close()
							return nil, req.Context().Err()
						}
					}
					return saved, nil
				}
			}
		}
	}

	if err != nil || resp == nil || resp.StatusCode != http.StatusNotFound || req.GetBody == nil || req.Context().Err() != nil || req.URL.Host != "opencode.ai" || req.URL.Scheme != "https" {
		return resp, err
	}
	path := req.URL.Path
	legacy := strings.Replace(path, "/inference/openai/v1/", "/inference/v1/", 1)
	legacy = strings.Replace(legacy, "/inference/anthropic/v1/", "/inference/v1/", 1)
	if legacy == path {
		return resp, err
	}
	remaining := timeout
	if timeout > 0 {
		remaining -= time.Since(start)
		if remaining <= 0 {
			return resp, err
		}
	}
	body, bodyErr := req.GetBody()
	if bodyErr != nil {
		return resp, err
	}
	old := req.Clone(req.Context())
	old.URL.Path = legacy
	old.Body = body
	// Retain the real 404 if the compatibility connection cannot be made.
	saved := bufferedErrorResponse(resp)
	if timeout > 0 {
		remaining = timeout - time.Since(start)
		if remaining <= 0 {
			_ = body.Close()
			return saved, nil
		}
	}
	if len(recheck) > 0 {
		if e := recheck[0](); e != nil {
			_ = body.Close()
			_ = saved.Body.Close()
			return nil, &dispatchRecheckError{e}
		}
	}
	streamwatch.StartAttempt(req.Context())
	next, nextErr := doInferenceAttempt(client, old, from, remaining)
	if nextErr != nil {
		if errors.Is(nextErr, streamwatch.ErrResponseTooLarge) {
			_ = saved.Body.Close()
			return nil, nextErr
		}
		if req.Context().Err() != nil {
			_ = saved.Body.Close()
			return nil, req.Context().Err()
		}
		return saved, nil
	}
	_ = saved.Body.Close()
	return next, nil
}

// Apply the configured optional timeout to the entire uncommitted attempt,
// then disarm it atomically. A timer must never kill an established stream.
func doInferenceAttempt(client *http.Client, req *http.Request, from protocol.Protocol, timeout ...time.Duration) (*http.Response, error) {
	if len(timeout) == 0 || timeout[0] <= 0 {
		resp, err := readInferenceAttempt(client, req, from)
		return finishInferenceAttempt(req.Context(), resp, err)
	}
	ctx, cancel := context.WithCancel(req.Context())
	var connected, written, answered atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { connected.Store(true) },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) },
		GotFirstResponseByte: func() { answered.Store(true) },
	}
	var mu sync.Mutex
	committed, timedOut := false, false
	timer := time.AfterFunc(timeout[0], func() {
		mu.Lock()
		defer mu.Unlock()
		if !committed {
			timedOut = true
			cancel()
		}
	})
	resp, err := readInferenceAttempt(client, req.Clone(httptrace.WithClientTrace(ctx, trace)), from)
	mu.Lock()
	committed = true
	timer.Stop()
	expired := timedOut
	mu.Unlock()
	if expired {
		if rejectionConsumed(resp) {
			cancel()
			resp.StatusCode, resp.Status = http.StatusGatewayTimeout, "504 Gateway Timeout"
			return resp, nil
		}
		err = context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		if resp != nil {
			resp.Body.Close()
		}
		phase := "first_event"
		if !connected.Load() {
			phase = "dial"
		} else if !written.Load() {
			phase = "write"
		} else if !answered.Load() {
			phase = "headers"
		}
		return nil, &attemptError{err, phase}
	}
	resp.Body = &attemptBody{ReadCloser: resp.Body, cancel: cancel}
	return finishInferenceAttempt(req.Context(), resp, nil)
}

func finishInferenceAttempt(ctx context.Context, resp *http.Response, err error) (*http.Response, error) {
	if err != nil || resp.StatusCode/100 == 2 {
		return resp, err
	}
	// Preserve the rejection status even if its diagnostic body stalls or is cut short.
	data, _ := streamwatch.ReadAndCloseErrorBody(ctx, resp.Body)
	resp.Body = bufferedRejection(data)
	resp.ContentLength = int64(len(data))
	resp.Header.Del("Content-Length")
	return resp, nil
}

type attemptBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *attemptBody) Close() error { b.cancel(); return b.ReadCloser.Close() }

type emptyReplyContextKey struct{}
type clientStreamKey struct{}
type mislabeledJSONKey struct{}

func readInferenceAttempt(client *http.Client, req *http.Request, from protocol.Protocol) (*http.Response, error) {
	resp, err := client.Do(req)
	streamwatch.AttemptHTTP(req.Context(), resp)
	if err != nil || resp.StatusCode/100 != 2 || from == protocol.SystemOne || !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return resp, err
	}
	watch := streamwatch.NewWatch(resp.Body, req.Context(), 0, 0)
	reader := bufio.NewReader(streamwatch.SSEReader(watch.Reader(resp.Body)))
	if req.Context().Value(clientStreamKey{}) != true && startsJSONObject(reader) {
		watch.Close()
		resp.Header.Set("Content-Type", "application/json")
		resp.Request = req.WithContext(context.WithValue(req.Context(), mislabeledJSONKey{}, true))
		resp.Body = &streamPrefixBody{Reader: reader, body: resp.Body}
		return resp, nil
	}
	prefix, err := protocol.ReadStreamHead(reader, from)
	watch.Close()
	if err != nil {
		resp.Body.Close()
		var rejection *protocol.StreamHeadError
		if errors.As(err, &rejection) {
			resp.StatusCode = rejection.Status
			resp.Status = fmt.Sprintf("%d %s", rejection.Status, http.StatusText(rejection.Status))
			resp.Header.Set("Content-Type", "application/json")
			resp.Header.Del("Content-Length")
			resp.ContentLength = int64(len(rejection.Body))
			resp.Body = io.NopCloser(bytes.NewReader(rejection.Body))
			if req.Context().Err() != nil {
				resp.Body = bufferedRejection(rejection.Body)
			}
			var detail struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			if json.Unmarshal(rejection.Body, &detail) == nil && detail.Error.Type == "empty_response" {
				resp.Request = req.WithContext(context.WithValue(req.Context(), emptyReplyContextKey{}, true))
			}
			return resp, nil
		}
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, err
	}
	resp.Body = &streamPrefixBody{prefix: prefix, Reader: reader, body: resp.Body}
	return resp, nil
}

func startsJSONObject(reader *bufio.Reader) bool {
	for n := 1; n <= 1024; n++ {
		data, err := reader.Peek(n)
		if err != nil {
			return false
		}
		switch data[n-1] {
		case '{':
			return true
		case ' ', '\t', '\r', '\n':
		default:
			return false
		}
	}
	return false
}

type streamPrefixBody struct {
	prefix []byte
	io.Reader
	body io.ReadCloser
}

func (b *streamPrefixBody) Read(p []byte) (int, error) {
	if len(b.prefix) == 0 {
		return b.Reader.Read(p)
	}
	n := copy(p, b.prefix)
	b.prefix = b.prefix[n:]
	if len(b.prefix) == 0 {
		b.prefix = nil
	}
	return n, nil
}

func (b *streamPrefixBody) Close() error { return b.body.Close() }
