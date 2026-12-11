package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoggerLevels(t *testing.T) {
	for _, test := range []struct {
		level string
		want  int
	}{
		{"", 3}, {"debug", 4}, {"info", 3}, {"warn", 2}, {"error", 1}, {" INFO ", 3},
	} {
		t.Run(test.level, func(t *testing.T) {
			var output bytes.Buffer
			logger, err := NewLogger(&output, test.level)
			if err != nil {
				t.Fatal(err)
			}
			for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
				logger.Log(context.Background(), level, "event")
			}
			if got := bytes.Count(output.Bytes(), []byte("\n")); got != test.want {
				t.Fatalf("got %d JSON records, want %d", got, test.want)
			}
		})
	}
	secret := "accidentally-pasted-bearer-token"
	if _, err := NewLogger(&bytes.Buffer{}, secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("invalid level must fail without echoing its contents")
	}
}

func TestHTTPLogsMetadataOnlyAndGeneratesRequestID(t *testing.T) {
	var output bytes.Buffer
	logger, _ := NewLogger(&output, "info")
	var seenID string
	handler := HTTP(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenID = RequestID(r.Context())
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("response-secret"))
	}))
	r := httptest.NewRequest("secret-method", "https://example.test/secret-path?code=query-secret", strings.NewReader("body-secret"))
	r.Header.Set("Authorization", "Bearer bearer-secret")
	r.Header.Set("Cookie", "session=cookie-secret")
	r.Header.Set("X-Request-ID", "external-request-secret")
	r.Header.Set("X-Original-Authorization", "Bearer forwarded-secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	entry := logRecord(t, &output)
	if seenID == "" || seenID != w.Header().Get("X-Request-ID") || entry["request_id"] != seenID {
		t.Fatalf("request ID does not correlate context, response and logs: %#v", entry)
	}
	if RequestID(context.Background()) != "" {
		t.Fatal("request ID leaked into an unrelated context")
	}
	if entry["method"] != "other" || entry["route"] != "unmatched" || entry["status"] != float64(401) || entry["level"] != "WARN" {
		t.Fatalf("unexpected metadata: %#v", entry)
	}
	if entry["aborted"] != false || entry["duration_ms"] == nil {
		t.Fatalf("incomplete request record: %#v", entry)
	}
	if strings.Contains(output.String(), "secret") {
		t.Fatalf("sensitive data in log: %s", output.String())
	}
}

func TestProbeLoggingAndFailureLevels(t *testing.T) {
	for _, test := range []struct {
		path, level string
		status      int
		want        string
	}{
		{"/heartbeat", "info", 200, ""},
		{"/readyz", "info", 204, ""},
		{"/heartbeat", "debug", 200, "DEBUG"},
		{"/readyz", "info", 503, "ERROR"},
		{"/mcp", "info", 200, "INFO"},
		{"/mcp/", "info", 401, "WARN"},
		{"/mcp", "info", 500, "ERROR"},
	} {
		t.Run(test.path+test.level+http.StatusText(test.status), func(t *testing.T) {
			var output bytes.Buffer
			logger, _ := NewLogger(&output, test.level)
			handler := HTTP(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
			}))
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, test.path, nil))
			if test.want == "" {
				if output.Len() != 0 {
					t.Fatalf("successful probe logged at info: %s", &output)
				}
				return
			}
			if entry := logRecord(t, &output); entry["level"] != test.want {
				t.Fatalf("unexpected severity: %#v", entry)
			}
		})
	}
}

func TestHTTPPreservesStreamingAndResponseController(t *testing.T) {
	var output bytes.Buffer
	logger, _ := NewLogger(&output, "info")
	underlying := &streamWriter{plainWriter: plainWriter{header: make(http.Header)}}
	deadline := time.Now().Add(time.Second)
	handler := HTTP(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatal(err)
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("lost underlying Flusher interface")
		}
		flusher.Flush()
		_, _ = w.Write([]byte("stream data"))
	}))
	handler.ServeHTTP(underlying, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if underlying.flushes != 2 || !underlying.deadline.Equal(deadline) || underlying.body.String() != "stream data" {
		t.Fatalf("streaming writer was not preserved: %#v", underlying)
	}
	if entry := logRecord(t, &output); entry["status"] != float64(200) {
		t.Fatalf("implicit flush status missing: %#v", entry)
	}
}

func TestHTTPDoesNotClaimUnsupportedFlusher(t *testing.T) {
	logger, _ := NewLogger(&bytes.Buffer{}, "error")
	underlying := &plainWriter{header: make(http.Header)}
	handler := HTTP(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, ok := w.(http.Flusher); ok {
			t.Fatal("wrapper claims unsupported Flusher")
		}
		if err := http.NewResponseController(w).Flush(); !errors.Is(err, http.ErrNotSupported) {
			t.Fatalf("unsupported flush: %v", err)
		}
	}))
	handler.ServeHTTP(underlying, httptest.NewRequest(http.MethodPost, "/mcp", nil))
}

func TestHTTPRecordsFinalStatusAfterInformationalResponse(t *testing.T) {
	var output bytes.Buffer
	logger, _ := NewLogger(&output, "info")
	handler := HTTP(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusCreated)
		w.WriteHeader(http.StatusAccepted) // A duplicate must not replace the first final status.
	}))
	handler.ServeHTTP(&plainWriter{header: make(http.Header)}, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if entry := logRecord(t, &output); entry["status"] != float64(201) {
		t.Fatalf("wrong final response status: %#v", entry)
	}
}

func TestPanicLogsFailureWithoutPanicValue(t *testing.T) {
	var output bytes.Buffer
	logger, _ := NewLogger(&output, "info")
	handler := HTTP(logger, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("panic-secret")
	}))
	func() {
		defer func() {
			if recovered := recover(); recovered != "panic-secret" {
				t.Fatalf("middleware changed panic behavior: %v", recovered)
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", nil))
	}()
	entry := logRecord(t, &output)
	if entry["status"] != float64(500) || entry["aborted"] != true || entry["level"] != "ERROR" {
		t.Fatalf("panic not recorded as an aborted request: %#v", entry)
	}
	if strings.Contains(output.String(), "panic-secret") {
		t.Fatal("raw panic value in HTTP log")
	}
	output.Reset()
	ServerErrorLog(logger).Print("http: panic serving private-address: panic-secret\nsecret-stack")
	entry = logRecord(t, &output)
	if entry["code"] != "handler_panic" || strings.Contains(output.String(), "secret") || strings.Contains(output.String(), "private-address") {
		t.Fatalf("unsafe server error log: %s", &output)
	}
}

func logRecord(t *testing.T, output *bytes.Buffer) map[string]any {
	t.Helper()
	var entry map[string]any
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil {
		t.Fatalf("invalid JSON log record: %v (%s)", err, output)
	}
	return entry
}

type plainWriter struct {
	header http.Header
	body   bytes.Buffer
}

func (w *plainWriter) Header() http.Header            { return w.header }
func (w *plainWriter) WriteHeader(int)                {}
func (w *plainWriter) Write(body []byte) (int, error) { return w.body.Write(body) }

type streamWriter struct {
	plainWriter
	flushes  int
	deadline time.Time
}

func (w *streamWriter) Flush() { w.flushes++ }
func (w *streamWriter) SetWriteDeadline(value time.Time) error {
	w.deadline = value
	return nil
}
