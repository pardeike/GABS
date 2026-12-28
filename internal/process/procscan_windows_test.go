package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Stop signals every PID this scan returns, so a lookalike name must never
// match. The empty PATH proves the scan starts no helper program.
func TestWindowsScanMatchesOnlyTheExactImageName(t *testing.T) {
	if os.Getenv("GABS_TEST_PROCESS_NAME_CHILD") == "1" {
		time.Sleep(30 * time.Second)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	want := map[string][]int{}
	for _, name := range []string{"GabsScan.exe", "GabsScan.exe", "GabsScanServer.exe", "MyGabsScan.exe", "GabsScan's, Jeu été.exe"} {
		path := filepath.Join(dir, name)
		if len(want[name]) == 0 {
			if err := os.WriteFile(path, binary, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(path, "-test.run=^TestWindowsScanMatchesOnlyTheExactImageName$")
		cmd.Env = append(os.Environ(), "GABS_TEST_PROCESS_NAME_CHILD=1")
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %q: %v", name, err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		want[name] = append(want[name], cmd.Process.Pid)
	}
	for _, name := range []string{"gabsscan.exe", "GabsScan", "GabsScan.ex", "GabsScan*", " GabsScan.exe"} {
		want[name] = nil
	}

	t.Setenv("PATH", "")
	for name, pids := range want {
		got, err := findProcessesByName(context.Background(), name)
		if err != nil {
			t.Fatalf("scan for %q: %v", name, err)
		}
		slices.Sort(got)
		slices.Sort(pids)
		if !slices.Equal(got, pids) {
			t.Errorf("scan for %q: got PIDs %v, want %v", name, got, pids)
		}
	}

	for _, name := range []string{"", "*", "Gabs*.exe", filepath.Join(dir, "GabsScan.exe")} {
		if got, err := findProcessesByName(context.Background(), name); err == nil {
			t.Errorf("scan for %q: got PIDs %v, want an error", name, got)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := findProcessesByName(ctx, "GabsScan.exe"); err != context.Canceled {
		t.Errorf("cancelled scan: got %v", err)
	}
}
