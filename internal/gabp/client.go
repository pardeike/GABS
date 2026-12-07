package gabp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/netip"
	goruntime "runtime"
	"sync"
	"time"

	"github.com/google/uuid"
	gabpruntime "github.com/pardeike/gabp-runtime/runtime"
	"github.com/pardeike/gabs/internal/util"
	"github.com/pardeike/gabs/internal/version"
)

// Client speaks framed GABP messages over TCP.
type Client struct {
	conn              net.Conn
	writer            *util.LSPFrameWriter
	reader            *util.LSPFrameReader
	token             string
	agentId           string
	authenticated     bool
	observed          *ObservedContext
	capabilities      Capabilities
	pendingReqs       map[string]chan *util.GABPMessage
	mu                sync.RWMutex
	log               util.Logger
	eventHandlers     map[string][]EventHandler
	sequences         map[string]int
	eventMu           sync.Mutex
	eventQueue        []queuedEvent
	eventNotify       chan struct{}
	eventWorkerOnce   sync.Once
	eventDispatching  bool
	eventDrained      chan struct{}
	eventWorkerExited bool
	connected         bool
	disconnected      chan struct{}
	disconnectErr     error
	disconnectOnce    sync.Once
	onDisconnect      func(error)
}

// EventHandler is a function that handles events
type EventHandler func(channel string, seq int, payload interface{})

type queuedEvent struct {
	channel  string
	seq      int
	payload  interface{}
	handlers []EventHandler
}

var (
	ErrClientNotConnected = errors.New("GABP client is not connected")
	ErrClientClosed       = errors.New("GABP client connection closed")
)

const defaultRequestTimeout = 30 * time.Second

type Capabilities = gabpruntime.Capabilities
type Limits = gabpruntime.Limits
type SessionHelloParams = gabpruntime.SessionHelloParams
type ClientInfo = gabpruntime.ClientInfo
type SessionWelcomeResult = gabpruntime.SessionWelcomeResult
type AppInfo = gabpruntime.AppInfo
type ServerInfo = gabpruntime.ServerInfo

// NewClient creates a new GABP client
func NewClient(log util.Logger) *Client {
	// Seed the global random number generator for backoff jitter
	// Use current time with nanosecond precision to avoid identical seeds
	rand.Seed(time.Now().UnixNano())

	return &Client{
		pendingReqs:   make(map[string]chan *util.GABPMessage),
		eventHandlers: make(map[string][]EventHandler),
		sequences:     make(map[string]int),
		eventNotify:   make(chan struct{}, 1),
		log:           log,
		disconnected:  make(chan struct{}),
	}
}

// Connect dials the GABP server and performs the handshake.
// Retries with exponential backoff until ctx is cancelled.
func (c *Client) Connect(ctx context.Context, addr string, token string, backoffMin, backoffMax time.Duration) error {
	c.token = token

	// Connect with retry/backoff
	var conn net.Conn
	var err error

	// Implement proper exponential backoff with jitter.
	// Respects backoffMin and backoffMax parameters with exponential growth
	// and randomized jitter to avoid thundering herd problems when multiple games
	// try to connect simultaneously.
	for attempts := 0; ; attempts++ {
		if ctx.Err() != nil {
			return fmt.Errorf("connect cancelled: %w", ctx.Err())
		}

		var d net.Dialer
		conn, err = d.DialContext(ctx, "tcp", addr)
		if err == nil {
			break
		}
		c.log.Debugw("connection attempt failed", "attempt", attempts+1, "error", err)

		if ctx.Err() != nil {
			return fmt.Errorf("connect cancelled after %d attempts: %w", attempts+1, ctx.Err())
		}

		// Calculate exponential backoff: backoffMin * 2^attempts
		multiplier := math.Pow(2, float64(attempts))
		backoffDelay := time.Duration(float64(backoffMin) * multiplier)
		// Cap at backoffMax
		if backoffDelay > backoffMax {
			backoffDelay = backoffMax
		}

		// Add jitter: ±25% randomization to prevent thundering herd
		jitterRange := float64(backoffDelay) * 0.25
		jitter := time.Duration(rand.Float64()*2*jitterRange - jitterRange)
		finalDelay := backoffDelay + jitter
		// Ensure we never go below backoffMin or above backoffMax
		if finalDelay < backoffMin {
			finalDelay = backoffMin
		}
		if finalDelay > backoffMax {
			finalDelay = backoffMax
		}

		c.log.Debugw("backing off before retry", "attempt", attempts+1, "delay", finalDelay, "baseDelay", backoffDelay)
		select {
		case <-time.After(finalDelay):
		case <-ctx.Done():
			return fmt.Errorf("connect cancelled during backoff: %w", ctx.Err())
		}
	}

	c.conn = conn
	c.writer = util.NewLSPFrameWriter(conn)
	c.reader = util.NewLSPFrameReader(conn)
	c.connected = true

	// Start the reader loop before the handshake so the welcome response can
	// be delivered to the pending request channel.
	go c.messageHandler()

	// Perform handshake in a way that observes ctx cancellation.
	handshakeTimeout := timeoutFromContextOrDefault(ctx, defaultRequestTimeout)
	handshakeErrCh := make(chan error, 1)
	go func() {
		handshakeErrCh <- c.handshakeWithTimeout(handshakeTimeout)
	}()

	select {
	case <-ctx.Done():
		// Context was cancelled while waiting for handshake; close the
		// connection to abort any in-flight operations and return the error.
		c.connected = false
		_ = conn.Close()
		return ctx.Err()
	case err := <-handshakeErrCh:
		if err != nil {
			// Handshake failed; ensure we do not leave the client in a
			// connected state and that the connection is cleaned up.
			c.connected = false
			_ = conn.Close()
			return err
		}
	}

	return nil
}

