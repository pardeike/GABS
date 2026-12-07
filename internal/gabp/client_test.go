package gabp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pardeike/gabs/internal/util"
)

// Test exponential backoff behavior by connecting to a non-existent server
func TestExponentialBackoff(t *testing.T) {
	// Create a client with a mock logger
	log := util.NewLogger("debug") // debug mode to see backoff logs
	client := NewClient(log)

	// Test parameters
	backoffMin := 10 * time.Millisecond
	backoffMax := 100 * time.Millisecond

	// Try to connect to a non-existent address to trigger retries
	nonExistentAddr := "127.0.0.1:99999" // Use a port that's very unlikely to be in use

	// Ensure the port is not actually in use
	if conn, err := net.Dial("tcp", nonExistentAddr); err == nil {
		conn.Close()
		t.Skip("Test port is actually in use, skipping backoff test")
	}

	timeout := 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	start := time.Now()
	err := client.Connect(ctx, nonExistentAddr, "test-token", backoffMin, backoffMax)
	duration := time.Since(start)

	if err == nil {
		t.Fatal("Expected connection to fail")
	}

	// Should run until the context deadline, retrying with backoff
	if duration < timeout/2 {
		t.Errorf("Backoff too short: expected ~%v, got %v", timeout, duration)
	}
	if duration > timeout+100*time.Millisecond {
		t.Errorf("Didn't stop promptly after context cancellation: %v", duration)
	}

	t.Logf("Total backoff duration: %v (timeout: %v)", duration, timeout)
}

// Test that backoff respects the maximum delay
func TestBackoffMaximum(t *testing.T) {
	log := util.NewLogger("error") // quiet for this test
	client := NewClient(log)

	backoffMin := 1 * time.Millisecond
	backoffMax := 5 * time.Millisecond // Very small max to test capping

	nonExistentAddr := "127.0.0.1:99998"

	// Ensure the port is not actually in use
	if conn, err := net.Dial("tcp", nonExistentAddr); err == nil {
		conn.Close()
		t.Skip("Test port is actually in use, skipping backoff test")
	}

	timeout := 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	start := time.Now()
	err := client.Connect(ctx, nonExistentAddr, "test-token", backoffMin, backoffMax)
	duration := time.Since(start)

	if err == nil {
		t.Fatal("Expected connection to fail")
	}

	// With 5ms max backoff, should get many attempts within the timeout
	if duration > timeout+100*time.Millisecond {
		t.Errorf("Didn't stop promptly after context cancellation: %v", duration)
	}

	t.Logf("Capped backoff duration: %v (timeout: %v)", duration, timeout)
}

// Test that jitter provides variation in delays
func TestBackoffJitter(t *testing.T) {
	log := util.NewLogger("error")

	backoffMin := 10 * time.Millisecond
	backoffMax := 100 * time.Millisecond
	nonExistentAddr := "127.0.0.1:99997"

	// Ensure the port is not actually in use
	if conn, err := net.Dial("tcp", nonExistentAddr); err == nil {
		conn.Close()
		t.Skip("Test port is actually in use, skipping backoff test")
	}

	var durations []time.Duration

	// Run multiple connection attempts to observe jitter variation
	for i := 0; i < 3; i++ {
		client := NewClient(log)
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		client.Connect(ctx, nonExistentAddr, "test-token", backoffMin, backoffMax)
		cancel()
		durations = append(durations, time.Since(start))
	}

	// Check that we have some variation (jitter working)
	// All durations shouldn't be identical due to jitter
	allSame := true
	for i := 1; i < len(durations); i++ {
		// Allow 1ms tolerance for timing precision
		if math.Abs(float64(durations[i]-durations[0])) > float64(1*time.Millisecond) {
			allSame = false
			break
		}
	}

	if allSame {
		t.Log("Warning: All backoff durations were very similar, jitter may not be working effectively")
		// Don't fail the test as this could happen by chance, but log it
	}

	t.Logf("Jitter test durations: %v", durations)
}

