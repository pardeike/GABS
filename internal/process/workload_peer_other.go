//go:build !windows

package process

import "net/netip"

func LocalTCPPeerPID(client, server netip.AddrPort) int { return 0 }

func WorkloadDescendantStart(peer, launcher int, launcherStart int64) int64 { return 0 }
