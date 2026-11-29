package process

import (
	"io"
	"os"
	"os/exec"
	"testing"
)

func TestWindowsLauncherProcessRunning(t *testing.T) {
	if os.Getenv("GABS_TEST_LAUNCHER_CHILD") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestWindowsLauncherProcessRunning$")
	cmd.Env = append(os.Environ(), "GABS_TEST_LAUNCHER_CHILD=1")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		_ = input.Close()
		t.Fatal(err)
	}

	controller := &Controller{cmd: cmd, waitDone: make(chan struct{})}
	t.Cleanup(func() {
		_ = input.Close()
		controller.waitForExit()
	})
	if !controller.IsLauncherProcessRunning() {
		t.Fatal("running launcher reported as exited")
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	controller.waitForExit()
	if controller.IsLauncherProcessRunning() {
		t.Fatal("exited launcher reported as running")
	}
}
