//go:build (darwin || linux) && (amd64 || arm64)

package bloodaccel

import (
	"runtime"

	"github.com/ebitengine/purego"
)

var (
	fnValidateOpenAI     func(ptr uintptr, n uintptr) int32
	fnNormalizeOpenAI    func(inPtr uintptr, inLen uintptr, maxLen int64, outPtr uintptr, outLen uintptr) int64
	fnVDFExtractLibPaths func(inPtr uintptr, inLen uintptr, outPtr uintptr, outLen uintptr) int64
	fnIsBypassTag        func(ptr uintptr, n uintptr) int32
	fnShouldBypassName   func(ptr uintptr, n uintptr) int32
	fnOversizedMsgID     func(hPtr uintptr, hLen uintptr, tPtr uintptr, tLen uintptr, oPtr uintptr, oLen uintptr) int64
)

func tryLoadPlatform(path string) bool {
	handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return false
	}
	symVal, err := purego.Dlsym(handle, "gabs_validate_openai_tool_name")
	if err != nil {
		_ = purego.Dlclose(handle)
		return false
	}
	symNorm, err := purego.Dlsym(handle, "gabs_normalize_openai_tool_name")
	if err != nil {
		_ = purego.Dlclose(handle)
		return false
	}
	symVDF, err := purego.Dlsym(handle, "gabs_vdf_extract_library_paths")
	if err != nil {
		_ = purego.Dlclose(handle)
		return false
	}
	symBypassTag, err := purego.Dlsym(handle, "gabs_is_attention_bypass_tag")
	if err != nil {
		_ = purego.Dlclose(handle)
		return false
	}
	symBypassName, err := purego.Dlsym(handle, "gabs_should_bypass_attention_name")
	if err != nil {
		_ = purego.Dlclose(handle)
		return false
	}
	symOversized, err := purego.Dlsym(handle, "gabs_oversized_message_id")
	if err != nil {
		_ = purego.Dlclose(handle)
		return false
	}
	purego.RegisterFunc(&fnValidateOpenAI, symVal)
	purego.RegisterFunc(&fnNormalizeOpenAI, symNorm)
	purego.RegisterFunc(&fnVDFExtractLibPaths, symVDF)
	purego.RegisterFunc(&fnIsBypassTag, symBypassTag)
	purego.RegisterFunc(&fnShouldBypassName, symBypassName)
	purego.RegisterFunc(&fnOversizedMsgID, symOversized)
	return true
}

// ValidateOpenAIToolName validates an OpenAI tool name via Blood.
func ValidateOpenAIToolName(name string) (bool, bool) {
	if !ensureLoaded() {
		return false, false
	}
	ptr, n := strPtrLen(name)
	r := fnValidateOpenAI(ptr, n)
	runtime.KeepAlive(name)
	return r != 0, true
}

// NormalizeOpenAIToolName normalizes an MCP tool name for OpenAI via Blood.
func NormalizeOpenAIToolName(input string, maxLength int) (string, bool) {
	if !ensureLoaded() {
		return "", false
	}
	effMax := maxLength
	if effMax <= 0 {
		effMax = 64
	}
	var stackBuf [128]byte
	var out []byte
	if effMax <= len(stackBuf) {
		out = stackBuf[:effMax]
	} else {
		out = make([]byte, effMax)
	}
	inPtr, inLen := strPtrLen(input)
	outPtr, outLen := bytesPtrLen(out)
	n := fnNormalizeOpenAI(inPtr, inLen, int64(maxLength), outPtr, outLen)
	runtime.KeepAlive(input)
	runtime.KeepAlive(out)
	if n < 0 || int(n) > len(out) {
		return "", false
	}
	if int(n) == len(input) && string(out[:n]) == input {
		return input, true
	}
	return string(out[:n]), true
}

// VDFExtractLibraryPaths extracts Steam library folder paths from a
// libraryfolders.vdf byte slice via Blood.
func VDFExtractLibraryPaths(data []byte) ([]string, bool, error) {
	if !ensureLoaded() {
		return nil, false, nil
	}
	var stackBuf [4096]byte
	out := stackBuf[:]
	inPtr, inLen := bytesPtrLen(data)
	for {
		outPtr, outLen := bytesPtrLen(out)
		n := fnVDFExtractLibPaths(inPtr, inLen, outPtr, outLen)
		runtime.KeepAlive(data)
		runtime.KeepAlive(out)
		if n == -1 {
			if len(out) >= 1<<20 {
				return nil, false, nil
			}
			out = make([]byte, len(out)*4)
			continue
		}
		if n < -1 {
			return nil, true, vdfErrorFromCode(n)
		}
		return splitNULStrings(out[:n]), true, nil
	}
}

// IsAttentionBypassTag checks if a tag bypasses the attention gate via Blood.
func IsAttentionBypassTag(tag string) (bool, bool) {
	if !ensureLoaded() {
		return false, false
	}
	ptr, n := strPtrLen(tag)
	v := fnIsBypassTag(ptr, n)
	runtime.KeepAlive(tag)
	if v < 0 {
		return false, false
	}
	return v != 0, true
}

// ShouldBypassAttentionName checks if a tool name bypasses the attention gate via Blood.
func ShouldBypassAttentionName(name string) (bool, bool) {
	if !ensureLoaded() {
		return false, false
	}
	ptr, n := strPtrLen(name)
	v := fnShouldBypassName(ptr, n)
	runtime.KeepAlive(name)
	return v != 0, true
}

// OversizedMessageID extracts the raw JSON request ID from head/tail windows via Blood.
func OversizedMessageID(head, tail []byte) ([]byte, bool) {
	if !ensureLoaded() {
		return nil, false
	}
	var stackBuf [256]byte
	out := stackBuf[:]
	hPtr, hLen := bytesPtrLen(head)
	tPtr, tLen := bytesPtrLen(tail)
	oPtr, oLen := bytesPtrLen(out)
	n := fnOversizedMsgID(hPtr, hLen, tPtr, tLen, oPtr, oLen)
	runtime.KeepAlive(head)
	runtime.KeepAlive(tail)
	runtime.KeepAlive(out)
	if n < 0 || int(n) > len(out) {
		return nil, false
	}
	if n == 0 {
		return []byte("null"), true
	}
	res := make([]byte, n)
	copy(res, out[:n])
	return res, true
}