// AuthenticatedTCPAddresses returns the two endpoints of the live GABP
// connection. An address from the welcome payload is not process evidence.
func (c *Client) AuthenticatedTCPAddresses() (local, remote netip.AddrPort) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.connected || !c.authenticated || c.conn == nil {
		return local, remote
	}
	from, okFrom := c.conn.LocalAddr().(*net.TCPAddr)
	to, okTo := c.conn.RemoteAddr().(*net.TCPAddr)
	if !okFrom || !okTo {
		return local, remote
	}
	return from.AddrPort(), to.AddrPort()
}

func (c *Client) handshakeWithTimeout(timeout time.Duration) error {
	// Send session/hello
	launchId := uuid.New().String()
	params := SessionHelloParams{
		Token:         c.token,
		BridgeVersion: version.Get(),  // Use actual runtime version
		Platform:      goruntime.GOOS, // Detect actual platform
		LaunchID:      launchId,
		ClientInfo: &ClientInfo{
			Name:    "gabs",
			Version: version.Get(),
		},
	}

	result, err := c.sendRequestWithTimeout(gabpruntime.MethodSessionHello, params, timeout)
	if err != nil {
		return fmt.Errorf("handshake failed: %w", err)
	}

	// Parse welcome response
	var welcome SessionWelcomeResult
	if err := mapToStruct(result, &welcome); err != nil {
		return fmt.Errorf("failed to parse welcome: %w", err)
	}

	agentID, methodCount, haveReport := c.publishWelcome(welcome, result)
	c.log.Infow("GABP handshake complete", "agentId", agentID, "methods", methodCount, "deliveryReport", haveReport)
	return nil
}

// publishWelcome commits the handshake result in ONE locked step and returns the
// log fields captured atomically. authenticated and the raw observed environment
// values are teardown-sensitive: markDisconnected (fired once via disconnectOnce)
// clears them and they must "never outlive the connection". If the peer sent
// welcome and immediately closed, that teardown can run BEFORE this publish;
// restoring authenticated/observed here would strand post-teardown state no
// later Close can clear. So they are set ONLY while still connected.
// agentId/capabilities are not cleared on disconnect, so they publish
// unconditionally. Reading the log fields inside the lock keeps c.observed from
// being read without it.
func (c *Client) publishWelcome(welcome SessionWelcomeResult, result interface{}) (agentID string, methodCount int, haveReport bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.agentId = welcome.AgentID
	c.capabilities = welcome.Capabilities
	if c.connected {
		c.observed = parseObservedContext(result)
		c.authenticated = true
	}
	return c.agentId, len(c.capabilities.Methods), c.observed != nil
}

