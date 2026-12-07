package mcp

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pardeike/gabs/internal/config"
	"github.com/pardeike/gabs/internal/util"
	"pgregory.net/rapid"
)

var strictSafeToolNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

// Property 1 (OpenAI tool-name normalization & length bound):
// For any gameID, gabpName, and maxLength >= 10, safeMCPToolName and
// safeMCPToolNameWithCollisionSuffix always produce a non-empty strict-safe
// identifier within maxLength.
func TestPropertySafeMCPToolName(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		gameID := rapid.String().Draw(t, "gameID")
		gabpName := rapid.String().Draw(t, "gabpName")
		maxLen := rapid.IntRange(10, 128).Draw(t, "maxLen")

		got := safeMCPToolName(gameID, gabpName, maxLen)
		if len(got) == 0 || len(got) > maxLen {
			t.Fatalf("safeMCPToolName(%q, %q, %d) = %q (len %d), want 1..%d", gameID, gabpName, maxLen, got, len(got), maxLen)
		}
		if !strictSafeToolNameRE.MatchString(got) {
			t.Fatalf("safeMCPToolName(%q, %q, %d) = %q is not strict-safe", gameID, gabpName, maxLen, got)
		}

		collided := safeMCPToolNameWithCollisionSuffix(gameID, gabpName, maxLen)
		if len(collided) == 0 || len(collided) > maxLen {
			t.Fatalf("safeMCPToolNameWithCollisionSuffix(%q, %q, %d) = %q (len %d), want 1..%d", gameID, gabpName, maxLen, collided, len(collided), maxLen)
		}
		if !strictSafeToolNameRE.MatchString(collided) {
			t.Fatalf("safeMCPToolNameWithCollisionSuffix(%q, %q, %d) = %q is not strict-safe", gameID, gabpName, maxLen, collided)
		}
	})
}

// Property 2 (Commit 5b50c5c — checked duration arithmetic):
// clampedSecondsToDuration, clampedMillisToDuration, and addClampedDuration
// never overflow into negative values and are monotonic.
func TestPropertyClampedDurations(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := rapid.Int().Draw(t, "a")
		b := rapid.Int().Draw(t, "b")

		da := clampedSecondsToDuration(a)
		db := clampedSecondsToDuration(b)
		if da < 0 || db < 0 {
			t.Fatalf("negative clampedSecondsToDuration: a=%d->%v b=%d->%v", a, da, b, db)
		}
		if a <= b && da > db {
			t.Fatalf("clampedSecondsToDuration not monotonic: %d->%v > %d->%v", a, da, b, db)
		}

		ma := clampedMillisToDuration(a)
		mb := clampedMillisToDuration(b)
		if ma < 0 || mb < 0 {
			t.Fatalf("negative clampedMillisToDuration: a=%d->%v b=%d->%v", a, ma, b, mb)
		}
		if a <= b && ma > mb {
			t.Fatalf("clampedMillisToDuration not monotonic: %d->%v > %d->%v", a, ma, b, mb)
		}

		sum := addClampedDuration(da, db)
		if sum < 0 || sum < da || sum < db {
			t.Fatalf("addClampedDuration(%v, %v) = %v overflowed", da, db, sum)
		}
	})
}

// Property 3 (Commit 35e6a8a — exact MCP integer decoding):
// parseOptionalPositiveIntValue accepts positive integers losslessly, ignores
// non-positive integers (hasValue=false, err=nil), and rejects fractional floats.
func TestPropertyParseOptionalPositiveInt(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(-100000, 100000).Draw(t, "n")
		got, hasVal, errRes := parseOptionalPositiveIntValue(n, "k")
		if errRes != nil {
			t.Fatalf("unexpected error for int %d: %+v", n, errRes)
		}
		if n > 0 && (!hasVal || got != n) {
			t.Fatalf("positive int %d -> got=%d hasVal=%v", n, got, hasVal)
		}
		if n <= 0 && hasVal {
			t.Fatalf("non-positive int %d unexpectedly had value %d", n, got)
		}

		// Fractional float must always be rejected.
		base := rapid.IntRange(1, 10000).Draw(t, "base")
		frac := float64(base) + 0.5
		if _, _, errRes := parseOptionalPositiveIntValue(frac, "k"); errRes == nil || !errRes.IsError {
			t.Fatalf("fractional float %v was not rejected", frac)
		}
	})
}

