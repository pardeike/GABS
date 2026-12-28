package util

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLSPFrameWriterWritesOneCompleteFrame(t *testing.T) {
	writer := &countingWriter{}
	frameWriter := NewLSPFrameWriter(writer)

	if err := frameWriter.WriteJSON(Message{
		Version: "2.0",
		ID:      1,
		Result:  map[string]interface{}{"ok": true},
	}); err != nil {
		t.Fatalf("write json: %v", err)
	}

	if writer.Calls() != 1 {
		t.Fatalf("expected one write call, got %d", writer.Calls())
	}

	reader := NewLSPFrameReader(bytes.NewReader(writer.Bytes()))
	data, err := reader.ReadMessage()
	if err != nil {
		t.Fatalf("read message: %v", err)
	}

	var decoded Message
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal message: %v", err)
	}
	if decoded.ID != float64(1) {
		t.Fatalf("unexpected id: %#v", decoded.ID)
	}
}

func TestLSPFrameReaderClassifiesMalformedFraming(t *testing.T) {
	tests := []struct {
		name    string
		frame   string
		message string
	}{
		{name: "missing header", frame: "\r\n", message: "missing Content-Length header"},
		{name: "invalid length", frame: "Content-Length: nope\r\n\r\n", message: "invalid Content-Length value"},
		{name: "zero length", frame: "Content-Length: 0\r\n\r\n", message: "invalid Content-Length value: 0"},
		{name: "negative length", frame: "Content-Length: -1\r\n\r\n", message: "invalid Content-Length value: -1"},
		{name: "duplicate header", frame: "Content-Length: 1\r\nContent-Length: 1\r\n\r\nx", message: "duplicate Content-Length header"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewLSPFrameReader(bytes.NewBufferString(test.frame)).ReadMessage()
			if err == nil {
				t.Fatal("expected malformed frame to fail")
			}
			if !IsFrameProtocolError(err) {
				t.Fatalf("expected a frame protocol error, got %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), test.message) {
				t.Fatalf("expected %q in error, got %q", test.message, err)
			}
		})
	}

	_, err := NewLSPFrameReader(bytes.NewReader(nil)).ReadMessage()
	if err == nil || IsFrameProtocolError(err) {
		t.Fatalf("plain EOF must remain a transport error, got %v", err)
	}
}

func TestAutoFrameWriterSerializesConcurrentWrites(t *testing.T) {
	writer := &overlapDetectingWriter{}
	frameWriter := NewAutoFrameWriter(writer)
	frameWriter.SetMode(FramingLSP)

	const count = 100
	start := make(chan struct{})
	errs := make(chan error, count)
	var wg sync.WaitGroup

	for i := 0; i < count; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- frameWriter.WriteJSON(Message{
				Version: "2.0",
				ID:      i,
				Result:  map[string]interface{}{"ok": true},
			})
		}()
	}

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("write json: %v", err)
		}
	}
	if writer.Overlap() {
		t.Fatal("underlying writer saw overlapping writes")
	}

	reader := NewLSPFrameReader(bytes.NewReader(writer.Bytes()))
	seen := make(map[int]bool, count)
	for i := 0; i < count; i++ {
		data, err := reader.ReadMessage()
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}

		var decoded Message
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal frame %d: %v", i, err)
		}

		id, ok := decoded.ID.(float64)
		if !ok {
			t.Fatalf("frame %d has non-numeric id: %#v", i, decoded.ID)
		}
		seen[int(id)] = true
	}

	if _, err := reader.ReadMessage(); err != io.EOF {
		t.Fatalf("expected EOF after %d frames, got %v", count, err)
	}
	if len(seen) != count {
		t.Fatalf("expected %d unique ids, got %d", count, len(seen))
	}
}

type countingWriter struct {
	mu    sync.Mutex
	data  bytes.Buffer
	calls int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.calls++
	return w.data.Write(p)
}