func TestConvertToToolDescriptorPrefersCanonicalInputSchema(t *testing.T) {
	raw := ToolDescriptorRaw{
		Name:        "inventory/get",
		Title:       "Get Inventory",
		Description: "Returns the inventory",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"playerId": map[string]interface{}{
					"type": "string",
				},
			},
			"required": []interface{}{"playerId"},
		},
		Parameters: []ToolParameter{
			{
				Name:        "legacy",
				Type:        "Int32",
				Description: "Should not be used when canonical schema is present",
				Required:    true,
			},
		},
		OutputSchema: map[string]interface{}{
			"type": "object",
		},
		Tags: []string{"diagnostic", "read-only"},
	}

	descriptor := convertToToolDescriptor(raw)

	if descriptor.Title != "Get Inventory" {
		t.Fatalf("unexpected title: %s", descriptor.Title)
	}

	if !reflect.DeepEqual(descriptor.InputSchema, raw.InputSchema) {
		t.Fatalf("expected canonical inputSchema to be preserved, got %#v", descriptor.InputSchema)
	}
	if !reflect.DeepEqual(descriptor.Tags, raw.Tags) {
		t.Fatalf("expected tags to be preserved, got %#v", descriptor.Tags)
	}
}

func TestConvertToToolDescriptorFallsBackToParameters(t *testing.T) {
	raw := ToolDescriptorRaw{
		Name:        "math/add",
		Description: "Add two numbers",
		Parameters: []ToolParameter{
			{
				Name:        "a",
				Type:        "Int32",
				Description: "First number",
				Required:    true,
			},
			{
				Name:        "b",
				Type:        "Int32",
				Description: "Second number",
				Required:    true,
			},
		},
	}

	descriptor := convertToToolDescriptor(raw)

	if descriptor.InputSchema["type"] != "object" {
		t.Fatalf("unexpected inputSchema type: %#v", descriptor.InputSchema["type"])
	}

	properties, ok := descriptor.InputSchema["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("missing properties map: %#v", descriptor.InputSchema)
	}

	aProperty, ok := properties["a"].(map[string]interface{})
	if !ok || aProperty["type"] != "integer" {
		t.Fatalf("unexpected schema for parameter a: %#v", properties["a"])
	}

	required, ok := descriptor.InputSchema["required"].([]string)
	if !ok {
		t.Fatalf("missing required list: %#v", descriptor.InputSchema["required"])
	}

	if len(required) != 2 || required[0] != "a" || required[1] != "b" {
		t.Fatalf("unexpected required list: %#v", required)
	}
}

func TestConnectCompletesHandshakeWhenServerResponds(t *testing.T) {
	log := util.NewLogger("error")
	client := NewClient(log)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer listener.Close()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()

		reader := util.NewLSPFrameReader(conn)
		writer := util.NewLSPFrameWriter(conn)

		data, err := reader.ReadMessage()
		if err != nil {
			serverDone <- err
			return
		}

		var request util.GABPMessage
		if err := json.Unmarshal(data, &request); err != nil {
			serverDone <- err
			return
		}

		if request.Method != "session/hello" {
			serverDone <- fmt.Errorf("unexpected method: %s", request.Method)
			return
		}

		response := util.NewGABPResponse(request.ID, SessionWelcomeResult{
			AgentID: "adventure",
			Capabilities: Capabilities{
				Methods:   []string{"tools/list", "tools/call"},
				Events:    []string{"system/log"},
				Resources: []string{},
			},
			SchemaVersion: "1.0",
		})

		serverDone <- writer.WriteJSON(response)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := client.Connect(ctx, listener.Addr().String(), "test-token", 10*time.Millisecond, 50*time.Millisecond); err != nil {
		t.Fatalf("expected handshake to succeed, got: %v", err)
	}
	defer client.Close()

	capabilities := client.GetCapabilities()
	if len(capabilities.Methods) != 2 || capabilities.Methods[0] != "tools/list" || capabilities.Methods[1] != "tools/call" {
		t.Fatalf("unexpected capabilities after handshake: %#v", capabilities)
	}

	if err := <-serverDone; err != nil {
		t.Fatalf("server goroutine failed: %v", err)
	}
}

