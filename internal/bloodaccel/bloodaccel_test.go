package bloodaccel

import (
	"reflect"
	"testing"
)

func TestBloodAccelAPI(t *testing.T) {
	if !Available() {
		t.Skip("gabs_blood shared library not built in this environment; pure-Go fallback active")
	}

	if LibPath() == "" {
		t.Fatalf("expected non-empty LibPath when Available() is true")
	}

	// OpenAI tool name validation
	validCases := map[string]bool{
		"factory_inventory_get": true,
		"game-with-hyphens":     true,
		"factory.inventory":     false,
		"123tool":               false,
		"":                      false,
	}
	for in, want := range validCases {
		got, ok := ValidateOpenAIToolName(in)
		if !ok || got != want {
			t.Errorf("ValidateOpenAIToolName(%q) = (%v, %v), want (%v, true)", in, got, ok, want)
		}
	}

	// OpenAI tool name normalization
	normCases := []struct {
		in     string
		maxLen int
		want   string
	}{
		{"factory.inventory.get", 64, "factory_inventory_get"},
		{"simple_tool_name", 64, "simple_tool_name"},
		{"123.invalid.start", 64, "tool_123_invalid_start"},
		{"...", 64, "tool"},
		{"factory.inventory.get", 10, "factory"},
	}
	for _, tc := range normCases {
		got, ok := NormalizeOpenAIToolName(tc.in, tc.maxLen)
		if !ok || got != tc.want {
			t.Errorf("NormalizeOpenAIToolName(%q, %d) = (%q, %v), want (%q, true)", tc.in, tc.maxLen, got, ok, tc.want)
		}
	}

	// Steam VDF library folder path extraction
	vdf := []byte(`
		// Steam library folders
		"libraryfolders"
		{
			"0"
			{
				"path" "D:\\SteamLibrary"
				"apps" { "123456" "123" }
			}
			"1"
			{
				"path" "/opt/steam/lib"
			}
		}
	`)
	paths, ok, err := VDFExtractLibraryPaths(vdf)
	if !ok || err != nil {
		t.Fatalf("VDFExtractLibraryPaths failed: ok=%v err=%v", ok, err)
	}
	wantPaths := []string{`D:\SteamLibrary`, `/opt/steam/lib`}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Errorf("VDFExtractLibraryPaths = %#v, want %#v", paths, wantPaths)
	}

	// Malformed VDF must still error
	if _, ok, err := VDFExtractLibraryPaths([]byte(`"libraryfolders" { "0" { "path" "unterminated`)); !ok || err == nil {
		t.Errorf("expected error for malformed VDF, got ok=%v err=%v", ok, err)
	}

	// Attention gate bypass tags & names
	if got, ok := IsAttentionBypassTag("read-only"); !ok || !got {
		t.Errorf("IsAttentionBypassTag(read-only) = (%v, %v), want (true, true)", got, ok)
	}
	if got, ok := IsAttentionBypassTag("mutation"); !ok || got {
		t.Errorf("IsAttentionBypassTag(mutation) = (%v, %v), want (false, true)", got, ok)
	}
	if got, ok := ShouldBypassAttentionName("factory/status/check"); !ok || !got {
		t.Errorf("ShouldBypassAttentionName(factory/status/check) = (%v, %v), want (true, true)", got, ok)
	}
	if got, ok := ShouldBypassAttentionName("factory/mutate/state"); !ok || got {
		t.Errorf("ShouldBypassAttentionName(factory/mutate/state) = (%v, %v), want (false, true)", got, ok)
	}

	// Oversized JSON-RPC ID extraction
	raw, ok := OversizedMessageID([]byte(`{"jsonrpc":"2.0","id":42,"method":"x"`), []byte(`}}`))
	if !ok || string(raw) != "42" {
		t.Errorf("OversizedMessageID(leading) = (%q, %v), want (\"42\", true)", string(raw), ok)
	}
	raw, ok = OversizedMessageID([]byte(`{"jsonrpc":"2.0","method":"x"`), []byte(`},"id":"req-7"}`))
	if !ok || string(raw) != `"req-7"` {
		t.Errorf("OversizedMessageID(trailing) = (%q, %v), want (`\"req-7\"`, true)", string(raw), ok)
	}
	raw, ok = OversizedMessageID([]byte(`{"jsonrpc":"2.0","method":"notify"`), []byte(`}}`))
	if !ok || string(raw) != "null" {
		t.Errorf("OversizedMessageID(none) = (%q, %v), want (\"null\", true)", string(raw), ok)
	}
}