func (w *countingWriter) Calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.calls
}

func (w *countingWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()

	return append([]byte(nil), w.data.Bytes()...)
}

type overlapDetectingWriter struct {
	mu      sync.Mutex
	data    bytes.Buffer
	active  int32
	overlap atomic.Bool
}

func (w *overlapDetectingWriter) Write(p []byte) (int, error) {
	if atomic.AddInt32(&w.active, 1) > 1 {
		w.overlap.Store(true)
	}
	defer atomic.AddInt32(&w.active, -1)

	time.Sleep(250 * time.Microsecond)

	w.mu.Lock()
	defer w.mu.Unlock()

	return w.data.Write(p)
}

func (w *overlapDetectingWriter) Overlap() bool {
	return w.overlap.Load()
}

func (w *overlapDetectingWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()

	return append([]byte(nil), w.data.Bytes()...)
}

func TestUnmarshalPreservingNumbersRejectsTrailingData(t *testing.T) {
	var v map[string]interface{}
	if err := UnmarshalPreservingNumbers([]byte(` {"a":1} `+"\n"), &v); err != nil {
		t.Fatalf("surrounding whitespace must be accepted: %v", err)
	}
	for _, bad := range []string{
		`{"a":1}{"b":2}`,
		`{"a":1}garbage`,
		`{"a":1} 2`,
	} {
		if err := UnmarshalPreservingNumbers([]byte(bad), &v); err == nil {
			t.Fatalf("trailing data must be rejected: %q", bad)
		}
	}
}

func TestAutoFrameReaderSkipsOnlyTheOversizedLine(t *testing.T) {
	big := strings.Repeat("x", maxLineBytes)
	for name, test := range map[string]struct{ line, wantID string }{
		"id first":            {`{"jsonrpc":"2.0","id":7,"params":{"a":"` + big + `","id":1}}`, `7`},
		"id last":             {`{"method":"m","params":{"id":1,"a":"` + big + `"},"jsonrpc":"2.0","id":"q-7"}`, `"q-7"`},
		"id only in params":   {`{"method":"m","params":{"id":1,"a":"` + big + `","id":2}}`, `null`},
		"several times limit": {`{"id":7,"a":"` + strings.Repeat(big, 3) + `"}`, `7`},
		"invalid id literal":  {`{"id":007,"a":"` + big + `"}`, `null`},
	} {
		t.Run(name, func(t *testing.T) {
			reader := NewAutoFrameReader(strings.NewReader(`{"id":1}` + "\n" + test.line + "\r\n" + `{"id":2}` + "\n"))
			var msg Message
			if err := reader.ReadJSON(&msg); err != nil {
				t.Fatalf("message before: %v", err)
			}
			var rejected *MessageError
			if err := reader.ReadJSON(&msg); !errors.As(err, &rejected) || !rejected.TooLarge {
				t.Fatalf("oversized message error = %v", err)
			}
			if string(rejected.ID) != test.wantID {
				t.Fatalf("id = %s, want %s", rejected.ID, test.wantID)
			}
			msg = Message{}
			if err := reader.ReadJSON(&msg); err != nil || msg.ID != json.Number("2") {
				t.Fatalf("message after = %#v, %v", msg.ID, err)
			}
			if err := reader.ReadJSON(&msg); err != io.EOF {
				t.Fatalf("end = %v, want EOF", err)
			}
		})
	}
}

func TestAutoFrameReaderAcceptsLineJustUnderTheLimit(t *testing.T) {
	frame := `{"id":1,"method":"` + "\"}\n"
	method := strings.Repeat("x", maxLineBytes-len(frame))
	var msg Message
	err := NewAutoFrameReader(strings.NewReader(`{"id":1,"method":"` + method + "\"}\n")).ReadJSON(&msg)
	if err != nil || msg.Method != method {
		t.Fatalf("got %d method bytes, %v", len(msg.Method), err)
	}
}