// ObservedContext is the optional, backward-compatible welcome-time
// delivery report in the binding wire shape (design/20):
// observed: {argv, cwd, envValues: {name: value}, envAbsent: [name]}.
// A name in envValues was observed with that value; a name in envAbsent
// was checked and is absent; a name in neither list was not reported.
// GABS hashes locally, compares, and discards — the raw values never
// persist.
type ObservedContext struct {
	Argv      []string          `json:"argv,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	EnvValues map[string]string `json:"envValues,omitempty"`
	EnvAbsent []string          `json:"envAbsent,omitempty"`
}

// parseObservedContext extracts the optional `observed` field from the raw
// welcome result. Older bridges omit it entirely — nil, never an empty
// report (the aggregation matrix distinguishes the two, design/03).
func parseObservedContext(result interface{}) *ObservedContext {
	resultMap, ok := result.(map[string]interface{})
	if !ok {
		return nil
	}
	raw, exists := resultMap["observed"]
	if !exists || raw == nil {
		return nil
	}
	var obs ObservedContext
	if err := mapToStruct(raw, &obs); err != nil {
		return nil
	}
	return &obs
}

// TakeObservedContext atomically removes and returns the welcome-time
// delivery report (nil when the bridge reported none, or when it was
// already consumed). The design promise is hash-compare-DISCARD: the raw
// observed values — which can include sensitive configured env values —
// must not stay reachable for the connection lifetime.
func (c *Client) TakeObservedContext() *ObservedContext {
	c.mu.Lock()
	defer c.mu.Unlock()
	obs := c.observed
	c.observed = nil
	return obs
}

func timeoutFromContextOrDefault(ctx context.Context, fallback time.Duration) time.Duration {
	if ctx == nil {
		return fallback
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		return fallback
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return time.Millisecond
	}

	return remaining
}

func (c *Client) messageHandler() {
	var loopErr error
	defer func() {
		_ = c.markDisconnected(loopErr, true)
	}()

	// The read loop runs on the TRANSPORT flag: it must serve the
	// handshake itself, before the client counts as authenticated.
	for c.transportUp() {
		data, err := c.reader.ReadMessage()
		if err != nil {
			if util.IsFrameProtocolError(err) {
				c.log.Errorw("corrupt GABP frame", "error", err)
				loopErr = fmt.Errorf("corrupt GABP frame: %w", err)
			} else if !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
				c.log.Errorw("failed to read message", "error", err)
				loopErr = fmt.Errorf("failed to read message: %w", err)
			} else {
				c.log.Infow("GABP connection closed", "error", err)
				loopErr = fmt.Errorf("failed to read message: %w", err)
			}
			break
		}

		var msg util.GABPMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			c.log.Errorw("corrupt GABP frame", "error", err)
			loopErr = fmt.Errorf("corrupt GABP frame: invalid JSON: %w", err)
			break
		}

		c.handleMessage(&msg)
	}
}

func (c *Client) handleMessage(msg *util.GABPMessage) {
	switch msg.Type {
	case gabpruntime.MessageTypeResponse:
		c.handleResponse(msg)
	case gabpruntime.MessageTypeEvent:
		c.handleEvent(msg)
	default:
		c.log.Warnw("unknown message type", "type", msg.Type, "id", msg.ID)
	}
}

func (c *Client) handleResponse(msg *util.GABPMessage) {
	c.mu.RLock()
	ch, exists := c.pendingReqs[msg.ID]
	c.mu.RUnlock()

	if exists {
		select {
		case ch <- msg:
		case <-time.After(5 * time.Second):
			c.log.Warnw("response channel timeout", "id", msg.ID)
		}
	} else {
		c.log.Warnw("received response for unknown request", "id", msg.ID)
	}
}

func (c *Client) handleEvent(msg *util.GABPMessage) {
	c.mu.RLock()
	rawHandlers := c.eventHandlers[msg.Channel]
	var handlers []EventHandler
	if len(rawHandlers) > 0 {
		handlers = append([]EventHandler(nil), rawHandlers...)
	}
	c.mu.RUnlock()

	if len(handlers) == 0 {
		return
	}

	c.eventWorkerOnce.Do(func() {
		go c.dispatchEvents()
	})

	c.eventMu.Lock()
	if c.eventWorkerExited {
		c.eventMu.Unlock()
		return
	}
	c.eventQueue = append(c.eventQueue, queuedEvent{
		channel:  msg.Channel,
		seq:      msg.Seq,
		payload:  msg.Payload,
		handlers: handlers,
	})
	c.eventMu.Unlock()

	select {
	case c.eventNotify <- struct{}{}:
	default:
	}
}

// DrainEvents waits until all GABP events already enqueued (or currently
// executing) on the single event worker have finished running, up to timeout.
// Returns true if the queue drained (or no worker is running), false if timeout
// expired while events were still pending. If timeout <= 0, DrainEvents waits
// without a deadline. In steady state with no pending events it takes a single
// mutex check. Must not be called from inside an EventHandler.
func (c *Client) DrainEvents(timeout time.Duration) bool {
	if c == nil {
		return true
	}
	var deadline <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		c.eventMu.Lock()
		if c.eventWorkerExited || (len(c.eventQueue) == 0 && !c.eventDispatching) {
			c.eventMu.Unlock()
			return true
		}
		if c.eventDrained == nil {
			c.eventDrained = make(chan struct{})
		}
		ch := c.eventDrained
		c.eventMu.Unlock()

		if deadline == nil && timeout > 0 {
			timer = time.NewTimer(timeout)
			deadline = timer.C
		}
		select {
		case <-ch:
		case <-deadline:
			return false
		}
	}
}

// dispatchEvents delivers queued GABP events strictly in TCP arrival order on
// a single worker goroutine so messageHandler never blocks on handlers and
// handlers never observe out-of-order lifecycle transitions (e.g. cleared
// overtaking opened).
func (c *Client) dispatchEvents() {
	for {
		for {
			c.eventMu.Lock()
			if len(c.eventQueue) == 0 {
				c.eventDispatching = false
				if c.eventDrained != nil {
					close(c.eventDrained)
					c.eventDrained = nil
				}
				c.eventMu.Unlock()
				break
			}
			c.eventDispatching = true
			ev := c.eventQueue[0]
			c.eventQueue[0] = queuedEvent{}
			c.eventQueue = c.eventQueue[1:]
			if len(c.eventQueue) == 0 {
				c.eventQueue = nil
			}
			c.eventMu.Unlock()

			for _, handler := range ev.handlers {
				handler(ev.channel, ev.seq, ev.payload)
			}
		}

		select {
		case <-c.eventNotify:
		case <-c.disconnected:
			// Drain any events already enqueued before disconnect, then exit.
			c.eventMu.Lock()
			remaining := c.eventQueue
			c.eventQueue = nil
			if len(remaining) > 0 {
				c.eventDispatching = true
			}
			c.eventMu.Unlock()
			for _, ev := range remaining {
				for _, handler := range ev.handlers {
					handler(ev.channel, ev.seq, ev.payload)
				}
			}
			c.eventMu.Lock()
			c.eventDispatching = false
			c.eventWorkerExited = true
			if c.eventDrained != nil {
				close(c.eventDrained)
				c.eventDrained = nil
			}
			c.eventMu.Unlock()
			return
		}
	}
}

func (c *Client) sendRequest(method string, params interface{}) (interface{}, error) {
	return c.sendRequestWithTimeout(method, params, defaultRequestTimeout)
}

func (c *Client) sendRequestWithTimeout(method string, params interface{}, timeout time.Duration) (interface{}, error) {
	req := util.NewGABPRequest(method, params)
	writer, disconnected, err := c.prepareRequest()
	if err != nil {
		return nil, err
	}

	// Register response channel
	respCh := make(chan *util.GABPMessage, 1)
	c.mu.Lock()
	c.pendingReqs[req.ID] = respCh
	c.mu.Unlock()

	// Clean up on exit
	defer func() {
		c.mu.Lock()
		delete(c.pendingReqs, req.ID)
		c.mu.Unlock()
	}()

	// Send request
	if err := writer.WriteJSON(req); err != nil {
		c.markDisconnected(fmt.Errorf("failed to write request: %w", err), true)
		return nil, c.connectionUnavailableError()
	}

	// Wait for response
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	responseResult := func(resp *util.GABPMessage) (interface{}, error) {
		if resp.Error != nil {
			return nil, fmt.Errorf("GABP error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}

	select {
	case resp := <-respCh:
		return responseResult(resp)
	case <-disconnected:
		// messageHandler delivers each complete response before it can observe
		// the following EOF. If both signals are ready, select may choose the
		// disconnect arbitrarily; preserve the response already received from
		// the peer rather than converting a successful final reply into a
		// connection error.
		select {
		case resp := <-respCh:
			return responseResult(resp)
		default:
		}
		return nil, c.connectionUnavailableError()
	case <-timer.C:
		return nil, fmt.Errorf("request timeout after %s", timeout)
	}
}

// ToolParameter represents a tool parameter from Lib.GAB
type ToolParameter struct {
	Name         string      `json:"name"`
	Type         string      `json:"type"`
	Description  string      `json:"description,omitempty"`
	Required     bool        `json:"required"`
	DefaultValue interface{} `json:"defaultValue,omitempty"`
}

// ToolDescriptorRaw is the raw format from Lib.GAB
type ToolDescriptorRaw struct {
	Name         string                 `json:"name"`
	Title        string                 `json:"title,omitempty"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  map[string]interface{} `json:"inputSchema,omitempty"`
	Parameters   []ToolParameter        `json:"parameters,omitempty"`
	OutputSchema map[string]interface{} `json:"outputSchema,omitempty"`
	RequiresAuth bool                   `json:"requiresAuth,omitempty"`
	Tags         []string               `json:"tags,omitempty"`
}

