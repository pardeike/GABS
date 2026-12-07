package mcp

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	gabpruntime "github.com/pardeike/gabp-runtime/runtime"
	"github.com/pardeike/gabs/internal/config"
	"github.com/pardeike/gabs/internal/gabp"
	"github.com/pardeike/gabs/internal/process"
	"github.com/pardeike/gabs/internal/util"
)

func TestMCPBatchToolDetailAndFuzzyCandidates(t *testing.T) {
	srv, cleanup := setupPerfBenchServer(t, 5)
	defer cleanup()

	// 1. Collapsed doubled prefix: "example/action_000" -> "example_action_000"
	res := compactDiscoveryCall(t, srv, "games_tool_names", map[string]interface{}{
		"gameId": "example",
		"query":  "action_000|mutate",
		"brief":  true,
	})
	if res.IsError {
		t.Fatalf("multi-term query failed: %+v", res)
	}
	items := compactDiscoveryItems(t, res, "tools")
	if len(items) != 2 {
		t.Fatalf("multi-term query returned %d tools, want 2: %+v", len(items), items)
	}
	if items[0]["name"] != "example_action_000" {
		t.Fatalf("expected collapsed prefix name example_action_000, got %v", items[0]["name"])
	}
	if summary, _ := items[0]["summary"].(string); strings.Contains(summary, "(Game:") {
		t.Fatalf("summary must not contain redundant (Game: ...) suffix: %q", summary)
	}

	// Also verify legacy uncollapsed doubled alias still resolves
	legacy := compactDiscoveryCall(t, srv, "games_tool_detail", map[string]interface{}{
		"gameId": "example",
		"tool":   "example_example_action_000",
	})
	if legacy.IsError || legacy.StructuredContent["name"] != "example_action_000" {
		t.Fatalf("legacy uncollapsed alias should still resolve: %+v", legacy)
	}

	// 2. Batch games_tool_detail with tools:[...] + missing + omitted empty outputSchema
	batch := compactDiscoveryCall(t, srv, "games_tool_detail", map[string]interface{}{
		"gameId": "example",
		"tools":  []string{"example_action_000", "example_mutate_state", "example_does_not_exist"},
	})
	if batch.IsError {
		t.Fatalf("batch detail failed: %+v", batch)
	}
	batchTools := compactDiscoveryItems(t, batch, "tools")
	if len(batchTools) != 2 {
		t.Fatalf("batch detail returned %d tools, want 2", len(batchTools))
	}
	if _, hasEmptyOut := batchTools[0]["outputSchema"]; hasEmptyOut {
		t.Fatalf("empty outputSchema should be omitted: %+v", batchTools[0])
	}

	// 3. Fuzzy near-match candidates on wrong prefix
	miss := compactDiscoveryCall(t, srv, "games_tool_detail", map[string]interface{}{
		"gameId": "example",
		"tool":   "wrongprefix_mutate_state",
	})
	if !miss.IsError {
		t.Fatalf("expected error on missing tool")
	}
	cands := compactDiscoveryItems(t, miss, "candidates")
	if len(cands) == 0 || cands[0]["name"] != "example_mutate_state" {
		t.Fatalf("expected fuzzy candidate example_mutate_state, got %+v", cands)
	}
}

func TestMCPToolDetailReportsBridgeNotConnected(t *testing.T) {
	srv := NewServerForTesting(t, util.NewLogger("error"))
	cfg := &config.GamesConfig{}
	if err := cfg.AddGame(config.GameConfig{
		ID: "factory", Name: "Factory", LaunchMode: "DirectPath", Target: "/opt/example/GameName.exe",
	}); err != nil {
		t.Fatal(err)
	}
	srv.RegisterGameManagementTools(cfg, time.Millisecond, 5*time.Millisecond)

	res := compactDiscoveryCall(t, srv, "games_tool_detail", map[string]interface{}{
		"gameId": "factory",
		"tool":   "factory_ping",
	})
	if !res.IsError {
		t.Fatal("expected error when bridge is not connected")
	}
	if res.StructuredContent["code"] != "bridge_not_connected" {
		t.Fatalf("expected code=bridge_not_connected, got %+v", res.StructuredContent)
	}
}

