package util

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/pardeike/gabs/internal/bloodaccel"
)

// FrameReader interface for JSON frame readers.
type FrameReader interface {
	ReadJSON(obj interface{}) error
}

// FrameWriter interface for JSON frame writers
type FrameWriter interface {
	WriteJSON(obj interface{}) error
}

// FramingMode describes how JSON messages are delimited on a stream.
type FramingMode int

const (
	FramingUnknown FramingMode = iota
	FramingLSP
	FramingNewline
)

// Message represents a JSON-RPC 2.0 message
type Message struct {
	Version string      `json:"jsonrpc,omitempty"`
	ID      interface{} `json:"id,omitempty"`
	Method  string      `json:"method,omitempty"`
	Params  interface{} `json:"params,omitempty"`
	Result  interface{} `json:"result,omitempty"`
	Error   *RPCError   `json:"error,omitempty"`
}

// RPCError represents a JSON-RPC error
type RPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// GABP message envelope
type GABPMessage struct {
	V       string      `json:"v"`
	ID      string      `json:"id"`
	Type    string      `json:"type"`
	Method  string      `json:"method,omitempty"`
	Params  interface{} `json:"params,omitempty"`
	Result  interface{} `json:"result,omitempty"`
	Error   *RPCError   `json:"error,omitempty"`
	Channel string      `json:"channel,omitempty"`
	Seq     int         `json:"seq,omitempty"`
	Payload interface{} `json:"payload,omitempty"`
}

// NewGABPRequest creates a new GABP request message
func NewGABPRequest(method string, params interface{}) *GABPMessage {
	return &GABPMessage{
		V:      "gabp/1",
		ID:     uuid.New().String(),
		Type:   "request",
		Method: method,
		Params: params,
	}
}

// NewGABPResponse creates a GABP response message
func NewGABPResponse(requestID string, result interface{}) *GABPMessage {
	return &GABPMessage{
		V:      "gabp/1",
		ID:     requestID,
		Type:   "response",
		Result: result,
	}
}

// NewGABPError creates a GABP error response
func NewGABPError(requestID string, code int, message string, data interface{}) *GABPMessage {
	return &GABPMessage{
		V:    "gabp/1",
		ID:   requestID,
		Type: "response",
		Error: &RPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
}

// NewGABPEvent creates a GABP event message
func NewGABPEvent(channel string, seq int, payload interface{}) *GABPMessage {
	return &GABPMessage{
		V:       "gabp/1",
		ID:      uuid.New().String(),
		Type:    "event",
		Channel: channel,
		Seq:     seq,
		Payload: payload,
	}
}

// LSPFrameReader reads LSP-framed messages (Content-Length header)
type LSPFrameReader struct {
	reader *bufio.Reader
}

type frameProtocolError struct {
	reason string
}

func (e *frameProtocolError) Error() string {
	return e.reason
}

func newFrameProtocolError(format string, args ...interface{}) error {
	return &frameProtocolError{reason: fmt.Sprintf(format, args...)}
}

// IsFrameProtocolError reports whether err describes malformed LSP framing.
// Callers can use it to distinguish a corrupt protocol stream from an ordinary
// transport close or read failure.
func IsFrameProtocolError(err error) bool {
	var protocolErr *frameProtocolError
	return errors.As(err, &protocolErr)
}

// NewLSPFrameReader creates a new LSP frame reader
func NewLSPFrameReader(r io.Reader) *LSPFrameReader {
	return &LSPFrameReader{
		reader: bufio.NewReader(r),
	}
}

// ReadMessage reads one LSP-framed message
func (r *LSPFrameReader) ReadMessage() ([]byte, error) {
	var contentLength int
	haveContentLength := false

	// Read headers until empty line
	for {
		line, err := r.reader.ReadString('\n')
		if err != nil {
			return nil, err
		}

		// Remove \r\n or \n
		line = strings.TrimSuffix(line, "\r\n")
		line = strings.TrimSuffix(line, "\n")

		// Empty line indicates end of headers
		if line == "" {
			break
		}

		// Parse Content-Length header
		if strings.HasPrefix(line, "Content-Length:") {
			if haveContentLength {
				return nil, newFrameProtocolError("duplicate Content-Length header")
			}
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				return nil, newFrameProtocolError("invalid Content-Length header: %s", line)
			}
			length, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil {
				return nil, newFrameProtocolError("invalid Content-Length value: %s", parts[1])
			}
			if length <= 0 {
				return nil, newFrameProtocolError("invalid Content-Length value: %d", length)
			}
			contentLength = length
			haveContentLength = true
		}
	}

	if !haveContentLength {
		return nil, newFrameProtocolError("missing Content-Length header")
	}

	// Read the message body
	body := make([]byte, contentLength)
	_, err := io.ReadFull(r.reader, body)
	if err != nil {
		return nil, err
	}

	return body, nil
}

