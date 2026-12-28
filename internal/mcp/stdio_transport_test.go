package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/pardeike/gabs/internal/util"
)

func TestServeUsesLSPFramingForLSPClients(t *testing.T) {
	log := util.NewLogger("error")
	server := NewServerForTesting(t, log)

	request := Message{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]interface{}{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]interface{}{},
			"clientInfo": map[string]interface{}{
				"name":    "test-client",
				"version": "1.0.0",
			},
		},
	}

	body, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var stdout bytes.Buffer
	wire := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	if err := server.Serve(bytes.NewBufferString(wire), &stdout); err != nil {
		t.Fatalf("serve: %v", err)
	}

	reader := util.NewLSPFrameReader(bytes.NewReader(stdout.Bytes()))
	responseData, err := reader.ReadMessage()
	if err != nil {
		t.Fatalf("read lsp response: %v", err)
	}

	var response Message
	if err := json.Unmarshal(responseData, &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	if response.ID != float64(1) && response.ID != 1 {
		t.Fatalf("unexpected response id: %#v", response.ID)
	}
	if response.Result == nil {
		t.Fatalf("expected initialize result, got nil")
	}
}

func TestInitializeIncludesServerInstructions(t *testing.T) {
	log := util.NewLogger("error")
	server := NewServerForTesting(t, log)

	response := server.HandleMessage(&Message{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]interface{}{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]interface{}{},
			"clientInfo": map[string]interface{}{
				"name":    "test-client",
				"version": "1.0.0",
			},
		},
	})
	if response == nil || response.Result == nil {
		t.Fatalf("expected initialize response, got %#v", response)
	}

	data, err := json.Marshal(response.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}

	var result InitializeResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	if result.Instructions == "" {
		t.Fatal("expected initialize instructions")
	}
	if !strings.Contains(result.Instructions, "games_tool_names") {
		t.Fatalf("instructions should mention GABS discovery flow: %q", result.Instructions)
	}
	if result.Capabilities.Tools == nil {
		t.Fatal("expected tools capability")
	}
	if result.Capabilities.Tools.ListChanged {
		t.Fatal("tools/list should be advertised as stable")
	}
}

func TestServeKeepsNewlineCompatibility(t *testing.T) {
	log := util.NewLogger("error")
	server := NewServerForTesting(t, log)

	request := Message{
		JSONRPC: "2.0",
		ID:      2,
		Method:  "initialize",
		Params: map[string]interface{}{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]interface{}{},
			"clientInfo": map[string]interface{}{
				"name":    "legacy-client",
				"version": "1.0.0",
			},
		},
	}

	body, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var stdout bytes.Buffer
	if err := server.Serve(bytes.NewBuffer(append(body, '\n')), &stdout); err != nil {
		t.Fatalf("serve: %v", err)
	}

	var response Message
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &response); err != nil {
		t.Fatalf("unmarshal newline response: %v", err)
	}

	if response.ID != float64(2) && response.ID != 2 {
		t.Fatalf("unexpected response id: %#v", response.ID)
	}
	if response.Result == nil {
		t.Fatalf("expected initialize result, got nil")
	}
}

func TestServeIgnoresInitializedNotification(t *testing.T) {
	log := util.NewLogger("error")
	server := NewServerForTesting(t, log)

	initialize := Message{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]interface{}{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]interface{}{},
			"clientInfo": map[string]interface{}{
				"name":    "codex-mcp-client",
				"version": "0.114.0",
			},
		},
	}
	initialized := Message{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
		Params:  map[string]interface{}{},
	}
	toolsList := Message{
		JSONRPC: "2.0",
		ID:      2,
		Method:  "tools/list",
		Params:  map[string]interface{}{},
	}

	var stdin bytes.Buffer
	for _, msg := range []Message{initialize, initialized, toolsList} {
		body, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		fmt.Fprintf(&stdin, "Content-Length: %d\r\n\r\n%s", len(body), body)
	}

	var stdout bytes.Buffer
	if err := server.Serve(&stdin, &stdout); err != nil {
		t.Fatalf("serve: %v", err)
	}

	reader := util.NewLSPFrameReader(bytes.NewReader(stdout.Bytes()))

	firstResponseData, err := reader.ReadMessage()
	if err != nil {
		t.Fatalf("read initialize response: %v", err)
	}

	var firstResponse Message
	if err := json.Unmarshal(firstResponseData, &firstResponse); err != nil {
		t.Fatalf("unmarshal initialize response: %v", err)
	}
	if firstResponse.ID != float64(1) && firstResponse.ID != 1 {
		t.Fatalf("unexpected initialize response id: %#v", firstResponse.ID)
	}
	if firstResponse.Result == nil {
		t.Fatal("expected initialize result, got nil")
	}

	secondResponseData, err := reader.ReadMessage()
	if err != nil {
		t.Fatalf("read tools/list response: %v", err)
	}

	var secondResponse Message
	if err := json.Unmarshal(secondResponseData, &secondResponse); err != nil {
		t.Fatalf("unmarshal tools/list response: %v", err)
	}
	if secondResponse.ID != float64(2) && secondResponse.ID != 2 {
		t.Fatalf("unexpected tools/list response id: %#v", secondResponse.ID)
	}
	if secondResponse.Error != nil {
		t.Fatalf("unexpected tools/list error: %+v", secondResponse.Error)
	}

	if _, err := reader.ReadMessage(); err != io.EOF {
		t.Fatalf("expected no response for initialized notification, got err=%v", err)
	}
}

func TestServeAnswersOversizedLineAndKeepsServing(t *testing.T) {
	server := NewServerForTesting(t, util.NewLogger("error"))
	stdin := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"a":"` + strings.Repeat("x", 11<<20) + `"}}` + "\n" +
		"\n" + // a blank line is not the end of the stream
		`{"jsonrpc":"2.0","id":2,"method":"initialize"}` + "\n"

	var stdout bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- server.Serve(strings.NewReader(stdin), &stdout) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve is stuck on the oversized line")
	}

	decoder := json.NewDecoder(&stdout)
	var rejected, initialized Message
	if err := decoder.Decode(&rejected); err != nil {
		t.Fatalf("read rejection: %v", err)
	}
	if rejected.ID != float64(1) || rejected.Error == nil || rejected.Error.Code != -32600 {
		t.Fatalf("unexpected rejection: %+v", rejected)
	}
	if err := decoder.Decode(&initialized); err != nil {
		t.Fatalf("read next response: %v", err)
	}
	if initialized.ID != float64(2) || initialized.Result == nil {
		t.Fatalf("unexpected next response: %+v", initialized)
	}
}

// brokenReader fails a few reads, then ends, so that a loop that retries
// finishes the test instead of hanging it.
type brokenReader struct{ reads int }

func (r *brokenReader) Read([]byte) (int, error) {
	if r.reads++; r.reads > 5 {
		return 0, io.EOF
	}
	return 0, io.ErrClosedPipe
}

func TestServeEndsOnPermanentReadError(t *testing.T) {
	server := NewServerForTesting(t, util.NewLogger("error"))
	stdin := &brokenReader{}
	if err := server.Serve(stdin, io.Discard); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("serve = %v after %d reads, want the read error", err, stdin.reads)
	}

	// Neither framing starts like this, and no later read can change that.
	if err := server.Serve(strings.NewReader("hello\n"), io.Discard); err == nil {
		t.Fatal("serve accepted a stream with unknown framing")
	}
}