func TestMCPCallToolTruncationAndUnlimited(t *testing.T) {
	srv, cleanup := setupPerfBenchServer(t, 2)
	defer cleanup()

	// Explicit maxResultChars cap truncates a 50KB payload without duplicating preview in structuredContent
	trunc := compactDiscoveryCall(t, srv, "games_call_tool", map[string]interface{}{
		"gameId":         "example",
		"tool":           "example_mutate_state",
		"arguments":      map[string]interface{}{"size": 50000},
		"maxResultChars": 8192,
	})
	if trunc.IsError {
		t.Fatalf("truncated call should not be an error: %+v", trunc)
	}
	if trunc.StructuredContent["truncated"] != true {
		t.Fatalf("expected truncated=true, got %+v", trunc.StructuredContent)
	}
	if _, hasDupPreview := trunc.StructuredContent["preview"]; hasDupPreview {
		t.Fatalf("structuredContent must not duplicate preview text: %+v", trunc.StructuredContent)
	}

	// Default (omitted / 0) preserves full BridgePassthrough payload
	full := compactDiscoveryCall(t, srv, "games_call_tool", map[string]interface{}{
		"gameId":    "example",
		"tool":      "example_mutate_state",
		"arguments": map[string]interface{}{"size": 20000},
	})
	if full.IsError {
		t.Fatalf("unlimited call errored: %+v", full)
	}
	if data, _ := full.StructuredContent["data"].(string); len(data) != 20000 {
		t.Fatalf("expected full 20000-byte payload, got len=%d", len(data))
	}
}

func TestMCPCallToolOneShotAckAttention(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	token := "ack-test-token"

	openAttn := &gabp.AttentionItem{
		AttentionID: "attn_99",
		State:       "open",
		Severity:    "error",
		Blocking:    true,
		Summary:     "Simulated blocking error",
	}

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := util.NewLSPFrameReader(conn)
		w := util.NewLSPFrameWriter(conn)
		var current *gabp.AttentionItem = openAttn
		for {
			data, err := r.ReadMessage()
			if err != nil {
				return
			}
			var req util.GABPMessage
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			var payload interface{}
			switch req.Method {
			case gabpruntime.MethodSessionHello:
				payload = map[string]interface{}{
					"agentId": "attn-agent",
					"capabilities": map[string]interface{}{
						"methods": []string{
							gabpruntime.MethodToolsList,
							gabpruntime.MethodToolsCall,
							gabpruntime.MethodAttentionCurrent,
							gabpruntime.MethodAttentionAck,
						},
					},
				}
			case gabpruntime.MethodToolsList:
				payload = map[string]interface{}{
					"tools": []map[string]interface{}{
						{"name": "example/do_work", "description": "Do work", "inputSchema": map[string]interface{}{"type": "object"}},
					},
				}
			case gabpruntime.MethodAttentionCurrent:
				payload = map[string]interface{}{"attention": current}
			case gabpruntime.MethodAttentionAck:
				current = nil
				payload = map[string]interface{}{"acknowledged": true, "attentionId": "attn_99", "currentAttention": nil}
			case gabpruntime.MethodToolsCall:
				payload = map[string]interface{}{"ok": true}
			}
			_ = w.WriteJSON(util.NewGABPResponse(req.ID, payload))
		}
	}()

	srv := NewServerForTesting(t, util.NewLogger("error"))
	cfg := &config.GamesConfig{}
	_ = cfg.AddGame(config.GameConfig{ID: "example", Name: "Example", LaunchMode: "DirectPath", Target: "/opt/example/GameName.exe"})
	srv.RegisterGameManagementTools(cfg, 10*time.Millisecond, 50*time.Millisecond)
	_ = process.SaveRuntimeState("example", srv.configDir, process.RuntimeState{
		SchemaVersion: process.RuntimeSchemaVersion,
		GameID:        "example",
		LaunchID:      "attn-launch-1",
		Generation:    1,
		Phase:         process.PhaseActive,
		Status:        process.RuntimeStateStatusRunning,
		Endpoint:      &process.RuntimeEndpoint{Port: port, Token: token},
		UpdatedAt:     time.Now().UTC(),
	})
	connRes := compactDiscoveryCall(t, srv, "games_connect", map[string]interface{}{"gameId": "example"})
	if connRes.IsError {
		t.Fatalf("connect failed: %+v", connRes)
	}

	// 1. Blocked call includes nextActions pointing to games_ack_attention with attentionId
	blocked := compactDiscoveryCall(t, srv, "games_call_tool", map[string]interface{}{
		"gameId": "example",
		"tool":   "example_do_work",
	})
	if !blocked.IsError || blocked.StructuredContent["status"] != "blocked_by_attention" {
		t.Fatalf("expected blocked_by_attention, got %+v", blocked)
	}
	nextActs := compactDiscoveryItems(t, blocked, "nextActions")
	if len(nextActs) == 0 || nextActs[0]["tool"] != "games_ack_attention" {
		t.Fatalf("blocked result must include games_ack_attention in nextActions: %+v", blocked.StructuredContent)
	}

	// 2. One-shot ackAttentionId unblocks and runs the tool in 1 call
	unblocked := compactDiscoveryCall(t, srv, "games_call_tool", map[string]interface{}{
		"gameId":         "example",
		"tool":           "example_do_work",
		"ackAttentionId": "attn_99",
	})
	if unblocked.IsError || unblocked.StructuredContent["ok"] != true {
		t.Fatalf("one-shot ackAttentionId failed: %+v", unblocked)
	}
}