// LSPFrameWriter writes LSP-framed messages
type LSPFrameWriter struct {
	writer io.Writer
	mu     sync.Mutex
}

// NewLSPFrameWriter creates a new LSP frame writer
func NewLSPFrameWriter(w io.Writer) *LSPFrameWriter {
	return &LSPFrameWriter{writer: w}
}

// WriteMessage writes a message with LSP framing
func (w *LSPFrameWriter) WriteMessage(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))
	var frame bytes.Buffer
	frame.Grow(len(header) + len(data))
	frame.WriteString(header)
	frame.Write(data)

	n, err := w.writer.Write(frame.Bytes())
	if err != nil {
		return err
	}
	if n != frame.Len() {
		return io.ErrShortWrite
	}
	return nil
}

// WriteJSON marshals object to JSON and writes with LSP framing
func (w *LSPFrameWriter) WriteJSON(obj interface{}) error {
	data, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return w.WriteMessage(data)
}

// NewlineFrameWriter writes newline-delimited JSON messages (for MCP stdio)
type NewlineFrameWriter struct {
	writer io.Writer
}

// NewNewlineFrameWriter creates a newline frame writer
func NewNewlineFrameWriter(w io.Writer) *NewlineFrameWriter {
	return &NewlineFrameWriter{writer: w}
}

// WriteJSON marshals object and writes with newline delimiter
func (w *NewlineFrameWriter) WriteJSON(obj interface{}) error {
	data, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.writer.Write(data)
	return err
}

// NewlineFrameReader reads newline-delimited JSON messages
type NewlineFrameReader struct {
	scanner *bufio.Scanner
	// head is the start of a line over maxLineBytes, set while the rest of
	// that line is being skipped.
	head []byte
}

const (
	maxLineBytes = 10 * 1024 * 1024
	// idWindow is how much of each end of an oversized line is searched for
	// the request ID.
	idWindow = 256
)

// MessageError reports one message that could not be used. The stream is still
// in sync, so the next read can succeed. Any other read error is permanent.
type MessageError struct {
	Err error
	// TooLarge is set when the message was skipped for its size. ID is then
	// its raw JSON request ID, or null if that was not found.
	TooLarge bool
	ID       json.RawMessage
}

func (e *MessageError) Error() string { return e.Err.Error() }
func (e *MessageError) Unwrap() error { return e.Err }

// Clients write the ID either before the params or as the last field. Both
// patterns are anchored to the message's own braces, so an "id" inside the
// params cannot match.
var (
	leadingID  = regexp.MustCompile(`^\s*\{\s*(?:"jsonrpc"\s*:\s*"2\.0"\s*,\s*)?"id"\s*:\s*(-?\d+|"[^"\\]*")\s*,`)
	trailingID = regexp.MustCompile(`,\s*"id"\s*:\s*(-?\d+|"[^"\\]*")\s*\}\s*$`)
)

func oversizedMessageID(head, tail []byte) json.RawMessage {
	if raw, ok := bloodaccel.OversizedMessageID(head, tail); ok {
		return json.RawMessage(raw)
	}
	match := leadingID.FindSubmatch(head)
	if match == nil {
		match = trailingID.FindSubmatch(tail)
	}
	if match == nil || !json.Valid(match[1]) {
		return json.RawMessage("null")
	}
	return append(json.RawMessage(nil), match[1]...)
}

// NewNewlineFrameReader creates a newline frame reader
func NewNewlineFrameReader(r io.Reader) *NewlineFrameReader {
	reader := &NewlineFrameReader{scanner: bufio.NewScanner(r)}
	// Increase buffer size to handle large messages (MCP spec mentions 10MB+)
	reader.scanner.Buffer(make([]byte, 64*1024), maxLineBytes)
	reader.scanner.Split(reader.split)
	return reader
}

// split is bufio.ScanLines, except that it skips a line that fills the buffer
// and returns only its end. Scanner itself would fail every later read.
func (r *NewlineFrameReader) split(data []byte, atEOF bool) (int, []byte, error) {
	if r.head == nil {
		advance, token, err := bufio.ScanLines(data, atEOF)
		if advance > 0 || len(data) < maxLineBytes {
			return advance, token, err
		}
		r.head = append(r.head, data[:idWindow]...)
	}
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return max(0, len(data)-idWindow), nil, nil
}