// ToolDescriptor is the normalized format for MCP
type ToolDescriptor struct {
	Name         string                 `json:"name"`
	Title        string                 `json:"title,omitempty"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  map[string]interface{} `json:"inputSchema,omitempty"`
	OutputSchema map[string]interface{} `json:"outputSchema,omitempty"`
	Tags         []string               `json:"tags,omitempty"`
}

// convertToToolDescriptor converts a raw Lib.GAB tool descriptor to MCP format
func convertToToolDescriptor(raw ToolDescriptorRaw) ToolDescriptor {
	inputSchema := raw.InputSchema
	if len(inputSchema) == 0 {
		inputSchema = buildInputSchemaFromParameters(raw.Parameters)
	}

	properties := make(map[string]interface{})
	required := []string{}
	_ = properties
	_ = required

	return ToolDescriptor{
		Name:         raw.Name,
		Title:        raw.Title,
		Description:  raw.Description,
		InputSchema:  inputSchema,
		OutputSchema: raw.OutputSchema,
		Tags:         raw.Tags,
	}
}

func buildInputSchemaFromParameters(parameters []ToolParameter) map[string]interface{} {
	properties := make(map[string]interface{})
	required := []string{}

	for _, p := range parameters {
		prop := map[string]interface{}{
			"type": mapTypeToJSONSchema(p.Type),
		}
		if p.Description != "" {
			prop["description"] = p.Description
		}
		if p.DefaultValue != nil {
			prop["default"] = p.DefaultValue
		}
		properties[p.Name] = prop

		if p.Required {
			required = append(required, p.Name)
		}
	}

	inputSchema := map[string]interface{}{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		inputSchema["required"] = required
	}

	return inputSchema
}

// mapTypeToJSONSchema converts C# type names to JSON Schema types
func mapTypeToJSONSchema(typeName string) string {
	switch typeName {
	case "String", "string":
		return "string"
	case "Int32", "Int64", "int", "long":
		return "integer"
	case "Single", "Double", "float", "double":
		return "number"
	case "Boolean", "bool":
		return "boolean"
	default:
		return "string"
	}
}

func (c *Client) ListTools() ([]ToolDescriptor, error) {
	return c.ListToolsWithTimeout(defaultRequestTimeout)
}

func (c *Client) ListToolsWithTimeout(timeout time.Duration) ([]ToolDescriptor, error) {
	result, err := c.sendRequestWithTimeout(gabpruntime.MethodToolsList, map[string]interface{}{}, timeout)
	if err != nil {
		return nil, err
	}

	// The response is { "tools": [...] }, so extract the tools array
	resultMap, ok := result.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("unexpected response type: %T", result)
	}

	toolsData, exists := resultMap["tools"]
	if !exists {
		return []ToolDescriptor{}, nil
	}

	// Parse as raw format from Lib.GAB
	var rawTools []ToolDescriptorRaw
	if err := mapToStruct(toolsData, &rawTools); err != nil {
		return nil, fmt.Errorf("failed to parse tools: %w", err)
	}

	// Convert to MCP format
	tools := make([]ToolDescriptor, len(rawTools))
	for i, raw := range rawTools {
		tools[i] = convertToToolDescriptor(raw)
	}

	return tools, nil
}

func (c *Client) CallTool(name string, args map[string]any) (map[string]any, bool, error) {
	return c.CallToolWithTimeout(name, args, defaultRequestTimeout)
}

// CallToolWithTimeout calls a tool with a custom timeout
func (c *Client) CallToolWithTimeout(name string, args map[string]any, timeout time.Duration) (map[string]any, bool, error) {
	params := map[string]interface{}{
		"name":       name,
		"parameters": args,
	}

	result, err := c.sendRequestWithTimeout(gabpruntime.MethodToolsCall, params, timeout)
	if err != nil {
		return nil, true, err
	}

	// Convert result to map
	resultMap, ok := result.(map[string]interface{})
	if !ok {
		return map[string]any{"value": result}, false, nil
	}

	return resultMap, false, nil
}

// SubscribeEvents subscribes to event channels
func (c *Client) SubscribeEvents(channels []string, handler EventHandler) error {
	return c.SubscribeEventsWithTimeout(channels, handler, defaultRequestTimeout)
}

// SubscribeEventsWithTimeout subscribes to event channels with an explicit request timeout.
func (c *Client) SubscribeEventsWithTimeout(channels []string, handler EventHandler, timeout time.Duration) error {
	// Register handler
	c.mu.Lock()
	for _, ch := range channels {
		c.eventHandlers[ch] = append(c.eventHandlers[ch], handler)
	}
	c.mu.Unlock()

	// Send subscription request
	params := map[string]interface{}{
		"channels": channels,
	}
	_, err := c.sendRequestWithTimeout("events/subscribe", params, timeout)
	return err
}

// GetCapabilities returns the server capabilities from the welcome response
func (c *Client) GetCapabilities() Capabilities {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.capabilities
}

// IsConnected reports a usable connection: the transport is up AND the
// session handshake authenticated. A dialed-but-unauthenticated client is
// never "connected" to consumers — internal request
// plumbing uses the transport flag directly.
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected && c.authenticated
}

func (c *Client) transportUp() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// DisconnectError returns the reason the GABP transport last disconnected.
func (c *Client) DisconnectError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.disconnectErr
}

// SetDisconnectHandler registers a callback invoked when the transport drops unexpectedly.
func (c *Client) SetDisconnectHandler(handler func(error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onDisconnect = handler
}

// Close gracefully closes the GABP connection
func (c *Client) Close() error {
	return c.markDisconnected(nil, false)
}

// mapToStruct converts a generic interface{} to a specific struct
func mapToStruct(src interface{}, dst interface{}) error {
	data, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func (c *Client) prepareRequest() (*util.LSPFrameWriter, <-chan struct{}, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.connected || c.writer == nil {
		return nil, nil, c.connectionUnavailableErrorLocked()
	}

	return c.writer, c.disconnected, nil
}

func (c *Client) connectionUnavailableError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connectionUnavailableErrorLocked()
}

func (c *Client) connectionUnavailableErrorLocked() error {
	if c.disconnectErr != nil {
		return fmt.Errorf("GABP connection unavailable: %w", c.disconnectErr)
	}
	return ErrClientNotConnected
}

func (c *Client) markDisconnected(err error, notify bool) error {
	var closeErr error
	var callback func(error)
	disconnectErr := err
	if disconnectErr == nil {
		disconnectErr = ErrClientClosed
	}

	c.disconnectOnce.Do(func() {
		c.mu.Lock()
		c.connected = false
		c.authenticated = false
		c.observed = nil // raw observed values never outlive the connection
		c.disconnectErr = disconnectErr
		callback = c.onDisconnect
		conn := c.conn
		c.mu.Unlock()

		if conn != nil {
			closeErr = conn.Close()
		}
		close(c.disconnected)
	})

	if notify && callback != nil {
		callback(disconnectErr)
	}

	return closeErr
}
