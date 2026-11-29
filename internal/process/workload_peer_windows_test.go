package process

import (
	"net"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestLocalTCPPeerPIDOnAnEstablishedLoopbackConnection(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	local := client.LocalAddr().(*net.TCPAddr).AddrPort()
	remote := client.RemoteAddr().(*net.TCPAddr).AddrPort()
	if got := LocalTCPPeerPID(local, remote); got != os.Getpid() {
		t.Fatalf("peer PID %d, want %d", got, os.Getpid())
	}
	badIP := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.1"), remote.Port())
	if got := LocalTCPPeerPID(local, badIP); got != 0 {
		t.Fatalf("non-local peer matched PID %d", got)
	}
}

func TestWorkloadDescendantRequiresTheLaunchFingerprint(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(executable, "-test.run=^TestWorkloadPeerChild$")
	child.Env = append(os.Environ(), "GABS_WORKLOAD_PEER_CHILD=1")
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	pid := child.Process.Pid
	childStart, err := ProcessStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	parentStart, err := ProcessStartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if got := WorkloadDescendantStart(pid, os.Getpid(), parentStart); got != childStart {
		t.Fatalf("descendant fingerprint %d, want %d", got, childStart)
	}
	if got := WorkloadDescendantStart(pid, os.Getpid(), parentStart-1); got != 0 {
		t.Fatalf("accepted a mismatched launcher fingerprint: %d", got)
	}
	if got := WorkloadDescendantStart(os.Getpid(), pid, childStart); got != 0 {
		t.Fatalf("accepted an ancestor as a descendant: %d", got)
	}
}

func TestWorkloadPeerChild(t *testing.T) {
	if os.Getenv("GABS_WORKLOAD_PEER_CHILD") == "1" {
		time.Sleep(30 * time.Second)
	}
}