// UnmarshalPreservingNumbers decodes JSON with json.Number for all numeric
// values. Incoming MCP messages must never pass through float64: launch
// inputs require exact integer decoding end-to-end (design/03), and float64
// silently rounds values above 2^53.
func UnmarshalPreservingNumbers(data []byte, obj interface{}) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(obj); err != nil {
		return err
	}
	// json.Unmarshal semantics: exactly one value. Decoder.Decode stops at
	// the first value, so trailing data must be rejected explicitly or a
	// second message would be silently discarded.
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected data after JSON message")
	}
	return nil
}

// ReadJSON reads one newline-delimited JSON message
func (r *NewlineFrameReader) ReadJSON(obj interface{}) error {
	if !r.scanner.Scan() {
		if err := r.scanner.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	if r.head != nil {
		id := oversizedMessageID(r.head, r.scanner.Bytes())
		r.head = nil
		return &MessageError{Err: fmt.Errorf("message exceeds the %d byte limit", maxLineBytes), TooLarge: true, ID: id}
	}
	return decodeMessage(r.scanner.Bytes(), obj)
}

func decodeMessage(data []byte, obj interface{}) error {
	if err := UnmarshalPreservingNumbers(data, obj); err != nil {
		return &MessageError{Err: err}
	}
	return nil
}

// AutoFrameReader detects the incoming stream framing and reads messages accordingly.
type AutoFrameReader struct {
	reader        *bufio.Reader
	mode          FramingMode
	newlineReader *NewlineFrameReader
}

// NewAutoFrameReader creates a reader that supports both Content-Length framing
// and newline-delimited JSON. MCP stdio uses Content-Length framing, but the
// newline variant is kept for backwards compatibility with existing clients.
func NewAutoFrameReader(r io.Reader) *AutoFrameReader {
	return &AutoFrameReader{
		reader: bufio.NewReader(r),
	}
}

// Mode returns the detected framing mode.
func (r *AutoFrameReader) Mode() FramingMode {
	return r.mode
}

// ReadJSON reads a single message using the detected framing.
func (r *AutoFrameReader) ReadJSON(obj interface{}) error {
	if r.mode == FramingUnknown {
		mode, err := r.detectMode()
		if err != nil {
			return err
		}
		r.mode = mode
	}

	switch r.mode {
	case FramingLSP:
		data, err := (&LSPFrameReader{reader: r.reader}).ReadMessage()
		if err != nil {
			return err
		}
		return decodeMessage(data, obj)
	case FramingNewline:
		if r.newlineReader == nil {
			r.newlineReader = NewNewlineFrameReader(r.reader)
		}
		return r.newlineReader.ReadJSON(obj)
	default:
		return fmt.Errorf("unsupported framing mode: %d", r.mode)
	}
}

func (r *AutoFrameReader) detectMode() (FramingMode, error) {
	for {
		b, err := r.reader.Peek(1)
		if err != nil {
			return FramingUnknown, err
		}

		switch b[0] {
		case '{', '[':
			return FramingNewline, nil
		case 'C', 'c':
			return FramingLSP, nil
		case ' ', '\t', '\r', '\n':
			if _, err := r.reader.ReadByte(); err != nil {
				return FramingUnknown, err
			}
		default:
			return FramingUnknown, fmt.Errorf("unknown frame prefix %q", b[0])
		}
	}
}

// AutoFrameWriter writes responses using the chosen framing mode.
type AutoFrameWriter struct {
	writer io.Writer
	mode   FramingMode
	mu     sync.Mutex
}

// NewAutoFrameWriter creates a writer whose framing mode is set once the first
// client message is decoded.
func NewAutoFrameWriter(w io.Writer) *AutoFrameWriter {
	return &AutoFrameWriter{writer: w}
}

// SetMode selects the framing mode used by WriteJSON.
func (w *AutoFrameWriter) SetMode(mode FramingMode) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.mode = mode
}

// WriteJSON marshals and writes a JSON message using the configured framing.
func (w *AutoFrameWriter) WriteJSON(obj interface{}) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	switch w.mode {
	case FramingLSP:
		return NewLSPFrameWriter(w.writer).WriteJSON(obj)
	case FramingNewline:
		return NewNewlineFrameWriter(w.writer).WriteJSON(obj)
	default:
		return fmt.Errorf("frame writer mode not set")
	}
}
