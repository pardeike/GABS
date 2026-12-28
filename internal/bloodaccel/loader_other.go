//go:build !windows && !((darwin || linux) && (amd64 || arm64))

package bloodaccel

func tryLoadPlatform(string) bool { return false }

// ValidateOpenAIToolName falls back to pure Go on unsupported targets.
func ValidateOpenAIToolName(string) (bool, bool) { return false, false }

// NormalizeOpenAIToolName falls back to pure Go on unsupported targets.
func NormalizeOpenAIToolName(string, int) (string, bool) { return "", false }

// VDFExtractLibraryPaths falls back to pure Go on unsupported targets.
func VDFExtractLibraryPaths([]byte) ([]string, bool, error) { return nil, false, nil }

// IsAttentionBypassTag falls back to pure Go on unsupported targets.
func IsAttentionBypassTag(string) (bool, bool) { return false, false }

// ShouldBypassAttentionName falls back to pure Go on unsupported targets.
func ShouldBypassAttentionName(string) (bool, bool) { return false, false }

// OversizedMessageID falls back to pure Go on unsupported targets.
func OversizedMessageID([]byte, []byte) ([]byte, bool) { return nil, false }
