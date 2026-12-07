package mcp

import (
	"context"
	"encoding/json"
	"fmt"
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

func setupPerfBenchServer(tb testing.TB, toolCount int) (*Server, func()) {
	tb.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	token := "bench-token-12345"

	tools := make([]map[string]interface{}, 0, toolCount)
	for i := 0; i < toolCount; i++ {
		tools = append(tools, map[string]interface{}{
			"name":        fmt.Sprintf("example/action_%03d", i),
			"description": fmt.Sprintf("Perform example action %03d on the active game state with configurable options and diagnostics. (Game: example)", i),
			"inputSchema": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"target": map[string]interface{}{"type": "string", "description": "Target identifier"},
					"limit":  map[string]interface{}{"type": "integer", "description": "Maximum items"},
				},
			},
			"outputSchema": map[string]interface{}{},
			"tags":         []string{"read-only", "diagnostic"},
		})
	}
	// One non-bypass tool for attention-gate measurement
	tools = append(tools, map[string]interface{}{
		"name":        "example/mutate_state",
		"description": "Mutate game state and return payload.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"size": map[string]interface{}{"type": "integer"},
			},
		},
		"outputSchema": map[string]interface{}{},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := util.NewLSPFrameReader(c)
				w := util.NewLSPFrameWriter(c)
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
							"agentId": "bench-agent",
							"capabilities": map[string]interface{}{
								"methods": []string{
									gabpruntime.MethodToolsList,
									gabpruntime.MethodToolsCall,
									gabpruntime.MethodAttentionCurrent,
									gabpruntime.MethodAttentionAck,
									"events/subscribe",
								},
								"events": []string{
									gabp.AttentionOpenedChannel,
									gabp.AttentionUpdatedChannel,
									gabp.AttentionClearedChannel,
								},
							},
						}
					case gabpruntime.MethodToolsList:
						payload = map[string]interface{}{"tools": tools}
					case gabpruntime.MethodAttentionCurrent:
						payload = map[string]interface{}{"attention": nil}
					case "events/subscribe":
						payload = map[string]interface{}{"subscribed": []string{
							gabp.AttentionOpenedChannel,
							gabp.AttentionUpdatedChannel,
							gabp.AttentionClearedChannel,
						}}
					case gabpruntime.MethodToolsCall:
						size := 100
						if params, ok := req.Params.(map[string]interface{}); ok {
							if args, ok := params["parameters"].(map[string]interface{}); ok {
								if s, ok := args["size"].(float64); ok && int(s) > 0 {
									size = int(s)
								}
							}
						}
						payload = map[string]interface{}{
							"ok":   true,
							"data": strings.Repeat("x", size),
						}
					default:
						payload = map[string]interface{}{}
					}
					resp := util.NewGABPResponse(req.ID, payload)
					if err := w.WriteJSON(resp); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	srv := NewServerForTesting(tb, util.NewLogger("error"))
	cfg := &config.GamesConfig{}
	if err := cfg.AddGame(config.GameConfig{
		ID:         "example",
		Name:       "Example Game",
		LaunchMode: "DirectPath",
		Target:     "/opt/example/GameName.exe",
	}); err != nil {
		tb.Fatalf("add game: %v", err)
	}
	srv.RegisterGameManagementTools(cfg, 10*time.Millisecond, 50*time.Millisecond)

	// Publish a v2 runtime claim so claimBoundClient + lease refresh exercise the real production path.
	now := time.Now().UTC()
	claim := process.RuntimeState{
		SchemaVersion: process.RuntimeSchemaVersion,
		GameID:        "example",
		LaunchID:      "bench-launch-1",
		Generation:    1,
		Phase:         process.PhaseActive,
		Status:        process.RuntimeStateStatusRunning,
		Endpoint:      &process.RuntimeEndpoint{Port: port, Token: token},
		UpdatedAt:     now,
	}
	if err := process.SaveRuntimeState("example", srv.configDir, claim); err != nil {
		tb.Fatalf("save claim: %v", err)
	}

	connector := NewServerGABPConnector(srv, 10*time.Millisecond, 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := connector.AttemptConnection(ctx, "example", port, token); err != nil {
		tb.Fatalf("connect: %v", err)
	}

	cleanup := func() {
		srv.Shutdown()
		_ = ln.Close()
		<-done
	}
	return srv, cleanup
}

func wireBytes(tb testing.TB, msg *Message) int {
	tb.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		tb.Fatalf("marshal: %v", err)
	}
	return len(b)
}