// Property 4 (M1.9 — strict MCP argument validation):
// strictArgs returns nil iff every key in args is in allowed; otherwise returns
// IsError=true with stable code "unknown_argument".
func TestPropertyStrictArgs(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		allowed := rapid.SliceOfN(rapid.StringMatching(`[a-z]{1,8}`), 0, 6).Draw(t, "allowed")
		allowedSet := make(map[string]bool, len(allowed))
		for _, k := range allowed {
			allowedSet[k] = true
		}

		args := rapid.MapOfN(rapid.StringMatching(`[a-z]{1,8}`), rapid.Just[interface{}](1), 0, 8).Draw(t, "args")
		hasUnknown := false
		for k := range args {
			if !allowedSet[k] {
				hasUnknown = true
				break
			}
		}

		res := strictArgs(args, allowed...)
		if hasUnknown {
			if res == nil || !res.IsError || res.StructuredContent["code"] != "unknown_argument" {
				t.Fatalf("expected unknown_argument error for args=%v allowed=%v, got %+v", args, allowed, res)
			}
		} else if res != nil {
			t.Fatalf("unexpected error for valid args=%v allowed=%v: %+v", args, allowed, res)
		}
	})
}

// Property 5 (Attention gate bypass contract):
// Any tool with a recognized bypass tag always bypasses; mutation names without
// bypass tags never bypass.
func TestPropertyAttentionBypass(t *testing.T) {
	bypassTags := []string{"attention-bypass", "diagnostic", "diagnostics", "health", "lifecycle", "observation", "read-only", "status", "telemetry"}
	rapid.Check(t, func(t *rapid.T) {
		tag := rapid.SampledFrom(bypassTags).Draw(t, "tag")
		name := rapid.StringMatching(`[a-z]{3,8}_[a-z]{3,8}`).Draw(t, "name")
		tool := Tool{
			Name: name,
			Meta: map[string]interface{}{toolMetaTags: []string{tag}},
		}
		if !shouldBypassAttentionGateForTool(tool, name, name) {
			t.Fatalf("tool %q with bypass tag %q must bypass attention gate", name, tag)
		}

		// Arbitrary non-bypass mutation names without bypass tags must NOT bypass.
		verb := rapid.SampledFrom([]string{"spawn", "delete", "move", "craft", "set", "build", "click"}).Draw(t, "verb")
		noun := rapid.SampledFrom([]string{"entity", "block", "item", "unit", "target", "preset"}).Draw(t, "noun")
		mutName := "example_" + verb + "_" + noun
		mutTool := Tool{Name: mutName, Meta: map[string]interface{}{toolMetaTags: []string{"mutation"}}}
		if shouldBypassAttentionGateForTool(mutTool, mutName, verb+"/"+noun) {
			t.Fatalf("mutation tool %q must not bypass attention gate", mutName)
		}
	})
}

// Property 6 (Commit 77c20c1 — BridgePassthrough provenance):
// gabpCallSuccessResult preserves BridgePassthrough and completeFailureAttribution
// never injects GABS attribution keys into a BridgePassthrough payload.
func TestPropertyBridgePassthroughPreserved(t *testing.T) {
	srv := NewServerForTesting(t, util.NewLogger("error"))
	rapid.Check(t, func(t *rapid.T) {
		codeVal := rapid.SampledFrom([]string{"spawn_failed", "config_invalid", "custom_game_code", ""}).Draw(t, "code")
		payload := map[string]interface{}{
			"code": codeVal,
			"ok":   true,
		}
		res := gabpCallSuccessResult(payload)
		srv.completeFailureAttribution("games_call_tool", res)
		if !res.BridgePassthrough {
			t.Fatal("BridgePassthrough must be true")
		}
		if res.StructuredContent["code"] != codeVal {
			t.Fatalf("game payload code mutated: got %v want %v", res.StructuredContent["code"], codeVal)
		}
		if _, leaked := res.StructuredContent["causeClass"]; leaked {
			t.Fatal("GABS attribution leaked into BridgePassthrough payload")
		}
	})
}

