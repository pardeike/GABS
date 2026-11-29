package process

import (
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

// LocalTCPPeerPID asks Windows which process owns the server half of an
// established IPv4 loopback connection. Unavailable or ambiguous evidence
// must not change which process GABS is allowed to signal.
func LocalTCPPeerPID(client, server netip.AddrPort) int {
	clientIP, serverIP := client.Addr().Unmap(), server.Addr().Unmap()
	if !clientIP.Is4() || !serverIP.Is4() || !clientIP.IsLoopback() || !serverIP.IsLoopback() {
		return 0
	}
	root := os.Getenv("SystemRoot")
	if !filepath.IsAbs(root) {
		return 0
	}
	dll, err := syscall.LoadDLL(filepath.Join(root, "System32", "iphlpapi.dll"))
	if err != nil {
		return 0
	}
	defer dll.Release()
	query, err := dll.FindProc("GetExtendedTcpTable")
	if err != nil {
		return 0
	}
	const ownerPIDConnections = 4
	const established = 5
	const rowSize = 24
	var size uint32
	var table []byte
	for i := 0; i < 3; i++ {
		var pointer uintptr
		if len(table) != 0 {
			pointer = uintptr(unsafe.Pointer(&table[0]))
		}
		ret, _, _ := query.Call(pointer, uintptr(unsafe.Pointer(&size)), 0,
			syscall.AF_INET, ownerPIDConnections, 0)
		runtime.KeepAlive(table)
		if ret == uintptr(syscall.ERROR_INSUFFICIENT_BUFFER) && size >= 4 && size < 64<<20 {
			table = make([]byte, size)
			continue
		}
		if ret != 0 || len(table) < 4 {
			return 0
		}
		count := int(binary.LittleEndian.Uint32(table[:4]))
		if count > (len(table)-4)/rowSize {
			return 0
		}
		serverBytes, clientBytes := serverIP.As4(), clientIP.As4()
		pid := 0
		for j := 0; j < count; j++ {
			row := table[4+j*rowSize : 4+(j+1)*rowSize]
			if binary.LittleEndian.Uint32(row[:4]) != established ||
				[4]byte(row[4:8]) != serverBytes || [4]byte(row[12:16]) != clientBytes ||
				binary.BigEndian.Uint16(row[8:10]) != server.Port() ||
				binary.BigEndian.Uint16(row[16:18]) != client.Port() {
				continue
			}
			next := int(binary.LittleEndian.Uint32(row[20:24]))
			if pid != 0 && pid != next {
				return 0
			}
			pid = next
		}
		return pid
	}
	return 0
}

// WorkloadDescendantStart verifies every hop back to the fingerprint GABS
// captured at launch. A reused parent PID is excluded by creation order.
func WorkloadDescendantStart(peer, launcher int, launcherStart int64) int64 {
	if peer <= 0 || launcher <= 0 || peer == launcher || launcherStart == 0 {
		return 0
	}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(snapshot)
	parents := make(map[int]int)
	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	for err := syscall.Process32First(snapshot, &entry); err == nil; err = syscall.Process32Next(snapshot, &entry) {
		parents[int(entry.ProcessID)] = int(entry.ParentProcessID)
	}
	peerStart, err := ProcessStartTime(peer)
	if err != nil {
		return 0
	}
	childStart := peerStart
	for pid, depth := peer, 0; depth < 32; depth++ {
		parent := parents[pid]
		if parent <= 0 {
			return 0
		}
		start, err := ProcessStartTime(parent)
		if err != nil || start > childStart {
			return 0
		}
		if parent == launcher {
			if start != launcherStart {
				return 0
			}
			current, err := ProcessStartTime(peer)
			if err == nil && current == peerStart {
				return peerStart
			}
			return 0
		}
		childStart, pid = start, parent
	}
	return 0
}