func TestMCPConnectFastFailsOnDeadWorkloadPID(t *testing.T) {
	srv := NewServerForTesting(t, util.NewLogger("error"))
	cfg := &config.GamesConfig{}
	_ = cfg.AddGame(config.GameConfig{ID: "deadgame", Name: "Dead", LaunchMode: "DirectPath", Target: "/opt/example/GameName.exe"})
	srv.RegisterGameManagementTools(cfg, 10*time.Millisecond, 50*time.Millisecond)

	// Save a claim pointing to a definitely-dead PID and unused port.
	_ = process.SaveRuntimeState("deadgame", srv.configDir, process.RuntimeState{
		SchemaVersion: process.RuntimeSchemaVersion,
		GameID:        "deadgame",
		LaunchID:      "dead-launch-1",
		Generation:    1,
		Phase:         process.PhaseActive,
		Status:        process.RuntimeStateStatusRunning,
		GamePID:       99999999,
		PIDRole:       process.PIDRoleWorkload,
		Endpoint:      &process.RuntimeEndpoint{Port: unusedLocalPort(t), Token: "dead-token"},
		UpdatedAt:     time.Now().UTC(),
	})

	start := time.Now()
	res := compactDiscoveryCall(t, srv, "games_connect", map[string]interface{}{
		"gameId":  "deadgame",
		"timeout": 30,
	})
	elapsed := time.Since(start)
	if !res.IsError {
		t.Fatalf("expected error connecting to dead process: %+v", res)
	}
	if res.StructuredContent["code"] != "game_exited" {
		t.Fatalf("expected code=game_exited, got %+v", res.StructuredContent)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("games_connect should fail fast on dead PID, took %v", elapsed)
	}
}

func TestAttentionEpochGuardReturnsAuthoritativeItem(t *testing.T) {
	srv := NewServerForTesting(t, util.NewLogger("error"))
	client := gabp.NewClient(util.NewLogger("error"))
	srv.mu.Lock()
	srv.gabpClients["example"] = client
	srv.gabpAttention["example"] = &gameAttentionState{Supported: true}
	srv.mu.Unlock()

	epochBefore := srv.attentionEventEpoch("example")

	// Simulate a blocking push event arriving while an RPC snapshot is in flight.
	srv.handleGABPAttentionEventForClient("example", client, gabp.AttentionOpenedChannel, 1, map[string]interface{}{
		"attentionId": "attn_new",
		"state":       "open",
		"blocking":    true,
		"summary":     "Blocking error",
	})

	// Stale RPC returning nil must not overwrite the newer blocking event, and
	// must return the authoritative blocking item instead of nil.
	got := srv.setGameAttentionCurrentIfEpoch("example", client, epochBefore, nil)
	if got == nil || got.AttentionID != "attn_new" || !got.Blocking {
		t.Fatalf("expected authoritative blocking item attn_new, got %+v", got)
	}
	if cur := srv.getCurrentBlockingAttention("example"); cur == nil || cur.AttentionID != "attn_new" {
		t.Fatalf("expected cached blocking item attn_new to be preserved, got %+v", cur)
	}

	// Matching epoch commits cleanly (RPCs are serialized per game by attentionRPCMu).
	epochCurrent := srv.attentionEventEpoch("example")
	if committed := srv.setGameAttentionCurrentIfEpoch("example", client, epochCurrent, nil); committed != nil {
		t.Fatalf("expected nil after clearing commit, got %+v", committed)
	}
	if cur := srv.getCurrentBlockingAttention("example"); cur != nil {
		t.Fatalf("expected blocking item to be cleared, got %+v", cur)
	}
}