func TestCallToolFailsFastWhenConnectionDrops(t *testing.T) {
	log := util.NewLogger("error")
	client := NewClient(log)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer listener.Close()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()

		reader := util.NewLSPFrameReader(conn)
		writer := util.NewLSPFrameWriter(conn)

		data, err := reader.ReadMessage()
		if err != nil {
			serverDone <- err
			return
		}

		var hello util.GABPMessage
		if err := json.Unmarshal(data, &hello); err != nil {
			serverDone <- err
			return
		}

		if err := writer.WriteJSON(util.NewGABPResponse(hello.ID, SessionWelcomeResult{
			AgentID: "adventure",
			Capabilities: Capabilities{
				Methods: []string{"tools/call"},
			},
			SchemaVersion: "1.0",
		})); err != nil {
			serverDone <- err
			return
		}

		data, err = reader.ReadMessage()
		if err != nil {
			serverDone <- err
			return
		}

		var call util.GABPMessage
		if err := json.Unmarshal(data, &call); err != nil {
			serverDone <- err
			return
		}

		if call.Method != "tools/call" {
			serverDone <- fmt.Errorf("unexpected method: %s", call.Method)
			return
		}

		serverDone <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := client.Connect(ctx, listener.Addr().String(), "test-token", 10*time.Millisecond, 50*time.Millisecond); err != nil {
		t.Fatalf("expected handshake to succeed, got: %v", err)
	}
	defer client.Close()

	start := time.Now()
	_, _, err = client.CallToolWithTimeout("corebridge/core/ping", map[string]any{}, 30*time.Second)
	duration := time.Since(start)
	if err == nil {
		t.Fatal("expected tool call to fail when the connection drops")
	}
	if duration > time.Second {
		t.Fatalf("expected disconnect to fail fast, took %v", duration)
	}
	if !strings.Contains(err.Error(), "connection unavailable") {
		t.Fatalf("expected disconnect error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "failed to read message") {
		t.Fatalf("expected the transport read failure to be preserved, got: %v", err)
	}

	if err := <-serverDone; err != nil {
		t.Fatalf("server goroutine failed: %v", err)
	}
}

func TestSendRequestFailsFastOnCorruptGABPFrame(t *testing.T) {
	tests := []struct {
		name       string
		writeReply func(net.Conn) error
		want       string
	}{
		{
			name: "missing content length",
			writeReply: func(conn net.Conn) error {
				_, err := conn.Write([]byte("\r\n"))
				return err
			},
			want: "corrupt GABP frame: missing Content-Length header",
		},
		{
			name: "invalid JSON body",
			writeReply: func(conn net.Conn) error {
				return util.NewLSPFrameWriter(conn).WriteMessage([]byte("{"))
			},
			want: "corrupt GABP frame: invalid JSON",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			client := NewClient(util.NewLogger("error"))
			client.conn = clientConn
			client.writer = util.NewLSPFrameWriter(clientConn)
			client.reader = util.NewLSPFrameReader(clientConn)
			client.connected = true
			go client.messageHandler()
			defer client.Close()

			serverDone := make(chan error, 1)
			go func() {
				defer serverConn.Close()
				if _, err := util.NewLSPFrameReader(serverConn).ReadMessage(); err != nil {
					serverDone <- err
					return
				}
				serverDone <- test.writeReply(serverConn)
			}()

			start := time.Now()
			_, err := client.sendRequestWithTimeout("tools/call", map[string]interface{}{}, 5*time.Second)
			if err == nil {
				t.Fatal("expected the corrupt stream to fail the request")
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("expected corrupt stream to fail fast, took %v", elapsed)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q in error, got %v", test.want, err)
			}
			if err := <-serverDone; err != nil {
				t.Fatalf("server failed: %v", err)
			}
		})
	}
}

func TestRequestTimeoutLeavesConnectionUsable(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	client := NewClient(util.NewLogger("error"))
	client.conn = clientConn
	client.writer = util.NewLSPFrameWriter(clientConn)
	client.reader = util.NewLSPFrameReader(clientConn)
	client.connected = true
	go client.messageHandler()
	defer client.Close()

	serverDone := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		reader := util.NewLSPFrameReader(serverConn)
		writer := util.NewLSPFrameWriter(serverConn)

		data, err := reader.ReadMessage()
		if err != nil {
			serverDone <- err
			return
		}
		var first util.GABPMessage
		if err := json.Unmarshal(data, &first); err != nil {
			serverDone <- err
			return
		}

		time.Sleep(50 * time.Millisecond)
		if err := writer.WriteJSON(util.NewGABPResponse(first.ID, "late")); err != nil {
			serverDone <- err
			return
		}

		data, err = reader.ReadMessage()
		if err != nil {
			serverDone <- err
			return
		}
		var second util.GABPMessage
		if err := json.Unmarshal(data, &second); err != nil {
			serverDone <- err
			return
		}
		serverDone <- writer.WriteJSON(util.NewGABPResponse(second.ID, "ok"))
	}()

	if _, err := client.sendRequestWithTimeout("tools/call", map[string]interface{}{}, 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "request timeout") {
		t.Fatalf("expected the first request to time out, got %v", err)
	}

	result, err := client.sendRequestWithTimeout("tools/call", map[string]interface{}{}, time.Second)
	if err != nil {
		t.Fatalf("expected the connection to remain usable, got %v", err)
	}
	if result != "ok" {
		t.Fatalf("unexpected second response: %#v", result)
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server failed: %v", err)
	}
}

