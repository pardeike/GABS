//go:build windows

package bloodaccel

import (
	"runtime"
	"syscall"
	"unsafe"
)

var (
	procValidateOpenAI     *syscall.Proc
	procNormalizeOpenAI    *syscall.Proc
	procVDFExtractLibPaths *syscall.Proc
	procIsBypassTag        *syscall.Proc
	procShouldBypassName   *syscall.Proc
	procOversizedMsgID     *syscall.Proc
)

func tryLoadPlatform(path string) bool {
	dll, err := syscall.LoadDLL(path)
	if err != nil {
		return false
	}
	pVal, err := dll.FindProc("gabs_validate_openai_tool_name")
	if err != nil {
		_ = dll.Release()
		return false
	}
	pNorm, err := dll.FindProc("gabs_normalize_openai_tool_name")
	if err != nil {
		_ = dll.Release()
		return false
	}
	pVDF, err := dll.FindProc("gabs_vdf_extract_library_paths")
	if err != nil {
		_ = dll.Release()
		return false
	}
	pBypassTag, err := dll.FindProc("gabs_is_attention_bypass_tag")
	if err != nil {
		_ = dll.Release()
		return false
	}
	pBypassName, err := dll.FindProc("gabs_should_bypass_attention_name")
	if err != nil {
		_ = dll.Release()
		return false
	}
	pOversized, err := dll.FindProc("gabs_oversized_message_id")
	if err != nil {
		_ = dll.Release()
		return false
	}
	procValidateOpenAI = pVal
	procNormalizeOpenAI = pNorm
	procVDFExtractLibPaths = pVDF
	procIsBypassTag = pBypassTag
	procShouldBypassName = pBypassName
	procOversizedMsgID = pOversized
	return true
}

// ValidateOpenAIToolName validates an OpenAI tool name via Blood.
func ValidateOpenAIToolName(name string) (bool, bool) {
	if !ensureLoaded() {
		return false, false
	}
	ptr, n := strPtrLen(name)
	r1, _, _ := syscall.SyscallN(procValidateOpenAI.Addr(), ptr, n)
	runtime.KeepAlive(name)
	return r1 != 0, true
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
	r1, _, _ := syscall.SyscallN(
		procNormalizeOpenAI.Addr(),
		inPtr, inLen,
		uintptr(int64(maxLength)),
		outPtr, outLen,
	)
	runtime.KeepAlive(input)
	runtime.KeepAlive(out)
	n := int64(r1)
	if n < 0 || int(n) > len(out) {
		return "", false
	}
	if int(n) == len(input) && string(out[:n]) == input {
		return input, true
	}
	return string(out[:n]), true
}

// VDFExtractLibraryPaths extracts Steam library folder paths from a
// libraryfolders.vdf byte slice via Blood. Returns (paths, handled, err).
// If handled is false, the caller should fall back to pure Go.
func VDFExtractLibraryPaths(data []byte) ([]string, bool, error) {
	if !ensureLoaded() {
		return nil, false, nil
	}
	var stackBuf [4096]byte
	out := stackBuf[:]
	inPtr, inLen := bytesPtrLen(data)
	for {
		outPtr, outLen := bytesPtrLen(out)
		r1, _, _ := syscall.SyscallN(
			procVDFExtractLibPaths.Addr(),
			inPtr, inLen,
			outPtr, outLen,
		)
		runtime.KeepAlive(data)
		runtime.KeepAlive(out)
		n := int64(r1)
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
	r1, _, _ := syscall.SyscallN(procIsBypassTag.Addr(), ptr, n)
	runtime.KeepAlive(tag)
	v := int32(r1)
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
	r1, _, _ := syscall.SyscallN(procShouldBypassName.Addr(), ptr, n)
	runtime.KeepAlive(name)
	return int32(r1) != 0, true
}

// OversizedMessageID extracts the raw JSON request ID from head/tail windows via Blood.
// Returns (rawID, true) when handled (rawID is "null" when absent), or (nil, false) to fallback.
func OversizedMessageID(head, tail []byte) ([]byte, bool) {
	if !ensureLoaded() {
		return nil, false
	}
	var stackBuf [256]byte
	out := stackBuf[:]
	hPtr, hLen := bytesPtrLen(head)
	tPtr, tLen := bytesPtrLen(tail)
	oPtr, oLen := bytesPtrLen(out)
	r1, _, _ := syscall.SyscallN(procOversizedMsgID.Addr(), hPtr, hLen, tPtr, tLen, oPtr, oLen)
	runtime.KeepAlive(head)
	runtime.KeepAlive(tail)
	runtime.KeepAlive(out)
	n := int64(r1)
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

var _ = unsafe.Pointer(nil)