// Property 7 (UTF-8 validity of brief descriptions):
// toolBriefDescription must always return valid UTF-8 and contain no newlines.
func TestPropertyToolBriefDescriptionUTF8(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		desc := rapid.String().Draw(t, "desc")
		got := toolBriefDescription(desc)
		if !utf8.ValidString(got) {
			t.Fatalf("toolBriefDescription(%q) produced invalid UTF-8: %q", desc, got)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("toolBriefDescription(%q) contained newline: %q", desc, got)
		}
	})
}

// Property 8 (LSP/GABP framing round-trip):
// Any valid JSON payload survives WriteMessage -> ReadMessage byte-for-byte.
func TestPropertyLSPFramingRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.String().Draw(t, "s")
		raw, err := json.Marshal(map[string]string{"v": s})
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		w := util.NewLSPFrameWriter(&buf)
		if err := w.WriteMessage(raw); err != nil {
			t.Fatalf("WriteMessage: %v", err)
		}
		r := util.NewLSPFrameReader(&buf)
		got, err := r.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("round-trip mismatch: got %q want %q", got, raw)
		}
	})
}

// Property 9 (Stable core MCP tools/list surface):
// Registering arbitrary game tools never leaks them into tools/list, and every
// public tool has a strict-safe name and additionalProperties:false.
func TestPropertyStableCoreToolsList(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		srv := NewServer(util.NewLogger("error"))
		defer srv.Shutdown()
		cfg := &config.GamesConfig{}
		if err := cfg.AddGame(config.GameConfig{ID: "factory", Name: "Factory", LaunchMode: "DirectPath", Target: "/opt/example/GameName.exe"}); err != nil {
			rt.Fatal(err)
		}
		srv.RegisterGameManagementTools(cfg, time.Millisecond, 5*time.Millisecond)

		n := rapid.IntRange(1, 12).Draw(rt, "n")
		for i := 0; i < n; i++ {
			gName := rapid.StringMatching(`[a-z]{2,8}/[a-z_]{2,12}`).Draw(rt, "gName")
			srv.RegisterGameTool("factory", Tool{
				Name:        safeMCPToolName("factory", gName, 64),
				Description: "test tool",
				InputSchema: map[string]interface{}{"type": "object"},
				Meta:        map[string]interface{}{toolMetaGABPName: gName},
			}, func(args map[string]interface{}) (*ToolResult, error) {
				return &ToolResult{}, nil
			}, &config.ToolNormalizationConfig{})
		}

		resp := srv.HandleMessage(&Message{JSONRPC: "2.0", ID: 1, Method: "tools/list"})
		var list ToolsListResult
		if err := decodeResult(resp.Result, &list); err != nil {
			rt.Fatal(err)
		}
		for _, tool := range list.Tools {
			if !strings.HasPrefix(tool.Name, "games_") {
				rt.Fatalf("non-core tool leaked into tools/list: %q", tool.Name)
			}
			if !strictSafeToolNameRE.MatchString(tool.Name) || len(tool.Name) > 64 {
				rt.Fatalf("public tool name %q violates strict-safe contract", tool.Name)
			}
			if ap, ok := tool.InputSchema["additionalProperties"].(bool); !ok || ap {
				rt.Fatalf("public tool %q must set additionalProperties:false", tool.Name)
			}
		}
	})
}