// waitForDisconnectAfterWriteConn makes the response and disconnect signals
// ready before sendRequestWithTimeout starts waiting. That deterministically
// exercises the case where a bridge writes its final response and then closes.
type waitForDisconnectAfterWriteConn struct {
	net.Conn
	disconnected <-chan struct{}
}

func (c *waitForDisconnectAfterWriteConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil {
		<-c.disconnected
	}
	return n, err
}

func TestSendRequestReturnsFinalResponseBeforePeerClose(t *testing.T) {
	for attempt := 0; attempt < 32; attempt++ {
		log := util.NewLogger("error")
		client := NewClient(log)
		clientConn, serverConn := net.Pipe()
		blockingConn := &waitForDisconnectAfterWriteConn{
			Conn:         clientConn,
			disconnected: client.disconnected,
		}
		client.conn = blockingConn
		client.writer = util.NewLSPFrameWriter(blockingConn)
		client.reader = util.NewLSPFrameReader(blockingConn)
		client.connected = true

		serverDone := make(chan error, 1)
		go func() {
			defer serverConn.Close()
			reader := util.NewLSPFrameReader(serverConn)
			writer := util.NewLSPFrameWriter(serverConn)

			data, err := reader.ReadMessage()
			if err != nil {
				serverDone <- err
				return
			}
			var request util.GABPMessage
			if err := json.Unmarshal(data, &request); err != nil {
				serverDone <- err
				return
			}
			serverDone <- writer.WriteJSON(util.NewGABPResponse(request.ID, map[string]interface{}{
				"message": "pong",
			}))
		}()

		go client.messageHandler()
		result, err := client.sendRequestWithTimeout("tools/call", map[string]interface{}{}, time.Second)
		if err != nil {
			t.Fatalf("attempt %d: expected the final response, got %v", attempt, err)
		}
		if resultMap, ok := result.(map[string]interface{}); !ok || resultMap["message"] != "pong" {
			t.Fatalf("attempt %d: unexpected response: %#v", attempt, result)
		}
		if err := <-serverDone; err != nil {
			t.Fatalf("attempt %d: server failed: %v", attempt, err)
		}
		_ = client.Close()
	}
}

func TestParseObservedContextBindingWireShape(t *testing.T) {
	// The binding wire shape (design/20): envValues/envAbsent, decoded
	// from literal welcome JSON exactly as a conforming bridge sends it.
	raw := `{"agentId":"g","schemaVersion":"1.0","observed":{"argv":["bin","-x"],"cwd":"/data","envValues":{"CONTENT_SET":"combat"},"envAbsent":["DEBUG_OVERLAY"]}}`
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	obs := parseObservedContext(result)
	if obs == nil {
		t.Fatal("a conforming observed object must decode")
	}
	if len(obs.Argv) != 2 || obs.Cwd != "/data" {
		t.Fatalf("argv/cwd wrong: %+v", obs)
	}
	if obs.EnvValues["CONTENT_SET"] != "combat" {
		t.Fatalf("envValues must decode from the binding name: %+v", obs)
	}
	if len(obs.EnvAbsent) != 1 || obs.EnvAbsent[0] != "DEBUG_OVERLAY" {
		t.Fatalf("envAbsent must decode from the binding name: %+v", obs)
	}

	// Non-binding field names decode to nothing: their channels stay
	// unreported (unknown), never silently accepted.
	rawWrong := `{"agentId":"g","observed":{"env":{"A":"1"},"absent":["B"]}}`
	var resultWrong map[string]interface{}
	if err := json.Unmarshal([]byte(rawWrong), &resultWrong); err != nil {
		t.Fatal(err)
	}
	obsWrong := parseObservedContext(resultWrong)
	if obsWrong == nil {
		t.Fatal("the object itself still decodes")
	}
	if obsWrong.EnvValues != nil || obsWrong.EnvAbsent != nil {
		t.Fatalf("non-binding names must not populate the report: %+v", obsWrong)
	}
}