func TestPerfBaselineReport(t *testing.T) {
	srv, cleanup := setupPerfBenchServer(t, 128)
	defer cleanup()

	initResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 1, Method: "initialize"})
	toolsListResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 2, Method: "tools/list"})
	gamesListResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 3, Method: "tools/call", Params: map[string]interface{}{"name": "games_list", "arguments": map[string]interface{}{}}})
	statusResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 4, Method: "tools/call", Params: map[string]interface{}{"name": "games_status", "arguments": map[string]interface{}{"gameId": "example"}}})
	namesBriefResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 5, Method: "tools/call", Params: map[string]interface{}{"name": "games_tool_names", "arguments": map[string]interface{}{"gameId": "example", "brief": true, "limit": 200}}})
	namesPlainResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 6, Method: "tools/call", Params: map[string]interface{}{"name": "games_tool_names", "arguments": map[string]interface{}{"gameId": "example", "limit": 200}}})
	detailResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 7, Method: "tools/call", Params: map[string]interface{}{"name": "games_tool_detail", "arguments": map[string]interface{}{"gameId": "example", "tool": "example/action_000"}}})
	callSmallResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 8, Method: "tools/call", Params: map[string]interface{}{"name": "games_call_tool", "arguments": map[string]interface{}{"gameId": "example", "tool": "example/mutate_state", "arguments": map[string]interface{}{"size": 100}}}})
	callMedResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 9, Method: "tools/call", Params: map[string]interface{}{"name": "games_call_tool", "arguments": map[string]interface{}{"gameId": "example", "tool": "example/mutate_state", "arguments": map[string]interface{}{"size": 4000}}}})
	callLargeCappedResp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 10, Method: "tools/call", Params: map[string]interface{}{"name": "games_call_tool", "arguments": map[string]interface{}{"gameId": "example", "tool": "example/mutate_state", "arguments": map[string]interface{}{"size": 50000}, "maxResultChars": 8192}}})

	for name, r := range map[string]*Message{"detail": detailResp, "small": callSmallResp, "med": callMedResp, "largeCapped": callLargeCappedResp} {
		var tr ToolResult
		if err := decodeResult(r.Result, &tr); err != nil || tr.IsError {
			t.Fatalf("%s call unexpectedly errored: err=%v result=%+v", name, err, tr)
		}
	}

	initB := wireBytes(t, initResp)
	toolsListB := wireBytes(t, toolsListResp)
	namesBriefB := wireBytes(t, namesBriefResp)
	largeCappedB := wireBytes(t, callLargeCappedResp)

	t.Logf("WIRE BYTES:")
	t.Logf("  initialize:                        %d bytes", initB)
	t.Logf("  tools/list:                        %d bytes", toolsListB)
	t.Logf("  games_list:                        %d bytes", wireBytes(t, gamesListResp))
	t.Logf("  games_status(example):             %d bytes", wireBytes(t, statusResp))
	t.Logf("  games_tool_names(128, brief):      %d bytes", namesBriefB)
	t.Logf("  games_tool_names(128, plain):      %d bytes", wireBytes(t, namesPlainResp))
	t.Logf("  games_tool_detail(1 tool):         %d bytes", wireBytes(t, detailResp))
	t.Logf("  games_call_tool(100B payload):     %d bytes", wireBytes(t, callSmallResp))
	t.Logf("  games_call_tool(4KB payload):      %d bytes", wireBytes(t, callMedResp))
	t.Logf("  games_call_tool(50KB, cap 8192):   %d bytes", largeCappedB)

	// Guard token-budget regressions with explicit ceilings.
	if toolsListB > 6000 {
		t.Fatalf("tools/list regressed above 6000 B budget: %d B", toolsListB)
	}
	if initB > 600 {
		t.Fatalf("initialize regressed above 600 B budget: %d B", initB)
	}
	if largeCappedB > 9000 {
		t.Fatalf("capped 50KB call_tool regressed above 9000 B budget: %d B", largeCappedB)
	}
}

func BenchmarkMCPCallToolMutate(b *testing.B) {
	srv, cleanup := setupPerfBenchServer(b, 128)
	defer cleanup()

	msg := &Message{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: map[string]interface{}{
			"name": "games_call_tool",
			"arguments": map[string]interface{}{
				"gameId":    "example",
				"tool":      "example/mutate_state",
				"arguments": map[string]interface{}{"size": 100},
			},
		},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := srv.HandleMessage(msg)
		if resp == nil || resp.Error != nil {
			b.Fatalf("call failed: %#v", resp)
		}
		if tr, ok := resp.Result.(*ToolResult); !ok || tr.IsError {
			b.Fatalf("tool call returned error: %#v", resp.Result)
		}
	}
}

func BenchmarkMCPCallToolBypass(b *testing.B) {
	srv, cleanup := setupPerfBenchServer(b, 128)
	defer cleanup()

	msg := &Message{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: map[string]interface{}{
			"name": "games_call_tool",
			"arguments": map[string]interface{}{
				"gameId":    "example",
				"tool":      "example/action_000",
				"arguments": map[string]interface{}{"size": 100},
			},
		},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := srv.HandleMessage(msg)
		if resp == nil || resp.Error != nil {
			b.Fatalf("call failed: %#v", resp)
		}
		if tr, ok := resp.Result.(*ToolResult); !ok || tr.IsError {
			b.Fatalf("tool call returned error: %#v", resp.Result)
		}
	}
}

func BenchmarkMCPToolNamesBrief(b *testing.B) {
	srv, cleanup := setupPerfBenchServer(b, 128)
	defer cleanup()

	msg := &Message{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: map[string]interface{}{
			"name": "games_tool_names",
			"arguments": map[string]interface{}{
				"gameId": "example",
				"brief":  true,
				"limit":  200,
			},
		},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := srv.HandleMessage(msg)
		if resp == nil || resp.Error != nil {
			b.Fatalf("call failed: %#v", resp)
		}
		if tr, ok := resp.Result.(*ToolResult); !ok || tr.IsError {
			b.Fatalf("tool call returned error: %#v", resp.Result)
		}
	}
}
