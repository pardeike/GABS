package bloodaccel

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"
)

var (
	initOnce sync.Once
	loaded   bool
	libPath  string
)

func libraryFileName() string {
	switch runtime.GOOS {
	case "windows":
		return "gabs_blood.dll"
	case "darwin":
		return "libgabs_blood.dylib"
	default:
		return "libgabs_blood.so"
	}
}

func candidateLibraryPaths() []string {
	if os.Getenv("GABS_BLOOD_DISABLE") == "1" {
		return nil
	}
	name := libraryFileName()
	var paths []string
	if envPath := os.Getenv("GABS_BLOOD_LIB"); envPath != "" {
		paths = append(paths, envPath)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		paths = append(paths,
			filepath.Join(exeDir, name),
			filepath.Join(exeDir, "build", name),
		)
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		dir := wd
		for i := 0; i < 5; i++ {
			paths = append(paths,
				filepath.Join(dir, "build", name),
				filepath.Join(dir, name),
			)
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return paths
}

func ensureLoaded() bool {
	initOnce.Do(func() {
		for _, p := range candidateLibraryPaths() {
			if _, err := os.Stat(p); err != nil {
				continue
			}
			if tryLoadPlatform(p) {
				loaded = true
				libPath = p
				return
			}
		}
	})
	return loaded
}

// Available reports whether the native Blood acceleration library is loaded.
func Available() bool {
	return ensureLoaded()
}

// LibPath returns the loaded Blood shared library path, or "" if unavailable.
func LibPath() string {
	ensureLoaded()
	return libPath
}

func strPtrLen(s string) (uintptr, uintptr) {
	if len(s) == 0 {
		return 0, 0
	}
	return uintptr(unsafe.Pointer(unsafe.StringData(s))), uintptr(len(s))
}

func bytesPtrLen(b []byte) (uintptr, uintptr) {
	if len(b) == 0 {
		return 0, 0
	}
	return uintptr(unsafe.Pointer(unsafe.SliceData(b))), uintptr(len(b))
}

func vdfErrorFromCode(code int64) error {
	switch code {
	case -2:
		return fmt.Errorf("unterminated block comment")
	case -3:
		return fmt.Errorf("unterminated quoted string")
	case -4:
		return fmt.Errorf("unexpected object start")
	case -5:
		return fmt.Errorf("missing value for key")
	case -6:
		return fmt.Errorf("unexpected token")
	default:
		return fmt.Errorf("invalid VDF syntax (%d)", code)
	}
}

func splitNULStrings(buf []byte) []string {
	if len(buf) == 0 {
		return nil
	}
	var out []string
	start := 0
	for i, b := range buf {
		if b == 0 {
			out = append(out, string(buf[start:i]))
			start = i + 1
		}
	}
	return out
}