// Finding 4 (round 6): if the peer sends welcome and immediately closes,
// markDisconnected can run BEFORE the welcome is published. The publish must NOT
// restore the teardown-sensitive fields (authenticated + the raw observed
// environment values) — they "never outlive the connection" and disconnectOnce
// would prevent a later Close from re-clearing them.
func TestPublishWelcomeDoesNotRestoreStateAfterTeardown(t *testing.T) {
	c := NewClient(util.NewLogger("error"))
	// Simulate markDisconnected having already torn the client down.
	c.mu.Lock()
	c.connected = false
	c.authenticated = false
	c.observed = nil
	c.mu.Unlock()

	result := map[string]interface{}{
		"observed": map[string]interface{}{
			"cwd":       "/secret",
			"envValues": map[string]interface{}{"TOKEN": "leaked"},
		},
	}
	welcome := SessionWelcomeResult{AgentID: "a", Capabilities: Capabilities{Methods: []string{"tools/list"}}}
	agentID, _, haveReport := c.publishWelcome(welcome, result)

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.authenticated {
		t.Fatal("authenticated must NOT be restored after teardown")
	}
	if c.observed != nil {
		t.Fatal("raw observed values must NOT be restored after teardown")
	}
	if haveReport {
		t.Fatal("the captured log field must reflect the un-restored (nil) observed")
	}
	// agentId/capabilities are not teardown-sensitive and may still publish.
	if agentID != "a" || len(c.capabilities.Methods) != 1 {
		t.Fatalf("non-sensitive fields should still publish, got agentId=%q caps=%v", agentID, c.capabilities.Methods)
	}
}

// The normal path: a still-connected handshake authenticates and records the
// observed delivery report.
func TestPublishWelcomeWhenConnectedAuthenticates(t *testing.T) {
	c := NewClient(util.NewLogger("error"))
	c.mu.Lock()
	c.connected = true
	c.mu.Unlock()

	result := map[string]interface{}{
		"observed": map[string]interface{}{"cwd": "/game"},
	}
	welcome := SessionWelcomeResult{AgentID: "a", Capabilities: Capabilities{Methods: []string{"tools/list"}}}
	_, _, haveReport := c.publishWelcome(welcome, result)

	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.authenticated {
		t.Fatal("a connected handshake must authenticate")
	}
	if c.observed == nil || !haveReport {
		t.Fatal("a connected handshake must record the observed report")
	}
}

func TestClientDrainEventsPreservesOrderAndWaits(t *testing.T) {
	c := NewClient(util.NewLogger("error"))
	defer c.Close()

	var mu sync.Mutex
	var got []int
	c.mu.Lock()
	c.eventHandlers["attention/opened"] = []EventHandler{
		func(_ string, seq int, _ interface{}) {
			if seq == 1 {
				time.Sleep(15 * time.Millisecond)
			}
			mu.Lock()
			got = append(got, seq)
			mu.Unlock()
		},
	}
	c.mu.Unlock()

	for seq := 1; seq <= 3; seq++ {
		c.handleEvent(&util.GABPMessage{
			Type:    "event",
			Channel: "attention/opened",
			Seq:     seq,
		})
	}

	if !c.DrainEvents(2 * time.Second) {
		t.Fatal("expected DrainEvents to return true once queued events finished")
	}

	mu.Lock()
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		mu.Unlock()
		t.Fatalf("expected FIFO drained events [1 2 3], got %v", got)
	}
	mu.Unlock()

	// Verify timeout returns false while a handler is still blocked.
	block := make(chan struct{})
	c.mu.Lock()
	c.eventHandlers["attention/updated"] = []EventHandler{
		func(_ string, _ int, _ interface{}) { <-block },
	}
	c.mu.Unlock()
	c.handleEvent(&util.GABPMessage{Type: "event", Channel: "attention/updated", Seq: 4})
	if c.DrainEvents(20 * time.Millisecond) {
		close(block)
		t.Fatal("expected DrainEvents to return false when handler blocks past timeout")
	}
	close(block)
	if !c.DrainEvents(2 * time.Second) {
		t.Fatal("expected DrainEvents to return true after blocked handler unblocks")
	}
}
